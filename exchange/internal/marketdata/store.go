package marketdata

import (
	"database/sql"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"

	"esm/exchange/pkg/types"
)

// klinesDDL mirrors the klines table of contracts/db/schema.sql. It is only
// applied when no shared database is wired (Deps.DB is nil); otherwise the
// table already exists there.
const klinesDDL = `
CREATE TABLE IF NOT EXISTS klines (
  symbol          TEXT NOT NULL,
  interval        TEXT NOT NULL,
  time_ms         INTEGER NOT NULL,
  open_cents      INTEGER NOT NULL,
  high_cents      INTEGER NOT NULL,
  low_cents       INTEGER NOT NULL,
  close_cents     INTEGER NOT NULL,
  volume          INTEGER NOT NULL,
  turnover_cents  INTEGER NOT NULL,
  simulated       INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (symbol, interval, time_ms)
)`

// The md_* tables are private to this module and live only in its own file
// under Deps.DataDir, never in the shared database. They make a restart
// safe: md_state is the watermark that stops replayed trades from being
// counted twice, md_trades is the tick tail served by the trades endpoint.
// mdKlinesDDL is the sidecar copy of klines. The sidecar is the source of
// truth: bars, ticks and the watermark commit together, and the contract
// table is a replica. A restart copies the sidecar forward, so a crash
// between the two writes can leave the contract table behind, never ahead.
const mdKlinesDDL = `
CREATE TABLE IF NOT EXISTS md_klines (
  symbol          TEXT NOT NULL,
  interval        TEXT NOT NULL,
  time_ms         INTEGER NOT NULL,
  open_cents      INTEGER NOT NULL,
  high_cents      INTEGER NOT NULL,
  low_cents       INTEGER NOT NULL,
  close_cents     INTEGER NOT NULL,
  volume          INTEGER NOT NULL,
  turnover_cents  INTEGER NOT NULL,
  simulated       INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (symbol, interval, time_ms)
)`

const privateDDL = `
CREATE TABLE IF NOT EXISTS md_state (
  symbol            TEXT PRIMARY KEY,
  last_trade_id     INTEGER NOT NULL,
  last_trade_ms     INTEGER NOT NULL,
  last_cents        INTEGER NOT NULL,
  prev_close_cents  INTEGER NOT NULL,
  trading_day       TEXT NOT NULL,
  trade_count       INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS md_trades (
  symbol         TEXT NOT NULL,
  id             INTEGER NOT NULL,
  price_cents    INTEGER NOT NULL,
  qty            INTEGER NOT NULL,
  taker_side     TEXT NOT NULL,
  kind           TEXT NOT NULL,
  trading_day    TEXT NOT NULL,
  session        TEXT NOT NULL,
  ts_ms          INTEGER NOT NULL,
  buy_order_id   INTEGER NOT NULL,
  sell_order_id  INTEGER NOT NULL,
  PRIMARY KEY (symbol, id)
)`

const klineCols = `symbol, interval, time_ms, open_cents, high_cents, low_cents, close_cents, volume, turnover_cents, simulated`

