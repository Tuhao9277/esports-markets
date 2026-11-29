package engine

import (
	"context"
	"database/sql"
	"log"
	"time"

	"esm/exchange/internal/store"
	"esm/exchange/pkg/types"
)

// reconcile moves the book to where the schedule and the breakers say it
// should be. Breakers outrank a tradable schedule; a halt or a close coming
// from the schedule outranks a breaker.
func (e *Exchange) reconcile(ctx context.Context, b *book, next types.SymbolState) []types.Event {
	if next.Symbol == "" {
		return nil
	}
	b.sched = next
	if e.reconciling {
		return nil
	}
	e.reconciling = true
	defer func() { e.reconciling = false }()

	var evs []types.Event
	changed := false
	for i := 0; i < 6; i++ {
		want := e.effective(b, e.clock.Now())
		if sameState(b.state, want) {
			if changed {
				evs = append(evs, e.quote(b)...)
			}
			return evs
		}
		changed = true
		evs = append(evs, e.transition(ctx, b, want)...)
	}
	log.Printf("engine: %s did not converge; halting the symbol", b.stock.Code)
	want := b.sched
	want.Phase = types.PhaseHalted
	want.HaltReason = types.HaltSystem
	want.HaltDetail = "盘段状态没有收敛，已停牌"
	want.AuctionKind = ""
	evs = append(evs, e.transition(ctx, b, want)...)
	evs = append(evs, e.quote(b)...)
	return evs
}

func (e *Exchange) effective(b *book, now time.Time) types.SymbolState {
	want := b.sched
	sameSession := want.TradingDay == b.tripDay && want.Session == b.tripSession && b.tripDay != ""
	if !sameSession {
		return want
	}
	if b.sessionHalt {
		return haltOf(want, types.HaltBreaker20, "本盘段成交触及 ±20%，不再交易", time.Time{})
	}
	if !b.halt12Until.IsZero() && now.Before(b.halt12Until) {
		return haltOf(want, types.HaltBreaker12, "成交触及 ±12%，停牌 5 分钟", b.halt12Until)
	}
	if !b.halt12Until.IsZero() && !now.Before(b.halt12Until) {
		// 复牌后重新计算冷静期起点 (doc 4.2).
		b.halt12Until = time.Time{}
		b.trip7 = false
	}
	if !b.coolingUntil.IsZero() && now.Before(b.coolingUntil) && want.Phase != types.PhaseHalted && want.Phase != types.PhaseClosed {
		s := want
		s.Phase = types.PhaseAuction
		s.AuctionKind = types.AuctionCooling
		s.HaltReason = ""
		s.HaltDetail = "成交触及 ±7%，进入 1 分钟集合竞价"
		s.PhaseEndsAt = types.TS(b.coolingUntil.UnixMilli())
		return s
	}
	if !b.coolingUntil.IsZero() && !now.Before(b.coolingUntil) {
		b.coolingUntil = time.Time{}
	}
	return want
}

func haltOf(base types.SymbolState, reason types.HaltReason, detail string, until time.Time) types.SymbolState {
	s := base
	s.Phase = types.PhaseHalted
	s.AuctionKind = ""
	s.HaltReason = reason
	s.HaltDetail = detail
	s.PhaseEndsAt = 0
	if !until.IsZero() {
		s.PhaseEndsAt = types.TS(until.UnixMilli())
		s.ResumeAt = s.PhaseEndsAt
	}
	return s
}

func sameState(a, c types.SymbolState) bool {
	return a.Phase == c.Phase && a.AuctionKind == c.AuctionKind && a.HaltReason == c.HaltReason &&
		a.HaltDetail == c.HaltDetail && a.TradingDay == c.TradingDay && a.Session == c.Session &&
		a.RP == c.RP && a.LimitUp == c.LimitUp && a.LimitDown == c.LimitDown && a.B == c.B &&
		a.PhaseEndsAt == c.PhaseEndsAt && a.MatchID == c.MatchID && a.LowInfo == c.LowInfo &&
		a.ResumeAt == c.ResumeAt && a.PrevClose == c.PrevClose
}

func sessionKey(s types.SymbolState) string { return s.TradingDay + "/" + string(s.Session) }

