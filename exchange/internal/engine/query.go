package engine

import (
	"context"
	"database/sql"
	"sort"

	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

func (e *Exchange) GetOrder(ctx context.Context, account types.AccountID, id types.OrderID) (types.Order, error) {
	o, err := orderByID(ctx, e.db, id)
	if err != nil {
		return types.Order{}, err
	}
	if o.AccountID != account {
		return types.Order{}, ports.ErrNotFound
	}
	return o, nil
}

func (e *Exchange) OpenOrders(ctx context.Context, account types.AccountID, symbol types.SymbolCode) ([]types.Order, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []types.Order
	for _, b := range e.books {
		if symbol != "" && b.stock.Code != symbol {
			continue
		}
		for _, o := range b.live {
			if o.AccountID == account {
				out = append(out, *o)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

func (e *Exchange) Orders(ctx context.Context, account types.AccountID, symbol types.SymbolCode, openOnly bool, limit int) ([]types.Order, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	q := orderSelect + ` WHERE account_id = ?`
	args := []any{string(account)}
	if symbol != "" {
		q += ` AND symbol = ?`
		args = append(args, string(symbol))
	}
	if openOnly {
		q += ` AND status IN ('new','partially_filled')`
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := e.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectOrders(rows)
}

func collectOrders(rows *sql.Rows) ([]types.Order, error) {
	var out []types.Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (e *Exchange) Fills(ctx context.Context, account types.AccountID, symbol types.SymbolCode, limit int) ([]types.Fill, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	q := `SELECT id, symbol, price_cents, qty, taker_side, kind, buy_order_id, sell_order_id, buy_account_id, sell_account_id, buy_fee_cents, sell_fee_cents, ts_ms
		FROM trades WHERE (buy_account_id = ? OR sell_account_id = ?)`
	args := []any{string(account), string(account)}
	if symbol != "" {
		q += ` AND symbol = ?`
		args = append(args, string(symbol))
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := e.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []types.Fill
	for rows.Next() {
		var id, price, qty, buyID, sellID, buyFee, sellFee, ts int64
		var sym, taker, kind, buyAcct, sellAcct string
		if err := rows.Scan(&id, &sym, &price, &qty, &taker, &kind, &buyID, &sellID, &buyAcct, &sellAcct, &buyFee, &sellFee, &ts); err != nil {
			return nil, err
		}
		f := types.Fill{TradeID: types.TradeID(id), Symbol: types.SymbolCode(sym), Price: types.Cents(price), Qty: types.Qty(qty), TS: types.TS(ts)}
		if buyAcct == string(account) {
			f.Side, f.OrderID, f.Fee = types.Buy, types.OrderID(buyID), types.Cents(buyFee)
		} else {
			f.Side, f.OrderID, f.Fee = types.Sell, types.OrderID(sellID), types.Cents(sellFee)
		}
		switch {
		case kind == string(types.TradeAuction):
			f.Liquidity = "auction"
		case string(f.Side) == taker:
			f.Liquidity = "taker"
		default:
			f.Liquidity = "maker"
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (e *Exchange) Preview(ctx context.Context, req types.NewOrderRequest) (types.OrderPreview, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out types.OrderPreview
	b := e.books[req.Symbol]
	if b == nil {
		out.WouldReject = types.RejectUnknownSymbol
		out.RejectDetail = "没有这个标的"
		return out, nil
	}
	acct, err := e.led.Account(ctx, req.AccountID)
	if err != nil {
		out.WouldReject = types.RejectRestricted
		out.RejectDetail = "账户不存在"
		return out, nil
	}
	pos, err := e.led.Position(ctx, req.AccountID, req.Symbol)
	if err != nil {
		return out, err
	}
	price := req.Price
	if req.Type == types.Market {
		px, ok := b.protectionPrice(req.Side, e.opt.MarketOrderLevels)
		if !ok {
			out.WouldReject = types.RejectNoLiquidity
			out.RejectDetail = "对手盘为空，市价单无法成交"
			return out, nil
		}
		price = px
	}
	probe := req
	probe.Price = price
	code, detail := e.risk.PreTrade(ctx, ports.RiskInput{
		Req: probe, Stock: b.stock, State: b.state, Account: acct, Position: pos, OpenBuyQty: b.openBuyQty(req.AccountID),
	})
	if code != types.RejectNone {
		out.WouldReject, out.RejectDetail = code, detail
		return out, nil
	}
	order := types.Order{AccountID: req.AccountID, Side: req.Side, Price: price, Qty: req.Qty}
	if b.state.Phase == types.PhaseAuction && b.crossesOwn(order) || b.state.Phase != types.PhaseAuction && b.wouldSelfTrade(order) {
		out.WouldReject = types.RejectSelfTrade
		out.RejectDetail = "不能与自己的挂单成交"
		return out, nil
	}
	var cost int64
	left := req.Qty
	var best types.Cents
	seen := map[types.Cents]bool{}
	for _, o := range b.side(req.Side.Opposite()) {
		if req.Side == types.Buy && price < o.Price {
			break
		}
		if req.Side == types.Sell && price > o.Price {
			break
		}
		if best == 0 {
			best = o.Price
		}
		take := o.Remaining()
		if left < take {
			take = left
		}
		if !seen[o.Price] {
			seen[o.Price] = true
			out.LevelsConsumed++
			if req.Type == types.Market && out.LevelsConsumed > e.opt.MarketOrderLevels {
				break
			}
		}
		cost += int64(o.Price) * int64(take)
		out.EstFillQty += take
		left -= take
		if left == 0 {
			break
		}
	}
	if out.EstFillQty > 0 {
		out.EstAvgPrice = types.Cents((cost + int64(out.EstFillQty)/2) / int64(out.EstFillQty))
		out.EstFee = e.led.OrderFee(types.Cents(cost))
		if best > 0 {
			diff := int64(out.EstAvgPrice - best)
			if diff < 0 {
				diff = -diff
			}
			out.EstSlippagePct = float64(diff) / float64(best) * 100
		}
	}
	return out, nil
}

func (e *Exchange) Stocks() []types.Stock {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]types.Stock, 0, len(e.books))
	for _, b := range e.books {
		out = append(out, b.stock)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out
}

func (e *Exchange) Stock(symbol types.SymbolCode) (types.Stock, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	b := e.books[symbol]
	if b == nil {
		return types.Stock{}, false
	}
	return b.stock, true
}

func (e *Exchange) State(symbol types.SymbolCode) (types.SymbolState, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	b := e.books[symbol]
	if b == nil {
		return types.SymbolState{}, false
	}
	s := b.state
	s.Last = b.lastPrice
	return s, true
}

func (e *Exchange) Depth(symbol types.SymbolCode, levels int) (types.DepthSnapshot, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	b := e.books[symbol]
	if b == nil {
		return types.DepthSnapshot{}, false
	}
	if levels <= 0 || levels > 10 {
		levels = 10
	}
	d := b.depth(levels)
	d.TS = e.now()
	d.Seq = b.seq
	return d, true
}

func (e *Exchange) Ticker(symbol types.SymbolCode) (types.Ticker, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	b := e.books[symbol]
	if b == nil {
		return types.Ticker{}, false
	}
	d := b.depth(1)
	t := types.Ticker{
		Symbol: symbol, Last: b.lastPrice, PrevClose: b.state.PrevClose,
		Open: b.open, High: b.high, Low: b.low, Volume: b.volume, Turnover: b.turnover,
		TradeCount: b.tradeCount, TS: e.now(),
	}
	if len(d.Bids) > 0 {
		t.BestBid = d.Bids[0].Price
	}
	if len(d.Asks) > 0 {
		t.BestAsk = d.Asks[0].Price
	}
	if b.state.RP > 0 && b.lastPrice > 0 {
		t.ChangePct = float64(b.lastPrice-b.state.RP) / float64(b.state.RP) * 100
	}
	if b.stock.FloatShares > 0 {
		t.TurnoverRate = float64(b.volume) / float64(b.stock.FloatShares)
	}
	return t, true
}

var (
	_ ports.Trading         = (*Exchange)(nil)
	_ ports.MarketState     = (*Exchange)(nil)
	_ ports.Scheduler       = (*Exchange)(nil)
	_ ports.AccountActivity = (*Exchange)(nil)
	_ ports.LiveTicker      = (*Exchange)(nil)
)
