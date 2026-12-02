// Package admin: back office — parameter versions, manual halts, risk actions,
// restricted list, audit log, reconcile, and session status views (doc 7.2).
//
// Contract: serves /admin/v1/* of contracts/openapi.yaml; requires Auth.IsAdmin
// (Bearer ESM_ADMIN_TOKEN). Acts through ports.SessionControl and ports.Ledger;
// does not reimplement SessionControl or register gateway-owned routes.
package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

// Service is the admin module.
type Service struct {
	deps ports.Deps
	st   persist
}

// New is the only constructor cmd/exchange calls.
func New(deps ports.Deps) *Service {
	return &Service{
		deps: deps,
		st: persist{
			db:      deps.DB,
			dataDir: deps.DataDir,
			cfgDir:  deps.ConfigDir,
		},
	}
}

func (s *Service) Name() string { return "admin" }

func (s *Service) Routes(mux *http.ServeMux) {
	// openapi.yaml admin
	mux.HandleFunc("POST /admin/v1/halts", s.handleHalt)
	mux.HandleFunc("POST /admin/v1/halts/{id}/resume", s.handleResume)
	mux.HandleFunc("GET /admin/v1/params", s.handleListParams)
	mux.HandleFunc("POST /admin/v1/params", s.handleCreateParam)
	mux.HandleFunc("POST /admin/v1/accounts/{id}/restrict", s.handleRestrictAccount)
	mux.HandleFunc("GET /admin/v1/restricted-list", s.handleGetRestricted)
	mux.HandleFunc("PUT /admin/v1/restricted-list", s.handlePutRestricted)
	mux.HandleFunc("GET /admin/v1/audit-log", s.handleAuditLog)
	mux.HandleFunc("POST /admin/v1/reconcile", s.handleReconcile)

	// SessionControl surfaces for ops (not yet in openapi admin; see report).
	// Paths stay under /admin/v1/* so they do not collide with gateway /internal/v1/*.
	mux.HandleFunc("POST /admin/v1/reference-prices", s.handlePublishRPs)
	mux.HandleFunc("GET /admin/v1/symbols/{code}/close", s.handleClose)
	mux.HandleFunc("GET /admin/v1/symbols/{code}/status", s.handleStatus)
	mux.HandleFunc("GET /admin/v1/market-rules", s.handleGetMarketRules)
	mux.HandleFunc("PUT /admin/v1/market-rules", s.handlePutMarketRules)
}

func (s *Service) Run(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

func (s *Service) requireAdmin(w http.ResponseWriter, r *http.Request) (actor string, ok bool) {
	if s.deps.Auth == nil || !s.deps.Auth.IsAdmin(r) {
		writeErr(w, 401, "unauthorized", "需要管理员令牌")
		return "", false
	}
	if id, ok := s.deps.Auth.AccountFrom(r); ok && id != "" {
		return string(id), true
	}
	return "admin", true
}

func (s *Service) ts() types.TS {
	if s.deps.Clock != nil {
		return types.TS(s.deps.Clock.Now().UnixMilli())
	}
	return 0
}

func (s *Service) handleHalt(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	if s.deps.Control == nil {
		writeErr(w, 503, "unavailable", "盘段控制未就绪")
		return
	}
	var body struct {
		Scope          string           `json:"scope"`
		Symbol         types.SymbolCode `json:"symbol"`
		MatchID        string           `json:"match_id"`
		Reason         types.HaltReason `json:"reason"`
		Detail         string           `json:"detail"`
		SecondApprover string           `json:"second_approver"`
		ExpectedResume types.TS         `json:"expected_resume_at"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Scope == "" || body.Reason == "" {
		writeErr(w, 400, "invalid", "scope 与 reason 必填")
		return
	}
	if body.Scope == "market" && strings.TrimSpace(body.SecondApprover) == "" {
		writeErr(w, 400, "invalid", "全市场停牌需要 second_approver")
		return
	}
	if body.Reason == types.HaltNone {
		body.Reason = types.HaltManual
	}
	ev, err := s.deps.Control.HaltUntil(r.Context(), body.Scope, body.Symbol, body.MatchID, body.Reason, body.Detail, body.ExpectedResume)
	if err != nil {
		fail(w, err)
		return
	}
	detail, _ := json.Marshal(map[string]any{
		"scope": body.Scope, "symbol": body.Symbol, "match_id": body.MatchID,
		"reason": body.Reason, "second_approver": body.SecondApprover,
		"halt_id": strconv.FormatUint(ev.ID, 10),
	})
	_ = s.st.audit(r.Context(), actor, "halt", string(body.Symbol), string(detail), s.ts())
	writeJSON(w, 200, ev)
}

func (s *Service) handleResume(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	if s.deps.Control == nil {
		writeErr(w, 503, "unavailable", "盘段控制未就绪")
		return
	}
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, "invalid", "停牌编号不正确")
		return
	}
	if err := s.deps.Control.Resume(r.Context(), id); err != nil {
		fail(w, err)
		return
	}
	_ = s.st.audit(r.Context(), actor, "resume", r.PathValue("id"), "{}", s.ts())
	writeJSON(w, 200, map[string]string{"id": r.PathValue("id")})
}

func (s *Service) handleListParams(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	items, err := s.st.listParams()
	if err != nil {
		fail(w, err)
		return
	}
	if items == nil {
		items = []ParamVersion{}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Service) handleCreateParam(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	var body struct {
		Version string          `json:"version"`
		Note    string          `json:"note"`
		Content json.RawMessage `json:"content"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, err)
		return
	}
	pv, err := s.st.createParam(body.Version, body.Note, actor, body.Content, s.ts())
	if err != nil {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "exists"):
			writeErr(w, 409, "conflict", "该参数版本已存在，旧版本不可改")
		case strings.Contains(msg, "missing"):
			writeErr(w, 400, "invalid", msg)
		default:
			fail(w, err)
		}
		return
	}
	detail, _ := json.Marshal(map[string]string{"version": pv.Version, "note": pv.Note})
	_ = s.st.audit(r.Context(), actor, "params.create", pv.Version, string(detail), s.ts())
	writeJSON(w, 200, pv)
}

