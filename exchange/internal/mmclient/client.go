// Package mmclient is the only door the market maker is given (doc 5.4).
// Every order is forced onto mm_<symbol>. The maker cannot see matches,
// settlement or any other account.
package mmclient

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"esm/exchange/internal/clock"
	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

// Client implements ports.MMClient.
type Client struct {
	trading  ports.Trading
	market   ports.MarketState
	led      ports.Ledger
	db       *sql.DB
	clk      ports.Clock
	perReq   types.Qty
	dailyPct int64
}

func New(trading ports.Trading, market ports.MarketState, led ports.Ledger, db *sql.DB, clk ports.Clock, perReq types.Qty, dailyPct int64) *Client {
	if perReq <= 0 {
		perReq = 300
	}
	if dailyPct <= 0 {
		dailyPct = 10
	}
	return &Client{trading: trading, market: market, led: led, db: db, clk: clk, perReq: perReq, dailyPct: dailyPct}
}

func mmID(symbol types.SymbolCode) types.AccountID {
	return types.AccountID(types.AccountMMPrefix + string(symbol))
}

func reserveID(symbol types.SymbolCode) types.AccountID {
	return types.AccountID(types.AccountReservePrefix + string(symbol))
}

func (c *Client) PlaceOrder(ctx context.Context, req types.NewOrderRequest) (types.Order, error) {
	req.AccountID = mmID(req.Symbol)
	return c.trading.PlaceOrder(ctx, req)
}

func (c *Client) CancelOrder(ctx context.Context, _ types.AccountID, id types.OrderID) (types.Order, error) {
	account, err := c.accountOfOrder(ctx, id)
	if err != nil {
		return types.Order{}, err
	}
	return c.trading.CancelOrder(ctx, account, id)
}

func (c *Client) CancelAll(ctx context.Context, _ types.AccountID, symbol types.SymbolCode) (int, error) {
	if symbol == "" {
		return 0, fmt.Errorf("%w: 需要标的代码", ports.ErrUnprocessable)
	}
	return c.trading.CancelAll(ctx, mmID(symbol), symbol)
}

func (c *Client) GetOrder(ctx context.Context, _ types.AccountID, id types.OrderID) (types.Order, error) {
	account, err := c.accountOfOrder(ctx, id)
	if err != nil {
		return types.Order{}, err
	}
	return c.trading.GetOrder(ctx, account, id)
}

func (c *Client) OpenOrders(ctx context.Context, _ types.AccountID, symbol types.SymbolCode) ([]types.Order, error) {
	if symbol == "" {
		return nil, fmt.Errorf("%w: 需要标的代码", ports.ErrUnprocessable)
	}
	return c.trading.OpenOrders(ctx, mmID(symbol), symbol)
}

func (c *Client) Stocks() []types.Stock { return c.market.Stocks() }

func (c *Client) Stock(symbol types.SymbolCode) (types.Stock, bool) {
	return c.market.Stock(symbol)
}

func (c *Client) State(symbol types.SymbolCode) (types.SymbolState, bool) {
	return c.market.State(symbol)
}

func (c *Client) Depth(symbol types.SymbolCode, levels int) (types.DepthSnapshot, bool) {
	return c.market.Depth(symbol, levels)
}

func (c *Client) Inventory(ctx context.Context, symbol types.SymbolCode) (types.Position, error) {
	return c.led.Position(ctx, mmID(symbol), symbol)
}

// RequestReserveTopUp moves shares from the strategic reserve to the maker
// at the current RP. One request is capped (default 300) and the day is
// capped at dailyPct percent of the float (default 10, which is 600 shares
// when the float is 6,000).
func (c *Client) RequestReserveTopUp(ctx context.Context, symbol types.SymbolCode) (types.Qty, error) {
	stock, ok := c.market.Stock(symbol)
	if !ok {
		return 0, ports.ErrNotFound
	}
	if stock.FloatShares <= 0 {
		return 0, fmt.Errorf("%w: 流通股为 0", ports.ErrUnprocessable)
	}
	state, ok := c.market.State(symbol)
	if !ok || state.RP <= 0 {
		return 0, fmt.Errorf("%w: 还没有参考价", ports.ErrUnprocessable)
	}
	pos, err := c.led.Position(ctx, reserveID(symbol), symbol)
	if err != nil {
		return 0, err
	}
	avail := pos.Qty - pos.Frozen
	if avail <= 0 {
		return 0, fmt.Errorf("%w: 战略储备已用完", ports.ErrUnprocessable)
	}
	day := clock.TradingDay(c.clk.Now())
	start, err := dayStart(day)
	if err != nil {
		return 0, err
	}
	var got int64
	err = c.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(amount),0) FROM ledger_entries
		WHERE account_id = ? AND asset = ? AND ref_type = 'reserve_transfer' AND amount > 0 AND ts_ms >= ?`,
		string(mmID(symbol)), string(symbol), start).Scan(&got)
	if err != nil {
		return 0, err
	}
	capQty := int64(stock.FloatShares) * c.dailyPct / 100
	room := capQty - got
	if room <= 0 {
		return 0, fmt.Errorf("%w: 今日补充已达上限", ports.ErrUnprocessable)
	}
	qty := c.perReq
	if types.Qty(room) < qty {
		qty = types.Qty(room)
	}
	if avail < qty {
		qty = avail
	}
	if qty <= 0 {
		return 0, fmt.Errorf("%w: 战略储备已用完", ports.ErrUnprocessable)
	}
	if err := c.led.Transfer(ctx, reserveID(symbol), mmID(symbol), symbol, qty, state.RP, "reserve_transfer", day); err != nil {
		return 0, err
	}
	return qty, nil
}

func (c *Client) accountOfOrder(ctx context.Context, id types.OrderID) (types.AccountID, error) {
	var sym string
	err := c.db.QueryRowContext(ctx, `SELECT symbol FROM orders WHERE id = ?`, int64(id)).Scan(&sym)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ports.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return mmID(types.SymbolCode(sym)), nil
}

func dayStart(day string) (int64, error) {
	t, err := time.ParseInLocation("2006-01-02", day, clock.Shanghai)
	if err != nil {
		return 0, err
	}
	return t.UnixMilli(), nil
}

var _ ports.MMClient = (*Client)(nil)
