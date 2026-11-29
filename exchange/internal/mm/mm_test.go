package mm

import (
	"context"
	"database/sql"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"esm/exchange/internal/bus"
	"esm/exchange/internal/clock"
	"esm/exchange/internal/store"
	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

func testConfigDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	dir := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", "config"))
	if _, err := os.Stat(filepath.Join(dir, "market.json")); err != nil {
		t.Fatal(err)
	}
	return dir
}

// fakeMM is the stand-in for the exchange. Like the real MMClient it ignores
// the account argument and books everything on mm_<symbol>.
type fakeMM struct {
	mu     sync.Mutex
	clk    *clock.Manual
	stocks map[types.SymbolCode]types.Stock
	states map[types.SymbolCode]types.SymbolState
	pos    map[types.SymbolCode]types.Position
	orders map[types.OrderID]types.Order
	nextID types.OrderID

	reject     types.RejectCode
	placeErr   error
	ordersErr  error
	invErr     error
	topUpGrant types.Qty
	topUpErr   error
	topUps     int
	accounts   []types.AccountID
	ops        int
}

func newFake(clk *clock.Manual) *fakeMM {
	f := &fakeMM{
		clk:        clk,
		stocks:     map[types.SymbolCode]types.Stock{},
		states:     map[types.SymbolCode]types.SymbolState{},
		pos:        map[types.SymbolCode]types.Position{},
		orders:     map[types.OrderID]types.Order{},
		topUpGrant: 300,
	}
	f.stocks["100001"] = types.Stock{
		Code: "100001", Name: "BIN", Status: types.StockNormal,
		FloatShares: 6000, MMInventory: 4000, TickSize: 1, LimitPct: 20,
	}
	f.pos["100001"] = types.Position{AccountID: "mm_100001", Symbol: "100001", Qty: 4000}
	f.states["100001"] = types.SymbolState{
		Symbol: "100001", TradingDay: "2026-11-29", Session: types.SessionMain,
		Phase: types.PhaseContinuous, RP: 10000, LimitDown: 8000, LimitUp: 12000,
		TS: 1,
	}
	return f
}

func (f *fakeMM) PlaceOrder(_ context.Context, req types.NewOrderRequest) (types.Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops++
	f.accounts = append(f.accounts, req.AccountID)
	if f.placeErr != nil {
		return types.Order{}, f.placeErr
	}
	if f.reject != "" {
		return types.Order{Status: types.OrderRejected, RejectCode: f.reject, Symbol: req.Symbol, Side: req.Side}, nil
	}
	f.nextID++
	now := types.TS(f.clk.Now().UnixMilli())
	o := types.Order{
		ID: f.nextID, ClOrdID: req.ClOrdID,
		AccountID: types.AccountID(types.AccountMMPrefix + string(req.Symbol)),
		Symbol:    req.Symbol, Side: req.Side, Type: req.Type,
		Price: req.Price, Qty: req.Qty, Status: types.OrderNew,
		CreatedAt: now, UpdatedAt: now,
	}
	f.orders[o.ID] = o
	return o, nil
}

func (f *fakeMM) CancelOrder(_ context.Context, account types.AccountID, id types.OrderID) (types.Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops++
	f.accounts = append(f.accounts, account)
	o, ok := f.orders[id]
	if !ok {
		return types.Order{}, errMissing
	}
	o.Status = types.OrderCanceled
	o.CancelReason = types.CancelByUser
	f.orders[id] = o
	return o, nil
}

func (f *fakeMM) CancelAll(_ context.Context, account types.AccountID, symbol types.SymbolCode) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops++
	f.accounts = append(f.accounts, account)
	n := 0
	for id, o := range f.orders {
		if o.Symbol == symbol && o.Status.Open() {
			o.Status = types.OrderCanceled
			f.orders[id] = o
			n++
		}
	}
	return n, nil
}

func (f *fakeMM) GetOrder(_ context.Context, _ types.AccountID, id types.OrderID) (types.Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops++
	o, ok := f.orders[id]
	if !ok {
		return types.Order{}, errMissing
	}
	return o, nil
}

