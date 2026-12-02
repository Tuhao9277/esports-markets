package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"esm/exchange/internal/clock"
	"esm/exchange/internal/store"
	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

type fakeAuth struct {
	admin bool
	id    types.AccountID
}

func (f fakeAuth) AccountFrom(*http.Request) (types.AccountID, bool) {
	if f.id == "" {
		return "", false
	}
	return f.id, true
}
func (f fakeAuth) IsAdmin(*http.Request) bool { return f.admin }

type fakeControl struct {
	mu      sync.Mutex
	halts   []types.HaltEvent
	nextID  uint64
	rps     []types.ReferencePrice
	close   types.SessionClose
	match   types.Match
	hasMatch bool
	settle  types.SettlementSummary
	hasSettle bool
}

func (f *fakeControl) PublishRP(context.Context, types.ReferencePrice) error { return nil }
func (f *fakeControl) PublishRPs(_ context.Context, items []types.ReferencePrice) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rps = append(f.rps, items...)
	return nil
}
func (f *fakeControl) UpsertMatch(context.Context, types.Match) error { return nil }
func (f *fakeControl) Halt(ctx context.Context, scope string, symbol types.SymbolCode, reason types.HaltReason, detail string) (types.HaltEvent, error) {
	return f.HaltUntil(ctx, scope, symbol, "", reason, detail, 0)
}
func (f *fakeControl) HaltUntil(_ context.Context, scope string, symbol types.SymbolCode, matchID string, reason types.HaltReason, detail string, _ types.TS) (types.HaltEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	ev := types.HaltEvent{ID: f.nextID, Scope: scope, Symbol: symbol, MatchID: matchID, Reason: reason, Detail: detail, StartAt: 1}
	f.halts = append(f.halts, ev)
	return ev, nil
}
func (f *fakeControl) Resume(_ context.Context, haltID uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.halts {
		if f.halts[i].ID == haltID {
			f.halts[i].EndAt = 2
			return nil
		}
	}
	return ports.ErrNotFound
}
func (f *fakeControl) List(context.Context, types.Stock, types.ReferencePrice) error { return nil }
func (f *fakeControl) Close(context.Context, types.SymbolCode) (types.SessionClose, error) {
	return f.close, nil
}
func (f *fakeControl) Halts(context.Context, types.SymbolCode, int) ([]types.HaltEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]types.HaltEvent{}, f.halts...)
	return out, nil
}
func (f *fakeControl) ReferencePrices(context.Context, types.SymbolCode, int) ([]types.ReferencePrice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]types.ReferencePrice{}, f.rps...), nil
}
func (f *fakeControl) NextMatch(context.Context, types.SymbolCode) (types.Match, bool, error) {
	return f.match, f.hasMatch, nil
}
func (f *fakeControl) LastSettlement(context.Context, types.SymbolCode) (types.SettlementSummary, bool, error) {
	return f.settle, f.hasSettle, nil
}
func (f *fakeControl) MarketRules(context.Context) (types.MarketRules, error) {
	return types.MarketRules{
		Timezone: "Asia/Shanghai", ContinuousStart: "21:30", ContinuousEnd: "04:30",
		PostMatchResumeMinutes: 5, PriceLimitsPct: map[string]int64{"normal": 20},
	}, nil
}
func (f *fakeControl) SetMarketRules(_ context.Context, rules types.MarketRules) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = rules
	return nil
}

type fakeLedger struct {
	accounts map[types.AccountID]types.Account
	ok       bool
	problems []string
}

func (f *fakeLedger) CreateAccount(context.Context, string, string, types.Cents) (types.Account, error) {
	return types.Account{}, nil
}
func (f *fakeLedger) Account(_ context.Context, id types.AccountID) (types.Account, error) {
	if a, ok := f.accounts[id]; ok {
		return a, nil
	}
	return types.Account{}, ports.ErrNotFound
}
func (f *fakeLedger) Positions(context.Context, types.AccountID) ([]types.Position, error) {
	return nil, nil
}
func (f *fakeLedger) Position(context.Context, types.AccountID, types.SymbolCode) (types.Position, error) {
	return types.Position{}, nil
}
func (f *fakeLedger) Freeze(context.Context, types.Order) error  { return nil }
func (f *fakeLedger) Release(context.Context, types.Order) error { return nil }
func (f *fakeLedger) ApplyTrade(context.Context, types.Trade, types.Order, types.Order) error {
	return nil
}
func (f *fakeLedger) Transfer(context.Context, types.AccountID, types.AccountID, types.SymbolCode, types.Qty, types.Cents, string, string) error {
	return nil
}
func (f *fakeLedger) Entries(context.Context, types.AccountID, int) ([]types.LedgerEntry, error) {
	return nil, nil
}
func (f *fakeLedger) Reconcile(context.Context) (bool, []string, error) {
	if f.problems == nil {
		f.problems = []string{}
	}
	return f.ok, f.problems, nil
}

