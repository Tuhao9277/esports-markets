package alerts

import (
	"encoding/json"
	"math"
	"sort"
	"strings"
	"time"

	"esm/exchange/internal/clock"
	"esm/exchange/pkg/types"
)

// eventCommunity is published by the social module (heat and followers per
// symbol). It is not in pkg/types yet; the payload is decoded through JSON so
// the two modules share no Go type.
const eventCommunity types.EventType = "community"

const (
	kindSurge      = "surge"
	kindPlunge     = "plunge"
	kindVolume     = "volume"
	kindLimitLock  = "limit_lock"
	kindLimitBreak = "limit_break"
	kindBookShift  = "book_shift"
	kindResume     = "resume"
	kindBlockTrade = "block_trade"
)

// sink receives finished alerts and answers the two questions the detector
// cannot answer from memory after a restart.
type sink interface {
	emit(a types.Alert, seq uint64)
	lastAlertAt(sym types.SymbolCode) types.TS
	resumeExists(sym types.SymbolCode, since types.TS) bool
}

type tradePt struct {
	ts    types.TS
	price types.Cents
	qty   types.Qty
	amt   types.Cents
	cont  bool   // continuous matching (auction prints are excluded from the volume rule)
	key   string // trading_day/session: main and result sessions are measured apart
}

type bookPt struct {
	ts         types.TS
	seq        uint64
	bid5, ask5 int64
	bestAsk    int64
}

// dayVol is one day of continuous-trading turnover: the baseline of the
// volume rule.
type dayVol struct {
	Day           string `json:"day"`
	TurnoverCents int64  `json:"turnover_cents"`
	Seconds       int64  `json:"seconds"`
}

type symState struct {
	info     symbolInfo
	st       types.SymbolState
	hasState bool
	seq      uint64

	trades []tradePt
	older  *tradePt // most recent trade already pruned from trades

	book        []bookPt
	bookPending types.TS // when the current book shift was first seen; 0 = none

	rp            types.Cents // RP of the latest rp event
	settlement    *SettlementFacts
	settlementKey string

	mm         *types.MMQuote
	community  *CommunityFacts
	playerHalt *types.HaltEvent

	lastAlertAt    types.TS
	cooldownLoaded bool
	resultOpenDay  string
	resultOpenAt   types.TS

	limitSide   string // candidate: price sits at this limit since limitSince
	limitSince  types.TS
	limitPrice  types.Cents
	locked      string // established lock ("up" | "down")
	lockedPrice types.Cents

	contSince types.TS // start of the observed continuous phase; 0 = not in one
	contDay   string
	vol       []dayVol
}

type detector struct {
	cfg       Config
	out       sink
	syms      map[types.SymbolCode]*symState
	matches   map[string]types.Match
	matchFeed bool
	volDirty  bool
}

func newDetector(cfg Config, infos []symbolInfo, out sink) *detector {
	d := &detector{cfg: cfg, out: out, syms: map[types.SymbolCode]*symState{}, matches: map[string]types.Match{}}
	for _, in := range infos {
		d.syms[in.Code] = &symState{info: in}
	}
	return d
}

func (d *detector) sym(code types.SymbolCode) *symState {
	s := d.syms[code]
	if s == nil {
		// Listed at runtime and absent from config/symbols.json: only the code is known.
		s = &symState{info: symbolInfo{Code: code, Name: string(code)}}
		d.syms[code] = s
	}
	return s
}

