// In-memory stand-in for the exchange behind the gateway. It only exists so
// the pages can be exercised before the real backend is up: everything it
// returns is shaped by contracts/openapi.yaml, seeded from contracts/fixtures,
// and the "market" is a synthetic quote/flow generator around the fixture RP.
// None of its numbers are real BIN data.

import type {
  Account,
  AccountView,
  DepthSnapshot,
  Fill,
  Interval,
  Kline,
  LedgerEntry,
  Level,
  Order,
  OrderPreview,
  OrderStatus,
  OrderType,
  PositionView,
  ReferencePrice,
  RejectCode,
  Side,
  SymbolState,
  SymbolView,
  Ticker,
  Trade,
} from "../api/types";
import { feeCents, fromCents, parseCents, priceBand, toCents } from "../lib/money";
import { careerBars } from "./career";
import { fixtures, rules } from "./fixtures";
import { gaussian, mulberry32 } from "./rng";

const MIN = 60_000;
const DAY = 86_400_000;
const TZ_OFFSET = 8 * 3_600_000;

const FEE_PPM = rules.fees.taker_and_maker_rate_ppm;
const MIN_FEE = toCents(rules.fees.min_fee);
const GRANT = toCents(rules.accounts.registration_grant);
const MARKET_LEVELS = rules.orders.market_order_max_levels;
const MM_W_RP = rules.market_maker.mid_weight_rp;
const MM_W_LAST = rules.market_maker.mid_weight_last;
const MM_MIN_QTY = rules.market_maker.min_quote_qty;

const MM_ACCOUNT = `mm_${fixtures.symbolView.stock.code}`;
const FLOW_ACCOUNT = "sim_flow";
const GRANT_ACCOUNT = "sys_grant";

// Ladder shape taken from fixtures/depth.json: bids 102.21 / 102.00 / 101.50
// and asks 102.83 / 103.00 around a mid of 102.52.
const HALF_SPREAD = 31;
const BID_OFFSETS = [0, 21, 71, 102, 135, 171, 210, 252, 297, 345];
const ASK_OFFSETS = [0, 17, 48, 81, 117, 156, 198, 243, 291, 342];

const REQUOTE_MS = 3_000;
const FLOW_PROBABILITY = 0.35;
const HISTORY_MINUTES = 1_500;
const SESSION_OPEN_MINUTES_AGO = 13;
const STORAGE_KEY = "esm_mock_state_v1";

// Prints of the fixture session (price cents, qty, taker side). They add up to
// fixtures/symbol_view.json's ticker: open 102.52, high 103.10, low 102.30,
// volume 180, turnover 18468.00, 12 trades, last 102.60.
const SEED_TRADES: [number, number, Side][] = [
  [10252, 20, "buy"],
  [10230, 10, "sell"],
  [10240, 15, "buy"],
  [10255, 20, "buy"],
  [10270, 15, "buy"],
  [10290, 10, "buy"],
  [10310, 10, "buy"],
  [10283, 20, "sell"],
  [10256, 15, "sell"],
  [10250, 15, "sell"],
  [10243, 20, "sell"],
  [10260, 10, "buy"],
];

export class HttpError extends Error {
  constructor(
    public status: number,
    public code: string,
    message: string,
  ) {
    super(message);
  }
}

export type MockEvent =
  | { kind: "trade"; seq: number; trade: Trade }
  | { kind: "book"; seq: number }
  | { kind: "state"; seq: number }
  | { kind: "order"; account: string; order: Order }
  | { kind: "fill"; account: string; fill: Fill };

export type MockStorage = Pick<Storage, "getItem" | "setItem" | "removeItem">;

export interface MockOptions {
  now?: () => number;
  seed?: number;
  storage?: MockStorage | null;
}

interface AccountRec {
  id: string;
  nickname: string;
  cash: number;
  frozen: number;
  createdAt: number;
}

interface PositionRec {
  qty: number;
  frozen: number;
  costAmount: number;
  realized: number;
}

interface OrderRec {
  id: number;
  clOrdId: string;
  account: string;
  symbol: string;
  side: Side;
  type: OrderType;
  price: number;
  qty: number;
  filled: number;
  filledAmount: number;
  fee: number;
  status: OrderStatus;
  rejectCode?: RejectCode;
  rejectDetail?: string;
  cancelReason?: Order["cancel_reason"];
  autoRelist: boolean;
  tradingDay: string;
  session: SymbolState["session"];
  createdAt: number;
  updatedAt: number;
  reserved: number;
}

interface Resting {
  id: number;
  account: string;
  side: Side;
  price: number;
  remaining: number;
  rec?: OrderRec;
  mmSlot?: [number, number];
}

interface Bar {
  time: number;
  open: number;
  high: number;
  low: number;
  close: number;
  volume: number;
  turnover: number;
  simulated: boolean;
}

interface Persisted {
  v: 1;
  nextUser: number;
  nextOrderId: number;
  nextTradeId: number;
  nextLedgerId: number;
  nextTxId: number;
  accounts: AccountRec[];
  tokens: [string, string][];
  positions: [string, PositionRec][];
  orders: OrderRec[];
  fills: [string, Fill[]][];
  ledger: [string, LedgerEntry[]][];
  equity: [string, { trading_day: string; equity: string }[]][];
}

interface OrderInput {
  clOrdId: string;
  symbol: string;
  side: Side;
  type: OrderType;
  price: number | null;
  priceRaw: string | undefined;
  qty: number;
  autoRelist: boolean;
}

const INTERVAL_MS: Record<Interval, number> = { "1m": MIN, "5m": 5 * MIN, "15m": 15 * MIN, "1h": 60 * MIN, "1d": DAY };

