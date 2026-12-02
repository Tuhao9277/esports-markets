package types

// SessionKind is the 盘段. A trading day has one main session and, on match
// days, one result session with its own RP (doc 2.4).
type SessionKind string

const (
	SessionMain   SessionKind = "main"   // default overnight continuous (e.g. 21:30–04:30)
	SessionResult SessionKind = "result" // optional settlement-driven session after a match
)

// Phase is what the matching engine is doing for a symbol right now.
type Phase string

const (
	PhaseClosed     Phase = "closed"     // outside trading hours; orders rejected
	PhaseAuction    Phase = "auction"    // call auction: limit orders only, no matching until uncross
	PhaseContinuous Phase = "continuous" // order book matching
	PhaseBreak      Phase = "break"      // 09:25–09:30 and 11:30–13:00; orders rejected
	PhaseHalted     Phase = "halted"     // 停牌; orders rejected, resting orders voided
)

type AuctionKind string

const (
	AuctionNone      AuctionKind = ""
	AuctionOpen      AuctionKind = "open"
	AuctionClose     AuctionKind = "close"
	AuctionPostMatch AuctionKind = "post_match" // optional call auction while resume countdown runs
	AuctionPeriodic  AuctionKind = "periodic"   // grade C: every 30 min
	AuctionIPO       AuctionKind = "ipo"
)

type HaltReason string

const (
	HaltNone               HaltReason = ""
	HaltPreMatch           HaltReason = "pre_match" // T−60 min (T−3 h when lopsided)
	HaltInMatch            HaltReason = "in_match"
	HaltPostMatchResume    HaltReason = "post_match_resume"   // match over; resume countdown running
	HaltAwaitingSettlement HaltReason = "awaiting_settlement" // legacy alias kept for older clients
	HaltDataDelay          HaltReason = "data_delay"          // market-wide
	HaltPlayerEvent        HaltReason = "player_event"        // injury, ban, transfer: 30 min
	HaltManual             HaltReason = "manual"
	HaltSystem             HaltReason = "system"
	HaltDelisting          HaltReason = "delisting"
)

// StockStatus is the lifecycle stage (doc 4.4).
type StockStatus string

const (
	StockInquiry  StockStatus = "inquiry" // 3 trading days before listing: orders collected, no matching
	StockNew      StockStatus = "new"     // first 5 trading days: ±35%
	StockNormal   StockStatus = "normal"  // ±20%
	StockST       StockStatus = "st"      // ±10%
	StockDelisted StockStatus = "delisted"
)

// Stock is the static + slowly changing description of a listed symbol.
type Stock struct {
	Code        SymbolCode  `json:"code"`
	Name        string      `json:"name"` // display name = player ID, e.g. "BIN"
	Game        string      `json:"game"` // "lol"
	Region      string      `json:"region"`
	Team        string      `json:"team"`
	TeamShort   string      `json:"team_short"`
	Position    string      `json:"position"` // top | jungle | mid | bot | support
	Status      StockStatus `json:"status"`
	ListedOn    string      `json:"listed_on"` // trading day
	TotalSupply Qty         `json:"total_supply"`
	FloatShares Qty         `json:"float_shares"`
	MMInventory Qty         `json:"mm_inventory"`
	IPOPrice    Cents       `json:"ipo_price"`
	TickSize    Cents       `json:"tick_size"`
	MaxOrderQty Qty         `json:"max_order_qty"`
	PositionCap Qty         `json:"position_cap"`
	LimitPct    int64       `json:"limit_pct"` // 20, 35 (new) or 10 (ST)
	// Liquidity grade A/B/C decides the trading mode (doc 6.2). Empty until graded.
	Grade string `json:"grade"`
}

// SymbolState is the live trading state of one symbol. Published on the bus
// (EventState) whenever any field changes.
type SymbolState struct {
	Symbol      SymbolCode  `json:"symbol"`
	TradingDay  string      `json:"trading_day"`
	Session     SessionKind `json:"session"`
	Phase       Phase       `json:"phase"`
	AuctionKind AuctionKind `json:"auction_kind,omitempty"`
	HaltReason  HaltReason  `json:"halt_reason,omitempty"`
	HaltDetail  string      `json:"halt_detail,omitempty"`
	// B is the value center. Display only inside the exchange: float is fine.
	B         float64 `json:"b"`
	RP        Cents   `json:"rp"` // reference price of the current session
	LimitUp   Cents   `json:"limit_up"`
	LimitDown Cents   `json:"limit_down"`
	PrevClose Cents   `json:"prev_close"` // close of the previous session
	Last      Cents   `json:"last"`       // last trade price; 0 if none this session
	// PhaseEndsAt is when the current phase is scheduled to end; 0 if unknown
	// (e.g. halted for a match that has not finished).
	PhaseEndsAt TS `json:"phase_ends_at"`
	// ResumeAt is the expected resume time shown to users while halted; 0 if unknown.
	ResumeAt TS `json:"resume_at"`
	// ResumeCountdownSec is seconds until ResumeAt (ceil). Present while a
	// post-match resume countdown is running; 0 otherwise.
	ResumeCountdownSec int `json:"resume_countdown_sec,omitempty"`
	// MatchID is set while the halt is tied to a match.
	MatchID string `json:"match_id,omitempty"`
	// LowInfo is true when the upcoming match has p ≥ 0.85 or ≤ 0.15 (doc 3.3).
	LowInfo bool `json:"low_info"`
	TS      TS   `json:"ts"`
}

