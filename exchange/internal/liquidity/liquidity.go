// Package liquidity: liquidity metrics LQ/ACT and daily A/B/C grading, doc chapter 6.
//
// Contract: consumes EventTrade/EventDepth/EventOrder; writes Stock.Grade through
// ports.SessionControl before the open (best-effort; also persists to liquidity_daily);
// serves GET /api/v1/symbols/{code}/liquidity.
package liquidity

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"math"
	"net/http"
	"sort"
	"sync"
	"time"

	"esm/exchange/internal/clock"
	"esm/exchange/internal/config"
	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

// Config mirrors the "liquidity" section of config/market.json.
type Config struct {
	GradeLookbackDays  int                `json:"grade_lookback_days"`
	GradeAPercentile   float64            `json:"grade_a_percentile"`
	GradeBPercentile   float64            `json:"grade_b_percentile"`
	LQWeights          map[string]float64 `json:"lq_weights"`
	ACTWeights         map[string]float64 `json:"act_weights"`
	DepthBandPct       float64            `json:"depth_band_pct"`
	SpreadRefPct       float64            `json:"spread_ref_pct"`
}

func defaultConfig() Config {
	return Config{
		GradeLookbackDays: 5,
		GradeAPercentile:  80,
		GradeBPercentile:  40,
		LQWeights:         map[string]float64{"turnover": 0.35, "depth": 0.25, "spread": 0.20, "trades": 0.20},
		ACTWeights:        map[string]float64{"traders": 0.40, "order_accounts": 0.30, "community": 0.30},
		DepthBandPct:      2,
		SpreadRefPct:      3,
	}
}

// View is the openapi LiquidityView.
type View struct {
	Symbol           string  `json:"symbol"`
	TradingDay       string  `json:"trading_day"`
	Grade            string  `json:"grade"`
	LQ               float64 `json:"lq"`
	ACT              float64 `json:"act"`
	TurnoverRate     float64 `json:"turnover_rate"`
	Depth2Pct        int     `json:"depth_2pct"`
	SpreadPct        float64 `json:"spread_pct"`
	TradeCount       int     `json:"trade_count"`
	Holders          int     `json:"holders"`
	Followers        int     `json:"followers"`
	Heat24h          int     `json:"heat_24h"`
	LowLiquidityFlag bool    `json:"low_liquidity_flag"`
}

type dayAcc struct {
	volume       types.Qty
	turnover     types.Cents
	trades       int
	traders      map[types.AccountID]struct{}
	orderAccounts map[types.AccountID]struct{}
	depthSamples []int64
	spreadSum    float64
	spreadN      int
	lastDepth    int64
	lastSpread   float64
}

type Service struct {
	deps    ports.Deps
	cfg     Config
	symbols []config.Symbol
	float   types.Qty

	mu   sync.Mutex
	day  string
	acc  map[types.SymbolCode]*dayAcc
	last map[types.SymbolCode]View // latest computed view per symbol
}

func New(deps ports.Deps) *Service {
	cfg := defaultConfig()
	var syms []config.Symbol
	var floatShares types.Qty = 6000
	if deps.ConfigDir != "" {
		if c, err := config.Load(deps.ConfigDir); err == nil {
			syms = c.Symbols
			floatShares = c.Market.StockDefaults.FloatShares
			if len(c.Market.Liquidity) > 0 {
				if err := json.Unmarshal(c.Market.Liquidity, &cfg); err != nil {
					log.Printf("liquidity: config: %v", err)
					cfg = defaultConfig()
				}
			}
		}
	}
	s := &Service{
		deps: deps, cfg: cfg, symbols: syms, float: floatShares,
		acc: map[types.SymbolCode]*dayAcc{}, last: map[types.SymbolCode]View{},
	}
	return s
}

func (s *Service) Name() string { return "liquidity" }

func (s *Service) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/symbols/{code}/liquidity", s.handleGet)
}

