package engine

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"esm/exchange/internal/bus"
	"esm/exchange/internal/clock"
	"esm/exchange/internal/ledger"
	"esm/exchange/internal/risk"
	"esm/exchange/internal/store"
	"esm/exchange/pkg/types"
)

const bin types.SymbolCode = "100001"

func newEngine(t *testing.T) (*Exchange, *ledger.Ledger, *sql.DB, *clock.Manual) {
	t.Helper()
	db, err := store.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// 09:30 in Asia/Shanghai.
	clk := clock.NewManual(time.Date(2026, 11, 30, 1, 30, 0, 0, time.UTC))
	led, err := ledger.New(db, clk, ledger.Fees{RatePPM: 500, MinFee: 1})
	if err != nil {
		t.Fatal(err)
	}
	rk := risk.New(risk.Config{MaxOrderQtyGradeB: 300, RateLimitPerSecond: 10}, clk, db)
	eng, err := New(db, clk, bus.New(), rk, led, Options{})
	if err != nil {
		t.Fatal(err)
	}
	eng.AddStock(types.Stock{
		Code: bin, Name: "BIN", Status: types.StockNormal, TickSize: 1,
		MaxOrderQty: 500, PositionCap: 900, LimitPct: 20, FloatShares: 6000, TotalSupply: 10000,
	})
	if err := eng.SetSchedule(context.Background(), types.SymbolState{
		Symbol: bin, TradingDay: "2026-11-30", Session: types.SessionMain, Phase: types.PhaseContinuous,
		RP: 10000, LimitUp: 12000, LimitDown: 8000, B: 100,
	}); err != nil {
		t.Fatal(err)
	}
	return eng, led, db, clk
}

func fund(t *testing.T, led *ledger.Ledger, db *sql.DB, nick string, cash types.Cents, shares types.Qty) types.AccountID {
	t.Helper()
	a, err := led.CreateAccount(context.Background(), nick, "user", cash)
	if err != nil {
		t.Fatal(err)
	}
	if shares > 0 {
		if err := store.Tx(context.Background(), db, func(tx *sql.Tx) error {
			return led.IssueTx(tx, a.ID, bin, shares, 10000, "test")
		}); err != nil {
			t.Fatal(err)
		}
	}
	return a.ID
}

