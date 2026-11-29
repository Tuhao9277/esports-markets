// Package ledger owns accounts, positions, freezes and double-entry postings
// (doc 8.5). It implements ports.Ledger.
//
// Every change to a balance writes ledger entries in the same transaction;
// entries that share a tx_id sum to zero per asset. Freezes are not postings:
// they only move frozen_cents / frozen_qty.
//
// The amount still frozen for an open order is a pure function of the order
// (see Reserve), so the ledger keeps no per-order state.
package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"esm/exchange/internal/store"
	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

const AssetPoints = "POINTS"

// AccountIssue is the counterparty of share issuance, so that share postings
// also sum to zero. Its share balance is minus the issued supply.
const AccountIssue types.AccountID = "sys_issue"

var (
	ErrInsufficientFunds    = ports.ErrInsufficientFunds
	ErrInsufficientPosition = ports.ErrInsufficientPosition
	ErrNotFound             = ports.ErrNotFound
	ErrNicknameTaken        = ports.ErrNicknameTaken
)

type Fees struct {
	RatePPM int64
	MinFee  types.Cents
}

type Ledger struct {
	db    *sql.DB
	clock ports.Clock
	fees  Fees
}

func New(db *sql.DB, clock ports.Clock, fees Fees) (*Ledger, error) {
	l := &Ledger{db: db, clock: clock, fees: fees}
	ctx := context.Background()
	for _, id := range []types.AccountID{types.AccountFee, types.AccountGrant, AccountIssue} {
		if err := l.EnsureSystemAccount(ctx, id, "system"); err != nil {
			return nil, err
		}
	}
	return l, nil
}

func (l *Ledger) now() types.TS { return types.TS(l.clock.Now().UnixMilli()) }

// OrderFee is the total fee of an order after it has filled filledAmount.
// The fee is charged per order, cumulatively, so the minimum applies once.
func (l *Ledger) OrderFee(filledAmount types.Cents) types.Cents {
	if filledAmount <= 0 {
		return 0
	}
	return types.Fee(filledAmount, l.fees.RatePPM, l.fees.MinFee)
}

// Reserve is the cash still frozen for an open buy order: the unfilled
// quantity at the limit price plus the part of the worst-case fee not yet
// charged. Sell orders reserve shares, not cash.
func (l *Ledger) Reserve(o types.Order) types.Cents {
	if o.Side != types.Buy {
		return 0
	}
	return types.Amount(o.Price, o.Remaining()) + l.OrderFee(types.Amount(o.Price, o.Qty)) - o.Fee
}

// --- accounts ---------------------------------------------------------------

// EnsureSystemAccount creates a system-owned account with a fixed id if it
// does not exist yet.
func (l *Ledger) EnsureSystemAccount(ctx context.Context, id types.AccountID, kind string) error {
	_, err := l.db.ExecContext(ctx,
		`INSERT INTO accounts(id, nickname, kind, status, created_ms) VALUES(?,?,?,'active',?) ON CONFLICT(id) DO NOTHING`,
		string(id), string(id), kind, int64(l.now()))
	return err
}

func (l *Ledger) CreateAccount(ctx context.Context, nickname, kind string, grant types.Cents) (types.Account, error) {
	var acct types.Account
	err := store.Tx(ctx, l.db, func(tx *sql.Tx) error {
		var n int64
		if err := tx.QueryRow(`SELECT count(*) FROM accounts WHERE nickname = ?`, nickname).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrNicknameTaken
		}
		if err := tx.QueryRow(`SELECT count(*) FROM accounts WHERE kind = 'user'`).Scan(&n); err != nil {
			return err
		}
		id := types.AccountID(fmt.Sprintf("u_%d", n+1))
		if _, err := tx.Exec(`INSERT INTO accounts(id, nickname, kind, status, created_ms) VALUES(?,?,?,'active',?)`,
			string(id), nickname, kind, int64(l.now())); err != nil {
			return err
		}
		if grant > 0 {
			if err := l.GrantTx(tx, id, grant, "grant", "registration"); err != nil {
				return err
			}
		}
		var err error
		acct, err = accountTx(tx, id)
		return err
	})
	return acct, err
}

// GrantTx moves points from sys_grant to an account (registration grant,
// market maker funding, rebates).
func (l *Ledger) GrantTx(tx *sql.Tx, to types.AccountID, amount types.Cents, refType, refID string) error {
	txID, err := nextTxID(tx)
	if err != nil {
		return err
	}
	ts := l.now()
	if err := addCash(tx, txID, types.AccountGrant, -amount, refType, refID, ts); err != nil {
		return err
	}
	return addCash(tx, txID, to, amount, refType, refID, ts)
}

