// Package gateway is the public REST API (auth, symbols, orders, account)
// and the internal API the settlement service writes to. It also proxies
// /api/v1/data/* to the settlement service. Market routes and /ws belong
// to the marketdata module and are not registered here.
package gateway

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"esm/exchange/internal/config"
	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

const devInternalToken = "dev-internal"

// Service implements ports.Module and ports.Auth.
type Service struct {
	deps          ports.Deps
	grant         types.Cents
	internalToken string
	adminToken    string
	dataAPI       *url.URL
}

func New(deps ports.Deps, cfg *config.Config) *Service {
	token := os.Getenv("ESM_INTERNAL_TOKEN")
	if token == "" {
		token = devInternalToken
		log.Printf("gateway: ESM_INTERNAL_TOKEN is unset; the internal API accepts the dev default")
	}
	raw := os.Getenv("ESM_DATA_API")
	if raw == "" {
		raw = "http://127.0.0.1:8090"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		log.Printf("gateway: ESM_DATA_API %q is not a URL; using http://127.0.0.1:8090", raw)
		u, _ = url.Parse("http://127.0.0.1:8090")
	}
	return &Service{
		deps:          deps,
		grant:         cfg.Market.Accounts.RegistrationGrant,
		internalToken: token,
		adminToken:    os.Getenv("ESM_ADMIN_TOKEN"),
		dataAPI:       u,
	}
}

func (s *Service) Name() string { return "gateway" }

func (s *Service) Run(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

func (s *Service) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/auth/register", s.register)
	mux.HandleFunc("POST /api/v1/auth/login", s.login)
	mux.HandleFunc("GET /api/v1/symbols", s.symbols)
	mux.HandleFunc("GET /api/v1/symbols/{code}", s.symbol)
	mux.HandleFunc("GET /api/v1/symbols/{code}/halts", s.halts)
	mux.HandleFunc("GET /api/v1/symbols/{code}/reference-prices", s.referencePrices)
	mux.HandleFunc("POST /api/v1/orders/preview", s.preview)
	mux.HandleFunc("POST /api/v1/orders", s.placeOrder)
	mux.HandleFunc("GET /api/v1/orders", s.listOrders)
	mux.HandleFunc("GET /api/v1/orders/{id}", s.getOrder)
	mux.HandleFunc("DELETE /api/v1/orders/{id}", s.cancelOrder)
	mux.HandleFunc("GET /api/v1/fills", s.fills)
	mux.HandleFunc("GET /api/v1/account", s.account)
	mux.HandleFunc("GET /api/v1/positions", s.positions)
	mux.HandleFunc("GET /api/v1/account/ledger", s.ledgerEntries)
	mux.HandleFunc("GET /api/v1/account/equity-curve", s.equity)
	mux.HandleFunc("POST /internal/v1/listings", s.listing)
	mux.HandleFunc("PUT /internal/v1/matches/{match_id}", s.putMatch)
	mux.HandleFunc("POST /internal/v1/reference-prices", s.publishRPs)
	mux.HandleFunc("GET /internal/v1/symbols/{code}/close", s.closePrice)
	mux.HandleFunc("POST /internal/v1/halts", s.halt)
	mux.HandleFunc("POST /internal/v1/halts/{id}/resume", s.resume)
	mux.HandleFunc("POST /internal/v1/reconcile", s.reconcile)
	mux.Handle("/api/v1/data/", s.dataProxy())
}

func (s *Service) AccountFrom(r *http.Request) (types.AccountID, bool) {
	tok, ok := bearer(r)
	if !ok || s.deps.DB == nil {
		return "", false
	}
	var id string
	err := s.deps.DB.QueryRowContext(r.Context(), `SELECT account_id FROM auth_tokens WHERE token = ?`, tok).Scan(&id)
	if err != nil || id == "" {
		return "", false
	}
	return types.AccountID(id), true
}

func (s *Service) IsAdmin(r *http.Request) bool {
	tok, ok := bearer(r)
	if !ok {
		return false
	}
	if s.adminToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(s.adminToken)) == 1 {
		return true
	}
	var admin int
	err := s.deps.DB.QueryRowContext(r.Context(), `SELECT is_admin FROM auth_tokens WHERE token = ?`, tok).Scan(&admin)
	return err == nil && admin == 1
}