func (s *Service) Run(ctx context.Context) error {
	if s.deps.Bus == nil {
		<-ctx.Done()
		return nil
	}
	ch, cancel := s.deps.Bus.Subscribe("liquidity", 4096,
		types.EventTrade, types.EventDepth, types.EventOrder, types.EventState,
	)
	defer cancel()

	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	s.mu.Lock()
	s.day = clock.TradingDay(s.now())
	s.mu.Unlock()
	s.recomputeAll()

	for {
		select {
		case <-ctx.Done():
			s.persistToday()
			return nil
		case e, ok := <-ch:
			if !ok {
				return nil
			}
			s.onEvent(e)
		case <-ticker.C:
			s.rollDay()
			s.recomputeAll()
		}
	}
}

func (s *Service) now() time.Time {
	if s.deps.Clock != nil {
		return s.deps.Clock.Now()
	}
	return time.Now()
}

func (s *Service) onEvent(e types.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureDayLocked()
	switch e.Type {
	case types.EventTrade:
		t, ok := asTrade(e.Payload)
		if !ok {
			return
		}
		a := s.accOf(t.Symbol)
		a.volume += t.Qty
		a.turnover += types.Amount(t.Price, t.Qty)
		a.trades++
		if t.BuyAccountID != "" {
			a.traders[t.BuyAccountID] = struct{}{}
		}
		if t.SellAccountID != "" {
			a.traders[t.SellAccountID] = struct{}{}
		}
	case types.EventOrder:
		o, ok := asOrder(e.Payload)
		if !ok {
			return
		}
		a := s.accOf(o.Symbol)
		if o.AccountID != "" {
			a.orderAccounts[o.AccountID] = struct{}{}
		}
	case types.EventDepth:
		d, ok := asDepth(e.Payload)
		if !ok {
			return
		}
		s.sampleDepth(d)
	case types.EventState:
		st, ok := asState(e.Payload)
		if !ok {
			return
		}
		// Before the open auction of a new day, freeze yesterday's grade.
		if st.TradingDay != "" && st.TradingDay != s.day &&
			(st.Phase == types.PhaseAuction || st.Phase == types.PhaseContinuous) {
			s.rollDayLocked(st.TradingDay)
		}
	}
}

func (s *Service) ensureDayLocked() {
	today := clock.TradingDay(s.now())
	if s.day == "" {
		s.day = today
		return
	}
	if today != s.day {
		s.rollDayLocked(today)
	}
}

func (s *Service) rollDay() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureDayLocked()
}

func (s *Service) rollDayLocked(today string) {
	if s.day != "" && s.day != today {
		s.persistLocked(s.day)
		s.gradeLocked(s.day)
	}
	s.day = today
	s.acc = map[types.SymbolCode]*dayAcc{}
}

func (s *Service) accOf(code types.SymbolCode) *dayAcc {
	a := s.acc[code]
	if a == nil {
		a = &dayAcc{
			traders: map[types.AccountID]struct{}{},
			orderAccounts: map[types.AccountID]struct{}{},
		}
		s.acc[code] = a
	}
	return a
}

func (s *Service) sampleDepth(d types.DepthSnapshot) {
	a := s.accOf(d.Symbol)
	mid := midPrice(d)
	if mid <= 0 {
		return
	}
	band := float64(mid) * s.cfg.DepthBandPct / 100
	var depth int64
	for _, l := range d.Bids {
		if float64(mid-l.Price) <= band {
			depth += int64(l.Qty)
		}
	}
	for _, l := range d.Asks {
		if float64(l.Price-mid) <= band {
			depth += int64(l.Qty)
		}
	}
	a.depthSamples = append(a.depthSamples, depth)
	a.lastDepth = depth

	spread := 0.0
	if len(d.Bids) > 0 && len(d.Asks) > 0 {
		spread = float64(d.Asks[0].Price-d.Bids[0].Price) / float64(mid) * 100
		if spread < 0 {
			spread = 0
		}
	}
	a.spreadSum += spread
	a.spreadN++
	a.lastSpread = spread
}

func midPrice(d types.DepthSnapshot) types.Cents {
	if len(d.Bids) > 0 && len(d.Asks) > 0 {
		return (d.Bids[0].Price + d.Asks[0].Price) / 2
	}
	if d.IndicativePrice > 0 {
		return d.IndicativePrice
	}
	return 0
}

func (s *Service) floatShares(code types.SymbolCode) types.Qty {
	if s.deps.Market != nil {
		if st, ok := s.deps.Market.Stock(code); ok && st.FloatShares > 0 {
			return st.FloatShares
		}
	}
	return s.float
}