func (l *Ledger) Grant(ctx context.Context, to types.AccountID, amount types.Cents, refType, refID string) error {
	return store.Tx(ctx, l.db, func(tx *sql.Tx) error { return l.GrantTx(tx, to, amount, refType, refID) })
}

type queryer interface {
	QueryRow(query string, args ...any) *sql.Row
}

func accountTx(q queryer, id types.AccountID) (types.Account, error) {
	var a types.Account
	var cash, frozen, created int64
	err := q.QueryRow(`SELECT id, nickname, kind, status, cash_cents, frozen_cents, created_ms FROM accounts WHERE id = ?`, string(id)).
		Scan(&a.ID, &a.Nickname, &a.Kind, &a.Status, &cash, &frozen, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	a.Cash, a.Frozen, a.CreatedAt = types.Cents(cash), types.Cents(frozen), types.TS(created)
	return a, err
}

func (l *Ledger) Account(ctx context.Context, id types.AccountID) (types.Account, error) {
	return accountTx(l.db, id)
}

func (l *Ledger) AccountByNickname(ctx context.Context, nickname string) (types.Account, error) {
	var id string
	err := l.db.QueryRowContext(ctx, `SELECT id FROM accounts WHERE nickname = ?`, nickname).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return types.Account{}, ErrNotFound
	}
	if err != nil {
		return types.Account{}, err
	}
	return accountTx(l.db, types.AccountID(id))
}

func (l *Ledger) SetAccountStatus(ctx context.Context, id types.AccountID, status string) error {
	_, err := l.db.ExecContext(ctx, `UPDATE accounts SET status = ? WHERE id = ?`, status, string(id))
	return err
}

func positionTx(q queryer, id types.AccountID, symbol types.SymbolCode) (types.Position, error) {
	p := types.Position{AccountID: id, Symbol: symbol}
	var qty, frozen, cost, pnl int64
	err := q.QueryRow(`SELECT qty, frozen_qty, cost_cents, realized_pnl_cents FROM positions WHERE account_id = ? AND symbol = ?`,
		string(id), string(symbol)).Scan(&qty, &frozen, &cost, &pnl)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	p.Qty, p.Frozen, p.CostAmount, p.RealizedPnL = types.Qty(qty), types.Qty(frozen), types.Cents(cost), types.Cents(pnl)
	return p, err
}

func (l *Ledger) Position(ctx context.Context, id types.AccountID, symbol types.SymbolCode) (types.Position, error) {
	return positionTx(l.db, id, symbol)
}

func (l *Ledger) Positions(ctx context.Context, id types.AccountID) ([]types.Position, error) {
	rows, err := l.db.QueryContext(ctx,
		`SELECT symbol, qty, frozen_qty, cost_cents, realized_pnl_cents FROM positions WHERE account_id = ? ORDER BY symbol`, string(id))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []types.Position
	for rows.Next() {
		p := types.Position{AccountID: id}
		var qty, frozen, cost, pnl int64
		if err := rows.Scan(&p.Symbol, &qty, &frozen, &cost, &pnl); err != nil {
			return nil, err
		}
		p.Qty, p.Frozen, p.CostAmount, p.RealizedPnL = types.Qty(qty), types.Qty(frozen), types.Cents(cost), types.Cents(pnl)
		out = append(out, p)
	}
	return out, rows.Err()
}

// --- freezes ----------------------------------------------------------------

// FreezeTx reserves cash for a buy order or shares for a sell order. It
// fails without side effects when the account cannot cover it.
func (l *Ledger) FreezeTx(tx *sql.Tx, o types.Order) error {
	if o.Side == types.Buy {
		need := int64(l.Reserve(o))
		res, err := tx.Exec(`UPDATE accounts SET frozen_cents = frozen_cents + ? WHERE id = ? AND cash_cents - frozen_cents >= ?`,
			need, string(o.AccountID), need)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrInsufficientFunds
		}
		return nil
	}
	need := int64(o.Remaining())
	res, err := tx.Exec(`UPDATE positions SET frozen_qty = frozen_qty + ? WHERE account_id = ? AND symbol = ? AND qty - frozen_qty >= ?`,
		need, string(o.AccountID), string(o.Symbol), need)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrInsufficientPosition
	}
	return nil
}

