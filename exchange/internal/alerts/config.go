package alerts

import (
	"encoding/json"
	"fmt"

	"esm/exchange/internal/config"
	"esm/exchange/pkg/types"
)

// Config mirrors the "alerts" section of config/market.json (doc 4.5).
type Config struct {
	SurgeWindowSeconds       int      `json:"surge_window_seconds"`
	SurgePct                 float64  `json:"surge_pct"`
	SurgePctAfterResume      float64  `json:"surge_pct_after_resume"`
	ResumeWindowSeconds      int      `json:"resume_window_seconds"`
	VolumeWindowSeconds      int      `json:"volume_window_seconds"`
	VolumeMultiple           float64  `json:"volume_multiple"`
	LimitHoldSeconds         int      `json:"limit_hold_seconds"`
	LimitBreakPct            float64  `json:"limit_break_pct"`
	BookShiftWindowSeconds   int      `json:"book_shift_window_seconds"`
	BookShiftPct             float64  `json:"book_shift_pct"`
	BlockTradePctOfFloat     float64  `json:"block_trade_pct_of_float"`
	PerSymbolCooldownSeconds int      `json:"per_symbol_cooldown_seconds"`
	RetentionDays            int      `json:"retention_days"`
	BannedWords              []string `json:"banned_words"`

	// The keys below are not in config/market.json yet; the defaults apply
	// until the contract owner adds them.

	// VolumeBaselineDays is the "近 20 日" of the volume rule.
	VolumeBaselineDays int `json:"volume_baseline_days"`
	// BookShiftConfirmSeconds: a book shift must persist this long before it
	// counts, so a cancel/replace by the market maker is not reported.
	BookShiftConfirmSeconds int `json:"book_shift_confirm_seconds"`
}

// defaultConfig holds the thresholds of doc 4.5.
func defaultConfig() Config {
	return Config{
		SurgeWindowSeconds:       180,
		SurgePct:                 3,
		SurgePctAfterResume:      2,
		ResumeWindowSeconds:      300,
		VolumeWindowSeconds:      300,
		VolumeMultiple:           5,
		LimitHoldSeconds:         30,
		LimitBreakPct:            1,
		BookShiftWindowSeconds:   60,
		BookShiftPct:             50,
		BlockTradePctOfFloat:     2,
		PerSymbolCooldownSeconds: 600,
		RetentionDays:            7,
		BannedWords:              []string{"利好", "利空", "必然", "确认", "内幕"},
		VolumeBaselineDays:       20,
		BookShiftConfirmSeconds:  2,
	}
}

// symbolInfo is the static description the FactCard needs.
type symbolInfo struct {
	Code      types.SymbolCode
	Name      string
	Team      string
	TeamShort string
	Position  string
	Float     types.Qty
}

func loadConfig(dir string) (Config, []symbolInfo, error) {
	cfg := defaultConfig()
	if dir == "" {
		return cfg, nil, fmt.Errorf("no config directory")
	}
	c, err := config.Load(dir)
	if err != nil {
		return cfg, nil, err
	}
	if len(c.Market.Alerts) > 0 {
		if err := json.Unmarshal(c.Market.Alerts, &cfg); err != nil {
			return defaultConfig(), nil, fmt.Errorf("market.json alerts: %w", err)
		}
	}
	var syms []symbolInfo
	for _, s := range c.Symbols {
		syms = append(syms, symbolInfo{
			Code: s.Code, Name: s.Name, Team: s.Team, TeamShort: s.TeamShort,
			Position: s.Position, Float: c.Market.StockDefaults.FloatShares,
		})
	}
	return cfg, syms, nil
}
