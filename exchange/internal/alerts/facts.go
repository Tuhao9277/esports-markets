package alerts

import (
	"encoding/json"
	"math"

	"esm/exchange/pkg/types"
)

// FactCard is layer 1 of doc 4.5: structured, sourced values produced by the
// rule engine only. It follows contracts/schemas/fact_card.schema.json; the
// sections marked "extension" are additional properties the schema does not
// list yet (it does not forbid them).
type FactCard struct {
	Symbol     string           `json:"symbol"`
	Name       string           `json:"name"`
	Kind       string           `json:"kind"`
	TriggerAt  types.TS         `json:"trigger_at"`
	Session    string           `json:"session,omitempty"`
	Quote      QuoteFacts       `json:"quote"`
	Book       *BookFacts       `json:"book,omitempty"`
	Settlement *SettlementFacts `json:"settlement,omitempty"`
	Schedule   *ScheduleFacts   `json:"schedule,omitempty"`
	Sector     []SectorFact     `json:"sector,omitempty"`
	MM         *MMFacts         `json:"mm,omitempty"`
	BlockTrade *BlockFacts      `json:"block_trade,omitempty"`
	Limit      *LimitFacts      `json:"limit,omitempty"`     // extension
	Community  *CommunityFacts  `json:"community,omitempty"` // extension
}

type QuoteFacts struct {
	Last            string   `json:"last"`
	RP              string   `json:"rp,omitempty"`
	ChangePctWindow *float64 `json:"change_pct_window,omitempty"`
	ChangePctVsRP   *float64 `json:"change_pct_vs_rp,omitempty"`
	WindowSeconds   int      `json:"window_seconds,omitempty"`
	VolumeWindow    *int64   `json:"volume_window,omitempty"`
	TurnoverWindow  string   `json:"turnover_window,omitempty"`
	VolumeMultiple  *float64 `json:"volume_multiple,omitempty"`
	Source          string   `json:"source"`
	TS              types.TS `json:"ts"`
}

type BookFacts struct {
	BidQty5         int64    `json:"bid_qty_5"`
	AskQty5         int64    `json:"ask_qty_5"`
	BidQtyChangePct *float64 `json:"bid_qty_change_pct,omitempty"`
	AskQtyChangePct *float64 `json:"ask_qty_change_pct,omitempty"`
	BestAskQty      int64    `json:"best_ask_qty"`
	WindowSeconds   int      `json:"window_seconds,omitempty"` // extension
	Seq             uint64   `json:"-"`
	Source          string   `json:"source"`
	TS              types.TS `json:"ts"`
}

type SettlementFacts struct {
	MatchID     string   `json:"match_id"`
	Version     int      `json:"version,omitempty"` // extension: part of the source reference
	Opponent    string   `json:"opponent,omitempty"`
	Score       string   `json:"score,omitempty"`
	DPS         float64  `json:"dps"`
	G           float64  `json:"g"`
	BBefore     float64  `json:"b_before"`
	BAfter      float64  `json:"b_after"`
	RPBefore    string   `json:"rp_before,omitempty"`
	RPAfter     string   `json:"rp_after"`
	PublishedAt types.TS `json:"published_at"`
}

type ScheduleFacts struct {
	HasMatchToday  *bool    `json:"has_match_today,omitempty"`
	NextMatchID    string   `json:"next_match_id,omitempty"`
	NextMatchStart types.TS `json:"next_match_start,omitempty"`
	PSeries        *float64 `json:"p_series,omitempty"`
	Halted         bool     `json:"halted"`
	HaltReason     string   `json:"halt_reason,omitempty"` // extension
	HaltID         uint64   `json:"-"`
}

type SectorFact struct {
	Symbol    string  `json:"symbol"`
	Name      string  `json:"name"`
	Relation  string  `json:"relation"` // team | position
	ChangePct float64 `json:"change_pct"`
}

type MMFacts struct {
	Mode      string   `json:"mode"`
	Inventory int64    `json:"inventory"`
	TS        types.TS `json:"ts,omitempty"` // extension
}

type BlockFacts struct {
	Qty        int64   `json:"qty"`
	Price      string  `json:"price"`
	PctOfFloat float64 `json:"pct_of_float"`
}

// LimitFacts describes a limit lock or break (extension).
type LimitFacts struct {
	Side        string   `json:"side"` // up | down
	Price       string   `json:"price"`
	HoldSeconds int      `json:"hold_seconds,omitempty"`
	BreakPct    *float64 `json:"break_pct,omitempty"`
}

// CommunityFacts is the community heat at trigger time (extension), from the
// social module's "community" events.
type CommunityFacts struct {
	Heat1h    int      `json:"heat_1h"`
	Heat24h   int      `json:"heat_24h"`
	Followers int      `json:"followers"`
	Source    string   `json:"source"`
	TS        types.TS `json:"ts"`
}

// toMap gives the JSON object form stored in Alert.Facts.
func (f FactCard) toMap() map[string]any {
	b, _ := json.Marshal(f)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	return m
}

func round2(x float64) float64 { return math.Round(x*100) / 100 }

func pf(x float64) *float64 { return &x }

func pctChange(now, base types.Cents) float64 {
	if base == 0 {
		return 0
	}
	return round2(float64(now-base) / float64(base) * 100)
}
