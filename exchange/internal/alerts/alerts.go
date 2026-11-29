// Package alerts: 异动 detection, FactCard, cause recall and slot-template narrative, doc 4.5.
//
// Contract: consumes EventTrade/EventDepth/EventState/EventRP/EventHalt/EventMatch/EventMMQuote
// (and optional "community" events from social); publishes EventAlert; serves
// GET /api/v1/symbols/{code}/alerts and POST /api/v1/alerts/{id}/report.
// Owner and scope: see docs/system-plan.md.
package alerts

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

// Service is the alerts module.
type Service struct {
	deps ports.Deps
	cfg  Config
	det  *detector
	st   persist

	mu     sync.Mutex
	cancel func()
}

// New is the only constructor cmd/exchange calls.
func New(deps ports.Deps) *Service {
	cfg, infos, err := loadConfig(deps.ConfigDir)
	if err != nil {
		log.Printf("alerts: config: %v (using defaults)", err)
		cfg = defaultConfig()
	}
	s := &Service{
		deps: deps,
		cfg:  cfg,
		st:   persist{db: deps.DB, dataDir: deps.DataDir},
	}
	s.det = newDetector(cfg, infos, s)
	if h, err := s.st.loadVolume(); err == nil {
		s.det.loadVolumeHistory(h)
	}
	return s
}

func (s *Service) Name() string { return "alerts" }

func (s *Service) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/symbols/{code}/alerts", s.handleList)
	mux.HandleFunc("POST /api/v1/alerts/{id}/report", s.handleReport)
}

func (s *Service) Run(ctx context.Context) error {
	if s.deps.Bus == nil {
		<-ctx.Done()
		return nil
	}
	ch, cancel := s.deps.Bus.Subscribe("alerts", 4096,
		types.EventTrade, types.EventDepth, types.EventState,
		types.EventRP, types.EventHalt, types.EventMatch, types.EventMMQuote,
		eventCommunity,
	)
	s.mu.Lock()
	s.cancel = cancel
	s.mu.Unlock()
	defer cancel()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	persist := time.NewTicker(30 * time.Second)
	defer persist.Stop()
	purge := time.NewTicker(time.Hour)
	defer purge.Stop()

	for {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			s.det.flush(s.nowTS())
			hist := s.det.volumeHistory()
			s.mu.Unlock()
			_ = s.st.saveVolume(hist)
			return nil
		case e, ok := <-ch:
			if !ok {
				return nil
			}
			s.mu.Lock()
			s.det.handle(e, s.nowTS())
			s.mu.Unlock()
		case <-ticker.C:
			s.mu.Lock()
			s.det.tick(s.nowTS())
			s.mu.Unlock()
		case <-persist.C:
			s.mu.Lock()
			if s.det.volDirty {
				s.det.flush(s.nowTS())
				_ = s.st.saveVolume(s.det.volumeHistory())
				s.det.volDirty = false
			}
			s.mu.Unlock()
		case <-purge.C:
			cut := retentionCutoff(s.now(), s.cfg.RetentionDays)
			if _, err := s.st.purge(cut); err != nil {
				log.Printf("alerts: purge: %v", err)
			}
		}
	}
}

func (s *Service) now() time.Time {
	if s.deps.Clock != nil {
		return s.deps.Clock.Now()
	}
	return time.Now()
}

func (s *Service) nowTS() types.TS { return types.TS(s.now().UnixMilli()) }

// emit implements sink: persist then publish.
func (s *Service) emit(a types.Alert, seq uint64) {
	saved, err := s.st.insert(a)
	if err != nil {
		log.Printf("alerts: insert: %v", err)
		return
	}
	if s.deps.Bus != nil {
		s.deps.Bus.Publish(types.Event{
			Type: types.EventAlert, Symbol: saved.Symbol, Seq: seq,
			TS: saved.TriggerAt, Payload: saved,
		})
	}
}

func (s *Service) lastAlertAt(sym types.SymbolCode) types.TS { return s.st.lastAlertAt(sym) }

func (s *Service) resumeExists(sym types.SymbolCode, since types.TS) bool {
	return s.st.resumeExists(sym, since)
}

func (s *Service) handleList(w http.ResponseWriter, r *http.Request) {
	code := types.SymbolCode(r.PathValue("code"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	cut := retentionCutoff(s.now(), s.cfg.RetentionDays)
	items, err := s.st.list(code, limit, cut)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if items == nil {
		items = []types.Alert{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "disclaimer": disclaimer})
}

func (s *Service) handleReport(w http.ResponseWriter, r *http.Request) {
	if s.deps.Auth != nil {
		if _, ok := s.deps.Auth.AccountFrom(r); !ok {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "login required")
			return
		}
	}
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_id", "invalid alert id")
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if err := s.st.report(id, body.Reason); err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "alert not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

var _ ports.Module = (*Service)(nil)
