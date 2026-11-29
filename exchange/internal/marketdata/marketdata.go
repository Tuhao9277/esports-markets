// Package marketdata builds the public read model (ticker, depth, ticks,
// klines) from bus events and serves the market REST paths and the WebSocket
// hub.
//
// Contract: consumes EventOrder/EventTrade/EventDepth/EventState/EventRP/
// EventAlert; publishes EventTicker and EventKline; implements
// ports.MarketData; serves the market tag of contracts/openapi.yaml and every
// channel of contracts/ws.md; owns the klines table of contracts/db/schema.sql.
//
// It only reads what the engine publishes and never changes trading state.
package marketdata

import (
	"context"
	"log"
	"net/http"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"esm/exchange/internal/clock"
	"esm/exchange/internal/config"
	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

const (
	// busBuffer is generous because a dropped subscription loses ticks that
	// cannot be rebuilt from snapshots.
	busBuffer = 16384
	// maxBatch bounds how many queued events share one database transaction.
	maxBatch = 512
	// pushInterval is the aggregation window of the ticker, depth and kline
	// channels (contracts/ws.md, doc 8.3).
	pushInterval = 500 * time.Millisecond
	// maxTrades is the in-memory tick tail per symbol; the trades endpoint
	// serves at most 500.
	maxTrades = 1000
	// tailKeep and pruneEvery bound the persisted tick tail.
	tailKeep    = 2000
	pruneEvery  = 5000
	depthLevels = 10
)

type Service struct {
	deps  ports.Deps
	clock ports.Clock
	cfg   *config.Config
	store *store

	events <-chan types.Event
	cancel func()

	// mu guards everything below. The event loop is the only writer of the
	// read model; HTTP handlers, WebSocket readers and ports callers read.
	mu            sync.RWMutex
	syms          map[types.SymbolCode]*symbol
	pendingBars   map[barKey]types.Kline // changed bars not yet in the database
	pendingTrades []types.Trade
	sincePrune    int
	persistGen    uint64        // bumps when a batch leaves pendingBars
	outbox        []types.Event // ticker/kline events to publish after unlocking
	hub           hub
	stopOnce      sync.Once
}

// New is the only constructor cmd/exchange calls. It subscribes to the bus
// immediately, so events published before Run starts are queued, not lost.
func New(deps ports.Deps) *Service {
	s := &Service{
		deps:        deps,
		clock:       deps.Clock,
		syms:        map[types.SymbolCode]*symbol{},
		pendingBars: map[barKey]types.Kline{},
		hub:         newHub(),
	}
	if s.clock == nil {
		s.clock = clock.Real{}
	}
	if deps.ConfigDir != "" {
		cfg, err := config.Load(deps.ConfigDir)
		if err != nil {
			log.Printf("marketdata: config: %v (turnover rate and fill fees will be zero)", err)
		} else {
			s.cfg = cfg
		}
	}
	if deps.DB == nil {
		log.Printf("marketdata: Deps.DB is not set; klines are kept in the module's own database")
	}
	dir := ""
	if deps.DataDir != "" {
		dir = filepath.Join(deps.DataDir, "marketdata")
	}
	st, err := openStore(deps.DB, dir)
	if err != nil {
		log.Printf("marketdata: open %s: %v; restart state will not be persisted", dir, err)
		if st, err = openStore(deps.DB, ""); err != nil {
			panic("marketdata: cannot open an in-memory database: " + err.Error())
		}
	}
	s.store = st

	s.restore()
	if s.cfg != nil {
		for _, sym := range s.cfg.Symbols {
			s.symLocked(sym.Code)
		}
	}
	s.subscribe()
	return s
}

func (s *Service) Name() string { return "marketdata" }

func (s *Service) subscribe() {
	if s.deps.Bus == nil {
		return
	}
	s.events, s.cancel = s.deps.Bus.Subscribe("marketdata", busBuffer,
		types.EventOrder, types.EventTrade, types.EventDepth, types.EventState, types.EventRP, types.EventAlert)
}

// restore rebuilds the per-symbol summary from the sidecar and the klines
// table. Depth and state are not persisted: they come from the engine.
func (s *Service) restore() {
	states, err := s.store.states()
	if err != nil {
		log.Printf("marketdata: restore: %v", err)
		return
	}
	for _, st := range states {
		sym := s.symLocked(st.Symbol)
		sym.lastTradeID, sym.lastTradeTS = st.LastTradeID, st.LastTradeTS
		sym.last, sym.prevClose = st.Last, st.PrevClose
		sym.day, sym.tradeCount = st.TradingDay, st.TradeCount
		sym.tickerTS = st.LastTradeTS
		if start, ok := dayStart(st.TradingDay); ok {
			day, found, err := s.store.realBar(barKey{st.Symbol, interval1d, start})
			if err != nil {
				log.Printf("marketdata: restore %s: %v", st.Symbol, err)
			}
			if found {
				sym.open, sym.high, sym.low = day.Open, day.High, day.Low
				sym.volume, sym.turnover = day.Volume, day.Turnover
			}
		}
		if err := s.store.pruneTrades(st.Symbol, tailKeep); err != nil {
			log.Printf("marketdata: prune %s: %v", st.Symbol, err)
		}
		if sym.trades, err = s.store.recentTrades(st.Symbol, maxTrades); err != nil {
			log.Printf("marketdata: restore %s: %v", st.Symbol, err)
		}
	}
}

// Run consumes bus events until ctx is done.
func (s *Service) Run(ctx context.Context) error {
	s.importBackfill()
	s.syncFromMarket(false)
	tick := s.clock.After(pushInterval)
	for {
		select {
		case <-ctx.Done():
			s.shutdown()
			return nil
		case e, ok := <-s.events:
			if !ok {
				s.resync()
				continue
			}
			batch := []types.Event{e}
			open := true
			for open && len(batch) < maxBatch {
				select {
				case next, more := <-s.events:
					if !more {
						open = false
						break
					}
					batch = append(batch, next)
				default:
					open = false
				}
			}
			s.applyBatch(batch)
		case <-tick:
			s.flushPush()
			tick = s.clock.After(pushInterval)
		}
	}
}

// applyBatch folds events into the read model, pushes the real-time channels
// and persists what changed.
func (s *Service) applyBatch(batch []types.Event) {
	s.mu.Lock()
	for _, e := range batch {
		s.applyLocked(e)
	}
	s.mu.Unlock()
	s.publishOutbox()
	s.persist()
}

// persist writes pending bars, ticks and watermarks. Only the event loop
// calls it, so nothing is added to the pending sets between the copy and the
// clear; on failure they are kept and retried with the next batch.
func (s *Service) persist() {
	s.mu.RLock()
	bars := make([]types.Kline, 0, len(s.pendingBars))
	for _, k := range s.pendingBars {
		bars = append(bars, k)
	}
	trades := s.pendingTrades
	var states []symbolState
	var dirty []*symbol
	for _, sym := range s.syms {
		if sym.stateDirty {
			states = append(states, sym.persisted())
			dirty = append(dirty, sym)
		}
	}
	s.mu.RUnlock()

	if err := s.store.saveBatch(bars, trades, states); err != nil {
		log.Printf("marketdata: persist %d bars, %d trades: %v", len(bars), len(trades), err)
		return
	}
	s.mu.Lock()
	clear(s.pendingBars)
	s.pendingTrades = nil
	s.persistGen++
	for _, sym := range dirty {
		sym.stateDirty = false
	}
	s.sincePrune += len(trades)
	prune := s.sincePrune >= pruneEvery
	if prune {
		s.sincePrune = 0
	}
	s.mu.Unlock()
	if prune {
		for _, st := range states {
			if err := s.store.pruneTrades(st.Symbol, tailKeep); err != nil {
				log.Printf("marketdata: prune %s: %v", st.Symbol, err)
			}
		}
	}
}

// flushPush sends the aggregated channels: whatever changed since the last
// tick goes out once.
func (s *Service) flushPush() {
	s.mu.Lock()
	for _, sym := range s.syms {
		if sym.depthDirty {
			sym.depthDirty = false
			s.broadcastLocked(chanName(chDepth, sym.code, ""), msgUpdate, sym.depth.Seq, sym.depth)
		}
		if sym.tickerDirty {
			sym.tickerDirty = false
			tk := s.tickerLocked(sym)
			s.broadcastLocked(chanName(chTicker, sym.code, ""), msgUpdate, sym.lastSeq, tk)
			s.outbox = append(s.outbox, types.Event{Type: types.EventTicker, Symbol: sym.code, Seq: sym.lastSeq, TS: s.now(), Payload: tk})
		}
		for _, iv := range intervals {
			if sym.klineDirty[iv] {
				sym.klineDirty[iv] = false
				s.pushKlineLocked(sym, *sym.bars[iv])
			}
		}
	}
	s.mu.Unlock()
	s.publishOutbox()
}

func (s *Service) pushKlineLocked(sym *symbol, k types.Kline) {
	s.broadcastLocked(chanName(chKline, sym.code, k.Interval), msgUpdate, sym.lastSeq, k)
	s.outbox = append(s.outbox, types.Event{Type: types.EventKline, Symbol: sym.code, Seq: sym.lastSeq, TS: s.now(), Payload: k})
}

func (s *Service) publishOutbox() {
	s.mu.Lock()
	out := s.outbox
	s.outbox = nil
	s.mu.Unlock()
	if s.deps.Bus == nil {
		return
	}
	for _, e := range out {
		s.deps.Bus.Publish(e)
	}
}

// resync runs after the bus dropped this subscriber for falling behind.
// Events were lost, so depth and state are re-read from the engine and every
// connected client gets a snapshot. Lost ticks cannot be recovered here.
func (s *Service) resync() {
	log.Printf("marketdata: bus subscription dropped; resubscribing and resetting clients")
	s.subscribe()
	s.syncFromMarket(true)
	s.mu.Lock()
	for _, sym := range s.syms {
		sym.ring, sym.ringFloor = nil, 0
		sym.depthDirty, sym.tickerDirty = false, false
		for _, kind := range []string{chTicker, chDepth, chTrade, chState} {
			ch := chanName(kind, sym.code, "")
			for c := range s.hub.subs[ch] {
				s.snapshotLocked(c, sym, kind)
			}
		}
	}
	s.mu.Unlock()
}

// syncFromMarket seeds symbols, state and depth from the engine's
// authoritative read side, when it is wired. Without force it only fills
// what no event has provided yet.
func (s *Service) syncFromMarket(force bool) {
	m := s.deps.Market
	if m == nil {
		return
	}
	for _, stock := range m.Stocks() {
		state, hasState := m.State(stock.Code)
		depth, hasDepth := m.Depth(stock.Code, depthLevels)
		s.mu.Lock()
		sym := s.symLocked(stock.Code)
		sym.floatShares = stock.FloatShares
		if hasState && (force || !sym.hasState) {
			s.setStateLocked(sym, state)
		}
		if hasDepth && (force || !sym.hasDepth) {
			s.setDepthLocked(sym, depth)
		}
		s.mu.Unlock()
	}
}

func (s *Service) shutdown() {
	s.stopOnce.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		s.persist()
		s.mu.Lock()
		for c := range s.hub.clients {
			s.dropLocked(c)
		}
		s.mu.Unlock()
		if err := s.store.close(); err != nil {
			log.Printf("marketdata: close: %v", err)
		}
	})
}

