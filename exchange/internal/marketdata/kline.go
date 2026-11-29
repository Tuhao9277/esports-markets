package marketdata

import (
	"time"

	"esm/exchange/internal/clock"
	"esm/exchange/pkg/types"
)

const (
	minuteMS = int64(time.Minute / time.Millisecond)
	dayMS    = 24 * 60 * minuteMS
	// shanghaiOffMS is the fixed UTC offset of clock.Shanghai (no DST).
	shanghaiOffMS = 8 * 60 * minuteMS
	interval1d    = "1d"
	dayLayout     = "2006-01-02"
)

// intervals is every bar width of the contract, in roll-up order.
var intervals = []string{"1m", "5m", "15m", "1h", interval1d}

var intervalMS = map[string]int64{
	"1m":       minuteMS,
	"5m":       5 * minuteMS,
	"15m":      15 * minuteMS,
	"1h":       60 * minuteMS,
	interval1d: dayMS,
}

func validInterval(iv string) bool { _, ok := intervalMS[iv]; return ok }

// bucketStart returns the open time of the bar a trade belongs to.
//
// Intraday bars are aligned to exchange wall time. The daily bar is keyed by
// the engine's trading day (doc 2.4: both sessions of a day share one 日 K)
// and opens at 00:00 Asia/Shanghai; the timestamp is only the fallback when a
// producer leaves trading_day empty.
func bucketStart(iv string, ts types.TS, tradingDay string) types.TS {
	if iv == interval1d {
		if start, ok := dayStart(tradingDay); ok {
			return start
		}
		return types.TS(floorTo(int64(ts), dayMS))
	}
	return types.TS(floorTo(int64(ts), intervalMS[iv]))
}

func floorTo(ts, width int64) int64 {
	local := ts + shanghaiOffMS
	rem := local % width
	if rem < 0 {
		rem += width
	}
	return ts - rem
}

func dayStart(tradingDay string) (types.TS, bool) {
	t, err := time.ParseInLocation(dayLayout, tradingDay, clock.Shanghai)
	if err != nil {
		return 0, false
	}
	return types.TS(t.UnixMilli()), true
}

func dayOf(ts types.TS) string {
	return clock.TradingDay(time.UnixMilli(int64(ts)))
}

// addTrade folds one fill into a bar. Applying every trade to each interval
// is the same as rolling 1m bars up, because all widths share one alignment.
func addTrade(k *types.Kline, t types.Trade) {
	if k.Volume == 0 && k.Open == 0 {
		k.Open, k.High, k.Low = t.Price, t.Price, t.Price
	}
	if t.Price > k.High {
		k.High = t.Price
	}
	if t.Price < k.Low {
		k.Low = t.Price
	}
	k.Close = t.Price
	k.Volume += t.Qty
	k.Turnover += types.Amount(t.Price, t.Qty)
}

type barKey struct {
	symbol   types.SymbolCode
	interval string
	time     types.TS
}

func keyOf(k types.Kline) barKey { return barKey{k.Symbol, k.Interval, k.Time} }
