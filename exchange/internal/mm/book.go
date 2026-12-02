package mm

import (
	"context"
	"fmt"
	"math"
	"time"

	"esm/exchange/pkg/types"
)

// Quote modes, as stored in mm_quotes.mode (doc 5.4).
const (
	modeTwoSided   = "two_sided"
	modeReduceOnly = "reduce_only" // only the side that brings inventory back toward target
	modeProtect    = "protect"     // at the inventory limit: no active quoting
	modeOff        = "off"         // nothing may be quoted (closed, break, halted, no RP)
)

// retryBackoff is how long a refused order or cancel is left alone.
const retryBackoff = 5 * time.Second

// book is the market maker's view of one symbol. It is only touched from the
// goroutine that runs Service.Run.
type book struct {
	symbol  types.SymbolCode
	account types.AccountID

	state     types.SymbolState
	haveState bool
	sessKey   string    // trading day + session of state
	sessStart time.Time // when this session was first seen open for orders
	resumeDay string    // trading day on which a halt was seen to end

	last    types.Cents // last trade price seen on the bus
	lastKey string      // session that trade belongs to
	tradeMS []int64     // trade times inside the kappa window, oldest first

	rps map[string]types.ReferencePrice // newest published RP per session key
	rp  types.Cents                     // RP the resting quotes were priced on
	// repriceAll voids the minimum quote lifetime once: the reference price
	// changed, so every resting quote is stale by rule, not by choice.
	repriceAll bool

	lowSince time.Time // since when inventory has been under the top-up trigger

	snap     types.MMQuote
	haveSnap bool

	placeRetryAt  map[types.Side]time.Time
	cancelRetryAt map[types.OrderID]time.Time
}

func newBook(symbol types.SymbolCode) *book {
	return &book{
		symbol:        symbol,
		account:       types.AccountID(types.AccountMMPrefix + string(symbol)),
		rps:           map[string]types.ReferencePrice{},
		placeRetryAt:  map[types.Side]time.Time{},
		cancelRetryAt: map[types.OrderID]time.Time{},
	}
}

func sessionKey(day string, session types.SessionKind) string { return day + "/" + string(session) }

// quotablePhase: orders are accepted only in continuous trading and call auctions.
func quotablePhase(p types.Phase) bool {
	return p == types.PhaseContinuous || p == types.PhaseAuction
}

func (b *book) applyState(st types.SymbolState, now time.Time) {
	if b.haveState && st.TS < b.state.TS {
		return
	}
	if key := sessionKey(st.TradingDay, st.Session); key != b.sessKey {
		b.sessKey = key
		b.sessStart = time.Time{}
		for k, rp := range b.rps {
			if rp.TradingDay < st.TradingDay {
				delete(b.rps, k)
			}
		}
	}
	if quotablePhase(st.Phase) {
		leavingHalt := b.haveState && b.state.Phase == types.PhaseHalted
		// Leaving a halt (match end countdown, manual resume, etc.) widens
		// sigma once and forces a full quote refresh against the new mid.
		if leavingHalt || st.Session == types.SessionResult {
			b.resumeDay = st.TradingDay
		}
		if leavingHalt {
			b.repriceAll = true
		}
		if b.sessStart.IsZero() {
			b.sessStart = now
		}
	}
	b.state, b.haveState = st, true
}

func (b *book) applyRP(rp types.ReferencePrice) {
	key := sessionKey(rp.TradingDay, rp.Session)
	if old, ok := b.rps[key]; ok && (old.Source.Version > rp.Source.Version || old.PublishedAt > rp.PublishedAt) {
		return
	}
	if old, ok := b.rps[key]; ok && old.RP != rp.RP {
		b.repriceAll = true
	}
	if rp.Source.Kind == "resume_reprice" {
		b.repriceAll = true
		b.resumeDay = rp.TradingDay
	}
	b.rps[key] = rp
}

func (b *book) applyTrade(t types.Trade, now time.Time, window time.Duration) {
	if t.Price > 0 {
		b.last, b.lastKey = t.Price, sessionKey(t.TradingDay, t.Session)
	}
	ts := int64(t.TS)
	if ts <= 0 {
		ts = now.UnixMilli()
	}
	b.tradeMS = append(b.tradeMS, ts)
	b.pruneTrades(now, window)
}

func (b *book) pruneTrades(now time.Time, window time.Duration) {
	cut := now.Add(-window).UnixMilli()
	i := 0
	for i < len(b.tradeMS) && b.tradeMS[i] <= cut {
		i++
	}
	b.tradeMS = b.tradeMS[i:]
}