func place(t *testing.T, eng *Exchange, account types.AccountID, cl, side string, price types.Cents, qty types.Qty) types.Order {
	t.Helper()
	o, err := eng.PlaceOrder(context.Background(), types.NewOrderRequest{
		ClOrdID: cl, AccountID: account, Symbol: bin, Side: types.Side(side), Type: types.Limit, Price: price, Qty: qty,
	})
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestPriceTimeMatchFeesAndBooks(t *testing.T) {
	eng, led, db, _ := newEngine(t)
	seller := fund(t, led, db, "seller", 0, 100)
	buyer := fund(t, led, db, "buyer", 10_000_000, 0)

	first := place(t, eng, seller, "s1", "sell", 10000, 10)
	second := place(t, eng, seller, "s2", "sell", 10000, 10)
	if first.Status != types.OrderNew || second.Status != types.OrderNew {
		t.Fatalf("resting sells: %s %s", first.Status, second.Status)
	}
	got := place(t, eng, buyer, "b1", "buy", 10000, 15)
	if got.Status != types.OrderFilled || got.Filled != 15 || got.Fee != 75 {
		t.Fatalf("buy %+v, fee want 0.75", got)
	}
	// The earlier sell fills completely; the later one keeps 5.
	s1, _ := eng.GetOrder(context.Background(), seller, first.ID)
	s2, _ := eng.GetOrder(context.Background(), seller, second.ID)
	if s1.Status != types.OrderFilled || s2.Filled != 5 || s2.Status != types.OrderPartiallyFilled {
		t.Fatalf("sells %s/%d and %s/%d", s1.Status, s1.Filled, s2.Status, s2.Filled)
	}
	depth, _ := eng.Depth(bin, 5)
	if len(depth.Bids) != 0 || len(depth.Asks) != 1 || depth.Asks[0].Qty != 5 || depth.Asks[0].Price != 10000 {
		t.Fatalf("depth %+v", depth)
	}
	ok, problems, err := led.Reconcile(context.Background())
	if err != nil || !ok {
		t.Fatalf("reconcile %v %v", err, problems)
	}
	// 15 shares at 100.00 cost 1,500.00 plus 0.75.
	acct, _ := led.Account(context.Background(), buyer)
	if acct.Cash != 10_000_000-150_000-75 || acct.Frozen != 0 {
		t.Fatalf("buyer cash %s frozen %s", acct.Cash, acct.Frozen)
	}
	pos, _ := led.Position(context.Background(), buyer, bin)
	if pos.Qty != 15 {
		t.Fatalf("position %d", pos.Qty)
	}

	again := place(t, eng, buyer, "b1", "buy", 10000, 15)
	if again.ID != got.ID || again.Filled != 15 {
		t.Fatalf("duplicate cl_ord_id created a new order: %+v", again)
	}
}

func TestCancelReturnsTheFreeze(t *testing.T) {
	eng, led, db, _ := newEngine(t)
	buyer := fund(t, led, db, "buyer", 100_000, 0)
	o := place(t, eng, buyer, "b", "buy", 10000, 5)
	if o.Status != types.OrderNew {
		t.Fatalf("%+v", o)
	}
	got, err := eng.CancelOrder(context.Background(), buyer, o.ID)
	if err != nil || got.Status != types.OrderCanceled || got.CancelReason != types.CancelByUser {
		t.Fatalf("%+v %v", got, err)
	}
	acct, _ := led.Account(context.Background(), buyer)
	if acct.Frozen != 0 || acct.Cash != 100_000 {
		t.Fatalf("after cancel %+v", acct)
	}
	if ok, problems, _ := led.Reconcile(context.Background()); !ok {
		t.Fatal(problems)
	}
}

func TestRejectsBandAndSelfTrade(t *testing.T) {
	eng, led, db, _ := newEngine(t)
	id := fund(t, led, db, "trader", 10_000_000, 10)
	band := place(t, eng, id, "hi", "buy", 13000, 1)
	if band.Status != types.OrderRejected || band.RejectCode != types.RejectPriceBand {
		t.Fatalf("%+v", band)
	}
	place(t, eng, id, "ask", "sell", 11000, 5)
	cross := place(t, eng, id, "bid", "buy", 11000, 1)
	if cross.Status != types.OrderRejected || cross.RejectCode != types.RejectSelfTrade {
		t.Fatalf("%+v", cross)
	}
	// Someone else can still buy it.
	other := fund(t, led, db, "other", 10_000_000, 0)
	fill := place(t, eng, other, "take", "buy", 11000, 5)
	if fill.Status != types.OrderFilled || fill.FilledAmount != 55_000 {
		t.Fatalf("%+v", fill)
	}
}

func TestAuctionPrintsTheMaximumVolume(t *testing.T) {
	eng, led, db, _ := newEngine(t)
	seller := fund(t, led, db, "seller", 0, 100)
	buyer := fund(t, led, db, "buyer", 10_000_000, 0)
	if err := eng.SetSchedule(context.Background(), types.SymbolState{
		Symbol: bin, TradingDay: "2026-11-30", Session: types.SessionMain, Phase: types.PhaseAuction,
		AuctionKind: types.AuctionOpen, RP: 10000, LimitUp: 12000, LimitDown: 8000, B: 100,
		PhaseEndsAt: types.TS(eng.now()) + 120_000,
	}); err != nil {
		t.Fatal(err)
	}
	if o := place(t, eng, seller, "s90", "sell", 9000, 10); o.Status != types.OrderNew {
		t.Fatal(o.Status)
	}
	if o := place(t, eng, seller, "s100", "sell", 10000, 10); o.Status != types.OrderNew {
		t.Fatal(o.Status)
	}
	if o := place(t, eng, buyer, "b100", "buy", 10000, 30); o.Status != types.OrderNew {
		t.Fatal(o.Status, o.RejectDetail)
	}
	depth, _ := eng.Depth(bin, 5)
	if depth.IndicativePrice != 10000 || depth.IndicativeQty != 20 {
		t.Fatalf("indicative %s x %d", depth.IndicativePrice, depth.IndicativeQty)
	}
	if err := eng.SetSchedule(context.Background(), types.SymbolState{
		Symbol: bin, TradingDay: "2026-11-30", Session: types.SessionMain, Phase: types.PhaseContinuous,
		RP: 10000, LimitUp: 12000, LimitDown: 8000, B: 100,
	}); err != nil {
		t.Fatal(err)
	}
	st, _ := eng.State(bin)
	if st.Phase != types.PhaseContinuous || st.Last != 10000 {
		t.Fatalf("after uncross %+v", st)
	}
	pos, _ := led.Position(context.Background(), buyer, bin)
	if pos.Qty != 20 {
		t.Fatalf("buyer got %d, want 20 at the 100.00 print", pos.Qty)
	}
	if ok, problems, _ := led.Reconcile(context.Background()); !ok {
		t.Fatal(problems)
	}
}

func TestBreakerStopsTheSweep(t *testing.T) {
	eng, led, db, _ := newEngine(t)
	seller := fund(t, led, db, "seller", 0, 100)
	buyer := fund(t, led, db, "buyer", 10_000_000, 0)
	place(t, eng, seller, "a", "sell", 10600, 10) // +6%, inside the band
	place(t, eng, seller, "b", "sell", 10800, 10) // +8%, the trade that cools
	place(t, eng, seller, "c", "sell", 11200, 10) // must not trade in the same sweep
	got := place(t, eng, buyer, "sweep", "buy", 11500, 30)
	if got.Filled != 20 {
		t.Fatalf("filled %d, want the 6%% and the 8%% levels only: %+v", got.Filled, got)
	}
	st, _ := eng.State(bin)
	if st.Phase != types.PhaseAuction || st.AuctionKind != types.AuctionCooling {
		t.Fatalf("phase %s/%s, want a cooling auction", st.Phase, st.AuctionKind)
	}
	depth, _ := eng.Depth(bin, 5)
	if len(depth.Asks) != 1 || depth.Asks[0].Price != 11200 {
		t.Fatalf("the 112 level should still be there: %+v", depth.Asks)
	}
}

func TestMarketOrderStopsAtFiveLevels(t *testing.T) {
	eng, led, db, _ := newEngine(t)
	seller := fund(t, led, db, "seller", 0, 100)
	buyer := fund(t, led, db, "buyer", 10_000_000, 0)
	for i, px := range []types.Cents{10000, 10100, 10200, 10300, 10400, 10500} {
		o := place(t, eng, seller, "s"+string(rune('a'+i)), "sell", px, 1)
		if o.Status != types.OrderNew {
			t.Fatal(o.RejectDetail)
		}
	}
	got, err := eng.PlaceOrder(context.Background(), types.NewOrderRequest{
		ClOrdID: "m", AccountID: buyer, Symbol: bin, Side: types.Buy, Type: types.Market, Qty: 6,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Filled != 5 || got.Status != types.OrderPartiallyFilled || got.Price != 10400 {
		t.Fatalf("market order %+v", got)
	}
	depth, _ := eng.Depth(bin, 5)
	// The unfilled share rests at the 5th level, next to the untouched 6th.
	if len(depth.Asks) != 1 || depth.Asks[0].Price != 10500 || depth.Asks[0].Qty != 1 {
		t.Fatalf("asks %+v", depth.Asks)
	}
	if len(depth.Bids) != 1 || depth.Bids[0].Price != 10400 || depth.Bids[0].Qty != 1 {
		t.Fatalf("bids %+v", depth.Bids)
	}
}
