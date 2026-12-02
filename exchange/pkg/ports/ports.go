// Package ports defines the interfaces between exchange modules. A module
// may import pkg/types and pkg/ports only, never another module's internals;
// cmd/exchange wires the implementations together.
package ports

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"esm/exchange/pkg/types"
)

// Shared sentinels. HTTP handlers map them onto status codes; modules may
// wrap them with fmt.Errorf("%w: ...").
var (
	ErrNotFound             = errors.New("not found")
	ErrNicknameTaken        = errors.New("nickname taken")
	ErrInsufficientFunds    = errors.New("insufficient funds")
	ErrInsufficientPosition = errors.New("insufficient position")
	ErrConflict             = errors.New("conflict")      // idempotency key reused with different contents
	ErrUnprocessable        = errors.New("unprocessable") // rejected by a trading rule at the control plane
)

// Error is a failure with an HTTP status and a machine-readable code.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

// Clock is injected everywhere so sessions and halts can be tested and
// replayed with simulated time. Never call time.Now() in module code.
type Clock interface {
	Now() time.Time
	// After fires once the clock reaches now+d.
	After(d time.Duration) <-chan time.Time
}

// Bus is the event bus. Publish never blocks the publisher; a subscriber that
// falls behind its buffer is dropped and its channel closed, and it must
// resync from snapshots.
type Bus interface {
	Publish(e types.Event)
	// Subscribe returns events of the given types (all types if none given).
	Subscribe(name string, buffer int, eventTypes ...types.EventType) (events <-chan types.Event, cancel func())
}

// Trading is the order entry surface of the engine. The gateway and the
// in-process market maker both use it.
//
// Pipeline (doc 8.2): risk check → freeze in ledger → match → fills →
// book update → events. A returned Order with Status=rejected is not an error.
type Trading interface {
	PlaceOrder(ctx context.Context, req types.NewOrderRequest) (types.Order, error)
	CancelOrder(ctx context.Context, account types.AccountID, id types.OrderID) (types.Order, error)
	CancelAll(ctx context.Context, account types.AccountID, symbol types.SymbolCode) (int, error)
	GetOrder(ctx context.Context, account types.AccountID, id types.OrderID) (types.Order, error)
	OpenOrders(ctx context.Context, account types.AccountID, symbol types.SymbolCode) ([]types.Order, error)
}

// AccountActivity is one person's order history and the no-commitment preview.
// It is not part of Trading or MMClient, so a market-maker stand-in does not
// implement it. The engine does; the gateway type-asserts Trading to it.
type AccountActivity interface {
	Orders(ctx context.Context, account types.AccountID, symbol types.SymbolCode, openOnly bool, limit int) ([]types.Order, error)
	Fills(ctx context.Context, account types.AccountID, symbol types.SymbolCode, limit int) ([]types.Fill, error)
	Preview(ctx context.Context, req types.NewOrderRequest) (types.OrderPreview, error)
}

// MarketState is the read side of the engine: authoritative live state.
type MarketState interface {
	Stocks() []types.Stock
	Stock(symbol types.SymbolCode) (types.Stock, bool)
	State(symbol types.SymbolCode) (types.SymbolState, bool)
	Depth(symbol types.SymbolCode, levels int) (types.DepthSnapshot, bool)
}

// LiveTicker is the engine's session summary. It is not part of MarketState:
// the market-data module has its own ticker built from the bus, and a
// MarketState stand-in does not have to provide this one.
type LiveTicker interface {
	Ticker(symbol types.SymbolCode) (types.Ticker, bool)
}

// Scheduler is how the session manager drives the matching engine.
// SetSchedule is the desired state; the engine applies it directly.
// Price bands (limit up/down) are enforced by risk on entry; there is no
// circuit-breaker overlay.
type Scheduler interface {
	MarketState
	AddStock(stock types.Stock)
	SetSchedule(ctx context.Context, next types.SymbolState) error
}

