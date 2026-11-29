package social

import (
	"bytes"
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

type fakeAuth struct{ id types.AccountID }

func (f fakeAuth) AccountFrom(r *http.Request) (types.AccountID, bool) {
	if f.id == "" {
		return "", false
	}
	return f.id, true
}
func (f fakeAuth) IsAdmin(r *http.Request) bool { return false }

type fakeData struct{ tickers []types.Ticker }

func (f fakeData) Ticker(types.SymbolCode) (types.Ticker, bool) { return types.Ticker{}, false }
func (f fakeData) Tickers() []types.Ticker                      { return f.tickers }
func (f fakeData) Trades(types.SymbolCode, int) []types.Trade   { return nil }
func (f fakeData) Klines(types.SymbolCode, string, types.TS, types.TS, int) []types.Kline {
	return nil
}

type fakeLedger struct{}

func (fakeLedger) CreateAccount(context.Context, string, string, types.Cents) (types.Account, error) {
	return types.Account{}, nil
}
func (fakeLedger) Account(_ context.Context, id types.AccountID) (types.Account, error) {
	return types.Account{ID: id, Nickname: "alice"}, nil
}
func (fakeLedger) Positions(context.Context, types.AccountID) ([]types.Position, error) {
	return nil, nil
}
func (fakeLedger) Position(context.Context, types.AccountID, types.SymbolCode) (types.Position, error) {
	return types.Position{}, nil
}
func (fakeLedger) Freeze(context.Context, types.Order) error                  { return nil }
func (fakeLedger) Release(context.Context, types.Order) error                 { return nil }
func (fakeLedger) ApplyTrade(context.Context, types.Trade, types.Order, types.Order) error {
	return nil
}
func (fakeLedger) Transfer(context.Context, types.AccountID, types.AccountID, types.SymbolCode, types.Qty, types.Cents, string, string) error {
	return nil
}
func (fakeLedger) Entries(context.Context, types.AccountID, int) ([]types.LedgerEntry, error) {
	return nil, nil
}
func (fakeLedger) Reconcile(context.Context) (bool, []string, error) { return true, nil, nil }

func testDeps(t *testing.T) ports.Deps {
	t.Helper()
	db, err := store.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cfgDir, _ := filepath.Abs("../../../config")
	// Seed a user account for joins.
	_, _ = db.Exec(`INSERT INTO accounts(id, nickname, kind, status, cash_cents, frozen_cents, created_ms)
		VALUES('u_1','alice','user','active',0,0,1)`)
	_, _ = db.Exec(`INSERT INTO accounts(id, nickname, kind, status, cash_cents, frozen_cents, created_ms)
		VALUES('u_2','bob','user','active',0,0,1)`)
	_, _ = db.Exec(`INSERT INTO positions(account_id, symbol, qty, frozen_qty, cost_cents, realized_pnl_cents)
		VALUES('u_1','100001',10,0,100000,500),('u_2','100001',5,0,50000,-200)`)
	return ports.Deps{
		Clock: clock.NewManual(time.Date(2026, 6, 1, 12, 0, 0, 0, clock.Shanghai)),
		Bus:   bus.New(), DB: db, Auth: fakeAuth{id: "u_1"}, Ledger: fakeLedger{},
		Data: fakeData{tickers: []types.Ticker{
			{Symbol: "100001", ChangePct: 3.5, Turnover: 150000},
			{Symbol: "100002", ChangePct: -2.1, Turnover: 80000},
		}},
		ConfigDir: cfgDir, DataDir: t.TempDir(),
	}
}

func TestPostsFollowWatchlist(t *testing.T) {
	deps := testDeps(t)
	svc := New(deps)
	mux := http.NewServeMux()
	svc.Routes(mux)

	body := bytes.NewBufferString(`{"content":"hello BIN"}`)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("POST", "/api/v1/symbols/100001/posts", body))
	if rr.Code != 200 {
		t.Fatalf("create=%d %s", rr.Code, rr.Body.String())
	}
	var post Post
	if err := json.Unmarshal(rr.Body.Bytes(), &post); err != nil || post.ID == "" {
		t.Fatalf("post=%v err=%v", post, err)
	}

	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("POST", "/api/v1/posts/"+post.ID+"/like", nil))
	if rr.Code != 200 {
		t.Fatalf("like=%d", rr.Code)
	}

	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/symbols/100001/posts", nil))
	var list struct {
		Items []Post `json:"items"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &list)
	if len(list.Items) != 1 || !list.Items[0].LikedByMe || list.Items[0].Likes != 1 {
		t.Fatalf("list=%+v", list.Items)
	}

	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("PUT", "/api/v1/symbols/100001/follow", nil))
	if rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/watchlist", nil))
	var wl struct {
		Codes []string `json:"codes"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &wl)
	if len(wl.Codes) != 1 || wl.Codes[0] != "100001" {
		t.Fatalf("watchlist=%v", wl.Codes)
	}
}

func TestBoards(t *testing.T) {
	deps := testDeps(t)
	svc := New(deps)
	mux := http.NewServeMux()
	svc.Routes(mux)

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/boards/gainers?limit=10", nil))
	if rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	var body struct {
		Board string      `json:"board"`
		Items []BoardItem `json:"items"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	if body.Board != "gainers" || len(body.Items) == 0 || body.Items[0].Code != "100001" {
		t.Fatalf("%+v", body)
	}

	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/boards/pnl", nil))
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	if len(body.Items) < 2 || body.Items[0].Nickname != "alice" {
		t.Fatalf("pnl=%+v", body.Items)
	}
}

func TestModule(t *testing.T) {
	var _ ports.Module = New(testDeps(t))
}
