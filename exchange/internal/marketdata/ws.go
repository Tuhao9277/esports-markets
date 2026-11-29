package marketdata

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"esm/exchange/pkg/types"
)

// Channel kinds and message types of contracts/ws.md.
const (
	chTicker = "ticker"
	chDepth  = "depth"
	chTrade  = "trade"
	chKline  = "kline"
	chState  = "state"
	chAlert  = "alert"
	chOrders = "orders" // private, delivered after auth
	chFills  = "fills"  // private, delivered after auth

	msgSnapshot = "snapshot"
	msgUpdate   = "update"

	// maxSymbols is the per-connection subscription limit (doc 8.3).
	maxSymbols = 20
	// tradeSnapshot is how many ticks the trade channel sends on subscribe.
	tradeSnapshot = 50
	// sendBuffer is how far a client may fall behind before it is
	// disconnected; it then reconnects and resyncs with last_seq.
	sendBuffer      = 512
	maxMessageBytes = 16 << 10
	writeTimeout    = 10 * time.Second
)

// envelope is the push message.
type envelope struct {
	Ch   string   `json:"ch"`
	Type string   `json:"type"`
	Seq  uint64   `json:"seq"`
	TS   types.TS `json:"ts"`
	Data any      `json:"data"`
}

type wsRequest struct {
	Op       string                      `json:"op"`
	Channels []string                    `json:"channels"`
	LastSeq  map[types.SymbolCode]uint64 `json:"last_seq"`
	Token    string                      `json:"token"`
}

// wsReply is every non-push message the server sends.
type wsReply struct {
	Op        string          `json:"op"`
	Channels  []string        `json:"channels,omitempty"`
	AccountID types.AccountID `json:"account_id,omitempty"`
	TS        types.TS        `json:"ts,omitempty"`
	Code      string          `json:"code,omitempty"`
	Message   string          `json:"message,omitempty"`
}

// fill is the Fill schema of contracts/openapi.yaml, the payload of the
// private fills channel. pkg/types has no Go mirror of it yet.
type fill struct {
	TradeID   types.TradeID    `json:"trade_id,string"`
	OrderID   types.OrderID    `json:"order_id,string"`
	Symbol    types.SymbolCode `json:"symbol"`
	Side      types.Side       `json:"side"`
	Price     types.Cents      `json:"price"`
	Qty       types.Qty        `json:"qty"`
	Fee       types.Cents      `json:"fee"`
	Liquidity string           `json:"liquidity"` // maker | taker | auction
	TS        types.TS         `json:"ts"`
}

type chanRef struct {
	kind     string
	code     types.SymbolCode
	interval string
}

func (r chanRef) private() bool { return r.kind == chOrders || r.kind == chFills }

func chanName(kind string, code types.SymbolCode, interval string) string {
	if kind == chKline {
		return kind + ":" + string(code) + ":" + interval
	}
	return kind + ":" + string(code)
}

func parseChannel(name string) (chanRef, bool) {
	parts := strings.Split(name, ":")
	switch parts[0] {
	case chOrders, chFills:
		return chanRef{kind: parts[0]}, len(parts) == 1
	case chTicker, chDepth, chTrade, chState, chAlert:
		if len(parts) == 2 && validCode(parts[1]) {
			return chanRef{kind: parts[0], code: types.SymbolCode(parts[1])}, true
		}
	case chKline:
		if len(parts) == 3 && validCode(parts[1]) && validInterval(parts[2]) {
			return chanRef{kind: chKline, code: types.SymbolCode(parts[1]), interval: parts[2]}, true
		}
	}
	return chanRef{}, false
}

