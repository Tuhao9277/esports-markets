// Package config loads the shared /config directory.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"esm/exchange/pkg/types"
)

type Sessions struct {
	OpenAuction                 [2]string `json:"open_auction"`
	ContinuousAM                [2]string `json:"continuous_am"`
	ContinuousPM                [2]string `json:"continuous_pm"`
	CloseAuction                [2]string `json:"close_auction"`
	ResultSessionClose          string    `json:"result_session_close"`
	AuctionNoCancelLastSeconds  int       `json:"auction_no_cancel_last_seconds"`
	PreMatchHaltMinutes         int       `json:"pre_match_halt_minutes"`
	LopsidedPreMatchHaltMinutes int       `json:"lopsided_pre_match_halt_minutes"`
	SettlementDeadlineMinutes   int       `json:"settlement_deadline_minutes"`
	PostMatchResumeMinutes      int       `json:"post_match_resume_minutes"`
	PlayerEventHaltMinutes      int       `json:"player_event_halt_minutes"`
	PeriodicAuctionMinutesC     int       `json:"periodic_auction_minutes_grade_c"`
}

type Breaker struct {
	Pct     int64  `json:"pct"`
	Action  string `json:"action"` // cooling_auction | halt | halt_session
	Seconds int    `json:"seconds"`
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
	Version        string           `json:"version"`
	Timezone       string           `json:"timezone"`
	TradingDays    string           `json:"trading_days"`
	Sessions       Sessions         `json:"sessions"`
	PriceLimitsPct map[string]int64 `json:"price_limits_pct"`
	Breakers       []Breaker        `json:"breakers"`
	Orders         Orders           `json:"orders"`
	Fees           Fees             `json:"fees"`
	StockDefaults  StockDefaults    `json:"stock_defaults"`
	Accounts       Accounts         `json:"accounts"`
	MarketMaker    json.RawMessage  `json:"market_maker"`
	Liquidity      json.RawMessage  `json:"liquidity"`
	Alerts         json.RawMessage  `json:"alerts"`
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
	var s struct {
		Symbols []Symbol `json:"symbols"`
	}
	if err := readJSON(filepath.Join(dir, "symbols.json"), &s); err != nil {
		return nil, err
	}
	c.Symbols = s.Symbols
	return c, nil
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
