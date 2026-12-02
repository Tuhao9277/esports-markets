// Package session decides what each symbol is doing and lets settlement
// publish the only price the exchange accepts: B and RP (doc 8.1).
package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"sync"
	"time"

	"esm/exchange/internal/clock"
	"esm/exchange/internal/config"
	"esm/exchange/internal/store"
	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

// Manager is the session clock. It implements ports.SessionControl.
type Manager struct {
	db    *sql.DB
	clock ports.Clock
	bus   ports.Bus
	book  ports.Scheduler
	led   ports.LedgerOps
	cfg   config.Market

	mu        sync.Mutex
	stocks    map[types.SymbolCode]types.Stock
	rps       []types.ReferencePrice
	matches   map[string]types.Match
	halts     []haltRec
	allClosed bool
}

func New(db *sql.DB, clk ports.Clock, bus ports.Bus, book ports.Scheduler, led ports.LedgerOps, cfg config.Market) (*Manager, error) {
	m := &Manager{
		db: db, clock: clk, bus: bus, book: book, led: led, cfg: cfg,
		stocks: map[types.SymbolCode]types.Stock{}, matches: map[string]types.Match{},
	}
	if err := m.load(context.Background()); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *Manager) lock()   { m.mu.Lock() }
func (m *Manager) unlock() { m.mu.Unlock() }

// Tick applies the timetable at the current clock.
func (m *Manager) Tick(ctx context.Context) error {
	m.lock()
	defer m.unlock()
	return m.tick(ctx)
}

// Run applies the timetable until ctx is canceled. The interval follows the
// wall clock; tests drive a manual clock through Tick.
func (m *Manager) Run(ctx context.Context) error {
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if err := m.Tick(context.Background()); err != nil {
				log.Printf("session: %v", err)
			}
		}
	}
}

func (m *Manager) tick(ctx context.Context) error {
	m.expireHalts(ctx)
	now := m.clock.Now()
	day := m.tradingDay(now)
	prices := map[types.SymbolCode]types.Cents{}
	allClosed := len(m.stocks) > 0
	for code, stock := range m.stocks {
		want := m.compute(stock, now)
		if err := m.book.SetSchedule(ctx, want); err != nil {
			return err
		}
		st, _ := m.book.State(code)
		if st.Phase != types.PhaseClosed {
			allClosed = false
		}
		px := st.Last
		if px == 0 {
			px = st.PrevClose
		}
		if px == 0 {
			px = st.RP
		}
		prices[code] = px
	}
	if allClosed && !m.allClosed {
		if err := m.led.SnapshotEquity(ctx, day, prices); err != nil {
			return err
		}
	}
	m.allClosed = allClosed
	return nil
}

func (m *Manager) expireHalts(ctx context.Context) {
	now := types.TS(m.clock.Now().UnixMilli())
	for i := range m.halts {
		h := &m.halts[i]
		if h.EndAt == 0 && h.Reason == types.HaltPlayerEvent && h.Expected > 0 && now >= h.Expected {
			h.EndAt = now
			if _, err := m.db.ExecContext(ctx, `UPDATE halt_events SET end_ms = ? WHERE id = ? AND end_ms = 0`, int64(now), h.ID); err != nil {
				log.Printf("session: end player halt %d: %v", h.ID, err)
			}
		}
	}
}

// --- reference prices ------------------------------------------------------

func (m *Manager) PublishRP(ctx context.Context, rp types.ReferencePrice) error {
	return m.PublishRPs(ctx, []types.ReferencePrice{rp})
}

func (m *Manager) PublishRPs(ctx context.Context, items []types.ReferencePrice) error {
	m.lock()
	defer m.unlock()
	if err := m.storeAndApplyRP(ctx, items); err != nil {
		return err
	}
	return m.tick(ctx)
}