export const shanghaiDay = (ts: number): string => new Date(ts + TZ_OFFSET).toISOString().slice(0, 10);
const dayStart = (ts: number): number => Math.floor((ts + TZ_OFFSET) / DAY) * DAY - TZ_OFFSET;
const isOpen = (s: OrderStatus): boolean => s === "new" || s === "partially_filled";

export class MockExchange {
  readonly stock = fixtures.symbolView.stock;
  readonly symbol = this.stock.code;

  private now: () => number;
  private rng: () => number;
  private storage: MockStorage | null;
  private listeners = new Set<(ev: MockEvent) => void>();
  private persistTimer: ReturnType<typeof setTimeout> | null = null;

  private seq = fixtures.depth.seq;
  private nextUser = 1;
  private nextOrderId = 90_300;
  private nextTradeId = 5_001;
  private nextLedgerId = 1;
  private nextTxId = 1;
  private nextSysOrderId = 1;

  private state: SymbolState;
  private rp: number;
  private limitUp: number;
  private limitDown: number;
  private rpPublishedAt: number;

  private bids: Resting[] = [];
  private asks: Resting[] = [];
  private mmMid: number;
  private mmQty: [number[][], number[][]];
  private lastQuoteAt: number;

  private trades: Trade[] = [];
  private tradeSeqs: number[] = [];
  private bars1m: Bar[] = [];
  private bars1d: Bar[] = [];
  private stats: { open: number; high: number; low: number; last: number; volume: number; turnover: number; count: number };

  private accounts = new Map<string, AccountRec>();
  private nicknames = new Map<string, string>();
  private tokens = new Map<string, string>();
  private positions = new Map<string, PositionRec>();
  private orders = new Map<number, OrderRec>();
  private clOrdIndex = new Map<string, number>();
  private fills = new Map<string, Fill[]>();
  private ledger = new Map<string, LedgerEntry[]>();
  private equity = new Map<string, { trading_day: string; equity: string }[]>();

  constructor(opts: MockOptions = {}) {
    this.now = opts.now ?? Date.now;
    this.rng = mulberry32(opts.seed ?? 20260114);
    this.storage = opts.storage ?? null;

    const now = this.now();
    const fx = fixtures.symbolView;
    this.rp = toCents(fx.state.rp);
    [this.limitDown, this.limitUp] = priceBand(this.rp, this.stock.limit_pct);
    this.rpPublishedAt = Math.floor(now / MIN) * MIN - SESSION_OPEN_MINUTES_AGO * MIN;
    this.state = {
      ...fx.state,
      trading_day: shanghaiDay(now),
      limit_up: fromCents(this.limitUp),
      limit_down: fromCents(this.limitDown),
      phase_ends_at: this.nextSessionClose(now),
      resume_at: 0,
      ts: now,
    };
    this.stats = {
      open: toCents(fx.ticker.open),
      high: toCents(fx.ticker.high),
      low: toCents(fx.ticker.low),
      last: toCents(fx.ticker.last),
      volume: 0,
      turnover: 0,
      count: 0,
    };

    this.seedHistory(now);
    this.mmQty = [
      [[20], [20, 15], [10]],
      [[20], [50]],
    ];
    const depth = fixtures.depth;
    this.mmMid = (toCents(depth.bids[0].price) + toCents(depth.asks[0].price)) / 2;
    this.lastQuoteAt = now;
    this.placeLadder(Math.round(this.mmMid));
    this.restore();
  }

  // --- events ---------------------------------------------------------------

  subscribe(listener: (ev: MockEvent) => void): () => void {
    this.listeners.add(listener);
    return () => this.listeners.delete(listener);
  }

  private emit(ev: MockEvent): void {
    for (const l of this.listeners) l(ev);
  }

  currentSeq(): number {
    return this.seq;
  }

  // --- auth -----------------------------------------------------------------

  register(nicknameRaw: unknown): { token: string; account: Account } {
    const nickname = typeof nicknameRaw === "string" ? nicknameRaw.trim() : "";
    const length = [...nickname].length;
    if (length < 2 || length > 20) throw new HttpError(400, "bad_request", "昵称长度需为 2–20 个字符");
    if (this.nicknames.has(nickname)) throw new HttpError(409, "nickname_taken", "该昵称已注册，请直接登录");
    const now = this.now();
    const id = `u_${this.nextUser++}`;
    const rec: AccountRec = { id, nickname, cash: 0, frozen: 0, createdAt: now };
    this.accounts.set(id, rec);
    this.nicknames.set(nickname, id);
    rec.cash += GRANT;
    this.post(id, "POINTS", GRANT, rec.cash, "grant", GRANT_ACCOUNT, this.nextTxId++, now);
    this.snapshotEquity(id);
    const token = this.issueToken(id);
    this.persist();
    return { token, account: this.accountJson(rec) };
  }

  login(nicknameRaw: unknown): { token: string; account: Account } {
    const nickname = typeof nicknameRaw === "string" ? nicknameRaw.trim() : "";
    const id = this.nicknames.get(nickname);
    if (!id) throw new HttpError(404, "account_not_found", "没有找到这个昵称，请先注册");
    const token = this.issueToken(id);
    this.persist();
    return { token, account: this.accountJson(this.accounts.get(id)!) };
  }

  /** Resolves a bearer token to an account id; null when unknown. */
  authenticate(token: string | null | undefined): string | null {
    if (!token) return null;
    return this.tokens.get(token) ?? null;
  }

  private issueToken(id: string): string {
    const token = `mock.${id}.${Math.floor(this.rng() * 0xffffffff).toString(36)}${this.tokens.size.toString(36)}`;
    this.tokens.set(token, id);
    return token;
  }

  // --- market data ----------------------------------------------------------

