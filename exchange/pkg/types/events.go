package types

// EventType names a bus topic. In the dev profile the bus is in-process; the
// names double as Kafka topic names for the production profile.
type EventType string

const (
	// Produced by the engine, per symbol, strictly ordered by Event.Seq.
	EventOrder EventType = "order" // payload Order: any status/fill change
	EventTrade EventType = "trade" // payload Trade
	EventDepth EventType = "depth" // payload DepthSnapshot (full top-10 after each change)
	EventState EventType = "state" // payload SymbolState

	// Produced by the session manager / internal API.
	EventRP    EventType = "rp"    // payload ReferencePrice
	EventHalt  EventType = "halt"  // payload HaltEvent (start and end)
	EventMatch EventType = "match" // payload Match (schedule upsert)

	// Produced by other modules.
	EventMMQuote EventType = "mm_quote" // payload MMQuote
	EventAlert   EventType = "alert"    // payload Alert
	EventKline   EventType = "kline"    // payload Kline (bar update, from marketdata)
	EventTicker  EventType = "ticker"   // payload Ticker (from marketdata)
)

// Event is the bus envelope.
//
// Seq is monotonically increasing per symbol for engine events (order, trade,
// depth, state) and is the resync key for WebSocket clients. Other producers
// leave it 0.
type Event struct {
	Type    EventType  `json:"type"`
	Symbol  SymbolCode `json:"symbol,omitempty"`
	Seq     uint64     `json:"seq"`
	TS      TS         `json:"ts"`
	Payload any        `json:"payload"`
}

// MMQuote is a snapshot of the market maker's two-sided quote (table mm_quotes).
type MMQuote struct {
	Symbol    SymbolCode `json:"symbol"`
	Bid       Cents      `json:"bid"`
	Ask       Cents      `json:"ask"`
	BidQty    Qty        `json:"bid_qty"`
	AskQty    Qty        `json:"ask_qty"`
	Inventory Qty        `json:"inventory"`
	Mode      string     `json:"mode"` // two_sided | reduce_only | protect | off
	TS        TS         `json:"ts"`
}

// Alert is one 异动 record (doc 4.5). Facts and Narrative are stored apart.
type Alert struct {
	ID        uint64     `json:"id,string"`
	Symbol    SymbolCode `json:"symbol"`
	Kind      string     `json:"kind"` // surge | plunge | volume | limit_lock | limit_break | book_shift | resume | block_trade
	TriggerAt TS         `json:"trigger_at"`
	// Facts is the FactCard: only structured, sourced values. See contracts/schemas/fact_card.schema.json.
	Facts map[string]any `json:"facts"`
	// Causes are the recalled candidates, at most three, highest confidence first.
	Causes []AlertCause `json:"causes"`
	// Narrative is filled from the slot template first, then optionally
	// replaced by the model version (NarrativeSource tells which).
	Narrative       string `json:"narrative"`
	NarrativeSource string `json:"narrative_source"` // template | model | fallback
	Confidence      string `json:"confidence"`       // high | medium | low
}

type AlertCause struct {
	ID         string  `json:"id"`
	Kind       string  `json:"kind"` // settlement | schedule | result | announcement | sector | community | mm_inventory | book
	Phrase     string  `json:"phrase"`
	Confidence float64 `json:"confidence"`
	SourceRef  string  `json:"source_ref"`
}