// execUpsert writes one bar. With guardSimulated, an existing bar that came
// from real trades is left untouched. It returns how many rows changed.
func execUpsert(tx *sql.Tx, table string, k types.Kline, guardSimulated bool) (int, error) {
	q := `INSERT INTO ` + table + ` (` + klineCols + `) VALUES (?,?,?,?,?,?,?,?,?,?)
ON CONFLICT (symbol, interval, time_ms) DO UPDATE SET
  open_cents = excluded.open_cents, high_cents = excluded.high_cents, low_cents = excluded.low_cents,
  close_cents = excluded.close_cents, volume = excluded.volume, turnover_cents = excluded.turnover_cents,
  simulated = excluded.simulated`
	if guardSimulated {
		q += ` WHERE ` + table + `.simulated = 1`
	}
	res, err := tx.Exec(q, klineArgs(k)...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// symbolState is the persisted part of one symbol's read model.
type symbolState struct {
	Symbol      types.SymbolCode
	LastTradeID types.TradeID
	LastTradeTS types.TS
	Last        types.Cents
	PrevClose   types.Cents
	TradingDay  string
	TradeCount  int
}

// store keeps klines in the shared database (the only contract table this
// module owns) and its restart state in a private sidecar file.
type store struct {
	klineDB *sql.DB
	side    *sql.DB
}

// openStore uses shared for klines and <dir>/state.db for the sidecar. With
// an empty dir the sidecar is in memory; with a nil shared database klines
// fall back to the sidecar.
func openStore(shared *sql.DB, dir string) (*store, error) {
	dsn := "file::memory:"
	if dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		dsn = "file:" + filepath.ToSlash(filepath.Join(dir, "state.db")) +
			"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)"
	}
	side, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection: an in-memory database exists per connection, and the
	// sidecar sees one small transaction per event batch.
	side.SetMaxOpenConns(1)
	ddl := []string{privateDDL}
	if shared == nil {
		ddl = append(ddl, klinesDDL)
	} else {
		ddl = append(ddl, mdKlinesDDL)
	}
	for _, stmt := range ddl {
		if _, err := side.Exec(stmt); err != nil {
			side.Close()
			return nil, fmt.Errorf("marketdata schema: %w", err)
		}
	}
	st := &store{klineDB: shared, side: side}
	if shared == nil {
		st.klineDB = side
	} else if err := st.replicateAll(); err != nil {
		// The sidecar still serves reads; the replica is retried on the next write.
		log.Printf("marketdata: replicate klines: %v", err)
	}
	return st, nil
}

// split is true when the contract table lives in the shared database and the
// sidecar keeps its own copy.
func (st *store) split() bool { return st.klineDB != st.side }

// srcTable is where reads and the atomic write go.
func (st *store) srcTable() string {
	if st.split() {
		return "md_klines"
	}
	return "klines"
}

// close releases the sidecar only; the shared database belongs to cmd/exchange.
func (st *store) close() error { return st.side.Close() }

// saveBatch commits bars, ticks and watermarks in one sidecar transaction,
// then copies the bars to the contract table.
func (st *store) saveBatch(bars []types.Kline, trades []types.Trade, states []symbolState) error {
	if len(bars) == 0 && len(trades) == 0 && len(states) == 0 {
		return nil
	}
	if err := withTx(st.side, func(tx *sql.Tx) error {
		for _, k := range bars {
			if _, err := execUpsert(tx, st.srcTable(), k, false); err != nil {
				return err
			}
		}
		for _, t := range trades {
			if err := insertTrade(tx, t); err != nil {
				return err
			}
		}
		for _, s := range states {
			if err := upsertState(tx, s); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return st.writeShared(bars)
}

func (st *store) writeShared(bars []types.Kline) error {
	if !st.split() || len(bars) == 0 {
		return nil
	}
	return withTx(st.klineDB, func(tx *sql.Tx) error {
		for _, k := range bars {
			// A simulated bar fills a gap; it never replaces one built from trades.
			if _, err := execUpsert(tx, "klines", k, k.Simulated); err != nil {
				return err
			}
		}
		return nil
	})
}

// replicateAll brings the contract table up to the sidecar after a restart.
func (st *store) replicateAll() error {
	if !st.split() {
		return nil
	}
	rows, err := st.side.Query(`SELECT ` + klineCols + ` FROM md_klines`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var bars []types.Kline
	for rows.Next() {
		k, err := scanKline(rows)
		if err != nil {
			return err
		}
		bars = append(bars, k)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return st.writeShared(bars)
}

func withTx(db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func insertTrade(tx *sql.Tx, t types.Trade) error {
	_, err := tx.Exec(`INSERT INTO md_trades (symbol, id, price_cents, qty, taker_side, kind, trading_day, session, ts_ms, buy_order_id, sell_order_id)
VALUES (?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT (symbol, id) DO NOTHING`,
		string(t.Symbol), int64(t.ID), int64(t.Price), int64(t.Qty), string(t.TakerSide), string(t.Kind),
		t.TradingDay, string(t.Session), int64(t.TS), int64(t.BuyOrderID), int64(t.SellOrderID))
	return err
}

func upsertState(tx *sql.Tx, s symbolState) error {
	_, err := tx.Exec(`INSERT INTO md_state (symbol, last_trade_id, last_trade_ms, last_cents, prev_close_cents, trading_day, trade_count)
VALUES (?,?,?,?,?,?,?) ON CONFLICT (symbol) DO UPDATE SET
  last_trade_id = excluded.last_trade_id, last_trade_ms = excluded.last_trade_ms,
  last_cents = excluded.last_cents, prev_close_cents = excluded.prev_close_cents,
  trading_day = excluded.trading_day, trade_count = excluded.trade_count`,
		string(s.Symbol), int64(s.LastTradeID), int64(s.LastTradeTS), int64(s.Last),
		int64(s.PrevClose), s.TradingDay, s.TradeCount)
	return err
}

// importSimulated stores backfilled model bars. A bar built from real trades
// is never replaced by a simulated one. It returns how many rows were written.
func (st *store) importSimulated(bars []types.Kline) (int, error) {
	var written []types.Kline
	if err := withTx(st.side, func(tx *sql.Tx) error {
		for _, k := range bars {
			k.Simulated = true
			n, err := execUpsert(tx, st.srcTable(), k, true)
			if err != nil {
				return err
			}
			if n > 0 {
				written = append(written, k)
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	if err := st.writeShared(written); err != nil {
		return len(written), err
	}
	return len(written), nil
}

// klines returns bars with from <= time <= to in ascending order (0 means
// unbounded). With fromHead it keeps the earliest limit bars of the range,
// otherwise the latest.
func (st *store) klines(symbol types.SymbolCode, interval string, from, to types.TS, limit int, fromHead bool) ([]types.Kline, error) {
	if to <= 0 {
		to = math.MaxInt64
	}
	order := "DESC"
	if fromHead {
		order = "ASC"
	}
	rows, err := st.side.Query(`SELECT `+klineCols+` FROM `+st.srcTable()+`
WHERE symbol = ? AND interval = ? AND time_ms >= ? AND time_ms <= ? ORDER BY time_ms `+order+` LIMIT ?`,
		string(symbol), interval, int64(from), int64(to), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []types.Kline
	for rows.Next() {
		k, err := scanKline(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	if !fromHead {
		reverse(out)
	}
	return out, rows.Err()
}

// realBar returns the bar at exactly this open time if it was built from trades.
func (st *store) realBar(key barKey) (types.Kline, bool, error) {
	row := st.side.QueryRow(`SELECT `+klineCols+` FROM `+st.srcTable()+`
WHERE symbol = ? AND interval = ? AND time_ms = ? AND simulated = 0`, string(key.symbol), key.interval, int64(key.time))
	k, err := scanKline(row)
	if err == sql.ErrNoRows {
		return types.Kline{}, false, nil
	}
	return k, err == nil, err
}

func (st *store) states() ([]symbolState, error) {
	rows, err := st.side.Query(`SELECT symbol, last_trade_id, last_trade_ms, last_cents, prev_close_cents, trading_day, trade_count FROM md_state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []symbolState
	for rows.Next() {
		var s symbolState
		var sym string
		var id, ts, last, prev int64
		if err := rows.Scan(&sym, &id, &ts, &last, &prev, &s.TradingDay, &s.TradeCount); err != nil {
			return nil, err
		}
		s.Symbol, s.LastTradeID = types.SymbolCode(sym), types.TradeID(id)
		s.LastTradeTS, s.Last, s.PrevClose = types.TS(ts), types.Cents(last), types.Cents(prev)
		out = append(out, s)
	}
	return out, rows.Err()
}

// recentTrades returns the newest n ticks, oldest first.
func (st *store) recentTrades(symbol types.SymbolCode, n int) ([]types.Trade, error) {
	rows, err := st.side.Query(`SELECT id, price_cents, qty, taker_side, kind, trading_day, session, ts_ms, buy_order_id, sell_order_id
FROM md_trades WHERE symbol = ? ORDER BY id DESC LIMIT ?`, string(symbol), n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []types.Trade
	for rows.Next() {
		t := types.Trade{Symbol: symbol}
		var id, price, qty, ts, buy, sell int64
		var side, kind, session string
		if err := rows.Scan(&id, &price, &qty, &side, &kind, &t.TradingDay, &session, &ts, &buy, &sell); err != nil {
			return nil, err
		}
		t.ID, t.Price, t.Qty, t.TS = types.TradeID(id), types.Cents(price), types.Qty(qty), types.TS(ts)
		t.TakerSide, t.Kind, t.Session = types.Side(side), types.TradeKind(kind), types.SessionKind(session)
		t.BuyOrderID, t.SellOrderID = types.OrderID(buy), types.OrderID(sell)
		out = append(out, t)
	}
	reverse(out)
	return out, rows.Err()
}

// pruneTrades keeps only the newest keep ticks of a symbol.
func (st *store) pruneTrades(symbol types.SymbolCode, keep int) error {
	_, err := st.side.Exec(`DELETE FROM md_trades WHERE symbol = ? AND id <= COALESCE(
  (SELECT id FROM md_trades WHERE symbol = ? ORDER BY id DESC LIMIT 1 OFFSET ?), -1)`,
		string(symbol), string(symbol), keep)
	return err
}

func klineArgs(k types.Kline) []any {
	sim := 0
	if k.Simulated {
		sim = 1
	}
	return []any{string(k.Symbol), k.Interval, int64(k.Time), int64(k.Open), int64(k.High), int64(k.Low),
		int64(k.Close), int64(k.Volume), int64(k.Turnover), sim}
}

type scanner interface{ Scan(dest ...any) error }

func scanKline(row scanner) (types.Kline, error) {
	var k types.Kline
	var sym string
	var ts, o, h, l, c, v, turnover int64
	var sim int
	if err := row.Scan(&sym, &k.Interval, &ts, &o, &h, &l, &c, &v, &turnover, &sim); err != nil {
		return k, err
	}
	k.Symbol, k.Time = types.SymbolCode(sym), types.TS(ts)
	k.Open, k.High, k.Low, k.Close = types.Cents(o), types.Cents(h), types.Cents(l), types.Cents(c)
	k.Volume, k.Turnover, k.Simulated = types.Qty(v), types.Cents(turnover), sim != 0
	return k, nil
}

func reverse[T any](s []T) {
	for i, j := 0, len(s)-1; i < j; i, j = i+1, j-1 {
		s[i], s[j] = s[j], s[i]
	}
}
