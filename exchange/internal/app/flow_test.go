package app

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"context"

	"esm/exchange/internal/clock"
	"esm/exchange/internal/config"
	"esm/exchange/internal/mmclient"
	"esm/exchange/internal/store"
	"esm/exchange/pkg/types"
)

// Prices in this test are read from the settlement backfill
// (data/bin/settlement/listing.json, also shipped as config/listings/bin.json).
// That file is the debut-day model path (baseline 2019-02-25, as of
// 2026-11-29), not an exchange close and not a number invented here. If the
// file is missing or still on the old baseline, the test stops instead of
// substituting a price.
func TestRegisterBuyPositionReconcile(t *testing.T) {
	candidates := []string{
		filepath.Join("..", "..", "..", "data", "bin", "settlement", "listing.json"),
		filepath.Join("..", "..", "..", "config", "listings", "bin.json"),
		filepath.Join("..", "..", "..", "examples", "listing-bin.json"),
	}
	var (
		listingPath string
		raw         []byte
		err         error
	)
	for _, p := range candidates {
		raw, err = os.ReadFile(p)
		if err == nil {
			listingPath = p
			break
		}
	}
	if listingPath == "" {
		t.Fatalf("BIN listing file is not available (tried %v): %v. The real listing waits on the settlement backfill; this test will not invent a price.", candidates, err)
	}
	var listed struct {
		Initial struct {
			RP types.Cents `json:"rp"`
			B  float64     `json:"b"`
		} `json:"initial"`
		Basis struct {
			ListingBaseline string  `json:"listing_baseline"`
			AsOf            string  `json:"as_of"`
			RP              float64 `json:"rp"`
		} `json:"basis"`
		PrevClose types.Cents `json:"prev_close"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("listing json: %v", err)
	}
	if listed.Basis.ListingBaseline != "2019-02-25" || listed.Basis.AsOf != "2026-11-29" {
		t.Fatalf("listing file is not the debut-day sequence: baseline %q as_of %q", listed.Basis.ListingBaseline, listed.Basis.AsOf)
	}
	if listed.Initial.RP.String() != "193.06" || listed.PrevClose.String() != "193.06" || listed.Basis.RP != 193.06 {
		t.Fatalf("listing RP %s prev %s basis %v, want 193.06", listed.Initial.RP, listed.PrevClose, listed.Basis.RP)
	}
	if listed.Initial.B < 191.7 || listed.Initial.B > 191.9 {
		t.Fatalf("listing B %v is not the published debut-day close", listed.Initial.B)
	}

	cfg, err := config.Load(filepath.Join("..", "..", "..", "config"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	// 2026-11-29 22:00 is inside the overnight continuous window (21:30–04:30),
	// and it is the trading day the backfill published.
	when := time.Date(2026, 11, 29, 22, 0, 0, 0, clock.Shanghai)
	clk := clock.NewManual(when)
	t.Setenv("ESM_INTERNAL_TOKEN", "test-internal")
	application, err := Build(cfg, db, clk, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(application.Handler())
	t.Cleanup(srv.Close)

	res := call(t, srv, http.MethodPost, "/internal/v1/listings", "test-internal", raw)
	if res.Status != 200 {
		t.Fatalf("list BIN: %d %s", res.Status, res.Body)
	}
	again := call(t, srv, http.MethodPost, "/internal/v1/listings", "test-internal", raw)
	if again.Status != 200 {
		t.Fatalf("list BIN again: %d %s", again.Status, again.Body)
	}

	view := call(t, srv, http.MethodGet, "/api/v1/symbols/100001", "", nil)
	if view.Status != 200 {
		t.Fatalf("symbol: %d %s", view.Status, view.Body)
	}
	var sym struct {
		State struct {
			Phase string      `json:"phase"`
			RP    types.Cents `json:"rp"`
		} `json:"state"`
	}
	mustDecode(t, view.Body, &sym)
	if sym.State.Phase != string(types.PhaseContinuous) {
		t.Fatalf("phase %s, want continuous so the issuer offer can be bought", sym.State.Phase)
	}
	if sym.State.RP != listed.Initial.RP {
		t.Fatalf("live RP %s, listing file %s", sym.State.RP, listed.Initial.RP)
	}

	reg := call(t, srv, http.MethodPost, "/api/v1/auth/register", "", []byte(`{"nickname":"小明"}`))
	if reg.Status != 200 {
		t.Fatalf("register: %d %s", reg.Status, reg.Body)
	}
	var auth struct {
		Token   string `json:"token"`
		Account struct {
			ID   string      `json:"id"`
			Cash types.Cents `json:"cash"`
		} `json:"account"`
	}
	mustDecode(t, reg.Body, &auth)
	if auth.Token == "" || auth.Account.Cash != cfg.Market.Accounts.RegistrationGrant {
		t.Fatalf("register payload: %s", reg.Body)
	}
	dup := call(t, srv, http.MethodPost, "/api/v1/auth/register", "", []byte(`{"nickname":"小明"}`))
	if dup.Status != 409 {
		t.Fatalf("duplicate nickname: %d %s", dup.Status, dup.Body)
	}
	login := call(t, srv, http.MethodPost, "/api/v1/auth/login", "", []byte(`{"nickname":"小明"}`))
	if login.Status != 200 {
		t.Fatalf("login: %d %s", login.Status, login.Body)
	}

	unauth := call(t, srv, http.MethodPost, "/api/v1/orders", "", []byte(`{"cl_ord_id":"x","symbol":"100001","side":"buy","type":"limit","price":"140.43","qty":1}`))
	if unauth.Status != 401 {
		t.Fatalf("unauth order: %d", unauth.Status)
	}

	previewBody, _ := json.Marshal(map[string]any{
		"cl_ord_id": "preview", "symbol": "100001", "side": "buy", "type": "limit",
		"price": listed.Initial.RP.String(), "qty": 100,
	})
	prev := call(t, srv, http.MethodPost, "/api/v1/orders/preview", auth.Token, previewBody)
	if prev.Status != 200 {
		t.Fatalf("preview: %d %s", prev.Status, prev.Body)
	}
	var preview types.OrderPreview
	mustDecode(t, prev.Body, &preview)
	if preview.WouldReject != "" || preview.EstFillQty != 100 {
		t.Fatalf("issuer offer not buyable: %+v", preview)
	}

	orderBody, _ := json.Marshal(map[string]any{
		"cl_ord_id": "buy-1", "symbol": "100001", "side": "buy", "type": "limit",
		"price": listed.Initial.RP.String(), "qty": 100,
	})
	placed := call(t, srv, http.MethodPost, "/api/v1/orders", auth.Token, orderBody)
	if placed.Status != 200 {
		t.Fatalf("buy: %d %s", placed.Status, placed.Body)
	}
	var order types.Order
	mustDecode(t, placed.Body, &order)
	if order.Status != types.OrderFilled || order.Filled != 100 || order.Fee <= 0 {
		t.Fatalf("order %+v", order)
	}
	if order.TradingDay != "2026-11-29" {
		t.Fatalf("trading day %s", order.TradingDay)
	}

	fills := call(t, srv, http.MethodGet, "/api/v1/fills?symbol=100001", auth.Token, nil)
	if fills.Status != 200 {
		t.Fatalf("fills: %d %s", fills.Status, fills.Body)
	}
	var fillBody struct {
		Items []types.Fill `json:"items"`
	}
	mustDecode(t, fills.Body, &fillBody)
	if len(fillBody.Items) != 1 || fillBody.Items[0].Price != listed.Initial.RP || fillBody.Items[0].Qty != 100 {
		t.Fatalf("fills %+v, want 100 @ %s", fillBody.Items, listed.Initial.RP)
	}

	pos := call(t, srv, http.MethodGet, "/api/v1/positions", auth.Token, nil)
	if pos.Status != 200 {
		t.Fatalf("positions: %d %s", pos.Status, pos.Body)
	}
	var posBody struct {
		Items []struct {
			Symbol string      `json:"symbol"`
			Name   string      `json:"name"`
			Qty    types.Qty   `json:"qty"`
			Last   types.Cents `json:"last"`
		} `json:"items"`
	}
	mustDecode(t, pos.Body, &posBody)
	if len(posBody.Items) != 1 || posBody.Items[0].Symbol != "100001" || posBody.Items[0].Name != "BIN" || posBody.Items[0].Qty != 100 || posBody.Items[0].Last != listed.Initial.RP {
		t.Fatalf("position %+v", posBody.Items)
	}

	acct := call(t, srv, http.MethodGet, "/api/v1/account", auth.Token, nil)
	var acctBody struct {
		Account struct {
			Cash types.Cents `json:"cash"`
		} `json:"account"`
		Equity types.Cents `json:"equity"`
	}
	mustDecode(t, acct.Body, &acctBody)
	if acctBody.Account.Cash >= cfg.Market.Accounts.RegistrationGrant {
		t.Fatalf("cash did not fall: %s", acctBody.Account.Cash)
	}
	if acctBody.Equity >= cfg.Market.Accounts.RegistrationGrant {
		t.Fatalf("equity %s should be the grant minus fees", acctBody.Equity)
	}

	high, _ := json.Marshal(map[string]any{
		"cl_ord_id": "too-high", "symbol": "100001", "side": "buy", "type": "limit",
		"price": "999.99", "qty": 1,
	})
	rejected := call(t, srv, http.MethodPost, "/api/v1/orders", auth.Token, high)
	if rejected.Status != 200 {
		t.Fatalf("out of band status %d %s", rejected.Status, rejected.Body)
	}
	var bad types.Order
	mustDecode(t, rejected.Body, &bad)
	if bad.Status != types.OrderRejected || bad.RejectCode != types.RejectPriceBand {
		t.Fatalf("out of band %+v", bad)
	}

	maker := mmclient.New(application.Engine, application.Engine, application.Ledger, db, clk, 300, 10)
	for i := 0; i < 2; i++ {
		gotQty, err := maker.RequestReserveTopUp(context.Background(), "100001")
		if err != nil || gotQty != 300 {
			t.Fatalf("reserve top-up %d: %d %v", i, gotQty, err)
		}
	}
	if _, err := maker.RequestReserveTopUp(context.Background(), "100001"); err == nil {
		t.Fatal("third reserve top-up should hit the daily cap of 600")
	}
	inv, err := maker.Inventory(context.Background(), "100001")
	if err != nil || inv.Qty != 4600 {
		t.Fatalf("mm inventory %+v %v", inv, err)
	}

	rec := call(t, srv, http.MethodPost, "/internal/v1/reconcile", "test-internal", []byte(`{}`))
	if rec.Status != 200 {
		t.Fatalf("reconcile: %d %s", rec.Status, rec.Body)
	}
	var got struct {
		OK       bool     `json:"ok"`
		Problems []string `json:"problems"`
	}
	mustDecode(t, rec.Body, &got)
	if !got.OK || len(got.Problems) != 0 {
		t.Fatalf("books do not balance: %+v", got)
	}

	pos2 := call(t, srv, http.MethodGet, "/api/v1/positions", auth.Token, nil)
	mustDecode(t, pos2.Body, &posBody)
	if posBody.Items[0].Qty != 100 {
		t.Fatalf("position changed after the rejected order: %+v", posBody.Items)
	}
}

type httpResult struct {
	Status int
	Body   []byte
}

func call(t *testing.T, srv *httptest.Server, method, path, token string, body []byte) httpResult {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, srv.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token == "test-internal" && len(path) >= 10 && path[:10] == "/internal/" {
		req.Header.Set("X-Internal-Token", token)
	} else if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return httpResult{Status: res.StatusCode, Body: b}
}

func mustDecode(t *testing.T, b []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("json %s: %v", b, err)
	}
}
