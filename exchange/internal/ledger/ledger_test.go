package ledger

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"esm/exchange/internal/clock"
	"esm/exchange/internal/store"
	"esm/exchange/pkg/types"
)

const sym types.SymbolCode = "100001"

func newLedger(t *testing.T) (*Ledger, *sql.DB) {
	t.Helper()
	db, err := store.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	l, err := New(db, clock.NewManual(time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)), Fees{RatePPM: 500, MinFee: 1})
	if err != nil {
		t.Fatal(err)
	}
	return l, db
}

func mustReconcile(t *testing.T, l *Ledger) {
	t.Helper()
	ok, problems, err := l.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatalf("books do not reconcile: %v", problems)
	}
}

func insertOrder(t *testing.T, db *sql.DB, o types.Order) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO orders(id, cl_ord_id, account_id, symbol, side, type, price_cents, qty, filled, filled_cents, fee_cents, status, trading_day, session, created_ms, updated_ms)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,0)
		ON CONFLICT(id) DO UPDATE SET filled = excluded.filled, filled_cents = excluded.filled_cents, fee_cents = excluded.fee_cents, status = excluded.status`,
		uint64(o.ID), o.ClOrdID, string(o.AccountID), string(o.Symbol), string(o.Side), string(o.Type), int64(o.Price), int64(o.Qty),
		int64(o.Filled), int64(o.FilledAmount), int64(o.Fee), string(o.Status), "2026-11-30", "main")
	if err != nil {
		t.Fatal(err)
	}
}

func TestRegistrationGrantIsDoubleEntry(t *testing.T) {
	l, _ := newLedger(t)
	ctx := context.Background()
	a, err := l.CreateAccount(ctx, "alice", "user", 10_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != "u_1" || a.Cash != 10_000_000 || a.Frozen != 0 {
		t.Fatalf("unexpected account %+v", a)
	}
	if _, err := l.CreateAccount(ctx, "alice", "user", 1); !errors.Is(err, ErrNicknameTaken) {
		t.Fatalf("want ErrNicknameTaken, got %v", err)
	}
	g, _ := l.Account(ctx, types.AccountGrant)
	if g.Cash != -10_000_000 {
		t.Fatalf("grant account should mirror the grant, got %d", g.Cash)
	}
	mustReconcile(t, l)
}

func TestFreezeRejectsWhatTheAccountCannotCover(t *testing.T) {
	l, db := newLedger(t)
	ctx := context.Background()
	a, _ := l.CreateAccount(ctx, "alice", "user", 100_000) // 1,000.00
	buy := types.Order{ID: 1, ClOrdID: "a", AccountID: a.ID, Symbol: sym, Side: types.Buy, Type: types.Limit, Price: 10_000, Qty: 10, Status: types.OrderNew}
	// 10 × 100.00 = 1,000.00 plus 0.50 fee: 0.50 short.
	if err := l.Freeze(ctx, buy); !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("want ErrInsufficientFunds, got %v", err)
	}
	buy.Qty = 9
	if err := l.Freeze(ctx, buy); err != nil {
		t.Fatal(err)
	}
	insertOrder(t, db, buy)
	got, _ := l.Account(ctx, a.ID)
	if want := types.Cents(90_000 + 45); got.Frozen != want {
		t.Fatalf("frozen = %d, want %d", got.Frozen, want)
	}
	mustReconcile(t, l)

	sell := types.Order{ID: 2, ClOrdID: "b", AccountID: a.ID, Symbol: sym, Side: types.Sell, Type: types.Limit, Price: 10_000, Qty: 1, Status: types.OrderNew}
	if err := l.Freeze(ctx, sell); !errors.Is(err, ErrInsufficientPosition) {
		t.Fatalf("want ErrInsufficientPosition, got %v", err)
	}

	buy.Status = types.OrderCanceled
	if err := l.Release(ctx, buy); err != nil {
		t.Fatal(err)
	}
	insertOrder(t, db, buy)
	got, _ = l.Account(ctx, a.ID)
	if got.Frozen != 0 || got.Cash != 100_000 {
		t.Fatalf("after release: %+v", got)
	}
	mustReconcile(t, l)
}

// A buy at 102.00 fills in two parts against a seller at 100.00 and 101.00:
// the buyer pays the trade prices, gets the price improvement and the unused
// fee reserve back, and every step leaves the books balanced.
func TestTradePostingsFeesAndReconcile(t *testing.T) {
	l, db := newLedger(t)
	ctx := context.Background()
	buyer, _ := l.CreateAccount(ctx, "buyer", "user", 10_000_000)
	seller, _ := l.CreateAccount(ctx, "seller", "user", 0)
	if err := store.Tx(ctx, db, func(tx *sql.Tx) error { return l.IssueTx(tx, seller.ID, sym, 100, 10_000, "test") }); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, l)

	buy := types.Order{ID: 1, ClOrdID: "b1", AccountID: buyer.ID, Symbol: sym, Side: types.Buy, Type: types.Limit, Price: 10_200, Qty: 30, Status: types.OrderNew}
	s1 := types.Order{ID: 2, ClOrdID: "s1", AccountID: seller.ID, Symbol: sym, Side: types.Sell, Type: types.Limit, Price: 10_000, Qty: 10, Status: types.OrderNew}
	s2 := types.Order{ID: 3, ClOrdID: "s2", AccountID: seller.ID, Symbol: sym, Side: types.Sell, Type: types.Limit, Price: 10_100, Qty: 50, Status: types.OrderNew}
	for _, o := range []types.Order{s1, s2, buy} {
		if err := l.Freeze(ctx, o); err != nil {
			t.Fatal(err)
		}
		insertOrder(t, db, o)
	}
	mustReconcile(t, l)

	fill := func(id types.TradeID, price types.Cents, qty types.Qty, s *types.Order) {
		amount := types.Amount(price, qty)
		for _, o := range []*types.Order{&buy, s} {
			o.Filled += qty
			o.FilledAmount += amount
			o.Fee = l.OrderFee(o.FilledAmount)
			o.Status = types.OrderPartiallyFilled
			if o.Remaining() == 0 {
				o.Status = types.OrderFilled
			}
		}
		tr := types.Trade{ID: id, Symbol: sym, Price: price, Qty: qty, TakerSide: types.Buy, BuyOrderID: buy.ID, SellOrderID: s.ID, BuyAccountID: buyer.ID, SellAccountID: seller.ID}
		if err := l.ApplyTrade(ctx, tr, buy, *s); err != nil {
			t.Fatal(err)
		}
		insertOrder(t, db, buy)
		insertOrder(t, db, *s)
		mustReconcile(t, l)
	}
	fill(1, 10_000, 10, &s1) // 1,000.00, fee 0.50 each side
	fill(2, 10_100, 20, &s2) // 2,020.00

	// Buyer: 3,020.00 traded; fee = 0.05% of 3,020.00 = 1.51.
	b, _ := l.Account(ctx, buyer.ID)
	if want := types.Cents(10_000_000 - 302_000 - 151); b.Cash != want || b.Frozen != 0 {
		t.Fatalf("buyer cash = %d frozen = %d, want cash %d frozen 0", b.Cash, b.Frozen, want)
	}
	bp, _ := l.Position(ctx, buyer.ID, sym)
	if bp.Qty != 30 || bp.CostAmount != 302_000+151 {
		t.Fatalf("buyer position %+v", bp)
	}
	// Seller: order s1 fee 0.50, order s2 fee 0.05% of 2,020.00 = 1.01.
	s, _ := l.Account(ctx, seller.ID)
	if want := types.Cents(302_000 - 50 - 101); s.Cash != want {
		t.Fatalf("seller cash = %d, want %d", s.Cash, want)
	}
	sp, _ := l.Position(ctx, seller.ID, sym)
	if sp.Qty != 70 || sp.Frozen != 30 || sp.CostAmount != 700_000 {
		t.Fatalf("seller position %+v", sp)
	}
	if want := types.Cents(302_000 - 151 - 300_000); sp.RealizedPnL != want {
		t.Fatalf("seller realized P&L = %d, want %d", sp.RealizedPnL, want)
	}
	fee, _ := l.Account(ctx, types.AccountFee)
	if fee.Cash != 151+50+101 {
		t.Fatalf("fee account = %d", fee.Cash)
	}

	// A tampered balance is caught.
	if _, err := db.Exec(`UPDATE accounts SET cash_cents = cash_cents + 1 WHERE id = ?`, string(buyer.ID)); err != nil {
		t.Fatal(err)
	}
	if ok, problems, _ := l.Reconcile(ctx); ok || len(problems) == 0 {
		t.Fatal("reconcile should flag a balance that differs from its entries")
	}
}

func TestMinimumFeeAppliesOncePerOrder(t *testing.T) {
	l, _ := newLedger(t)
	if got := l.OrderFee(100); got != 1 {
		t.Fatalf("fee on 1.00 = %d, want the 0.01 minimum", got)
	}
	// Ten fills of 1.00 on one order cost 0.01 in total, not 0.10.
	if got := l.OrderFee(1_000); got != 1 {
		t.Fatalf("fee on 10.00 = %d, want 1", got)
	}
}