// ReleaseTx returns what is still frozen for the unfilled remainder of an
// order that leaves the book without filling completely.
func (l *Ledger) ReleaseTx(tx *sql.Tx, o types.Order) error {
	if o.Side == types.Buy {
		_, err := tx.Exec(`UPDATE accounts SET frozen_cents = frozen_cents - ? WHERE id = ?`, int64(l.Reserve(o)), string(o.AccountID))
		return err
	}
	_, err := tx.Exec(`UPDATE positions SET frozen_qty = frozen_qty - ? WHERE account_id = ? AND symbol = ?`,
		int64(o.Remaining()), string(o.AccountID), string(o.Symbol))
	return err
}

func (l *Ledger) Freeze(ctx context.Context, o types.Order) error {
	return store.Tx(ctx, l.db, func(tx *sql.Tx) error { return l.FreezeTx(tx, o) })
}

func (l *Ledger) Release(ctx context.Context, o types.Order) error {
	return store.Tx(ctx, l.db, func(tx *sql.Tx) error { return l.ReleaseTx(tx, o) })
}

// --- trades -----------------------------------------------------------------

// ApplyTradeTx posts one fill. buy and sell are the orders after the fill
// (Filled, FilledAmount and Fee already include it); the fee charged by this
// fill is the difference to the order's fee before it.
//
// Postings (one tx_id): buyer −(amount+fee), seller +(amount−fee), sys_fee
// +(both fees) in POINTS; seller −qty, buyer +qty in the symbol.
func (l *Ledger) ApplyTradeTx(tx *sql.Tx, t types.Trade, buy, sell types.Order) (buyFee, sellFee types.Cents, err error) {
	amount := types.Amount(t.Price, t.Qty)
	buyFee = buy.Fee - l.OrderFee(buy.FilledAmount-amount)
	sellFee = sell.Fee - l.OrderFee(sell.FilledAmount-amount)
	if buyFee < 0 || sellFee < 0 {
		return 0, 0, fmt.Errorf("trade %d: negative fee delta", t.ID)
	}
	txID, err := nextTxID(tx)
	if err != nil {
		return 0, 0, err
	}
	ref := fmt.Sprint(uint64(t.ID))

	// Buyer: unfreeze what this fill had reserved at the limit price, and the
	// rest of the fee reserve once the order is complete.
	unfreeze := types.Amount(buy.Price, t.Qty) + buyFee
	if buy.Remaining() == 0 {
		unfreeze += l.OrderFee(types.Amount(buy.Price, buy.Qty)) - buy.Fee
	}
	if _, err = tx.Exec(`UPDATE accounts SET frozen_cents = frozen_cents - ? WHERE id = ?`, int64(unfreeze), string(buy.AccountID)); err != nil {
		return
	}
	if err = addCash(tx, txID, buy.AccountID, -amount, "trade", ref, t.TS); err != nil {
		return
	}
	if err = addCash(tx, txID, buy.AccountID, -buyFee, "fee", ref, t.TS); err != nil {
		return
	}
	if err = addShares(tx, txID, buy.AccountID, t.Symbol, t.Qty, amount+buyFee, "trade", ref, t.TS); err != nil {
		return
	}

	// Seller.
	if _, err = tx.Exec(`UPDATE positions SET frozen_qty = frozen_qty - ? WHERE account_id = ? AND symbol = ?`,
		int64(t.Qty), string(sell.AccountID), string(t.Symbol)); err != nil {
		return
	}
	if err = addShares(tx, txID, sell.AccountID, t.Symbol, -t.Qty, amount-sellFee, "trade", ref, t.TS); err != nil {
		return
	}
	if err = addCash(tx, txID, sell.AccountID, amount, "trade", ref, t.TS); err != nil {
		return
	}
	if err = addCash(tx, txID, sell.AccountID, -sellFee, "fee", ref, t.TS); err != nil {
		return
	}

	err = addCash(tx, txID, types.AccountFee, buyFee+sellFee, "fee", ref, t.TS)
	return
}

func (l *Ledger) ApplyTrade(ctx context.Context, t types.Trade, buy, sell types.Order) error {
	return store.Tx(ctx, l.db, func(tx *sql.Tx) error {
		_, _, err := l.ApplyTradeTx(tx, t, buy, sell)
		return err
	})
}

// --- transfers and issuance ---------------------------------------------------