func (s *Service) handleRestrictAccount(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeErr(w, 400, "invalid", "缺少账户 id")
		return
	}
	var body struct {
		Status string `json:"status"` // active | restricted | frozen
		Reason string `json:"reason"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, err)
		return
	}
	switch body.Status {
	case "active", "restricted", "frozen":
	default:
		writeErr(w, 400, "invalid", "status 应为 active、restricted 或 frozen")
		return
	}
	if _, err := s.deps.Ledger.Account(r.Context(), types.AccountID(id)); err != nil {
		fail(w, err)
		return
	}
	if err := s.st.setAccountStatus(r.Context(), id, body.Status); err != nil {
		fail(w, err)
		return
	}
	detail, _ := json.Marshal(map[string]string{"status": body.Status, "reason": body.Reason})
	_ = s.st.audit(r.Context(), actor, "account.restrict", id, string(detail), s.ts())
	acct, err := s.deps.Ledger.Account(r.Context(), types.AccountID(id))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, acct)
}

func (s *Service) handleGetRestricted(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	items, err := s.st.listRestricted(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	if items == nil {
		items = []RestrictedItem{}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Service) handlePutRestricted(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	var body struct {
		Items []RestrictedItem `json:"items"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Items == nil {
		body.Items = []RestrictedItem{}
	}
	for i, it := range body.Items {
		if it.AccountID == "" {
			writeErr(w, 400, "invalid", fmt.Sprintf("items[%d].account_id 必填", i))
			return
		}
		if it.Reason == "" {
			writeErr(w, 400, "invalid", fmt.Sprintf("items[%d].reason 必填", i))
			return
		}
	}
	if err := s.st.replaceRestricted(r.Context(), body.Items, s.ts()); err != nil {
		fail(w, err)
		return
	}
	detail, _ := json.Marshal(map[string]int{"count": len(body.Items)})
	_ = s.st.audit(r.Context(), actor, "restricted.put", "*", string(detail), s.ts())
	items, err := s.st.listRestricted(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	if items == nil {
		items = []RestrictedItem{}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Service) handleAuditLog(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := s.st.listAudit(r.Context(), limit)
	if err != nil {
		fail(w, err)
		return
	}
	if items == nil {
		items = []AuditEntry{}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Service) handleReconcile(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	if s.deps.Ledger == nil {
		writeErr(w, 503, "unavailable", "账务未就绪")
		return
	}
	okBal, problems, err := s.deps.Ledger.Reconcile(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	if problems == nil {
		problems = []string{}
	}
	detail, _ := json.Marshal(map[string]any{"ok": okBal, "problems": problems})
	_ = s.st.audit(r.Context(), actor, "reconcile", "*", string(detail), s.ts())
	writeJSON(w, 200, map[string]any{"ok": okBal, "problems": problems})
}

func (s *Service) handlePublishRPs(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	if s.deps.Control == nil {
		writeErr(w, 503, "unavailable", "盘段控制未就绪")
		return
	}
	var body struct {
		Items []types.ReferencePrice `json:"items"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, err)
		return
	}
	if len(body.Items) == 0 {
		writeErr(w, 400, "invalid", "items 不能为空")
		return
	}
	if err := s.deps.Control.PublishRPs(r.Context(), body.Items); err != nil {
		fail(w, err)
		return
	}
	syms := make([]string, 0, len(body.Items))
	for _, it := range body.Items {
		syms = append(syms, string(it.Symbol))
	}
	detail, _ := json.Marshal(map[string]any{"count": len(body.Items), "symbols": syms})
	_ = s.st.audit(r.Context(), actor, "rp.publish", strings.Join(syms, ","), string(detail), s.ts())
	writeJSON(w, 200, map[string]int{"count": len(body.Items)})
}

func (s *Service) handleClose(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if s.deps.Control == nil {
		writeErr(w, 503, "unavailable", "盘段控制未就绪")
		return
	}
	out, err := s.deps.Control.Close(r.Context(), types.SymbolCode(r.PathValue("code")))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, out)
}

func (s *Service) handleStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if s.deps.Control == nil {
		writeErr(w, 503, "unavailable", "盘段控制未就绪")
		return
	}
	code := types.SymbolCode(r.PathValue("code"))
	ctx := r.Context()

	halts, err := s.deps.Control.Halts(ctx, code, 20)
	if err != nil {
		fail(w, err)
		return
	}
	if halts == nil {
		halts = []types.HaltEvent{}
	}
	rps, err := s.deps.Control.ReferencePrices(ctx, code, 10)
	if err != nil {
		fail(w, err)
		return
	}
	if rps == nil {
		rps = []types.ReferencePrice{}
	}
	match, hasMatch, err := s.deps.Control.NextMatch(ctx, code)
	if err != nil {
		fail(w, err)
		return
	}
	settlement, hasSettle, err := s.deps.Control.LastSettlement(ctx, code)
	if err != nil {
		fail(w, err)
		return
	}
	closeInfo, closeErr := s.deps.Control.Close(ctx, code)
	rules, _ := s.deps.Control.MarketRules(ctx)

	out := map[string]any{
		"symbol":           code,
		"halts":            halts,
		"reference_prices": rps,
		"market_rules":     rules,
	}
	if hasMatch {
		out["next_match"] = match
	}
	if hasSettle {
		out["last_settlement"] = settlement
	}
	if closeErr == nil {
		out["close"] = closeInfo
	}
	if s.deps.Market != nil {
		if st, ok := s.deps.Market.State(code); ok {
			out["state"] = st
			if st.ResumeCountdownSec > 0 {
				out["resume_countdown_sec"] = st.ResumeCountdownSec
				out["resume_at"] = st.ResumeAt
			}
		}
		if stock, ok := s.deps.Market.Stock(code); ok {
			out["stock"] = stock
		}
	}
	writeJSON(w, 200, out)
}

func (s *Service) handleGetMarketRules(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if s.deps.Control == nil {
		writeErr(w, 503, "unavailable", "盘段控制未就绪")
		return
	}
	rules, err := s.deps.Control.MarketRules(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, rules)
}

func (s *Service) handlePutMarketRules(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	if s.deps.Control == nil {
		writeErr(w, 503, "unavailable", "盘段控制未就绪")
		return
	}
	var body types.MarketRules
	if err := decode(r, &body); err != nil {
		fail(w, err)
		return
	}
	if err := s.deps.Control.SetMarketRules(r.Context(), body); err != nil {
		fail(w, err)
		return
	}
	detail, _ := json.Marshal(body)
	_ = s.st.audit(r.Context(), actor, "market_rules.put", "*", string(detail), s.ts())
	rules, err := s.deps.Control.MarketRules(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, rules)
}

var _ ports.Module = (*Service)(nil)