  symbolView(): SymbolView {
    const view: SymbolView = { stock: this.stock, state: this.stateJson(), ticker: this.ticker() };
    if (fixtures.symbolView.last_settlement) view.last_settlement = fixtures.symbolView.last_settlement;
    return view;
  }

  stateJson(): SymbolState {
    return { ...this.state, last: fromCents(this.stats.last) };
  }

  ticker(): Ticker {
    const s = this.stats;
    return {
      symbol: this.symbol,
      last: fromCents(s.last),
      prev_close: this.state.prev_close,
      open: fromCents(s.open),
      high: fromCents(s.high),
      low: fromCents(s.low),
      volume: s.volume,
      turnover: fromCents(s.turnover),
      trade_count: s.count,
      best_bid: fromCents(this.bids[0]?.price ?? 0),
      best_ask: fromCents(this.asks[0]?.price ?? 0),
      change_pct: round(((s.last - this.rp) / this.rp) * 100, 2),
      turnover_rate: round(s.volume / this.stock.float_shares, 4),
      ts: this.now(),
    };
  }

  depth(levels: number): DepthSnapshot {
    return {
      symbol: this.symbol,
      seq: this.seq,
      ts: this.now(),
      bids: aggregate(this.bids, levels),
      asks: aggregate(this.asks, levels),
      indicative_price: "0.00",
      indicative_qty: 0,
    };
  }

  /** Newest first, as the REST endpoint returns them. */
  recentTrades(limit: number): Trade[] {
    return this.trades.slice(-limit).reverse();
  }

  /** Trades after `seqExclusive`, oldest first; null when the gap is older than what is cached. */
  tradesSince(seqExclusive: number): { trade: Trade; seq: number }[] | null {
    const out: { trade: Trade; seq: number }[] = [];
    for (let i = this.tradeSeqs.length - 1; i >= 0; i--) {
      if (this.tradeSeqs[i] <= seqExclusive) return out.reverse();
      out.push({ trade: this.trades[i], seq: this.tradeSeqs[i] });
    }
    return null;
  }

  klines(interval: Interval, from?: number, to?: number, limit = 500): Kline[] {
    let bars: Bar[];
    if (interval === "1d") bars = this.bars1d;
    else if (interval === "1m") bars = this.bars1m;
    else bars = rollUp(this.bars1m, INTERVAL_MS[interval]);
    const filtered = bars.filter((b) => (from === undefined || b.time >= from) && (to === undefined || b.time <= to));
    // No `from`: the most recent bars. With `from`: the next bars after it, so a
    // client can page a history longer than the 2000-bar cap.
    const cap = Math.min(Math.max(limit, 1), 2000);
    const window = from === undefined ? filtered.slice(-cap) : filtered.slice(0, cap);
    return window.map((b) => this.klineJson(b, interval));
  }

  /** The bar currently forming for `interval`, for the kline WS channel. */
  currentKline(interval: Interval): Kline | null {
    const bars = this.klines(interval, undefined, undefined, 1);
    return bars[0] ?? null;
  }

  referencePrices(): ReferencePrice[] {
    return [{ ...fixtures.referencePrice, trading_day: this.state.trading_day, published_at: this.rpPublishedAt }];
  }

  // --- trading --------------------------------------------------------------

  placeOrder(account: string, body: unknown): Order {
    const input = parseOrderInput(body);
    const dup = this.clOrdIndex.get(`${account}|${input.clOrdId}`);
    if (dup !== undefined) return this.orderJson(this.orders.get(dup)!);

    const now = this.now();
    const rec: OrderRec = {
      id: this.nextOrderId++,
      clOrdId: input.clOrdId,
      account,
      symbol: input.symbol,
      side: input.side,
      type: input.type,
      price: input.price ?? 0,
      qty: input.qty,
      filled: 0,
      filledAmount: 0,
      fee: 0,
      status: "new",
      autoRelist: input.autoRelist,
      tradingDay: this.state.trading_day,
      session: this.state.session,
      createdAt: now,
      updatedAt: now,
      reserved: 0,
    };
    this.orders.set(rec.id, rec);
    this.clOrdIndex.set(`${account}|${rec.clOrdId}`, rec.id);

    const check = this.check(account, input);
    if (check.reject) {
      rec.status = "rejected";
      rec.rejectCode = check.reject;
      rec.rejectDetail = check.detail;
      this.persist();
      this.emit({ kind: "order", account, order: this.orderJson(rec) });
      return this.orderJson(rec);
    }
    rec.price = check.price;

    const acct = this.accounts.get(account)!;
    if (rec.side === "buy") {
      rec.reserved = reserveFor(rec.price, rec.qty);
      acct.frozen += rec.reserved;
    } else {
      this.position(account).frozen += rec.qty;
    }

    const remaining = this.match({ id: rec.id, account, side: rec.side, price: rec.price, remaining: rec.qty, rec });
    if (remaining > 0) this.rest({ id: rec.id, account, side: rec.side, price: rec.price, remaining, rec });
    this.bump();
    this.persist();
    this.emit({ kind: "order", account, order: this.orderJson(rec) });
    return this.orderJson(rec);
  }

  previewOrder(account: string, body: unknown): OrderPreview {
    const input = parseOrderInput(body);
    const check = this.check(account, input);
    const preview: OrderPreview = {
      est_fill_qty: 0,
      est_avg_price: "0.00",
      est_slippage_pct: 0,
      est_fee: "0.00",
      levels_consumed: 0,
    };
    if (check.reject) {
      preview.would_reject = check.reject;
      preview.reject_detail = check.detail;
      return preview;
    }
    const book = input.side === "buy" ? this.asks : this.bids;
    const crosses = (p: number) => (input.side === "buy" ? p <= check.price : p >= check.price);
    let left = input.qty;
    let amount = 0;
    let fee = 0;
    let lastLevel = -1;
    for (const o of book) {
      if (left === 0 || !crosses(o.price)) break;
      const q = Math.min(left, o.remaining);
      left -= q;
      amount += q * o.price;
      fee += feeCents(q * o.price, FEE_PPM, MIN_FEE);
      if (o.price !== lastLevel) {
        preview.levels_consumed++;
        lastLevel = o.price;
      }
    }
    const filled = input.qty - left;
    if (filled > 0) {
      const best = book[0].price;
      const avg = amount / filled;
      preview.est_fill_qty = filled;
      preview.est_avg_price = fromCents(Math.round(avg));
      preview.est_slippage_pct = round((Math.abs(avg - best) / best) * 100, 4);
      preview.est_fee = fromCents(fee);
    }
    return preview;
  }