func (f *fakeMM) OpenOrders(_ context.Context, _ types.AccountID, symbol types.SymbolCode) ([]types.Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops++
	if f.ordersErr != nil {
		return nil, f.ordersErr
	}
	var out []types.Order
	for _, o := range f.orders {
		if o.Symbol == symbol && o.Status.Open() {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeMM) Stocks() []types.Stock {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops++
	out := make([]types.Stock, 0, len(f.stocks))
	for _, s := range f.stocks {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out
}

func (f *fakeMM) Stock(symbol types.SymbolCode) (types.Stock, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops++
	s, ok := f.stocks[symbol]
	return s, ok
}

func (f *fakeMM) State(symbol types.SymbolCode) (types.SymbolState, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops++
	s, ok := f.states[symbol]
	return s, ok
}

func (f *fakeMM) Depth(types.SymbolCode, int) (types.DepthSnapshot, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops++
	return types.DepthSnapshot{}, false
}

func (f *fakeMM) Inventory(_ context.Context, symbol types.SymbolCode) (types.Position, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops++
	if f.invErr != nil {
		return types.Position{}, f.invErr
	}
	p, ok := f.pos[symbol]
	if !ok {
		return types.Position{}, errMissing
	}
	return p, nil
}

func (f *fakeMM) RequestReserveTopUp(_ context.Context, symbol types.SymbolCode) (types.Qty, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops++
	f.topUps++
	if f.topUpErr != nil {
		return 0, f.topUpErr
	}
	if f.topUpGrant <= 0 {
		return 0, nil
	}
	p := f.pos[symbol]
	p.Qty += f.topUpGrant
	f.pos[symbol] = p
	return f.topUpGrant, nil
}

func (f *fakeMM) open(symbol types.SymbolCode) (buy, sell []types.Order) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, o := range f.orders {
		if o.Symbol != symbol || !o.Status.Open() {
			continue
		}
		if o.Side == types.Buy {
			buy = append(buy, o)
		} else {
			sell = append(sell, o)
		}
	}
	return buy, sell
}

// fill models a trade against one of the market maker's orders and the
// resulting inventory change. The caller publishes the trade on the bus.
func (f *fakeMM) fill(id types.OrderID, qty types.Qty) types.Order {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := f.orders[id]
	o.Filled += qty
	o.Status = types.OrderPartiallyFilled
	if o.Filled >= o.Qty {
		o.Filled = o.Qty
		o.Status = types.OrderFilled
	}
	f.orders[id] = o
	p := f.pos[o.Symbol]
	if o.Side == types.Sell {
		p.Qty -= qty
	} else {
		p.Qty += qty
	}
	f.pos[o.Symbol] = p
	return o
}

type errString string

func (e errString) Error() string { return string(e) }

const errMissing errString = "not found"

var _ ports.MMClient = (*fakeMM)(nil)

type harness struct {
	t         *testing.T
	clk       *clock.Manual
	bus       *bus.Bus
	db        *sql.DB
	mm        *fakeMM
	svc       *Service
	events    <-chan types.Event
	cancelSub func()
	cancel    context.CancelFunc
	done      chan error
	n         int64
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	clk := clock.NewManual(time.Date(2026, 11, 29, 10, 0, 0, 0, clock.Shanghai))
	db, err := store.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	events, cancelSub := b.Subscribe("test-mm", 256, types.EventMMQuote)
	f := newFake(clk)
	svc := New(ports.Deps{
		Clock: clk, Bus: b, MM: f, DB: db,
		ConfigDir: testConfigDir(t), DataDir: t.TempDir(),
	})
	svc.reconciled = make(chan types.SymbolCode, 64)
	h := &harness{t: t, clk: clk, bus: b, db: db, mm: f, svc: svc, events: events, cancelSub: cancelSub}
	t.Cleanup(h.stop)
	return h
}

func (h *harness) start() {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.done = make(chan error, 1)
	go func() { h.done <- h.svc.Run(ctx) }()
}

// finish stops the service and waits for it, leaving the database open.
func (h *harness) finish() {
	h.t.Helper()
	if h.cancel == nil {
		return
	}
	h.cancel()
	h.cancel = nil
	select {
	case err := <-h.done:
		if err != nil {
			h.t.Errorf("Run: %v", err)
		}
	case <-time.After(3 * time.Second):
		h.t.Errorf("shutdown did not return")
	}
}

func (h *harness) stop() {
	h.t.Helper()
	h.finish()
	if h.db != nil {
		h.db.Close()
		h.db = nil
	}
	if h.cancelSub != nil {
		h.cancelSub()
		h.cancelSub = nil
	}
}

func (h *harness) waitQuote(pred func(types.MMQuote) bool) types.MMQuote {
	h.t.Helper()
	dead := time.After(3 * time.Second)
	for {
		select {
		case e, ok := <-h.events:
			if !ok {
				h.t.Fatal("quote subscription dropped")
			}
			q, ok := e.Payload.(types.MMQuote)
			if !ok || (pred != nil && !pred(q)) {
				continue
			}
			return q
		case <-dead:
			h.t.Fatal("timed out waiting for a quote")
		}
	}
	return types.MMQuote{}
}

func (h *harness) drain() {
	for {
		select {
		case <-h.svc.reconciled:
		default:
			return
		}
	}
}

func (h *harness) waitPass() {
	h.t.Helper()
	select {
	case <-h.svc.reconciled:
	case <-time.After(3 * time.Second):
		h.t.Fatal("timed out waiting for a reconcile pass")
	}
}

// setState stores what the exchange reports and publishes it.
func (h *harness) setState(st types.SymbolState) {
	h.t.Helper()
	h.mm.mu.Lock()
	h.n++
	if st.TS == 0 {
		st.TS = types.TS(h.clk.Now().UnixMilli()) + types.TS(h.n)
	}
	h.mm.states[st.Symbol] = st
	h.mm.mu.Unlock()
	h.drain()
	h.bus.Publish(types.Event{Type: types.EventState, Symbol: st.Symbol, TS: st.TS, Payload: st})
	h.waitPass()
}

func (h *harness) state() types.SymbolState {
	h.mm.mu.Lock()
	defer h.mm.mu.Unlock()
	st := h.mm.states["100001"]
	st.TS = 0
	return st
}

func (h *harness) rows() []types.MMQuote {
	h.t.Helper()
	q, err := h.db.Query(`SELECT symbol, ts_ms, bid_cents, ask_cents, bid_qty, ask_qty, inventory, mode
		FROM mm_quotes ORDER BY ts_ms`)
	if err != nil {
		h.t.Fatal(err)
	}
	defer q.Close()
	var out []types.MMQuote
	for q.Next() {
		var m types.MMQuote
		var sym string
		var ts, bid, ask, bq, aq, inv int64
		if err := q.Scan(&sym, &ts, &bid, &ask, &bq, &aq, &inv, &m.Mode); err != nil {
			h.t.Fatal(err)
		}
		m.Symbol, m.TS = types.SymbolCode(sym), types.TS(ts)
		m.Bid, m.Ask = types.Cents(bid), types.Cents(ask)
		m.BidQty, m.AskQty, m.Inventory = types.Qty(bq), types.Qty(aq), types.Qty(inv)
		out = append(out, m)
	}
	return out
}

func qtyOf(orders []types.Order) (q types.Qty) {
	for _, o := range orders {
		q += o.Remaining()
	}
	return q
}

func TestQuotesBothSidesWhenBINIsOpen(t *testing.T) {
	h := newHarness(t)
	h.start()
	q := h.waitQuote(nil)

	if q.Symbol != "100001" || q.Mode != modeTwoSided || q.Inventory != 4000 {
		t.Fatalf("quote %+v", q)
	}
	// No trades yet, so the spread sits on the grade-B cap: 100 ± 1.5%.
	if q.Bid != 9850 || q.Ask != 10150 || q.BidQty != 480 || q.AskQty != 480 {
		t.Fatalf("quote bid %s×%d ask %s×%d, want 98.50×480 / 101.50×480", q.Bid, q.BidQty, q.Ask, q.AskQty)
	}
	buy, sell := h.mm.open("100001")
	if len(buy) != 1 || len(sell) != 1 {
		t.Fatalf("orders buy %d sell %d", len(buy), len(sell))
	}
	for _, o := range append(buy, sell...) {
		if o.AccountID != "mm_100001" || o.Type != types.Limit || len(o.ClOrdID) < 3 || o.ClOrdID[:3] != "mm-" {
			t.Fatalf("order %+v", o)
		}
	}
	h.mm.mu.Lock()
	accounts := append([]types.AccountID(nil), h.mm.accounts...)
	h.mm.mu.Unlock()
	for _, id := range accounts {
		if id != "mm_100001" {
			t.Fatalf("order sent for account %s, want mm_100001", id)
		}
	}
	rows := h.rows()
	if len(rows) != 1 || rows[0].Mode != modeTwoSided || rows[0].Bid != 9850 {
		t.Fatalf("mm_quotes %+v", rows)
	}
}

func TestPullsQuotesOutsideContinuousTrading(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.waitQuote(func(q types.MMQuote) bool { return q.Mode == modeTwoSided })

	for _, phase := range []types.Phase{types.PhaseHalted, types.PhaseContinuous, types.PhaseBreak, types.PhaseContinuous, types.PhaseClosed} {
		h.clk.Advance(time.Millisecond)
		st := h.state()
		st.Phase = phase
		h.setState(st)
		want := modeTwoSided
		if !quotablePhase(phase) {
			want = modeOff
		}
		q := h.waitQuote(func(q types.MMQuote) bool { return q.Mode == want })
		buy, sell := h.mm.open("100001")
		if want == modeOff {
			if len(buy)+len(sell) != 0 || q.BidQty != 0 || q.AskQty != 0 {
				t.Fatalf("phase %s: quotes still resting (%+v)", phase, q)
			}
		} else if q.Bid != 9850 || q.Ask != 10150 {
			t.Fatalf("phase %s: requote %+v", phase, q)
		}
	}

	// Delisted: nothing is quoted even though the phase is continuous. The
	// snapshot stays "off", which is already what the close left behind.
	h.clk.Advance(time.Millisecond)
	h.mm.mu.Lock()
	stock := h.mm.stocks["100001"]
	stock.Status = types.StockDelisted
	h.mm.stocks["100001"] = stock
	h.mm.mu.Unlock()
	st := h.state()
	st.Phase = types.PhaseContinuous
	h.setState(st)
	if buy, sell := h.mm.open("100001"); len(buy)+len(sell) != 0 || h.svc.books["100001"].snap.Mode != modeOff {
		t.Fatal("delisted symbol was quoted")
	}

	modes := make([]string, 0)
	for _, row := range h.rows() {
		modes = append(modes, row.Mode)
	}
	want := []string{modeTwoSided, modeOff, modeTwoSided, modeOff, modeTwoSided, modeOff}
	if len(modes) != len(want) {
		t.Fatalf("mm_quotes modes %v, want %v", modes, want)
	}
	for i := range want {
		if modes[i] != want[i] {
			t.Fatalf("mm_quotes modes %v, want %v", modes, want)
		}
	}
}

func TestRepricesImmediatelyWhenTheReferencePriceChanges(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.waitQuote(nil)

	st := h.state()
	st.RP = 10200
	st.LimitDown, st.LimitUp = 8160, 12240
	h.setState(st)
	q := h.waitQuote(func(q types.MMQuote) bool { return q.Bid != 9850 })
	// 102 ± 1.5%, still inside the new band, and sooner than the 30s lifetime.
	if q.Bid != 10047 || q.Ask != 10353 {
		t.Fatalf("quote %s/%s, want 100.47/103.53", q.Bid, q.Ask)
	}
}

func TestAQuoteRestsForItsMinimumLife(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.waitQuote(nil)
	h.drain()

	// A one-yuan print moves the mid, but not through the resting quote, and the
	// quote is under 30s old. (A print that would make the two sides cross is
	// pulled at once: resting through your own new quote is a self-trade.)
	h.bus.Publish(types.Event{Type: types.EventTrade, Symbol: "100001", Payload: types.Trade{
		Symbol: "100001", Price: 10100, Qty: 1, TakerSide: types.Buy,
		TradingDay: "2026-11-29", Session: types.SessionMain, TS: types.TS(h.clk.Now().UnixMilli()),
	}})
	h.waitPass()
	buy, sell := h.mm.open("100001")
	if len(buy) != 1 || buy[0].Price != 9850 || len(sell) != 1 || sell[0].Price != 10150 {
		t.Fatalf("quote was replaced inside its lifetime: buy %+v sell %+v", buy, sell)
	}

	h.drain()
	h.clk.Advance(31 * time.Second) // fires the tick; the quote is now past 30s
	q := h.waitQuote(func(q types.MMQuote) bool { return q.Bid != 9850 })
	if q.Bid == 9850 || q.Ask == 10150 {
		t.Fatalf("after the lifetime the quote should follow the print, got %s/%s", q.Bid, q.Ask)
	}
}

func TestNoBuyingIntoAHaltOrTheClose(t *testing.T) {
	h := newHarness(t)
	h.mm.mu.Lock()
	st := h.mm.states["100001"]
	st.PhaseEndsAt = types.TS(h.clk.Now().Add(4 * time.Minute).UnixMilli())
	h.mm.states["100001"] = st
	h.mm.mu.Unlock()
	h.start()
	q := h.waitQuote(nil)
	if q.Mode != modeReduceOnly || q.BidQty != 0 || q.AskQty != 480 {
		t.Fatalf("inside 5 min of a phase end: %+v", q)
	}
	if buy, sell := h.mm.open("100001"); len(buy) != 0 || len(sell) != 1 {
		t.Fatalf("buy %d sell %d", len(buy), len(sell))
	}

	// A fresh close auction does not bid either.
	h2 := newHarness(t)
	h2.mm.mu.Lock()
	st = h2.mm.states["100001"]
	st.Phase = types.PhaseAuction
	st.AuctionKind = types.AuctionClose
	h2.mm.states["100001"] = st
	h2.mm.mu.Unlock()
	h2.start()
	q = h2.waitQuote(nil)
	if q.Mode != modeReduceOnly || q.BidQty != 0 || q.AskQty == 0 {
		t.Fatalf("close auction: %+v", q)
	}
}

func TestOpenAuctionQuotesBothSides(t *testing.T) {
	h := newHarness(t)
	h.mm.mu.Lock()
	st := h.mm.states["100001"]
	st.Phase = types.PhaseAuction
	st.AuctionKind = types.AuctionOpen
	st.PhaseEndsAt = types.TS(h.clk.Now().Add(10 * time.Minute).UnixMilli())
	h.mm.states["100001"] = st
	h.mm.mu.Unlock()
	h.start()
	q := h.waitQuote(nil)
	if q.Mode != modeTwoSided || q.BidQty != 480 || q.AskQty != 480 {
		t.Fatalf("open auction: %+v", q)
	}
}

func TestNoCancelInTheLastAuctionMinute(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.waitQuote(nil)

	st := h.state()
	st.Phase = types.PhaseAuction
	st.AuctionKind = types.AuctionOpen
	st.PhaseEndsAt = types.TS(h.clk.Now().Add(30 * time.Second).UnixMilli())
	st.RP = 11000
	st.LimitDown, st.LimitUp = 8800, 13200
	h.setState(st)

	buy, sell := h.mm.open("100001")
	if len(buy) != 1 || buy[0].Price != 9850 || len(sell) != 1 || sell[0].Price != 10150 {
		t.Fatalf("orders were pulled during the no-cancel window: %+v %+v", buy, sell)
	}
}

func TestInventoryLimitModes(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.waitQuote(func(q types.MMQuote) bool { return q.Mode == modeTwoSided })

	// |q| of 383 is just under the 80% warning line (384); 384 withdraws the
	// adding side; 480 is the limit and stops new quotes.
	checks := []struct {
		qty  types.Qty
		mode string
		bid  bool
		ask  bool
	}{
		{4383, modeTwoSided, true, true},
		{4384, modeReduceOnly, false, true},
		{4480, modeProtect, false, true}, // the ask already rested, so it stays
		{3616, modeReduceOnly, true, false},
	}
	for _, c := range checks {
		h.clk.Advance(time.Millisecond)
		h.mm.mu.Lock()
		p := h.mm.pos["100001"]
		p.Qty = c.qty
		h.mm.pos["100001"] = p
		h.mm.mu.Unlock()
		h.setState(h.state())
		q := h.waitQuote(func(q types.MMQuote) bool { return q.Mode == c.mode && q.Inventory == c.qty })
		buy, sell := h.mm.open("100001")
		if (len(buy) > 0) != c.bid || (len(sell) > 0) != c.ask {
			t.Fatalf("qty %d mode %s: buys %d sells %d, quote %+v", c.qty, c.mode, len(buy), len(sell), q)
		}
	}

	// Entering protect with nothing resting leaves the book empty.
	h2 := newHarness(t)
	h2.mm.mu.Lock()
	p := h2.mm.pos["100001"]
	p.Qty = 4480
	h2.mm.pos["100001"] = p
	h2.mm.mu.Unlock()
	h2.start()
	q := h2.waitQuote(nil)
	if q.Mode != modeProtect || q.BidQty != 0 || q.AskQty != 0 {
		t.Fatalf("protect from a flat book: %+v", q)
	}
}

func TestReserveTopUpAfterTenMinutes(t *testing.T) {
	h := newHarness(t)
	// Net sold 301 > 5% of the 6,000 float (300). 300 exactly does not trigger.
	h.mm.mu.Lock()
	p := h.mm.pos["100001"]
	p.Qty = 3699
	h.mm.pos["100001"] = p
	h.mm.mu.Unlock()
	h.start()
	h.waitQuote(nil)
	h.drain()

	h.clk.Advance(9 * time.Minute)
	h.waitPass()
	h.mm.mu.Lock()
	topUps, qty := h.mm.topUps, h.mm.pos["100001"].Qty
	h.mm.mu.Unlock()
	if topUps != 0 || qty != 3699 {
		t.Fatalf("top-up fired at 9 min: calls %d qty %d", topUps, qty)
	}

	h.drain()
	h.clk.Advance(2 * time.Minute)
	q := h.waitQuote(func(q types.MMQuote) bool { return q.Inventory == 3999 })
	h.mm.mu.Lock()
	topUps = h.mm.topUps
	h.mm.mu.Unlock()
	if topUps != 1 {
		t.Fatalf("top-up calls = %d", topUps)
	}
	if q.Inventory != 3999 {
		t.Fatalf("inventory after the 300-share transfer: %d", q.Inventory)
	}
}

func TestAFillCancelsTheSideThatWouldAdd(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.waitQuote(nil)
	_, sell := h.mm.open("100001")
	if len(sell) != 1 {
		t.Fatal("no ask")
	}
	h.mm.fill(sell[0].ID, 400) // inventory 4000 → 3600, deviation −400, past the warning line
	h.drain()
	h.bus.Publish(types.Event{Type: types.EventTrade, Symbol: "100001", Payload: types.Trade{
		Symbol: "100001", Price: sell[0].Price, Qty: 400, TakerSide: types.Buy,
		TradingDay: "2026-11-29", Session: types.SessionMain, TS: types.TS(h.clk.Now().UnixMilli()),
	}})
	q := h.waitQuote(func(q types.MMQuote) bool { return q.Mode == modeReduceOnly })
	buy, sell := h.mm.open("100001")
	if len(sell) != 0 || len(buy) == 0 || q.Inventory != 3600 {
		t.Fatalf("after selling 400: buys %d sells %d quote %+v", len(buy), len(sell), q)
	}
}

func TestARejectedOrderBacksOff(t *testing.T) {
	h := newHarness(t)
	h.mm.mu.Lock()
	h.mm.reject = types.RejectNotTrading
	h.mm.mu.Unlock()
	h.start()
	q := h.waitQuote(nil)
	h.mm.mu.Lock()
	placed := h.mm.nextID
	h.mm.mu.Unlock()
	if q.BidQty != 0 || q.AskQty != 0 || placed != 0 {
		t.Fatalf("a rejection must not rest, quote %+v orders %d", q, placed)
	}
	h.mm.mu.Lock()
	h.mm.reject = ""
	h.mm.mu.Unlock()
	h.setState(h.state())
	h.mm.mu.Lock()
	placed = h.mm.nextID
	h.mm.mu.Unlock()
	if _, sell := h.mm.open("100001"); placed != 0 || len(sell) != 0 {
		t.Fatal("retried inside the backoff")
	}
	h.clk.Advance(6 * time.Second)
	h.setState(h.state())
	q = h.waitQuote(func(q types.MMQuote) bool { return q.BidQty > 0 && q.AskQty > 0 })
	if q.Mode != modeTwoSided {
		t.Fatalf("after the backoff: %+v", q)
	}
}

func TestShutdownWithdrawsQuotes(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.waitQuote(nil)
	h.clk.Advance(time.Millisecond)
	h.finish()

	if buy, sell := h.mm.open("100001"); len(buy)+len(sell) != 0 {
		t.Fatalf("quotes still resting: %d buys %d sells", len(buy), len(sell))
	}
	rows := h.rows()
	if len(rows) < 2 || rows[len(rows)-1].Mode != modeOff {
		t.Fatalf("mm_quotes %+v", rows)
	}
}

func TestGradeAndBandShapeTheQuote(t *testing.T) {
	h := newHarness(t)
	h.mm.mu.Lock()
	stock := h.mm.stocks["100001"]
	stock.Grade = "A"
	h.mm.stocks["100001"] = stock
	h.mm.mu.Unlock()
	h.start()
	q := h.waitQuote(nil)
	// Grade A caps the spread at 1.5%: 100 ± 0.75%.
	if q.Bid != 9925 || q.Ask != 10075 {
		t.Fatalf("grade A quote %s/%s, want 99.25/100.75", q.Bid, q.Ask)
	}

	h2 := newHarness(t)
	h2.mm.mu.Lock()
	st := h2.mm.states["100001"]
	st.LimitDown, st.LimitUp = 9990, 10010
	h2.mm.states["100001"] = st
	h2.mm.mu.Unlock()
	h2.start()
	q = h2.waitQuote(nil)
	if q.Bid != 9990 || q.Ask != 10010 {
		t.Fatalf("band-clipped quote %s/%s, want 99.90/100.10", q.Bid, q.Ask)
	}
}

func TestPublishedRPIsUsedBeforeTheStateCatchesUp(t *testing.T) {
	h := newHarness(t)
	h.mm.mu.Lock()
	st := h.mm.states["100001"]
	st.RP, st.LimitDown, st.LimitUp = 0, 0, 0
	st.TS = 1000
	h.mm.states["100001"] = st
	h.mm.mu.Unlock()
	h.start()
	if q := h.waitQuote(nil); q.Mode != modeOff {
		t.Fatalf("quoted without an RP: %+v", q)
	}
	h.drain()
	h.bus.Publish(types.Event{Type: types.EventRP, Symbol: "100001", Payload: &types.ReferencePrice{
		Symbol: "100001", TradingDay: "2026-11-29", Session: types.SessionMain,
		RP: 10000, PublishedAt: 1001,
		Source: types.RPSource{Kind: "listing", Version: 1},
	}})
	q := h.waitQuote(func(q types.MMQuote) bool { return q.Mode == modeTwoSided })
	if q.Bid != 9850 || q.Ask != 10150 {
		t.Fatalf("quote off the published RP: %s/%s", q.Bid, q.Ask)
	}
}

func TestASymbolListedLaterGetsQuoted(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.waitQuote(func(q types.MMQuote) bool { return q.Symbol == "100001" })

	// The service reads the state back from the exchange, so it has to be
	// there before the event. 100098 is not listed and must be ignored.
	h.mm.mu.Lock()
	h.mm.stocks["100099"] = types.Stock{
		Code: "100099", Name: "X", Status: types.StockNew,
		FloatShares: 6000, MMInventory: 4000, TickSize: 1, LimitPct: 35,
	}
	h.mm.pos["100099"] = types.Position{AccountID: "mm_100099", Symbol: "100099", Qty: 4000}
	listed := types.SymbolState{
		Symbol: "100099", TradingDay: "2026-11-29", Session: types.SessionMain,
		Phase: types.PhaseContinuous, RP: 10000, LimitDown: 6500, LimitUp: 13500, TS: 5,
	}
	h.mm.states["100099"] = listed
	h.mm.mu.Unlock()
	h.drain()
	h.bus.Publish(types.Event{Type: types.EventState, Symbol: "100098", Payload: &types.SymbolState{
		Symbol: "100098", Phase: types.PhaseContinuous, RP: 10000,
	}})
	h.bus.Publish(types.Event{Type: types.EventState, Symbol: "100099", Payload: listed})
	q := h.waitQuote(func(q types.MMQuote) bool { return q.Symbol == "100099" && q.Mode == modeTwoSided })
	// First five days: the minimum is 50, and the headroom (480) covers it.
	// Limit is ±35%, so 98.50/101.50 still fits.
	if q.BidQty < 50 || q.AskQty < 50 || q.Bid != 9850 || q.Ask != 10150 {
		t.Fatalf("new symbol quote %+v", q)
	}
	if _, sell := h.mm.open("100099"); len(sell) != 1 || sell[0].AccountID != "mm_100099" {
		t.Fatalf("orders %+v", sell)
	}
	if _, sell := h.mm.open("100098"); len(sell) != 0 {
		t.Fatal("quoted an unknown symbol")
	}
}

func TestRunIdleWithoutAClient(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := New(ports.Deps{Clock: clock.NewManual(time.Now()), Bus: bus.New(), ConfigDir: testConfigDir(t)})
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("idle market maker did not stop")
	}
}

func TestBadConfigStopsTheModule(t *testing.T) {
	db, err := store.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(ports.Deps{
		Clock: clock.NewManual(time.Now()), Bus: bus.New(), DB: db,
		MM: newFake(clock.NewManual(time.Now())), ConfigDir: t.TempDir(),
	})
	if err := s.Run(context.Background()); err == nil {
		t.Fatal("Run succeeded without market.json")
	}
}

func TestTriage(t *testing.T) {
	s := New(ports.Deps{Clock: clock.NewManual(time.Now()), Bus: bus.New(), ConfigDir: testConfigDir(t)})
	if s.initErr != nil {
		t.Fatal(s.initErr)
	}
	b := newBook("100001")
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, clock.Shanghai)
	pl := plan{
		mode: modeTwoSided, lo: 8000, hi: 12000,
		bid: sidePlan{allowed: true, price: 9850, qty: 480, maxQty: 480},
		ask: sidePlan{allowed: true, price: 10150, qty: 480, maxQty: 480},
	}
	young := types.Order{
		ID: 1, Symbol: "100001", Side: types.Buy, Price: 9800, Qty: 480,
		Status: types.OrderNew, CreatedAt: types.TS(now.UnixMilli()),
	}
	keep, cancel := s.triage(b, types.Buy, &pl, []types.Order{young}, now)
	if len(keep) != 1 || len(cancel) != 0 {
		t.Fatal("a fresh quote at a stale price must rest out its lifetime")
	}

	b.repriceAll = true
	keep, cancel = s.triage(b, types.Buy, &pl, []types.Order{young}, now)
	if len(cancel) != 1 {
		t.Fatal("a reference-price change pulls the quote at once")
	}
	b.repriceAll = false

	old := young
	old.CreatedAt = types.TS(now.Add(-31 * time.Second).UnixMilli())
	_, cancel = s.triage(b, types.Buy, &pl, []types.Order{old}, now)
	if len(cancel) != 1 {
		t.Fatal("past the lifetime a stale quote is replaced")
	}

	pl.noCancel = true
	b.repriceAll = true
	keep, cancel = s.triage(b, types.Buy, &pl, []types.Order{old}, now)
	if len(keep) != 1 || len(cancel) != 0 {
		t.Fatal("the last minute of an auction cancels nothing")
	}

	pl.noCancel = false
	pl.bid.allowed = false
	_, cancel = s.triage(b, types.Buy, &pl, []types.Order{young}, now)
	if len(cancel) != 1 {
		t.Fatal("a side the plan no longer allows is pulled at once")
	}

	// A young ask that now trades against our own new bid is pulled at once.
	pl.bid.allowed = true
	b.repriceAll = false
	ask := young
	ask.Side = types.Sell
	ask.Price = 10000
	pl.bid.price = 10000
	_, cancel = s.triage(b, types.Sell, &pl, []types.Order{ask}, now)
	if len(cancel) != 1 {
		t.Fatal("a quote that would cross our own new quote is pulled inside its lifetime")
	}

	if !crosses(types.Buy, 10150, 10150) || crosses(types.Buy, 10149, 10150) {
		t.Fatal("buy cross")
	}
	if !crosses(types.Sell, 9850, 9850) || crosses(types.Sell, 9851, 9850) {
		t.Fatal("sell cross")
	}
}

