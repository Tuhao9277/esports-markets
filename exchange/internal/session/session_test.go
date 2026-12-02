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

func testCfg() config.Market {
	return config.NormalizeMarket(config.Market{
		Timezone: "Asia/Shanghai",
		Sessions: config.Sessions{
			Continuous:                  [2]string{"21:30", "04:30"},
			PreMatchHaltMinutes:         60,
			LopsidedPreMatchHaltMinutes: 180,
			PostMatchResumeMinutes:      5,
			PlayerEventHaltMinutes:      30,
		},
		PriceLimitsPct: map[string]int64{"normal": 20, "new": 35, "st": 10},
		ResumeReprice:  config.ResumeReprice{WinPct: 2, LossPct: -2, HighKDA: 5, HighKDAPct: 1.5, LowKDA: 1.5, LowKDAPct: -1.5},
		Orders:         config.Orders{TickSize: 1, MaxOrderQty: 500, PositionCap: 900, MarketOrderMaxLevels: 5},
		StockDefaults:  config.StockDefaults{TotalSupply: 10000, FloatShares: 6000, MMInventory: 4000, StrategicReserve: 4000, IPOPrice: 10000},
		Accounts:       config.Accounts{MMInitialCash: 1_000_000_000},
	})
}

func newSession(t *testing.T, when time.Time) (*Manager, *engine.Exchange, *clock.Manual) {
	t.Helper()
	db, err := store.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	clk := clock.NewManual(when)
	led, err := ledger.New(db, clk, ledger.Fees{RatePPM: 500, MinFee: 1})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(db, clk, bus.New(), risk.New(risk.Config{RateLimitPerSecond: 10}, clk, db), led, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ses, err := New(db, clk, bus.New(), eng, led, testCfg())
	if err != nil {
		t.Fatal(err)
	}
	return ses, eng, clk
}

func TestOvernightContinuousAndMatchResume(t *testing.T) {
	ses, eng, clk := newSession(t, sh(2026, time.November, 30, 20, 0))
	ctx := context.Background()
	if err := ses.List(ctx, types.Stock{Code: "100001", Name: "BIN", Game: "lol", Region: "LPL", Team: "BLG", TeamShort: "BLG", Position: "top", Status: types.StockNormal},
		types.ReferencePrice{TradingDay: "2026-11-30", Session: types.SessionMain, B: 100, RP: 10000, Source: types.RPSource{Kind: "listing", Version: 1}, PublishedAt: types.TS(clk.Now().UnixMilli())}); err != nil {
		t.Fatal(err)
	}

	assertPhase := func(when time.Time, phase types.Phase, reason types.HaltReason) types.SymbolState {
		t.Helper()
		clk.Set(when)
		if err := ses.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		st, ok := eng.State("100001")
		if !ok || st.Phase != phase || st.HaltReason != reason {
			t.Fatalf("%s: phase %s/%s, want %s/%s (%s)", when.Format("01-02 15:04"), st.Phase, st.HaltReason, phase, reason, st.HaltDetail)
		}
		return st
	}

	assertPhase(sh(2026, time.November, 30, 20, 0), types.PhaseClosed, "")
	assertPhase(sh(2026, time.November, 30, 21, 30), types.PhaseContinuous, "")
	st := assertPhase(sh(2026, time.December, 1, 2, 0), types.PhaseContinuous, "")
	if st.TradingDay != "2026-11-30" {
		t.Fatalf("overnight trading day=%s", st.TradingDay)
	}
	assertPhase(sh(2026, time.December, 1, 4, 30), types.PhaseClosed, "")

	// Re-open next evening with a rolled RP for the new trading day.
	clk.Set(sh(2026, time.December, 1, 21, 30))
	if err := ses.PublishRP(ctx, types.ReferencePrice{
		Symbol: "100001", TradingDay: "2026-12-01", Session: types.SessionMain, B: 100, RP: 10000,
		Source: types.RPSource{Kind: "daily_roll", Version: 1}, PublishedAt: types.TS(clk.Now().UnixMilli()),
	}); err != nil {
		t.Fatal(err)
	}
	assertPhase(sh(2026, time.December, 1, 22, 0), types.PhaseContinuous, "")

	start := sh(2026, time.December, 1, 22, 0)
	if err := ses.UpsertMatch(ctx, types.Match{
		ID: "m1", League: "LPL", Status: "live", StartTime: types.TS(start.UnixMilli()),
		Symbols: []types.SymbolCode{"100001"}, TeamA: "BLG", TeamB: "TES",
	}); err != nil {
		t.Fatal(err)
	}
	assertPhase(start, types.PhaseHalted, types.HaltInMatch)

	end := start.Add(90 * time.Minute) // 23:30
	won := true
	if err := ses.UpsertMatch(ctx, types.Match{
		ID: "m1", Status: "finished", StartTime: types.TS(start.UnixMilli()), EndTime: types.TS(end.UnixMilli()),
		Symbols: []types.SymbolCode{"100001"}, TeamA: "BLG", TeamB: "TES", Winner: "BLG",
		Players: []types.MatchPlayerStat{{Symbol: "100001", Team: "BLG", Won: &won, Kills: 8, Deaths: 1, Assists: 6, KDA: 14}},
	}); err != nil {
		t.Fatal(err)
	}
	st = assertPhase(end.Add(1*time.Minute), types.PhaseHalted, types.HaltPostMatchResume)
	if st.ResumeCountdownSec <= 0 || st.ResumeAt == 0 {
		t.Fatalf("countdown missing: %+v", st)
	}
	st = assertPhase(end.Add(5*time.Minute), types.PhaseContinuous, "")
	if st.RP <= 10000 {
		t.Fatalf("expected win+high-kda reprice above 100.00, got %s", st.RP)
	}
}

func TestMarketRulesConfigurable(t *testing.T) {
	ses, eng, clk := newSession(t, sh(2026, time.November, 30, 20, 0))
	ctx := context.Background()
	if err := ses.List(ctx, types.Stock{Code: "100001", Name: "BIN", Status: types.StockNormal},
		types.ReferencePrice{TradingDay: "2026-11-30", Session: types.SessionMain, B: 100, RP: 10000, Source: types.RPSource{Kind: "listing", Version: 1}, PublishedAt: types.TS(clk.Now().UnixMilli())}); err != nil {
		t.Fatal(err)
	}
	rules, err := ses.MarketRules(ctx)
	if err != nil || rules.ContinuousStart != "21:30" || rules.PostMatchResumeMinutes != 5 {
		t.Fatalf("rules %+v %v", rules, err)
	}
	rules.ContinuousStart = "20:00"
	rules.ContinuousEnd = "05:00"
	rules.PostMatchResumeMinutes = 3
	rules.PriceLimitsPct = map[string]int64{"normal": 15, "new": 30, "st": 10}
	if err := ses.SetMarketRules(ctx, rules); err != nil {
		t.Fatal(err)
	}
	clk.Set(sh(2026, time.November, 30, 20, 30))
	if err := ses.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	st, _ := eng.State("100001")
	if st.Phase != types.PhaseContinuous {
		t.Fatalf("20:30 after config change: %s", st.Phase)
	}
	if st.LimitUp != 11500 || st.LimitDown != 8500 {
		t.Fatalf("limit band ±15%%: up=%s down=%s", st.LimitUp, st.LimitDown)
	}
}

func TestDefaultResumePolicy(t *testing.T) {
	won := true
	lost := false
	pol := config.ResumeReprice{WinPct: 2, LossPct: -2, HighKDA: 5, HighKDAPct: 1.5, LowKDA: 1.5, LowKDAPct: -1.5}
	rp, _, pct := DefaultResumePolicy(10000, 100, types.Match{
		Players: []types.MatchPlayerStat{{Symbol: "100001", Won: &won, KDA: 6}},
	}, "100001", pol)
	if pct != 3.5 || rp != 10350 {
		t.Fatalf("win+high kda: rp=%s pct=%v", rp, pct)
	}
	rp, _, pct = DefaultResumePolicy(10000, 100, types.Match{
		Players: []types.MatchPlayerStat{{Symbol: "100001", Won: &lost, Kills: 1, Deaths: 5, Assists: 0}},
	}, "100001", pol)
	if pct != -3.5 || rp != 9650 {
		t.Fatalf("loss+low kda: rp=%s pct=%v", rp, pct)
	}
}