// MarketRules is the admin-visible subset of trading hours and limit bands.
type MarketRules struct {
	Timezone              string           `json:"timezone"`
	ContinuousStart       string           `json:"continuous_start"` // HH:MM
	ContinuousEnd         string           `json:"continuous_end"`   // HH:MM
	PostMatchResumeMinutes int             `json:"post_match_resume_minutes"`
	PriceLimitsPct        map[string]int64 `json:"price_limits_pct"`
	PriceLimitsDailyReset bool             `json:"price_limits_daily_reset"`
}

// ReferencePrice is what settlement publishes and the only thing the engine
// accepts as a session parameter (doc 8.1). Publishing it is also the
// permission to open that session.
type ReferencePrice struct {
	Symbol        SymbolCode  `json:"symbol"`
	TradingDay    string      `json:"trading_day"`
	Session       SessionKind `json:"session"`
	B             float64     `json:"b"`
	RP            Cents       `json:"rp"`
	Source        RPSource    `json:"source"`
	ParamsVersion string      `json:"params_version"`
	PublishedAt   TS          `json:"published_at"`
	// Settlement is present when Source.Kind == "settlement".
	Settlement *SettlementSummary `json:"settlement,omitempty"`
	// PrevClose is set by the gateway on a listing request only. It is not
	// part of the published reference-price document.
	PrevClose Cents `json:"-"`
}

// SessionClose is the price settlement reads as P (GET /internal/v1/symbols/{code}/close).
type SessionClose struct {
	Symbol     SymbolCode  `json:"symbol"`
	TradingDay string      `json:"trading_day"`
	Session    SessionKind `json:"session"`
	Closed     bool        `json:"closed"`
	Close      Cents       `json:"close"`
	HadTrades  bool        `json:"had_trades"`
	B          float64     `json:"b"`
	RP         Cents       `json:"rp"`
}

// EquityPoint is one day on the account equity curve.
type EquityPoint struct {
	TradingDay string `json:"trading_day"`
	Equity     Cents  `json:"equity"`
}

type RPSource struct {
	Kind    string `json:"kind"`               // "settlement" | "daily_roll" | "listing" | "correction"
	MatchID string `json:"match_id,omitempty"` // for settlement
	Version int    `json:"version"`            // idempotency key part: (symbol, trading_day, session, version)
}

// SettlementSummary is the public headline of one settlement. The full
// step-by-step trace lives in the settlement service (data API).
type SettlementSummary struct {
	MatchID  string  `json:"match_id"`
	Version  int     `json:"version"`
	Opponent string  `json:"opponent"`
	Score    string  `json:"score"` // e.g. "3:1"
	PSeries  float64 `json:"p_series"`
	DPS      float64 `json:"dps"`
	G        float64 `json:"g"`
	BBefore  float64 `json:"b_before"`
	BAfter   float64 `json:"b_after"`
}

// Match is the schedule entry the session scheduler needs for halts.
type Match struct {
	ID        string       `json:"id"`
	League    string       `json:"league"`
	Tier      string       `json:"tier"`   // worlds | msi | playoffs | regular | cup | secondary | showmatch
	Format    string       `json:"format"` // BO1 | BO3 | BO5
	StartTime TS           `json:"start_time"`
	EndTime   TS           `json:"end_time"` // 0 until finished
	Status    string       `json:"status"`   // scheduled | delayed | live | finished | canceled
	TeamA     string       `json:"team_a"`
	TeamB     string       `json:"team_b"`
	Winner    string       `json:"winner,omitempty"` // team name when known
	Symbols   []SymbolCode `json:"symbols"`          // listed players of both teams
	PSeriesA  float64      `json:"p_series_a"`       // pre-match expectation for team A; 0 if not computed
	Score     string       `json:"score,omitempty"`
	// Players carries injected per-player outcomes (KDA, win/loss) used by the
	// post-match resume reprice hook. Live feed research is out of scope;
	// callers may stub or omit fields.
	Players []MatchPlayerStat `json:"players,omitempty"`
}

// MatchPlayerStat is the public match outcome for one listed symbol.
type MatchPlayerStat struct {
	Symbol  SymbolCode `json:"symbol"`
	Team    string     `json:"team,omitempty"`
	Won     *bool      `json:"won,omitempty"`
	Kills   int        `json:"kills,omitempty"`
	Deaths  int        `json:"deaths,omitempty"`
	Assists int        `json:"assists,omitempty"`
	KDA     float64    `json:"kda,omitempty"` // (K+A)/max(D,1); 0 means derive from K/D/A
}

// HaltEvent is the audit record of one halt (table halt_events).
type HaltEvent struct {
	ID      uint64     `json:"id,string"`
	Scope   string     `json:"scope"` // "symbol" | "match" | "market"
	Symbol  SymbolCode `json:"symbol,omitempty"`
	MatchID string     `json:"match_id,omitempty"`
	Reason  HaltReason `json:"reason"`
	Detail  string     `json:"detail,omitempty"`
	StartAt TS         `json:"start_at"`
	EndAt   TS         `json:"end_at"` // 0 while active
}