// lastPrice is the last trade price of the current session, 0 if none: a
// print from before the reference price was reset must not pull the mid.
func (b *book) lastPrice() types.Cents {
	if b.last > 0 && b.lastKey == b.sessKey {
		return b.last
	}
	return b.state.Last
}

// reference returns the RP to quote around and the price band. The engine's
// state is authoritative; a published RP for the same session that is newer
// than the state is adopted right away.
func (s *Service) reference(b *book, stock types.Stock) (rp, lo, hi types.Cents) {
	st := b.state
	rp, lo, hi = st.RP, st.LimitDown, st.LimitUp
	if ev, ok := b.rps[b.sessKey]; ok && ev.RP > 0 && ev.RP != rp && (rp <= 0 || ev.PublishedAt > st.TS) {
		rp, lo, hi = ev.RP, 0, 0
	}
	if rp > 0 && (lo <= 0 || hi <= 0) {
		lo, hi = types.PriceBand(rp, s.cal.limitPct(stock))
	}
	return rp, lo, hi
}

type sidePlan struct {
	allowed bool
	passive bool        // protect mode: what rests stays, nothing is repriced
	price   types.Cents // model price
	qty     types.Qty   // quantity to keep resting
	maxQty  types.Qty   // hard cap from the inventory limit / shares held
}

type plan struct {
	mode      string
	bid, ask  sidePlan
	lo, hi    types.Cents
	inventory types.Qty
	noCancel  bool // last minute of a call auction
	model     quoteOutput
}

func (p *plan) side(s types.Side) sidePlan {
	if s == types.Buy {
		return p.bid
	}
	return p.ask
}

// target is the neutral inventory. The doc is inconsistent here (50% of the
// float = 3,000 vs. an initial 4,000 with a 480 limit); the requirements
// analysis (#11) settles on the market maker's listing allotment.
func (s *Service) target(stock types.Stock) types.Qty {
	if stock.MMInventory > 0 {
		return stock.MMInventory
	}
	return types.Qty(math.Round(s.p.TargetInventoryPctOfFloat / 100 * float64(stock.FloatShares)))
}

func pctOf(pct float64, shares types.Qty) types.Qty {
	return types.Qty(math.Floor(pct/100*float64(shares) + 1e-9))
}

func (s *Service) canQuote(b *book, stock types.Stock) bool {
	return b.haveState && stock.Status != types.StockDelisted && quotablePhase(b.state.Phase)
}

func (s *Service) sigma(b *book) float64 {
	sigma := realizedSigma(s.closes.before(b.symbol, b.state.TradingDay), s.p.SigmaWindowDays, s.p.SigmaFloor, s.p.SigmaCap)
	if b.resumeDay != "" && b.resumeDay == b.state.TradingDay && s.p.SigmaResumeMultiplier > 0 {
		sigma = math.Min(s.p.SigmaCap, sigma*s.p.SigmaResumeMultiplier)
	}
	return sigma
}

