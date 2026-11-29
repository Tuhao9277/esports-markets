package mm

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"esm/exchange/internal/config"
	"esm/exchange/pkg/types"
)

// params mirrors market_maker in config/market.json (doc 5.3–5.5).
type params struct {
	MidWeightRP                  float64            `json:"mid_weight_rp"`
	MidWeightLast                float64            `json:"mid_weight_last"`
	Gamma                        map[string]float64 `json:"gamma"`
	SigmaWindowDays              int                `json:"sigma_window_days"`
	SigmaFloor                   float64            `json:"sigma_floor"`
	SigmaCap                     float64            `json:"sigma_cap"`
	SigmaResumeMultiplier        float64            `json:"sigma_resume_multiplier"`
	KappaWindowMinutes           int                `json:"kappa_window_minutes"`
	TargetInventoryPctOfFloat    float64            `json:"target_inventory_pct_of_float"`
	InventoryLimitPctOfFloat     float64            `json:"inventory_limit_pct_of_float"`
	WarnRatio                    float64            `json:"warn_ratio"`
	MinQuoteQty                  types.Qty          `json:"min_quote_qty"`
	MinQuoteQtyNew               types.Qty          `json:"min_quote_qty_new"`
	MinQuoteLifetimeSeconds      int                `json:"min_quote_lifetime_seconds"`
	MaxSpreadPct                 map[string]float64 `json:"max_spread_pct"`
	NoAddBeforeHaltSeconds       int                `json:"no_add_before_halt_seconds"`
	NeutralizeBeforeCloseMinutes int                `json:"neutralize_before_close_minutes"`
	ReserveTopUp                 struct {
		TriggerNetSoldPctOfFloat float64   `json:"trigger_net_sold_pct_of_float"`
		TriggerMinutes           int       `json:"trigger_minutes"`
		QtyPerTransfer           types.Qty `json:"qty_per_transfer"`
		DailyCapPctOfFloat       float64   `json:"daily_cap_pct_of_float"`
	} `json:"reserve_topup"`
}

// defaultGrade is used for a stock that has not been graded yet. gamma has an
// explicit "default" equal to grade B, so the spread cap follows grade B too.
const defaultGrade = "B"

func (p *params) validate() error {
	switch {
	case p.MidWeightRP <= 0 || p.MidWeightLast < 0:
		return errors.New("mid_weight_rp must be > 0 and mid_weight_last >= 0")
	case p.gamma("") <= 0:
		return errors.New("gamma.default (or gamma.B) must be > 0")
	case p.SigmaFloor <= 0 || p.SigmaCap < p.SigmaFloor:
		return errors.New("sigma_floor must be > 0 and <= sigma_cap")
	case p.maxSpreadPct("") <= 0:
		return errors.New("max_spread_pct.B must be > 0")
	case p.InventoryLimitPctOfFloat <= 0 || p.WarnRatio <= 0 || p.WarnRatio > 1:
		return errors.New("inventory_limit_pct_of_float must be > 0 and warn_ratio in (0, 1]")
	case p.MinQuoteQty <= 0:
		return errors.New("min_quote_qty must be > 0")
	}
	return nil
}

func (p *params) gamma(grade string) float64 {
	if g, ok := p.Gamma[grade]; ok && g > 0 {
		return g
	}
	if g, ok := p.Gamma["default"]; ok && g > 0 {
		return g
	}
	return p.Gamma[defaultGrade]
}

func (p *params) maxSpreadPct(grade string) float64 {
	if v, ok := p.MaxSpreadPct[grade]; ok && v > 0 {
		return v
	}
	return p.MaxSpreadPct[defaultGrade]
}

func (p *params) quoteQty(status types.StockStatus) types.Qty {
	if status == types.StockNew && p.MinQuoteQtyNew > p.MinQuoteQty {
		return p.MinQuoteQtyNew
	}
	return p.MinQuoteQty
}

// calendar is the part of the public trading schedule the quote model needs
// for T−t (doc 5.3: 当日剩余交易时间占比). Offsets are from local midnight.
type calendar struct {
	loc                *time.Location
	amStart, amEnd     time.Duration
	pmStart, pmEnd     time.Duration
	resultClose        time.Duration
	auctionNoCancel    time.Duration
	limitPctByStatus   map[string]int64
	defaultLimitPctVal int64
}

