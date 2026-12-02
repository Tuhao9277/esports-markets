// Package config loads the shared /config directory.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"esm/exchange/pkg/types"
)

type Sessions struct {
	// Continuous is the continuous trading window [start, end) in HH:MM local
	// time. When end is earlier than start the window crosses midnight
	// (default 21:30 → 04:30 Asia/Shanghai).
	Continuous [2]string `json:"continuous"`

	// Legacy A-share fields (ignored when Continuous is set). Kept so older
	// config files still parse.
	OpenAuction        [2]string `json:"open_auction"`
	ContinuousAM       [2]string `json:"continuous_am"`
	ContinuousPM       [2]string `json:"continuous_pm"`
	CloseAuction       [2]string `json:"close_auction"`
	ResultSessionClose string    `json:"result_session_close"`

	AuctionNoCancelLastSeconds  int `json:"auction_no_cancel_last_seconds"`
	PreMatchHaltMinutes         int `json:"pre_match_halt_minutes"`
	LopsidedPreMatchHaltMinutes int `json:"lopsided_pre_match_halt_minutes"`
	SettlementDeadlineMinutes   int `json:"settlement_deadline_minutes"`
	PostMatchResumeMinutes      int `json:"post_match_resume_minutes"`
	PlayerEventHaltMinutes      int `json:"player_event_halt_minutes"`
	PeriodicAuctionMinutesC     int `json:"periodic_auction_minutes_grade_c"`
}

// ResumeReprice is the default market-making reprice policy applied when a
// match ends and trading is about to resume. Percentages are relative moves
// applied to the prior reference price.
type ResumeReprice struct {
	WinPct     float64 `json:"win_pct"`
	LossPct    float64 `json:"loss_pct"`
	HighKDA    float64 `json:"high_kda"`
	HighKDAPct float64 `json:"high_kda_pct"`
	LowKDA     float64 `json:"low_kda"`
	LowKDAPct  float64 `json:"low_kda_pct"`
}

type Orders struct {
	TickSize             types.Cents `json:"tick_size"`
	LotSize              types.Qty   `json:"lot_size"`
	MaxOrderQty          types.Qty   `json:"max_order_qty"`
	MaxOrderQtyGradeB    types.Qty   `json:"max_order_qty_grade_b"`
	PositionCap          types.Qty   `json:"position_cap"`
	RateLimitPerSecond   int         `json:"rate_limit_per_second"`
	MarketOrderMaxLevels int         `json:"market_order_max_levels"`
}

type Fees struct {
	RatePPM             int64       `json:"taker_and_maker_rate_ppm"`
	MinFee              types.Cents `json:"min_fee"`
	MakerRebatePPM      int64       `json:"maker_rebate_ppm"`
	MakerRebateDailyCap types.Cents `json:"maker_rebate_daily_cap"`
}

type StockDefaults struct {
	TotalSupply      types.Qty   `json:"total_supply"`
	FloatShares      types.Qty   `json:"float_shares"`
	MMInventory      types.Qty   `json:"mm_inventory"`
	StrategicReserve types.Qty   `json:"strategic_reserve"`
	IPOPrice         types.Cents `json:"ipo_price"`
}

type Accounts struct {
	RegistrationGrant types.Cents `json:"registration_grant"`
	MMInitialCash     types.Cents `json:"mm_initial_cash"`
}

// Market mirrors config/market.json. Sections owned by one module
// (market_maker, liquidity, alerts) stay raw so that module defines its own
// struct without touching this file.
type Market struct {
	Version              string           `json:"version"`
	Timezone             string           `json:"timezone"`
	TradingDays          string           `json:"trading_days"`
	Sessions             Sessions         `json:"sessions"`
	PriceLimitsPct       map[string]int64 `json:"price_limits_pct"`
	PriceLimitsDailyReset bool            `json:"price_limits_daily_reset"`
	ResumeReprice        ResumeReprice    `json:"resume_reprice"`
	Orders               Orders           `json:"orders"`
	Fees                 Fees             `json:"fees"`
	StockDefaults        StockDefaults    `json:"stock_defaults"`
	Accounts             Accounts         `json:"accounts"`
	MarketMaker          json.RawMessage  `json:"market_maker"`
	Liquidity            json.RawMessage  `json:"liquidity"`
	Alerts               json.RawMessage  `json:"alerts"`
}