  cancelOrder(account: string, idRaw: string): Order {
    const rec = this.findOrder(account, idRaw);
    if (!isOpen(rec.status)) throw new HttpError(409, "order_not_open", "该委托已完成，无法撤单");
    this.unrest(rec, "user");
    this.bump();
    this.persist();
    return this.orderJson(rec);
  }

  order(account: string, idRaw: string): Order {
    return this.orderJson(this.findOrder(account, idRaw));
  }

  listOrders(account: string, opts: { symbol?: string; open?: boolean; limit?: number }): Order[] {
    const out: Order[] = [];
    for (const rec of [...this.orders.values()].reverse()) {
      if (rec.account !== account) continue;
      if (opts.symbol && rec.symbol !== opts.symbol) continue;
      if (opts.open && !isOpen(rec.status)) continue;
      out.push(this.orderJson(rec));
      if (out.length >= (opts.limit ?? 50)) break;
    }
    return out;
  }

  listFills(account: string, opts: { symbol?: string; limit?: number }): Fill[] {
    const all = this.fills.get(account) ?? [];
    const filtered = opts.symbol ? all.filter((f) => f.symbol === opts.symbol) : all;
    return filtered.slice(-(opts.limit ?? 50)).reverse();
  }

  // --- account --------------------------------------------------------------

  accountView(account: string): AccountView {
    const acct = this.accounts.get(account)!;
    const pos = this.positions.get(account);
    const marketValue = (pos?.qty ?? 0) * this.stats.last;
    return {
      account: this.accountJson(acct),
      available: fromCents(acct.cash - acct.frozen),
      market_value: fromCents(marketValue),
      equity: fromCents(acct.cash + marketValue),
      realized_pnl: fromCents(pos?.realized ?? 0),
    };
  }

  positionViews(account: string): PositionView[] {
    const pos = this.positions.get(account);
    if (!pos || pos.qty === 0) return [];
    const acct = this.accounts.get(account)!;
    const marketValue = pos.qty * this.stats.last;
    const equity = acct.cash + marketValue;
    return [
      {
        symbol: this.symbol,
        name: this.stock.name,
        qty: pos.qty,
        frozen: pos.frozen,
        avg_cost: fromCents(Math.round(pos.costAmount / pos.qty)),
        last: fromCents(this.stats.last),
        market_value: fromCents(marketValue),
        unrealized_pnl: fromCents(marketValue - pos.costAmount),
        realized_pnl: fromCents(pos.realized),
        concentration_pct: equity > 0 ? round((marketValue / equity) * 100, 2) : 0,
      },
    ];
  }

  ledgerEntries(account: string, limit = 50): LedgerEntry[] {
    return (this.ledger.get(account) ?? []).slice(-limit).reverse();
  }

  equityCurve(account: string): { trading_day: string; equity: string }[] {
    this.snapshotEquity(account);
    return [...(this.equity.get(account) ?? [])];
  }

  // --- simulation -----------------------------------------------------------

  /** Advances the synthetic market: the quoting ladder follows RP/last and random takers print trades. */
  step(): void {
    const now = this.now();
    if (this.state.phase === "halted") {
      if (this.state.resume_at > 0 && now >= this.state.resume_at) this.resume();
      return;
    }
    if (now - this.lastQuoteAt >= REQUOTE_MS) this.requote();
    if (this.rng() < FLOW_PROBABILITY) this.randomTaker();
  }

  /** Mock control: halt the symbol. Resting orders are voided, as doc 2.4 requires. */
  halt(resumeInMs: number): void {
    if (this.state.phase === "halted") return;
    const now = this.now();
    for (const o of [...this.bids, ...this.asks]) {
      if (o.rec) this.unrest(o.rec, "halt");
    }
    this.bids = [];
    this.asks = [];
    this.state = {
      ...this.state,
      phase: "halted",
      halt_reason: "manual",
      halt_detail: "Mock 控制台触发的模拟停牌",
      phase_ends_at: 0,
      resume_at: resumeInMs > 0 ? now + resumeInMs : 0,
      ts: now,
    };
    this.bump();
    this.emit({ kind: "state", seq: this.seq });
    this.persist();
  }

  resume(): void {
    if (this.state.phase !== "halted") return;
    const now = this.now();
    this.state = {
      ...this.state,
      phase: "continuous",
      halt_reason: "",
      halt_detail: "",
      phase_ends_at: this.nextSessionClose(now),
      resume_at: 0,
      ts: now,
    };
    this.requote();
    this.emit({ kind: "state", seq: this.seq });
  }

  /** Mock control: forget every account, order and position. */
  reset(): void {
    this.storage?.removeItem(STORAGE_KEY);
    this.storage = null;
  }

  // --- internals: checks ----------------------------------------------------