func (e *Exchange) transition(ctx context.Context, b *book, want types.SymbolState) []types.Event {
	prev := b.state
	now := e.clock.Now()
	var evs []types.Event

	naturalEnd := prev.Phase == types.PhaseAuction && prev.PhaseEndsAt > 0 && e.now() >= prev.PhaseEndsAt
	leaveAuction := prev.Phase == types.PhaseAuction && want.Phase != types.PhaseAuction
	if leaveAuction && (want.Phase != types.PhaseHalted || naturalEnd) {
		got, err := e.uncross(ctx, b)
		evs = append(evs, got...)
		if err != nil {
			log.Printf("engine: uncross %s: %v", b.stock.Code, err)
		}
	}

	if shouldClose(prev, want, e.now()) {
		if price, err := e.recordClose(ctx, b, prev); err != nil {
			log.Printf("engine: close %s: %v", b.stock.Code, err)
		} else if price > 0 {
			want.PrevClose = price
		}
	}

	keyChanged := prev.TradingDay != "" && sessionKey(prev) != sessionKey(want)
	if keyChanged {
		b.sessionHalt = false
		b.trip7, b.trip12 = false, false
		b.halt12Until, b.coolingUntil = time.Time{}, time.Time{}
		b.tripDay, b.tripSession = "", ""
		b.relist = nil
	}

	switch {
	case want.Phase == types.PhaseHalted && !(prev.Phase == types.PhaseHalted && prev.HaltReason == want.HaltReason):
		got, err := e.void(ctx, b, b.sorted(nil), types.CancelByHalt, true)
		if err != nil {
			log.Printf("engine: void %s for halt: %v", b.stock.Code, err)
		}
		evs = append(evs, got...)
		b.resetKernel()
	case want.Phase == types.PhaseClosed || keyChanged:
		b.relist = nil
		got, err := e.void(ctx, b, b.sorted(nil), types.CancelSessionEnd, false)
		if err != nil {
			log.Printf("engine: void %s at session end: %v", b.stock.Code, err)
		}
		evs = append(evs, got...)
		b.resetKernel()
	}

	if keyChanged {
		b.open, b.high, b.low, b.lastPrice = 0, 0, 0, 0
		b.volume, b.turnover, b.tradeCount, b.hadTrades = 0, 0, 0, false
	}
	want.Last = b.lastPrice
	want.TS = e.now()
	b.state = want
	e.syncHaltRow(ctx, b, prev)

	if b.breakerPending(now) {
		return evs
	}
	if want.Phase == types.PhaseAuction && prev.Phase != types.PhaseAuction {
		b.resetKernel()
	}
	if (want.Phase == types.PhaseContinuous || want.Phase == types.PhaseBreak) && prev.Phase != types.PhaseContinuous && prev.Phase != types.PhaseBreak {
		if err := b.loadKernel(); err != nil {
			log.Printf("engine: load %s: %v", b.stock.Code, err)
		}
	}
	if prev.Phase == types.PhaseHalted && (want.Phase == types.PhaseAuction || want.Phase == types.PhaseContinuous) {
		evs = append(evs, e.resubmit(ctx, b)...)
	}
	if want.Phase == types.PhaseAuction || want.Phase == types.PhaseContinuous {
		evs = append(evs, e.issuerOffer(ctx, b)...)
	}
	return evs
}

func shouldClose(prev, next types.SymbolState, now types.TS) bool {
	if prev.TradingDay == "" || prev.Session == "" {
		return false
	}
	if prev.TradingDay != next.TradingDay || prev.Session != next.Session {
		return true
	}
	if prev.AuctionKind == types.AuctionClose && next.Phase == types.PhaseHalted && prev.PhaseEndsAt > 0 && now >= prev.PhaseEndsAt {
		return true
	}
	if next.Phase == types.PhaseClosed && prev.Phase != types.PhaseClosed {
		return true
	}
	return false
}

func (e *Exchange) recordClose(ctx context.Context, b *book, prev types.SymbolState) (types.Cents, error) {
	price := b.lastPrice
	had := 0
	if price == 0 {
		price = prev.RP
	} else {
		had = 1
	}
	if price == 0 {
		return 0, nil
	}
	_, err := e.db.ExecContext(ctx, `INSERT INTO session_closes(symbol, trading_day, session, close_cents, had_trades, closed_ms)
		VALUES(?,?,?,?,?,?) ON CONFLICT(symbol, trading_day, session) DO NOTHING`,
		string(b.stock.Code), prev.TradingDay, string(prev.Session), int64(price), had, int64(e.now()))
	return price, err
}