// SessionControl is the control plane of the engine. Only the session
// manager, the internal API and the admin module may hold it.
type SessionControl interface {
	// PublishRP stores the reference price and permits opening that session.
	// Idempotent on (symbol, trading_day, session, source.version).
	PublishRP(ctx context.Context, rp types.ReferencePrice) error
	// PublishRPs applies every item or none (one match, both teams).
	PublishRPs(ctx context.Context, items []types.ReferencePrice) error
	UpsertMatch(ctx context.Context, m types.Match) error
	// Halt opens a halt without a match id. expected resume is unknown, except
	// player_event which defaults to 30 minutes.
	Halt(ctx context.Context, scope string, symbol types.SymbolCode, reason types.HaltReason, detail string) (types.HaltEvent, error)
	// HaltUntil is Halt plus the match id (scope "match") and the expected
	// resume time. 0 means the resume time is not known.
	HaltUntil(ctx context.Context, scope string, symbol types.SymbolCode, matchID string, reason types.HaltReason, detail string, expectedResume types.TS) (types.HaltEvent, error)
	Resume(ctx context.Context, haltID uint64) error
	List(ctx context.Context, stock types.Stock, initial types.ReferencePrice) error
	// Close is the price settlement uses as P. Closed is false while the
	// session is still open or halted before its close.
	Close(ctx context.Context, symbol types.SymbolCode) (types.SessionClose, error)
	Halts(ctx context.Context, symbol types.SymbolCode, limit int) ([]types.HaltEvent, error)
	ReferencePrices(ctx context.Context, symbol types.SymbolCode, limit int) ([]types.ReferencePrice, error)
	NextMatch(ctx context.Context, symbol types.SymbolCode) (types.Match, bool, error)
	LastSettlement(ctx context.Context, symbol types.SymbolCode) (types.SettlementSummary, bool, error)
	// MarketRules returns the live trading-hours and limit-band settings.
	MarketRules(ctx context.Context) (types.MarketRules, error)
	// SetMarketRules updates admin-configurable session hours and limit bands.
	SetMarketRules(ctx context.Context, rules types.MarketRules) error
}

// Ledger owns accounts, positions and double-entry postings (doc 8.5).
// Freeze-before-match: the engine calls Freeze before an order may enter
// the book and never matches an order whose freeze failed.
type Ledger interface {
	CreateAccount(ctx context.Context, nickname, kind string, grant types.Cents) (types.Account, error)
	Account(ctx context.Context, id types.AccountID) (types.Account, error)
	Positions(ctx context.Context, id types.AccountID) ([]types.Position, error)
	Position(ctx context.Context, id types.AccountID, symbol types.SymbolCode) (types.Position, error)

	// Freeze reserves cash (buy: price×qty + max fee) or shares (sell).
	Freeze(ctx context.Context, o types.Order) error
	// Release returns what is still frozen for the unfilled remainder.
	Release(ctx context.Context, o types.Order) error
	// ApplyTrade posts both sides and both fees in one transaction.
	ApplyTrade(ctx context.Context, t types.Trade, buy, sell types.Order) error
	// Transfer moves shares between system accounts (listing, reserve top-up) at a price, with an audit entry.
	Transfer(ctx context.Context, from, to types.AccountID, symbol types.SymbolCode, qty types.Qty, price types.Cents, refType, refID string) error

	Entries(ctx context.Context, id types.AccountID, limit int) ([]types.LedgerEntry, error)
	// Reconcile checks opening + postings = closing for every account and asset.
	Reconcile(ctx context.Context) (ok bool, problems []string, err error)
}

