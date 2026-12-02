package app

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"

	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

// seedListings applies every *.json under <configDir>/listings via
// SessionControl.List. Same body shape as POST /internal/v1/listings.
// Idempotent: List no-ops when the symbol is already present with matching
// supply and IPO price. Missing or empty directories are fine (dev without seed).
func seedListings(ctx context.Context, control ports.SessionControl, configDir string) {
	if control == nil || configDir == "" {
		return
	}
	files, err := filepath.Glob(filepath.Join(configDir, "listings", "*.json"))
	if err != nil || len(files) == 0 {
		return
	}
	sort.Strings(files)
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			log.Printf("app: seed listing %s: %v", path, err)
			continue
		}
		var body struct {
			Stock     types.Stock          `json:"stock"`
			Initial   types.ReferencePrice `json:"initial"`
			PrevClose types.Cents          `json:"prev_close"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			log.Printf("app: seed listing %s: %v", path, err)
			continue
		}
		if body.Stock.Code == "" {
			log.Printf("app: seed listing %s: missing stock.code", path)
			continue
		}
		body.Initial.PrevClose = body.PrevClose
		if err := control.List(ctx, body.Stock, body.Initial); err != nil {
			log.Printf("app: seed listing %s (%s): %v", path, body.Stock.Code, err)
			continue
		}
		log.Printf("app: seeded listing %s from %s", body.Stock.Code, filepath.Base(path))
	}
}
