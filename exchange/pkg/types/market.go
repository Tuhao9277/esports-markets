package types

// SymbolCode is the 6-digit stock code, e.g. "100001" (BIN). Primary key of a
// stock everywhere; never reused (doc 2.2).
type SymbolCode string

// AccountID identifies an account. User accounts are "u_<n>"; system accounts
// use the fixed prefixes below.
type AccountID string

const (
	// System account prefixes; the suffix is the symbol code where relevant.
	AccountMMPrefix      = "mm_"       // official market maker inventory, e.g. mm_100001
	AccountReservePrefix = "reserve_"  // strategic reserve pool (doc 5.4)
	AccountIssuerPrefix  = "issuer_"   // unsold float at listing
	AccountFee           = "sys_fee"   // collects trading fees
	AccountGrant         = "sys_grant" // source of registration grants and maker rebates
)

// TS is a Unix timestamp in milliseconds. All API timestamps use it.
type TS int64

type Side string

const (
	Buy  Side = "buy"
	Sell Side = "sell"
)

func (s Side) Opposite() Side {
	if s == Buy {
		return Sell
	}
	return Buy
}

type OrderType string

const (
	Limit  OrderType = "limit"
	Market OrderType = "market" // protected: sweeps at most N levels, rest becomes a limit order (doc 4.1)
)

type OrderStatus string

const (
	OrderNew             OrderStatus = "new"
	OrderPartiallyFilled OrderStatus = "partially_filled"
	OrderFilled          OrderStatus = "filled"
	OrderCanceled        OrderStatus = "canceled"
	OrderRejected        OrderStatus = "rejected"
)

func (s OrderStatus) Open() bool { return s == OrderNew || s == OrderPartiallyFilled }

// RejectCode is a machine-readable reason for a rejected order.
type RejectCode string

const (
	RejectNone              RejectCode = ""
	RejectUnknownSymbol     RejectCode = "unknown_symbol"
	RejectNotTrading        RejectCode = "not_trading"        // closed, break, or halted
	RejectAuctionLimitOnly  RejectCode = "auction_limit_only" // market order during a call auction
	RejectNoCancelWindow    RejectCode = "no_cancel_window"   // last minute of a call auction
	RejectPriceBand         RejectCode = "price_out_of_band"  // outside RP ± limit (价格笼子)
	RejectTick              RejectCode = "invalid_tick"
	RejectQty               RejectCode = "invalid_qty"
	RejectMaxOrderQty       RejectCode = "max_order_qty" // single order cap (500 / 300 for grade B)
	RejectPositionCap       RejectCode = "position_cap"  // 900 shares per account
	RejectInsufficientFunds RejectCode = "insufficient_funds"
	RejectInsufficientPos   RejectCode = "insufficient_position"
	RejectRateLimit         RejectCode = "rate_limit"
	RejectSelfTrade         RejectCode = "self_trade"
	RejectRestricted        RejectCode = "restricted_account" // conflict-of-interest list or risk action
	RejectDuplicate         RejectCode = "duplicate_cl_ord_id"
	RejectNoLiquidity       RejectCode = "no_liquidity" // market order against an empty book
)

// CancelReason says why an open order left the book without a full fill.
type CancelReason string

const (
	CancelByUser      CancelReason = "user"
	CancelByHalt      CancelReason = "halt"        // all resting orders are voided on halt (doc 2.4)
	CancelSessionEnd  CancelReason = "session_end" // orders do not carry over between sessions
	CancelByRisk      CancelReason = "risk"
	CancelBandChanged CancelReason = "band_changed" // auto-relist price outside the new band
)

type OrderID uint64
type TradeID uint64

// NewOrderRequest is what a client submits (REST POST /orders).
type NewOrderRequest struct {
	ClOrdID    string     `json:"cl_ord_id"` // client-unique idempotency key per account
	AccountID  AccountID  `json:"-"`         // from auth, never from the body
	Symbol     SymbolCode `json:"symbol"`
	Side       Side       `json:"side"`
	Type       OrderType  `json:"type"`
	Price      Cents      `json:"price"` // required for limit; ignored for market
	Qty        Qty        `json:"qty"`
	AutoRelist bool       `json:"auto_relist"` // re-submit after a halt if still inside the new band
}

type Order struct {
	ID           OrderID      `json:"id,string"`
	ClOrdID      string       `json:"cl_ord_id"`
	AccountID    AccountID    `json:"account_id"`
	Symbol       SymbolCode   `json:"symbol"`
	Side         Side         `json:"side"`
	Type         OrderType    `json:"type"`
	Price        Cents        `json:"price"` // limit price; for market orders the protection price actually used
	Qty          Qty          `json:"qty"`
	Filled       Qty          `json:"filled"`
	FilledAmount Cents        `json:"filled_amount"` // Σ price×qty of fills; avg = filled_amount / filled
	Fee          Cents        `json:"fee"`
	Status       OrderStatus  `json:"status"`
	RejectCode   RejectCode   `json:"reject_code,omitempty"`
	RejectDetail string       `json:"reject_detail,omitempty"` // human-readable, shown to the user
	CancelReason CancelReason `json:"cancel_reason,omitempty"`
	AutoRelist   bool         `json:"auto_relist"`
	TradingDay   string       `json:"trading_day"` // YYYY-MM-DD, Asia/Shanghai
	Session      SessionKind  `json:"session"`
	CreatedAt    TS           `json:"created_at"`
	UpdatedAt    TS           `json:"updated_at"`
}