type fakeMarket struct{}

func (fakeMarket) Stocks() []types.Stock { return nil }
func (fakeMarket) Stock(types.SymbolCode) (types.Stock, bool) {
	return types.Stock{Code: "100001", Name: "BIN"}, true
}
func (fakeMarket) State(types.SymbolCode) (types.SymbolState, bool) {
	return types.SymbolState{Symbol: "100001", Phase: types.PhaseContinuous, RP: 19306, B: 191.8}, true
}
func (fakeMarket) Depth(types.SymbolCode, int) (types.DepthSnapshot, bool) {
	return types.DepthSnapshot{}, false
}

func testDeps(t *testing.T, admin bool) (ports.Deps, *fakeControl, *fakeLedger) {
	t.Helper()
	db, err := store.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	_, _ = db.Exec(`INSERT INTO accounts(id, nickname, kind, status, cash_cents, frozen_cents, created_ms)
		VALUES('u_1','alice','user','active',10000,0,1)`)
	cfgDir := filepath.Join("..", "..", "..", "config")

	ctrl := &fakeControl{
		close: types.SessionClose{
			Symbol: "100001", TradingDay: "2026-11-29", Session: "main",
			Closed: true, Close: 19306, HadTrades: true, B: 191.797, RP: 19306,
		},
		match:    types.Match{ID: "m1", Status: "scheduled", TeamA: "BLG", TeamB: "TES"},
		hasMatch: true,
		settle:   types.SettlementSummary{MatchID: "m0", Version: 1, Score: "2:1"},
		hasSettle: true,
	}
	led := &fakeLedger{
		ok: true,
		accounts: map[types.AccountID]types.Account{
			"u_1": {ID: "u_1", Nickname: "alice", Kind: "user", Status: "active", Cash: 10000},
		},
	}
	deps := ports.Deps{
		Clock:     clock.NewManual(time.Date(2026, 11, 29, 12, 0, 0, 0, clock.Shanghai)),
		Auth:      fakeAuth{admin: admin, id: "ops"},
		Control:   ctrl,
		Ledger:    led,
		Market:    fakeMarket{},
		DB:        db,
		ConfigDir: cfgDir,
		DataDir:   t.TempDir(),
	}
	return deps, ctrl, led
}

func doJSON(t *testing.T, mux *http.ServeMux, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = httptest.NewRequest(method, path, bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.Header.Set("Authorization", "Bearer test-admin")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, r)
	return rr
}