// LedgerOps is what the engine, the session clock and the gateway call in
// addition to Ledger. It is a separate interface so a test double that only
// implements Ledger keeps compiling.
type LedgerOps interface {
	Ledger
	AccountByNickname(ctx context.Context, nickname string) (types.Account, error)
	// EnsureSystemAccount creates id with the given kind if it does not exist.
	EnsureSystemAccount(ctx context.Context, id types.AccountID, kind string) error
	// Grant moves points from sys_grant to an account.
	Grant(ctx context.Context, to types.AccountID, amount types.Cents, refType, refID string) error
	// Issue creates shares against sys_issue (listing). price sets the cost basis.
	Issue(ctx context.Context, to types.AccountID, symbol types.SymbolCode, qty types.Qty, price types.Cents, refID string) error
	// OrderFee is the cumulative fee of one order after it has traded filledAmount.
	OrderFee(filledAmount types.Cents) types.Cents
	// Reserve is the cash still frozen for an open buy order.
	Reserve(o types.Order) types.Cents
	// The Tx variants take part in the engine's order transaction.
	FreezeTx(tx *sql.Tx, o types.Order) error
	ReleaseTx(tx *sql.Tx, o types.Order) error
	ApplyTradeTx(tx *sql.Tx, t types.Trade, buy, sell types.Order) (buyFee, sellFee types.Cents, err error)
	// ResetFreezes clears every freeze. Startup uses it after voiding leftover orders.
	ResetFreezes(ctx context.Context) error
	// SnapshotEquity writes one end-of-day point per user. last is the mark price per symbol.
	SnapshotEquity(ctx context.Context, tradingDay string, last map[types.SymbolCode]types.Cents) error
	EquityCurve(ctx context.Context, id types.AccountID, limit int) ([]types.EquityPoint, error)
}

// RiskInput is everything the pre-trade gate sees for one order.
type RiskInput struct {
	Req      types.NewOrderRequest
	Stock    types.Stock
	State    types.SymbolState
	Account  types.Account
	Position types.Position
	// OpenBuyQty is the unfilled quantity of the account's resting buy orders
	// in this symbol; it counts toward the position cap.
	OpenBuyQty types.Qty
}

// Risk is the pre-trade gate (doc 8.7 事前). Returns RejectNone to pass.
// Funds and position sufficiency are not checked here: the ledger freeze is
// the check.
type Risk interface {
	PreTrade(ctx context.Context, in RiskInput) (types.RejectCode, string)
}

// MarketData is the read model built from bus events (module marketdata).
type MarketData interface {
	Ticker(symbol types.SymbolCode) (types.Ticker, bool)
	Tickers() []types.Ticker
	Trades(symbol types.SymbolCode, limit int) []types.Trade
	Klines(symbol types.SymbolCode, interval string, from, to types.TS, limit int) []types.Kline
}

// MMClient is everything the market maker may touch (doc 5.4 信息隔离): its
// own orders, public market state, and published RP via the bus. It has no
// access to matches, settlement data or other accounts.
type MMClient interface {
	Trading
	MarketState
	Inventory(ctx context.Context, symbol types.SymbolCode) (types.Position, error)
	// RequestReserveTopUp asks for a transfer from the strategic reserve. The
	// exchange enforces 300 per request and 600 per day, priced at RP.
	RequestReserveTopUp(ctx context.Context, symbol types.SymbolCode) (granted types.Qty, err error)
}

// Module is implemented by every HTTP-facing module. cmd/exchange calls
// Routes once at startup and Run in its own goroutine.
type Module interface {
	Name() string
	// Routes registers handlers on the shared mux using Go 1.22 patterns,
	// e.g. mux.HandleFunc("GET /api/v1/symbols/{code}/alerts", h).
	Routes(mux *http.ServeMux)
	// Run blocks until ctx is done.
	Run(ctx context.Context) error
}

// Auth resolves a bearer token. Handlers get the account via AccountFrom.
type Auth interface {
	AccountFrom(r *http.Request) (types.AccountID, bool)
	IsAdmin(r *http.Request) bool
}

// Deps is what cmd/exchange hands to each module constructor. A module must
// only use the fields listed for it in docs/system-plan.md.
type Deps struct {
	Clock   Clock
	Bus     Bus
	Auth    Auth
	Trading Trading
	Market  MarketState
	Control SessionControl
	Ledger  Ledger
	Data    MarketData
	// MM is set only for the market maker module.
	MM MMClient
	// DB is the shared SQLite handle with contracts/db/schema.sql applied
	// (internal/store). A module writes only the tables assigned to it there.
	// In tests use store.OpenMemory().
	DB *sql.DB
	// DataDir is where a module may keep its own files (one subdirectory per module).
	DataDir string
	// ConfigDir is the read-only /config directory.
	ConfigDir string
}
