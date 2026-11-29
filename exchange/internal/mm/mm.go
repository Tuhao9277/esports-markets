// Package mm: official market maker (Avellaneda-Stoikov quotes, inventory limits, reserve top-up), doc chapter 5.
//
// Contract: uses ports.MMClient (Deps.MM) and EventRP/EventState/EventTrade only; reads market_maker and the
// session times in config/market.json; writes the mm_quotes table and publishes EventMMQuote. Must not import
// anything that exposes match or settlement data (doc 5.4 信息隔离).
//
// Layout: params.go (config), model.go (quote formulas), book.go (per-symbol state and order reconciliation),
// closes.go (daily closes for σ), quotes.go (mm_quotes). Owner and scope: see docs/system-plan.md.
package mm

import (
	"context"
	"log"
	"net/http"
	"sort"
	"time"

	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

const (
	// tickInterval drives everything that changes with time alone: quote
	// lifetimes running out, the windows before a phase ends, T−t.
	tickInterval = time.Second
	busBuffer    = 4096
	// maxBatch bounds how many queued events are folded into one requote.
	maxBatch        = 256
	shutdownTimeout = 2 * time.Second
)

type Service struct {
	deps     ports.Deps
	mm       ports.MMClient
	p        *params
	cal      *calendar
	maxOrder types.Qty
	closes   *closeHistory
	quotes   *quoteStore
	initErr  error

	tick    time.Duration
	startMS int64
	seq     uint64
	books   map[types.SymbolCode]*book
	lastLog map[string]string

	// reconciled is notified after each symbol pass. Nil outside tests.
	reconciled chan types.SymbolCode
}

// New is the only constructor cmd/exchange calls.
func New(deps ports.Deps) *Service {
	s := &Service{
		deps:    deps,
		mm:      deps.MM,
		quotes:  &quoteStore{db: deps.DB},
		tick:    tickInterval,
		books:   map[types.SymbolCode]*book{},
		lastLog: map[string]string{},
	}
	if deps.Clock != nil {
		s.startMS = deps.Clock.Now().UnixMilli()
	}
	if deps.ConfigDir != "" {
		var err error
		s.p, s.cal, s.maxOrder, err = loadSettings(deps.ConfigDir)
		s.initErr = err
		if err != nil {
			return s
		}
		if s.closes, err = newCloseHistory(deps.DataDir, s.p.SigmaWindowDays); err != nil {
			log.Printf("mm: daily close history unavailable, volatility starts from the floor: %v", err)
		}
	}
	return s
}

func (s *Service) Name() string { return "mm" }

// Routes: the market maker has no path in contracts/openapi.yaml.
func (s *Service) Routes(mux *http.ServeMux) {}

func (s *Service) Run(ctx context.Context) error {
	if s.initErr != nil {
		return s.initErr
	}
	if s.mm == nil || s.deps.Bus == nil || s.deps.Clock == nil || s.p == nil {
		log.Printf("mm: no MMClient in deps, market maker is idle")
		<-ctx.Done()
		return nil
	}

	events, cancel := s.subscribe()
	defer func() { cancel() }()
	// Arm the tick before the first pass, so a test that advances the clock
	// the moment the first quote appears cannot slip in ahead of it.
	timer := s.deps.Clock.After(s.tick)
	s.reconcileAll(ctx)
	for {
		select {
		case <-ctx.Done():
			s.shutdown()
			return nil
		case e, ok := <-events:
			if !ok {
				// Dropped by the bus for falling behind: start over from the
				// exchange's snapshots, which reconcile always reads.
				log.Printf("mm: bus subscription dropped, resyncing")
				events, cancel = s.subscribe()
				s.reconcileAll(ctx)
				continue
			}
			dirty := map[types.SymbolCode]bool{}
			s.handle(e, dirty)
		drain:
			for n := 1; n < maxBatch; n++ {
				select {
				case e, ok := <-events:
					if !ok {
						break drain // seen again by the outer select
					}
					s.handle(e, dirty)
				default:
					break drain
				}
			}
			s.reconcileSymbols(ctx, dirty)
		case <-timer:
			timer = s.deps.Clock.After(s.tick)
			s.reconcileAll(ctx)
		}
	}
}

func (s *Service) subscribe() (<-chan types.Event, func()) {
	return s.deps.Bus.Subscribe("mm", busBuffer, types.EventRP, types.EventState, types.EventTrade)
}

// handle folds one bus event into the symbol's book and marks it for a requote.
func (s *Service) handle(e types.Event, dirty map[types.SymbolCode]bool) {
	now := s.deps.Clock.Now()
	switch e.Type {
	case types.EventState:
		var st types.SymbolState
		switch v := e.Payload.(type) {
		case types.SymbolState:
			st = v
		case *types.SymbolState:
			if v == nil {
				return
			}
			st = *v
		default:
			return
		}
		if b := s.book(firstSymbol(st.Symbol, e.Symbol)); b != nil {
			b.applyState(st, now)
			dirty[b.symbol] = true
		}
	case types.EventRP:
		var rp types.ReferencePrice
		switch v := e.Payload.(type) {
		case types.ReferencePrice:
			rp = v
		case *types.ReferencePrice:
			if v == nil {
				return
			}
			rp = *v
		default:
			return
		}
		if b := s.book(firstSymbol(rp.Symbol, e.Symbol)); b != nil {
			b.applyRP(rp)
			dirty[b.symbol] = true
		}
	case types.EventTrade:
		var t types.Trade
		switch v := e.Payload.(type) {
		case types.Trade:
			t = v
		case *types.Trade:
			if v == nil {
				return
			}
			t = *v
		default:
			return
		}
		if b := s.book(firstSymbol(t.Symbol, e.Symbol)); b != nil {
			b.applyTrade(t, now, s.kappaWindow())
			if s.closes.record(b.symbol, t.TradingDay, t.Price) {
				if err := s.closes.save(); err != nil {
					s.logOnce("closes", "mm: saving daily closes failed: "+err.Error())
				}
			}
			dirty[b.symbol] = true
		}
	}
}

func firstSymbol(a, b types.SymbolCode) types.SymbolCode {
	if a != "" {
		return a
	}
	return b
}

func (s *Service) kappaWindow() time.Duration {
	return time.Duration(s.p.KappaWindowMinutes) * time.Minute
}

// book returns the book of a listed symbol, creating it on first sight.
func (s *Service) book(symbol types.SymbolCode) *book {
	if symbol == "" {
		return nil
	}
	if b, ok := s.books[symbol]; ok {
		return b
	}
	if _, ok := s.mm.Stock(symbol); !ok {
		return nil
	}
	b := newBook(symbol)
	s.books[symbol] = b
	return b
}

// reconcileAll also picks up symbols listed since the last pass.
func (s *Service) reconcileAll(ctx context.Context) {
	for _, st := range s.mm.Stocks() {
		s.book(st.Code)
	}
	all := make(map[types.SymbolCode]bool, len(s.books))
	for code := range s.books {
		all[code] = true
	}
	s.reconcileSymbols(ctx, all)
}

func (s *Service) reconcileSymbols(ctx context.Context, symbols map[types.SymbolCode]bool) {
	codes := make([]types.SymbolCode, 0, len(symbols))
	for code := range symbols {
		codes = append(codes, code)
	}
	sort.Slice(codes, func(i, j int) bool { return codes[i] < codes[j] })
	for _, code := range codes {
		if ctx.Err() != nil {
			return
		}
		if b := s.books[code]; b != nil {
			s.reconcile(ctx, b)
		}
	}
}

// shutdown withdraws every quote: orders nobody is managing must not rest in
// the book.
func (s *Service) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		now := types.TS(s.deps.Clock.Now().UnixMilli())
		for _, b := range s.books {
			if !b.haveSnap || (b.snap.BidQty == 0 && b.snap.AskQty == 0) {
				continue
			}
			if _, err := s.mm.CancelAll(ctx, b.account, b.symbol); err != nil {
				log.Printf("mm %s: withdrawing quotes on shutdown failed: %v", b.symbol, err)
				continue
			}
			s.record(ctx, b, types.MMQuote{Symbol: b.symbol, Inventory: b.snap.Inventory, Mode: modeOff, TS: now})
		}
		if err := s.closes.save(); err != nil {
			log.Printf("mm: saving daily closes failed: %v", err)
		}
	}()
	// The engine may already be stopping; do not hold up the process for it.
	select {
	case <-done:
	case <-ctx.Done():
		log.Printf("mm: shutdown timed out, some quotes may still rest in the book")
	}
}

// note lets a test wait until a symbol pass has finished. A full buffer is
// dropped: the notification is a hint, never something the service depends on.
func (s *Service) note(symbol types.SymbolCode) {
	if s.reconciled == nil {
		return
	}
	select {
	case s.reconciled <- symbol:
	default:
	}
}

// logOnce logs a message unless it repeats the previous one for the same key.
func (s *Service) logOnce(key, msg string) {
	if s.lastLog[key] == msg {
		return
	}
	s.lastLog[key] = msg
	log.Print(msg)
}

var _ ports.Module = (*Service)(nil)
