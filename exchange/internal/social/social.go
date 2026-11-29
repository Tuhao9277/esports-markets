// Package social: community posts, likes, follows, watchlist, heat; and the
// boards of doc 7.1.
//
// Contract: serves the 社区 and 榜单 paths of contracts/openapi.yaml; reads
// ports.MarketData and ports.Ledger; owns posts / post_likes / follows.
// Publishes optional "community" bus events (heat/followers) for alerts.
package social

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"esm/exchange/internal/clock"
	"esm/exchange/internal/config"
	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

const eventCommunity types.EventType = "community"

// Post is the API shape of openapi.yaml Post.
type Post struct {
	ID        string          `json:"id"`
	Symbol    types.SymbolCode `json:"symbol"`
	Author    string          `json:"author"`
	Content   string          `json:"content"`
	ParentID  string          `json:"parent_id,omitempty"`
	Likes     int             `json:"likes"`
	LikedByMe bool            `json:"liked_by_me"`
	CreatedAt types.TS        `json:"created_at"`
}

type BoardItem struct {
	Rank      int     `json:"rank"`
	Code      string  `json:"code,omitempty"`
	Name      string  `json:"name,omitempty"`
	Nickname  string  `json:"nickname,omitempty"`
	Value     string  `json:"value"`
	ChangePct float64 `json:"change_pct,omitempty"`
}

type Service struct {
	deps    ports.Deps
	symbols []config.Symbol
	mu      sync.Mutex
}

func New(deps ports.Deps) *Service {
	s := &Service{deps: deps}
	if deps.ConfigDir != "" {
		if c, err := config.Load(deps.ConfigDir); err == nil {
			s.symbols = c.Symbols
		} else {
			log.Printf("social: config: %v", err)
		}
	}
	return s
}

func (s *Service) Name() string { return "social" }

func (s *Service) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/symbols/{code}/posts", s.handleListPosts)
	mux.HandleFunc("POST /api/v1/symbols/{code}/posts", s.handleCreatePost)
	mux.HandleFunc("POST /api/v1/posts/{id}/like", s.handleLike)
	mux.HandleFunc("DELETE /api/v1/posts/{id}/like", s.handleUnlike)
	mux.HandleFunc("PUT /api/v1/symbols/{code}/follow", s.handleFollow)
	mux.HandleFunc("DELETE /api/v1/symbols/{code}/follow", s.handleUnfollow)
	mux.HandleFunc("GET /api/v1/watchlist", s.handleWatchlist)
	mux.HandleFunc("GET /api/v1/boards/{board}", s.handleBoard)
}