  private check(account: string, input: OrderInput): { reject?: RejectCode; detail?: string; price: number } {
    const fail = (reject: RejectCode, detail: string) => ({ reject, detail, price: 0 });
    if (input.symbol !== this.symbol) return fail("unknown_symbol", `标的 ${input.symbol} 不存在`);
    if (this.state.phase !== "continuous") {
      const why = this.state.phase === "halted" ? "标的停牌中" : "当前不在交易时段";
      return fail("not_trading", `${why}，暂不接受委托`);
    }
    if (!Number.isInteger(input.qty) || input.qty < 1) return fail("invalid_qty", "委托数量必须是不小于 1 的整数股");
    if (input.qty > this.stock.max_order_qty) {
      return fail("max_order_qty", `单笔委托上限 ${this.stock.max_order_qty} 股`);
    }

    const opposite = input.side === "buy" ? this.asks : this.bids;
    let price: number;
    if (input.type === "limit") {
      if (input.price === null) return fail("invalid_tick", `报价 ${input.priceRaw ?? "(空)"} 不是 0.01 的整数倍`);
      price = input.price;
      if (price < this.limitDown || price > this.limitUp) {
        return fail(
          "price_out_of_band",
          `报价 ${fromCents(price)} 超出价格笼子 [${fromCents(this.limitDown)}, ${fromCents(this.limitUp)}]（参考价 ${fromCents(this.rp)} ±${this.stock.limit_pct}%）`,
        );
      }
    } else {
      if (opposite.length === 0) return fail("no_liquidity", "对手方没有挂单，市价单无法成交");
      // Protected market order: sweeps at most N levels, the rest rests at that price (doc 4.1).
      const levels = aggregate(opposite, MARKET_LEVELS);
      price = toCents(levels[levels.length - 1].price);
    }

    const crossesOwn = opposite.some(
      (o) => o.account === account && (input.side === "buy" ? o.price <= price : o.price >= price),
    );
    if (crossesOwn) return fail("self_trade", "该委托会与你自己的挂单成交，请先撤掉对向挂单");

    const pos = this.positions.get(account);
    if (input.side === "sell") {
      const sellable = (pos?.qty ?? 0) - (pos?.frozen ?? 0);
      if (input.qty > sellable) return fail("insufficient_position", `可卖数量不足：可卖 ${sellable} 股`);
    } else {
      const openBuys = this.openBuyQty(account);
      const held = pos?.qty ?? 0;
      if (held + openBuys + input.qty > this.stock.position_cap) {
        return fail(
          "position_cap",
          `单账户持仓上限 ${this.stock.position_cap} 股：已持有 ${held} 股，未成交买单 ${openBuys} 股`,
        );
      }
      const acct = this.accounts.get(account)!;
      const need = reserveFor(price, input.qty);
      if (need > acct.cash - acct.frozen) {
        return fail(
          "insufficient_funds",
          `可用积分不足：需冻结 ${fromCents(need)}（含手续费），可用 ${fromCents(acct.cash - acct.frozen)}`,
        );
      }
    }
    return { price };
  }

  private openBuyQty(account: string): number {
    let total = 0;
    for (const o of this.bids) if (o.account === account) total += o.remaining;
    return total;
  }

  // --- internals: matching --------------------------------------------------

  private match(taker: Resting): number {
    const book = taker.side === "buy" ? this.asks : this.bids;
    const crosses = (p: number) => (taker.side === "buy" ? p <= taker.price : p >= taker.price);
    while (taker.remaining > 0 && book.length > 0 && crosses(book[0].price)) {
      const maker = book[0];
      const qty = Math.min(taker.remaining, maker.remaining);
      const price = maker.price;
      const now = this.now();
      const trade: Trade = {
        id: String(this.nextTradeId++),
        symbol: this.symbol,
        price: fromCents(price),
        qty,
        taker_side: taker.side,
        kind: "continuous",
        trading_day: this.state.trading_day,
        session: this.state.session,
        ts: now,
        buy_order_id: String(taker.side === "buy" ? taker.id : maker.id),
        sell_order_id: String(taker.side === "sell" ? taker.id : maker.id),
      };
      taker.remaining -= qty;
      maker.remaining -= qty;
      if (maker.mmSlot) this.mmQty[maker.side === "buy" ? 0 : 1][maker.mmSlot[0]][maker.mmSlot[1]] -= qty;
      if (maker.remaining === 0) book.shift();
      this.recordTrade(trade, price);
      this.settle(maker, price, qty, "maker", trade);
      this.settle(taker, price, qty, "taker", trade);
      if (maker.rec) this.emit({ kind: "order", account: maker.account, order: this.orderJson(maker.rec) });
    }
    return taker.remaining;
  }

  private recordTrade(trade: Trade, price: number): void {
    this.seq++;
    this.trades.push(trade);
    this.tradeSeqs.push(this.seq);
    if (this.trades.length > 1000) this.trades.shift();
    if (this.tradeSeqs.length > 1000) this.tradeSeqs.shift();
    const s = this.stats;
    s.last = price;
    s.high = Math.max(s.high, price);
    s.low = Math.min(s.low, price);
    s.volume += trade.qty;
    s.turnover += price * trade.qty;
    s.count++;
    this.addToBars(trade.ts, price, trade.qty);
    this.emit({ kind: "trade", seq: this.seq, trade });
  }

  private addToBars(ts: number, price: number, qty: number): void {
    const apply = (bars: Bar[], time: number) => {
      let bar = bars[bars.length - 1];
      if (!bar || bar.time < time) {
        bar = { time, open: price, high: price, low: price, close: price, volume: 0, turnover: 0, simulated: false };
        bars.push(bar);
      }
      bar.high = Math.max(bar.high, price);
      bar.low = Math.min(bar.low, price);
      bar.close = price;
      bar.volume += qty;
      bar.turnover += price * qty;
      bar.simulated = false;
    };
    apply(this.bars1m, Math.floor(ts / MIN) * MIN);
    // Daily bars are the debut-to-2026-11-29 simulation. The live book trades
    // the contract sample (around 102.52), so it must not be written into that path.
  }

