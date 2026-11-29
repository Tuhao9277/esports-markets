package types

type Account struct {
	ID        AccountID `json:"id"`
	Nickname  string    `json:"nickname"`
	Kind      string    `json:"kind"`   // user | mm | reserve | issuer | system
	Status    string    `json:"status"` // active | restricted | frozen
	Cash      Cents     `json:"cash"`   // total, including frozen
	Frozen    Cents     `json:"frozen"` // reserved by open buy orders
	CreatedAt TS        `json:"created_at"`
}

func (a Account) Available() Cents { return a.Cash - a.Frozen }

type Position struct {
	AccountID AccountID  `json:"account_id"`
	Symbol    SymbolCode `json:"symbol"`
	Qty       Qty        `json:"qty"`    // total, including frozen
	Frozen    Qty        `json:"frozen"` // reserved by open sell orders
	// CostAmount is the total cost of the current holding in cents;
	// avg_cost = cost_amount / qty. Realized P&L uses moving average cost.
	CostAmount  Cents `json:"cost_amount"`
	RealizedPnL Cents `json:"realized_pnl"`
}

// LedgerEntry is one leg of a double-entry posting (table ledger_entries).
// Entries sharing a TxID must sum to zero per asset.
type LedgerEntry struct {
	ID           uint64    `json:"id,string"`
	TxID         uint64    `json:"tx_id,string"`
	AccountID    AccountID `json:"account_id"`
	Asset        string    `json:"asset"`  // "POINTS" or a symbol code
	Amount       int64     `json:"amount"` // signed; cents for POINTS, shares for stocks
	BalanceAfter int64     `json:"balance_after"`
	RefType      string    `json:"ref_type"` // trade | fee | grant | rebate | reserve_transfer | listing | delisting
	RefID        string    `json:"ref_id"`
	TS           TS        `json:"ts"`
}
