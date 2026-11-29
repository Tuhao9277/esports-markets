package marketdata

import (
	"encoding/json"
	"log"
	"math"

	"esm/exchange/pkg/types"
)

// ringSize is how many engine events per symbol are kept for WebSocket
// resync (contracts/ws.md 断线重连).
const ringSize = 1000

// ringEvent is one cached engine event. Depth events keep no payload: a
// resync sends the current book, which supersedes every missed one.
type ringEvent struct {
	seq     uint64
	typ     types.EventType
	payload any
}

// symbol is the read model of one stock.
type symbol struct {
	code        types.SymbolCode
	floatShares types.Qty

	// lastSeq follows the engine's per-symbol sequence.
	lastSeq uint64
	ring    []ringEvent
	// ringFloor is the lowest client seq the ring can resync from: every
	// engine event after it is still cached.
	ringFloor uint64

	hasState bool
	state    types.SymbolState
	hasRP    bool
	rp       types.ReferencePrice
	hasDepth bool
	depth    types.DepthSnapshot

	// trades is the tick tail, oldest first.
	trades []types.Trade

	// Summary of the current trading day (both sessions, like the 1d bar).
	day        string
	open       types.Cents
	high       types.Cents
	low        types.Cents
	volume     types.Qty
	turnover   types.Cents
	tradeCount int
	// last is the latest trade price ever seen; it carries across days.
	last types.Cents
	// prevClose is the fallback used until the engine publishes a state.
	prevClose types.Cents
	tickerTS  types.TS

	// Watermark against trades replayed after a restart.
	lastTradeID types.TradeID
	lastTradeTS types.TS

	// bars holds the bar currently being built for each interval.
	bars map[string]*types.Kline
	// built keeps every bar of this process so a reconnect can be caught up
	// without reading the database while the hub lock is held.
	built map[barKey]types.Kline

	depthDirty  bool
	tickerDirty bool
	klineDirty  map[string]bool
	stateDirty  bool // sidecar row needs writing
}

func newSymbol(code types.SymbolCode) *symbol {
	return &symbol{
		code:       code,
		depth:      emptyDepth(code),
		bars:       map[string]*types.Kline{},
		built:      map[barKey]types.Kline{},
		klineDirty: map[string]bool{},
	}
}

func emptyDepth(code types.SymbolCode) types.DepthSnapshot {
	return types.DepthSnapshot{Symbol: code, Bids: []types.Level{}, Asks: []types.Level{}}
}

func (sym *symbol) persisted() symbolState {
	return symbolState{
		Symbol: sym.code, LastTradeID: sym.lastTradeID, LastTradeTS: sym.lastTradeTS,
		Last: sym.last, PrevClose: sym.prevClose, TradingDay: sym.day, TradeCount: sym.tradeCount,
	}
}

// tail returns the newest n ticks, oldest first.
func (sym *symbol) tail(n int) []types.Trade {
	if n > len(sym.trades) {
		n = len(sym.trades)
	}
	return sym.trades[len(sym.trades)-n:]
}

// rollDay starts the summary of a new trading day.
func (sym *symbol) rollDay(day string) {
	if sym.last > 0 {
		sym.prevClose = sym.last
	}
	sym.day = day
	sym.open, sym.high, sym.low = 0, 0, 0
	sym.volume, sym.turnover, sym.tradeCount = 0, 0, 0
	sym.stateDirty = true
}

// noteSeq records an engine event for resync. A sequence that does not move
// forward means the engine restarted its numbering, so the cache is void.
func (sym *symbol) noteSeq(e types.Event, payload any) {
	if e.Seq == 0 {
		return
	}
	if e.Seq <= sym.lastSeq {
		sym.ring = nil
	}
	sym.lastSeq = e.Seq
	if len(sym.ring) == 0 {
		sym.ringFloor = e.Seq
	}
	sym.ring = append(sym.ring, ringEvent{seq: e.Seq, typ: e.Type, payload: payload})
	if len(sym.ring) > ringSize {
		sym.ringFloor = sym.ring[0].seq
		sym.ring = sym.ring[1:]
	}
}