  /** Books one side of a trade for a user account; system accounts are not accounted for. */
  private settle(o: Resting, price: number, qty: number, liquidity: Fill["liquidity"], trade: Trade): void {
    const rec = o.rec;
    const acct = this.accounts.get(o.account);
    if (!rec || !acct) return;
    const amount = price * qty;
    const fee = feeCents(amount, FEE_PPM, MIN_FEE);
    const pos = this.position(o.account);
    const tx = this.nextTxId++;

    rec.filled += qty;
    rec.filledAmount += amount;
    rec.fee += fee;
    rec.status = rec.filled === rec.qty ? "filled" : "partially_filled";
    rec.updatedAt = trade.ts;

    if (rec.side === "buy") {
      const reserved = rec.filled === rec.qty ? 0 : reserveFor(rec.price, rec.qty - rec.filled);
      acct.frozen += reserved - rec.reserved;
      rec.reserved = reserved;
      acct.cash -= amount;
      this.post(o.account, "POINTS", -amount, acct.cash, "trade", trade.id, tx, trade.ts);
      pos.qty += qty;
      pos.costAmount += amount + fee;
      this.post(o.account, this.symbol, qty, pos.qty, "trade", trade.id, tx, trade.ts);
    } else {
      const cost = Math.round((pos.costAmount * qty) / pos.qty);
      pos.costAmount -= cost;
      pos.qty -= qty;
      pos.frozen -= qty;
      pos.realized += amount - fee - cost;
      acct.cash += amount;
      this.post(o.account, this.symbol, -qty, pos.qty, "trade", trade.id, tx, trade.ts);
      this.post(o.account, "POINTS", amount, acct.cash, "trade", trade.id, tx, trade.ts);
    }
    acct.cash -= fee;
    this.post(o.account, "POINTS", -fee, acct.cash, "fee", trade.id, tx, trade.ts);

    const fill: Fill = {
      trade_id: trade.id,
      order_id: String(rec.id),
      symbol: this.symbol,
      side: rec.side,
      price: trade.price,
      qty,
      fee: fromCents(fee),
      liquidity,
      ts: trade.ts,
    };
    const list = this.fills.get(o.account) ?? [];
    list.push(fill);
    if (list.length > 500) list.shift();
    this.fills.set(o.account, list);
    this.snapshotEquity(o.account);
    this.persist();
    this.emit({ kind: "fill", account: o.account, fill });
  }

  private rest(o: Resting): void {
    const book = o.side === "buy" ? this.bids : this.asks;
    const better = (a: number, b: number) => (o.side === "buy" ? a > b : a < b);
    let i = 0;
    while (i < book.length && !better(o.price, book[i].price)) i++;
    book.splice(i, 0, o);
  }

  /** Takes a user order out of the book and releases what it had reserved. */
  private unrest(rec: OrderRec, reason: NonNullable<Order["cancel_reason"]>): void {
    const book = rec.side === "buy" ? this.bids : this.asks;
    const i = book.findIndex((o) => o.id === rec.id && o.rec === rec);
    if (i >= 0) book.splice(i, 1);
    const remaining = rec.qty - rec.filled;
    if (rec.side === "buy") {
      this.accounts.get(rec.account)!.frozen -= rec.reserved;
      rec.reserved = 0;
    } else {
      this.position(rec.account).frozen -= remaining;
    }
    rec.status = "canceled";
    rec.cancelReason = reason;
    rec.updatedAt = this.now();
    this.emit({ kind: "order", account: rec.account, order: this.orderJson(rec) });
  }

  private bump(): void {
    this.seq++;
    this.emit({ kind: "book", seq: this.seq });
  }

  // --- internals: synthetic market -------------------------------------------

  private requote(): void {
    this.lastQuoteAt = this.now();
    this.bids = this.bids.filter((o) => o.account !== MM_ACCOUNT);
    this.asks = this.asks.filter((o) => o.account !== MM_ACCOUNT);
    const target = MM_W_RP * this.rp + MM_W_LAST * this.stats.last;
    this.mmMid += 0.25 * (target - this.mmMid) + gaussian(this.rng) * 2;
    this.placeLadder(Math.round(this.mmMid));
    this.bump();
  }

  private placeLadder(mid: number): void {
    const lowestUserAsk = this.asks.reduce((m, o) => Math.min(m, o.price), Infinity);
    const highestUserBid = this.bids.reduce((m, o) => Math.max(m, o.price), -Infinity);
    for (let side = 0; side < 2; side++) {
      const offsets = side === 0 ? BID_OFFSETS : ASK_OFFSETS;
      for (let i = 0; i < offsets.length; i++) {
        const price = side === 0 ? mid - HALF_SPREAD - offsets[i] : mid + HALF_SPREAD + offsets[i];
        if (price < this.limitDown || price > this.limitUp) continue;
        if (side === 0 ? price >= lowestUserAsk : price <= highestUserBid) continue;
        let slots = this.mmQty[side][i];
        if (!slots || slots.every((q) => q <= 0)) {
          slots = [MM_MIN_QTY + Math.floor(this.rng() * 41)];
          this.mmQty[side][i] = slots;
        }
        slots.forEach((qty, k) => {
          if (qty <= 0) return;
          this.rest({
            id: this.nextSysOrderId++,
            account: MM_ACCOUNT,
            side: side === 0 ? "buy" : "sell",
            price,
            remaining: qty,
            mmSlot: [i, k],
          });
        });
      }
    }
  }

