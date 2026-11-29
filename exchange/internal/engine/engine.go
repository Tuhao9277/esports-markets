// Package engine matches orders for every listed symbol.
//
// Commands run one at a time. Continuous matching goes through the vendored
// price-time kernel (third_party/orderbook). The engine keeps its own
// registry as well: the kernel cannot hold a crossed auction book, and a
// sweep has to stop on the trade that touches a circuit breaker. Call
// auctions use the maximum-volume rule.
//
// On startup every leftover order is canceled and every freeze is cleared.
// Rebuilding the book from a write-ahead log is not done yet.
package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"esm/exchange/internal/store"
	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

// Options are the trading-rule numbers the engine enforces itself.
// The session manager owns the timetable; these are the breakers and the
// order mechanics (doc 4.1, 4.2).
type Options struct {
	MarketOrderLevels int
	NoCancelLast      time.Duration
	CoolingFor        time.Duration
	HaltFor           time.Duration
	CoolingPct        int64
	HaltPct           int64
	SessionPct        int64
}

func (o Options) withDefaults() Options {
	if o.MarketOrderLevels <= 0 {
		o.MarketOrderLevels = 5
	}
	if o.NoCancelLast <= 0 {
		o.NoCancelLast = time.Minute
	}
	if o.CoolingFor <= 0 {
		o.CoolingFor = time.Minute
	}
	if o.HaltFor <= 0 {
		o.HaltFor = 5 * time.Minute
	}
	if o.CoolingPct == 0 {
		o.CoolingPct = 7
	}
	if o.HaltPct == 0 {
		o.HaltPct = 12
	}
	if o.SessionPct == 0 {
		o.SessionPct = 20
	}
	return o
}

// Exchange is the matching engine. It implements ports.Trading,
// ports.MarketState and ports.Scheduler.
type Exchange struct {
	db    *sql.DB
	clock ports.Clock
	bus   ports.Bus
	risk  ports.Risk
	led   ports.LedgerOps
	opt   Options

	mu          sync.Mutex
	books       map[types.SymbolCode]*book
	orderSeq    uint64
	tradeSeq    uint64
	reconciling bool
}

func New(db *sql.DB, clock ports.Clock, bus ports.Bus, risk ports.Risk, led ports.LedgerOps, opt Options) (*Exchange, error) {
	e := &Exchange{
		db: db, clock: clock, bus: bus, risk: risk, led: led,
		opt:   opt.withDefaults(),
		books: map[types.SymbolCode]*book{},
	}
	ctx := context.Background()
	now := int64(e.now())
	if _, err := db.ExecContext(ctx, `UPDATE orders SET status = 'canceled', cancel_reason = 'system', updated_ms = ? WHERE status IN ('new', 'partially_filled')`, now); err != nil {
		return nil, fmt.Errorf("void open orders: %w", err)
	}
	if err := led.ResetFreezes(ctx); err != nil {
		return nil, fmt.Errorf("reset freezes: %w", err)
	}
	var orders, trades int64
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM orders`).Scan(&orders); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM trades`).Scan(&trades); err != nil {
		return nil, err
	}
	e.orderSeq, e.tradeSeq = uint64(orders), uint64(trades)
	return e, nil
}

func (e *Exchange) now() types.TS { return types.TS(e.clock.Now().UnixMilli()) }

func (e *Exchange) emit(evs []types.Event) {
	if e.bus == nil {
		return
	}
	for _, ev := range evs {
		e.bus.Publish(ev)
	}
}

func (b *book) event(ts types.TS, kind types.EventType, payload any) types.Event {
	b.seq++
	return types.Event{Type: kind, Symbol: b.stock.Code, Seq: b.seq, TS: ts, Payload: payload}
}

// --- scheduler -------------------------------------------------------------

func (e *Exchange) AddStock(stock types.Stock) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.books[stock.Code]; ok {
		e.books[stock.Code].stock = stock
		return
	}
	e.books[stock.Code] = newBook(stock)
}

func (e *Exchange) SetSchedule(ctx context.Context, next types.SymbolState) error {
	e.mu.Lock()
	b := e.books[next.Symbol]
	if b == nil {
		e.mu.Unlock()
		return fmt.Errorf("%w: %s", ports.ErrNotFound, next.Symbol)
	}
	evs := e.reconcile(ctx, b, next)
	e.mu.Unlock()
	e.emit(evs)
	return nil
}

