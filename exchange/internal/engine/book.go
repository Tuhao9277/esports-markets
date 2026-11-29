package engine

import (
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/shopspring/decimal"

	ob "esm/exchange/third_party/orderbook"

	"esm/exchange/pkg/types"
)

// book is the in-memory state of one symbol. Every field is guarded by the
// symbol lock in Exchange.
//
// live is the registry of resting orders and the single source for depth,
// auctions and recovery. kernel is the vendored price-time matching kernel
// (third_party/orderbook); it holds the same resting orders, but only while
// the phase is continuous, because it cannot hold a crossed auction book.
type book struct {
	stock  types.Stock
	state  types.SymbolState
	sched  types.SymbolState // last instruction from the session manager
	live   map[types.OrderID]*types.Order
	kernel *ob.OrderBook
	seq    uint64
	relist []types.Order

	// This session's tape. Reset when the session key changes.
	open, high, low, lastPrice types.Cents
	volume                     types.Qty
	turnover                   types.Cents
	tradeCount                 int
	hadTrades                  bool

	// Breakers remember what already tripped so a print that stays outside
	// the band does not halt the market on every trade. They reset when the
	// session changes (a settlement starts a fresh band).
	sessionHalt               bool
	trip7, trip12             bool
	halt12Until, coolingUntil time.Time
	tripDay                   string
	tripSession               types.SessionKind
	haltRow                   int64
}

func newBook(stock types.Stock) *book {
	return &book{
		stock:  stock,
		state:  types.SymbolState{Symbol: stock.Code, Phase: types.PhaseClosed},
		live:   map[types.OrderID]*types.Order{},
		kernel: ob.NewOrderBook(),
	}
}

type fill struct {
	maker types.OrderID
	price types.Cents
	qty   types.Qty
}

func kernelID(id types.OrderID) string { return strconv.FormatUint(uint64(id), 10) }

func kernelSide(s types.Side) ob.Side {
	if s == types.Buy {
		return ob.Buy
	}
	return ob.Sell
}

// The kernel is unit-agnostic: prices go in as integer cents.
func dec(v int64) decimal.Decimal { return decimal.NewFromInt(v) }

// consume trades qty against the kernel at a price that reaches only the
// current best level. The taker is sent in a size the level can fill, so it
// never rests; the caller rests whatever is left at the real limit price.
func (b *book) consume(taker types.OrderID, side types.Side, qty types.Qty, price types.Cents) (fill, error) {
	id := kernelID(taker)
	done, partial, partialQty, err := b.kernel.ProcessLimitOrder(kernelSide(side), id, dec(int64(qty)), dec(int64(price)))
	if err != nil {
		return fill{}, err
	}
	var got fill
	take := func(k *ob.Order, q decimal.Decimal) error {
		if k.ID() == id {
			return nil
		}
		if got.qty != 0 {
			return fmt.Errorf("kernel filled more than the best order")
		}
		n, err := strconv.ParseUint(k.ID(), 10, 64)
		if err != nil {
			return err
		}
		got = fill{maker: types.OrderID(n), price: types.Cents(k.Price().IntPart()), qty: types.Qty(q.IntPart())}
		return nil
	}
	for _, d := range done {
		if err := take(d, d.Quantity()); err != nil {
			return fill{}, err
		}
	}
	if partial != nil {
		if err := take(partial, partialQty); err != nil {
			return fill{}, err
		}
	}
	if got.qty != qty {
		return fill{}, fmt.Errorf("kernel traded %d, want %d", got.qty, qty)
	}
	return got, nil
}

// rest puts the unfilled remainder of an order into the kernel. It must not
// trade: the book was already walked.
func (b *book) rest(o *types.Order) error {
	if o.Remaining() <= 0 {
		return nil
	}
	if b.kernel.Order(kernelID(o.ID)) != nil {
		return nil
	}
	done, partial, _, err := b.kernel.ProcessLimitOrder(kernelSide(o.Side), kernelID(o.ID), dec(int64(o.Remaining())), dec(int64(o.Price)))
	if err != nil {
		return err
	}
	if len(done) > 0 || (partial != nil && partial.ID() != kernelID(o.ID)) {
		return fmt.Errorf("order %d traded while resting", o.ID)
	}
	return nil
}

// loadKernel rebuilds the kernel from the registry in time priority. The
// registry is never crossed outside an auction, so nothing may match here.
func (b *book) loadKernel() error {
	b.kernel = ob.NewOrderBook()
	for _, o := range b.sorted(nil) {
		done, partial, _, err := b.kernel.ProcessLimitOrder(kernelSide(o.Side), kernelID(o.ID), dec(int64(o.Remaining())), dec(int64(o.Price)))
		if err != nil {
			return err
		}
		if len(done) > 0 || partial != nil {
			return fmt.Errorf("symbol %s: resting orders cross at order %d", b.stock.Code, o.ID)
		}
	}
	return nil
}