func validCode(code string) bool {
	if len(code) != 6 {
		return false
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

type client struct {
	conn    *websocket.Conn
	send    chan []byte
	subs    map[string]chanRef
	account types.AccountID
	// replayed marks symbols whose missed private events were already
	// resent to this connection.
	replayed map[types.SymbolCode]bool
	gone     bool
}

// hub is the subscription index. It is guarded by Service.mu, which makes
// "snapshot, then every later update" atomic with event processing.
type hub struct {
	clients  map[*client]struct{}
	subs     map[string]map[*client]struct{}
	accounts map[types.AccountID]map[*client]struct{}
}

func newHub() hub {
	return hub{
		clients:  map[*client]struct{}{},
		subs:     map[string]map[*client]struct{}{},
		accounts: map[types.AccountID]map[*client]struct{}{},
	}
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 4096,
	// The socket carries no cookie credentials (private channels need an
	// explicit auth message), so any origin may connect; the web dev server
	// runs on a different port than the gateway.
	CheckOrigin: func(*http.Request) bool { return true },
}

func (s *Service) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &client{
		conn:     conn,
		send:     make(chan []byte, sendBuffer),
		subs:     map[string]chanRef{},
		replayed: map[types.SymbolCode]bool{},
	}
	s.mu.Lock()
	s.hub.clients[c] = struct{}{}
	s.mu.Unlock()
	go c.writeLoop()
	s.readLoop(c)
}

func (c *client) writeLoop() {
	defer c.conn.Close()
	for msg := range c.send {
		// A network timeout, not business time: it must use the wall clock
		// even when the exchange runs on a simulated one.
		c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
			return
		}
	}
	c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	c.conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
}

func (s *Service) readLoop(c *client) {
	defer func() {
		s.mu.Lock()
		s.dropLocked(c)
		s.mu.Unlock()
	}()
	c.conn.SetReadLimit(maxMessageBytes)
	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		var req wsRequest
		if err := json.Unmarshal(data, &req); err != nil {
			s.reply(c, wsReply{Op: "error", Code: "bad_request", Message: "message is not valid JSON"})
			continue
		}
		switch req.Op {
		case "subscribe":
			s.wsSubscribe(c, req)
		case "unsubscribe":
			s.wsUnsubscribe(c, req)
		case "auth":
			s.wsAuth(c, req)
		case "ping":
			s.reply(c, wsReply{Op: "pong", TS: s.now()})
		default:
			s.reply(c, wsReply{Op: "error", Code: "bad_op", Message: "unknown op " + req.Op})
		}
	}
}