func TestUnauthorized(t *testing.T) {
	deps, _, _ := testDeps(t, false)
	svc := New(deps)
	mux := http.NewServeMux()
	svc.Routes(mux)
	rr := doJSON(t, mux, "GET", "/admin/v1/audit-log", nil)
	if rr.Code != 401 {
		t.Fatalf("code=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestHaltResumeAndStatus(t *testing.T) {
	deps, ctrl, _ := testDeps(t, true)
	svc := New(deps)
	mux := http.NewServeMux()
	svc.Routes(mux)

	rr := doJSON(t, mux, "POST", "/admin/v1/halts", map[string]any{
		"scope": "symbol", "symbol": "100001", "reason": "manual", "detail": "ops",
	})
	if rr.Code != 200 {
		t.Fatalf("halt=%d %s", rr.Code, rr.Body.String())
	}
	var ev types.HaltEvent
	if err := json.Unmarshal(rr.Body.Bytes(), &ev); err != nil || ev.ID == 0 {
		t.Fatalf("ev=%v err=%v", rr.Body.String(), err)
	}

	rr = doJSON(t, mux, "POST", "/admin/v1/halts", map[string]any{
		"scope": "market", "reason": "data_delay",
	})
	if rr.Code != 400 {
		t.Fatalf("market without second_approver should 400, got %d %s", rr.Code, rr.Body.String())
	}
	rr = doJSON(t, mux, "POST", "/admin/v1/halts", map[string]any{
		"scope": "market", "reason": "data_delay", "second_approver": "bob",
	})
	if rr.Code != 200 {
		t.Fatalf("market halt=%d %s", rr.Code, rr.Body.String())
	}

	rr = doJSON(t, mux, "POST", "/admin/v1/halts/"+strconv.FormatUint(ev.ID, 10)+"/resume", nil)
	if rr.Code != 200 {
		t.Fatalf("resume=%d %s", rr.Code, rr.Body.String())
	}
	if ctrl.halts[0].EndAt == 0 {
		t.Fatal("expected resume to set EndAt")
	}

	rr = doJSON(t, mux, "GET", "/admin/v1/symbols/100001/status", nil)
	if rr.Code != 200 {
		t.Fatalf("status=%d %s", rr.Code, rr.Body.String())
	}
	var st map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &st)
	if st["symbol"] != "100001" {
		t.Fatalf("status=%v", st)
	}
	if _, ok := st["next_match"]; !ok {
		t.Fatal("missing next_match")
	}
	if _, ok := st["last_settlement"]; !ok {
		t.Fatal("missing last_settlement")
	}
}

func TestPublishRPAndClose(t *testing.T) {
	deps, ctrl, _ := testDeps(t, true)
	svc := New(deps)
	mux := http.NewServeMux()
	svc.Routes(mux)

	// BIN listing RP = 193.06 (data/bin/settlement/listing.json)
	rr := doJSON(t, mux, "POST", "/admin/v1/reference-prices", map[string]any{
		"items": []map[string]any{{
			"symbol": "100001", "trading_day": "2026-11-29", "session": "main",
			"b": 191.79705456242408, "rp": "193.06",
			"source": map[string]any{"kind": "listing", "version": 1},
			"params_version": "v1",
		}},
	})
	if rr.Code != 200 {
		t.Fatalf("publish=%d %s", rr.Code, rr.Body.String())
	}
	if len(ctrl.rps) != 1 || ctrl.rps[0].RP != 19306 {
		t.Fatalf("rps=%+v", ctrl.rps)
	}

	rr = doJSON(t, mux, "GET", "/admin/v1/symbols/100001/close", nil)
	if rr.Code != 200 {
		t.Fatalf("close=%d %s", rr.Code, rr.Body.String())
	}
	var cl types.SessionClose
	if err := json.Unmarshal(rr.Body.Bytes(), &cl); err != nil || !cl.Closed || cl.Close != 19306 {
		t.Fatalf("close=%+v err=%v body=%s", cl, err, rr.Body.String())
	}
}

func TestParamsRestrictReconcileAudit(t *testing.T) {
	deps, _, led := testDeps(t, true)
	svc := New(deps)
	mux := http.NewServeMux()
	svc.Routes(mux)

	rr := doJSON(t, mux, "GET", "/admin/v1/params", nil)
	if rr.Code != 200 {
		t.Fatalf("list params=%d %s", rr.Code, rr.Body.String())
	}
	var listed struct {
		Items []ParamVersion `json:"items"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &listed)
	if len(listed.Items) < 1 {
		t.Fatalf("expected config params, got %v", listed.Items)
	}

	rr = doJSON(t, mux, "POST", "/admin/v1/params", map[string]any{
		"version": "v9-test",
		"note":    "admin test version",
		"content": map[string]any{"version": "v9-test", "scoring": map[string]any{"alpha": 0.55}},
	})
	if rr.Code != 200 {
		t.Fatalf("create param=%d %s", rr.Code, rr.Body.String())
	}
	rr = doJSON(t, mux, "POST", "/admin/v1/params", map[string]any{
		"version": "v9-test",
		"content": map[string]any{"version": "v9-test"},
	})
	if rr.Code != 409 {
		t.Fatalf("dup param should 409, got %d", rr.Code)
	}

	rr = doJSON(t, mux, "POST", "/admin/v1/accounts/u_1/restrict", map[string]any{
		"status": "restricted", "reason": "suspected wash",
	})
	if rr.Code != 200 {
		t.Fatalf("restrict=%d %s", rr.Code, rr.Body.String())
	}
	// DB row updated; refresh fake ledger view used by subsequent Account reads.
	led.accounts["u_1"] = types.Account{ID: "u_1", Nickname: "alice", Kind: "user", Status: "restricted", Cash: 10000}

	rr = doJSON(t, mux, "PUT", "/admin/v1/restricted-list", map[string]any{
		"items": []map[string]any{
			{"account_id": "u_1", "symbol": "100001", "reason": "team affiliate"},
			{"account_id": "u_1", "symbol": "*", "reason": "cooldown"},
		},
	})
	if rr.Code != 200 {
		t.Fatalf("put restricted=%d %s", rr.Code, rr.Body.String())
	}
	rr = doJSON(t, mux, "GET", "/admin/v1/restricted-list", nil)
	if rr.Code != 200 {
		t.Fatalf("get restricted=%d %s", rr.Code, rr.Body.String())
	}
	var rl struct {
		Items []RestrictedItem `json:"items"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &rl)
	if len(rl.Items) != 2 {
		t.Fatalf("restricted=%+v", rl.Items)
	}

	rr = doJSON(t, mux, "POST", "/admin/v1/reconcile", nil)
	if rr.Code != 200 {
		t.Fatalf("reconcile=%d %s", rr.Code, rr.Body.String())
	}
	var rec struct {
		OK       bool     `json:"ok"`
		Problems []string `json:"problems"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &rec)
	if !rec.OK || rec.Problems == nil {
		t.Fatalf("reconcile=%+v", rec)
	}

	rr = doJSON(t, mux, "GET", "/admin/v1/audit-log?limit=50", nil)
	if rr.Code != 200 {
		t.Fatalf("audit=%d %s", rr.Code, rr.Body.String())
	}
	var al struct {
		Items []AuditEntry `json:"items"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &al)
	if len(al.Items) < 4 {
		t.Fatalf("audit too short: %+v", al.Items)
	}
}