// sorted returns resting orders by arrival (order ids are assigned in
// arrival order per symbol).
func (b *book) sorted(keep func(*types.Order) bool) []*types.Order {
	out := make([]*types.Order, 0, len(b.live))
	for _, o := range b.live {
		if keep == nil || keep(o) {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// side returns one side in matching priority: best price first, then arrival.
func (b *book) side(s types.Side) []*types.Order {
	out := b.sorted(func(o *types.Order) bool { return o.Side == s })
	sort.SliceStable(out, func(i, j int) bool {
		if s == types.Buy {
			return out[i].Price > out[j].Price
		}
		return out[i].Price < out[j].Price
	})
	return out
}

func levels(orders []*types.Order, max int) []types.Level {
	out := []types.Level{}
	for _, o := range orders {
		if n := len(out); n > 0 && out[n-1].Price == o.Price {
			out[n-1].Qty += o.Remaining()
			out[n-1].Orders++
			continue
		}
		if max > 0 && len(out) == max {
			break
		}
		out = append(out, types.Level{Price: o.Price, Qty: o.Remaining(), Orders: 1})
	}
	return out
}

func (b *book) depth(max int) types.DepthSnapshot {
	buys, sells := b.side(types.Buy), b.side(types.Sell)
	d := types.DepthSnapshot{Symbol: b.stock.Code, Bids: levels(buys, max), Asks: levels(sells, max)}
	if b.state.Phase == types.PhaseAuction {
		d.IndicativePrice, d.IndicativeQty = auctionPrice(buys, sells, b.state.RP)
	}
	return d
}

func (b *book) openBuyQty(account types.AccountID) types.Qty {
	var q types.Qty
	for _, o := range b.live {
		if o.AccountID == account && o.Side == types.Buy {
			q += o.Remaining()
		}
	}
	return q
}

// wouldSelfTrade reports whether matching this order would reach a resting
// order of the same account (doc 8.7 自成交拦截). Orders that would be filled
// by someone else first do not count.
func (b *book) wouldSelfTrade(o types.Order) bool {
	left := o.Qty
	for _, r := range b.side(o.Side.Opposite()) {
		if o.Side == types.Buy && o.Price < r.Price {
			break
		}
		if o.Side == types.Sell && o.Price > r.Price {
			break
		}
		if r.AccountID == o.AccountID {
			return true
		}
		left -= r.Remaining()
		if left <= 0 {
			return false
		}
	}
	return false
}

// crossesOwn is the auction version: the uncross price is not known yet, so
// any own order the new order could trade with is refused.
func (b *book) crossesOwn(o types.Order) bool {
	for _, r := range b.live {
		if r.AccountID != o.AccountID || r.Side == o.Side {
			continue
		}
		if (o.Side == types.Buy && o.Price >= r.Price) || (o.Side == types.Sell && o.Price <= r.Price) {
			return true
		}
	}
	return false
}

func (b *book) top(s types.Side) *types.Order {
	for _, o := range b.side(s) {
		if o.Remaining() > 0 {
			return o
		}
	}
	return nil
}

func (b *book) resetKernel() { b.kernel = ob.NewOrderBook() }

func (b *book) cloneLive() map[types.OrderID]*types.Order {
	out := make(map[types.OrderID]*types.Order, len(b.live))
	for id, o := range b.live {
		cp := *o
		out[id] = &cp
	}
	return out
}

// protectionPrice is the limit a market order gets: the price of the n-th
// level on the other side (doc 4.1: 最多穿 5 档).
func (b *book) protectionPrice(s types.Side, n int) (types.Cents, bool) {
	lv := levels(b.side(s.Opposite()), n)
	if len(lv) == 0 {
		return 0, false
	}
	return lv[len(lv)-1].Price, true
}

// auctionPrice applies the maximum volume principle (doc 4.1). buys and
// sells must be in matching priority. Ties go to the smaller imbalance, then
// to the price closest to the reference price, then to the lower price.
func auctionPrice(buys, sells []*types.Order, ref types.Cents) (types.Cents, types.Qty) {
	if len(buys) == 0 || len(sells) == 0 || buys[0].Price < sells[0].Price {
		return 0, 0
	}
	seen := map[types.Cents]bool{}
	var candidates []types.Cents
	add := func(p types.Cents) {
		if p > 0 && !seen[p] {
			seen[p] = true
			candidates = append(candidates, p)
		}
	}
	for _, o := range buys {
		add(o.Price)
	}
	for _, o := range sells {
		add(o.Price)
	}
	add(ref)
	sort.Slice(candidates, func(i, j int) bool { return candidates[i] < candidates[j] })

	abs := func(v int64) int64 {
		if v < 0 {
			return -v
		}
		return v
	}
	var bestP types.Cents
	var bestV types.Qty
	var bestImb, bestDist int64
	for _, p := range candidates {
		var demand, supply types.Qty
		for _, o := range buys {
			if o.Price >= p {
				demand += o.Remaining()
			}
		}
		for _, o := range sells {
			if o.Price <= p {
				supply += o.Remaining()
			}
		}
		v := demand
		if supply < v {
			v = supply
		}
		if v == 0 {
			continue
		}
		imb, dist := abs(int64(demand-supply)), abs(int64(p-ref))
		if v > bestV || (v == bestV && (imb < bestImb || (imb == bestImb && dist < bestDist))) {
			bestP, bestV, bestImb, bestDist = p, v, imb, dist
		}
	}
	return bestP, bestV
}