func (e *Exchange) syncHaltRow(ctx context.Context, b *book, prev types.SymbolState) {
	if b.state.Phase == types.PhaseHalted {
		if prev.Phase == types.PhaseHalted && prev.HaltReason == b.state.HaltReason {
			return
		}
		var id int64
		err := e.db.QueryRowContext(ctx, `SELECT id FROM halt_events WHERE end_ms = 0 AND (symbol = ? OR scope = 'market') ORDER BY id DESC LIMIT 1`, string(b.stock.Code)).Scan(&id)
		if err == sql.ErrNoRows {
			res, err := e.db.ExecContext(ctx, `INSERT INTO halt_events(scope, symbol, match_id, reason, detail, start_ms) VALUES('symbol', ?, ?, ?, ?, ?)`,
				string(b.stock.Code), b.state.MatchID, string(b.state.HaltReason), b.state.HaltDetail, int64(e.now()))
			if err != nil {
				log.Printf("engine: halt row %s: %v", b.stock.Code, err)
				return
			}
			id, _ = res.LastInsertId()
		}
		b.haltRow = id
		return
	}
	if b.haltRow != 0 {
		if _, err := e.db.ExecContext(ctx, `UPDATE halt_events SET end_ms = ? WHERE id = ? AND end_ms = 0`, int64(e.now()), b.haltRow); err != nil {
			log.Printf("engine: end halt %d: %v", b.haltRow, err)
		}
		b.haltRow = 0
	}
}

// uncross prints one price for the whole queue (doc 4.1 最大成交量).
func (e *Exchange) uncross(ctx context.Context, b *book) ([]types.Event, error) {
	buys, sells := b.side(types.Buy), b.side(types.Sell)
	price, vol := auctionPrice(buys, sells, b.state.RP)
	if vol == 0 {
		return nil, nil
	}
	eligible := func(side types.Side) []*types.Order {
		return b.sorted(func(o *types.Order) bool {
			if o.Side != side || o.Remaining() <= 0 {
				return false
			}
			if side == types.Buy {
				return o.Price >= price
			}
			return o.Price <= price
		})
	}
	bid, ask := eligible(types.Buy), eligible(types.Sell)
	type pair struct {
		buy, sell *types.Order
		qty       types.Qty
	}
	var pairs []pair
	used := map[types.OrderID]types.Qty{}
	rem := func(o *types.Order) types.Qty { return o.Remaining() - used[o.ID] }
	var drop []*types.Order
	i, j := 0, 0
	left := vol
	for left > 0 && i < len(bid) && j < len(ask) {
		for i < len(bid) && rem(bid[i]) == 0 {
			i++
		}
		for j < len(ask) && rem(ask[j]) == 0 {
			j++
		}
		if i >= len(bid) || j >= len(ask) {
			break
		}
		if bid[i].AccountID == ask[j].AccountID {
			newer := bid[i]
			if ask[j].ID > bid[i].ID {
				newer = ask[j]
			}
			drop = append(drop, newer)
			used[newer.ID] = newer.Remaining()
			continue
		}
		q := rem(bid[i])
		if r := rem(ask[j]); r < q {
			q = r
		}
		if left < q {
			q = left
		}
		pairs = append(pairs, pair{bid[i], ask[j], q})
		used[bid[i].ID] += q
		used[ask[j].ID] += q
		left -= q
	}
	var evs []types.Event
	if len(drop) > 0 {
		got, err := e.void(ctx, b, drop, types.CancelByRisk, false)
		if err != nil {
			return evs, err
		}
		evs = append(evs, got...)
	}
	if len(pairs) == 0 {
		return evs, nil
	}
	ts := e.now()
	snap := e.snapshot(b)
	var printed []types.Trade
	err := store.Tx(ctx, e.db, func(tx *sql.Tx) error {
		for _, p := range pairs {
			e.fillOrder(p.buy, price, p.qty, ts)
			e.fillOrder(p.sell, price, p.qty, ts)
			tr := e.trade(b, p.buy, p.sell, price, p.qty, types.TradeAuction, types.Buy, ts)
			bf, sf, err := e.led.ApplyTradeTx(tx, tr, *p.buy, *p.sell)
			if err != nil {
				return err
			}
			if err := insertTrade(tx, tr, bf, sf); err != nil {
				return err
			}
			if err := updateOrder(tx, *p.buy); err != nil {
				return err
			}
			if err := updateOrder(tx, *p.sell); err != nil {
				return err
			}
			e.noteTrade(b, price, p.qty)
			printed = append(printed, tr)
		}
		return nil
	})
	if err != nil {
		e.restore(b, snap)
		return evs, err
	}
	for i, p := range pairs {
		evs = append(evs, b.event(ts, types.EventTrade, printed[i]), b.event(ts, types.EventOrder, *p.buy), b.event(ts, types.EventOrder, *p.sell))
	}
	for _, p := range pairs {
		if p.buy.Remaining() == 0 {
			delete(b.live, p.buy.ID)
		}
		if p.sell.Remaining() == 0 {
			delete(b.live, p.sell.ID)
		}
	}
	return evs, nil
}

