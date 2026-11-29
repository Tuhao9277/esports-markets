package liquidity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"esm/exchange/internal/bus"
	"esm/exchange/internal/clock"
	"esm/exchange/internal/store"
	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

func testDeps(t *testing.T) (ports.Deps, *clock.Manual) {
	t.Helper()
	db, err := store.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cfgDir, _ := filepath.Abs("../../../config")
	clk := clock.NewManual(time.Date(2026, 6, 1, 10, 0, 0, 0, clock.Shanghai))
	return ports.Deps{
		Clock: clk, Bus: bus.New(), DB: db,
		ConfigDir: cfgDir, DataDir: t.TempDir(),
	}, clk
}

func TestMetricsAndHTTP(t *testing.T) {
	deps, _ := testDeps(t)
	svc := New(deps)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = svc.Run(ctx) }()
	defer func() { cancel(); <-done }()
	time.Sleep(20 * time.Millisecond)

	sym := types.SymbolCode("100001")
	ts := types.TS(deps.Clock.Now().UnixMilli())
	deps.Bus.Publish(types.Event{Type: types.EventState, Symbol: sym, TS: ts, Payload: types.SymbolState{
		Symbol: sym, TradingDay: "2026-06-01", Session: types.SessionMain,
		Phase: types.PhaseContinuous, RP: 10000, TS: ts,
	}})
	deps.Bus.Publish(types.Event{Type: types.EventDepth, Symbol: sym, TS: ts, Payload: types.DepthSnapshot{
		Symbol: sym, TS: ts,
		Bids: []types.Level{{Price: 9990, Qty: 50}, {Price: 9980, Qty: 40}},
		Asks: []types.Level{{Price: 10010, Qty: 50}, {Price: 10020, Qty: 40}},
	}})
	deps.Bus.Publish(types.Event{Type: types.EventTrade, Symbol: sym, TS: ts, Payload: types.Trade{
		ID: 1, Symbol: sym, Price: 10000, Qty: 30, Kind: types.TradeContinuous,
		TradingDay: "2026-06-01", Session: types.SessionMain, TS: ts,
		BuyAccountID: "u_1", SellAccountID: "mm_100001",
	}})
	deps.Bus.Publish(types.Event{Type: types.EventOrder, Symbol: sym, TS: ts, Payload: types.Order{
		ID: 1, AccountID: "u_1", Symbol: sym, Side: types.Buy, Status: types.OrderNew,
	}})

	time.Sleep(50 * time.Millisecond)
	svc.recomputeAll()
	svc.persistToday()

	mux := http.NewServeMux()
	svc.Routes(mux)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/symbols/100001/liquidity", nil))
	if rr.Code != 200 {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var v View
	if err := json.Unmarshal(rr.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Symbol != "100001" || v.TradeCount < 1 || v.TurnoverRate <= 0 {
		t.Fatalf("%+v", v)
	}
	if v.Depth2Pct <= 0 {
		t.Fatalf("expected depth, got %+v", v)
	}
}

func TestGradingPercentiles(t *testing.T) {
	cfg := defaultConfig()
	raw := map[types.SymbolCode]rawMetrics{
		"100001": {turnoverRate: 10, depth: 100, spreadPct: 0.5, trades: 50, traders: 20, orderAccts: 15, community: 30},
		"100002": {turnoverRate: 2, depth: 20, spreadPct: 2.5, trades: 5, traders: 3, orderAccts: 2, community: 5},
		"100003": {turnoverRate: 5, depth: 50, spreadPct: 1.0, trades: 20, traders: 10, orderAccts: 8, community: 15},
	}
	views := scoreAll(raw, cfg)
	if views["100001"].LQ <= views["100002"].LQ {
		t.Fatalf("expected 100001 higher LQ: %+v", views)
	}
}

func TestModule(t *testing.T) {
	deps, _ := testDeps(t)
	var _ ports.Module = New(deps)
}