func (s *Service) plan(b *book, stock types.Stock, pos types.Position, now time.Time) plan {
	pl := plan{mode: modeOff, inventory: pos.Qty}
	st := b.state
	rp, lo, hi := s.reference(b, stock)
	if !s.canQuote(b, stock) || rp <= 0 {
		return pl
	}
	pl.lo, pl.hi = lo, hi

	limit := pctOf(s.p.InventoryLimitPctOfFloat, stock.FloatShares)
	q := pos.Qty - s.target(stock)
	absQ := q
	if absQ < 0 {
		absQ = -absQ
	}
	switch {
	case absQ >= limit:
		pl.mode = modeProtect
	case float64(absQ) >= s.p.WarnRatio*float64(limit):
		pl.mode = modeReduceOnly
	default:
		pl.mode = modeTwoSided
	}
	pl.bid.allowed = pl.mode == modeTwoSided || q < 0
	pl.ask.allowed = pl.mode == modeTwoSided || q > 0
	pl.bid.passive = pl.mode == modeProtect
	pl.ask.passive = pl.mode == modeProtect

	var left time.Duration
	if st.PhaseEndsAt > 0 {
		left = time.Duration(int64(st.PhaseEndsAt)-now.UnixMilli()) * time.Millisecond
	}
	// No buying shortly before a halt (doc 5.4: 不得在停牌前 5 分钟加仓). The
	// market maker cannot see the match schedule, so it treats the scheduled
	// end of every continuous phase, and the whole closing auction, as a
	// possible halt: a pre-match halt starts at one of those boundaries.
	noAdd := time.Duration(s.p.NoAddBeforeHaltSeconds) * time.Second
	beforeEnd := st.Phase == types.PhaseContinuous && st.PhaseEndsAt > 0 && left <= noAdd
	closing := st.Phase == types.PhaseAuction && st.AuctionKind == types.AuctionClose
	if noAdd > 0 && (beforeEnd || closing) {
		pl.bid.allowed = false
		if pl.mode == modeTwoSided {
			pl.mode = modeReduceOnly
		}
	}
	pl.noCancel = st.Phase == types.PhaseAuction && st.PhaseEndsAt > 0 && left <= s.cal.auctionNoCancel

	// A fill may take inventory to the limit but never past it, and the ask
	// can only offer shares the account holds. Quote all of that headroom —
	// the configured minimum is a floor the headroom usually exceeds — but
	// never more than one order may carry.
	floor := s.p.quoteQty(stock.Status)
	pl.bid.maxQty = maxQty(limit-q, 0)
	pl.ask.maxQty = maxQty(minQty(limit+q, pos.Qty), 0)
	pl.bid.qty = quoteSize(pl.bid.maxQty, floor, s.maxOrder)
	pl.ask.qty = quoteSize(pl.ask.maxQty, floor, s.maxOrder)

	remain, total := s.cal.remaining(now, st.Session, b.sessStart)
	tau := 0.0
	if total > 0 {
		tau = math.Max(0, math.Min(1, float64(remain)/float64(total)))
	}
	closeProgress := 0.0
	if w := time.Duration(s.p.NeutralizeBeforeCloseMinutes) * time.Minute; w > 0 && remain < w {
		closeProgress = 1 - float64(remain)/float64(w)
	}
	b.pruneTrades(now, s.kappaWindow())

	pl.model = computeQuote(quoteInput{
		RP:            rp,
		Last:          b.lastPrice(),
		Q:             float64(q),
		Limit:         float64(limit),
		WeightRP:      s.p.MidWeightRP,
		WeightLast:    s.p.MidWeightLast,
		Gamma:         s.p.gamma(stock.Grade),
		Sigma:         s.sigma(b),
		Tau:           tau,
		Kappa:         float64(len(b.tradeMS)),
		MaxSpreadPct:  s.p.maxSpreadPct(stock.Grade),
		CloseProgress: closeProgress,
		Tick:          stock.TickSize,
		Lo:            lo,
		Hi:            hi,
	})
	pl.bid.price, pl.ask.price = pl.model.Bid, pl.model.Ask
	return pl
}

// quoteSize is how many shares to rest on a side: the whole headroom the
// inventory limit leaves, at least the configured minimum when that fits,
// and never above the single-order cap.
func quoteSize(headroom, floor, maxOrder types.Qty) types.Qty {
	if headroom <= 0 {
		return 0
	}
	q := headroom
	if maxOrder > 0 && q > maxOrder {
		q = maxOrder
	}
	if q < floor && headroom >= floor && (maxOrder <= 0 || maxOrder >= floor) {
		q = floor
	}
	return q
}

func minQty(a, b types.Qty) types.Qty {
	if a < b {
		return a
	}
	return b
}

func maxQty(a, b types.Qty) types.Qty {
	if a > b {
		return a
	}
	return b
}

func inBand(price, lo, hi types.Cents) bool {
	return price > 0 && (lo <= 0 || price >= lo) && (hi <= 0 || price <= hi)
}

// crosses reports whether a resting order on `side` would trade against a
// quote at oppPrice on the other side.
func crosses(side types.Side, price, oppPrice types.Cents) bool {
	if oppPrice <= 0 {
		return false
	}
	if side == types.Buy {
		return price >= oppPrice
	}
	return price <= oppPrice
}

func restingQty(orders []types.Order) (q types.Qty) {
	for _, o := range orders {
		q += o.Remaining()
	}
	return q
}