func (s *Service) now() types.TS { return types.TS(s.clock.Now().UnixMilli()) }

// symLocked returns the read model of a symbol, creating it on first sight.
func (s *Service) symLocked(code types.SymbolCode) *symbol {
	sym := s.syms[code]
	if sym == nil {
		sym = newSymbol(code)
		if s.cfg != nil {
			sym.floatShares = s.cfg.Market.StockDefaults.FloatShares
		}
		s.syms[code] = sym
	}
	return sym
}

// known reports whether a code is a listed symbol: in /config, announced by
// the engine, or seen on the bus.
func (s *Service) known(code types.SymbolCode) bool {
	s.mu.RLock()
	_, ok := s.syms[code]
	s.mu.RUnlock()
	if ok || s.deps.Market == nil {
		return ok
	}
	stock, ok := s.deps.Market.Stock(code)
	if ok {
		s.mu.Lock()
		s.symLocked(code).floatShares = stock.FloatShares
		s.mu.Unlock()
	}
	return ok
}

// ---- ports.MarketData ----

func (s *Service) Ticker(code types.SymbolCode) (types.Ticker, bool) {
	if !s.known(code) {
		return types.Ticker{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tickerLocked(s.syms[code]), true
}

// Tickers returns every known symbol, ordered by code.
func (s *Service) Tickers() []types.Ticker {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]types.Ticker, 0, len(s.syms))
	for _, sym := range s.syms {
		out = append(out, s.tickerLocked(sym))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Symbol < out[j].Symbol })
	return out
}