type Symbol struct {
	Code            types.SymbolCode  `json:"code"`
	Name            string            `json:"name"`
	Game            string            `json:"game"`
	Region          string            `json:"region"`
	Position        string            `json:"position"`
	Team            string            `json:"team"`
	TeamShort       string            `json:"team_short"`
	Status          types.StockStatus `json:"status"`
	ListingBaseline string            `json:"listing_baseline"`
	SourceIDs       map[string]string `json:"source_ids"`
}

type Config struct {
	Dir     string
	Market  Market
	Symbols []Symbol
}

func Load(dir string) (*Config, error) {
	c := &Config{Dir: dir}
	if err := readJSON(filepath.Join(dir, "market.json"), &c.Market); err != nil {
		return nil, err
	}
	c.Market = NormalizeMarket(c.Market)
	var s struct {
		Symbols []Symbol `json:"symbols"`
	}
	if err := readJSON(filepath.Join(dir, "symbols.json"), &s); err != nil {
		return nil, err
	}
	c.Symbols = s.Symbols
	return c, nil
}

// NormalizeMarket fills defaults for the overnight session and resume policy.
func NormalizeMarket(m Market) Market {
	if m.Sessions.Continuous[0] == "" || m.Sessions.Continuous[1] == "" {
		// Fall back to legacy AM/PM continuous if present; otherwise overnight default.
		if m.Sessions.ContinuousAM[0] != "" && m.Sessions.ContinuousPM[1] != "" {
			m.Sessions.Continuous = [2]string{m.Sessions.ContinuousAM[0], m.Sessions.ContinuousPM[1]}
		} else {
			m.Sessions.Continuous = [2]string{"21:30", "04:30"}
		}
	}
	if m.Sessions.PostMatchResumeMinutes <= 0 {
		m.Sessions.PostMatchResumeMinutes = 5
	}
	if m.PriceLimitsPct == nil {
		m.PriceLimitsPct = map[string]int64{"normal": 20, "new": 35, "st": 10}
	}
	if _, ok := m.PriceLimitsPct["normal"]; !ok {
		m.PriceLimitsPct["normal"] = 20
	}
	if m.ResumeReprice == (ResumeReprice{}) {
		m.ResumeReprice = ResumeReprice{
			WinPct: 2, LossPct: -2, HighKDA: 5, HighKDAPct: 1.5, LowKDA: 1.5, LowKDAPct: -1.5,
		}
	}
	return m
}

// ParseClock parses "HH:MM" into a duration from local midnight.
func ParseClock(s string) (time.Duration, error) {
	hh, mm, ok := strings.Cut(strings.TrimSpace(s), ":")
	h, err1 := strconv.Atoi(hh)
	m, err2 := strconv.Atoi(mm)
	if !ok || err1 != nil || err2 != nil || h < 0 || h > 24 || m < 0 || m > 59 {
		return 0, fmt.Errorf("invalid time %q, want HH:MM", s)
	}
	if h == 24 {
		if m != 0 {
			return 0, fmt.Errorf("invalid time %q, want HH:MM", s)
		}
		return 24 * time.Hour, nil
	}
	return time.Duration(h)*time.Hour + time.Duration(m)*time.Minute, nil
}

// ContinuousWindow returns start/end offsets from midnight for the continuous
// session. overnight is true when the window crosses midnight.
func ContinuousWindow(s Sessions) (start, end time.Duration, overnight bool, err error) {
	start, err = ParseClock(s.Continuous[0])
	if err != nil {
		return 0, 0, false, err
	}
	end, err = ParseClock(s.Continuous[1])
	if err != nil {
		return 0, 0, false, err
	}
	return start, end, end <= start, nil
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
