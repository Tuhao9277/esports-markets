package session

import (
	"context"
	"math"

	"esm/exchange/internal/config"
	"esm/exchange/pkg/types"
)

// DefaultResumePolicy turns a match outcome into a percent move applied to the
// prior reference price. Live feeds may stub stats; missing fields are ignored.
func DefaultResumePolicy(prev types.Cents, b float64, match types.Match, symbol types.SymbolCode, pol config.ResumeReprice) (types.Cents, float64, float64) {
	pct := 0.0
	stat, _ := playerStat(match, symbol)
	won := teamWon(match, symbol, stat)
	if won != nil {
		if *won {
			pct += pol.WinPct
		} else {
			pct += pol.LossPct
		}
	}
	kda := stat.KDA
	if kda <= 0 && (stat.Kills > 0 || stat.Deaths > 0 || stat.Assists > 0) {
		d := stat.Deaths
		if d < 1 {
			d = 1
		}
		kda = float64(stat.Kills+stat.Assists) / float64(d)
	}
	if kda > 0 {
		if pol.HighKDA > 0 && kda >= pol.HighKDA {
			pct += pol.HighKDAPct
		} else if pol.LowKDA > 0 && kda <= pol.LowKDA {
			pct += pol.LowKDAPct
		}
	}
	factor := 1 + pct/100
	if factor <= 0 {
		factor = 0.01
	}
	rp := types.Cents(math.Round(float64(prev) * factor))
	if rp < 1 {
		rp = 1
	}
	newB := b * factor
	if newB <= 0 {
		newB = b
	}
	return rp, newB, pct
}

func playerStat(match types.Match, symbol types.SymbolCode) (types.MatchPlayerStat, bool) {
	for _, p := range match.Players {
		if p.Symbol == symbol {
			return p, true
		}
	}
	return types.MatchPlayerStat{Symbol: symbol}, false
}

func teamWon(match types.Match, symbol types.SymbolCode, stat types.MatchPlayerStat) *bool {
	if stat.Won != nil {
		return stat.Won
	}
	if match.Winner == "" {
		return nil
	}
	team := stat.Team
	if team == "" {
		// Infer team from symbol membership is not available here; treat Winner
		// alone as insufficient without a player team tag.
		return nil
	}
	won := team == match.Winner
	return &won
}

// publishResumeRepriceLocked publishes a resume_reprice RP for one symbol.
// Caller must hold m.mu.
func (m *Manager) publishResumeRepriceLocked(ctx context.Context, match types.Match, symbol types.SymbolCode) error {
	prev, ok := m.latestAny(symbol)
	if !ok || prev.RP <= 0 {
		return nil
	}
	day := m.tradingDay(m.clock.Now())
	// Skip if we already published a resume_reprice for this match.
	for _, rp := range m.rps {
		if rp.Symbol == symbol && rp.Source.Kind == "resume_reprice" && rp.Source.MatchID == match.ID {
			return nil
		}
	}
	rpCents, b, _ := DefaultResumePolicy(prev.RP, prev.B, match, symbol, m.cfg.ResumeReprice)
	ver := 1
	for _, have := range m.rps {
		if have.Symbol == symbol && have.TradingDay == day && have.Session == types.SessionMain && have.Source.Version >= ver {
			ver = have.Source.Version + 1
		}
	}
	rp := types.ReferencePrice{
		Symbol:      symbol,
		TradingDay:  day,
		Session:     types.SessionMain,
		B:           b,
		RP:          rpCents,
		Source:      types.RPSource{Kind: "resume_reprice", MatchID: match.ID, Version: ver},
		PublishedAt: m.now(),
	}
	return m.storeAndApplyRP(ctx, []types.ReferencePrice{rp})
}

// maybeRepriceOnFinishLocked runs when a match flips to finished.
func (m *Manager) maybeRepriceOnFinishLocked(ctx context.Context, prev, next types.Match) error {
	if next.Status != "finished" {
		return nil
	}
	if prev.Status == "finished" && prev.ID == next.ID {
		// Already finished; still allow late-arriving player stats to reprice once.
		if len(prev.Players) > 0 || len(next.Players) == 0 {
			return nil
		}
	}
	for _, sym := range next.Symbols {
		if _, ok := m.stocks[sym]; !ok {
			continue
		}
		if err := m.publishResumeRepriceLocked(ctx, next, sym); err != nil {
			return err
		}
	}
	return nil
}