func (o Order) Remaining() Qty { return o.Qty - o.Filled }

// TradeKind distinguishes continuous matching from single-price auction fills.
type TradeKind string

const (
	TradeContinuous TradeKind = "continuous"
	TradeAuction    TradeKind = "auction"
)

// Trade is an immutable fact. Never updated or deleted (doc 8.5).
type Trade struct {
	ID            TradeID     `json:"id,string"`
	Symbol        SymbolCode  `json:"symbol"`
	Price         Cents       `json:"price"`
	Qty           Qty         `json:"qty"`
	TakerSide     Side        `json:"taker_side"` // for auction trades: "buy" by convention
	Kind          TradeKind   `json:"kind"`
	TradingDay    string      `json:"trading_day"`
	Session       SessionKind `json:"session"`
	TS            TS          `json:"ts"`
	BuyOrderID    OrderID     `json:"buy_order_id,string"`
	SellOrderID   OrderID     `json:"sell_order_id,string"`
	BuyAccountID  AccountID   `json:"-"` // private; never sent on public channels
	SellAccountID AccountID   `json:"-"`
}

// Level is one aggregated price level of the book.
type Level struct {
	Price  Cents `json:"price"`
	Qty    Qty   `json:"qty"`
	Orders int   `json:"orders"`
}

// DepthSnapshot is the top N levels. Bids are sorted high→low, asks low→high.
type DepthSnapshot struct {
	Symbol SymbolCode `json:"symbol"`
	Seq    uint64     `json:"seq"`
	TS     TS         `json:"ts"`
	Bids   []Level    `json:"bids"`
	Asks   []Level    `json:"asks"`
	// During a call auction the book is crossed; these give the indicative
	// uncrossing price and volume instead (zero outside auctions).
	IndicativePrice Cents `json:"indicative_price"`
	IndicativeQty   Qty   `json:"indicative_qty"`
}

// Kline is one OHLCV bar. Interval is one of 1m, 5m, 15m, 1h, 1d.
type Kline struct {
	Symbol    SymbolCode `json:"symbol"`
	Interval  string     `json:"interval"`
	Time      TS         `json:"time"` // bar open time
	Open      Cents      `json:"open"`
	High      Cents      `json:"high"`
	Low       Cents      `json:"low"`
	Close     Cents      `json:"close"`
	Volume    Qty        `json:"volume"`
	Turnover  Cents      `json:"turnover"`
	Simulated bool       `json:"simulated"` // true for backfilled model bars; UI must label them (doc 11)
}

// Ticker is the per-symbol summary used by lists and the page header.
type Ticker struct {
	Symbol     SymbolCode `json:"symbol"`
	Last       Cents      `json:"last"`
	PrevClose  Cents      `json:"prev_close"`
	Open       Cents      `json:"open"`
	High       Cents      `json:"high"`
	Low        Cents      `json:"low"`
	Volume     Qty        `json:"volume"`
	Turnover   Cents      `json:"turnover"`
	TradeCount int        `json:"trade_count"`
	BestBid    Cents      `json:"best_bid"`
	BestAsk    Cents      `json:"best_ask"`
	// Change is measured against RP of the current session (doc 3.8: limits are relative to RP).
	ChangePct    float64 `json:"change_pct"`
	TurnoverRate float64 `json:"turnover_rate"` // volume / float_shares
	TS           TS      `json:"ts"`
}

// OrderPreview is the no-commitment estimate shown before an order is sent.
type OrderPreview struct {
	WouldReject    RejectCode `json:"would_reject"`
	RejectDetail   string     `json:"reject_detail"`
	EstFillQty     Qty        `json:"est_fill_qty"`
	EstAvgPrice    Cents      `json:"est_avg_price"`
	EstSlippagePct float64    `json:"est_slippage_pct"`
	EstFee         Cents      `json:"est_fee"`
	LevelsConsumed int        `json:"levels_consumed"`
}

// Fill is one account's side of a trade (GET /api/v1/fills).
type Fill struct {
	TradeID   TradeID    `json:"trade_id,string"`
	OrderID   OrderID    `json:"order_id,string"`
	Symbol    SymbolCode `json:"symbol"`
	Side      Side       `json:"side"`
	Price     Cents      `json:"price"`
	Qty       Qty        `json:"qty"`
	Fee       Cents      `json:"fee"`
	Liquidity string     `json:"liquidity"` // maker | taker | auction
	TS        TS         `json:"ts"`
}