// triage splits the resting orders of one side into those that stay and those
// to cancel. A quote is pulled before its minimum lifetime only when a rule
// requires it: the side is no longer allowed, the reference price changed, it
// left the price band, or it would trade against the market maker's own new
// quote. Otherwise a stale quote waits out its lifetime (doc 5.5 报价存续).
func (s *Service) triage(b *book, side types.Side, pl *plan, open []types.Order, now time.Time) (keep, cancel []types.Order) {
	sp, opp := pl.side(side), pl.side(side.Opposite())
	lifetime := int64(s.p.MinQuoteLifetimeSeconds) * 1000
	for _, o := range open {
		if o.Side != side || o.Symbol != b.symbol || !o.Status.Open() || o.Remaining() <= 0 {
			continue
		}
		age := now.UnixMilli() - int64(o.CreatedAt)
		mustGo := !sp.allowed || b.repriceAll || !inBand(o.Price, pl.lo, pl.hi) ||
			(opp.allowed && crosses(side, o.Price, opp.price))
		stale := !sp.passive && o.Price != sp.price && age >= lifetime
		if (mustGo || stale) && !pl.noCancel && !now.Before(b.cancelRetryAt[o.ID]) {
			cancel = append(cancel, o)
		} else {
			keep = append(keep, o)
		}
	}
	if len(keep) > 0 && sp.allowed && !pl.noCancel && restingQty(keep) > sp.maxQty {
		var held []types.Order
		for _, o := range keep {
			if now.Before(b.cancelRetryAt[o.ID]) {
				held = append(held, o)
			} else {
				cancel = append(cancel, o)
			}
		}
		keep = held
	}
	return keep, cancel
}

// cancelOrders cancels what triage chose and returns the orders that are
// still in the book because the exchange refused.
func (s *Service) cancelOrders(ctx context.Context, b *book, orders []types.Order, now time.Time) (still []types.Order) {
	for _, o := range orders {
		got, err := s.mm.CancelOrder(ctx, b.account, o.ID)
		if err == nil && !got.Status.Open() {
			delete(b.cancelRetryAt, o.ID)
			continue
		}
		b.cancelRetryAt[o.ID] = now.Add(retryBackoff)
		s.logOnce("cancel/"+string(b.symbol), fmt.Sprintf("mm %s: cancel of order %d refused: %v", b.symbol, o.ID, err))
		still = append(still, o)
	}
	return still
}

// place tops the side up to its planned quantity and returns the new order
// if it rests.
func (s *Service) place(ctx context.Context, b *book, side types.Side, pl *plan, own, ownOpposite []types.Order, now time.Time) (types.Order, bool) {
	sp := pl.side(side)
	if !sp.allowed || !inBand(sp.price, pl.lo, pl.hi) || now.Before(b.placeRetryAt[side]) {
		return types.Order{}, false
	}
	if sp.passive {
		return types.Order{}, false // protect: what already rests may be hit, nothing new is sent
	}
	rest := restingQty(own)
	need := minQty(sp.qty-rest, sp.maxQty-rest)
	if need <= 0 {
		return types.Order{}, false
	}
	for _, o := range ownOpposite {
		if crosses(side, sp.price, o.Price) {
			return types.Order{}, false // would self-trade; wait until that order is gone
		}
	}
	s.seq++
	o, err := s.mm.PlaceOrder(ctx, types.NewOrderRequest{
		ClOrdID:   fmt.Sprintf("mm-%d-%d", s.startMS, s.seq),
		AccountID: b.account,
		Symbol:    b.symbol,
		Side:      side,
		Type:      types.Limit,
		Price:     sp.price,
		Qty:       need,
	})
	switch {
	case err != nil:
		b.placeRetryAt[side] = now.Add(retryBackoff)
		s.logOnce("place/"+string(b.symbol)+"/"+string(side), fmt.Sprintf("mm %s: %s order failed: %v", b.symbol, side, err))
	case o.Status == types.OrderRejected:
		b.placeRetryAt[side] = now.Add(retryBackoff)
		s.logOnce("place/"+string(b.symbol)+"/"+string(side), fmt.Sprintf("mm %s: %s order rejected: %s %s", b.symbol, side, o.RejectCode, o.RejectDetail))
	case o.Status.Open() && o.Remaining() > 0:
		return o, true
	}
	return types.Order{}, false
}

