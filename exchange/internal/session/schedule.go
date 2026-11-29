package session

import (
	"time"

	"esm/exchange/internal/clock"
	"esm/exchange/pkg/types"
)

// compute is the timetable (doc 2.4, 4.2, 4.3). The first match wins:
// an explicit halt, then a match halt, then the result session, then the
// main session. The engine may still overlay a circuit breaker.
func (m *Manager) compute(stock types.Stock, now time.Time) types.SymbolState {
	if h, ok := m.explicit(stock.Code, now); ok {
		st := m.halted(stock, now, h.Reason, h.Detail, h.MatchID, time.Time{})
		if h.Expected > 0 {
			st.ResumeAt = h.Expected
			st.PhaseEndsAt = h.Expected
		}
		return st
	}
	if st, ok := m.matchHalt(stock, now); ok {
		return st
	}
	if st, ok := m.resultSession(stock, now); ok {
		return st
	}
	return m.mainSession(stock, now)
}

func (m *Manager) explicit(sym types.SymbolCode, now time.Time) (haltRec, bool) {
	var best haltRec
	found := false
	for _, h := range m.halts {
		if h.EndAt != 0 || !h.covers(sym, m.matches) {
			continue
		}
		if h.Reason == types.HaltPlayerEvent && h.Expected > 0 && types.TS(now.UnixMilli()) >= h.Expected {
			continue
		}
		if !found || h.StartAt >= best.StartAt {
			best, found = h, true
		}
	}
	return best, found
}

func (m *Manager) matchHalt(stock types.Stock, now time.Time) (types.SymbolState, bool) {
	day := clock.TradingDay(now)
	var best types.SymbolState
	var bestStart types.TS
	bestRank := 0
	for _, match := range m.matches {
		if match.Status == "canceled" || !hasSymbol(match, stock.Code) {
			continue
		}
		start := tsTime(match.StartTime)
		if match.Status != "live" && clock.TradingDay(start) != day {
			continue
		}
		low := lopsided(match)
		var reason types.HaltReason
		var rank int
		switch match.Status {
		case "live":
			reason, rank = types.HaltInMatch, 3
		case "finished":
			if _, ok := m.settlement(stock.Code, match.ID); ok {
				continue
			}
			reason, rank = types.HaltAwaitingSettlement, 2
		default:
			if now.Before(m.haltAt(match, start)) {
				continue
			}
			reason, rank = types.HaltPreMatch, 1
		}
		if rank < bestRank {
			continue
		}
		st := m.halted(stock, now, reason, matchDetail(match, reason), match.ID, time.Time{})
		st.LowInfo = low
		if rank > bestRank || match.StartTime < bestStart {
			best, bestRank, bestStart = st, rank, match.StartTime
		}
	}
	return best, bestRank > 0
}

// haltAt is when the pre-match halt begins. An evening match (tip-off at or
// after 15:00) is halted from the main close, so nothing trades between the
// close and the hard halt (doc 4.3).
func (m *Manager) haltAt(match types.Match, start time.Time) time.Time {
	lead := time.Duration(m.cfg.Sessions.PreMatchHaltMinutes) * time.Minute
	if lopsided(match) {
		lead = time.Duration(m.cfg.Sessions.LopsidedPreMatchHaltMinutes) * time.Minute
	}
	at := start.Add(-lead)
	if start.In(clock.Shanghai).Hour()*60+start.In(clock.Shanghai).Minute() >= 15*60 {
		closeAt := clockAt(start, 15, 0)
		if at.After(closeAt) {
			at = closeAt
		}
	}
	return at
}

func (m *Manager) resultSession(stock types.Stock, now time.Time) (types.SymbolState, bool) {
	day := clock.TradingDay(now)
	var match types.Match
	var rp types.ReferencePrice
	found := false
	for _, candidate := range m.matches {
		if candidate.Status != "finished" || !hasSymbol(candidate, stock.Code) {
			continue
		}
		got, ok := m.settlement(stock.Code, candidate.ID)
		if !ok || got.Session != types.SessionResult || got.TradingDay != day {
			continue
		}
		if !found || candidate.EndTime > match.EndTime {
			match, rp, found = candidate, got, true
		}
	}
	if !found {
		return types.SymbolState{}, false
	}
	end := tsTime(match.EndTime)
	if end.IsZero() {
		end = tsTime(rp.PublishedAt)
	}
	resume := end.Add(time.Duration(m.cfg.Sessions.PostMatchResumeMinutes) * time.Minute)
	closeAt := clockAt(now, 23, 0)
	if !now.Before(closeAt) {
		return types.SymbolState{}, false
	}
	st := m.priced(stock, rp, now)
	st.MatchID = match.ID
	st.LowInfo = lopsided(match)
	if now.Before(resume) {
		st.Phase = types.PhaseAuction
		st.AuctionKind = types.AuctionPostMatch
		st.PhaseEndsAt = types.TS(resume.UnixMilli())
		return st, true
	}
	st.Phase = types.PhaseContinuous
	st.PhaseEndsAt = types.TS(closeAt.UnixMilli())
	return st, true
}