// payload accepts T, *T, or anything that round-trips to T through JSON.
func payload[T any](p any) (T, bool) {
	var zero T
	switch v := p.(type) {
	case T:
		return v, true
	case *T:
		if v != nil {
			return *v, true
		}
		return zero, false
	case nil:
		return zero, false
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

func sessionKey(day string, s types.SessionKind) string { return day + "/" + string(s) }

func (s *symState) stateKey() string {
	if !s.hasState {
		return ""
	}
	return sessionKey(s.st.TradingDay, s.st.Session)
}

func (s *symState) trading() bool {
	return s.hasState && (s.st.Phase == types.PhaseContinuous || s.st.Phase == types.PhaseAuction)
}

// handle processes one bus event. now is the fallback time for payloads
// without their own timestamp.
func (d *detector) handle(e types.Event, now types.TS) {
	if e.TS != 0 {
		now = e.TS
	}
	switch e.Type {
	case types.EventTrade:
		if t, ok := payload[types.Trade](e.Payload); ok && t.Symbol != "" {
			d.onTrade(t, e.Seq, now)
		}
	case types.EventDepth:
		if dp, ok := payload[types.DepthSnapshot](e.Payload); ok && dp.Symbol != "" {
			d.onDepth(dp, e.Seq, now)
		}
	case types.EventState:
		if st, ok := payload[types.SymbolState](e.Payload); ok && st.Symbol != "" {
			d.onState(st, e.Seq, now)
		}
	case types.EventRP:
		if rp, ok := payload[types.ReferencePrice](e.Payload); ok && rp.Symbol != "" {
			d.onRP(rp)
		}
	case types.EventHalt:
		if h, ok := payload[types.HaltEvent](e.Payload); ok && h.Symbol != "" && h.Reason == types.HaltPlayerEvent {
			d.sym(h.Symbol).playerHalt = &h
		}
	case types.EventMatch:
		if m, ok := payload[types.Match](e.Payload); ok && m.ID != "" {
			d.onMatch(m, now)
		}
	case types.EventMMQuote:
		if q, ok := payload[types.MMQuote](e.Payload); ok && q.Symbol != "" {
			d.sym(q.Symbol).mm = &q
		}
	case eventCommunity:
		var c struct {
			Symbol    types.SymbolCode `json:"symbol"`
			Heat1h    int              `json:"heat_1h"`
			Heat24h   int              `json:"heat_24h"`
			Followers int              `json:"followers"`
			TS        types.TS         `json:"ts"`
		}
		if b, err := json.Marshal(e.Payload); err == nil && json.Unmarshal(b, &c) == nil && c.Symbol != "" {
			d.sym(c.Symbol).community = &CommunityFacts{Heat1h: c.Heat1h, Heat24h: c.Heat24h, Followers: c.Followers, Source: "social", TS: c.TS}
		}
	}
}

func (d *detector) ms(seconds int) types.TS { return types.TS(seconds) * 1000 }

func (d *detector) onTrade(t types.Trade, seq uint64, now types.TS) {
	ts := t.TS
	if ts == 0 {
		ts = now
	}
	s := d.sym(t.Symbol)
	if seq > 0 {
		s.seq = seq
	}
	pt := tradePt{ts: ts, price: t.Price, qty: t.Qty, amt: types.Amount(t.Price, t.Qty),
		cont: t.Kind != types.TradeAuction, key: sessionKey(t.TradingDay, t.Session)}
	s.trades = append(s.trades, pt)
	d.pruneTrades(s, ts)
	if pt.cont && s.contSince > 0 {
		s.addVol(s.contDay, int64(pt.amt), 0, d.cfg.VolumeBaselineDays)
		d.volDirty = true
	}

	kind := ""
	var extra func(*FactCard)

	// 炸板: an established lock gives way by limit_break_pct or more.
	if s.locked != "" && s.lockedPrice > 0 {
		back := float64(s.lockedPrice-pt.price) / float64(s.lockedPrice) * 100
		if s.locked == "down" {
			back = -back
		}
		if back >= d.cfg.LimitBreakPct {
			side, price, pct := s.locked, s.lockedPrice, round2(back)
			s.locked = ""
			kind = kindLimitBreak
			extra = func(f *FactCard) {
				f.Limit = &LimitFacts{Side: side, Price: price.String(), BreakPct: pf(pct)}
			}
		}
	}
	d.trackLimit(s, pt)

	if kind == "" {
		if chg, ok := d.windowChange(s, ts, pt.key, d.cfg.SurgeWindowSeconds); ok {
			thr := d.cfg.SurgePct
			if t.Session == types.SessionResult && s.resultOpenDay == t.TradingDay && s.resultOpenAt > 0 &&
				ts-s.resultOpenAt <= d.ms(d.cfg.ResumeWindowSeconds) {
				thr = d.cfg.SurgePctAfterResume
			}
			if chg >= thr {
				kind = kindSurge
			} else if -chg >= thr {
				kind = kindPlunge
			}
		}
	}
	if kind == "" && d.isBlock(s, pt) {
		kind = kindBlockTrade
	}
	if kind == "" && pt.cont {
		if base := d.baseline(s, t.TradingDay); base > 0 {
			_, turn := d.windowVolume(s, ts, "", d.cfg.VolumeWindowSeconds, true)
			if float64(turn) >= d.cfg.VolumeMultiple*base {
				kind = kindVolume
			}
		}
	}
	if kind != "" {
		d.fire(s, kind, ts, pt.key, &pt, extra)
	}
}

func (d *detector) isBlock(s *symState, pt tradePt) bool {
	return s.info.Float > 0 && d.cfg.BlockTradePctOfFloat > 0 &&
		float64(pt.qty)*100 >= d.cfg.BlockTradePctOfFloat*float64(s.info.Float)
}

// trackLimit keeps the limit-lock candidate: the price must stay at the limit
// for limit_hold_seconds (checked on tick) to become a lock.
func (d *detector) trackLimit(s *symState, pt tradePt) {
	if !s.hasState || s.stateKey() != pt.key || s.st.LimitUp <= 0 {
		return
	}
	side, price := "", types.Cents(0)
	switch {
	case pt.price >= s.st.LimitUp:
		side, price = "up", s.st.LimitUp
	case s.st.LimitDown > 0 && pt.price <= s.st.LimitDown:
		side, price = "down", s.st.LimitDown
	}
	if side == "" {
		s.limitSide = ""
		return
	}
	if s.locked == side || s.limitSide == side {
		return
	}
	s.limitSide, s.limitSince, s.limitPrice = side, pt.ts, price
}

func (d *detector) pruneTrades(s *symState, now types.TS) {
	horizon := d.cfg.SurgeWindowSeconds
	if d.cfg.VolumeWindowSeconds > horizon {
		horizon = d.cfg.VolumeWindowSeconds
	}
	cut := now - d.ms(horizon) - 1000
	i := 0
	for i < len(s.trades) && s.trades[i].ts < cut {
		i++
	}
	if i > 0 {
		last := s.trades[i-1]
		s.older = &last
		s.trades = append(s.trades[:0], s.trades[i:]...)
	}
}

// windowChange is the percentage move of the latest price in session key
// against the price in effect `window` seconds ago in the same session. With
// no earlier trade in the session the base is the session RP for the main
// session, and the session's first print for the result session (the opening
// move against RP is what the resume alert reports).
func (d *detector) windowChange(s *symState, now types.TS, key string, window int) (float64, bool) {
	var last *tradePt
	for i := len(s.trades) - 1; i >= 0; i-- {
		if s.trades[i].key == key {
			last = &s.trades[i]
			break
		}
	}
	if last == nil || last.ts < now-d.ms(window) {
		return 0, false
	}
	cut := now - d.ms(window)
	var base types.Cents
	if s.older != nil && s.older.key == key && s.older.ts <= cut {
		base = s.older.price
	}
	var first *tradePt
	for i := range s.trades {
		p := &s.trades[i]
		if p.key != key {
			continue
		}
		if p.ts <= cut {
			base = p.price
		} else if first == nil {
			first = p
		}
	}
	if base == 0 {
		if s.hasState && s.stateKey() == key && s.st.RP > 0 && s.st.Session != types.SessionResult {
			base = s.st.RP
		} else if first != nil {
			base = first.price
		}
	}
	if base == 0 {
		return 0, false
	}
	return pctChange(last.price, base), true
}

// windowVolume sums the trades of the last `window` seconds. key "" means any session.
func (d *detector) windowVolume(s *symState, now types.TS, key string, window int, contOnly bool) (types.Qty, types.Cents) {
	cut := now - d.ms(window)
	var q types.Qty
	var a types.Cents
	for _, p := range s.trades {
		if p.ts <= cut || p.ts > now || (key != "" && p.key != key) || (contOnly && !p.cont) {
			continue
		}
		q += p.qty
		a += p.amt
	}
	return q, a
}

func (s *symState) addVol(day string, cents, secs int64, keep int) {
	if day == "" {
		return
	}
	n := len(s.vol)
	if n == 0 || s.vol[n-1].Day != day {
		s.vol = append(s.vol, dayVol{Day: day})
		sort.SliceStable(s.vol, func(i, j int) bool { return s.vol[i].Day < s.vol[j].Day })
		if len(s.vol) > keep+1 {
			s.vol = s.vol[len(s.vol)-keep-1:]
		}
	}
	for i := range s.vol {
		if s.vol[i].Day == day {
			s.vol[i].TurnoverCents += cents
			s.vol[i].Seconds += secs
		}
	}
}

// baseline is the average continuous-trading turnover (cents) per volume
// window over the previous trading days; 0 when there is no history.
func (d *detector) baseline(s *symState, today string) float64 {
	var cents, secs int64
	days := 0
	for i := len(s.vol) - 1; i >= 0 && days < d.cfg.VolumeBaselineDays; i-- {
		if s.vol[i].Day >= today {
			continue
		}
		cents += s.vol[i].TurnoverCents
		secs += s.vol[i].Seconds
		days++
	}
	if secs < int64(d.cfg.VolumeWindowSeconds) || cents <= 0 {
		return 0
	}
	return float64(cents) / float64(secs) * float64(d.cfg.VolumeWindowSeconds)
}

func (d *detector) closeCont(s *symState, now types.TS) {
	if s.contSince == 0 {
		return
	}
	if secs := int64(now-s.contSince) / 1000; secs > 0 {
		s.addVol(s.contDay, 0, secs, d.cfg.VolumeBaselineDays)
		d.volDirty = true
	}
	s.contSince = 0
}

func resultOpen(st types.SymbolState) bool {
	return st.Session == types.SessionResult &&
		(st.Phase == types.PhaseContinuous || (st.Phase == types.PhaseAuction && st.AuctionKind == types.AuctionPeriodic))
}

func (d *detector) onState(st types.SymbolState, seq uint64, now types.TS) {
	if st.TS != 0 {
		now = st.TS
	}
	s := d.sym(st.Symbol)
	if seq > 0 {
		s.seq = seq
	}
	prev, had := s.st, s.hasState
	keyChanged := !had || prev.TradingDay != st.TradingDay || prev.Session != st.Session

	if had && prev.Phase == types.PhaseContinuous && (st.Phase != types.PhaseContinuous || prev.TradingDay != st.TradingDay) {
		d.closeCont(s, now)
	}
	if st.Phase == types.PhaseContinuous && s.contSince == 0 {
		s.contSince, s.contDay = now, st.TradingDay
	}
	if keyChanged || prev.Phase != st.Phase {
		s.book, s.bookPending = nil, 0
		if keyChanged || st.Phase == types.PhaseHalted || st.Phase == types.PhaseClosed {
			s.limitSide, s.locked = "", ""
		}
	}
	s.st, s.hasState = st, true

	// 复牌异动: the first time the result session trades. It needs an observed
	// transition, so a restart in the middle of the session does not repeat it.
	if had && resultOpen(st) && s.resultOpenDay != st.TradingDay {
		s.resultOpenDay = st.TradingDay
		if !(prev.TradingDay == st.TradingDay && resultOpen(prev)) {
			s.resultOpenAt = now
			dayStart := now - 24*3600*1000
			if t, err := time.ParseInLocation("2006-01-02", st.TradingDay, clock.Shanghai); err == nil {
				dayStart = types.TS(t.UnixMilli())
			}
			if !d.out.resumeExists(st.Symbol, dayStart) {
				d.fire(s, kindResume, now, s.stateKey(), nil, nil)
			}
		}
	}
}

func (d *detector) onRP(rp types.ReferencePrice) {
	s := d.sym(rp.Symbol)
	key := sessionKey(rp.TradingDay, rp.Session)
	before := s.rp
	if before == 0 && s.hasState && s.stateKey() != key {
		before = s.st.RP
	}
	if sm := rp.Settlement; sm != nil {
		f := &SettlementFacts{
			MatchID: sm.MatchID, Version: sm.Version, Opponent: sm.Opponent, Score: sm.Score,
			DPS: sm.DPS, G: sm.G, BBefore: sm.BBefore, BAfter: sm.BAfter,
			RPAfter: rp.RP.String(), PublishedAt: rp.PublishedAt,
		}
		if before > 0 {
			f.RPBefore = before.String()
		}
		s.settlement, s.settlementKey = f, key
	}
	s.rp = rp.RP
}

func (d *detector) onMatch(m types.Match, now types.TS) {
	d.matchFeed = true
	d.matches[m.ID] = m
	for id, old := range d.matches {
		if old.StartTime < now-3*24*3600*1000 {
			delete(d.matches, id)
		}
	}
}

func (d *detector) onDepth(dp types.DepthSnapshot, seq uint64, now types.TS) {
	if dp.TS != 0 {
		now = dp.TS
	}
	s := d.sym(dp.Symbol)
	if seq > 0 {
		s.seq = seq
	} else if dp.Seq > 0 {
		s.seq = dp.Seq
	}
	if !s.hasState || s.st.Phase != types.PhaseContinuous {
		// During auctions the book is crossed; outside trading it is empty.
		s.book, s.bookPending = nil, 0
		return
	}
	pt := bookPt{ts: now, seq: s.seq}
	for i, l := range dp.Bids {
		if i < 5 {
			pt.bid5 += int64(l.Qty)
		}
	}
	for i, l := range dp.Asks {
		if i < 5 {
			pt.ask5 += int64(l.Qty)
		}
	}
	if len(dp.Asks) > 0 {
		pt.bestAsk = int64(dp.Asks[0].Qty)
	}
	s.book = append(s.book, pt)
	// Keep the window plus the one snapshot that was in effect when it began.
	cut := now - d.ms(d.cfg.BookShiftWindowSeconds)
	i := 0
	for i+1 < len(s.book) && s.book[i+1].ts <= cut {
		i++
	}
	if i > 0 {
		s.book = append(s.book[:0], s.book[i:]...)
	}
	d.checkBook(s, now)
}

// bookChange compares the latest five-level totals with the snapshot in
// effect one window ago. nil means no reference (less than one window of
// history in this phase, or an empty side then).
func (d *detector) bookChange(s *symState, now types.TS) (bid, ask *float64) {
	if len(s.book) == 0 {
		return nil, nil
	}
	cut := now - d.ms(d.cfg.BookShiftWindowSeconds)
	var ref *bookPt
	for i := range s.book {
		if s.book[i].ts <= cut {
			ref = &s.book[i]
		}
	}
	if ref == nil {
		return nil, nil
	}
	cur := s.book[len(s.book)-1]
	if ref.bid5 > 0 {
		bid = pf(round2(float64(cur.bid5-ref.bid5) / float64(ref.bid5) * 100))
	}
	if ref.ask5 > 0 {
		ask = pf(round2(float64(cur.ask5-ref.ask5) / float64(ref.ask5) * 100))
	}
	return bid, ask
}

func (d *detector) checkBook(s *symState, now types.TS) {
	if !s.hasState || s.st.Phase != types.PhaseContinuous {
		s.bookPending = 0
		return
	}
	bid, ask := d.bookChange(s, now)
	hit := (bid != nil && math.Abs(*bid) >= d.cfg.BookShiftPct) || (ask != nil && math.Abs(*ask) >= d.cfg.BookShiftPct)
	if !hit {
		s.bookPending = 0
		return
	}
	if s.bookPending == 0 {
		s.bookPending = now
	}
	if now-s.bookPending >= d.ms(d.cfg.BookShiftConfirmSeconds) {
		s.bookPending = 0
		d.fire(s, kindBookShift, now, s.stateKey(), nil, nil)
	}
}

// tick runs the time-based rules.
func (d *detector) tick(now types.TS) {
	for _, s := range d.syms {
		if s.limitSide != "" && now-s.limitSince >= d.ms(d.cfg.LimitHoldSeconds) {
			side, price := s.limitSide, s.limitPrice
			s.limitSide = ""
			if s.trading() {
				s.locked, s.lockedPrice = side, price
				hold := d.cfg.LimitHoldSeconds
				d.fire(s, kindLimitLock, now, s.stateKey(), nil, func(f *FactCard) {
					f.Limit = &LimitFacts{Side: side, Price: price.String(), HoldSeconds: hold}
				})
			}
		}
		if len(s.book) > 0 {
			d.checkBook(s, now)
		}
	}
}

// flush closes the open continuous segments so the baseline can be saved.
func (d *detector) flush(now types.TS) {
	for _, s := range d.syms {
		if s.contSince > 0 {
			day := s.contDay
			d.closeCont(s, now)
			if s.hasState && s.st.Phase == types.PhaseContinuous {
				s.contSince, s.contDay = now, day
			}
		}
	}
}

func (d *detector) volumeHistory() map[string][]dayVol {
	out := map[string][]dayVol{}
	for code, s := range d.syms {
		if len(s.vol) > 0 {
			out[string(code)] = append([]dayVol(nil), s.vol...)
		}
	}
	return out
}

func (d *detector) loadVolumeHistory(h map[string][]dayVol) {
	for code, v := range h {
		s := d.sym(types.SymbolCode(code))
		s.vol = append([]dayVol(nil), v...)
		sort.SliceStable(s.vol, func(i, j int) bool { return s.vol[i].Day < s.vol[j].Day })
	}
}

func (d *detector) fire(s *symState, kind string, ts types.TS, key string, trade *tradePt, extra func(*FactCard)) {
	if kind != kindResume {
		// One alert per symbol per cooldown. The resume alert is mandatory
		// (doc 4.5 "必出解读") and neither waits for the cooldown nor starts it,
		// otherwise the lowered threshold after the open could never fire.
		if !s.cooldownLoaded {
			s.lastAlertAt, s.cooldownLoaded = d.out.lastAlertAt(s.info.Code), true
		}
		if gap := ts - s.lastAlertAt; s.lastAlertAt > 0 && gap >= 0 && gap < d.ms(d.cfg.PerSymbolCooldownSeconds) {
			return
		}
		s.lastAlertAt = ts
	}
	fc := d.buildFacts(s, kind, ts, key, trade)
	if extra != nil {
		extra(&fc)
	}
	causes := recallCauses(fc, d.cfg)
	facts := fc.toMap()
	n := composeNarrative(fc, facts, causes, d.cfg)
	d.out.emit(types.Alert{
		Symbol: s.info.Code, Kind: kind, TriggerAt: ts, Facts: facts, Causes: n.causes,
		Narrative: n.text, NarrativeSource: n.source, Confidence: n.confidence,
	}, s.seq)
}

func (d *detector) buildFacts(s *symState, kind string, ts types.TS, key string, trade *tradePt) FactCard {
	fc := FactCard{Symbol: string(s.info.Code), Name: s.info.Name, Kind: kind, TriggerAt: ts}
	if _, sess, ok := strings.Cut(key, "/"); ok && (sess == string(types.SessionMain) || sess == string(types.SessionResult)) {
		fc.Session = sess
	}
	sameSession := s.hasState && s.stateKey() == key

	// quote
	var last types.Cents
	switch {
	case trade != nil:
		last = trade.price
	case kind == kindResume && sameSession && s.st.Last > 0:
		last = s.st.Last
	default:
		for i := len(s.trades) - 1; i >= 0; i-- {
			if s.trades[i].key == key {
				last = s.trades[i].price
				break
			}
		}
		if last == 0 && sameSession {
			if last = s.st.Last; last == 0 {
				last = s.st.RP
			}
		}
	}
	q := QuoteFacts{Last: last.String(), Source: "marketdata", TS: ts}
	if sameSession && s.st.RP > 0 {
		q.RP = s.st.RP.String()
		q.ChangePctVsRP = pf(pctChange(last, s.st.RP))
	}
	window := d.cfg.SurgeWindowSeconds
	if kind == kindVolume {
		window = d.cfg.VolumeWindowSeconds
	}
	if chg, ok := d.windowChange(s, ts, key, window); ok {
		q.ChangePctWindow, q.WindowSeconds = pf(chg), window
	}
	if vq, va := d.windowVolume(s, ts, key, window, kind == kindVolume); vq > 0 {
		v := int64(vq)
		q.VolumeWindow, q.TurnoverWindow, q.WindowSeconds = &v, va.String(), window
		if kind == kindVolume {
			if day, _, ok := strings.Cut(key, "/"); ok {
				if base := d.baseline(s, day); base > 0 {
					q.VolumeMultiple = pf(round2(float64(va) / base))
				}
			}
		}
	}
	fc.Quote = q

	if trade != nil && d.isBlock(s, *trade) {
		fc.BlockTrade = &BlockFacts{Qty: int64(trade.qty), Price: trade.price.String(),
			PctOfFloat: round2(float64(trade.qty) / float64(s.info.Float) * 100)}
	}

	if n := len(s.book); n > 0 && s.hasState && s.st.Phase == types.PhaseContinuous {
		cur := s.book[n-1]
		b := &BookFacts{BidQty5: cur.bid5, AskQty5: cur.ask5, BestAskQty: cur.bestAsk, Seq: cur.seq, Source: "engine", TS: cur.ts}
		b.BidQtyChangePct, b.AskQtyChangePct = d.bookChange(s, ts)
		if b.BidQtyChangePct != nil || b.AskQtyChangePct != nil {
			b.WindowSeconds = d.cfg.BookShiftWindowSeconds
		}
		fc.Book = b
	}

	// The settlement is a fact of this alert only while its session is trading.
	if s.settlement != nil && s.settlementKey == key {
		c := *s.settlement
		fc.Settlement = &c
	}
	fc.Schedule = d.scheduleFacts(s, ts)
	fc.Sector = d.sectorFacts(s, ts)
	if s.mm != nil {
		fc.MM = &MMFacts{Mode: s.mm.Mode, Inventory: int64(s.mm.Inventory), TS: s.mm.TS}
	}
	if s.community != nil {
		c := *s.community
		fc.Community = &c
	}
	return fc
}

func teamIs(in symbolInfo, team string) bool {
	team = strings.TrimSpace(team)
	return team != "" && (strings.EqualFold(team, in.Team) || strings.EqualFold(team, in.TeamShort))
}

func (d *detector) scheduleFacts(s *symState, now types.TS) *ScheduleFacts {
	halted := s.hasState && s.st.Phase == types.PhaseHalted
	f := &ScheduleFacts{Halted: halted}
	if halted {
		f.HaltReason = string(s.st.HaltReason)
	}
	if !d.matchFeed {
		// No schedule has been received: do not claim "no match today".
		if !halted {
			return nil
		}
		f.NextMatchID = s.st.MatchID
		return f
	}
	today := clock.TradingDay(time.UnixMilli(int64(now)))
	has := false
	var next *types.Match
	for _, m := range d.matches {
		if m.Status == "canceled" {
			continue
		}
		mine := false
		for _, c := range m.Symbols {
			if c == s.info.Code {
				mine = true
				break
			}
		}
		if !mine {
			continue
		}
		if clock.TradingDay(time.UnixMilli(int64(m.StartTime))) == today {
			has = true
		}
		upcoming := m.Status == "live" || ((m.Status == "scheduled" || m.Status == "delayed") && m.StartTime >= now)
		if upcoming && (next == nil || m.StartTime < next.StartTime || (m.StartTime == next.StartTime && m.ID < next.ID)) {
			mm := m
			next = &mm
		}
	}
	f.HasMatchToday = &has
	if next != nil {
		f.NextMatchID, f.NextMatchStart = next.ID, next.StartTime
		if next.PSeriesA > 0 && next.PSeriesA < 1 {
			if teamIs(s.info, next.TeamA) {
				f.PSeries = pf(math.Round(next.PSeriesA*1000) / 1000)
			} else if teamIs(s.info, next.TeamB) {
				f.PSeries = pf(math.Round((1-next.PSeriesA)*1000) / 1000)
			}
		}
	}
	return f
}

// sectorFacts lists same-team and same-position symbols that traded in the
// same window, largest move first.
func (d *detector) sectorFacts(s *symState, now types.TS) []SectorFact {
	var out []SectorFact
	for code, o := range d.syms {
		if code == s.info.Code || len(o.trades) == 0 {
			continue
		}
		rel := ""
		switch {
		case o.info.TeamShort != "" && strings.EqualFold(o.info.TeamShort, s.info.TeamShort),
			o.info.Team != "" && strings.EqualFold(o.info.Team, s.info.Team):
			rel = "team"
		case o.info.Position != "" && o.info.Position == s.info.Position:
			rel = "position"
		default:
			continue
		}
		chg, ok := d.windowChange(o, now, o.trades[len(o.trades)-1].key, d.cfg.SurgeWindowSeconds)
		if !ok {
			continue
		}
		out = append(out, SectorFact{Symbol: string(code), Name: o.info.Name, Relation: rel, ChangePct: chg})
	}
	sort.Slice(out, func(i, j int) bool {
		ai, aj := math.Abs(out[i].ChangePct), math.Abs(out[j].ChangePct)
		if ai != aj {
			return ai > aj
		}
		return out[i].Symbol < out[j].Symbol
	})
	if len(out) > 5 {
		out = out[:5]
	}
	return out
}
