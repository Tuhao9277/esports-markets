package session

import (
	"context"
	"testing"
	"time"

	"esm/exchange/internal/bus"
	"esm/exchange/internal/clock"
	"esm/exchange/internal/config"
	"esm/exchange/internal/engine"
	"esm/exchange/internal/ledger"
	"esm/exchange/internal/risk"
	"esm/exchange/internal/store"
	"esm/exchange/pkg/types"
)

func sh(y int, m time.Month, d, hh, mm int) time.Time {
	return time.Date(y, m, d, hh, mm, 0, 0, clock.Shanghai)
}

func TestDayAndEveningMatch(t *testing.T) {
	db, err := store.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	clk := clock.NewManual(sh(2026, time.November, 30, 9, 0))
	led, err := ledger.New(db, clk, ledger.Fees{RatePPM: 500, MinFee: 1})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(db, clk, bus.New(), risk.New(risk.Config{RateLimitPerSecond: 10}, clk, db), led, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Market{
		Sessions:       config.Sessions{PreMatchHaltMinutes: 60, LopsidedPreMatchHaltMinutes: 180, PostMatchResumeMinutes: 10, PlayerEventHaltMinutes: 30},
		PriceLimitsPct: map[string]int64{"normal": 20, "new": 35, "st": 10},
		Orders:         config.Orders{TickSize: 1, MaxOrderQty: 500, PositionCap: 900, MarketOrderMaxLevels: 5},
		StockDefaults:  config.StockDefaults{TotalSupply: 10000, FloatShares: 6000, MMInventory: 4000, StrategicReserve: 4000, IPOPrice: 10000},
		Accounts:       config.Accounts{MMInitialCash: 1_000_000_000},
	}
	ses, err := New(db, clk, bus.New(), eng, led, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	err = ses.List(ctx, types.Stock{Code: "100001", Name: "BIN", Game: "lol", Region: "LPL", Team: "Bilibili Gaming", TeamShort: "BLG", Position: "top", Status: types.StockNormal},
		types.ReferencePrice{TradingDay: "2026-11-30", Session: types.SessionMain, B: 100, RP: 10000, Source: types.RPSource{Kind: "listing", Version: 1}})
	if err != nil {
		t.Fatal(err)
	}
	check := func(hh, mm int, phase types.Phase, reason types.HaltReason) {
		t.Helper()
		clk.Set(sh(2026, time.November, 30, hh, mm))
		if err := ses.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		st, ok := eng.State("100001")
		if !ok || st.Phase != phase || st.HaltReason != reason {
			t.Fatalf("%02d:%02d: phase %s/%s, want %s/%s (%s)", hh, mm, st.Phase, st.HaltReason, phase, reason, st.HaltDetail)
		}
	}
	check(9, 0, types.PhaseClosed, "")
	check(9, 20, types.PhaseAuction, "")
	check(9, 27, types.PhaseBreak, "")
	check(10, 0, types.PhaseContinuous, "")
	check(12, 0, types.PhaseBreak, "")
	check(14, 0, types.PhaseContinuous, "")
	check(14, 58, types.PhaseAuction, "")
	check(15, 1, types.PhaseClosed, "")

	start := sh(2026, time.November, 30, 19, 0)
	if err := ses.UpsertMatch(ctx, types.Match{ID: "m1", League: "Worlds", Status: "scheduled", StartTime: types.TS(start.UnixMilli()), Symbols: []types.SymbolCode{"100001"}, TeamA: "BLG", TeamB: "GEN"}); err != nil {
		t.Fatal(err)
	}
	// The close already happened; from 15:00 the evening match keeps the book halted.
	clk.Set(sh(2026, time.November, 30, 15, 1))
	if err := ses.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	st, _ := eng.State("100001")
	if st.Phase != types.PhaseHalted || st.HaltReason != types.HaltPreMatch {
		t.Fatalf("after scheduling the evening match: %s/%s", st.Phase, st.HaltReason)
	}
	if err := ses.UpsertMatch(ctx, types.Match{ID: "m1", Status: "live", StartTime: types.TS(start.UnixMilli()), Symbols: []types.SymbolCode{"100001"}}); err != nil {
		t.Fatal(err)
	}
	clk.Set(start)
	if err := ses.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	st, _ = eng.State("100001")
	if st.HaltReason != types.HaltInMatch {
		t.Fatalf("live: %s", st.HaltReason)
	}
	end := start.Add(90 * time.Minute)
	if err := ses.UpsertMatch(ctx, types.Match{ID: "m1", Status: "finished", StartTime: types.TS(start.UnixMilli()), EndTime: types.TS(end.UnixMilli()), Symbols: []types.SymbolCode{"100001"}}); err != nil {
		t.Fatal(err)
	}
	clk.Set(end)
	st, _ = eng.State("100001")
	if st.HaltReason != types.HaltAwaitingSettlement {
		t.Fatalf("awaiting settlement: %s/%s", st.Phase, st.HaltReason)
	}
	if err := ses.PublishRP(ctx, types.ReferencePrice{
		Symbol: "100001", TradingDay: "2026-11-30", Session: types.SessionResult, B: 102, RP: 10100,
		Source: types.RPSource{Kind: "settlement", MatchID: "m1", Version: 1}, PublishedAt: types.TS(end.Add(3 * time.Minute).UnixMilli()),
		Settlement: &types.SettlementSummary{MatchID: "m1", BBefore: 100, BAfter: 102, Score: "3:1"},
	}); err != nil {
		t.Fatal(err)
	}
	clk.Set(end.Add(4 * time.Minute))
	if err := ses.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	st, _ = eng.State("100001")
	if st.Phase != types.PhaseAuction || st.AuctionKind != types.AuctionPostMatch || st.RP != 10100 {
		t.Fatalf("post-match auction: %+v", st)
	}
	clk.Set(end.Add(11 * time.Minute))
	if err := ses.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	st, _ = eng.State("100001")
	if st.Phase != types.PhaseContinuous || st.Session != types.SessionResult {
		t.Fatalf("result session: %s/%s", st.Phase, st.Session)
	}
	clk.Set(sh(2026, time.November, 30, 23, 1))
	if err := ses.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	st, _ = eng.State("100001")
	if st.Phase != types.PhaseClosed {
		t.Fatalf("23:01: %s", st.Phase)
	}
	closed, err := ses.Close(ctx, "100001")
	if err != nil || !closed.Closed || closed.Session != types.SessionResult {
		t.Fatalf("close %+v %v", closed, err)
	}
	if ok, problems, err := led.Reconcile(ctx); err != nil || !ok {
		t.Fatalf("reconcile %v %v", err, problems)
	}
}