func (s *Service) wsSubscribe(c *client, req wsRequest) {
	if len(req.Channels) == 0 {
		s.reply(c, wsReply{Op: "error", Code: "bad_request", Message: "channels is empty"})
		return
	}
	// A request is accepted or rejected as a whole.
	refs := make([]chanRef, len(req.Channels))
	for i, name := range req.Channels {
		ref, ok := parseChannel(name)
		if !ok {
			s.reply(c, wsReply{Op: "error", Code: "bad_channel", Message: name})
			return
		}
		if !ref.private() && !s.known(ref.code) {
			s.reply(c, wsReply{Op: "error", Code: "unknown_symbol", Message: string(ref.code)})
			return
		}
		refs[i] = ref
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if c.gone {
		return
	}
	symbols := map[types.SymbolCode]bool{}
	for _, ref := range c.subs {
		symbols[ref.code] = true
	}
	var order []types.SymbolCode
	bySymbol := map[types.SymbolCode][]chanRef{}
	for _, ref := range refs {
		if ref.private() {
			if c.account == "" {
				s.replyLocked(c, wsReply{Op: "error", Code: "unauthorized", Message: "send auth before subscribing to " + ref.kind})
				return
			}
			continue
		}
		symbols[ref.code] = true
		if _, seen := bySymbol[ref.code]; !seen {
			order = append(order, ref.code)
		}
		bySymbol[ref.code] = append(bySymbol[ref.code], ref)
	}
	if len(symbols) > maxSymbols {
		s.replyLocked(c, wsReply{Op: "error", Code: "too_many_symbols"})
		return
	}

	for i, ref := range refs {
		if ref.private() {
			continue
		}
		name := req.Channels[i]
		c.subs[name] = ref
		if s.hub.subs[name] == nil {
			s.hub.subs[name] = map[*client]struct{}{}
		}
		s.hub.subs[name][c] = struct{}{}
	}
	s.replyLocked(c, wsReply{Op: "subscribed", Channels: req.Channels})

	for _, code := range order {
		sym := s.symLocked(code)
		if after := req.LastSeq[code]; after > 0 && sym.covers(after) {
			s.replayLocked(c, sym, after, bySymbol[code])
			continue
		}
		for _, ref := range bySymbol[code] {
			s.snapshotLocked(c, sym, ref.kind)
		}
	}
}

// snapshotLocked sends the current state of one channel. kline and alert
// have no snapshot: their history is served over REST.
func (s *Service) snapshotLocked(c *client, sym *symbol, kind string) {
	var data any
	switch kind {
	case chTicker:
		data = s.tickerLocked(sym)
	case chDepth:
		data = sym.depth
	case chTrade:
		data = append([]types.Trade{}, sym.tail(tradeSnapshot)...)
	case chState:
		if !sym.hasState {
			return
		}
		data = sym.state
	default:
		return
	}
	s.sendLocked(c, envelope{Ch: chanName(kind, sym.code, ""), Type: msgSnapshot, Seq: sym.lastSeq, TS: s.now(), Data: data})
}

// replayLocked catches a reconnecting client up from the event cache: every
// missed tick and state change, then the current value of the aggregated
// channels, which may hold changes that were still waiting for the next
// 500 ms push when the client dropped.
func (s *Service) replayLocked(c *client, sym *symbol, after uint64, refs []chanRef) {
	want := map[string]bool{}
	for _, ref := range refs {
		want[ref.kind] = true
	}
	private := c.account != "" && !c.replayed[sym.code]
	for _, ev := range sym.ring {
		if ev.seq <= after {
			continue
		}
		switch ev.typ {
		case types.EventTrade:
			t := ev.payload.(types.Trade)
			if want[chTrade] {
				s.sendLocked(c, envelope{Ch: chanName(chTrade, sym.code, ""), Type: msgUpdate, Seq: ev.seq, TS: s.now(), Data: t})
			}
			if private {
				for _, f := range s.fillsOf(t) {
					if f.account == c.account {
						s.sendLocked(c, envelope{Ch: chFills, Type: msgUpdate, Seq: ev.seq, TS: s.now(), Data: f.fill})
					}
				}
			}
		case types.EventState:
			if want[chState] {
				s.sendLocked(c, envelope{Ch: chanName(chState, sym.code, ""), Type: msgUpdate, Seq: ev.seq, TS: s.now(), Data: ev.payload})
			}
		case types.EventOrder:
			if o := ev.payload.(types.Order); private && o.AccountID == c.account {
				s.sendLocked(c, envelope{Ch: chOrders, Type: msgUpdate, Seq: ev.seq, TS: s.now(), Data: o})
			}
		}
	}
	if private {
		c.replayed[sym.code] = true
	}
	// Trades missed while disconnected may have closed a bar. Send every bar
	// they touched; the open bar alone would leave a hole in the series.
	touched := map[barKey]types.Kline{}
	for _, ev := range sym.ring {
		if ev.seq <= after || ev.typ != types.EventTrade {
			continue
		}
		t := ev.payload.(types.Trade)
		for _, ref := range refs {
			if ref.kind != chKline {
				continue
			}
			key := barKey{sym.code, ref.interval, bucketStart(ref.interval, t.TS, t.TradingDay)}
			if _, seen := touched[key]; seen {
				continue
			}
			if bar, ok := s.barByKeyLocked(sym, key); ok {
				touched[key] = bar
			}
		}
	}
	for key, bar := range touched {
		s.sendLocked(c, envelope{Ch: chanName(chKline, key.symbol, key.interval), Type: msgUpdate, Seq: sym.lastSeq, TS: s.now(), Data: bar})
	}
	for _, ref := range refs {
		var data any
		switch ref.kind {
		case chDepth:
			data = sym.depth
		case chTicker:
			data = s.tickerLocked(sym)
		default:
			continue
		}
		s.sendLocked(c, envelope{Ch: chanName(ref.kind, sym.code, ref.interval), Type: msgUpdate, Seq: sym.lastSeq, TS: s.now(), Data: data})
	}
}

func (s *Service) wsUnsubscribe(c *client, req wsRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.gone {
		return
	}
	for _, name := range req.Channels {
		if _, ok := c.subs[name]; ok {
			delete(c.subs, name)
			s.unindexLocked(name, c)
		}
	}
	s.replyLocked(c, wsReply{Op: "unsubscribed", Channels: req.Channels})
}

func (s *Service) wsAuth(c *client, req wsRequest) {
	account, ok := s.accountFor(req.Token)
	if !ok {
		s.reply(c, wsReply{Op: "error", Code: "unauthorized", Message: "invalid token"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.gone {
		return
	}
	if c.account != "" {
		delete(s.hub.accounts[c.account], c)
	}
	c.account = account
	if s.hub.accounts[account] == nil {
		s.hub.accounts[account] = map[*client]struct{}{}
	}
	s.hub.accounts[account][c] = struct{}{}
	s.replyLocked(c, wsReply{Op: "authed", AccountID: account})
}

// accountFor resolves a bearer token through ports.Auth, which only speaks
// *http.Request.
func (s *Service) accountFor(token string) (types.AccountID, bool) {
	if s.deps.Auth == nil || token == "" {
		return "", false
	}
	r, err := http.NewRequest(http.MethodGet, "/ws", nil)
	if err != nil {
		return "", false
	}
	r.Header.Set("Authorization", "Bearer "+token)
	return s.deps.Auth.AccountFrom(r)
}

type accountFill struct {
	account types.AccountID
	fill    fill
}

// fillsOf splits a trade into the two private fills. The Trade event carries
// no fees, so the fee is computed with the shared rule (types.Fee, both sides
// pay the same rate) from config/market.json.
func (s *Service) fillsOf(t types.Trade) []accountFill {
	var fee types.Cents
	if s.cfg != nil {
		fee = types.Fee(types.Amount(t.Price, t.Qty), s.cfg.Market.Fees.RatePPM, s.cfg.Market.Fees.MinFee)
	}
	var out []accountFill
	add := func(account types.AccountID, order types.OrderID, side types.Side) {
		if account == "" {
			return
		}
		liquidity := "maker"
		switch {
		case t.Kind == types.TradeAuction:
			liquidity = "auction"
		case side == t.TakerSide:
			liquidity = "taker"
		}
		out = append(out, accountFill{account, fill{
			TradeID: t.ID, OrderID: order, Symbol: t.Symbol, Side: side,
			Price: t.Price, Qty: t.Qty, Fee: fee, Liquidity: liquidity, TS: t.TS,
		}})
	}
	add(t.BuyAccountID, t.BuyOrderID, types.Buy)
	add(t.SellAccountID, t.SellOrderID, types.Sell)
	return out
}

func (s *Service) sendFillsLocked(t types.Trade, seq uint64) {
	if len(s.hub.accounts) == 0 {
		return
	}
	for _, f := range s.fillsOf(t) {
		s.sendAccountLocked(f.account, chFills, seq, f.fill)
	}
}

func (s *Service) sendAccountLocked(account types.AccountID, ch string, seq uint64, data any) {
	set := s.hub.accounts[account]
	if len(set) == 0 {
		return
	}
	msg := encode(envelope{Ch: ch, Type: msgUpdate, Seq: seq, TS: s.now(), Data: data})
	for c := range set {
		s.enqueueLocked(c, msg)
	}
}

func (s *Service) broadcastLocked(ch, typ string, seq uint64, data any) {
	set := s.hub.subs[ch]
	if len(set) == 0 {
		return
	}
	msg := encode(envelope{Ch: ch, Type: typ, Seq: seq, TS: s.now(), Data: data})
	for c := range set {
		s.enqueueLocked(c, msg)
	}
}

func (s *Service) sendLocked(c *client, e envelope) { s.enqueueLocked(c, encode(e)) }

func (s *Service) reply(c *client, r wsReply) {
	s.mu.Lock()
	s.replyLocked(c, r)
	s.mu.Unlock()
}

func (s *Service) replyLocked(c *client, r wsReply) { s.enqueueLocked(c, encode(r)) }

// enqueueLocked never blocks: a client whose buffer is full is disconnected
// and resyncs with last_seq when it comes back.
func (s *Service) enqueueLocked(c *client, msg []byte) {
	if c.gone || msg == nil {
		return
	}
	select {
	case c.send <- msg:
	default:
		s.dropLocked(c)
	}
}

func (s *Service) dropLocked(c *client) {
	if c.gone {
		return
	}
	c.gone = true
	delete(s.hub.clients, c)
	for name := range c.subs {
		s.unindexLocked(name, c)
	}
	if c.account != "" {
		delete(s.hub.accounts[c.account], c)
		if len(s.hub.accounts[c.account]) == 0 {
			delete(s.hub.accounts, c.account)
		}
	}
	close(c.send)
}

func (s *Service) unindexLocked(name string, c *client) {
	delete(s.hub.subs[name], c)
	if len(s.hub.subs[name]) == 0 {
		delete(s.hub.subs, name)
	}
}

func encode(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		log.Printf("marketdata: encode push: %v", err)
		return nil
	}
	return b
}