  private randomTaker(): void {
    const drift = Math.max(-0.3, Math.min(0.3, ((this.stats.last - this.rp) / this.rp) * 20));
    const side: Side = this.rng() < 0.5 - drift ? "buy" : "sell";
    const book = side === "buy" ? this.asks : this.bids;
    if (book.length === 0) return;
    const qty = 1 + Math.floor(this.rng() ** 2 * 30);
    this.match({ id: this.nextSysOrderId++, account: FLOW_ACCOUNT, side, price: book[0].price, remaining: qty });
    this.bump();
  }

  private seedHistory(now: number): void {
    const t0 = Math.floor(now / MIN) * MIN;
    const prevClose = toCents(this.state.prev_close);

    // Daily bars: debut (100) through 2026-11-29, with the event path. Volume
    // stays 0, like fixtures/kline.json, and every bar is simulated.
    for (const bar of careerBars(dayStart(now))) {
      this.bars1d.push({ ...bar, volume: 0, turnover: 0, simulated: true });
    }

    // Minute model bars for the earlier session, ending at the previous close;
    // then a gap for the halt before the fixture's result session opens.
    const sessionOpen = t0 - SESSION_OPEN_MINUTES_AGO * MIN;
    const end = sessionOpen - 60 * MIN;
    const count = HISTORY_MINUTES;
    let x = prevClose;
    const closes: number[] = [];
    for (let i = 0; i < count; i++) {
      x += 0.06 * (prevClose - x) + gaussian(this.rng) * 5;
      closes.push(x);
    }
    const drift = closes[count - 1] - prevClose;
    let open = prevClose;
    for (let i = 0; i < count; i++) {
      const tail = Math.max(0, i - (count - 40)) / 39;
      const close = Math.round(closes[i] - drift * tail);
      const wick = () => Math.round(Math.abs(gaussian(this.rng)) * 3);
      this.bars1m.push({
        time: end - (count - 1 - i) * MIN,
        open,
        high: Math.max(open, close) + wick(),
        low: Math.min(open, close) - wick(),
        close,
        volume: 0,
        turnover: 0,
        simulated: true,
      });
      open = close;
    }

    // The fixture session's twelve prints, one a minute, up to the minute before boot.
    const n = SEED_TRADES.length;
    SEED_TRADES.forEach(([price, qty, taker], i) => {
      const ts = t0 - (n - i) * MIN + 20_000;
      const isFixtureTrade = i === n - 1;
      const trade: Trade = {
        id: String(this.nextTradeId++),
        symbol: this.symbol,
        price: fromCents(price),
        qty,
        taker_side: taker,
        kind: "continuous",
        trading_day: this.state.trading_day,
        session: this.state.session,
        ts,
        buy_order_id: isFixtureTrade ? fixtures.trade.buy_order_id : String(90_100 + 2 * i),
        sell_order_id: isFixtureTrade ? fixtures.trade.sell_order_id : String(90_101 + 2 * i),
      };
      this.trades.push(trade);
      this.tradeSeqs.push(this.seq - (n - 1 - i));
      const s = this.stats;
      s.volume += qty;
      s.turnover += price * qty;
      s.count++;
      this.addToBars(ts, price, qty);
    });
  }

  private nextSessionClose(now: number): number {
    const [h, m] = rules.sessions.result_session_close.split(":").map(Number);
    const close = dayStart(now) + (h * 60 + m) * MIN;
    return close > now ? close : close + DAY;
  }

  // --- internals: ledger and views ------------------------------------------

  private position(account: string): PositionRec {
    let pos = this.positions.get(account);
    if (!pos) {
      pos = { qty: 0, frozen: 0, costAmount: 0, realized: 0 };
      this.positions.set(account, pos);
    }
    return pos;
  }

  private post(
    account: string,
    asset: string,
    amount: number,
    balanceAfter: number,
    refType: string,
    refId: string,
    tx: number,
    ts: number,
  ): void {
    const list = this.ledger.get(account) ?? [];
    list.push({
      id: String(this.nextLedgerId++),
      tx_id: String(tx),
      account_id: account,
      asset,
      amount,
      balance_after: balanceAfter,
      ref_type: refType as LedgerEntry["ref_type"],
      ref_id: refId,
      ts,
    });
    if (list.length > 1000) list.shift();
    this.ledger.set(account, list);
  }

  private snapshotEquity(account: string): void {
    const acct = this.accounts.get(account);
    if (!acct) return;
    const day = shanghaiDay(this.now());
    const equity = fromCents(acct.cash + (this.positions.get(account)?.qty ?? 0) * this.stats.last);
    const curve = this.equity.get(account) ?? [];
    const lastPoint = curve[curve.length - 1];
    if (lastPoint && lastPoint.trading_day === day) lastPoint.equity = equity;
    else curve.push({ trading_day: day, equity });
    this.equity.set(account, curve);
  }

  private findOrder(account: string, idRaw: string): OrderRec {
    const rec = this.orders.get(Number(idRaw));
    if (!rec || rec.account !== account) throw new HttpError(404, "order_not_found", `委托 ${idRaw} 不存在`);
    return rec;
  }

  private accountJson(rec: AccountRec): Account {
    return {
      id: rec.id,
      nickname: rec.nickname,
      kind: "user",
      status: "active",
      cash: fromCents(rec.cash),
      frozen: fromCents(rec.frozen),
      created_at: rec.createdAt,
    };
  }

  private orderJson(rec: OrderRec): Order {
    const order: Order = {
      id: String(rec.id),
      cl_ord_id: rec.clOrdId,
      account_id: rec.account,
      symbol: rec.symbol,
      side: rec.side,
      type: rec.type,
      price: fromCents(rec.price),
      qty: rec.qty,
      filled: rec.filled,
      filled_amount: fromCents(rec.filledAmount),
      fee: fromCents(rec.fee),
      status: rec.status,
      auto_relist: rec.autoRelist,
      trading_day: rec.tradingDay,
      session: rec.session,
      created_at: rec.createdAt,
      updated_at: rec.updatedAt,
    };
    if (rec.rejectCode) order.reject_code = rec.rejectCode;
    if (rec.rejectDetail) order.reject_detail = rec.rejectDetail;
    if (rec.cancelReason) order.cancel_reason = rec.cancelReason;
    return order;
  }

