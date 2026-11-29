package alerts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"esm/exchange/internal/bus"
	"esm/exchange/internal/clock"
	"esm/exchange/internal/store"
	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

func testDeps(t *testing.T, start time.Time) (ports.Deps, *clock.Manual, func()) {
	t.Helper()
	db, err := store.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.NewManual(start)
	// Point ConfigDir at the real shared config so symbols and alerts load.
	// DataDir left empty so volume baseline is not written into TempDir (avoids
	// cleanup races on this filesystem).
	cfgDir, _ := filepath.Abs("../../../config")
	deps := ports.Deps{
		Clock: clk, Bus: bus.New(), DB: db,
		ConfigDir: cfgDir,
	}
	return deps, clk, func() { db.Close() }
}

func publish(b ports.Bus, typ types.EventType, sym types.SymbolCode, seq uint64, ts types.TS, payload any) {
	b.Publish(types.Event{Type: typ, Symbol: sym, Seq: seq, TS: ts, Payload: payload})
}

func waitAlert(t *testing.T, ch <-chan types.Event, timeout time.Duration) types.Alert {
	t.Helper()
	select {
	case e := <-ch:
		a, ok := e.Payload.(types.Alert)
		if !ok {
			b, _ := json.Marshal(e.Payload)
			_ = json.Unmarshal(b, &a)
		}
		return a
	case <-time.After(timeout):
		t.Fatal("timeout waiting for alert")
		return types.Alert{}
	}
}

