package engine

import (
	"context"
	"database/sql"
	"errors"

	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

type scanner interface {
	Scan(dest ...any) error
}

func insertOrder(tx *sql.Tx, o types.Order) error {
	auto := 0
	if o.AutoRelist {
		auto = 1
	}
	_, err := tx.Exec(`INSERT INTO orders(id, cl_ord_id, account_id, symbol, side, type, price_cents, qty, filled, filled_cents, fee_cents, status, reject_code, reject_detail, cancel_reason, auto_relist, trading_day, session, created_ms, updated_ms)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		int64(o.ID), o.ClOrdID, string(o.AccountID), string(o.Symbol), string(o.Side), string(o.Type),
		int64(o.Price), int64(o.Qty), int64(o.Filled), int64(o.FilledAmount), int64(o.Fee),
		string(o.Status), string(o.RejectCode), o.RejectDetail, string(o.CancelReason), auto,
		o.TradingDay, string(o.Session), int64(o.CreatedAt), int64(o.UpdatedAt))
	return err
}

func updateOrder(tx *sql.Tx, o types.Order) error {
	_, err := tx.Exec(`UPDATE orders SET filled=?, filled_cents=?, fee_cents=?, status=?, reject_code=?, reject_detail=?, cancel_reason=?, price_cents=?, updated_ms=? WHERE id=?`,
		int64(o.Filled), int64(o.FilledAmount), int64(o.Fee), string(o.Status), string(o.RejectCode), o.RejectDetail,
		string(o.CancelReason), int64(o.Price), int64(o.UpdatedAt), int64(o.ID))
	return err
}

func insertTrade(tx *sql.Tx, t types.Trade, buyFee, sellFee types.Cents) error {
	_, err := tx.Exec(`INSERT INTO trades(id, symbol, price_cents, qty, taker_side, kind, trading_day, session, buy_order_id, sell_order_id, buy_account_id, sell_account_id, buy_fee_cents, sell_fee_cents, ts_ms)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		int64(t.ID), string(t.Symbol), int64(t.Price), int64(t.Qty), string(t.TakerSide), string(t.Kind),
		t.TradingDay, string(t.Session), int64(t.BuyOrderID), int64(t.SellOrderID),
		string(t.BuyAccountID), string(t.SellAccountID), int64(buyFee), int64(sellFee), int64(t.TS))
	return err
}

func scanOrder(s scanner) (types.Order, error) {
	var o types.Order
	var id, price, qty, filled, amount, fee, created, updated int64
	var auto int
	err := s.Scan(&id, &o.ClOrdID, &o.AccountID, &o.Symbol, &o.Side, &o.Type, &price, &qty, &filled, &amount, &fee,
		&o.Status, &o.RejectCode, &o.RejectDetail, &o.CancelReason, &auto, &o.TradingDay, &o.Session, &created, &updated)
	if err != nil {
		return types.Order{}, err
	}
	o.ID = types.OrderID(id)
	o.Price, o.Qty, o.Filled = types.Cents(price), types.Qty(qty), types.Qty(filled)
	o.FilledAmount, o.Fee = types.Cents(amount), types.Cents(fee)
	o.AutoRelist = auto != 0
	o.CreatedAt, o.UpdatedAt = types.TS(created), types.TS(updated)
	return o, nil
}

const orderSelect = `SELECT id, cl_ord_id, account_id, symbol, side, type, price_cents, qty, filled, filled_cents, fee_cents, status, reject_code, reject_detail, cancel_reason, auto_relist, trading_day, session, created_ms, updated_ms FROM orders`

func orderByID(ctx context.Context, db *sql.DB, id types.OrderID) (types.Order, error) {
	o, err := scanOrder(db.QueryRowContext(ctx, orderSelect+` WHERE id = ?`, int64(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return types.Order{}, ports.ErrNotFound
	}
	return o, err
}

func orderByClOrd(ctx context.Context, db *sql.DB, account types.AccountID, clOrdID string) (types.Order, error) {
	o, err := scanOrder(db.QueryRowContext(ctx, orderSelect+` WHERE account_id = ? AND cl_ord_id = ?`, string(account), clOrdID))
	if errors.Is(err, sql.ErrNoRows) {
		return types.Order{}, ports.ErrNotFound
	}
	return o, err
}
