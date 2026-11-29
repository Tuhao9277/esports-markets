package mm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"

	"esm/exchange/pkg/types"
)

// dayClose is the last trade price the market maker saw on one trading day.
type dayClose struct {
	Day   string      `json:"day"`
	Close types.Cents `json:"close"`
}

// closeHistory keeps, per symbol, the daily closes the realized volatility is
// measured on (doc 5.3: 近 20 日已实现). The market maker may not read the
// market data module, so it builds the series from the trade events it
// receives and keeps it in its own file under DataDir. Days without a trade
// have no entry.
type closeHistory struct {
	path string // "" = memory only
	keep int
	days map[types.SymbolCode][]dayClose // oldest first
}

func newCloseHistory(dataDir string, windowDays int) (*closeHistory, error) {
	h := &closeHistory{keep: windowDays + 2, days: map[types.SymbolCode][]dayClose{}}
	if h.keep < 3 {
		h.keep = 3
	}
	if dataDir == "" {
		return h, nil
	}
	dir := filepath.Join(dataDir, "mm")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return h, err
	}
	h.path = filepath.Join(dir, "daily_closes.json")
	b, err := os.ReadFile(h.path)
	if os.IsNotExist(err) {
		return h, nil
	}
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(b, &h.days); err != nil {
		h.days = map[types.SymbolCode][]dayClose{}
		return h, err
	}
	for _, d := range h.days {
		sort.SliceStable(d, func(i, j int) bool { return d[i].Day < d[j].Day })
	}
	return h, nil
}

// record sets the close of a trading day and reports whether a new day was
// started (the moment worth persisting).
func (h *closeHistory) record(symbol types.SymbolCode, day string, price types.Cents) (newDay bool) {
	if day == "" || price <= 0 {
		return false
	}
	d := h.days[symbol]
	if n := len(d); n > 0 {
		switch {
		case d[n-1].Day == day:
			d[n-1].Close = price
			return false
		case d[n-1].Day > day:
			return false // late event for a past day
		}
	}
	d = append(d, dayClose{Day: day, Close: price})
	if len(d) > h.keep {
		d = append([]dayClose(nil), d[len(d)-h.keep:]...)
	}
	h.days[symbol] = d
	return true
}

// before returns the closes of the days strictly before `day`, oldest first.
func (h *closeHistory) before(symbol types.SymbolCode, day string) []types.Cents {
	var out []types.Cents
	for _, d := range h.days[symbol] {
		if day == "" || d.Day < day {
			out = append(out, d.Close)
		}
	}
	return out
}

func (h *closeHistory) save() error {
	if h.path == "" {
		return nil
	}
	b, err := json.Marshal(h.days)
	if err != nil {
		return err
	}
	tmp := h.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, h.path)
}