// Issue creates shares in an account against sys_issue (listing).
func (l *Ledger) Issue(ctx context.Context, to types.AccountID, symbol types.SymbolCode, qty types.Qty, price types.Cents, refID string) error {
	return store.Tx(ctx, l.db, func(tx *sql.Tx) error { return l.IssueTx(tx, to, symbol, qty, price, refID) })
}

// IssueTx creates shares in an account against sys_issue (listing).
func (l *Ledger) IssueTx(tx *sql.Tx, to types.AccountID, symbol types.SymbolCode, qty types.Qty, price types.Cents, refID string) error {
	txID, err := nextTxID(tx)
	if err != nil {
		return err
	}
	ts := l.now()
	if err := addShares(tx, txID, AccountIssue, symbol, -qty, 0, "listing", refID, ts); err != nil {
		return err
	}
	return addShares(tx, txID, to, symbol, qty, types.Amount(price, qty), "listing", refID, ts)
}

// TransferTx moves shares between accounts at a reference price, without
// cash. Used for reserve top-ups; the price sets the receiver's cost basis.
func (l *Ledger) TransferTx(tx *sql.Tx, from, to types.AccountID, symbol types.SymbolCode, qty types.Qty, price types.Cents, refType, refID string) error {
	p, err := positionTx(tx, from, symbol)
	if err != nil {
		return err
	}
	if p.Qty-p.Frozen < qty {
		return ErrInsufficientPosition
	}
	txID, err := nextTxID(tx)
	if err != nil {
		return err
	}
	ts := l.now()
	value := types.Amount(price, qty)
	if err := addShares(tx, txID, from, symbol, -qty, value, refType, refID, ts); err != nil {
		return err
	}
	return addShares(tx, txID, to, symbol, qty, value, refType, refID, ts)
}

func (l *Ledger) Transfer(ctx context.Context, from, to types.AccountID, symbol types.SymbolCode, qty types.Qty, price types.Cents, refType, refID string) error {
	return store.Tx(ctx, l.db, func(tx *sql.Tx) error {
		return l.TransferTx(tx, from, to, symbol, qty, price, refType, refID)
	})
}

// --- entries ----------------------------------------------------------------

func (l *Ledger) Entries(ctx context.Context, id types.AccountID, limit int) ([]types.LedgerEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := l.db.QueryContext(ctx,
		`SELECT id, tx_id, account_id, asset, amount, balance_after, ref_type, ref_id, ts_ms FROM ledger_entries WHERE account_id = ? ORDER BY id DESC LIMIT ?`,
		string(id), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []types.LedgerEntry
	for rows.Next() {
		var e types.LedgerEntry
		var ts int64
		if err := rows.Scan(&e.ID, &e.TxID, &e.AccountID, &e.Asset, &e.Amount, &e.BalanceAfter, &e.RefType, &e.RefID, &ts); err != nil {
			return nil, err
		}
		e.TS = types.TS(ts)
		out = append(out, e)
	}
	return out, rows.Err()
}

func nextTxID(tx *sql.Tx) (int64, error) {
	var id int64
	err := tx.QueryRow(`SELECT COALESCE(MAX(tx_id), 0) + 1 FROM ledger_entries`).Scan(&id)
	return id, err
}

func addCash(tx *sql.Tx, txID int64, id types.AccountID, amount types.Cents, refType, refID string, ts types.TS) error {
	if amount == 0 {
		return nil
	}
	var balance int64
	err := tx.QueryRow(`UPDATE accounts SET cash_cents = cash_cents + ? WHERE id = ? RETURNING cash_cents`, int64(amount), string(id)).Scan(&balance)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO ledger_entries(tx_id, account_id, asset, amount, balance_after, ref_type, ref_id, ts_ms) VALUES(?,?,?,?,?,?,?,?)`,
		txID, string(id), AssetPoints, int64(amount), balance, refType, refID, int64(ts))
	return err
}

// addShares changes a position and its cost basis. For an increase, value is
// what the shares cost; for a decrease, value is the net proceeds, and the
// difference to the moving-average cost goes to realized P&L.
func addShares(tx *sql.Tx, txID int64, id types.AccountID, symbol types.SymbolCode, qty types.Qty, value types.Cents, refType, refID string, ts types.TS) error {
	if qty == 0 {
		return nil
	}
	p, err := positionTx(tx, id, symbol)
	if err != nil {
		return err
	}
	newQty := p.Qty + qty
	cost, pnl := p.CostAmount, p.RealizedPnL
	switch {
	case qty > 0:
		cost += value
	case p.Qty > 0:
		// Selling from a long position: remove cost in proportion.
		out := types.Cents(int64(p.CostAmount) * int64(-qty) / int64(p.Qty))
		if newQty <= 0 {
			out = p.CostAmount
		}
		cost -= out
		pnl += value - out
	}
	if _, err := tx.Exec(`INSERT INTO positions(account_id, symbol, qty, frozen_qty, cost_cents, realized_pnl_cents) VALUES(?,?,?,?,?,?)
		ON CONFLICT(account_id, symbol) DO UPDATE SET qty = excluded.qty, cost_cents = excluded.cost_cents, realized_pnl_cents = excluded.realized_pnl_cents`,
		string(id), string(symbol), int64(newQty), int64(p.Frozen), int64(cost), int64(pnl)); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO ledger_entries(tx_id, account_id, asset, amount, balance_after, ref_type, ref_id, ts_ms) VALUES(?,?,?,?,?,?,?,?)`,
		txID, string(id), string(symbol), int64(qty), int64(newQty), refType, refID, int64(ts))
	return err
}