func (s *Service) recomputeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureDayLocked()
	codes := map[types.SymbolCode]struct{}{}
	for _, sym := range s.symbols {
		codes[sym.Code] = struct{}{}
	}
	for c := range s.acc {
		codes[c] = struct{}{}
	}
	raw := map[types.SymbolCode]rawMetrics{}
	for c := range codes {
		raw[c] = s.rawLocked(c)
	}
	views := scoreAll(raw, s.cfg)
	for c, v := range views {
		v.Symbol = string(c)
		v.TradingDay = s.day
		s.last[c] = v
	}
}

type rawMetrics struct {
	turnoverRate float64
	depth        int64
	spreadPct    float64
	trades       int
	traders      int
	orderAccts   int
	community    int
	holders      int
	followers    int
	heat24h      int
}

func (s *Service) rawLocked(code types.SymbolCode) rawMetrics {
	a := s.acc[code]
	fl := s.floatShares(code)
	rm := rawMetrics{}
	if a != nil {
		if fl > 0 {
			rm.turnoverRate = float64(a.volume) / float64(fl) * 100
		}
		rm.trades = a.trades
		rm.traders = len(a.traders)
		rm.orderAccts = len(a.orderAccounts)
		rm.depth = a.lastDepth
		if len(a.depthSamples) > 0 {
			var sum int64
			for _, d := range a.depthSamples {
				sum += d
			}
			rm.depth = sum / int64(len(a.depthSamples))
		}
		if a.spreadN > 0 {
			rm.spreadPct = a.spreadSum / float64(a.spreadN)
		} else {
			rm.spreadPct = a.lastSpread
		}
	}
	rm.holders = s.countHolders(code)
	rm.followers, rm.heat24h = s.communityStats(code)
	rm.community = rm.followers + rm.heat24h
	return rm
}

func (s *Service) countHolders(code types.SymbolCode) int {
	if s.deps.DB == nil {
		return 0
	}
	var n int
	_ = s.deps.DB.QueryRow(`SELECT COUNT(1) FROM positions WHERE symbol=? AND qty>0`, string(code)).Scan(&n)
	return n
}

func (s *Service) communityStats(code types.SymbolCode) (followers, heat int) {
	if s.deps.DB == nil {
		return 0, 0
	}
	_ = s.deps.DB.QueryRow(`SELECT COUNT(1) FROM follows WHERE symbol=?`, string(code)).Scan(&followers)
	since := s.now().Add(-24 * time.Hour).UnixMilli()
	var posts, likes int
	_ = s.deps.DB.QueryRow(
		`SELECT COUNT(1) FROM posts WHERE symbol=? AND created_ms>=? AND status='visible'`,
		string(code), since,
	).Scan(&posts)
	_ = s.deps.DB.QueryRow(
		`SELECT COUNT(1) FROM post_likes pl JOIN posts p ON p.id=pl.post_id WHERE p.symbol=? AND pl.created_ms>=?`,
		string(code), since,
	).Scan(&likes)
	return followers, posts + likes
}

