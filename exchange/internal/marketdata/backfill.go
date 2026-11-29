package marketdata

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"

	"esm/exchange/pkg/types"
)

// backfillDir is where ValueDay files are picked up, under the module's own
// data directory: <DataDir>/marketdata/backfill/*.json.
const backfillDir = "backfill"

// valueDay is the part of contracts/schemas/value_day.schema.json that a
// daily bar needs. Prices are model prices, not trades.
type valueDay struct {
	Code       string   `json:"code"`
	TradingDay string   `json:"trading_day"`
	Open       *float64 `json:"open"`
	High       *float64 `json:"high"`
	Low        *float64 `json:"low"`
	Close      *float64 `json:"close"`
	Simulated  bool     `json:"simulated"`
}

// parseValueDays accepts {"items":[...]} (the body of GET
// /data/v1/value-history/{code}), a bare array, or a single object.
func parseValueDays(b []byte) ([]valueDay, error) {
	var wrapped struct {
		Items []valueDay `json:"items"`
	}
	if err := json.Unmarshal(b, &wrapped); err == nil && wrapped.Items != nil {
		return wrapped.Items, nil
	}
	var list []valueDay
	if err := json.Unmarshal(b, &list); err == nil {
		return list, nil
	}
	var one valueDay
	if err := json.Unmarshal(b, &one); err != nil {
		return nil, err
	}
	if one.Code == "" {
		return nil, fmt.Errorf("no ValueDay rows found")
	}
	return []valueDay{one}, nil
}

// bar converts a row to a simulated 1d bar with zero volume. Rows that are
// not marked simulated or are not a consistent OHLC are refused rather than
// repaired.
func (v valueDay) bar() (types.Kline, error) {
	if !validCode(v.Code) {
		return types.Kline{}, fmt.Errorf("code %q is not 6 digits", v.Code)
	}
	start, ok := dayStart(v.TradingDay)
	if !ok {
		return types.Kline{}, fmt.Errorf("trading_day %q is not YYYY-MM-DD", v.TradingDay)
	}
	if !v.Simulated {
		return types.Kline{}, fmt.Errorf("%s %s: simulated must be true", v.Code, v.TradingDay)
	}
	if v.Open == nil || v.High == nil || v.Low == nil || v.Close == nil {
		return types.Kline{}, fmt.Errorf("%s %s: open/high/low/close are required", v.Code, v.TradingDay)
	}
	k := types.Kline{
		Symbol: types.SymbolCode(v.Code), Interval: interval1d, Time: start,
		Open: types.CentsFromFloat(*v.Open), High: types.CentsFromFloat(*v.High),
		Low: types.CentsFromFloat(*v.Low), Close: types.CentsFromFloat(*v.Close),
		Simulated: true,
	}
	if k.Low <= 0 || k.Low > k.Open || k.Low > k.Close || k.High < k.Open || k.High < k.Close {
		return types.Kline{}, fmt.Errorf("%s %s: inconsistent OHLC %v/%v/%v/%v", v.Code, v.TradingDay, k.Open, k.High, k.Low, k.Close)
	}
	return k, nil
}

// importValueDays stores backfilled days as simulated 1d bars. It is
// idempotent, and a day that already has a bar from real trades keeps it.
func (s *Service) importValueDays(rows []valueDay) (written, rejected int, err error) {
	bars := make([]types.Kline, 0, len(rows))
	for _, row := range rows {
		k, err := row.bar()
		if err != nil {
			rejected++
			log.Printf("marketdata: backfill row rejected: %v", err)
			continue
		}
		bars = append(bars, k)
	}
	written, err = s.store.importSimulated(bars)
	return written, rejected, err
}

// importBackfill loads every ValueDay file of the backfill directory. It
// runs once at startup; history before listing does not change while the
// exchange is up.
func (s *Service) importBackfill() {
	if s.deps.DataDir == "" {
		return
	}
	files, _ := filepath.Glob(filepath.Join(s.deps.DataDir, "marketdata", backfillDir, "*.json"))
	sort.Strings(files)
	for _, path := range files {
		b, err := os.ReadFile(path)
		if err != nil {
			log.Printf("marketdata: backfill %s: %v", path, err)
			continue
		}
		rows, err := parseValueDays(b)
		if err != nil {
			log.Printf("marketdata: backfill %s: %v", path, err)
			continue
		}
		written, rejected, err := s.importValueDays(rows)
		if err != nil {
			log.Printf("marketdata: backfill %s: %v", path, err)
			continue
		}
		log.Printf("marketdata: backfill %s: %d rows, %d simulated 1d bars written, %d rejected", path, len(rows), written, rejected)
	}
}