func (e *Exchange) resubmit(ctx context.Context, b *book) []types.Event {
	pending := b.relist
	b.relist = nil
	var evs []types.Event
	for _, o := range pending {
		if o.Price < b.state.LimitDown || o.Price > b.state.LimitUp {
			evs = append(evs, e.abandon(ctx, b, o)...)
			continue
		}
		_, got, err := e.place(ctx, types.NewOrderRequest{
			ClOrdID: "relist-" + itoa(uint64(o.ID)), AccountID: o.AccountID, Symbol: o.Symbol,
			Side: o.Side, Type: types.Limit, Price: o.Price, Qty: o.Qty, AutoRelist: true,
		})
		if err != nil {
			log.Printf("engine: relist %s: %v", o.ClOrdID, err)
		}
		evs = append(evs, got...)
	}
	return evs
}

func (e *Exchange) abandon(ctx context.Context, b *book, o types.Order) []types.Event {
	now := e.now()
	o.ClOrdID = "band-" + itoa(uint64(o.ID))
	o.ID = e.nextOrder()
	o.Status = types.OrderCanceled
	o.CancelReason = types.CancelBandChanged
	o.Filled, o.FilledAmount, o.Fee = 0, 0, 0
	o.TradingDay, o.Session = b.state.TradingDay, b.state.Session
	o.CreatedAt, o.UpdatedAt = now, now
	if err := store.Tx(ctx, e.db, func(tx *sql.Tx) error { return insertOrder(tx, o) }); err != nil {
		log.Printf("engine: band notice: %v", err)
		return nil
	}
	return []types.Event{b.event(now, types.EventOrder, o)}
}

func (e *Exchange) issuerOffer(ctx context.Context, b *book) []types.Event {
	if b.state.RP <= 0 {
		return nil
	}
	id := types.AccountID(types.AccountIssuerPrefix + string(b.stock.Code))
	for _, o := range b.live {
		if o.AccountID == id && o.Side == types.Sell {
			return nil
		}
	}
	pos, err := e.led.Position(ctx, id, b.stock.Code)
	if err != nil || pos.Qty-pos.Frozen <= 0 {
		return nil
	}
	_, evs, err := e.place(ctx, types.NewOrderRequest{
		ClOrdID: nextOfferID(e), AccountID: id, Symbol: b.stock.Code,
		Side: types.Sell, Type: types.Limit, Price: b.state.RP, Qty: pos.Qty - pos.Frozen,
	})
	if err != nil {
		log.Printf("engine: issuer offer %s: %v", b.stock.Code, err)
	}
	return evs
}

func nextOfferID(e *Exchange) string {
	e.orderSeq++
	return "offer-" + itoa(e.orderSeq)
}

func itoa(n uint64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func (b *book) breakerPending(now time.Time) bool {
	if b.sessionHalt {
		return true
	}
	if !b.halt12Until.IsZero() && now.Before(b.halt12Until) {
		return true
	}
	if !b.coolingUntil.IsZero() && now.Before(b.coolingUntil) {
		return true
	}
	return false
}

func (e *Exchange) wouldTrip(b *book, price types.Cents) bool {
	pct, ok := movePct(b.state.RP, price)
	if !ok || b.sessionHalt {
		return false
	}
	if pct >= e.opt.SessionPct {
		return true
	}
	if pct >= e.opt.HaltPct && !b.trip12 {
		return true
	}
	if pct >= e.opt.CoolingPct && !b.trip7 && b.halt12Until.IsZero() {
		return true
	}
	return false
}

func (e *Exchange) notePrint(b *book, price types.Cents) {
	pct, ok := movePct(b.state.RP, price)
	if !ok {
		return
	}
	now := e.clock.Now()
	b.tripDay, b.tripSession = b.state.TradingDay, b.state.Session
	switch {
	case pct >= e.opt.SessionPct:
		b.sessionHalt = true
		b.coolingUntil = time.Time{}
		b.halt12Until = time.Time{}
	case pct >= e.opt.HaltPct && !b.trip12 && !b.sessionHalt:
		b.trip12 = true
		b.halt12Until = now.Add(e.opt.HaltFor)
		b.coolingUntil = time.Time{}
		b.trip7 = false
	case pct >= e.opt.CoolingPct && !b.trip7 && b.halt12Until.IsZero() && !b.sessionHalt:
		b.trip7 = true
		b.coolingUntil = now.Add(e.opt.CoolingFor)
	}
	if pct < e.opt.CoolingPct {
		b.trip7 = false
	}
	if pct < e.opt.HaltPct {
		b.trip12 = false
	}
}

func movePct(rp, price types.Cents) (int64, bool) {
	if rp <= 0 || price <= 0 {
		return 0, false
	}
	diff := int64(price - rp)
	if diff < 0 {
		diff = -diff
	}
	return diff * 100 / int64(rp), true
}