func (m *Manager) mainSession(stock types.Stock, now time.Time) types.SymbolState {
	day := clock.TradingDay(now)
	rp, ok := m.latest(stock.Code, day, types.SessionMain)
	open := inMainHours(now)
	if !ok {
		st := m.halted(stock, now, types.HaltDataDelay, "今日参考价还没有发布，暂不开盘", "", time.Time{})
		if !open {
			st.Phase = types.PhaseClosed
			st.HaltReason = ""
			st.HaltDetail = ""
		}
		if prev, ok := m.latestAny(stock.Code); ok {
			st.B, st.RP = prev.B, prev.RP
			st.LimitDown, st.LimitUp = types.PriceBand(prev.RP, stock.LimitPct)
		}
		st.TradingDay = day
		st.Session = types.SessionMain
		return st
	}
	st := m.priced(stock, rp, now)
	st.Phase, st.AuctionKind, st.PhaseEndsAt = phaseAt(now)
	return st
}

func phaseAt(now time.Time) (types.Phase, types.AuctionKind, types.TS) {
	switch {
	case during(now, 9, 15, 9, 25):
		return types.PhaseAuction, types.AuctionOpen, ends(now, 9, 25)
	case during(now, 9, 25, 9, 30):
		return types.PhaseBreak, "", ends(now, 9, 30)
	case during(now, 9, 30, 11, 30):
		return types.PhaseContinuous, "", ends(now, 11, 30)
	case during(now, 11, 30, 13, 0):
		return types.PhaseBreak, "", ends(now, 13, 0)
	case during(now, 13, 0, 14, 57):
		return types.PhaseContinuous, "", ends(now, 14, 57)
	case during(now, 14, 57, 15, 0):
		return types.PhaseAuction, types.AuctionClose, ends(now, 15, 0)
	default:
		return types.PhaseClosed, "", 0
	}
}

func inMainHours(now time.Time) bool {
	p, _, _ := phaseAt(now)
	return p != types.PhaseClosed
}

func (m *Manager) halted(stock types.Stock, now time.Time, reason types.HaltReason, detail, matchID string, resume time.Time) types.SymbolState {
	day := clock.TradingDay(now)
	st := types.SymbolState{
		Symbol: stock.Code, TradingDay: day, Session: types.SessionMain,
		Phase: types.PhaseHalted, HaltReason: reason, HaltDetail: detail, MatchID: matchID,
		TS: types.TS(now.UnixMilli()),
	}
	if rp, ok := m.latest(stock.Code, day, types.SessionMain); ok {
		st.B, st.RP = rp.B, rp.RP
		st.LimitDown, st.LimitUp = types.PriceBand(rp.RP, stock.LimitPct)
		st.PrevClose = m.prevClose(stock.Code)
	} else if rp, ok := m.latestAny(stock.Code); ok {
		st.B, st.RP = rp.B, rp.RP
		st.LimitDown, st.LimitUp = types.PriceBand(rp.RP, stock.LimitPct)
	}
	if !resume.IsZero() {
		st.ResumeAt = types.TS(resume.UnixMilli())
	}
	return st
}

func (m *Manager) priced(stock types.Stock, rp types.ReferencePrice, now time.Time) types.SymbolState {
	low, high := types.PriceBand(rp.RP, stock.LimitPct)
	return types.SymbolState{
		Symbol: stock.Code, TradingDay: rp.TradingDay, Session: rp.Session,
		B: rp.B, RP: rp.RP, LimitDown: low, LimitUp: high,
		PrevClose: m.prevClose(stock.Code), TS: types.TS(now.UnixMilli()),
	}
}

func matchDetail(match types.Match, reason types.HaltReason) string {
	switch reason {
	case types.HaltInMatch:
		return "比赛进行中"
	case types.HaltAwaitingSettlement:
		return "比赛已结束，正在等待赛果结算"
	default:
		return "赛前停牌，开赛时间 " + tsTime(match.StartTime).Format("15:04")
	}
}

func lopsided(m types.Match) bool {
	return m.PSeriesA > 0 && (m.PSeriesA >= 0.85 || m.PSeriesA <= 0.15)
}

func hasSymbol(m types.Match, sym types.SymbolCode) bool {
	for _, s := range m.Symbols {
		if s == sym {
			return true
		}
	}
	return false
}

func tsTime(ts types.TS) time.Time {
	if ts == 0 {
		return time.Time{}
	}
	return time.UnixMilli(int64(ts)).In(clock.Shanghai)
}

func clockAt(day time.Time, hh, mm int) time.Time {
	d := day.In(clock.Shanghai)
	return time.Date(d.Year(), d.Month(), d.Day(), hh, mm, 0, 0, clock.Shanghai)
}

func during(now time.Time, sh, sm, eh, em int) bool {
	return !now.Before(clockAt(now, sh, sm)) && now.Before(clockAt(now, eh, em))
}

func ends(now time.Time, hh, mm int) types.TS {
	return types.TS(clockAt(now, hh, mm).UnixMilli())
}