// replayed reports whether a trade was already counted before a restart: the
// engine published it again, so its id and time are at or below the
// watermark. An id that went backwards with a later time is a renumbered
// engine, and the trade is new.
func (sym *symbol) replayed(t types.Trade) bool {
	return t.ID != 0 && t.ID <= sym.lastTradeID && t.TS <= sym.lastTradeTS
}

// covers reports whether a client that has everything up to seq can be
// caught up from the ring alone.
func (sym *symbol) covers(seq uint64) bool {
	return len(sym.ring) > 0 && seq >= sym.ringFloor && seq <= sym.lastSeq
}

// refPrice is what change_pct is measured against: RP of the current session
// (doc 3.8). The engine's state is authoritative; a published RP is used
// before the first state arrives, or when it corrects the session the state
// is already in.
func (sym *symbol) refPrice() types.Cents {
	if !sym.hasState || sym.state.RP <= 0 {
		if sym.hasRP {
			return sym.rp.RP
		}
		return 0
	}
	if sym.hasRP && sym.rp.TradingDay == sym.state.TradingDay && sym.rp.Session == sym.state.Session &&
		sym.rp.PublishedAt > sym.state.TS {
		return sym.rp.RP
	}
	return sym.state.RP
}

func (s *Service) tickerLocked(sym *symbol) types.Ticker {
	t := types.Ticker{
		Symbol: sym.code, Last: sym.last, PrevClose: sym.prevClose,
		Open: sym.open, High: sym.high, Low: sym.low,
		Volume: sym.volume, Turnover: sym.turnover, TradeCount: sym.tradeCount,
		TS: sym.tickerTS,
	}
	if sym.hasState {
		t.PrevClose = sym.state.PrevClose
		// Before the first trade this module has seen, show what the engine
		// reports: its last price, else the previous close.
		if t.Last == 0 {
			t.Last = sym.state.Last
		}
		if t.Last == 0 {
			t.Last = sym.state.PrevClose
		}
	}
	if len(sym.depth.Bids) > 0 {
		t.BestBid = sym.depth.Bids[0].Price
	}
	if len(sym.depth.Asks) > 0 {
		t.BestAsk = sym.depth.Asks[0].Price
	}
	if ref := sym.refPrice(); ref > 0 && t.Last > 0 {
		t.ChangePct = roundTo(float64(t.Last-ref)/float64(ref)*100, 2)
	}
	if sym.floatShares > 0 {
		t.TurnoverRate = roundTo(float64(sym.volume)/float64(sym.floatShares), 6)
	}
	return t
}

func roundTo(v float64, decimals int) float64 {
	p := math.Pow10(decimals)
	return math.Round(v*p) / p
}