// Trades returns the latest ticks, newest first (the order of the REST
// endpoint). limit <= 0 means the default of 50.
func (s *Service) Trades(code types.SymbolCode, limit int) []types.Trade {
	if limit <= 0 {
		limit = defaultLimit
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	sym := s.syms[code]
	if sym == nil {
		return []types.Trade{}
	}
	tail := sym.tail(limit)
	out := make([]types.Trade, len(tail))
	for i, t := range tail {
		out[len(tail)-1-i] = t
	}
	return out
}

// Klines returns bars in ascending time with from <= time <= to (0 means
// unbounded). When more than limit bars match, it keeps the latest ones,
// except that a query with only from pages forward from it. limit <= 0 means
// the default of 500; the maximum is 2000.
func (s *Service) Klines(code types.SymbolCode, interval string, from, to types.TS, limit int) []types.Kline {
	if !validInterval(interval) {
		return []types.Kline{}
	}
	if limit <= 0 {
		limit = defaultKlineLimit
	}
	if limit > maxKlineLimit {
		limit = maxKlineLimit
	}
	fromHead := from > 0 && to <= 0
	var bars []types.Kline
	var pending []types.Kline
	// The query runs without the lock. If a batch is committed in between,
	// persistGen changes and the query is repeated so the result cannot miss
	// a bar that left memory just before it reached the database.
	for attempt := 0; ; attempt++ {
		s.mu.RLock()
		gen := s.persistGen
		s.mu.RUnlock()
		var err error
		bars, err = s.store.klines(code, interval, from, to, limit, fromHead)
		if err != nil {
			log.Printf("marketdata: klines %s %s: %v", code, interval, err)
		}
		s.mu.RLock()
		stable := s.persistGen == gen
		pending = pending[:0]
		for key, k := range s.pendingBars {
			if key.symbol == code && key.interval == interval && k.Time >= from && (to <= 0 || k.Time <= to) {
				pending = append(pending, k)
			}
		}
		s.mu.RUnlock()
		if stable || attempt == 4 {
			break
		}
	}
	byTime := map[types.TS]int{}
	for i, k := range bars {
		byTime[k.Time] = i
	}
	added := false
	for _, k := range pending {
		if i, ok := byTime[k.Time]; ok {
			bars[i] = k
		} else {
			bars = append(bars, k)
			added = true
		}
	}
	if added {
		sort.Slice(bars, func(i, j int) bool { return bars[i].Time < bars[j].Time })
		if len(bars) > limit {
			if fromHead {
				bars = bars[:limit]
			} else {
				bars = bars[len(bars)-limit:]
			}
		}
	}
	if bars == nil {
		bars = []types.Kline{}
	}
	return bars
}

// Routes registers the market group of contracts/openapi.yaml and /ws. Every
// other path belongs to another module.
func (s *Service) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/symbols/{code}/depth", s.handleDepth)
	mux.HandleFunc("GET /api/v1/symbols/{code}/trades", s.handleTrades)
	mux.HandleFunc("GET /api/v1/symbols/{code}/klines", s.handleKlines)
	mux.HandleFunc("GET /api/v1/tickers", s.handleTickers)
	mux.HandleFunc("GET /ws", s.handleWS)
}

var (
	_ ports.Module     = (*Service)(nil)
	_ ports.MarketData = (*Service)(nil)
)
