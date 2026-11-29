package mm

import (
	"context"
	"database/sql"

	"esm/exchange/pkg/types"
)

// quoteStore writes the mm_quotes table (contracts/db/schema.sql), the only
// table this module owns.
type quoteStore struct {
	db *sql.DB // nil = not persisted
}

// save upserts: two snapshots of one symbol in the same millisecond collapse
// into the later one, which is the state that held from then on.
func (q *quoteStore) save(ctx context.Context, m types.MMQuote) error {
	if q.db == nil {
		return nil
	}
	_, err := q.db.ExecContext(ctx, `
INSERT INTO mm_quotes (symbol, ts_ms, bid_cents, ask_cents, bid_qty, ask_qty, inventory, mode)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (symbol, ts_ms) DO UPDATE SET
  bid_cents = excluded.bid_cents,
  ask_cents = excluded.ask_cents,
  bid_qty   = excluded.bid_qty,
  ask_qty   = excluded.ask_qty,
  inventory = excluded.inventory,
  mode      = excluded.mode`,
		string(m.Symbol), int64(m.TS), int64(m.Bid), int64(m.Ask), int64(m.BidQty), int64(m.AskQty), int64(m.Inventory), m.Mode)
	return err
}