// applyLocked routes one bus event into the read model.
func (s *Service) applyLocked(e types.Event) {
	switch e.Type {
	case types.EventTrade:
		t, ok := decode[types.Trade](e.Payload)
		if sym := s.target(e, t.Symbol, ok); sym != nil {
			t.Symbol = sym.code
			if t.TS == 0 {
				t.TS = e.TS
			}
			if sym.replayed(t) {
				break
			}
			sym.noteSeq(e, t)
			s.applyTradeLocked(sym, t)
		}
	case types.EventDepth:
		d, ok := decode[types.DepthSnapshot](e.Payload)
		if sym := s.target(e, d.Symbol, ok); sym != nil {
			if d.Seq == 0 {
				d.Seq = e.Seq
			}
			if d.TS == 0 {
				d.TS = e.TS
			}
			sym.noteSeq(e, nil)
			s.setDepthLocked(sym, d)
		}
	case types.EventState:
		st, ok := decode[types.SymbolState](e.Payload)
		if sym := s.target(e, st.Symbol, ok); sym != nil {
			if st.TS == 0 {
				st.TS = e.TS
			}
			sym.noteSeq(e, st)
			s.setStateLocked(sym, st)
			if s.deps.Market != nil {
				if stock, ok := s.deps.Market.Stock(sym.code); ok {
					sym.floatShares = stock.FloatShares
				}
			}
			s.broadcastLocked(chanName(chState, sym.code, ""), msgUpdate, sym.lastSeq, sym.state)
		}
	case types.EventOrder:
		o, ok := decode[types.Order](e.Payload)
		if sym := s.target(e, o.Symbol, ok); sym != nil {
			o.Symbol = sym.code
			sym.noteSeq(e, o)
			s.sendAccountLocked(o.AccountID, chOrders, sym.lastSeq, o)
		}
	case types.EventRP:
		rp, ok := decode[types.ReferencePrice](e.Payload)
		if sym := s.target(e, rp.Symbol, ok); sym != nil {
			sym.rp, sym.hasRP = rp, true
			s.touchTicker(sym, e.TS)
		}
	case types.EventAlert:
		a, ok := decode[types.Alert](e.Payload)
		if sym := s.target(e, a.Symbol, ok); sym != nil {
			a.Symbol = sym.code
			seq := e.Seq
			if seq == 0 {
				seq = sym.lastSeq
			}
			s.broadcastLocked(chanName(chAlert, sym.code, ""), msgUpdate, seq, a)
		}
	}
}

// target resolves the symbol an event is about, from the envelope or the payload.
func (s *Service) target(e types.Event, fromPayload types.SymbolCode, decoded bool) *symbol {
	if !decoded {
		log.Printf("marketdata: %s event with unexpected payload %T ignored", e.Type, e.Payload)
		return nil
	}
	code := e.Symbol
	if code == "" {
		code = fromPayload
	}
	if code == "" {
		log.Printf("marketdata: %s event without a symbol ignored", e.Type)
		return nil
	}
	return s.symLocked(code)
}

func (s *Service) touchTicker(sym *symbol, ts types.TS) {
	if ts == 0 {
		ts = s.now()
	}
	if ts > sym.tickerTS {
		sym.tickerTS = ts
	}
	sym.tickerDirty = true
}

func (s *Service) applyTradeLocked(sym *symbol, t types.Trade) {
	if t.Price <= 0 || t.Qty <= 0 {
		log.Printf("marketdata: trade %d of %s with price %d qty %d ignored", t.ID, sym.code, t.Price, t.Qty)
		return
	}
	day := t.TradingDay
	if _, ok := dayStart(day); !ok {
		day = dayOf(t.TS)
	}
	if day > sym.day {
		sym.rollDay(day)
	}
	if day == sym.day {
		if sym.tradeCount == 0 {
			sym.open, sym.high, sym.low = t.Price, t.Price, t.Price
		}
		sym.high = max(sym.high, t.Price)
		sym.low = min(sym.low, t.Price)
		sym.volume += t.Qty
		sym.turnover += types.Amount(t.Price, t.Qty)
		sym.tradeCount++
		sym.last = t.Price
		s.touchTicker(sym, t.TS)
	}
	sym.lastTradeID, sym.lastTradeTS = t.ID, t.TS
	sym.stateDirty = true

	for _, iv := range intervals {
		bar, current := s.barLocked(sym, iv, bucketStart(iv, t.TS, day))
		addTrade(bar, t)
		s.pendingBars[keyOf(*bar)] = *bar
		sym.built[keyOf(*bar)] = *bar
		if current {
			sym.klineDirty[iv] = true
		} else {
			s.pushKlineLocked(sym, *bar)
		}
	}

	seq := sym.lastSeq
	s.sendFillsLocked(t, seq)
	// Account ids are private; nothing public keeps them.
	t.BuyAccountID, t.SellAccountID = "", ""
	sym.trades = append(sym.trades, t)
	if len(sym.trades) > 2*maxTrades {
		sym.trades = append([]types.Trade(nil), sym.trades[len(sym.trades)-maxTrades:]...)
	}
	s.pendingTrades = append(s.pendingTrades, t)
	s.broadcastLocked(chanName(chTrade, sym.code, ""), msgUpdate, seq, t)
}