// storeAndApplyRP validates and persists RPs. Caller must hold m.mu.
func (m *Manager) storeAndApplyRP(ctx context.Context, items []types.ReferencePrice) error {
	if len(items) == 0 {
		return invalid("没有要发布的参考价")
	}
	fresh := make([]types.ReferencePrice, 0, len(items))
	for _, rp := range items {
		dup, err := m.checkRP(ctx, rp)
		if err != nil {
			return err
		}
		if !dup {
			fresh = append(fresh, rp)
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	now := m.now()
	err := store.Tx(ctx, m.db, func(tx *sql.Tx) error {
		for _, rp := range fresh {
			raw := ""
			if rp.Settlement != nil {
				b, err := json.Marshal(rp.Settlement)
				if err != nil {
					return err
				}
				raw = string(b)
			}
			if _, err := tx.Exec(`INSERT INTO reference_prices(symbol, trading_day, session, version, b, rp_cents, source_kind, match_id, params_version, settlement_json, published_ms, received_ms)
				VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
				string(rp.Symbol), rp.TradingDay, string(rp.Session), rp.Source.Version, rp.B, int64(rp.RP),
				rp.Source.Kind, rp.Source.MatchID, rp.ParamsVersion, raw, int64(rp.PublishedAt), int64(now)); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE stocks SET b = ?, rp_cents = ?, rp_trading_day = ?, rp_session = ? WHERE code = ?`,
				rp.B, int64(rp.RP), rp.TradingDay, string(rp.Session), string(rp.Symbol)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	m.rps = append(m.rps, fresh...)
	for _, rp := range fresh {
		m.publish(types.EventRP, rp.Symbol, rp)
	}
	return nil
}

func (m *Manager) checkRP(ctx context.Context, rp types.ReferencePrice) (duplicate bool, err error) {
	if _, ok := m.stocks[rp.Symbol]; !ok {
		return false, invalid("标的还没有上市")
	}
	if rp.RP <= 0 || rp.B <= 0 {
		return false, invalid("B 和 RP 都必须大于 0")
	}
	if rp.Session != types.SessionMain && rp.Session != types.SessionResult {
		return false, invalid("盘段只能是 main 或 result")
	}
	if len(rp.TradingDay) != 10 {
		return false, invalid("交易日格式应为 YYYY-MM-DD")
	}
	switch rp.Source.Kind {
	case "settlement", "daily_roll", "listing", "correction", "resume_reprice":
	default:
		return false, invalid("未知的参考价来源")
	}
	if rp.Source.Kind == "settlement" && rp.Settlement == nil {
		return false, invalid("结算参考价要带结算摘要")
	}
	for _, have := range m.rps {
		if have.Symbol != rp.Symbol || have.TradingDay != rp.TradingDay || have.Session != rp.Session || have.Source.Version != rp.Source.Version {
			continue
		}
		if have.Source.Kind != rp.Source.Kind {
			continue
		}
		if rp.Source.Kind == "resume_reprice" && have.Source.MatchID != rp.Source.MatchID {
			continue
		}
		if sameRP(have, rp) {
			return true, nil
		}
		return false, &ports.Error{Status: 409, Code: "conflict", Message: "同一版本的参考价内容不一致"}
	}
	if rp.Source.Kind != "resume_reprice" {
		var closed int
		if err := m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_closes WHERE symbol = ? AND trading_day = ? AND session = ?`,
			string(rp.Symbol), rp.TradingDay, string(rp.Session)).Scan(&closed); err != nil {
			return false, err
		}
		if closed > 0 {
			return false, invalid("这个盘段已经收盘")
		}
		if st, ok := m.book.State(rp.Symbol); ok && st.TradingDay == rp.TradingDay && st.Session == rp.Session &&
			(st.Phase == types.PhaseContinuous || st.Phase == types.PhaseAuction || st.Phase == types.PhaseBreak) {
			return false, invalid("这个盘段已经开始，新的参考价从下一个盘段生效")
		}
	}
	if prev, ok := m.latestAny(rp.Symbol); ok && prev.B > 0 {
		limit := 0.20
		if rp.Source.Kind == "resume_reprice" {
			limit = 0.35
		}
		if math.Abs(rp.B-prev.B)/prev.B > limit+1e-9 {
			return false, invalid("价值中枢单日变动超过允许幅度")
		}
	}
	return false, nil
}

// --- matches and halts -----------------------------------------------------

func (m *Manager) UpsertMatch(ctx context.Context, match types.Match) error {
	m.lock()
	defer m.unlock()
	if match.ID == "" {
		return invalid("比赛编号不能为空")
	}
	if match.Status == "finished" && match.EndTime == 0 {
		match.EndTime = m.now()
	}
	prev := m.matches[match.ID]
	raw, err := json.Marshal(match)
	if err != nil {
		return err
	}
	_, err = m.db.ExecContext(ctx, `INSERT INTO matches(id, json, start_ms, status, updated_ms) VALUES(?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET json = excluded.json, start_ms = excluded.start_ms, status = excluded.status, updated_ms = excluded.updated_ms`,
		match.ID, string(raw), int64(match.StartTime), match.Status, int64(m.now()))
	if err != nil {
		return err
	}
	m.matches[match.ID] = match
	m.publish(types.EventMatch, "", match)
	if err := m.maybeRepriceOnFinishLocked(ctx, prev, match); err != nil {
		return err
	}
	return m.tick(ctx)
}

func (m *Manager) MarketRules(ctx context.Context) (types.MarketRules, error) {
	m.lock()
	defer m.unlock()
	return m.rulesLocked(), nil
}

func (m *Manager) SetMarketRules(ctx context.Context, rules types.MarketRules) error {
	m.lock()
	defer m.unlock()
	if rules.ContinuousStart == "" || rules.ContinuousEnd == "" {
		return invalid("continuous_start 与 continuous_end 必填（HH:MM）")
	}
	if _, err := config.ParseClock(rules.ContinuousStart); err != nil {
		return invalid("continuous_start 格式应为 HH:MM")
	}
	if _, err := config.ParseClock(rules.ContinuousEnd); err != nil {
		return invalid("continuous_end 格式应为 HH:MM")
	}
	if rules.PostMatchResumeMinutes < 0 {
		return invalid("post_match_resume_minutes 不能为负")
	}
	if rules.PostMatchResumeMinutes == 0 {
		rules.PostMatchResumeMinutes = 5
	}
	if rules.PriceLimitsPct == nil || rules.PriceLimitsPct["normal"] <= 0 {
		return invalid("price_limits_pct.normal 必须大于 0")
	}
	if rules.Timezone == "" {
		rules.Timezone = m.cfg.Timezone
		if rules.Timezone == "" {
			rules.Timezone = "Asia/Shanghai"
		}
	}
	m.cfg.Timezone = rules.Timezone
	m.cfg.Sessions.Continuous = [2]string{rules.ContinuousStart, rules.ContinuousEnd}
	m.cfg.Sessions.PostMatchResumeMinutes = rules.PostMatchResumeMinutes
	m.cfg.PriceLimitsPct = rules.PriceLimitsPct
	m.cfg.PriceLimitsDailyReset = rules.PriceLimitsDailyReset
	// Refresh limit pct on listed stocks when bands change.
	for code, stock := range m.stocks {
		stock.LimitPct = limitPct(m.cfg, stock.Status)
		m.stocks[code] = stock
		m.book.AddStock(stock)
	}
	return m.tick(ctx)
}

func (m *Manager) rulesLocked() types.MarketRules {
	start, end := m.cfg.Sessions.Continuous[0], m.cfg.Sessions.Continuous[1]
	mins := m.cfg.Sessions.PostMatchResumeMinutes
	if mins <= 0 {
		mins = 5
	}
	limits := map[string]int64{}
	for k, v := range m.cfg.PriceLimitsPct {
		limits[k] = v
	}
	tz := m.cfg.Timezone
	if tz == "" {
		tz = "Asia/Shanghai"
	}
	return types.MarketRules{
		Timezone:               tz,
		ContinuousStart:        start,
		ContinuousEnd:          end,
		PostMatchResumeMinutes: mins,
		PriceLimitsPct:         limits,
		PriceLimitsDailyReset:  m.cfg.PriceLimitsDailyReset,
	}
}

func (m *Manager) Halt(ctx context.Context, scope string, symbol types.SymbolCode, reason types.HaltReason, detail string) (types.HaltEvent, error) {
	return m.HaltUntil(ctx, scope, symbol, "", reason, detail, 0)
}

func (m *Manager) HaltUntil(ctx context.Context, scope string, symbol types.SymbolCode, matchID string, reason types.HaltReason, detail string, expected types.TS) (types.HaltEvent, error) {
	m.lock()
	defer m.unlock()
	switch scope {
	case "symbol", "match", "market":
	default:
		return types.HaltEvent{}, invalid("停牌范围应为 symbol、match 或 market")
	}
	if scope == "symbol" && symbol == "" || scope == "match" && matchID == "" {
		return types.HaltEvent{}, invalid("停牌缺少标的或比赛编号")
	}
	if reason == "" {
		return types.HaltEvent{}, invalid("缺少停牌原因")
	}
	if reason == types.HaltPlayerEvent && expected == 0 {
		mins := m.cfg.Sessions.PlayerEventHaltMinutes
		if mins <= 0 {
			mins = 30
		}
		expected = types.TS(m.clock.Now().Add(time.Duration(mins) * time.Minute).UnixMilli())
	}
	now := m.now()
	res, err := m.db.ExecContext(ctx, `INSERT INTO halt_events(scope, symbol, match_id, reason, detail, start_ms, expected_resume_ms) VALUES(?,?,?,?,?,?,?)`,
		scope, string(symbol), matchID, string(reason), detail, int64(now), int64(expected))
	if err != nil {
		return types.HaltEvent{}, err
	}
	id, _ := res.LastInsertId()
	ev := types.HaltEvent{ID: uint64(id), Scope: scope, Symbol: symbol, MatchID: matchID, Reason: reason, Detail: detail, StartAt: now}
	m.halts = append(m.halts, haltRec{HaltEvent: ev, Expected: expected})
	m.publish(types.EventHalt, symbol, ev)
	return ev, m.tick(ctx)
}

func (m *Manager) Resume(ctx context.Context, haltID uint64) error {
	m.lock()
	defer m.unlock()
	now := m.now()
	res, err := m.db.ExecContext(ctx, `UPDATE halt_events SET end_ms = ? WHERE id = ? AND end_ms = 0`, int64(now), haltID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ports.ErrNotFound
	}
	for i := range m.halts {
		if m.halts[i].ID == haltID {
			m.halts[i].EndAt = now
			m.publish(types.EventHalt, m.halts[i].Symbol, m.halts[i].HaltEvent)
		}
	}
	return m.tick(ctx)
}

// --- listing ---------------------------------------------------------------

func (m *Manager) List(ctx context.Context, stock types.Stock, initial types.ReferencePrice) error {
	m.lock()
	defer m.unlock()
	stock = m.fill(stock, initial)
	if have, ok := m.stocks[stock.Code]; ok {
		if have.Name == stock.Name && have.TotalSupply == stock.TotalSupply && have.IPOPrice == stock.IPOPrice {
			m.book.AddStock(stock)
			m.stocks[stock.Code] = stock
			return nil
		}
		return &ports.Error{Status: 409, Code: "conflict", Message: "代码已上市且内容不一致"}
	}
	if initial.RP <= 0 || initial.B <= 0 {
		return invalid("上市要给出首个盘段的 B 和 RP")
	}
	initial.Symbol = stock.Code
	if initial.Session == "" {
		initial.Session = types.SessionMain
	}
	if initial.TradingDay == "" {
		initial.TradingDay = stock.ListedOn
	}
	if initial.Source.Kind == "" {
		initial.Source.Kind = "listing"
	}
	if initial.Source.Version == 0 {
		initial.Source.Version = 1
	}
	prev := initial.PrevClose
	if prev == 0 {
		prev = stock.IPOPrice
	}
	issuer := types.AccountID(types.AccountIssuerPrefix + string(stock.Code))
	mm := types.AccountID(types.AccountMMPrefix + string(stock.Code))
	reserve := types.AccountID(types.AccountReservePrefix + string(stock.Code))
	now := m.now()
	err := store.Tx(ctx, m.db, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO stocks(code, name, game, region, team, team_short, position, status, listed_on, total_supply, float_shares, mm_inventory, ipo_price_cents, grade, b, rp_cents, rp_trading_day, rp_session)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			string(stock.Code), stock.Name, stock.Game, stock.Region, stock.Team, stock.TeamShort, stock.Position,
			string(stock.Status), stock.ListedOn, int64(stock.TotalSupply), int64(stock.FloatShares), int64(stock.MMInventory),
			int64(stock.IPOPrice), stock.Grade, initial.B, int64(initial.RP), initial.TradingDay, string(initial.Session)); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO team_history(code, team, from_day) VALUES(?,?,?)`, string(stock.Code), stock.Team, stock.ListedOn); err != nil {
			return err
		}
		raw := ""
		if _, err := tx.Exec(`INSERT INTO reference_prices(symbol, trading_day, session, version, b, rp_cents, source_kind, match_id, params_version, settlement_json, published_ms, received_ms)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
			string(stock.Code), initial.TradingDay, string(initial.Session), initial.Source.Version, initial.B, int64(initial.RP),
			initial.Source.Kind, initial.Source.MatchID, initial.ParamsVersion, raw, int64(initial.PublishedAt), int64(now)); err != nil {
			return err
		}
		listed, _ := time.ParseInLocation("2006-01-02", stock.ListedOn, clock.Shanghai)
		if _, err := tx.Exec(`INSERT INTO session_closes(symbol, trading_day, session, close_cents, had_trades, closed_ms) VALUES(?,?,?,?,0,?)`,
			string(stock.Code), listed.AddDate(0, 0, -1).Format("2006-01-02"), "main", int64(prev), int64(now)); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, a := range []struct {
		id   types.AccountID
		kind string
	}{{issuer, "issuer"}, {mm, "mm"}, {reserve, "reserve"}} {
		if err := m.led.EnsureSystemAccount(ctx, a.id, a.kind); err != nil {
			return err
		}
	}
	if acct, err := m.led.Account(ctx, mm); err == nil && acct.Cash == 0 && m.cfg.Accounts.MMInitialCash > 0 {
		if err := m.led.Grant(ctx, mm, m.cfg.Accounts.MMInitialCash, "grant", "mm:"+string(stock.Code)); err != nil {
			return err
		}
	}
	lots := []struct {
		id  types.AccountID
		qty types.Qty
	}{{issuer, stock.FloatShares}, {mm, stock.MMInventory}, {reserve, m.cfg.StockDefaults.StrategicReserve}}
	for _, lot := range lots {
		pos, err := m.led.Position(ctx, lot.id, stock.Code)
		if err != nil {
			return err
		}
		if pos.Qty == 0 && lot.qty > 0 {
			if err := m.led.Issue(ctx, lot.id, stock.Code, lot.qty, stock.IPOPrice, "listing:"+string(stock.Code)); err != nil {
				return err
			}
		}
	}
	m.stocks[stock.Code] = stock
	m.rps = append(m.rps, initial)
	m.book.AddStock(stock)
	m.publish(types.EventRP, stock.Code, initial)
	return m.tick(ctx)
}

func (m *Manager) fill(stock types.Stock, initial types.ReferencePrice) types.Stock {
	d := m.cfg.StockDefaults
	if stock.TotalSupply == 0 {
		stock.TotalSupply = d.TotalSupply
	}
	if stock.FloatShares == 0 {
		stock.FloatShares = d.FloatShares
	}
	if stock.MMInventory == 0 {
		stock.MMInventory = d.MMInventory
	}
	if stock.IPOPrice == 0 {
		stock.IPOPrice = d.IPOPrice
	}
	if stock.TickSize == 0 {
		stock.TickSize = m.cfg.Orders.TickSize
	}
	if stock.MaxOrderQty == 0 {
		stock.MaxOrderQty = m.cfg.Orders.MaxOrderQty
	}
	if stock.PositionCap == 0 {
		stock.PositionCap = m.cfg.Orders.PositionCap
	}
	if stock.LimitPct == 0 {
		stock.LimitPct = limitPct(m.cfg, stock.Status)
	}
	if stock.ListedOn == "" {
		stock.ListedOn = initial.TradingDay
	}
	if stock.Status == "" {
		stock.Status = types.StockNormal
	}
	return stock
}

func limitPct(cfg config.Market, status types.StockStatus) int64 {
	switch status {
	case types.StockNew:
		return cfg.PriceLimitsPct["new"]
	case types.StockST:
		return cfg.PriceLimitsPct["st"]
	default:
		if v := cfg.PriceLimitsPct["normal"]; v > 0 {
			return v
		}
		return 20
	}
}

// --- reads -----------------------------------------------------------------

func (m *Manager) Close(ctx context.Context, symbol types.SymbolCode) (types.SessionClose, error) {
	m.lock()
	defer m.unlock()
	st, ok := m.book.State(symbol)
	if !ok {
		return types.SessionClose{}, ports.ErrNotFound
	}
	var row types.SessionClose
	var had int
	var price int64
	err := m.db.QueryRowContext(ctx, `SELECT trading_day, session, close_cents, had_trades FROM session_closes WHERE symbol = ? ORDER BY closed_ms DESC LIMIT 1`, string(symbol)).
		Scan(&row.TradingDay, &row.Session, &price, &had)
	row.Symbol, row.Close, row.HadTrades = symbol, types.Cents(price), had != 0
	row.B, row.RP = st.B, st.RP
	open := st.Phase != types.PhaseClosed && st.TradingDay != "" &&
		(err == sql.ErrNoRows || st.TradingDay > row.TradingDay || (st.TradingDay == row.TradingDay && st.Session != row.Session))
	if open {
		px := st.Last
		traded := st.Last > 0
		if px == 0 {
			px = st.RP
		}
		return types.SessionClose{Symbol: symbol, TradingDay: st.TradingDay, Session: st.Session, Closed: false, Close: px, HadTrades: traded, B: st.B, RP: st.RP}, nil
	}
	if err != nil {
		if err == sql.ErrNoRows {
			return types.SessionClose{}, ports.ErrNotFound
		}
		return types.SessionClose{}, err
	}
	row.Closed = true
	return row, nil
}

func (m *Manager) Halts(ctx context.Context, symbol types.SymbolCode, limit int) ([]types.HaltEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := m.db.QueryContext(ctx, `SELECT id, scope, symbol, match_id, reason, detail, start_ms, end_ms FROM halt_events
		WHERE symbol = ? OR scope = 'market' ORDER BY id DESC LIMIT ?`, string(symbol), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []types.HaltEvent
	for rows.Next() {
		var h types.HaltEvent
		var id, start, end int64
		if err := rows.Scan(&id, &h.Scope, &h.Symbol, &h.MatchID, &h.Reason, &h.Detail, &start, &end); err != nil {
			return nil, err
		}
		h.ID, h.StartAt, h.EndAt = uint64(id), types.TS(start), types.TS(end)
		out = append(out, h)
	}
	return out, rows.Err()
}

func (m *Manager) ReferencePrices(ctx context.Context, symbol types.SymbolCode, limit int) ([]types.ReferencePrice, error) {
	m.lock()
	defer m.unlock()
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	var out []types.ReferencePrice
	for i := len(m.rps) - 1; i >= 0 && len(out) < limit; i-- {
		if m.rps[i].Symbol == symbol {
			out = append(out, m.rps[i])
		}
	}
	return out, nil
}

func (m *Manager) NextMatch(ctx context.Context, symbol types.SymbolCode) (types.Match, bool, error) {
	m.lock()
	defer m.unlock()
	now := m.clock.Now()
	var best types.Match
	found := false
	for _, match := range m.matches {
		if match.Status == "canceled" || !hasSymbol(match, symbol) {
			continue
		}
		if match.Status == "live" {
			return match, true, nil
		}
		if match.Status == "finished" {
			continue
		}
		if !found || match.StartTime < best.StartTime {
			if tsTime(match.StartTime).After(now.Add(-6 * time.Hour)) {
				best, found = match, true
			}
		}
	}
	return best, found, nil
}

func (m *Manager) LastSettlement(ctx context.Context, symbol types.SymbolCode) (types.SettlementSummary, bool, error) {
	m.lock()
	defer m.unlock()
	var best types.ReferencePrice
	found := false
	for _, rp := range m.rps {
		if rp.Symbol == symbol && rp.Settlement != nil && (!found || rp.PublishedAt >= best.PublishedAt) {
			best, found = rp, true
		}
	}
	if !found {
		return types.SettlementSummary{}, false, nil
	}
	return *best.Settlement, true, nil
}

// --- memory ----------------------------------------------------------------

type haltRec struct {
	types.HaltEvent
	Expected types.TS
}

func (h haltRec) covers(sym types.SymbolCode, matches map[string]types.Match) bool {
	switch h.Scope {
	case "market":
		return true
	case "symbol":
		return h.Symbol == sym
	case "match":
		match, ok := matches[h.MatchID]
		return ok && hasSymbol(match, sym)
	default:
		return h.Symbol == sym
	}
}

func (m *Manager) latest(sym types.SymbolCode, day string, session types.SessionKind) (types.ReferencePrice, bool) {
	var best types.ReferencePrice
	found := false
	for _, rp := range m.rps {
		if rp.Symbol != sym || rp.TradingDay != day || rp.Session != session {
			continue
		}
		if !found || rp.PublishedAt > best.PublishedAt || (rp.PublishedAt == best.PublishedAt && rp.Source.Version > best.Source.Version) {
			best, found = rp, true
		}
	}
	return best, found
}

func (m *Manager) latestAny(sym types.SymbolCode) (types.ReferencePrice, bool) {
	var best types.ReferencePrice
	found := false
	for _, rp := range m.rps {
		if rp.Symbol == sym && (!found || rp.PublishedAt >= best.PublishedAt) {
			best, found = rp, true
		}
	}
	return best, found
}

func (m *Manager) settlement(sym types.SymbolCode, matchID string) (types.ReferencePrice, bool) {
	var best types.ReferencePrice
	found := false
	for _, rp := range m.rps {
		if rp.Symbol == sym && rp.Source.Kind == "settlement" && rp.Source.MatchID == matchID && (!found || rp.Source.Version > best.Source.Version) {
			best, found = rp, true
		}
	}
	return best, found
}

func (m *Manager) prevClose(sym types.SymbolCode) types.Cents {
	var price int64
	err := m.db.QueryRow(`SELECT close_cents FROM session_closes WHERE symbol = ? ORDER BY closed_ms DESC LIMIT 1`, string(sym)).Scan(&price)
	if err != nil {
		return 0
	}
	return types.Cents(price)
}

func (m *Manager) now() types.TS { return types.TS(m.clock.Now().UnixMilli()) }

func (m *Manager) publish(kind types.EventType, sym types.SymbolCode, payload any) {
	if m.bus == nil {
		return
	}
	m.bus.Publish(types.Event{Type: kind, Symbol: sym, TS: m.now(), Payload: payload})
}

func sameRP(a, b types.ReferencePrice) bool {
	if a.RP != b.RP || a.Source.Kind != b.Source.Kind || a.Source.MatchID != b.Source.MatchID {
		return false
	}
	return math.Abs(a.B-b.B) < 1e-6
}

func invalid(msg string) error {
	return &ports.Error{Status: 422, Code: "invalid", Message: msg}
}

func (m *Manager) load(ctx context.Context) error {
	rows, err := m.db.QueryContext(ctx, `SELECT code, name, game, region, team, team_short, position, status, listed_on, total_supply, float_shares, mm_inventory, ipo_price_cents, grade FROM stocks ORDER BY code`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var s types.Stock
		var ipo int64
		if err := rows.Scan(&s.Code, &s.Name, &s.Game, &s.Region, &s.Team, &s.TeamShort, &s.Position, &s.Status, &s.ListedOn, &s.TotalSupply, &s.FloatShares, &s.MMInventory, &ipo, &s.Grade); err != nil {
			rows.Close()
			return err
		}
		s.IPOPrice = types.Cents(ipo)
		s = m.fill(s, types.ReferencePrice{})
		m.stocks[s.Code] = s
		m.book.AddStock(s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = m.db.QueryContext(ctx, `SELECT symbol, trading_day, session, version, b, rp_cents, source_kind, match_id, params_version, settlement_json, published_ms FROM reference_prices ORDER BY received_ms, version`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var rp types.ReferencePrice
		var price, published int64
		var raw string
		if err := rows.Scan(&rp.Symbol, &rp.TradingDay, &rp.Session, &rp.Source.Version, &rp.B, &price, &rp.Source.Kind, &rp.Source.MatchID, &rp.ParamsVersion, &raw, &published); err != nil {
			rows.Close()
			return err
		}
		rp.RP = types.Cents(price)
		rp.PublishedAt = types.TS(published)
		if raw != "" {
			var summary types.SettlementSummary
			if err := json.Unmarshal([]byte(raw), &summary); err == nil {
				rp.Settlement = &summary
			}
		}
		m.rps = append(m.rps, rp)
	}
	rows.Close()
	rows, err = m.db.QueryContext(ctx, `SELECT json FROM matches`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return err
		}
		var match types.Match
		if err := json.Unmarshal([]byte(raw), &match); err != nil {
			rows.Close()
			return fmt.Errorf("match: %w", err)
		}
		m.matches[match.ID] = match
	}
	rows.Close()
	rows, err = m.db.QueryContext(ctx, `SELECT id, scope, symbol, match_id, reason, detail, start_ms, end_ms, expected_resume_ms FROM halt_events WHERE end_ms = 0`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var h haltRec
		var id, start, end, expect int64
		if err := rows.Scan(&id, &h.Scope, &h.Symbol, &h.MatchID, &h.Reason, &h.Detail, &start, &end, &expect); err != nil {
			return err
		}
		h.ID, h.StartAt, h.EndAt, h.Expected = uint64(id), types.TS(start), types.TS(end), types.TS(expect)
		m.halts = append(m.halts, h)
	}
	return rows.Err()
}

var _ ports.SessionControl = (*Manager)(nil)