func (s *Service) register(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Nickname string `json:"nickname"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, err)
		return
	}
	if !validNickname(body.Nickname) {
		writeErr(w, 400, "invalid", "昵称需要 2 到 20 个字符，不能有空格")
		return
	}
	acct, err := s.deps.Ledger.CreateAccount(r.Context(), body.Nickname, "user", s.grant)
	if err != nil {
		fail(w, err)
		return
	}
	tok, err := s.issueToken(r.Context(), acct.ID)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"token": tok, "account": acct})
}

func (s *Service) login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Nickname string `json:"nickname"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, err)
		return
	}
	books, ok := s.books(w)
	if !ok {
		return
	}
	acct, err := books.AccountByNickname(r.Context(), body.Nickname)
	if err != nil {
		fail(w, err)
		return
	}
	if acct.Kind != "user" {
		writeErr(w, 404, "not_found", "没有这个昵称")
		return
	}
	tok, err := s.issueToken(r.Context(), acct.ID)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"token": tok, "account": acct})
}

func (s *Service) symbols(w http.ResponseWriter, r *http.Request) {
	stocks := s.deps.Market.Stocks()
	items := make([]symbolView, 0, len(stocks))
	for _, stock := range stocks {
		if v, ok := s.view(r.Context(), stock.Code); ok {
			items = append(items, v)
		}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Service) symbol(w http.ResponseWriter, r *http.Request) {
	v, ok := s.view(r.Context(), types.SymbolCode(r.PathValue("code")))
	if !ok {
		writeErr(w, 404, "not_found", "没有这个标的")
		return
	}
	writeJSON(w, 200, v)
}

func (s *Service) halts(w http.ResponseWriter, r *http.Request) {
	items, err := s.deps.Control.Halts(r.Context(), types.SymbolCode(r.PathValue("code")), limitOf(r))
	if err != nil {
		fail(w, err)
		return
	}
	if items == nil {
		items = []types.HaltEvent{}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Service) referencePrices(w http.ResponseWriter, r *http.Request) {
	items, err := s.deps.Control.ReferencePrices(r.Context(), types.SymbolCode(r.PathValue("code")), limitOf(r))
	if err != nil {
		fail(w, err)
		return
	}
	if items == nil {
		items = []types.ReferencePrice{}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Service) preview(w http.ResponseWriter, r *http.Request) {
	id, ok := s.user(w, r)
	if !ok {
		return
	}
	var req types.NewOrderRequest
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	req.AccountID = id
	act, ok := s.activity(w)
	if !ok {
		return
	}
	out, err := act.Preview(r.Context(), req)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, out)
}

func (s *Service) placeOrder(w http.ResponseWriter, r *http.Request) {
	id, ok := s.user(w, r)
	if !ok {
		return
	}
	var req types.NewOrderRequest
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	req.AccountID = id
	order, err := s.deps.Trading.PlaceOrder(r.Context(), req)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, order)
}

func (s *Service) listOrders(w http.ResponseWriter, r *http.Request) {
	id, ok := s.user(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	openOnly := q.Get("open") == "true" || q.Get("open") == "1"
	act, ok := s.activity(w)
	if !ok {
		return
	}
	items, err := act.Orders(r.Context(), id, types.SymbolCode(q.Get("symbol")), openOnly, limitOf(r))
	if err != nil {
		fail(w, err)
		return
	}
	if items == nil {
		items = []types.Order{}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Service) getOrder(w http.ResponseWriter, r *http.Request) {
	id, ok := s.user(w, r)
	if !ok {
		return
	}
	oid, ok := orderID(w, r)
	if !ok {
		return
	}
	order, err := s.deps.Trading.GetOrder(r.Context(), id, oid)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, order)
}

func (s *Service) cancelOrder(w http.ResponseWriter, r *http.Request) {
	id, ok := s.user(w, r)
	if !ok {
		return
	}
	oid, ok := orderID(w, r)
	if !ok {
		return
	}
	order, err := s.deps.Trading.CancelOrder(r.Context(), id, oid)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, order)
}

func (s *Service) fills(w http.ResponseWriter, r *http.Request) {
	id, ok := s.user(w, r)
	if !ok {
		return
	}
	act, ok := s.activity(w)
	if !ok {
		return
	}
	items, err := act.Fills(r.Context(), id, types.SymbolCode(r.URL.Query().Get("symbol")), limitOf(r))
	if err != nil {
		fail(w, err)
		return
	}
	if items == nil {
		items = []types.Fill{}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Service) account(w http.ResponseWriter, r *http.Request) {
	id, ok := s.user(w, r)
	if !ok {
		return
	}
	acct, err := s.deps.Ledger.Account(r.Context(), id)
	if err != nil {
		fail(w, err)
		return
	}
	_, mv, realized, err := s.positionViews(r.Context(), id)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, accountView{
		Account:     acct,
		Available:   acct.Available(),
		MarketValue: mv,
		Equity:      acct.Cash + mv,
		RealizedPnL: realized,
	})
}

func (s *Service) positions(w http.ResponseWriter, r *http.Request) {
	id, ok := s.user(w, r)
	if !ok {
		return
	}
	acct, err := s.deps.Ledger.Account(r.Context(), id)
	if err != nil {
		fail(w, err)
		return
	}
	items, mv, _, err := s.positionViews(r.Context(), id)
	if err != nil {
		fail(w, err)
		return
	}
	equity := acct.Cash + mv
	for i := range items {
		if equity > 0 {
			items[i].Concentration = float64(items[i].MarketValue) / float64(equity) * 100
		}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Service) ledgerEntries(w http.ResponseWriter, r *http.Request) {
	id, ok := s.user(w, r)
	if !ok {
		return
	}
	items, err := s.deps.Ledger.Entries(r.Context(), id, limitOf(r))
	if err != nil {
		fail(w, err)
		return
	}
	if items == nil {
		items = []types.LedgerEntry{}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Service) equity(w http.ResponseWriter, r *http.Request) {
	id, ok := s.user(w, r)
	if !ok {
		return
	}
	books, ok := s.books(w)
	if !ok {
		return
	}
	items, err := books.EquityCurve(r.Context(), id, limitOf(r))
	if err != nil {
		fail(w, err)
		return
	}
	if items == nil {
		items = []types.EquityPoint{}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Service) listing(w http.ResponseWriter, r *http.Request) {
	if !s.internal(w, r) {
		return
	}
	var body struct {
		Stock     types.Stock          `json:"stock"`
		Initial   types.ReferencePrice `json:"initial"`
		PrevClose types.Cents          `json:"prev_close"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, err)
		return
	}
	body.Initial.PrevClose = body.PrevClose
	if err := s.deps.Control.List(r.Context(), body.Stock, body.Initial); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"code": string(body.Stock.Code)})
}

func (s *Service) putMatch(w http.ResponseWriter, r *http.Request) {
	if !s.internal(w, r) {
		return
	}
	var m types.Match
	if err := decode(r, &m); err != nil {
		fail(w, err)
		return
	}
	m.ID = r.PathValue("match_id")
	if err := s.deps.Control.UpsertMatch(r.Context(), m); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"id": m.ID})
}

func (s *Service) publishRPs(w http.ResponseWriter, r *http.Request) {
	if !s.internal(w, r) {
		return
	}
	var body struct {
		Items []types.ReferencePrice `json:"items"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, err)
		return
	}
	if err := s.deps.Control.PublishRPs(r.Context(), body.Items); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]int{"count": len(body.Items)})
}

func (s *Service) closePrice(w http.ResponseWriter, r *http.Request) {
	if !s.internal(w, r) {
		return
	}
	out, err := s.deps.Control.Close(r.Context(), types.SymbolCode(r.PathValue("code")))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, out)
}

