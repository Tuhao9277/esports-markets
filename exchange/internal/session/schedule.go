package session

import (
	"math"
	"time"

	"esm/exchange/internal/clock"
	"esm/exchange/internal/config"
	"esm/exchange/pkg/types"
)

// compute is the timetable. Priority: explicit halt → match halt/resume
// countdown → main continuous window. Limit up/down come from RP × LimitPct;
// there is no circuit-breaker overlay.
func (m *Manager) compute(stock types.Stock, now time.Time) types.SymbolState {
	if h, ok := m.explicit(stock.Code, now); ok {
		st := m.halted(stock, now, h.Reason, h.Detail, h.MatchID, time.Time{})
		if h.Expected > 0 {
			st.ResumeAt = h.Expected
			st.PhaseEndsAt = h.Expected
			st.ResumeCountdownSec = countdownSec(now, h.Expected)
		}
		return st
	}
	if st, ok := m.matchHalt(stock, now); ok {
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
	day := m.tradingDay(now)
	var best types.SymbolState
	var bestStart types.TS
	bestRank := 0
	for _, match := range m.matches {
		if match.Status == "canceled" || !hasSymbol(match, stock.Code) {
			continue
		}
		start := tsTime(match.StartTime)
		if match.Status != "live" && match.Status != "finished" && clock.TradingDay(start) != day && m.tradingDay(start) != day {
			continue
		}
		low := lopsided(match)
		var reason types.HaltReason
		var rank int
		var resumeAt time.Time
		switch match.Status {
		case "live":
			reason, rank = types.HaltInMatch, 3
		case "finished":
			end := tsTime(match.EndTime)
			if end.IsZero() {
				end = now
			}
			mins := m.cfg.Sessions.PostMatchResumeMinutes
			if mins <= 0 {
				mins = 5
			}
			resumeAt = end.Add(time.Duration(mins) * time.Minute)
			if now.Before(resumeAt) {
				reason, rank = types.HaltPostMatchResume, 2
			} else {
				// Countdown finished: fall through to main session (no halt).
				continue
			}
		default:
			if now.Before(m.haltAt(match, start)) {
				continue
			}
			reason, rank = types.HaltPreMatch, 1
		}
		if rank < bestRank {
			continue
		}
		st := m.halted(stock, now, reason, matchDetail(match, reason), match.ID, resumeAt)
		st.LowInfo = low
		if !resumeAt.IsZero() {
			st.ResumeAt = types.TS(resumeAt.UnixMilli())
			st.PhaseEndsAt = st.ResumeAt
			st.ResumeCountdownSec = countdownSec(now, st.ResumeAt)
		}
		if rank > bestRank || match.StartTime < bestStart {
			best, bestRank, bestStart = st, rank, match.StartTime
		}
	}
	return best, bestRank > 0
}

// haltAt is when the pre-match halt begins.
func (m *Manager) haltAt(match types.Match, start time.Time) time.Time {
	lead := time.Duration(m.cfg.Sessions.PreMatchHaltMinutes) * time.Minute
	if lopsided(match) {
		lead = time.Duration(m.cfg.Sessions.LopsidedPreMatchHaltMinutes) * time.Minute
	}
	return start.Add(-lead)
}

func (m *Manager) mainSession(stock types.Stock, now time.Time) types.SymbolState {
	day := m.tradingDay(now)
	rp, ok := m.latest(stock.Code, day, types.SessionMain)
	open := m.inContinuous(now)
	if !ok {
		// Fall back to any prior RP so limit bands and MM still have a mid.
		prev, havePrev := m.latestAny(stock.Code)
		st := m.halted(stock, now, types.HaltDataDelay, "今日参考价还没有发布，暂不开盘", "", time.Time{})
		if !open {
			st.Phase = types.PhaseClosed
			st.HaltReason = ""
			st.HaltDetail = ""
		}
		if havePrev {
			st.B, st.RP = prev.B, prev.RP
			st.LimitDown, st.LimitUp = types.PriceBand(prev.RP, stock.LimitPct)
		}
		st.TradingDay = day
		st.Session = types.SessionMain
		return st
	}
	st := m.priced(stock, rp, now)
	st.Phase, st.PhaseEndsAt = m.phaseAt(now)
	return st
}

func (m *Manager) phaseAt(now time.Time) (types.Phase, types.TS) {
	if !m.inContinuous(now) {
		return types.PhaseClosed, 0
	}
	return types.PhaseContinuous, types.TS(m.sessionEnd(now).UnixMilli())
}

func (m *Manager) inContinuous(now time.Time) bool {
	start, end, overnight, err := config.ContinuousWindow(m.cfg.Sessions)
	if err != nil {
		return false
	}
	at := offsetFromMidnight(now)
	if overnight {
		return at >= start || at < end
	}
	return at >= start && at < end
}

func (m *Manager) sessionEnd(now time.Time) time.Time {
	start, end, overnight, err := config.ContinuousWindow(m.cfg.Sessions)
	if err != nil {
		return now
	}
	local := now.In(clock.Shanghai)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, clock.Shanghai)
	at := local.Sub(midnight)
	if overnight {
		if at >= start {
			return midnight.Add(24*time.Hour + end)
		}
		return midnight.Add(end)
	}
	_ = start
	return midnight.Add(end)
}

func (m *Manager) tradingDay(now time.Time) string {
	start, end, _, err := config.ContinuousWindow(m.cfg.Sessions)
	if err != nil {
		return clock.TradingDay(now)
	}
	return clock.SessionTradingDay(now, start, end)
}

func (m *Manager) halted(stock types.Stock, now time.Time, reason types.HaltReason, detail, matchID string, resume time.Time) types.SymbolState {
	day := m.tradingDay(now)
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
		st.ResumeCountdownSec = countdownSec(now, st.ResumeAt)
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
	case types.HaltPostMatchResume, types.HaltAwaitingSettlement:
		return "比赛已结束，复牌倒计时中"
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

func offsetFromMidnight(now time.Time) time.Duration {
	local := now.In(clock.Shanghai)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, clock.Shanghai)
	return local.Sub(midnight)
}

func countdownSec(now time.Time, resume types.TS) int {
	if resume == 0 {
		return 0
	}
	sec := math.Ceil(float64(int64(resume)-now.UnixMilli()) / 1000.0)
	if sec < 0 {
		return 0
	}
	return int(sec)
}
