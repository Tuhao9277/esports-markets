package marketdata

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"esm/exchange/pkg/types"
)

// Limits of contracts/openapi.yaml.
const (
	defaultLimit      = 50
	maxLimit          = 500
	defaultKlineLimit = 500
	maxKlineLimit     = 2000
)

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]apiError{"error": {Code: code, Message: message}})
}

func writeItems[T any](w http.ResponseWriter, items []T) {
	if items == nil {
		items = []T{}
	}
	writeJSON(w, http.StatusOK, map[string][]T{"items": items})
}

// symbolParam validates {code} and answers the error itself when it is not a
// listed symbol.
func (s *Service) symbolParam(w http.ResponseWriter, r *http.Request) (types.SymbolCode, bool) {
	code := r.PathValue("code")
	if !validCode(code) {
		writeError(w, http.StatusBadRequest, "bad_request", "code must be 6 digits")
		return "", false
	}
	if !s.known(types.SymbolCode(code)) {
		writeError(w, http.StatusNotFound, "unknown_symbol", "no such symbol: "+code)
		return "", false
	}
	return types.SymbolCode(code), true
}

// intParam reads an optional integer query parameter; ok is false after it
// has answered 400.
func intParam(w http.ResponseWriter, r *http.Request, name string, def, min int64) (v int64, ok bool) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def, true
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < min {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("%s must be an integer >= %d", name, min))
		return 0, false
	}
	return v, true
}

func (s *Service) handleDepth(w http.ResponseWriter, r *http.Request) {
	code, ok := s.symbolParam(w, r)
	if !ok {
		return
	}
	levels, ok := intParam(w, r, "levels", 5, 1)
	if !ok {
		return
	}
	if levels != 5 && levels != 10 {
		writeError(w, http.StatusBadRequest, "bad_request", "levels must be 5 or 10")
		return
	}
	writeJSON(w, http.StatusOK, s.depth(code, int(levels)))
}

// depth returns the book built from depth events. Before the first event it
// asks the engine, and failing that reports an empty book.
func (s *Service) depth(code types.SymbolCode, levels int) types.DepthSnapshot {
	s.mu.RLock()
	sym := s.syms[code]
	var d types.DepthSnapshot
	has := sym != nil && sym.hasDepth
	if has {
		d = sym.depth
	}
	s.mu.RUnlock()
	if !has {
		d = emptyDepth(code)
		if s.deps.Market != nil {
			if live, ok := s.deps.Market.Depth(code, levels); ok {
				d = live
			}
		}
		if d.TS == 0 {
			d.TS = s.now()
		}
	}
	d.Symbol = code
	d.Bids, d.Asks = topLevels(d.Bids, levels), topLevels(d.Asks, levels)
	return d
}

func (s *Service) handleTrades(w http.ResponseWriter, r *http.Request) {
	code, ok := s.symbolParam(w, r)
	if !ok {
		return
	}
	limit, ok := intParam(w, r, "limit", defaultLimit, 1)
	if !ok {
		return
	}
	writeItems(w, s.Trades(code, int(min(limit, maxLimit))))
}

func (s *Service) handleKlines(w http.ResponseWriter, r *http.Request) {
	code, ok := s.symbolParam(w, r)
	if !ok {
		return
	}
	interval := r.URL.Query().Get("interval")
	if !validInterval(interval) {
		writeError(w, http.StatusBadRequest, "bad_request", "interval must be one of 1m, 5m, 15m, 1h, 1d")
		return
	}
	from, ok := intParam(w, r, "from", 0, 0)
	if !ok {
		return
	}
	to, ok := intParam(w, r, "to", 0, 0)
	if !ok {
		return
	}
	limit, ok := intParam(w, r, "limit", defaultKlineLimit, 1)
	if !ok {
		return
	}
	writeItems(w, s.Klines(code, interval, types.TS(from), types.TS(to), int(min(limit, maxKlineLimit))))
}

func (s *Service) handleTickers(w http.ResponseWriter, r *http.Request) {
	writeItems(w, s.Tickers())
}