// SnapshotEquity writes one point per user account. A missing mark price
// falls back to the average cost, so a day with no trades still has a value.
func (l *Ledger) SnapshotEquity(ctx context.Context, tradingDay string, last map[types.SymbolCode]types.Cents) error {
	accts, err := l.db.QueryContext(ctx, `SELECT id, cash_cents FROM accounts WHERE kind = 'user'`)
	if err != nil {
		return err
	}
	type row struct {
		id   string
		cash int64
	}
	var users []row
	for accts.Next() {
		var r row
		if err := accts.Scan(&r.id, &r.cash); err != nil {
			accts.Close()
			return err
		}
		users = append(users, r)
	}
	accts.Close()
	if err := accts.Err(); err != nil {
		return err
	}
	return store.Tx(ctx, l.db, func(tx *sql.Tx) error {
		for _, u := range users {
			equity := u.cash
			rows, err := tx.Query(`SELECT symbol, qty, cost_cents FROM positions WHERE account_id = ? AND qty <> 0`, u.id)
			if err != nil {
				return err
			}
			for rows.Next() {
				var sym string
				var qty, cost int64
				if err := rows.Scan(&sym, &qty, &cost); err != nil {
					rows.Close()
					return err
				}
				px := int64(last[types.SymbolCode(sym)])
				if px == 0 && qty > 0 {
					px = cost / qty
				}
				equity += px * qty
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO equity_snapshots(account_id, trading_day, equity_cents) VALUES(?,?,?)
				ON CONFLICT(account_id, trading_day) DO UPDATE SET equity_cents = excluded.equity_cents`, u.id, tradingDay, equity); err != nil {
				return err
			}
		}
		return nil
	})
}

// EquityCurve returns the daily snapshots, oldest first.
func (l *Ledger) EquityCurve(ctx context.Context, id types.AccountID, limit int) ([]types.EquityPoint, error) {
	if limit <= 0 || limit > 500 {
		limit = 366
	}
	rows, err := l.db.QueryContext(ctx, `SELECT trading_day, equity_cents FROM equity_snapshots WHERE account_id = ? ORDER BY trading_day DESC LIMIT ?`, string(id), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []types.EquityPoint
	for rows.Next() {
		var p types.EquityPoint
		if err := rows.Scan(&p.TradingDay, &p.Equity); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// ResetFreezes clears every freeze. Called at startup, when all open orders
// of the previous run are canceled.
func (l *Ledger) ResetFreezes(ctx context.Context) error {
	return store.Tx(ctx, l.db, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE accounts SET frozen_cents = 0 WHERE frozen_cents <> 0`); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE positions SET frozen_qty = 0 WHERE frozen_qty <> 0`)
		return err
	})
}

// Reconcile checks the books (doc 8.5 日终对账):
//  1. every tx sums to zero per asset;
//  2. every balance equals the sum of its entries;
//  3. every asset sums to zero over all accounts;
//  4. freezes are within balances and match the open orders.
func (l *Ledger) Reconcile(ctx context.Context) (bool, []string, error) {
	var problems []string
	check := func(label, query string, args ...any) error {
		rows, err := l.db.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return err
			}
			parts := make([]string, len(cols))
			for i, c := range cols {
				parts[i] = fmt.Sprintf("%s=%v", c, vals[i])
			}
			problems = append(problems, label+": "+strings.Join(parts, " "))
		}
		return rows.Err()
	}
	checks := []struct{ label, query string }{
		{"unbalanced tx", `SELECT tx_id, asset, SUM(amount) AS sum FROM ledger_entries GROUP BY tx_id, asset HAVING SUM(amount) <> 0`},
		{"cash differs from entries", `SELECT a.id, a.cash_cents, COALESCE(e.s, 0) AS entries FROM accounts a
			LEFT JOIN (SELECT account_id, SUM(amount) AS s FROM ledger_entries WHERE asset = 'POINTS' GROUP BY account_id) e ON e.account_id = a.id
			WHERE a.cash_cents <> COALESCE(e.s, 0)`},
		{"position differs from entries", `SELECT p.account_id, p.symbol, p.qty, COALESCE(e.s, 0) AS entries FROM positions p
			LEFT JOIN (SELECT account_id, asset, SUM(amount) AS s FROM ledger_entries WHERE asset <> 'POINTS' GROUP BY account_id, asset) e
			ON e.account_id = p.account_id AND e.asset = p.symbol WHERE p.qty <> COALESCE(e.s, 0)`},
		{"entries without position", `SELECT e.account_id, e.asset, SUM(e.amount) AS entries FROM ledger_entries e
			LEFT JOIN positions p ON p.account_id = e.account_id AND p.symbol = e.asset
			WHERE e.asset <> 'POINTS' AND p.account_id IS NULL GROUP BY e.account_id, e.asset HAVING SUM(e.amount) <> 0`},
		{"points do not sum to zero", `SELECT SUM(cash_cents) AS total FROM accounts HAVING SUM(cash_cents) <> 0`},
		{"shares do not sum to zero", `SELECT symbol, SUM(qty) AS total FROM positions GROUP BY symbol HAVING SUM(qty) <> 0`},
		{"cash freeze out of range", `SELECT id, cash_cents, frozen_cents FROM accounts WHERE frozen_cents < 0 OR (frozen_cents > cash_cents AND kind <> 'system')`},
		{"share freeze out of range", `SELECT account_id, symbol, qty, frozen_qty FROM positions WHERE frozen_qty < 0 OR (frozen_qty > qty AND account_id <> 'sys_issue')`},
		{"share freeze differs from open sell orders", `SELECT p.account_id, p.symbol, p.frozen_qty, COALESCE(o.s, 0) AS open_orders FROM positions p
			LEFT JOIN (SELECT account_id, symbol, SUM(qty - filled) AS s FROM orders WHERE side = 'sell' AND status IN ('new','partially_filled') GROUP BY account_id, symbol) o
			ON o.account_id = p.account_id AND o.symbol = p.symbol WHERE p.frozen_qty <> COALESCE(o.s, 0)`},
	}
	for _, c := range checks {
		if err := check(c.label, c.query); err != nil {
			return false, problems, err
		}
	}

	// Cash freezes against open buy orders need the fee formula, so in Go.
	rows, err := l.db.QueryContext(ctx, `SELECT account_id, price_cents, qty, filled, fee_cents FROM orders WHERE side = 'buy' AND status IN ('new','partially_filled')`)
	if err != nil {
		return false, problems, err
	}
	want := map[string]int64{}
	for rows.Next() {
		var acct string
		var price, qty, filled, fee int64
		if err := rows.Scan(&acct, &price, &qty, &filled, &fee); err != nil {
			rows.Close()
			return false, problems, err
		}
		want[acct] += int64(l.Reserve(types.Order{Side: types.Buy, Price: types.Cents(price), Qty: types.Qty(qty), Filled: types.Qty(filled), Fee: types.Cents(fee)}))
	}
	rows.Close()
	rows, err = l.db.QueryContext(ctx, `SELECT id, frozen_cents FROM accounts`)
	if err != nil {
		return false, problems, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var frozen int64
		if err := rows.Scan(&id, &frozen); err != nil {
			return false, problems, err
		}
		if frozen != want[id] {
			problems = append(problems, fmt.Sprintf("cash freeze differs from open buy orders: id=%s frozen_cents=%d open_orders=%d", id, frozen, want[id]))
		}
	}
	return len(problems) == 0, problems, rows.Err()
}

var (
	_ ports.Ledger    = (*Ledger)(nil)
	_ ports.LedgerOps = (*Ledger)(nil)
)