func loadSettings(configDir string) (*params, *calendar, types.Qty, error) {
	cfg, err := config.Load(configDir)
	if err != nil {
		return nil, nil, 0, err
	}
	return settingsFrom(&cfg.Market)
}

func settingsFrom(m *config.Market) (*params, *calendar, types.Qty, error) {
	if len(m.MarketMaker) == 0 {
		return nil, nil, 0, errors.New("market.json: market_maker section is missing")
	}
	p := &params{}
	if err := json.Unmarshal(m.MarketMaker, p); err != nil {
		return nil, nil, 0, fmt.Errorf("market.json market_maker: %w", err)
	}
	if err := p.validate(); err != nil {
		return nil, nil, 0, fmt.Errorf("market.json market_maker: %w", err)
	}
	// One resting order stays within the public single-order cap. System
	// accounts are exempt from it (requirements analysis #18); staying inside
	// it anyway means a quote is accepted even if the gate is applied to them.
	maxOrder := m.Orders.MaxOrderQty
	if maxOrder <= 0 {
		maxOrder = 500
	}

	cal := &calendar{loc: loadLocation(m.Timezone), limitPctByStatus: m.PriceLimitsPct, defaultLimitPctVal: 20}
	if v, ok := m.PriceLimitsPct["normal"]; ok && v > 0 {
		cal.defaultLimitPctVal = v
	}
	var perr error
	parse := func(s string) time.Duration {
		d, err := parseClock(s)
		if err != nil && perr == nil {
			perr = err
		}
		return d
	}
	cal.amStart, cal.amEnd = parse(m.Sessions.ContinuousAM[0]), parse(m.Sessions.ContinuousAM[1])
	cal.pmStart, cal.pmEnd = parse(m.Sessions.ContinuousPM[0]), parse(m.Sessions.ContinuousPM[1])
	cal.resultClose = parse(m.Sessions.ResultSessionClose)
	if perr != nil {
		return nil, nil, 0, fmt.Errorf("market.json sessions: %w", perr)
	}
	cal.auctionNoCancel = time.Duration(m.Sessions.AuctionNoCancelLastSeconds) * time.Second
	return p, cal, maxOrder, nil
}

func loadLocation(name string) *time.Location {
	if name != "" {
		if loc, err := time.LoadLocation(name); err == nil {
			return loc
		}
	}
	// No tzdata on the host: the exchange runs on Asia/Shanghai, which has no DST.
	return time.FixedZone("Asia/Shanghai", 8*3600)
}

func parseClock(s string) (time.Duration, error) {
	hh, mm, ok := strings.Cut(s, ":")
	h, err1 := strconv.Atoi(hh)
	m, err2 := strconv.Atoi(mm)
	if !ok || err1 != nil || err2 != nil || h < 0 || h > 24 || m < 0 || m > 59 {
		return 0, fmt.Errorf("invalid time %q, want HH:MM", s)
	}
	return time.Duration(h)*time.Hour + time.Duration(m)*time.Minute, nil
}

func (c *calendar) limitPct(stock types.Stock) int64 {
	if stock.LimitPct > 0 {
		return stock.LimitPct
	}
	if v, ok := c.limitPctByStatus[string(stock.Status)]; ok && v > 0 {
		return v
	}
	return c.defaultLimitPctVal
}

// remaining returns how much continuous trading is left in the session and
// how long the session's continuous trading is in total. For the result
// session the start is not scheduled, so the caller passes when it first saw
// the session open.
func (c *calendar) remaining(now time.Time, session types.SessionKind, sessionStart time.Time) (remain, total time.Duration) {
	local := now.In(c.loc)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, c.loc)
	at := local.Sub(midnight)

	if session == types.SessionResult {
		start := at
		if !sessionStart.IsZero() {
			start = sessionStart.In(c.loc).Sub(midnight)
		}
		if start > at {
			start = at
		}
		return clampDur(c.resultClose-at, 0, c.resultClose-start), maxDur(c.resultClose-start, 0)
	}

	am := c.amEnd - c.amStart
	pm := c.pmEnd - c.pmStart
	total = am + pm
	remain = clampDur(c.amEnd-at, 0, am) + clampDur(c.pmEnd-at, 0, pm)
	return remain, total
}

func clampDur(d, lo, hi time.Duration) time.Duration {
	if d < lo {
		return lo
	}
	if d > hi {
		return hi
	}
	return d
}

func maxDur(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}
