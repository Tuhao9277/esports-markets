// Package app wires the exchange into one process: ledger, risk, engine,
// session, the market-maker client and the gateway, then the other modules.
package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"esm/exchange/internal/admin"
	"esm/exchange/internal/alerts"
	"esm/exchange/internal/bus"
	"esm/exchange/internal/config"
	"esm/exchange/internal/engine"
	"esm/exchange/internal/gateway"
	"esm/exchange/internal/ledger"
	"esm/exchange/internal/liquidity"
	"esm/exchange/internal/marketdata"
	"esm/exchange/internal/mm"
	"esm/exchange/internal/mmclient"
	"esm/exchange/internal/risk"
	"esm/exchange/internal/session"
	"esm/exchange/internal/social"
	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

// App is the running exchange.
type App struct {
	mux     *http.ServeMux
	modules []ports.Module
	Session *session.Manager
	Engine  *engine.Exchange
	Ledger  *ledger.Ledger
	Clock   ports.Clock
}

func (a *App) Handler() http.Handler { return a.mux }

// Tick applies the session timetable at the current clock. Tests move a
// manual clock and then call Tick. Run does the same on a wall-clock ticker.
func (a *App) Tick(ctx context.Context) error { return a.Session.Tick(ctx) }

// Run starts every module and the session clock. It returns when ctx ends.
func (a *App) Run(ctx context.Context) {
	for _, m := range a.modules {
		go func(m ports.Module) {
			if err := m.Run(ctx); err != nil && ctx.Err() == nil {
				log.Printf("module %s stopped: %v", m.Name(), err)
			}
		}(m)
	}
	go func() {
		if err := a.Session.Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("session stopped: %v", err)
		}
	}()
}

// Build opens nothing itself: the caller owns the database.
func Build(cfg *config.Config, db *sql.DB, clk ports.Clock, dataDir, webDir string) (*App, error) {
	b := bus.New()
	led, err := ledger.New(db, clk, ledger.Fees{RatePPM: cfg.Market.Fees.RatePPM, MinFee: cfg.Market.Fees.MinFee})
	if err != nil {
		return nil, err
	}
	rk := risk.New(risk.Config{
		MaxOrderQtyGradeB:  cfg.Market.Orders.MaxOrderQtyGradeB,
		RateLimitPerSecond: cfg.Market.Orders.RateLimitPerSecond,
	}, clk, db)
	eng, err := engine.New(db, clk, b, rk, led, engineOptions(cfg.Market))
	if err != nil {
		return nil, err
	}
	ses, err := session.New(db, clk, b, eng, led, cfg.Market)
	if err != nil {
		return nil, err
	}
	perReq, dailyPct := reserveLimits(cfg.Market.MarketMaker)
	client := mmclient.New(eng, eng, led, db, clk, perReq, dailyPct)

	deps := ports.Deps{
		Clock: clk, Bus: b, DB: db, Trading: eng, Market: eng, Control: ses, Ledger: led,
		DataDir: dataDir, ConfigDir: cfg.Dir,
	}
	gw := gateway.New(deps, cfg)
	deps.Auth = gw
	md := marketdata.New(deps)
	// Social boards (and any later reader of ports.MarketData) need the live
	// marketdata service, not a nil Deps.Data.
	deps.Data = md
	mmDeps := deps
	mmDeps.MM = client

	modules := []ports.Module{
		gw,
		md,
		mm.New(mmDeps),
		alerts.New(deps),
		social.New(deps),
		liquidity.New(deps),
		admin.New(deps),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		names := make([]string, 0, len(modules)+1)
		for _, m := range modules {
			names = append(names, m.Name())
		}
		names = append(names, "session")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":             true,
			"market_version": cfg.Market.Version,
			"symbols":        len(cfg.Symbols),
			"modules":        names,
		})
	})
	for _, m := range modules {
		m.Routes(mux)
	}
	if webDir != "" {
		if st, err := os.Stat(webDir); err == nil && st.IsDir() {
			files := http.FileServer(http.Dir(webDir))
			mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/internal/") || strings.HasPrefix(r.URL.Path, "/admin/") || r.URL.Path == "/ws" {
					http.NotFound(w, r)
					return
				}
				files.ServeHTTP(w, r)
			}))
		}
	}
	return &App{mux: mux, modules: modules, Session: ses, Engine: eng, Ledger: led, Clock: clk}, nil
}

func engineOptions(m config.Market) engine.Options {
	opt := engine.Options{MarketOrderLevels: m.Orders.MarketOrderMaxLevels}
	if m.Sessions.AuctionNoCancelLastSeconds > 0 {
		opt.NoCancelLast = time.Duration(m.Sessions.AuctionNoCancelLastSeconds) * time.Second
	}
	for _, b := range m.Breakers {
		switch b.Action {
		case "cooling_auction":
			opt.CoolingPct = b.Pct
			if b.Seconds > 0 {
				opt.CoolingFor = time.Duration(b.Seconds) * time.Second
			}
		case "halt":
			opt.HaltPct = b.Pct
			if b.Seconds > 0 {
				opt.HaltFor = time.Duration(b.Seconds) * time.Second
			}
		case "halt_session":
			opt.SessionPct = b.Pct
		}
	}
	return opt
}

func reserveLimits(raw json.RawMessage) (types.Qty, int64) {
	var body struct {
		ReserveTopUp struct {
			QtyPerTransfer     int64 `json:"qty_per_transfer"`
			DailyCapPctOfFloat int64 `json:"daily_cap_pct_of_float"`
		} `json:"reserve_topup"`
	}
	_ = json.Unmarshal(raw, &body)
	return types.Qty(body.ReserveTopUp.QtyPerTransfer), body.ReserveTopUp.DailyCapPctOfFloat
}