// --- order entry -----------------------------------------------------------

func (e *Exchange) PlaceOrder(ctx context.Context, req types.NewOrderRequest) (types.Order, error) {
	e.mu.Lock()
	o, evs, err := e.place(ctx, req)
	e.mu.Unlock()
	e.emit(evs)
	return o, err
}

func (e *Exchange) place(ctx context.Context, req types.NewOrderRequest) (types.Order, []types.Event, error) {
	var evs []types.Event
	b := e.books[req.Symbol]
	if b == nil {
		return e.reject(ctx, req, types.RejectUnknownSymbol, "没有这个标的"), nil, nil
	}
	if !e.reconciling && b.sched.Symbol != "" {
		evs = append(evs, e.reconcile(ctx, b, b.sched)...)
	}
	if req.ClOrdID == "" || len(req.ClOrdID) > 64 {
		return types.Order{}, nil, &ports.Error{Status: 400, Code: "invalid", Message: "cl_ord_id 必填，且不超过 64 个字符"}
	}
	if prev, ok := e.findByClOrd(ctx, req.AccountID, req.ClOrdID); ok {
		return prev, nil, nil
	}

	acct, err := e.led.Account(ctx, req.AccountID)
	if err != nil {
		return e.reject(ctx, req, types.RejectRestricted, "账户不存在"), nil, nil
	}
	pos, err := e.led.Position(ctx, req.AccountID, req.Symbol)
	if err != nil {
		return types.Order{}, nil, err
	}
	if req.Type == types.Market {
		px, ok := b.protectionPrice(req.Side, e.opt.MarketOrderLevels)
		if !ok {
			return e.reject(ctx, req, types.RejectNoLiquidity, "对手盘为空，市价单无法成交"), nil, nil
		}
		if px > b.state.LimitUp {
			px = b.state.LimitUp
		}
		if px < b.state.LimitDown {
			px = b.state.LimitDown
		}
		req.Price = px
	}
	code, detail := e.risk.PreTrade(ctx, ports.RiskInput{
		Req: req, Stock: b.stock, State: b.state, Account: acct, Position: pos, OpenBuyQty: b.openBuyQty(req.AccountID),
	})
	if code != types.RejectNone {
		return e.reject(ctx, req, code, detail), nil, nil
	}
	probe := types.Order{AccountID: req.AccountID, Side: req.Side, Price: req.Price, Qty: req.Qty}
	self := b.wouldSelfTrade(probe)
	if b.state.Phase == types.PhaseAuction {
		self = b.crossesOwn(probe)
	}
	if self {
		return e.reject(ctx, req, types.RejectSelfTrade, "不能与自己的挂单成交"), nil, nil
	}

	now := e.now()
	o := &types.Order{
		ID: e.nextOrder(), ClOrdID: req.ClOrdID, AccountID: req.AccountID, Symbol: req.Symbol,
		Side: req.Side, Type: req.Type, Price: req.Price, Qty: req.Qty, Status: types.OrderNew,
		AutoRelist: req.AutoRelist, TradingDay: b.state.TradingDay, Session: b.state.Session,
		CreatedAt: now, UpdatedAt: now,
	}

	snap := e.snapshot(b)
	var plan []planned
	if b.state.Phase == types.PhaseContinuous {
		plan, err = e.walk(b, o)
		if err != nil {
			e.restore(b, snap)
			return types.Order{}, nil, err
		}
	}

	err = store.Tx(ctx, e.db, func(tx *sql.Tx) error {
		if err := e.led.FreezeTx(tx, *o); err != nil {
			return err
		}
		ts := e.now()
		for i := range plan {
			p := &plan[i]
			e.fillOrder(o, p.price, p.qty, ts)
			e.fillOrder(p.maker, p.price, p.qty, ts)
			tr := e.trade(b, o, p.maker, p.price, p.qty, types.TradeContinuous, o.Side, ts)
			p.trade = tr
			bf, sf, err := e.led.ApplyTradeTx(tx, tr, buyOf(o, p.maker), sellOf(o, p.maker))
			if err != nil {
				return err
			}
			if err := insertTrade(tx, tr, bf, sf); err != nil {
				return err
			}
			e.noteTrade(b, p.price, p.qty)
		}
		if err := insertOrder(tx, *o); err != nil {
			return err
		}
		seen := map[types.OrderID]bool{}
		for _, p := range plan {
			if seen[p.maker.ID] {
				continue
			}
			seen[p.maker.ID] = true
			if err := updateOrder(tx, *p.maker); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		e.restore(b, snap)
		if errors.Is(err, ports.ErrInsufficientFunds) {
			return e.reject(ctx, req, types.RejectInsufficientFunds, "可用积分不足（含手续费）"), nil, nil
		}
		if errors.Is(err, ports.ErrInsufficientPosition) {
			return e.reject(ctx, req, types.RejectInsufficientPos, "可卖股数不足"), nil, nil
		}
		return types.Order{}, nil, err
	}

	for _, p := range plan {
		if p.maker.Remaining() == 0 {
			delete(b.live, p.maker.ID)
		}
		evs = append(evs, b.event(p.trade.TS, types.EventTrade, p.trade), b.event(p.trade.TS, types.EventOrder, *p.maker))
	}
	if o.Remaining() > 0 {
		b.live[o.ID] = o
		if len(plan) == 0 || !b.breakerPending(e.clock.Now()) {
			if b.state.Phase == types.PhaseContinuous || b.state.Phase == types.PhaseBreak {
				if err := b.rest(o); err != nil {
					log.Printf("engine: rest %s order %d: %v", b.stock.Code, o.ID, err)
				}
			}
		}
	}
	evs = append(evs, b.event(e.now(), types.EventOrder, *o))
	if !e.reconciling && b.breakerPending(e.clock.Now()) {
		evs = append(evs, e.reconcile(ctx, b, b.sched)...)
	} else {
		evs = append(evs, e.quote(b)...)
	}
	return *o, evs, nil
}

type planned struct {
	maker *types.Order
	price types.Cents
	qty   types.Qty
	trade types.Trade
}

// walk matches the taker against the kernel one opposing order at a time and
// stops on the trade that reaches a breaker. Memory and the kernel are both
// updated; the caller rolls them back if the posting transaction fails.
func (e *Exchange) walk(b *book, taker *types.Order) ([]planned, error) {
	var out []planned
	left := taker.Remaining()
	for left > 0 {
		maker := b.top(taker.Side.Opposite())
		if maker == nil {
			break
		}
		if taker.Side == types.Buy && taker.Price < maker.Price {
			break
		}
		if taker.Side == types.Sell && taker.Price > maker.Price {
			break
		}
		qty := left
		if maker.Remaining() < qty {
			qty = maker.Remaining()
		}
		got, err := b.consume(taker.ID, taker.Side, qty, maker.Price)
		if err != nil {
			return nil, err
		}
		if got.maker != maker.ID || got.price != maker.Price {
			return nil, fmt.Errorf("kernel matched order %d at %s, book has %d at %s", got.maker, got.price, maker.ID, maker.Price)
		}
		out = append(out, planned{maker: maker, price: got.price, qty: got.qty})
		left -= got.qty
		// The maker's remaining in the registry is what the next loop sees.
		maker.Filled += got.qty
		if e.wouldTrip(b, got.price) {
			break
		}
	}
	// walk previewed the maker fill into Filled so the loop stops correctly,
	// but the posting pass fills again. Give the quantity back first.
	for i := range out {
		out[i].maker.Filled -= out[i].qty
	}
	return out, nil
}

func (e *Exchange) fillOrder(o *types.Order, price types.Cents, qty types.Qty, ts types.TS) {
	o.Filled += qty
	o.FilledAmount += types.Amount(price, qty)
	o.Fee = e.led.OrderFee(o.FilledAmount)
	o.UpdatedAt = ts
	o.Status = types.OrderPartiallyFilled
	if o.Remaining() == 0 {
		o.Status = types.OrderFilled
	}
}

func (e *Exchange) trade(b *book, a, c *types.Order, price types.Cents, qty types.Qty, kind types.TradeKind, taker types.Side, ts types.TS) types.Trade {
	buy, sell := a, c
	if a.Side == types.Sell {
		buy, sell = c, a
	}
	e.tradeSeq++
	return types.Trade{
		ID: e.tradeSeqID(), Symbol: b.stock.Code, Price: price, Qty: qty, TakerSide: taker, Kind: kind,
		TradingDay: b.state.TradingDay, Session: b.state.Session, TS: ts,
		BuyOrderID: buy.ID, SellOrderID: sell.ID, BuyAccountID: buy.AccountID, SellAccountID: sell.AccountID,
	}
}

func (e *Exchange) tradeSeqID() types.TradeID { return types.TradeID(e.tradeSeq) }

func buyOf(a, c *types.Order) types.Order {
	if a.Side == types.Buy {
		return *a
	}
	return *c
}

func sellOf(a, c *types.Order) types.Order {
	if a.Side == types.Sell {
		return *a
	}
	return *c
}

func (e *Exchange) noteTrade(b *book, price types.Cents, qty types.Qty) {
	if b.tradeCount == 0 {
		b.open = price
	}
	b.tradeCount++
	b.volume += qty
	b.turnover += types.Amount(price, qty)
	if b.high == 0 || price > b.high {
		b.high = price
	}
	if b.low == 0 || price < b.low {
		b.low = price
	}
	b.lastPrice = price
	b.hadTrades = true
	b.state.Last = price
	e.notePrint(b, price)
}

func (e *Exchange) reject(ctx context.Context, req types.NewOrderRequest, code types.RejectCode, detail string) types.Order {
	now := e.now()
	o := types.Order{
		ID: e.nextOrder(), ClOrdID: req.ClOrdID, AccountID: req.AccountID, Symbol: req.Symbol,
		Side: req.Side, Type: req.Type, Price: req.Price, Qty: req.Qty, Status: types.OrderRejected,
		RejectCode: code, RejectDetail: detail, CreatedAt: now, UpdatedAt: now,
	}
	if b := e.books[req.Symbol]; b != nil {
		o.TradingDay, o.Session = b.state.TradingDay, b.state.Session
	}
	if o.ClOrdID == "" {
		return o
	}
	_ = store.Tx(ctx, e.db, func(tx *sql.Tx) error { return insertOrder(tx, o) })
	return o
}

func (e *Exchange) nextOrder() types.OrderID {
	e.orderSeq++
	return types.OrderID(e.orderSeq)
}

func (e *Exchange) findByClOrd(ctx context.Context, account types.AccountID, clOrdID string) (types.Order, bool) {
	o, err := orderByClOrd(ctx, e.db, account, clOrdID)
	return o, err == nil
}

// --- cancel ----------------------------------------------------------------

func (e *Exchange) CancelOrder(ctx context.Context, account types.AccountID, id types.OrderID) (types.Order, error) {
	e.mu.Lock()
	o, evs, err := e.cancel(ctx, account, id, types.CancelByUser)
	e.mu.Unlock()
	e.emit(evs)
	return o, err
}

func (e *Exchange) cancel(ctx context.Context, account types.AccountID, id types.OrderID, reason types.CancelReason) (types.Order, []types.Event, error) {
	var owner *book
	var live *types.Order
	for _, b := range e.books {
		if o := b.live[id]; o != nil {
			owner, live = b, o
			break
		}
	}
	if live == nil {
		o, err := orderByID(ctx, e.db, id)
		if err != nil {
			return types.Order{}, nil, ports.ErrNotFound
		}
		if o.AccountID != account {
			return types.Order{}, nil, ports.ErrNotFound
		}
		return o, nil, &ports.Error{Status: 409, Code: "final", Message: "委托已结束，不能撤单"}
	}
	if live.AccountID != account {
		return types.Order{}, nil, ports.ErrNotFound
	}
	var evs []types.Event
	if !e.reconciling && owner.sched.Symbol != "" {
		evs = append(evs, e.reconcile(ctx, owner, owner.sched)...)
		if live = owner.live[id]; live == nil {
			o, _ := orderByID(ctx, e.db, id)
			return o, evs, nil
		}
	}
	if owner.state.Phase == types.PhaseAuction && owner.state.PhaseEndsAt > 0 {
		deadline := owner.state.PhaseEndsAt - types.TS(e.opt.NoCancelLast/time.Millisecond)
		if e.now() >= deadline {
			return *live, nil, &ports.Error{Status: 409, Code: string(types.RejectNoCancelWindow), Message: "集合竞价结束前 1 分钟不可撤单"}
		}
	}
	if owner.state.Phase == types.PhaseHalted || owner.state.Phase == types.PhaseClosed {
		return *live, nil, &ports.Error{Status: 409, Code: string(types.RejectNotTrading), Message: "当前时段不能撤单"}
	}
	got, err := e.void(ctx, owner, []*types.Order{live}, reason, false)
	if err != nil {
		return types.Order{}, nil, err
	}
	evs = append(evs, got...)
	evs = append(evs, e.quote(owner)...)
	done, _ := orderByID(ctx, e.db, id)
	return done, evs, nil
}

func (e *Exchange) CancelAll(ctx context.Context, account types.AccountID, symbol types.SymbolCode) (int, error) {
	e.mu.Lock()
	n := 0
	var evs []types.Event
	var err error
	for _, b := range e.books {
		if symbol != "" && b.stock.Code != symbol {
			continue
		}
		var mine []*types.Order
		for _, o := range b.sorted(nil) {
			if o.AccountID == account {
				mine = append(mine, o)
			}
		}
		var got []types.Event
		got, err = e.void(ctx, b, mine, types.CancelByUser, false)
		evs = append(evs, got...)
		if err != nil {
			break
		}
		n += len(mine)
		if len(mine) > 0 {
			evs = append(evs, e.quote(b)...)
		}
	}
	e.mu.Unlock()
	e.emit(evs)
	return n, err
}

// void removes orders from the book and gives back what they had frozen.
// saveRelist keeps the ones whose owner asked to resubmit after a halt.
func (e *Exchange) void(ctx context.Context, b *book, orders []*types.Order, reason types.CancelReason, saveRelist bool) ([]types.Event, error) {
	if len(orders) == 0 {
		return nil, nil
	}
	now := e.now()
	err := store.Tx(ctx, e.db, func(tx *sql.Tx) error {
		for _, o := range orders {
			if err := e.led.ReleaseTx(tx, *o); err != nil {
				return err
			}
			o.Status = types.OrderCanceled
			o.CancelReason = reason
			o.UpdatedAt = now
			if err := updateOrder(tx, *o); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var evs []types.Event
	for _, o := range orders {
		if saveRelist && o.AutoRelist && o.Remaining() > 0 {
			cp := *o
			cp.Qty = o.Remaining()
			cp.Filled = 0
			cp.FilledAmount = 0
			cp.Fee = 0
			cp.Status = types.OrderNew
			cp.CancelReason = ""
			b.relist = append(b.relist, cp)
		}
		b.kernel.CancelOrder(kernelID(o.ID))
		delete(b.live, o.ID)
		evs = append(evs, b.event(now, types.EventOrder, *o))
	}
	return evs, nil
}

func (e *Exchange) quote(b *book) []types.Event {
	now := e.now()
	b.state.TS = now
	b.state.Last = b.lastPrice
	d := b.depth(10)
	d.TS = now
	ev := b.event(now, types.EventState, b.state)
	d.Seq = b.seq + 1
	return []types.Event{ev, b.event(now, types.EventDepth, d)}
}

// --- rollback --------------------------------------------------------------

type memSnap struct {
	live                       map[types.OrderID]*types.Order
	open, high, low, last      types.Cents
	volume                     types.Qty
	turnover                   types.Cents
	count                      int
	had                        bool
	sessionHalt, trip7, trip12 bool
	halt12Until, coolingUntil  time.Time
	tripDay                    string
	tripSession                types.SessionKind
}

func (e *Exchange) snapshot(b *book) memSnap {
	return memSnap{
		live: b.cloneLive(), open: b.open, high: b.high, low: b.low, last: b.lastPrice,
		volume: b.volume, turnover: b.turnover, count: b.tradeCount, had: b.hadTrades,
		sessionHalt: b.sessionHalt, trip7: b.trip7, trip12: b.trip12,
		halt12Until: b.halt12Until, coolingUntil: b.coolingUntil, tripDay: b.tripDay, tripSession: b.tripSession,
	}
}

func (e *Exchange) restore(b *book, s memSnap) {
	b.live = s.live
	b.open, b.high, b.low, b.lastPrice = s.open, s.high, s.low, s.last
	b.volume, b.turnover, b.tradeCount, b.hadTrades = s.volume, s.turnover, s.count, s.had
	b.state.Last = s.last
	b.sessionHalt, b.trip7, b.trip12 = s.sessionHalt, s.trip7, s.trip12
	b.halt12Until, b.coolingUntil = s.halt12Until, s.coolingUntil
	b.tripDay, b.tripSession = s.tripDay, s.tripSession
	if b.state.Phase == types.PhaseContinuous || b.state.Phase == types.PhaseBreak {
		if err := b.loadKernel(); err != nil {
			log.Printf("engine: rebuild %s book: %v", b.stock.Code, err)
			b.resetKernel()
		}
		return
	}
	b.resetKernel()
}