func (s *Service) halt(w http.ResponseWriter, r *http.Request) {
	if !s.internal(w, r) {
		return
	}
	var body struct {
		Scope    string           `json:"scope"`
		Symbol   types.SymbolCode `json:"symbol"`
		MatchID  string           `json:"match_id"`
		Reason   types.HaltReason `json:"reason"`
		Detail   string           `json:"detail"`
		Expected types.TS         `json:"expected_resume_at"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, err)
		return
	}
	ev, err := s.deps.Control.HaltUntil(r.Context(), body.Scope, body.Symbol, body.MatchID, body.Reason, body.Detail, body.Expected)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, ev)
}

func (s *Service) resume(w http.ResponseWriter, r *http.Request) {
	if !s.internal(w, r) {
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
	writeJSON(w, 200, map[string]string{"id": r.PathValue("id")})
}

func (s *Service) reconcile(w http.ResponseWriter, r *http.Request) {
	if !s.internal(w, r) {
		return
	}
	ok, problems, err := s.deps.Ledger.Reconcile(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	if problems == nil {
		problems = []string{}
	}
	writeJSON(w, 200, map[string]any{"ok": ok, "problems": problems})
}

func (s *Service) dataProxy() http.Handler {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(s.dataAPI)
			pr.Out.URL.Path = "/data/v1" + strings.TrimPrefix(pr.In.URL.Path, "/api/v1/data")
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("gateway: data proxy: %v", err)
			writeErr(w, 502, "data_unavailable", "数据服务暂时不可用")
		},
	}
}

type symbolView struct {
	Stock          types.Stock              `json:"stock"`
	State          types.SymbolState        `json:"state"`
	Ticker         types.Ticker             `json:"ticker"`
	NextMatch      *types.Match             `json:"next_match,omitempty"`
	LastSettlement *types.SettlementSummary `json:"last_settlement,omitempty"`
}

type accountView struct {
	Account     types.Account `json:"account"`
	Available   types.Cents   `json:"available"`
	MarketValue types.Cents   `json:"market_value"`
	Equity      types.Cents   `json:"equity"`
	RealizedPnL types.Cents   `json:"realized_pnl"`
}

type positionView struct {
	Symbol        types.SymbolCode `json:"symbol"`
	Name          string           `json:"name"`
	Qty           types.Qty        `json:"qty"`
	Frozen        types.Qty        `json:"frozen"`
	AvgCost       types.Cents      `json:"avg_cost"`
	Last          types.Cents      `json:"last"`
	MarketValue   types.Cents      `json:"market_value"`
	Unrealized    types.Cents      `json:"unrealized_pnl"`
	Realized      types.Cents      `json:"realized_pnl"`
	Concentration float64          `json:"concentration_pct"`
}

func (s *Service) view(ctx context.Context, code types.SymbolCode) (symbolView, bool) {
	stock, ok := s.deps.Market.Stock(code)
	if !ok {
		return symbolView{}, false
	}
	state, _ := s.deps.Market.State(code)
	var ticker types.Ticker
	if src, ok := s.deps.Market.(ports.LiveTicker); ok {
		ticker, _ = src.Ticker(code)
	}
	v := symbolView{Stock: stock, State: state, Ticker: ticker}
	if m, ok, err := s.deps.Control.NextMatch(ctx, code); err == nil && ok {
		v.NextMatch = &m
	}
	if setl, ok, err := s.deps.Control.LastSettlement(ctx, code); err == nil && ok {
		v.LastSettlement = &setl
	}
	return v, true
}

func (s *Service) positionViews(ctx context.Context, id types.AccountID) ([]positionView, types.Cents, types.Cents, error) {
	rows, err := s.deps.Ledger.Positions(ctx, id)
	if err != nil {
		return nil, 0, 0, err
	}
	items := make([]positionView, 0, len(rows))
	var mv, realized types.Cents
	for _, p := range rows {
		if p.Qty == 0 && p.Frozen == 0 && p.RealizedPnL == 0 {
			continue
		}
		mark := s.mark(p.Symbol)
		value := types.Cents(int64(mark) * int64(p.Qty))
		var avg types.Cents
		if p.Qty > 0 {
			avg = types.Cents(int64(p.CostAmount) / int64(p.Qty))
		}
		name := string(p.Symbol)
		if stock, ok := s.deps.Market.Stock(p.Symbol); ok && stock.Name != "" {
			name = stock.Name
		}
		items = append(items, positionView{
			Symbol: p.Symbol, Name: name, Qty: p.Qty, Frozen: p.Frozen,
			AvgCost: avg, Last: mark, MarketValue: value,
			Unrealized: value - p.CostAmount, Realized: p.RealizedPnL,
		})
		mv += value
		realized += p.RealizedPnL
	}
	return items, mv, realized, nil
}

func (s *Service) mark(symbol types.SymbolCode) types.Cents {
	state, ok := s.deps.Market.State(symbol)
	if !ok {
		return 0
	}
	if state.Last > 0 {
		return state.Last
	}
	if state.PrevClose > 0 {
		return state.PrevClose
	}
	return state.RP
}

func (s *Service) books(w http.ResponseWriter) (ports.LedgerOps, bool) {
	books, ok := s.deps.Ledger.(ports.LedgerOps)
	if !ok {
		writeErr(w, 500, "internal", "服务暂时不可用")
		return nil, false
	}
	return books, true
}

func (s *Service) activity(w http.ResponseWriter) (ports.AccountActivity, bool) {
	act, ok := s.deps.Trading.(ports.AccountActivity)
	if !ok {
		writeErr(w, 500, "internal", "服务暂时不可用")
		return nil, false
	}
	return act, true
}

func (s *Service) user(w http.ResponseWriter, r *http.Request) (types.AccountID, bool) {
	id, ok := s.AccountFrom(r)
	if !ok {
		writeErr(w, 401, "unauthorized", "请先登录")
		return "", false
	}
	return id, true
}

func (s *Service) internal(w http.ResponseWriter, r *http.Request) bool {
	got := r.Header.Get("X-Internal-Token")
	if subtle.ConstantTimeCompare([]byte(got), []byte(s.internalToken)) != 1 {
		writeErr(w, 401, "unauthorized", "内部接口令牌不正确")
		return false
	}
	return true
}

func (s *Service) issueToken(ctx context.Context, id types.AccountID) (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(buf[:])
	_, err := s.deps.DB.ExecContext(ctx, `INSERT INTO auth_tokens(token, account_id, is_admin, created_ms) VALUES(?,?,0,?)`,
		tok, string(id), s.deps.Clock.Now().UnixMilli())
	return tok, err
}

func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	const p = "Bearer "
	if !strings.HasPrefix(h, p) || len(h) == len(p) {
		return "", false
	}
	return strings.TrimSpace(h[len(p):]), true
}

func validNickname(s string) bool {
	if s == "" || s != strings.TrimSpace(s) {
		return false
	}
	n := utf8.RuneCountInString(s)
	if n < 2 || n > 20 {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func limitOf(r *http.Request) int {
	n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if n <= 0 {
		n = 50
	}
	if n > 500 {
		n = 500
	}
	return n
}

func orderID(w http.ResponseWriter, r *http.Request) (types.OrderID, bool) {
	n, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, "invalid", "委托编号不正确")
		return 0, false
	}
	return types.OrderID(n), true
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		return &ports.Error{Status: 400, Code: "invalid", Message: "请求体不是合法的 JSON"}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

func fail(w http.ResponseWriter, err error) {
	var pe *ports.Error
	switch {
	case errors.As(err, &pe):
		writeErr(w, pe.Status, pe.Code, pe.Message)
	case errors.Is(err, ports.ErrNotFound):
		writeErr(w, 404, "not_found", "没有找到")
	case errors.Is(err, ports.ErrNicknameTaken):
		writeErr(w, 409, "nickname_taken", "这个昵称已经被使用")
	case errors.Is(err, ports.ErrConflict):
		writeErr(w, 409, "conflict", "内容与已有记录不一致")
	case errors.Is(err, ports.ErrUnprocessable):
		writeErr(w, 422, "invalid", err.Error())
	default:
		log.Printf("gateway: %v", err)
		writeErr(w, 500, "internal", "服务暂时不可用")
	}
}

var (
	_ ports.Module = (*Service)(nil)
	_ ports.Auth   = (*Service)(nil)
)