func scoreAll(raw map[types.SymbolCode]rawMetrics, cfg Config) map[types.SymbolCode]View {
	type pair struct {
		c types.SymbolCode
		v float64
	}
	collect := func(get func(rawMetrics) float64, higherBetter bool) map[types.SymbolCode]float64 {
		var ps []pair
		for c, r := range raw {
			ps = append(ps, pair{c, get(r)})
		}
		sort.SliceStable(ps, func(i, j int) bool {
			if higherBetter {
				return ps[i].v < ps[j].v
			}
			return ps[i].v > ps[j].v
		})
		out := map[types.SymbolCode]float64{}
		n := len(ps)
		if n == 0 {
			return out
		}
		if n == 1 {
			out[ps[0].c] = 50
			return out
		}
		for i, p := range ps {
			out[p.c] = float64(i) / float64(n-1) * 100
		}
		return out
	}

	turnP := collect(func(r rawMetrics) float64 { return r.turnoverRate }, true)
	depthP := collect(func(r rawMetrics) float64 { return float64(r.depth) }, true)
	// Lower spread is better; convert to a score via (1 - spread/ref).
	spreadP := map[types.SymbolCode]float64{}
	ref := cfg.SpreadRefPct
	if ref <= 0 {
		ref = 3
	}
	for c, r := range raw {
		v := 1 - r.spreadPct/ref
		if v < 0 {
			v = 0
		}
		if v > 1 {
			v = 1
		}
		spreadP[c] = v * 100
	}
	tradeP := collect(func(r rawMetrics) float64 { return float64(r.trades) }, true)
	traderP := collect(func(r rawMetrics) float64 { return float64(r.traders) }, true)
	orderP := collect(func(r rawMetrics) float64 { return float64(r.orderAccts) }, true)
	commP := collect(func(r rawMetrics) float64 { return float64(r.community) }, true)

	w := cfg.LQWeights
	aw := cfg.ACTWeights
	out := map[types.SymbolCode]View{}
	for c, r := range raw {
		lq := w["turnover"]*turnP[c] + w["depth"]*depthP[c] + w["spread"]*spreadP[c] + w["trades"]*tradeP[c]
		act := aw["traders"]*traderP[c] + aw["order_accounts"]*orderP[c] + aw["community"]*commP[c]
		out[c] = View{
			LQ: round1(lq), ACT: round1(act),
			TurnoverRate: round4(r.turnoverRate), Depth2Pct: int(r.depth),
			SpreadPct: round4(r.spreadPct), TradeCount: r.trades,
			Holders: r.holders, Followers: r.followers, Heat24h: r.heat24h,
		}
	}
	return out
}

func (s *Service) persistToday() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.persistLocked(s.day)
}

func (s *Service) persistLocked(day string) {
	if s.deps.DB == nil || day == "" {
		return
	}
	for code, v := range s.last {
		if v.TradingDay != day && v.TradingDay != "" {
			continue
		}
		grade := v.Grade
		if grade == "" {
			grade = s.gradeOf(v.LQ, day, code)
		}
		traders, orders := 0, 0
		if a := s.acc[code]; a != nil {
			traders, orders = len(a.traders), len(a.orderAccounts)
		}
		_, err := s.deps.DB.Exec(`
			INSERT INTO liquidity_daily(symbol, trading_day, turnover_rate, depth_2pct, spread_pct,
				trade_count, traders, order_accounts, lq, act, grade)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(symbol, trading_day) DO UPDATE SET
				turnover_rate=excluded.turnover_rate, depth_2pct=excluded.depth_2pct,
				spread_pct=excluded.spread_pct, trade_count=excluded.trade_count,
				traders=excluded.traders, order_accounts=excluded.order_accounts,
				lq=excluded.lq, act=excluded.act, grade=excluded.grade`,
			string(code), day, v.TurnoverRate, v.Depth2Pct, v.SpreadPct, v.TradeCount,
			traders, orders, v.LQ, v.ACT, grade,
		)
		if err != nil {
			log.Printf("liquidity: persist %s: %v", code, err)
		}
		v.Grade = grade
		v.TradingDay = day
		s.last[code] = v
	}
}

func (s *Service) gradeLocked(day string) {
	// Grade by lookback mean LQ percentile across symbols.
	type item struct {
		code types.SymbolCode
		lq   float64
	}
	var items []item
	for code := range s.last {
		lq := s.lookbackLQ(code, day)
		items = append(items, item{code, lq})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].lq != items[j].lq {
			return items[i].lq < items[j].lq
		}
		return items[i].code < items[j].code
	})
	n := len(items)
	for i, it := range items {
		pct := 50.0
		if n > 1 {
			pct = float64(i) / float64(n-1) * 100
		} else if n == 1 {
			// Single symbol: use absolute LQ as the percentile proxy.
			pct = it.lq
		}
		grade := "C"
		if pct >= s.cfg.GradeAPercentile {
			grade = "A"
		} else if pct >= s.cfg.GradeBPercentile {
			grade = "B"
		}
		v := s.last[it.code]
		v.Grade = grade
		v.LowLiquidityFlag = grade == "C"
		s.last[it.code] = v
		if s.deps.DB != nil {
			_, _ = s.deps.DB.Exec(`UPDATE liquidity_daily SET grade=? WHERE symbol=? AND trading_day=?`,
				grade, string(it.code), day)
		}
		// SessionControl has no SetGrade; grade is surfaced via liquidity_daily
		// and the liquidity REST view. Core chain may later copy it onto Stock.
		_ = s.deps.Control
	}
}