  private klineJson(b: Bar, interval: Interval): Kline {
    return {
      symbol: this.symbol,
      interval,
      time: b.time,
      open: fromCents(b.open),
      high: fromCents(b.high),
      low: fromCents(b.low),
      close: fromCents(b.close),
      volume: b.volume,
      turnover: fromCents(b.turnover),
      simulated: b.simulated,
    };
  }

  // --- internals: persistence -----------------------------------------------

  private persist(): void {
    if (!this.storage || this.persistTimer) return;
    this.persistTimer = setTimeout(() => {
      this.persistTimer = null;
      this.flush();
    }, 150);
  }

  /** Writes user state (accounts, orders, positions) so a page reload keeps the session. */
  flush(): void {
    if (!this.storage) return;
    const data: Persisted = {
      v: 1,
      nextUser: this.nextUser,
      nextOrderId: this.nextOrderId,
      nextTradeId: this.nextTradeId,
      nextLedgerId: this.nextLedgerId,
      nextTxId: this.nextTxId,
      accounts: [...this.accounts.values()],
      tokens: [...this.tokens],
      positions: [...this.positions],
      orders: [...this.orders.values()].slice(-500),
      fills: [...this.fills],
      ledger: [...this.ledger],
      equity: [...this.equity],
    };
    try {
      this.storage.setItem(STORAGE_KEY, JSON.stringify(data));
    } catch {
      // Storage full or unavailable: the mock keeps working in memory.
    }
  }

  private restore(): void {
    const raw = this.storage?.getItem(STORAGE_KEY);
    if (!raw) return;
    let data: Persisted;
    try {
      data = JSON.parse(raw) as Persisted;
    } catch {
      return;
    }
    if (data.v !== 1) return;
    this.nextUser = data.nextUser;
    this.nextOrderId = data.nextOrderId;
    this.nextTradeId = Math.max(this.nextTradeId, data.nextTradeId);
    this.nextLedgerId = data.nextLedgerId;
    this.nextTxId = data.nextTxId;
    for (const a of data.accounts) {
      this.accounts.set(a.id, a);
      this.nicknames.set(a.nickname, a.id);
    }
    this.tokens = new Map(data.tokens);
    this.positions = new Map(data.positions);
    this.fills = new Map(data.fills);
    this.ledger = new Map(data.ledger);
    this.equity = new Map(data.equity);
    let restoredOpen = false;
    for (const rec of data.orders) {
      this.orders.set(rec.id, rec);
      this.clOrdIndex.set(`${rec.account}|${rec.clOrdId}`, rec.id);
      if (isOpen(rec.status)) {
        this.rest({ id: rec.id, account: rec.account, side: rec.side, price: rec.price, remaining: rec.qty - rec.filled, rec });
        restoredOpen = true;
      }
    }
    // The fresh ladder may cross orders left over from the previous page load.
    if (restoredOpen) this.requote();
  }
}

function reserveFor(price: number, qty: number): number {
  const amount = price * qty;
  return amount + feeCents(amount, FEE_PPM, MIN_FEE);
}

function round(n: number, digits: number): number {
  const f = 10 ** digits;
  return Math.round(n * f) / f;
}

function aggregate(book: Resting[], levels: number): Level[] {
  const out: Level[] = [];
  for (const o of book) {
    const last = out[out.length - 1];
    const price = fromCents(o.price);
    if (last && last.price === price) {
      last.qty += o.remaining;
      last.orders++;
    } else {
      if (out.length === levels) break;
      out.push({ price, qty: o.remaining, orders: 1 });
    }
  }
  return out;
}

function rollUp(bars: Bar[], ms: number): Bar[] {
  const out: Bar[] = [];
  for (const b of bars) {
    const time = Math.floor(b.time / ms) * ms;
    const last = out[out.length - 1];
    if (last && last.time === time) {
      last.high = Math.max(last.high, b.high);
      last.low = Math.min(last.low, b.low);
      last.close = b.close;
      last.volume += b.volume;
      last.turnover += b.turnover;
      last.simulated = last.simulated && b.simulated;
    } else {
      out.push({ ...b, time });
    }
  }
  return out;
}

function parseOrderInput(body: unknown): OrderInput {
  const bad = (message: string) => new HttpError(400, "bad_request", message);
  if (typeof body !== "object" || body === null) throw bad("请求体必须是 JSON 对象");
  const b = body as Record<string, unknown>;
  if (typeof b.cl_ord_id !== "string" || b.cl_ord_id.length === 0 || b.cl_ord_id.length > 64) {
    throw bad("cl_ord_id 必填，最长 64 个字符");
  }
  if (typeof b.symbol !== "string") throw bad("symbol 必填");
  if (b.side !== "buy" && b.side !== "sell") throw bad("side 必须是 buy 或 sell");
  if (b.type !== "limit" && b.type !== "market") throw bad("type 必须是 limit 或 market");
  if (typeof b.qty !== "number") throw bad("qty 必须是整数");
  if (b.price !== undefined && typeof b.price !== "string") throw bad('price 必须是形如 "102.52" 的字符串');
  if (b.type === "limit" && b.price === undefined) throw bad("限价单必须带 price");
  return {
    clOrdId: b.cl_ord_id,
    symbol: b.symbol,
    side: b.side,
    type: b.type,
    price: typeof b.price === "string" ? parseCents(b.price) : null,
    priceRaw: b.price as string | undefined,
    qty: b.qty,
    autoRelist: b.auto_relist === true,
  };
}
