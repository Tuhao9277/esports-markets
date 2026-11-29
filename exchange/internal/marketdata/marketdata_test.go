package marketdata

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"esm/exchange/internal/bus"
	"esm/exchange/internal/clock"
	estore "esm/exchange/internal/store"
	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

const (
	sym = types.SymbolCode("100001")
	day = "2026-11-29"
)

var (
	configDir  = filepath.Join("..", "..", "..", "config")
	fixtureDir = filepath.Join("..", "..", "..", "contracts", "fixtures")
)

func TestMain(m *testing.M) {
	if _, err := os.Stat(configDir); err != nil {
		panic("config directory not found from the marketdata package: " + configDir)
	}
	os.Exit(m.Run())
}

// fixtureTS is the timestamp of contracts/fixtures (2025-11-29 17:20 CST).
func fixtureClock() *clock.Manual {
	return clock.NewManual(time.UnixMilli(1764408000000))
}

func at(h, m int) types.TS {
	return types.TS(time.Date(2026, 11, 29, h, m, 0, 0, clock.Shanghai).UnixMilli())
}

func mustCents(t *testing.T, s string) types.Cents {
	t.Helper()
	c, err := types.ParseCents(s)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func tradeAt(id int, price string, qty, h, m int) types.Trade {
	c, err := types.ParseCents(price)
	if err != nil {
		panic(err)
	}
	return types.Trade{
		ID: types.TradeID(id), Symbol: sym, Price: c, Qty: types.Qty(qty),
		TakerSide: types.Buy, Kind: types.TradeContinuous,
		TradingDay: day, Session: types.SessionResult, TS: at(h, m),
		BuyOrderID: 90211, SellOrderID: 90105,
		BuyAccountID: "u_1", SellAccountID: "mm_100001",
	}
}

func tradeEvent(seq uint64, t types.Trade) types.Event {
	return types.Event{Type: types.EventTrade, Symbol: t.Symbol, Seq: seq, TS: t.TS, Payload: t}
}

func newService(t *testing.T, db *sql.DB, dir string, extra func(*ports.Deps)) *Service {
	t.Helper()
	deps := ports.Deps{
		Clock: fixtureClock(), Bus: bus.New(), DB: db, DataDir: dir, ConfigDir: configDir,
	}
	if extra != nil {
		extra(&deps)
	}
	s := New(deps)
	t.Cleanup(s.shutdown)
	return s
}

func newMem(t *testing.T, extra func(*ports.Deps)) (*Service, *sql.DB) {
	t.Helper()
	db, err := estore.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return newService(t, db, t.TempDir(), extra), db
}

func loadFixture(t *testing.T, name string, out any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(fixtureDir, name))
	if err != nil {
		t.Fatal(err)
	}
	var wrap struct {
		Example json.RawMessage `json:"example"`
	}
	if err := json.Unmarshal(b, &wrap); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(wrap.Example, out); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func TestBucketAlignment(t *testing.T) {
	ts := at(9, 34)
	if got := bucketStart("1m", ts, day); got != at(9, 34) {
		t.Fatalf("1m = %d", got)
	}
	if got := bucketStart("5m", ts, day); got != at(9, 30) {
		t.Fatalf("5m = %d", got)
	}
	if got := bucketStart("15m", ts, day); got != at(9, 30) {
		t.Fatalf("15m = %d", got)
	}
	if got := bucketStart("1h", ts, day); got != at(9, 0) {
		t.Fatalf("1h = %d", got)
	}
	if got := bucketStart("1d", ts, day); got != at(0, 0) {
		t.Fatalf("1d = %d, want midnight", got)
	}
	// A result-session print after midnight still belongs to the engine's trading day.
	late := types.TS(time.Date(2026, 11, 30, 0, 30, 0, 0, clock.Shanghai).UnixMilli())
	if got := bucketStart("1d", late, day); got != at(0, 0) {
		t.Fatalf("daily bar followed the timestamp (%d) instead of the trading day", got)
	}
	if got := bucketStart("1m", late, day); got != late {
		t.Fatalf("1m = %d, want %d", got, late)
	}
	if !validInterval("1d") || validInterval("2m") {
		t.Fatal("interval check")
	}
}

func TestKlineRollupAndTicker(t *testing.T) {
	s, db := newMem(t, nil)
	s.applyBatch([]types.Event{
		tradeEvent(1, tradeAt(1, "100.00", 10, 9, 30)),
		tradeEvent(2, tradeAt(2, "102.00", 5, 9, 34)),
		tradeEvent(3, tradeAt(3, "99.00", 1, 9, 35)),
	})

	minute := s.Klines(sym, "1m", 0, 0, 10)
	if len(minute) != 3 {
		t.Fatalf("1m bars = %d, want 3", len(minute))
	}
	if minute[0].Time != at(9, 30) || minute[0].Close != mustCents(t, "100.00") || minute[0].Volume != 10 {
		t.Fatalf("first minute %+v", minute[0])
	}
	if minute[2].Time != at(9, 35) || minute[2].Open != mustCents(t, "99.00") {
		t.Fatalf("third minute %+v", minute[2])
	}

	five := s.Klines(sym, "5m", 0, 0, 10)
	if len(five) != 2 {
		t.Fatalf("5m bars = %d, want 2", len(five))
	}
	if five[0].Time != at(9, 30) || five[0].Open != mustCents(t, "100.00") ||
		five[0].High != mustCents(t, "102.00") || five[0].Low != mustCents(t, "100.00") ||
		five[0].Close != mustCents(t, "102.00") || five[0].Volume != 15 ||
		five[0].Turnover != mustCents(t, "1510.00") {
		t.Fatalf("first 5m %+v", five[0])
	}
	if five[1].Time != at(9, 35) || five[1].Volume != 1 {
		t.Fatalf("second 5m %+v", five[1])
	}

	hour := s.Klines(sym, "1h", 0, 0, 10)
	if len(hour) != 1 || hour[0].Time != at(9, 0) || hour[0].High != mustCents(t, "102.00") ||
		hour[0].Low != mustCents(t, "99.00") || hour[0].Close != mustCents(t, "99.00") ||
		hour[0].Volume != 16 || hour[0].Turnover != mustCents(t, "1609.00") || hour[0].Simulated {
		t.Fatalf("1h %+v", hour[0])
	}

	daily := s.Klines(sym, "1d", 0, 0, 10)
	if len(daily) != 1 || daily[0].Time != at(0, 0) || daily[0].Volume != 16 {
		t.Fatalf("1d %+v", daily[0])
	}

	// Both sessions of a day share one daily bar and one ticker.
	second := tradeAt(4, "101.00", 4, 20, 0)
	second.Session = types.SessionMain
	s.applyBatch([]types.Event{tradeEvent(4, second)})
	if got := s.Klines(sym, "1d", 0, 0, 10); len(got) != 1 || got[0].Volume != 20 || got[0].Close != mustCents(t, "101.00") {
		t.Fatalf("sessions did not share the daily bar: %+v", got)
	}

	tk, ok := s.Ticker(sym)
	if !ok || tk.Open != mustCents(t, "100.00") || tk.High != mustCents(t, "102.00") ||
		tk.Low != mustCents(t, "99.00") || tk.Last != mustCents(t, "101.00") ||
		tk.Volume != 20 || tk.TradeCount != 4 || tk.Turnover != mustCents(t, "2013.00") {
		t.Fatalf("ticker %+v", tk)
	}

	// The contract table, not only the sidecar, has the bar.
	var vol int64
	var sim int
	err := db.QueryRow(`SELECT volume, simulated FROM klines WHERE symbol=? AND interval='1d' AND time_ms=?`,
		string(sym), int64(at(0, 0))).Scan(&vol, &sim)
	if err != nil || vol != 20 || sim != 0 {
		t.Fatalf("shared klines vol=%d sim=%d err=%v", vol, sim, err)
	}

	// Publishing the same trade again (engine restart) must not double-count.
	s.applyBatch([]types.Event{tradeEvent(5, second)})
	tk, _ = s.Ticker(sym)
	if tk.Volume != 20 || tk.TradeCount != 4 {
		t.Fatalf("replayed trade counted twice: %+v", tk)
	}
}

func TestChangeAgainstRP(t *testing.T) {
	s, _ := newMem(t, nil)
	// 102.60 against RP 102.52 is +0.08%, the fixture ticker's change.
	s.applyBatch([]types.Event{
		{Type: types.EventState, Symbol: sym, Seq: 1, TS: at(20, 0), Payload: types.SymbolState{
			Symbol: sym, TradingDay: day, Session: types.SessionResult, Phase: types.PhaseContinuous,
			RP: mustCents(t, "100.00"), PrevClose: mustCents(t, "100.00"), TS: at(20, 0),
		}},
		{Type: types.EventRP, Symbol: sym, TS: at(20, 5), Payload: types.ReferencePrice{
			Symbol: sym, TradingDay: day, Session: types.SessionResult,
			RP: mustCents(t, "102.52"), PublishedAt: at(20, 5),
		}},
		tradeEvent(2, tradeAt(1, "102.60", 180, 20, 12)),
		{Type: types.EventDepth, Symbol: sym, Seq: 3, TS: at(20, 12), Payload: types.DepthSnapshot{
			Symbol: sym, Seq: 3, TS: at(20, 12),
			Bids: []types.Level{{Price: mustCents(t, "102.21"), Qty: 20, Orders: 1}},
			Asks: []types.Level{{Price: mustCents(t, "102.83"), Qty: 20, Orders: 1}},
		}},
	})
	tk, _ := s.Ticker(sym)
	if tk.ChangePct != 0.08 {
		t.Fatalf("change_pct = %v, want 0.08 (against the newer RP, not the state's 100.00)", tk.ChangePct)
	}
	if tk.TurnoverRate != 0.03 { // 180 / 6000 float, from config/market.json
		t.Fatalf("turnover_rate = %v, want 0.03", tk.TurnoverRate)
	}
	if tk.BestBid != mustCents(t, "102.21") || tk.BestAsk != mustCents(t, "102.83") {
		t.Fatalf("book on ticker: bid %s ask %s", tk.BestBid, tk.BestAsk)
	}
	if tk.PrevClose != mustCents(t, "100.00") || tk.Last != mustCents(t, "102.60") || tk.TS != at(20, 12) {
		t.Fatalf("ticker %+v", tk)
	}
}

func TestNewTradingDayResetsSummary(t *testing.T) {
	s, _ := newMem(t, nil)
	s.applyBatch([]types.Event{tradeEvent(1, tradeAt(1, "102.60", 10, 14, 0))})
	s.applyBatch([]types.Event{{
		Type: types.EventState, Symbol: sym, Seq: 2, TS: at(9, 15),
		Payload: types.SymbolState{
			Symbol: sym, TradingDay: "2026-11-30", Session: types.SessionMain, Phase: types.PhaseAuction,
			RP: mustCents(t, "103.00"), PrevClose: mustCents(t, "102.60"), TS: at(9, 15),
		},
	}})
	tk, _ := s.Ticker(sym)
	if tk.Volume != 0 || tk.TradeCount != 0 || tk.Last != mustCents(t, "102.60") || tk.PrevClose != mustCents(t, "102.60") {
		t.Fatalf("new day ticker %+v", tk)
	}
	next := tradeAt(2, "103.50", 3, 9, 30)
	next.TradingDay = "2026-11-30"
	next.TS = types.TS(time.Date(2026, 11, 30, 9, 30, 0, 0, clock.Shanghai).UnixMilli())
	s.applyBatch([]types.Event{tradeEvent(3, next)})
	tk, _ = s.Ticker(sym)
	if tk.Volume != 3 || tk.Open != mustCents(t, "103.50") || tk.TradeCount != 1 {
		t.Fatalf("new day after trade %+v", tk)
	}
	days := s.Klines(sym, "1d", 0, 0, 10)
	if len(days) != 2 || days[0].Volume != 10 || days[1].Volume != 3 || days[1].Simulated {
		t.Fatalf("daily bars %+v", days)
	}
}

func TestDepthLevelsAndTradesOrder(t *testing.T) {
	s, _ := newMem(t, nil)
	var bids []types.Level
	for i := 0; i < 6; i++ {
		bids = append(bids, types.Level{Price: mustCents(t, "100.00") - types.Cents(i), Qty: types.Qty(i + 1), Orders: 1})
	}
	s.applyBatch([]types.Event{
		{Type: types.EventDepth, Symbol: sym, Seq: 1, TS: at(10, 0), Payload: types.DepthSnapshot{
			Symbol: sym, Bids: bids, Asks: []types.Level{{Price: mustCents(t, "101.00"), Qty: 2, Orders: 1}},
			IndicativePrice: mustCents(t, "100.50"), IndicativeQty: 4,
		}},
		tradeEvent(2, tradeAt(1, "100.00", 1, 10, 0)),
		tradeEvent(3, tradeAt(2, "100.10", 1, 10, 1)),
	})
	d := s.depth(sym, 5)
	if len(d.Bids) != 5 || len(d.Asks) != 1 || d.IndicativePrice != mustCents(t, "100.50") || d.IndicativeQty != 4 {
		t.Fatalf("depth %+v", d)
	}
	got := s.Trades(sym, 10)
	if len(got) != 2 || got[0].ID != 2 || got[1].ID != 1 {
		t.Fatalf("trades should be newest first: %+v", got)
	}
	if got[0].BuyAccountID != "" || got[0].SellAccountID != "" {
		t.Fatal("account ids leaked into the public trade tail")
	}
	// A bad print is ignored and does not move the ticker.
	s.applyBatch([]types.Event{tradeEvent(4, tradeAt(3, "0.00", 5, 10, 2))})
	if tk, _ := s.Ticker(sym); tk.TradeCount != 2 || tk.Last != mustCents(t, "100.10") {
		t.Fatalf("zero price was applied: %+v", tk)
	}
}

func TestJSONAndPointerPayloads(t *testing.T) {
	s, _ := newMem(t, nil)
	var raw json.RawMessage
	loadFixture(t, "trade.json", &raw)
	s.applyBatch([]types.Event{{Type: types.EventTrade, Symbol: sym, Seq: 7, TS: 1764408000000, Payload: raw}})
	tk, ok := s.Ticker(sym)
	if !ok || tk.Last != mustCents(t, "102.60") || tk.Volume != 10 || tk.TradeCount != 1 {
		t.Fatalf("fixture trade via JSON: %+v ok=%v", tk, ok)
	}
	again := tradeAt(9, "103.00", 2, 21, 0)
	s.applyBatch([]types.Event{{Type: types.EventTrade, Symbol: sym, Seq: 8, TS: again.TS, Payload: &again}})
	tk, _ = s.Ticker(sym)
	if tk.Last != mustCents(t, "103.00") || tk.Volume != 12 {
		t.Fatalf("pointer payload: %+v", tk)
	}
}

func TestKlineQueryWindow(t *testing.T) {
	s, _ := newMem(t, nil)
	var batch []types.Event
	for i := 0; i < 5; i++ {
		batch = append(batch, tradeEvent(uint64(i+1), tradeAt(i+1, "100.00", 1, 9, 30+i)))
	}
	s.applyBatch(batch)
	latest := s.Klines(sym, "1m", at(9, 30), at(9, 34), 2)
	if len(latest) != 2 || latest[0].Time != at(9, 33) || latest[1].Time != at(9, 34) {
		t.Fatalf("latest window %+v", timesOf(latest))
	}
	page := s.Klines(sym, "1m", at(9, 31), 0, 2)
	if len(page) != 2 || page[0].Time != at(9, 31) || page[1].Time != at(9, 32) {
		t.Fatalf("forward page %+v", timesOf(page))
	}
	if got := s.Klines(sym, "2m", 0, 0, 10); len(got) != 0 {
		t.Fatalf("bad interval returned bars: %+v", got)
	}
	if got := s.Klines(sym, "1m", 0, 0, 0); len(got) != 5 {
		t.Fatalf("default limit = %d", len(got))
	}
}

func timesOf(bars []types.Kline) []types.TS {
	out := make([]types.TS, len(bars))
	for i, k := range bars {
		out[i] = k.Time
	}
	return out
}

func TestBackfill(t *testing.T) {
	dir := t.TempDir()
	db, err := estore.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	writeBackfill(t, dir, `[
		{"code":"100001","trading_day":"2026-11-28","open":100,"high":101.5,"low":99.5,"close":101,"simulated":true},
		{"code":"100001","trading_day":"2026-11-29","open":101,"high":101,"low":101,"close":101,"simulated":true},
		{"code":"100001","trading_day":"bad","open":1,"high":1,"low":1,"close":1,"simulated":true},
		{"code":"100001","trading_day":"2026-11-27","open":1,"high":1,"low":1,"close":1,"simulated":false}
	]`)
	s := newService(t, db, dir, nil)
	s.importBackfill()

	bars := s.Klines(sym, "1d", 0, 0, 10)
	if len(bars) != 2 || !bars[0].Simulated || bars[0].Volume != 0 || bars[0].Close != mustCents(t, "101.00") {
		t.Fatalf("backfill %+v", bars)
	}
	var shared int
	if err := db.QueryRow(`SELECT count(*) FROM klines WHERE simulated=1`).Scan(&shared); err != nil || shared != 2 {
		t.Fatalf("shared simulated rows = %d, %v", shared, err)
	}

	// A real trade replaces that day's model bar instead of merging into it.
	s.applyBatch([]types.Event{tradeEvent(1, tradeAt(1, "105.00", 4, 10, 0))})
	today := s.Klines(sym, "1d", at(0, 0), at(0, 0), 10)
	if len(today) != 1 || today[0].Simulated || today[0].Open != mustCents(t, "105.00") || today[0].Volume != 4 {
		t.Fatalf("real trade should replace the model bar: %+v", today)
	}
	yesterday := s.Klines(sym, "1d", 0, at(0, 0)-1, 10)
	if len(yesterday) != 1 || !yesterday[0].Simulated || yesterday[0].Close != mustCents(t, "101.00") {
		t.Fatalf("other days stay simulated: %+v", yesterday)
	}

	// And a later import must not paint over the real bar.
	s.importValueDays([]valueDay{{
		Code: "100001", TradingDay: day, Simulated: true,
		Open: fptr(90), High: fptr(90), Low: fptr(90), Close: fptr(90),
	}})
	today = s.Klines(sym, "1d", at(0, 0), at(0, 0), 10)
	if today[0].Simulated || today[0].Close != mustCents(t, "105.00") {
		t.Fatalf("import overwrote a real bar: %+v", today[0])
	}
}

func TestBackfillFixtureShape(t *testing.T) {
	var want types.Kline
	loadFixture(t, "kline.json", &want)
	s, _ := newMem(t, nil)
	row := valueDay{
		Code: string(want.Symbol), TradingDay: dayOf(want.Time), Simulated: true,
		Open: fptr(want.Open.Float()), High: fptr(want.High.Float()),
		Low: fptr(want.Low.Float()), Close: fptr(want.Close.Float()),
	}
	if _, rejected, err := s.importValueDays([]valueDay{row}); err != nil || rejected != 0 {
		t.Fatalf("import %d %v", rejected, err)
	}
	got := s.Klines(want.Symbol, "1d", want.Time, want.Time, 1)
	if len(got) != 1 || got[0] != want {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

func TestRestartSkipsReplayAndKeepsBars(t *testing.T) {
	dir := t.TempDir()
	db, err := estore.Open(filepath.Join(dir, "exchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := newService(t, db, dir, nil)
	first := tradeAt(1, "100.00", 10, 9, 30)
	second := tradeAt(2, "110.00", 1, 9, 31)
	s.applyBatch([]types.Event{tradeEvent(1, first), tradeEvent(2, second)})
	s.shutdown()

	s2 := New(ports.Deps{Clock: fixtureClock(), Bus: bus.New(), DB: db, DataDir: dir, ConfigDir: configDir})
	defer s2.shutdown()
	tk, ok := s2.Ticker(sym)
	if !ok || tk.Volume != 11 || tk.TradeCount != 2 || tk.High != mustCents(t, "110.00") || tk.Last != mustCents(t, "110.00") {
		t.Fatalf("restored ticker %+v ok=%v", tk, ok)
	}
	if got := s2.Trades(sym, 10); len(got) != 2 || got[0].ID != 2 {
		t.Fatalf("restored trades %+v", got)
	}
	s2.applyBatch([]types.Event{tradeEvent(3, second)}) // republished by the engine
	tk, _ = s2.Ticker(sym)
	if tk.Volume != 11 || tk.TradeCount != 2 {
		t.Fatalf("republished trade counted twice: %+v", tk)
	}
	third := tradeAt(3, "90.00", 2, 9, 31)
	s2.applyBatch([]types.Event{tradeEvent(4, third)})
	bar := s2.Klines(sym, "1m", at(9, 31), at(9, 31), 1)
	if len(bar) != 1 || bar[0].Volume != 3 || bar[0].High != mustCents(t, "110.00") || bar[0].Low != mustCents(t, "90.00") || bar[0].Close != mustCents(t, "90.00") {
		t.Fatalf("continued minute %+v", bar)
	}
}

func TestValueDayRejects(t *testing.T) {
	rows := []valueDay{
		{Code: "100001", TradingDay: day, Simulated: true, Open: fptr(1), High: fptr(1), Low: fptr(2), Close: fptr(1)},
		{Code: "12", TradingDay: day, Simulated: true, Open: fptr(1), High: fptr(1), Low: fptr(1), Close: fptr(1)},
		{Code: "100001", TradingDay: day, Simulated: true},
	}
	for _, row := range rows {
		if _, err := row.bar(); err == nil {
			t.Fatalf("accepted bad row %+v", row)
		}
	}
	wrapped, err := parseValueDays([]byte(`{"items":[{"code":"100001","trading_day":"2026-11-29","open":1,"high":1,"low":1,"close":1,"simulated":true}]}`))
	if err != nil || len(wrapped) != 1 {
		t.Fatal(err, len(wrapped))
	}
	single, err := parseValueDays([]byte(`{"code":"100001","trading_day":"2026-11-29","open":1,"high":1,"low":1,"close":1,"simulated":true}`))
	if err != nil || len(single) != 1 {
		t.Fatal(err)
	}
}

type fakeAuth struct {
	token string
	id    types.AccountID
}

func (a fakeAuth) AccountFrom(r *http.Request) (types.AccountID, bool) {
	switch strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") {
	case "tok":
		return "u_1", true
	case "mm":
		return "mm_100001", true
	default:
		if a.token != "" && strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") == a.token {
			return a.id, true
		}
		return "", false
	}
}
func (fakeAuth) IsAdmin(*http.Request) bool { return false }

type fakeMarket struct {
	stock types.Stock
	state types.SymbolState
	depth types.DepthSnapshot
}

func (f fakeMarket) Stocks() []types.Stock { return []types.Stock{f.stock} }
func (f fakeMarket) Stock(c types.SymbolCode) (types.Stock, bool) {
	if c == f.stock.Code {
		return f.stock, true
	}
	return types.Stock{}, false
}
func (f fakeMarket) State(c types.SymbolCode) (types.SymbolState, bool) {
	if c == f.state.Symbol {
		return f.state, true
	}
	return types.SymbolState{}, false
}
func (f fakeMarket) Depth(c types.SymbolCode, n int) (types.DepthSnapshot, bool) {
	if c != f.depth.Symbol {
		return types.DepthSnapshot{}, false
	}
	d := f.depth
	d.Bids, d.Asks = topLevels(d.Bids, n), topLevels(d.Asks, n)
	return d, true
}

func TestSyncFromEngine(t *testing.T) {
	mkt := fakeMarket{
		stock: types.Stock{Code: sym, FloatShares: 10000},
		state: types.SymbolState{
			Symbol: sym, TradingDay: day, Session: types.SessionMain, Phase: types.PhaseContinuous,
			RP: mustCents(t, "100.00"), PrevClose: mustCents(t, "100.00"),
		},
		depth: types.DepthSnapshot{
			Symbol: sym, Seq: 4,
			Bids: []types.Level{{Price: mustCents(t, "99.00"), Qty: 8, Orders: 1}},
			Asks: []types.Level{{Price: mustCents(t, "101.00"), Qty: 8, Orders: 1}},
		},
	}
	s, _ := newMem(t, func(d *ports.Deps) { d.Market = mkt })
	s.syncFromMarket(false)
	d := s.depth(sym, 5)
	if len(d.Bids) != 1 || d.Bids[0].Qty != 8 || d.Seq != 4 {
		t.Fatalf("seeded depth %+v", d)
	}
	s.applyBatch([]types.Event{tradeEvent(1, tradeAt(1, "100.00", 100, 10, 0))})
	tk, _ := s.Ticker(sym)
	if tk.TurnoverRate != 0.01 { // 100 / 10000 from the engine, not the config default
		t.Fatalf("turnover_rate = %v", tk.TurnoverRate)
	}
}

func TestREST(t *testing.T) {
	s, _ := newMem(t, nil)
	var wantDepth types.DepthSnapshot
	var wantTrade types.Trade
	loadFixture(t, "depth.json", &wantDepth)
	loadFixture(t, "trade.json", &wantTrade)
	s.applyBatch([]types.Event{
		{Type: types.EventDepth, Symbol: sym, Seq: wantDepth.Seq, TS: wantDepth.TS, Payload: wantDepth},
		{Type: types.EventTrade, Symbol: sym, Seq: wantDepth.Seq, TS: wantTrade.TS, Payload: wantTrade},
	})
	srv := serve(t, s)

	res, body := get(t, srv, "/api/v1/symbols/100001/depth?levels=10")
	if res.StatusCode != 200 {
		t.Fatalf("depth %d %s", res.StatusCode, body)
	}
	var gotDepth types.DepthSnapshot
	if err := json.Unmarshal(body, &gotDepth); err != nil {
		t.Fatal(err)
	}
	if gotDepth.Seq != wantDepth.Seq || len(gotDepth.Bids) != len(wantDepth.Bids) ||
		gotDepth.Bids[0] != wantDepth.Bids[0] || gotDepth.Asks[1] != wantDepth.Asks[1] ||
		gotDepth.IndicativePrice != mustCents(t, "0.00") {
		t.Fatalf("depth %+v", gotDepth)
	}
	res, body = get(t, srv, "/api/v1/symbols/100001/depth")
	json.Unmarshal(body, &gotDepth)
	if res.StatusCode != 200 || len(gotDepth.Bids) != 3 { // default 5, fixture has 3
		t.Fatalf("default levels %+v %d", gotDepth.Bids, res.StatusCode)
	}

	res, body = get(t, srv, "/api/v1/symbols/100001/trades?limit=10")
	gotTrades := decodeItems[types.Trade](t, body)
	if res.StatusCode != 200 || len(gotTrades) != 1 || gotTrades[0] != wantTrade {
		t.Fatalf("trades %+v", gotTrades)
	}
	if strings.Contains(string(body), "account") {
		t.Fatalf("account leaked: %s", body)
	}

	res, body = get(t, srv, "/api/v1/symbols/100001/klines?interval=1d")
	gotK := decodeItems[types.Kline](t, body)
	if res.StatusCode != 200 || len(gotK) != 1 || gotK[0].Close != wantTrade.Price || gotK[0].Simulated {
		t.Fatalf("klines %+v", gotK)
	}

	res, body = get(t, srv, "/api/v1/tickers")
	gotT := decodeItems[types.Ticker](t, body)
	if res.StatusCode != 200 || len(gotT) != 1 || gotT[0].Symbol != sym || gotT[0].Last != wantTrade.Price {
		t.Fatalf("tickers %+v", gotT)
	}

	// The market group only. Listing and trading belong to the gateway.
	for _, path := range []string{"/api/v1/symbols", "/api/v1/orders", "/api/v1/symbols/100001"} {
		res, _ = get(t, srv, path)
		if res.StatusCode != 404 {
			t.Fatalf("%s registered by marketdata: %d", path, res.StatusCode)
		}
	}
	checks := []struct {
		path string
		code string
	}{
		{"/api/v1/symbols/BIN001/depth", "bad_request"},
		{"/api/v1/symbols/999999/depth", "unknown_symbol"},
		{"/api/v1/symbols/100001/depth?levels=3", "bad_request"},
		{"/api/v1/symbols/100001/klines", "bad_request"},
		{"/api/v1/symbols/100001/klines?interval=2m", "bad_request"},
		{"/api/v1/symbols/100001/trades?limit=0", "bad_request"},
	}
	for _, c := range checks {
		res, body = get(t, srv, c.path)
		var env struct {
			Error apiError `json:"error"`
		}
		json.Unmarshal(body, &env)
		if res.StatusCode < 400 || env.Error.Code != c.code {
			t.Fatalf("%s -> %d %+v", c.path, res.StatusCode, env.Error)
		}
	}
}

func TestWebSocketPushAndReplay(t *testing.T) {
	s, _ := newMem(t, func(d *ports.Deps) {
		d.Auth = fakeAuth{token: "tok", id: "u_1"}
	})
	s.applyBatch([]types.Event{
		tradeEvent(1, tradeAt(1, "100.00", 1, 9, 30)),
		tradeEvent(2, tradeAt(2, "101.00", 1, 9, 30)),
		tradeEvent(3, tradeAt(3, "102.00", 2, 9, 31)),
	})
	srv := serve(t, s)
	c := dial(t, srv)

	c.send(`{"op":"ping"}`)
	pong := c.recv()
	if pong.Op != "pong" || pong.TS != types.TS(1764408000000) {
		t.Fatalf("pong %+v", pong)
	}
	c.send(`{"op":"nope"}`)
	if bad := c.recv(); bad.Op != "error" || bad.Code != "bad_op" {
		t.Fatalf("bad op %+v", bad)
	}
	c.send("not json")
	if bad := c.recv(); bad.Code != "bad_request" {
		t.Fatalf("bad json %+v", bad)
	}

	c.send(`{"op":"subscribe","channels":["trade:100001","ticker:100001","nope"]}`)
	if bad := c.recv(); bad.Code != "bad_channel" {
		t.Fatalf("partial subscribe should be rejected wholly: %+v", bad)
	}
	c.send(`{"op":"subscribe","channels":["trade:999999"]}`)
	if bad := c.recv(); bad.Code != "unknown_symbol" {
		t.Fatalf("%+v", bad)
	}
	c.send(`{"op":"subscribe","channels":["orders"]}`)
	if bad := c.recv(); bad.Code != "unauthorized" {
		t.Fatalf("orders before auth %+v", bad)
	}

	c.send(`{"op":"subscribe","channels":["trade:100001","ticker:100001"]}`)
	if ack := c.recv(); ack.Op != "subscribed" || len(ack.Channels) != 2 {
		t.Fatalf("ack %+v", ack)
	}
	snaps := map[string]wsMsg{}
	for i := 0; i < 2; i++ {
		m := c.recv()
		snaps[m.Ch] = m
	}
	if snaps["trade:100001"].Type != "snapshot" || snaps["ticker:100001"].Type != "snapshot" {
		t.Fatalf("snapshots %+v", snaps)
	}
	var tape []types.Trade
	if err := json.Unmarshal(snaps["trade:100001"].Data, &tape); err != nil || len(tape) != 3 || tape[0].ID != 1 || tape[2].ID != 3 {
		t.Fatalf("trade snapshot should be oldest first: %s", snaps["trade:100001"].Data)
	}

	// Within the cache: missed trades and the bars they touched, no snapshot.
	// The buyer also gets the private fills those trades produced.
	c2 := dial(t, srv)
	c2.send(`{"op":"auth","token":"tok"}`)
	if m := c2.recv(); m.Op != "authed" || m.Account != "u_1" {
		t.Fatalf("auth %+v", m)
	}
	c2.send(`{"op":"subscribe","channels":["trade:100001","kline:100001:1m"],"last_seq":{"100001":1}}`)
	if ack := c2.recv(); ack.Op != "subscribed" {
		t.Fatalf("%+v", ack)
	}
	var trades, klines, replayedFills []wsMsg
	for len(trades) < 2 || len(klines) < 2 || len(replayedFills) < 2 {
		m := c2.recv()
		if m.Type != "update" {
			t.Fatalf("replay type %s on %s", m.Type, m.Ch)
		}
		switch m.Ch {
		case "trade:100001":
			trades = append(trades, m)
		case "kline:100001:1m":
			klines = append(klines, m)
		case "fills":
			replayedFills = append(replayedFills, m)
		default:
			t.Fatalf("unexpected %s", m.Ch)
		}
	}
	if _, extra := c2.try(); extra {
		t.Fatal("replay sent more than the missed trades, their bars and the buyer's fills")
	}
	if trades[0].Seq != 2 || trades[1].Seq != 3 {
		t.Fatalf("replayed trades %+v", trades)
	}
	seen := map[types.TS]types.Kline{}
	for _, m := range klines {
		var k types.Kline
		if err := json.Unmarshal(m.Data, &k); err != nil {
			t.Fatal(err)
		}
		seen[k.Time] = k
	}
	if seen[at(9, 30)].Volume != 2 || seen[at(9, 30)].Close != mustCents(t, "101.00") {
		t.Fatalf("closed bar not resent: %+v", seen[at(9, 30)])
	}
	if seen[at(9, 31)].Volume != 2 || seen[at(9, 31)].Close != mustCents(t, "102.00") {
		t.Fatalf("open bar %+v", seen[at(9, 31)])
	}

	// Private fills follow auth. Both sides, fee from config (0.05% of 102.00 x 2 = 0.10).
	c.send(`{"op":"unsubscribe","channels":["trade:100001","ticker:100001"]}`)
	if m := c.recv(); m.Op != "unsubscribed" {
		t.Fatalf("%+v", m)
	}
	c2.send(`{"op":"unsubscribe","channels":["trade:100001","kline:100001:1m"]}`)
	if m := c2.recv(); m.Op != "unsubscribed" {
		t.Fatalf("%+v", m)
	}
	// The seller hears the fill on their own connection.
	mm := dial(t, srv)
	mm.send(`{"op":"auth","token":"mm"}`)
	if m := mm.recv(); m.Op != "authed" || m.Account != "mm_100001" {
		t.Fatalf("mm auth %+v", m)
	}
	fillTrade := tradeAt(4, "102.00", 2, 9, 32)
	s.applyBatch([]types.Event{tradeEvent(4, fillTrade)})
	take := func(cl *wsClient) fill {
		t.Helper()
		m := cl.recv()
		if m.Ch != "fills" || m.Type != "update" || m.Seq != 4 {
			t.Fatalf("fill msg op=%s ch=%s type=%s", m.Op, m.Ch, m.Type)
		}
		var f fill
		if err := json.Unmarshal(m.Data, &f); err != nil {
			t.Fatal(err)
		}
		return f
	}
	fills := map[types.Side]fill{types.Buy: take(c2), types.Sell: take(mm)}
	if fills[types.Buy].Fee != mustCents(t, "0.10") || fills[types.Buy].Liquidity != "taker" || fills[types.Buy].OrderID != 90211 {
		t.Fatalf("buy fill %+v", fills[types.Buy])
	}
	if fills[types.Sell].Liquidity != "maker" || fills[types.Sell].Fee != mustCents(t, "0.10") || fills[types.Sell].OrderID != 90105 {
		t.Fatalf("sell fill %+v", fills[types.Sell])
	}
	if _, ok := c2.try(); ok {
		t.Fatal("unsubscribed connection still received a public push")
	}
	if _, ok := c.try(); ok {
		t.Fatal("the other connection received a push it was not subscribed to")
	}

	// A seq the cache no longer covers resets the client with a snapshot.
	s.applyBatch([]types.Event{{
		Type: types.EventState, Symbol: sym, Seq: 4, TS: at(9, 32),
		Payload: types.SymbolState{Symbol: sym, TradingDay: day, Phase: types.PhaseContinuous},
	}})
	c.send(`{"op":"subscribe","channels":["depth:100001"],"last_seq":{"100001":1}}`)
	c.recv() // subscribed
	if m := c.recv(); m.Ch != "depth:100001" || m.Type != "snapshot" {
		t.Fatalf("gap should snapshot, got %s %s", m.Ch, m.Type)
	}

	// Someone else's fill stays on their connection.
	c.send(`{"op":"auth","token":"nope"}`)
	if m := c.recv(); m.Code != "unauthorized" {
		t.Fatalf("%+v", m)
	}
	c.send(`{"op":"auth","token":"tok"}`)
	c.recv()
	s.applyBatch([]types.Event{{
		Type: types.EventOrder, Symbol: sym, Seq: 5, TS: at(9, 33),
		Payload: types.Order{ID: 7, AccountID: "u_1", Symbol: sym, Side: types.Buy, Status: types.OrderNew, Qty: 1, Price: mustCents(t, "100.00")},
	}})
	var orderHits int
	for _, conn := range []*wsClient{c, c2} {
		m := conn.recv()
		if m.Ch != "orders" || m.Seq != 5 {
			t.Fatalf("order push %+v", m)
		}
		orderHits++
	}
	if orderHits != 2 {
		t.Fatalf("both connections of the account should see the order, got %d", orderHits)
	}
}

func TestWebSocketAggregationAndResync(t *testing.T) {
	b := bus.New()
	clk := clock.NewManual(time.Date(2026, 11, 29, 10, 0, 0, 0, clock.Shanghai))
	db, err := estore.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(ports.Deps{Clock: clk, Bus: b, DB: db, DataDir: t.TempDir(), ConfigDir: configDir})
	defer s.shutdown()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	srv := serve(t, s)
	c := dial(t, srv)
	c.send(`{"op":"subscribe","channels":["depth:100001","state:100001","alert:100001"]}`)
	c.recv() // subscribed
	if m := c.recv(); m.Ch != "depth:100001" || m.Type != "snapshot" {
		t.Fatalf("depth snapshot %+v", m.Ch)
	}

	state := types.SymbolState{
		Symbol: sym, TradingDay: day, Session: types.SessionMain, Phase: types.PhaseHalted,
		HaltReason: types.HaltPreMatch, ResumeAt: 0, LowInfo: true, TS: at(10, 0),
	}
	b.Publish(types.Event{Type: types.EventState, Symbol: sym, Seq: 1, TS: state.TS, Payload: state})
	m := c.recv()
	if m.Ch != "state:100001" || m.Type != "update" || m.Seq != 1 {
		t.Fatalf("state should push immediately: %+v", m)
	}
	var got types.SymbolState
	if err := json.Unmarshal(m.Data, &got); err != nil || got.Phase != types.PhaseHalted || !got.LowInfo || got.HaltReason != types.HaltPreMatch {
		t.Fatalf("state %+v %v", got, err)
	}

	// Alert has no snapshot and pushes immediately. Nothing is waiting now.
	if _, ok := c.try(); ok {
		t.Fatal("alert snapshot was sent")
	}
	b.Publish(types.Event{Type: types.EventAlert, Symbol: sym, Seq: 2, Payload: types.Alert{
		ID: 301, Symbol: sym, Kind: "resume", Narrative: "n", NarrativeSource: "template", Confidence: "high",
	}})
	if m = c.recv(); m.Ch != "alert:100001" || m.Seq != 2 {
		t.Fatalf("alert %+v", m)
	}

	depth := func(px string, seq uint64) {
		b.Publish(types.Event{Type: types.EventDepth, Symbol: sym, Seq: seq, TS: at(10, 1), Payload: types.DepthSnapshot{
			Symbol: sym, Seq: seq, Bids: []types.Level{{Price: mustCents(t, px), Qty: 1, Orders: 1}},
		}})
	}
	depth("100.00", 3)
	depth("100.50", 4)
	waitUntil(t, func() bool {
		d := s.depth(sym, 5)
		return len(d.Bids) == 1 && d.Bids[0].Price == mustCents(t, "100.50")
	})
	if _, ok := c.try(); ok {
		t.Fatal("depth pushed before the 500ms window")
	}
	clk.Advance(500 * time.Millisecond)
	m = c.recv()
	var book types.DepthSnapshot
	if err := json.Unmarshal(m.Data, &book); err != nil {
		t.Fatal(err)
	}
	if m.Ch != "depth:100001" || m.Type != "update" || len(book.Bids) != 1 || book.Bids[0].Price != mustCents(t, "100.50") || book.Seq != 4 {
		t.Fatalf("aggregated depth %+v book %+v", m, book)
	}
	if _, ok := c.try(); ok {
		t.Fatal("second depth update inside one window")
	}

	// A dropped subscription is replaced and later events still land.
	s.cancel()
	waitUntil(t, func() bool {
		b.Publish(types.Event{Type: types.EventState, Symbol: sym, Seq: 10, TS: at(10, 2), Payload: state})
		s.mu.RLock()
		defer s.mu.RUnlock()
		cur := s.syms[sym]
		return cur != nil && cur.lastSeq >= 10
	})
}

func TestTooManySymbols(t *testing.T) {
	s, _ := newMem(t, nil)
	var batch []types.Event
	channels := make([]string, 0, 21)
	for i := 1; i <= 21; i++ {
		code := types.SymbolCode(fmt.Sprintf("%06d", 100000+i))
		batch = append(batch, types.Event{Type: types.EventState, Symbol: code, Seq: 1, Payload: types.SymbolState{Symbol: code, TradingDay: day}})
		channels = append(channels, "ticker:"+string(code))
	}
	s.applyBatch(batch)
	srv := serve(t, s)
	c := dial(t, srv)
	body, _ := json.Marshal(map[string]any{"op": "subscribe", "channels": channels})
	c.send(string(body))
	if m := c.recv(); m.Code != "too_many_symbols" {
		t.Fatalf("%+v", m)
	}
	body, _ = json.Marshal(map[string]any{"op": "subscribe", "channels": channels[:20]})
	c.send(string(body))
	if m := c.recv(); m.Op != "subscribed" || len(m.Channels) != 20 {
		t.Fatalf("%+v", m)
	}
}

func TestBusPublishesDerivedEvents(t *testing.T) {
	s, _ := newMem(t, nil)
	out, cancel := s.deps.Bus.Subscribe("observer", 8, types.EventTicker, types.EventKline)
	defer cancel()
	s.applyBatch([]types.Event{tradeEvent(1, tradeAt(1, "100.00", 1, 9, 30))})
	// The open bar is aggregated; closing it publishes the finished bar immediately.
	s.applyBatch([]types.Event{tradeEvent(2, tradeAt(2, "101.00", 1, 9, 31))})
	var sawKline bool
	deadline := time.After(time.Second)
	for !sawKline {
		select {
		case e := <-out:
			k, ok := e.Payload.(types.Kline)
			if e.Type == types.EventKline && ok && k.Interval == "1m" && k.Time == at(9, 30) && k.Close == mustCents(t, "100.00") && e.Seq == 2 {
				sawKline = true
			}
		case <-deadline:
			t.Fatal("closed 1m bar was not published")
		}
	}
}

func serve(t *testing.T, s *Service) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	s.Routes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func get(t *testing.T, srv *httptest.Server, path string) (*http.Response, []byte) {
	t.Helper()
	res, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, b
}

func decodeItems[T any](t *testing.T, b []byte) []T {
	t.Helper()
	var wrap struct {
		Items []T `json:"items"`
	}
	if err := json.Unmarshal(b, &wrap); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return wrap.Items
}

type wsMsg struct {
	Op       string          `json:"op"`
	Code     string          `json:"code"`
	Message  string          `json:"message"`
	Channels []string        `json:"channels"`
	Account  string          `json:"account_id"`
	Ch       string          `json:"ch"`
	Type     string          `json:"type"`
	Seq      uint64          `json:"seq"`
	TS       types.TS        `json:"ts"`
	Data     json.RawMessage `json:"data"`
}

// wsClient reads in the background. A read deadline that expires makes a
// gorilla connection unusable, so "nothing arrived" waits on this buffer
// instead of timing out the socket.
type wsClient struct {
	t    *testing.T
	conn *websocket.Conn
	ch   chan wsMsg
}

func dial(t *testing.T, srv *httptest.Server) *wsClient {
	t.Helper()
	u := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(u, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &wsClient{t: t, conn: conn, ch: make(chan wsMsg, 64)}
	go func() {
		defer close(c.ch)
		for {
			conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			var m wsMsg
			if err := conn.ReadJSON(&m); err != nil {
				return
			}
			c.ch <- m
		}
	}()
	t.Cleanup(func() { conn.Close() })
	return c
}

func (c *wsClient) send(text string) {
	c.t.Helper()
	if err := c.conn.WriteMessage(websocket.TextMessage, []byte(text)); err != nil {
		c.t.Fatal(err)
	}
}

func (c *wsClient) recv() wsMsg {
	c.t.Helper()
	select {
	case m, ok := <-c.ch:
		if !ok {
			c.t.Fatal("websocket closed")
		}
		return m
	case <-time.After(2 * time.Second):
		c.t.Fatal("no websocket message")
	}
	return wsMsg{}
}

func (c *wsClient) try() (wsMsg, bool) {
	select {
	case m, ok := <-c.ch:
		return m, ok
	case <-time.After(50 * time.Millisecond):
		return wsMsg{}, false
	}
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met")
}

func writeBackfill(t *testing.T, dir, body string) {
	t.Helper()
	path := filepath.Join(dir, "marketdata", "backfill")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "100001.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fptr(v float64) *float64 { return &v }