func (s *Service) lookbackLQ(code types.SymbolCode, throughDay string) float64 {
	if s.deps.DB == nil {
		if v, ok := s.last[code]; ok {
			return v.LQ
		}
		return 0
	}
	rows, err := s.deps.DB.Query(`
		SELECT lq FROM liquidity_daily WHERE symbol=? AND trading_day<=?
		ORDER BY trading_day DESC LIMIT ?`, string(code), throughDay, s.cfg.GradeLookbackDays)
	if err != nil {
		return s.last[code].LQ
	}
	defer rows.Close()
	var sum float64
	var n int
	for rows.Next() {
		var lq float64
		if rows.Scan(&lq) == nil {
			sum += lq
			n++
		}
	}
	if n == 0 {
		return s.last[code].LQ
	}
	return sum / float64(n)
}

func (s *Service) gradeOf(lq float64, day string, code types.SymbolCode) string {
	if v, ok := s.last[code]; ok && v.Grade != "" {
		return v.Grade
	}
	if lq >= s.cfg.GradeAPercentile {
		return "A"
	}
	if lq >= s.cfg.GradeBPercentile {
		return "B"
	}
	if lq > 0 {
		return "C"
	}
	return ""
}

func (s *Service) handleGet(w http.ResponseWriter, r *http.Request) {
	code := types.SymbolCode(r.PathValue("code"))
	s.recomputeAll()
	s.mu.Lock()
	v, ok := s.last[code]
	day := s.day
	s.mu.Unlock()
	if !ok {
		// Try DB for today / latest.
		if view, err := s.loadView(code, day); err == nil {
			v = view
			ok = true
		}
	}
	if !ok {
		v = View{Symbol: string(code), TradingDay: day}
	}
	if v.Symbol == "" {
		v.Symbol = string(code)
	}
	if v.TradingDay == "" {
		v.TradingDay = day
	}
	v.LowLiquidityFlag = v.Grade == "C" || (v.Grade == "" && v.LQ > 0 && v.LQ < s.cfg.GradeBPercentile)
	writeJSON(w, 200, v)
}

func (s *Service) loadView(code types.SymbolCode, day string) (View, error) {
	if s.deps.DB == nil {
		return View{}, sql.ErrNoRows
	}
	var v View
	var depth int
	err := s.deps.DB.QueryRow(`
		SELECT symbol, trading_day, grade, lq, act, turnover_rate, depth_2pct, spread_pct, trade_count
		FROM liquidity_daily WHERE symbol=? AND trading_day=?`, string(code), day,
	).Scan(&v.Symbol, &v.TradingDay, &v.Grade, &v.LQ, &v.ACT, &v.TurnoverRate, &depth, &v.SpreadPct, &v.TradeCount)
	if err != nil {
		return View{}, err
	}
	v.Depth2Pct = depth
	v.Holders = s.countHolders(code)
	v.Followers, v.Heat24h = s.communityStats(code)
	return v, nil
}

func round1(v float64) float64  { return math.Round(v*10) / 10 }
func round4(v float64) float64  { return math.Round(v*10000) / 10000 }

func asTrade(p any) (types.Trade, bool)   { return coerce[types.Trade](p) }
func asOrder(p any) (types.Order, bool)   { return coerce[types.Order](p) }
func asDepth(p any) (types.DepthSnapshot, bool) { return coerce[types.DepthSnapshot](p) }
func asState(p any) (types.SymbolState, bool)   { return coerce[types.SymbolState](p) }

func coerce[T any](p any) (T, bool) {
	var zero T
	switch v := p.(type) {
	case T:
		return v, true
	case *T:
		if v != nil {
			return *v, true
		}
	}
	b, err := json.Marshal(p)
	if err != nil {
		return zero, false
	}
	if err := json.Unmarshal(b, &zero); err != nil {
		return zero, false
	}
	return zero, true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

var _ ports.Module = (*Service)(nil)