// barByKeyLocked reads one bar from memory or the database.
func (s *Service) barByKeyLocked(sym *symbol, key barKey) (types.Kline, bool) {
	if k, ok := sym.built[key]; ok {
		return k, true
	}
	if k, ok := s.pendingBars[key]; ok {
		return k, true
	}
	if cur := sym.bars[key.interval]; cur != nil && cur.Time == key.time {
		return *cur, true
	}
	return types.Kline{}, false
}

// barLocked returns the bar that opens at start and whether it is the
// current one. A bar that already exists (restart, or a trade arriving after
// its bar closed) is continued; a simulated bar is not, real trades replace it.
func (s *Service) barLocked(sym *symbol, iv string, start types.TS) (*types.Kline, bool) {
	cur := sym.bars[iv]
	if cur != nil && cur.Time == start {
		return cur, true
	}
	key := barKey{sym.code, iv, start}
	bar, ok := s.pendingBars[key]
	if !ok {
		var err error
		if bar, ok, err = s.store.realBar(key); err != nil {
			log.Printf("marketdata: load bar %s %s: %v", sym.code, iv, err)
		}
	}
	if !ok {
		bar = types.Kline{Symbol: sym.code, Interval: iv, Time: start}
	}
	if cur != nil && start < cur.Time {
		return &bar, false
	}
	if cur != nil && sym.klineDirty[iv] {
		// The bar that just closed gets its final update before the new one starts.
		sym.klineDirty[iv] = false
		s.pushKlineLocked(sym, *cur)
	}
	sym.bars[iv] = &bar
	return &bar, true
}

func (s *Service) setDepthLocked(sym *symbol, d types.DepthSnapshot) {
	d.Symbol = sym.code
	d.Bids, d.Asks = topLevels(d.Bids, depthLevels), topLevels(d.Asks, depthLevels)
	bestChanged := best(sym.depth.Bids) != best(d.Bids) || best(sym.depth.Asks) != best(d.Asks)
	sym.depth, sym.hasDepth = d, true
	sym.depthDirty = true
	if bestChanged {
		s.touchTicker(sym, d.TS)
	}
}

func (s *Service) setStateLocked(sym *symbol, st types.SymbolState) {
	st.Symbol = sym.code
	if st.TradingDay > sym.day {
		if _, ok := dayStart(st.TradingDay); ok {
			sym.rollDay(st.TradingDay)
		}
	}
	changed := !sym.hasState || st.RP != sym.state.RP || st.PrevClose != sym.state.PrevClose ||
		st.Last != sym.state.Last || st.TradingDay != sym.state.TradingDay || st.Session != sym.state.Session
	sym.state, sym.hasState = st, true
	if changed {
		s.touchTicker(sym, st.TS)
	}
}

func best(levels []types.Level) types.Cents {
	if len(levels) == 0 {
		return 0
	}
	return levels[0].Price
}

// topLevels returns at most n levels as a non-nil slice, so JSON shows [].
func topLevels(levels []types.Level, n int) []types.Level {
	if len(levels) > n {
		levels = levels[:n]
	}
	out := make([]types.Level, len(levels))
	copy(out, levels)
	return out
}

// decode accepts the payload as the Go value the in-process bus carries, a
// pointer to it, or JSON (what a Kafka consumer of the production profile
// would hand over).
func decode[T any](payload any) (T, bool) {
	switch v := payload.(type) {
	case T:
		return v, true
	case *T:
		if v != nil {
			return *v, true
		}
	case json.RawMessage:
		var out T
		return out, json.Unmarshal(v, &out) == nil
	case []byte:
		var out T
		return out, json.Unmarshal(v, &out) == nil
	case map[string]any:
		var out T
		b, err := json.Marshal(v)
		return out, err == nil && json.Unmarshal(b, &out) == nil
	}
	var zero T
	return zero, false
}
