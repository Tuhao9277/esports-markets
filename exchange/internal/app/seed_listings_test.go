package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"esm/exchange/internal/clock"
	"esm/exchange/internal/config"
	"esm/exchange/internal/store"
)

// Fresh Build with the repo config dir must expose BIN without a listing curl.
func TestSeedListingsAutoListsBIN(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "..", "config"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	when := time.Date(2026, 11, 29, 22, 0, 0, 0, clock.Shanghai)
	clk := clock.NewManual(when)
	application, err := Build(cfg, db, clk, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(application.Handler())
	t.Cleanup(srv.Close)

	res := call(t, srv, http.MethodGet, "/api/v1/symbols", "", nil)
	if res.Status != 200 {
		t.Fatalf("symbols: %d %s", res.Status, res.Body)
	}
	var body struct {
		Items []struct {
			Stock struct {
				Code string `json:"code"`
				Name string `json:"name"`
			} `json:"stock"`
			State struct {
				RP string `json:"rp"`
			} `json:"state"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(res.Body), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	found := false
	for _, it := range body.Items {
		if it.Stock.Code == "100001" && it.Stock.Name == "BIN" {
			found = true
			if it.State.RP != "193.06" {
				t.Fatalf("BIN RP %s, want 193.06 from config/listings/bin.json", it.State.RP)
			}
			break
		}
	}
	if !found {
		t.Fatalf("BIN (100001) missing after Build; seed listings did not apply: %s", res.Body)
	}

	// Second Build against the same DB must stay idempotent.
	again, err := Build(cfg, db, clk, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	_ = again
}