func TestQuoteSizeAndSigma(t *testing.T) {
	if quoteSize(480, 20, 500) != 480 || quoteSize(800, 20, 500) != 500 ||
		quoteSize(10, 20, 500) != 10 || quoteSize(0, 20, 500) != 0 {
		t.Fatal("quoteSize")
	}
	s := New(ports.Deps{
		Clock: clock.NewManual(time.Now()), Bus: bus.New(), ConfigDir: testConfigDir(t),
		DataDir: t.TempDir(),
	})
	if s.initErr != nil {
		t.Fatal(s.initErr)
	}
	b := newBook("100001")
	b.state.TradingDay = "2026-11-29"
	if math.Abs(s.sigma(b)-0.02) > 1e-12 {
		t.Fatalf("floor sigma %v", s.sigma(b))
	}
	b.resumeDay = "2026-11-29"
	if math.Abs(s.sigma(b)-0.03) > 1e-12 {
		t.Fatalf("resume sigma %v, want 0.03", s.sigma(b))
	}
	b.resumeDay = ""
	s.closes.record("100001", "2026-11-27", 10000)
	s.closes.record("100001", "2026-11-28", 12214) // about +20%
	base := s.sigma(b)
	b.resumeDay = "2026-11-29"
	widened := s.sigma(b)
	if widened <= base || widened > s.p.SigmaCap {
		t.Fatalf("base %v widened %v", base, widened)
	}
}

func TestCloseHistoryRoundTrip(t *testing.T) {
	h, err := newCloseHistory(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	if !h.record("100001", "2026-11-28", 10000) || h.record("100001", "2026-11-28", 10100) {
		t.Fatal("same-day update must not look like a new day")
	}
	if !h.record("100001", "2026-11-29", 10200) {
		t.Fatal("new day")
	}
	if h.record("100001", "2026-11-27", 9000) {
		t.Fatal("a late day must be ignored")
	}
	if err := h.save(); err != nil {
		t.Fatal(err)
	}
	h2, err := newCloseHistory(filepath.Dir(filepath.Dir(h.path)), 20)
	if err != nil {
		t.Fatal(err)
	}
	// newCloseHistory joins dataDir/mm; h.path is dataDir/mm/daily_closes.json,
	// so the parent of the parent is the data dir.
	got := h2.before("100001", "2026-11-29")
	if len(got) != 1 || got[0] != 10100 {
		t.Fatalf("closes before the 29th: %v", got)
	}
}