func (s *Service) Run(ctx context.Context) error {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	s.publishHeat()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			s.publishHeat()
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

func (s *Service) account(r *http.Request) (types.AccountID, bool) {
	if s.deps.Auth == nil {
		return "", false
	}
	return s.deps.Auth.AccountFrom(r)
}

func (s *Service) handleListPosts(w http.ResponseWriter, r *http.Request) {
	code := types.SymbolCode(r.PathValue("code"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	before := r.URL.Query().Get("before")
	var me types.AccountID
	if id, ok := s.account(r); ok {
		me = id
	}
	items, err := s.listPosts(r.Context(), code, me, before, limit)
	if err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Service) handleCreatePost(w http.ResponseWriter, r *http.Request) {
	me, ok := s.account(r)
	if !ok {
		writeErr(w, 401, "unauthorized", "login required")
		return
	}
	code := types.SymbolCode(r.PathValue("code"))
	var body struct {
		Content  string `json:"content"`
		ParentID string `json:"parent_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "bad_request", "invalid json")
		return
	}
	body.Content = strings.TrimSpace(body.Content)
	if body.Content == "" || len([]rune(body.Content)) > 500 {
		writeErr(w, 400, "bad_content", "content must be 1..500 characters")
		return
	}
	p, err := s.createPost(r.Context(), code, me, body.Content, body.ParentID)
	if err != nil {
		writeErr(w, 400, "bad_request", err.Error())
		return
	}
	writeJSON(w, 200, p)
}

func (s *Service) handleLike(w http.ResponseWriter, r *http.Request) {
	me, ok := s.account(r)
	if !ok {
		writeErr(w, 401, "unauthorized", "login required")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, "bad_id", "invalid post id")
		return
	}
	if err := s.setLike(r.Context(), id, me, true); err != nil {
		writeErr(w, 404, "not_found", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Service) handleUnlike(w http.ResponseWriter, r *http.Request) {
	me, ok := s.account(r)
	if !ok {
		writeErr(w, 401, "unauthorized", "login required")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, "bad_id", "invalid post id")
		return
	}
	if err := s.setLike(r.Context(), id, me, false); err != nil {
		writeErr(w, 404, "not_found", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Service) handleFollow(w http.ResponseWriter, r *http.Request) {
	me, ok := s.account(r)
	if !ok {
		writeErr(w, 401, "unauthorized", "login required")
		return
	}
	code := types.SymbolCode(r.PathValue("code"))
	if err := s.setFollow(r.Context(), me, code, true); err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Service) handleUnfollow(w http.ResponseWriter, r *http.Request) {
	me, ok := s.account(r)
	if !ok {
		writeErr(w, 401, "unauthorized", "login required")
		return
	}
	code := types.SymbolCode(r.PathValue("code"))
	if err := s.setFollow(r.Context(), me, code, false); err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Service) handleWatchlist(w http.ResponseWriter, r *http.Request) {
	me, ok := s.account(r)
	if !ok {
		writeErr(w, 401, "unauthorized", "login required")
		return
	}
	codes, err := s.watchlist(r.Context(), me)
	if err != nil {
		writeErr(w, 500, "internal", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"codes": codes})
}

func (s *Service) handleBoard(w http.ResponseWriter, r *http.Request) {
	board := r.PathValue("board")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	items, err := s.board(r.Context(), board, limit)
	if err != nil {
		writeErr(w, 400, "bad_board", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"board": board,
		"as_of": s.nowTS(),
		"items": items,
	})
}

func (s *Service) listPosts(ctx context.Context, code types.SymbolCode, me types.AccountID, before string, limit int) ([]Post, error) {
	if s.deps.DB == nil {
		return []Post{}, nil
	}
	q := `SELECT p.id, p.symbol, a.nickname, p.content, COALESCE(p.parent_id, 0), p.likes, p.created_ms,
	             EXISTS(SELECT 1 FROM post_likes pl WHERE pl.post_id=p.id AND pl.account_id=?)
	      FROM posts p LEFT JOIN accounts a ON a.id=p.account_id
	      WHERE p.symbol=? AND p.status='visible'`
	args := []any{string(me), string(code)}
	if before != "" {
		bid, err := strconv.ParseInt(before, 10, 64)
		if err != nil {
			return nil, err
		}
		q += ` AND p.id < ?`
		args = append(args, bid)
	}
	q += ` ORDER BY p.id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.deps.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Post
	for rows.Next() {
		var p Post
		var id, parent int64
		var liked int
		var created int64
		var author sql.NullString
		if err := rows.Scan(&id, &p.Symbol, &author, &p.Content, &parent, &p.Likes, &created, &liked); err != nil {
			return nil, err
		}
		p.ID = strconv.FormatInt(id, 10)
		p.Author = author.String
		if parent > 0 {
			p.ParentID = strconv.FormatInt(parent, 10)
		}
		p.LikedByMe = liked != 0
		p.CreatedAt = types.TS(created)
		out = append(out, p)
	}
	if out == nil {
		out = []Post{}
	}
	return out, rows.Err()
}

func (s *Service) createPost(ctx context.Context, code types.SymbolCode, me types.AccountID, content, parentID string) (Post, error) {
	if s.deps.DB == nil {
		return Post{}, sql.ErrConnDone
	}
	var parent any
	if parentID != "" {
		pid, err := strconv.ParseInt(parentID, 10, 64)
		if err != nil {
			return Post{}, err
		}
		var exists int
		if err := s.deps.DB.QueryRowContext(ctx, `SELECT COUNT(1) FROM posts WHERE id=? AND symbol=?`, pid, string(code)).Scan(&exists); err != nil || exists == 0 {
			return Post{}, errOr("parent not found", err)
		}
		parent = pid
	}
	ts := s.nowTS()
	res, err := s.deps.DB.ExecContext(ctx,
		`INSERT INTO posts(symbol, account_id, parent_id, content, likes, status, created_ms) VALUES(?,?,?,?,0,'visible',?)`,
		string(code), string(me), parent, content, int64(ts),
	)
	if err != nil {
		return Post{}, err
	}
	id, _ := res.LastInsertId()
	author := string(me)
	if s.deps.Ledger != nil {
		if a, err := s.deps.Ledger.Account(ctx, me); err == nil {
			author = a.Nickname
		}
	}
	return Post{
		ID: strconv.FormatInt(id, 10), Symbol: code, Author: author,
		Content: content, ParentID: parentID, CreatedAt: ts,
	}, nil
}

func errOr(msg string, err error) error {
	if err != nil {
		return err
	}
	return &simpleError{msg}
}

type simpleError struct{ s string }

func (e *simpleError) Error() string { return e.s }

func (s *Service) setLike(ctx context.Context, postID int64, me types.AccountID, like bool) error {
	if s.deps.DB == nil {
		return sql.ErrConnDone
	}
	var exists int
	if err := s.deps.DB.QueryRowContext(ctx, `SELECT COUNT(1) FROM posts WHERE id=?`, postID).Scan(&exists); err != nil || exists == 0 {
		return errOr("post not found", err)
	}
	if like {
		res, err := s.deps.DB.ExecContext(ctx,
			`INSERT OR IGNORE INTO post_likes(post_id, account_id, created_ms) VALUES(?,?,?)`,
			postID, string(me), int64(s.nowTS()),
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			_, _ = s.deps.DB.ExecContext(ctx, `UPDATE posts SET likes=likes+1 WHERE id=?`, postID)
		}
		return nil
	}
	res, err := s.deps.DB.ExecContext(ctx, `DELETE FROM post_likes WHERE post_id=? AND account_id=?`, postID, string(me))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		_, _ = s.deps.DB.ExecContext(ctx, `UPDATE posts SET likes=CASE WHEN likes>0 THEN likes-1 ELSE 0 END WHERE id=?`, postID)
	}
	return nil
}

func (s *Service) setFollow(ctx context.Context, me types.AccountID, code types.SymbolCode, follow bool) error {
	if s.deps.DB == nil {
		return sql.ErrConnDone
	}
	if follow {
		_, err := s.deps.DB.ExecContext(ctx,
			`INSERT OR IGNORE INTO follows(account_id, symbol, created_ms) VALUES(?,?,?)`,
			string(me), string(code), int64(s.nowTS()),
		)
		return err
	}
	_, err := s.deps.DB.ExecContext(ctx, `DELETE FROM follows WHERE account_id=? AND symbol=?`, string(me), string(code))
	return err
}

func (s *Service) watchlist(ctx context.Context, me types.AccountID) ([]string, error) {
	if s.deps.DB == nil {
		return []string{}, nil
	}
	rows, err := s.deps.DB.QueryContext(ctx, `SELECT symbol FROM follows WHERE account_id=? ORDER BY created_ms`, string(me))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if out == nil {
		out = []string{}
	}
	return out, rows.Err()
}

// Followers / Heat24h are read by the liquidity module through SQL on our tables.
func (s *Service) followers(ctx context.Context, code types.SymbolCode) (int, error) {
	if s.deps.DB == nil {
		return 0, nil
	}
	var n int
	err := s.deps.DB.QueryRowContext(ctx, `SELECT COUNT(1) FROM follows WHERE symbol=?`, string(code)).Scan(&n)
	return n, err
}

func (s *Service) heat(ctx context.Context, code types.SymbolCode, since types.TS) (int, error) {
	if s.deps.DB == nil {
		return 0, nil
	}
	var posts, likes int
	_ = s.deps.DB.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM posts WHERE symbol=? AND created_ms>=? AND status='visible'`,
		string(code), int64(since),
	).Scan(&posts)
	_ = s.deps.DB.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM post_likes pl JOIN posts p ON p.id=pl.post_id
		 WHERE p.symbol=? AND pl.created_ms>=?`,
		string(code), int64(since),
	).Scan(&likes)
	return posts + likes, nil
}

func (s *Service) publishHeat() {
	if s.deps.Bus == nil || s.deps.DB == nil {
		return
	}
	now := s.nowTS()
	for _, sym := range s.symbols {
		h1, _ := s.heat(context.Background(), sym.Code, now-3600*1000)
		h24, _ := s.heat(context.Background(), sym.Code, now-24*3600*1000)
		f, _ := s.followers(context.Background(), sym.Code)
		s.deps.Bus.Publish(types.Event{
			Type: eventCommunity, Symbol: sym.Code, TS: now,
			Payload: map[string]any{
				"symbol": string(sym.Code), "heat_1h": h1, "heat_24h": h24,
				"followers": f, "ts": now,
			},
		})
	}
}

func (s *Service) board(ctx context.Context, board string, limit int) ([]BoardItem, error) {
	switch board {
	case "gainers", "losers", "turnover", "lq", "popularity":
		return s.symbolBoard(ctx, board, limit)
	case "pnl":
		return s.pnlBoard(ctx, limit)
	default:
		return nil, &simpleError{"unknown board: " + board}
	}
}

func (s *Service) symbolName(code types.SymbolCode) string {
	for _, sym := range s.symbols {
		if sym.Code == code {
			return sym.Name
		}
	}
	if s.deps.Market != nil {
		if st, ok := s.deps.Market.Stock(code); ok {
			return st.Name
		}
	}
	return string(code)
}

type scored struct {
	code   types.SymbolCode
	name   string
	value  float64
	display string
	chg    float64
}

func (s *Service) symbolBoard(ctx context.Context, board string, limit int) ([]BoardItem, error) {
	var scores []scored
	now := s.nowTS()

	// Prefer MarketData tickers; fall back to config symbols with zeros.
	var tickers []types.Ticker
	if s.deps.Data != nil {
		tickers = s.deps.Data.Tickers()
	}
	if len(tickers) == 0 {
		for _, sym := range s.symbols {
			tickers = append(tickers, types.Ticker{Symbol: sym.Code})
		}
	}

	for _, tk := range tickers {
		sc := scored{code: tk.Symbol, name: s.symbolName(tk.Symbol), chg: tk.ChangePct}
		switch board {
		case "gainers", "losers":
			sc.value = tk.ChangePct
			sc.display = formatPct(tk.ChangePct)
		case "turnover":
			sc.value = float64(tk.Turnover)
			sc.display = tk.Turnover.String()
		case "lq":
			lq, _, _ := readLiquidity(ctx, s.deps.DB, tk.Symbol, clock.TradingDay(s.now()))
			sc.value = lq
			sc.display = trimFloat(lq, 1)
		case "popularity":
			h, _ := s.heat(ctx, tk.Symbol, now-24*3600*1000)
			f, _ := s.followers(ctx, tk.Symbol)
			sc.value = float64(h + f*2)
			sc.display = strconv.Itoa(h + f*2)
		}
		scores = append(scores, sc)
	}

	sort.SliceStable(scores, func(i, j int) bool {
		if board == "losers" {
			if scores[i].value != scores[j].value {
				return scores[i].value < scores[j].value
			}
		} else if scores[i].value != scores[j].value {
			return scores[i].value > scores[j].value
		}
		return scores[i].code < scores[j].code
	})
	if len(scores) > limit {
		scores = scores[:limit]
	}
	out := make([]BoardItem, 0, len(scores))
	for i, sc := range scores {
		out = append(out, BoardItem{
			Rank: i + 1, Code: string(sc.code), Name: sc.name,
			Value: sc.display, ChangePct: sc.chg,
		})
	}
	return out, nil
}

func (s *Service) pnlBoard(ctx context.Context, limit int) ([]BoardItem, error) {
	if s.deps.DB == nil {
		return []BoardItem{}, nil
	}
	// Realized P&L only (doc 7.1). System accounts excluded.
	rows, err := s.deps.DB.QueryContext(ctx, `
		SELECT a.id, a.nickname, COALESCE(SUM(p.realized_pnl_cents), 0)
		FROM accounts a
		LEFT JOIN positions p ON p.account_id=a.id
		WHERE a.kind='user'
		GROUP BY a.id, a.nickname
		ORDER BY COALESCE(SUM(p.realized_pnl_cents), 0) DESC, a.id
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BoardItem
	rank := 0
	for rows.Next() {
		var id, nick string
		var pnl int64
		if err := rows.Scan(&id, &nick, &pnl); err != nil {
			return nil, err
		}
		rank++
		out = append(out, BoardItem{
			Rank: rank, Nickname: nick,
			Value: types.Cents(pnl).String(),
		})
	}
	if out == nil {
		out = []BoardItem{}
	}
	return out, rows.Err()
}

func readLiquidity(ctx context.Context, db *sql.DB, code types.SymbolCode, day string) (lq, act float64, grade string) {
	if db == nil {
		return 0, 0, ""
	}
	_ = db.QueryRowContext(ctx,
		`SELECT lq, act, grade FROM liquidity_daily WHERE symbol=? AND trading_day=?`,
		string(code), day,
	).Scan(&lq, &act, &grade)
	return
}

func formatPct(v float64) string {
	return strconv.FormatFloat(v, 'f', 2, 64) + "%"
}

func trimFloat(v float64, prec int) string {
	return strconv.FormatFloat(v, 'f', prec, 64)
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