// checkTopUp asks for a reserve transfer once inventory has stayed below the
// trigger for the configured time (doc 5.4 库存补充机制). The exchange enforces
// the size per transfer and the daily cap. Returns true if shares arrived.
func (s *Service) checkTopUp(ctx context.Context, b *book, stock types.Stock, pos types.Position, now time.Time) bool {
	trigger := pctOf(s.p.ReserveTopUp.TriggerNetSoldPctOfFloat, stock.FloatShares)
	wait := time.Duration(s.p.ReserveTopUp.TriggerMinutes) * time.Minute
	if trigger <= 0 || !s.canQuote(b, stock) || s.target(stock)-pos.Qty <= trigger {
		b.lowSince = time.Time{}
		return false
	}
	if b.lowSince.IsZero() {
		b.lowSince = now
	}
	if now.Sub(b.lowSince) < wait {
		return false
	}
	b.lowSince = now // the next request needs another full window
	granted, err := s.mm.RequestReserveTopUp(ctx, b.symbol)
	if err != nil || granted <= 0 {
		s.logOnce("topup/"+string(b.symbol), fmt.Sprintf("mm %s: reserve top-up not granted (inventory %d): %v", b.symbol, pos.Qty, err))
		return false
	}
	s.logOnce("topup/"+string(b.symbol), fmt.Sprintf("mm %s: reserve top-up of %d shares at inventory %d", b.symbol, granted, pos.Qty))
	return true
}

// reconcile brings the market maker's orders for one symbol in line with the
// model and records the resulting quote.
func (s *Service) reconcile(ctx context.Context, b *book) {
	defer s.note(b.symbol)
	stock, ok := s.mm.Stock(b.symbol)
	if !ok {
		return
	}
	now := s.deps.Clock.Now()
	if st, ok := s.mm.State(b.symbol); ok {
		b.applyState(st, now)
	}
	if !b.haveState {
		return
	}
	pos, err := s.mm.Inventory(ctx, b.symbol)
	if err != nil {
		s.logOnce("inventory/"+string(b.symbol), fmt.Sprintf("mm %s: inventory unavailable, not quoting: %v", b.symbol, err))
		return
	}
	if s.checkTopUp(ctx, b, stock, pos, now) {
		if p2, err := s.mm.Inventory(ctx, b.symbol); err == nil {
			pos = p2
		}
	}
	open, err := s.mm.OpenOrders(ctx, b.account, b.symbol)
	if err != nil {
		s.logOnce("orders/"+string(b.symbol), fmt.Sprintf("mm %s: open orders unavailable, not quoting: %v", b.symbol, err))
		return
	}
	live := map[types.OrderID]bool{}
	for _, o := range open {
		live[o.ID] = true
	}
	for id := range b.cancelRetryAt {
		if !live[id] {
			delete(b.cancelRetryAt, id)
		}
	}

	pl := s.plan(b, stock, pos, now)
	if rp, _, _ := s.reference(b, stock); rp != b.rp {
		b.repriceAll = b.rp > 0
		b.rp = rp
	}

	bids, cancelBids := s.triage(b, types.Buy, &pl, open, now)
	asks, cancelAsks := s.triage(b, types.Sell, &pl, open, now)
	bids = append(bids, s.cancelOrders(ctx, b, cancelBids, now)...)
	asks = append(asks, s.cancelOrders(ctx, b, cancelAsks, now)...)
	b.repriceAll = false

	if o, ok := s.place(ctx, b, types.Buy, &pl, bids, asks, now); ok {
		bids = append(bids, o)
	}
	if o, ok := s.place(ctx, b, types.Sell, &pl, asks, bids, now); ok {
		asks = append(asks, o)
	}

	q := types.MMQuote{Symbol: b.symbol, Inventory: pl.inventory, Mode: pl.mode, TS: types.TS(now.UnixMilli())}
	for _, o := range bids {
		if o.Price > q.Bid {
			q.Bid = o.Price
		}
		q.BidQty += o.Remaining()
	}
	for _, o := range asks {
		if q.Ask == 0 || o.Price < q.Ask {
			q.Ask = o.Price
		}
		q.AskQty += o.Remaining()
	}
	s.record(ctx, b, q)
}

// record publishes and stores the quote when it differs from the last one.
func (s *Service) record(ctx context.Context, b *book, q types.MMQuote) {
	if b.haveSnap {
		prev := b.snap
		prev.TS = q.TS
		if prev == q {
			return
		}
	}
	b.snap, b.haveSnap = q, true
	if err := s.quotes.save(ctx, q); err != nil {
		s.logOnce("store/"+string(b.symbol), fmt.Sprintf("mm %s: writing mm_quotes failed: %v", b.symbol, err))
	}
	s.deps.Bus.Publish(types.Event{Type: types.EventMMQuote, Symbol: b.symbol, TS: q.TS, Payload: q})
}