func TestSurgeAndCooldown(t *testing.T) {
	start := time.Date(2026, 6, 1, 10, 0, 0, 0, clock.Shanghai)
	deps, clk, done := testDeps(t, start)
	defer done()
	svc := New(deps)
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() { defer close(runDone); _ = svc.Run(ctx) }()
	defer func() { cancel(); <-runDone }()
	waitReady(t, svc)

	alertsCh, unsub := deps.Bus.Subscribe("test", 16, types.EventAlert)
	defer unsub()

	sym := types.SymbolCode("100001")
	ts0 := types.TS(start.UnixMilli())
	publish(deps.Bus, types.EventState, sym, 1, ts0, types.SymbolState{
		Symbol: sym, TradingDay: "2026-06-01", Session: types.SessionMain,
		Phase: types.PhaseContinuous, RP: 10000, LimitUp: 12000, LimitDown: 8000, TS: ts0,
	})
	publish(deps.Bus, types.EventTrade, sym, 2, ts0, types.Trade{
		ID: 1, Symbol: sym, Price: 10000, Qty: 10, Kind: types.TradeContinuous,
		TradingDay: "2026-06-01", Session: types.SessionMain, TS: ts0,
	})

	clk.Advance(3 * time.Minute)
	ts1 := types.TS(clk.Now().UnixMilli())
	publish(deps.Bus, types.EventTrade, sym, 3, ts1, types.Trade{
		ID: 2, Symbol: sym, Price: 10350, Qty: 10, Kind: types.TradeContinuous,
		TradingDay: "2026-06-01", Session: types.SessionMain, TS: ts1,
	})

	a := waitAlert(t, alertsCh, 2*time.Second)
	if a.Kind != kindSurge {
		t.Fatalf("kind=%s want surge", a.Kind)
	}
	if a.NarrativeSource != "template" && a.NarrativeSource != "fallback" {
		t.Fatalf("source=%s", a.NarrativeSource)
	}
	if a.ID == 0 {
		t.Fatal("alert not persisted")
	}

	// Second surge inside the cooldown must be suppressed.
	clk.Advance(time.Minute)
	ts2 := types.TS(clk.Now().UnixMilli())
	publish(deps.Bus, types.EventTrade, sym, 4, ts2, types.Trade{
		ID: 3, Symbol: sym, Price: 10700, Qty: 10, Kind: types.TradeContinuous,
		TradingDay: "2026-06-01", Session: types.SessionMain, TS: ts2,
	})
	select {
	case <-alertsCh:
		t.Fatal("cooldown should suppress")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestResumeAlert(t *testing.T) {
	start := time.Date(2026, 6, 1, 20, 10, 0, 0, clock.Shanghai)
	deps, _, done := testDeps(t, start)
	defer done()
	svc := New(deps)
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() { defer close(runDone); _ = svc.Run(ctx) }()
	defer func() { cancel(); <-runDone }()
	waitReady(t, svc)

	alertsCh, unsub := deps.Bus.Subscribe("test", 16, types.EventAlert)
	defer unsub()

	sym := types.SymbolCode("100001")
	ts0 := types.TS(start.UnixMilli())
	publish(deps.Bus, types.EventState, sym, 1, ts0, types.SymbolState{
		Symbol: sym, TradingDay: "2026-06-01", Session: types.SessionMain,
		Phase: types.PhaseHalted, HaltReason: types.HaltAwaitingSettlement, RP: 10000, TS: ts0,
	})
	publish(deps.Bus, types.EventRP, sym, 0, ts0, types.ReferencePrice{
		Symbol: sym, TradingDay: "2026-06-01", Session: types.SessionResult,
		B: 105.1, RP: 10252, PublishedAt: ts0,
		Source: types.RPSource{Kind: "settlement", MatchID: "M1", Version: 1},
		Settlement: &types.SettlementSummary{
			MatchID: "M1", Version: 1, Opponent: "TES", Score: "3:1",
			DPS: 0.145, G: 0.051, BBefore: 100, BAfter: 105.1,
		},
	})
	publish(deps.Bus, types.EventState, sym, 2, ts0+1000, types.SymbolState{
		Symbol: sym, TradingDay: "2026-06-01", Session: types.SessionResult,
		Phase: types.PhaseContinuous, RP: 10252, Last: 10252, LimitUp: 12302, LimitDown: 8202, TS: ts0 + 1000,
	})

	a := waitAlert(t, alertsCh, time.Second)
	if a.Kind != kindResume {
		t.Fatalf("kind=%s", a.Kind)
	}
	if a.Facts["settlement"] == nil {
		t.Fatal("expected settlement in facts")
	}
	if a.Confidence != "high" && a.NarrativeSource != "fallback" {
		// high when settlement cause survives the number check
		t.Logf("narrative=%q source=%s conf=%s", a.Narrative, a.NarrativeSource, a.Confidence)
	}
}

func TestBlockTrade(t *testing.T) {
	start := time.Date(2026, 6, 1, 10, 0, 0, 0, clock.Shanghai)
	deps, _, done := testDeps(t, start)
	defer done()
	svc := New(deps)
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() { defer close(runDone); _ = svc.Run(ctx) }()
	defer func() { cancel(); <-runDone }()
	waitReady(t, svc)

	alertsCh, unsub := deps.Bus.Subscribe("test", 16, types.EventAlert)
	defer unsub()

	sym := types.SymbolCode("100001")
	ts0 := types.TS(start.UnixMilli())
	publish(deps.Bus, types.EventState, sym, 1, ts0, types.SymbolState{
		Symbol: sym, TradingDay: "2026-06-01", Session: types.SessionMain,
		Phase: types.PhaseContinuous, RP: 10000, LimitUp: 12000, LimitDown: 8000, TS: ts0,
	})
	// 2% of 6000 float = 120 shares
	publish(deps.Bus, types.EventTrade, sym, 2, ts0, types.Trade{
		ID: 1, Symbol: sym, Price: 10000, Qty: 120, Kind: types.TradeContinuous,
		TradingDay: "2026-06-01", Session: types.SessionMain, TS: ts0,
	})
	a := waitAlert(t, alertsCh, 2*time.Second)
	if a.Kind != kindBlockTrade {
		t.Fatalf("kind=%s", a.Kind)
	}
}

func TestHTTPListAndReport(t *testing.T) {
	start := time.Date(2026, 6, 1, 10, 0, 0, 0, clock.Shanghai)
	deps, _, done := testDeps(t, start)
	defer done()
	svc := New(deps)

	a, err := svc.st.insert(types.Alert{
		Symbol: "100001", Kind: kindSurge, TriggerAt: types.TS(start.UnixMilli()),
		Facts: map[string]any{"symbol": "100001"}, Causes: nil,
		Narrative: "test", NarrativeSource: "template", Confidence: "medium",
	})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	svc.Routes(mux)

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/symbols/100001/alerts", nil))
	if rr.Code != 200 {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var body struct {
		Items      []types.Alert `json:"items"`
		Disclaimer string        `json:"disclaimer"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Items) != 1 || body.Disclaimer == "" {
		t.Fatalf("items=%d disclaimer=%q", len(body.Items), body.Disclaimer)
	}

	rr2 := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/alerts/"+strconv.FormatUint(a.ID, 10)+"/report", nil)
	mux.ServeHTTP(rr2, req)
	if rr2.Code != 200 {
		t.Fatalf("report status=%d", rr2.Code)
	}
}

func TestFallbackWhenNoCauses(t *testing.T) {
	cfg := defaultConfig()
	fc := FactCard{
		Symbol: "100001", Name: "BIN", Kind: kindSurge, TriggerAt: 1_764_408_000_000,
		Quote: QuoteFacts{Last: "103.00", Source: "marketdata", TS: 1},
	}
	n := composeNarrative(fc, fc.toMap(), nil, cfg)
	if n.source != "fallback" {
		t.Fatalf("source=%s", n.source)
	}
}

func TestDetectorBookShift(t *testing.T) {
	cfg := defaultConfig()
	cfg.BookShiftConfirmSeconds = 0 // fire immediately once the threshold is met
	sink := &memSink{}
	d := newDetector(cfg, []symbolInfo{{Code: "100001", Name: "BIN", Float: 6000}}, sink)
	ts := types.TS(1_000_000)
	d.handle(types.Event{Type: types.EventState, TS: ts, Payload: types.SymbolState{
		Symbol: "100001", TradingDay: "2026-06-01", Session: types.SessionMain,
		Phase: types.PhaseContinuous, RP: 10000, TS: ts,
	}}, ts)
	d.handle(types.Event{Type: types.EventDepth, Seq: 1, TS: ts, Payload: types.DepthSnapshot{
		Symbol: "100001", TS: ts,
		Bids: []types.Level{{Price: 9990, Qty: 100}},
		Asks: []types.Level{{Price: 10010, Qty: 100}},
	}}, ts)
	ts2 := ts + 60_000
	d.handle(types.Event{Type: types.EventDepth, Seq: 2, TS: ts2, Payload: types.DepthSnapshot{
		Symbol: "100001", TS: ts2,
		Bids: []types.Level{{Price: 9990, Qty: 40}}, // -60%
		Asks: []types.Level{{Price: 10010, Qty: 100}},
	}}, ts2)
	if len(sink.alerts) != 1 || sink.alerts[0].Kind != kindBookShift {
		t.Fatalf("got %#v", sink.alerts)
	}
}

type memSink struct{ alerts []types.Alert }

func (m *memSink) emit(a types.Alert, _ uint64)                  { m.alerts = append(m.alerts, a) }
func (m *memSink) lastAlertAt(types.SymbolCode) types.TS         { return 0 }
func (m *memSink) resumeExists(types.SymbolCode, types.TS) bool  { return false }

func TestModuleInterface(t *testing.T) {
	deps, _, done := testDeps(t, time.Date(2026, 1, 1, 0, 0, 0, 0, clock.Shanghai))
	defer done()
	var _ ports.Module = New(deps)
}

func waitReady(t *testing.T, s *Service) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		ready := s.cancel != nil
		s.mu.Unlock()
		if ready {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("service not ready")
}
