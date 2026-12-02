// Command exchange is the dev-profile single binary: engine, sessions,
// ledger, gateway and every module, wired over the in-process bus.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"esm/exchange/internal/app"
	"esm/exchange/internal/clock"
	"esm/exchange/internal/config"
	"esm/exchange/internal/store"
	"esm/exchange/pkg/ports"
)

func main() {
	addr := flag.String("addr", ":8080", "HTTP listen address")
	configDir := flag.String("config", "../config", "path to the shared config directory")
	dataDir := flag.String("data", "./var", "directory for the database and module files")
	webDir := flag.String("web", "../web/dist", "built web assets; skipped when the directory is missing")
	nowFlag := flag.String("now", "", "optional simulated exchange time (RFC3339), e.g. 2026-11-29T10:00:00+08:00; advances with wall clock")
	flag.Parse()

	cfg, err := config.Load(*configDir)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if err := os.MkdirAll(*dataDir, 0o755); err != nil {
		log.Fatalf("data dir: %v", err)
	}
	db, err := store.Open(filepath.Join(*dataDir, "exchange.db"))
	if err != nil {
		log.Fatalf("database: %v", err)
	}
	defer db.Close()

	var clk ports.Clock = clock.Real{}
	if *nowFlag != "" {
		anchor, err := time.Parse(time.RFC3339, *nowFlag)
		if err != nil {
			log.Fatalf("now: %v", err)
		}
		clk = clock.NewSimulated(anchor)
		log.Printf("using simulated clock starting at %s (Asia/Shanghai)", anchor.In(clock.Shanghai).Format(time.RFC3339))
	}

	application, err := app.Build(cfg, db, clk, *dataDir, *webDir)
	if err != nil {
		log.Fatalf("build: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	application.Run(ctx)

	srv := &http.Server{Addr: *addr, Handler: application.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Printf("exchange listening on %s (%d symbols in config)", *addr, len(cfg.Symbols))
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
