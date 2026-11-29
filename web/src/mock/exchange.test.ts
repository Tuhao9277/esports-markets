import { beforeEach, describe, expect, it } from "vitest";
import type { NewOrderRequest, Order } from "../api/types";
import { feeCents, toCents } from "../lib/money";
import { HttpError, MockExchange, type MockEvent, type MockStorage } from "./exchange";
import { fixtures } from "./fixtures";

const START = Date.parse("2026-11-29T20:30:00+08:00");
const SYMBOL = "100001";

let clock: number;
let ex: MockExchange;
let user: string;
let clSeq = 0;

function memoryStorage(): MockStorage & { data: Map<string, string> } {
  const data = new Map<string, string>();
  return {
    data,
    getItem: (k) => data.get(k) ?? null,
    setItem: (k, v) => void data.set(k, v),
    removeItem: (k) => void data.delete(k),
  };
}

function order(partial: Partial<NewOrderRequest> & Pick<NewOrderRequest, "side" | "qty">): NewOrderRequest {
  return { cl_ord_id: `t-${++clSeq}`, symbol: SYMBOL, type: "limit", ...partial };
}

function userId(e: MockExchange, nickname: string): string {
  const { token } = e.register(nickname);
  return e.authenticate(token)!;
}

beforeEach(() => {
  clock = START;
  ex = new MockExchange({ now: () => clock, seed: 7 });
  user = userId(ex, "tester");
});

describe("seed", () => {
  it("starts from the contract fixtures", () => {
    const view = ex.symbolView();
    const fx = fixtures.symbolView;
    expect(view.stock).toEqual(fx.stock);
    expect(view.ticker).toEqual({ ...fx.ticker, ts: START });
    expect(view.state).toEqual({
      ...fx.state,
      ts: START,
      phase_ends_at: Date.parse("2026-11-29T23:00:00+08:00"),
    });
    expect(view.last_settlement).toEqual(fx.last_settlement);

    const depth = ex.depth(5);
    expect(depth.bids.slice(0, 3)).toEqual(fixtures.depth.bids);
    expect(depth.asks.slice(0, 2)).toEqual(fixtures.depth.asks);
    expect(depth.bids).toHaveLength(5);
    expect(depth.asks).toHaveLength(5);
    expect(ex.depth(10).asks).toHaveLength(10);

    const trades = ex.recentTrades(50);
    expect(trades).toHaveLength(12);
    expect(trades[0]).toEqual({ ...fixtures.trade, ts: trades[0].ts });
    expect(trades[0].ts).toBeGreaterThan(trades[1].ts);
  });

  it("serves klines in ascending order and labels backfilled bars as simulated", () => {
    const debut = Date.parse("2019-02-25T00:00:00+08:00");
    const page = ex.klines("1d", debut, undefined, 2000);
    expect(page[0]).toMatchObject({ time: debut, open: "100.00", close: "100.00", simulated: true, volume: 0 });
    expect(page).toHaveLength(2000);
    const rest = ex.klines("1d", page[page.length - 1].time + 1, undefined, 2000);
    expect(rest[0].time).toBe(page[page.length - 1].time + 86_400_000);
    expect(rest[rest.length - 1].time).toBe(Date.parse("2026-11-29T00:00:00+08:00"));
    expect(rest.every((k) => k.simulated && k.volume === 0)).toBe(true);
    const recent = ex.klines("1d", undefined, undefined, 2000);
    expect(recent[0].time).toBeGreaterThan(debut);

    const m1 = ex.klines("1m", undefined, undefined, 500);
    expect(m1).toHaveLength(500);
    expect(m1.every((k, i) => i === 0 || k.time > m1[i - 1].time)).toBe(true);
    expect(m1.slice(-12).every((k) => !k.simulated)).toBe(true);
    expect(m1.slice(-12).reduce((s, k) => s + k.volume, 0)).toBe(180);
    for (const k of m1) {
      expect(toCents(k.high)).toBeGreaterThanOrEqual(Math.max(toCents(k.open), toCents(k.close)));
      expect(toCents(k.low)).toBeLessThanOrEqual(Math.min(toCents(k.open), toCents(k.close)));
    }

    const m5 = ex.klines("5m", undefined, undefined, 2000);
    expect(m5.every((k) => k.time % 300_000 === 0)).toBe(true);
    expect(m5.reduce((s, k) => s + k.volume, 0)).toBe(180);
    expect(ex.klines("1m", m1[10].time, m1[19].time)).toHaveLength(10);
  });
});

describe("accounts", () => {
  it("grants the registration points and records them in the ledger", () => {
    const view = ex.accountView(user);
    expect(view).toMatchObject({ available: "100000.00", equity: "100000.00", market_value: "0.00", realized_pnl: "0.00" });
    expect(view.account).toMatchObject({ nickname: "tester", kind: "user", status: "active", cash: "100000.00", frozen: "0.00" });
    expect(ex.ledgerEntries(user)).toEqual([
      expect.objectContaining({ asset: "POINTS", amount: 10_000_000, balance_after: 10_000_000, ref_type: "grant" }),
    ]);
    expect(ex.equityCurve(user)).toEqual([{ trading_day: "2026-11-29", equity: "100000.00" }]);
  });

  it("rejects bad or duplicate nicknames and unknown logins", () => {
    expect(() => ex.register("x")).toThrowError(HttpError);
    expect(() => ex.register("tester")).toThrowError(/已注册/);
    expect(() => ex.login("nobody")).toThrowError(/请先注册/);
    const { token, account } = ex.login("tester");
    expect(ex.authenticate(token)).toBe(account.id);
    expect(ex.authenticate("garbage")).toBeNull();
  });
});

describe("orders", () => {
  it("fills a crossing limit order at the resting price and books cash, position, fee and ledger", () => {
    const o = ex.placeOrder(user, order({ side: "buy", qty: 10, price: "102.90" }));
    const fee = feeCents(102_830, 500, 1);
    expect(o).toMatchObject({ status: "filled", filled: 10, filled_amount: "1028.30", fee: "0.51", price: "102.90" });

    const view = ex.accountView(user);
    expect(toCents(view.account.cash)).toBe(10_000_000 - 102_830 - fee);
    expect(view.account.frozen).toBe("0.00");
    expect(ex.positionViews(user)).toEqual([
      expect.objectContaining({ symbol: SYMBOL, name: "BIN", qty: 10, frozen: 0, avg_cost: "102.88", last: "102.83", market_value: "1028.30" }),
    ]);
    expect(ex.listFills(user, {})).toEqual([
      expect.objectContaining({ order_id: o.id, side: "buy", price: "102.83", qty: 10, fee: "0.51", liquidity: "taker" }),
    ]);
    const ledger = ex.ledgerEntries(user);
    expect(ledger.map((e) => [e.asset, e.amount, e.ref_type])).toEqual([
      ["POINTS", -fee, "fee"],
      [SYMBOL, 10, "trade"],
      ["POINTS", -102_830, "trade"],
      ["POINTS", 10_000_000, "grant"],
    ]);
    expect(ledger[0].balance_after).toBe(toCents(view.account.cash));
    expect(new Set(ledger.slice(0, 3).map((e) => e.tx_id)).size).toBe(1);

    expect(ex.ticker()).toMatchObject({ last: "102.83", volume: 190, trade_count: 13 });
    expect(ex.recentTrades(1)[0]).toMatchObject({ price: "102.83", qty: 10, taker_side: "buy", buy_order_id: o.id });
  });

  it("rests a passive order, freezes its cost, and releases it on cancel", () => {
    const o = ex.placeOrder(user, order({ side: "buy", qty: 10, price: "102.50" }));
    expect(o).toMatchObject({ status: "new", filled: 0 });
    const reserved = 102_500 + feeCents(102_500, 500, 1);
    expect(toCents(ex.accountView(user).account.frozen)).toBe(reserved);
    expect(toCents(ex.accountView(user).available)).toBe(10_000_000 - reserved);
    expect(ex.depth(5).bids[0]).toEqual({ price: "102.50", qty: 10, orders: 1 });
    expect(ex.listOrders(user, { open: true })).toHaveLength(1);

    const canceled = ex.cancelOrder(user, o.id);
    expect(canceled).toMatchObject({ status: "canceled", cancel_reason: "user" });
    expect(ex.accountView(user)).toMatchObject({ available: "100000.00" });
    expect(ex.depth(5).bids[0].price).toBe("102.21");
    expect(ex.listOrders(user, { open: true })).toHaveLength(0);
    expect(() => ex.cancelOrder(user, o.id)).toThrowError(/无法撤单/);
    expect(() => ex.cancelOrder(user, "123456")).toThrowError(HttpError);
  });

  it("does not let one account cancel or read another account's order", () => {
    const o = ex.placeOrder(user, order({ side: "buy", qty: 10, price: "102.50" }));
    const other = userId(ex, "other");
    expect(() => ex.cancelOrder(other, o.id)).toThrowError(HttpError);
    expect(() => ex.order(other, o.id)).toThrowError(HttpError);
    expect(ex.listOrders(other, {})).toHaveLength(0);
  });

  it("returns the original order for a repeated cl_ord_id", () => {
    const req = order({ side: "buy", qty: 10, price: "102.50" });
    const first = ex.placeOrder(user, req);
    const second = ex.placeOrder(user, req);
    expect(second.id).toBe(first.id);
    expect(ex.listOrders(user, {})).toHaveLength(1);
    expect(ex.depth(5).bids[0].qty).toBe(10);
  });

  it("rejects with the contract's reject codes instead of HTTP errors", () => {
    const reject = (req: NewOrderRequest): Order => {
      const o = ex.placeOrder(user, req);
      expect(o.status).toBe("rejected");
      expect(o.reject_detail).toBeTruthy();
      return o;
    };
    expect(reject(order({ side: "buy", qty: 1, price: "123.03" })).reject_code).toBe("price_out_of_band");
    expect(reject(order({ side: "buy", qty: 1, price: "82.01" })).reject_code).toBe("price_out_of_band");
    expect(reject(order({ side: "buy", qty: 1, price: "102.555" })).reject_code).toBe("invalid_tick");
    expect(reject(order({ side: "buy", qty: 0, price: "102.50" })).reject_code).toBe("invalid_qty");
    expect(reject(order({ side: "buy", qty: 1.5, price: "102.50" })).reject_code).toBe("invalid_qty");
    expect(reject(order({ side: "buy", qty: 501, price: "102.50" })).reject_code).toBe("max_order_qty");
    expect(reject(order({ side: "sell", qty: 1, price: "102.50" })).reject_code).toBe("insufficient_position");
    expect(reject({ ...order({ side: "buy", qty: 1, price: "102.50" }), symbol: "999999" }).reject_code).toBe("unknown_symbol");

    expect(ex.accountView(user).available).toBe("100000.00");
    expect(ex.listOrders(user, { open: true })).toHaveLength(0);
    expect(ex.depth(5).bids.slice(0, 3)).toEqual(fixtures.depth.bids);

    expect(() => ex.placeOrder(user, { symbol: SYMBOL })).toThrowError(HttpError);
    expect(() => ex.placeOrder(user, { ...order({ side: "buy", qty: 1 }), price: 102.5 })).toThrowError(/字符串/);
  });

  it("enforces the position cap and available funds across open orders", () => {
    expect(ex.placeOrder(user, order({ side: "buy", qty: 500, price: "102.50" })).status).toBe("new");
    expect(ex.placeOrder(user, order({ side: "buy", qty: 401, price: "82.02" }))).toMatchObject({
      status: "rejected",
      reject_code: "position_cap",
    });
    expect(ex.placeOrder(user, order({ side: "buy", qty: 400, price: "123.02" }))).toMatchObject({
      status: "rejected",
      reject_code: "insufficient_funds",
    });
  });

  it("blocks an order that would trade against the account's own resting order", () => {
    ex.placeOrder(user, order({ side: "buy", qty: 20, type: "market" }));
    expect(ex.placeOrder(user, order({ side: "sell", qty: 10, price: "102.70" })).status).toBe("new");
    expect(ex.positionViews(user)[0]).toMatchObject({ qty: 20, frozen: 10 });
    expect(ex.placeOrder(user, order({ side: "buy", qty: 5, price: "102.70" }))).toMatchObject({
      status: "rejected",
      reject_code: "self_trade",
    });
    expect(ex.placeOrder(user, order({ side: "sell", qty: 11, price: "104.00" }))).toMatchObject({
      status: "rejected",
      reject_code: "insufficient_position",
    });
  });

  it("sweeps at most five levels with a market order and rests the remainder at the protection price", () => {
    const asks = ex.depth(10).asks;
    const fiveLevels = asks.slice(0, 5).reduce((s, l) => s + l.qty, 0);
    expect(fiveLevels).toBeLessThan(400);
    const o = ex.placeOrder(user, order({ side: "buy", qty: 400, type: "market" }));
    expect(o).toMatchObject({ type: "market", status: "partially_filled", filled: fiveLevels, price: asks[4].price });
    const after = ex.depth(5);
    expect(after.bids[0]).toEqual({ price: asks[4].price, qty: 400 - fiveLevels, orders: 1 });
    expect(after.asks[0].price).toBe(asks[5].price);
    const expected = asks.slice(0, 5).reduce((s, l) => s + toCents(l.price) * l.qty, 0);
    expect(toCents(o.filled_amount)).toBe(expected);
  });

  it("sells from the position, realizes P&L on moving average cost, and keeps equity = grant + realized + unrealized", () => {
    ex.placeOrder(user, order({ side: "buy", qty: 60, type: "market" }));
    ex.placeOrder(user, order({ side: "sell", qty: 25, type: "market" }));
    const view = ex.accountView(user);
    const [pos] = ex.positionViews(user);
    expect(pos.qty).toBe(35);
    expect(toCents(view.realized_pnl)).toBeLessThan(0);
    expect(toCents(view.equity) - 10_000_000).toBe(toCents(pos.realized_pnl) + toCents(pos.unrealized_pnl));
    expect(toCents(view.equity)).toBe(toCents(view.account.cash) + toCents(view.market_value));
    const points = ex.ledgerEntries(user, 500).filter((e) => e.asset === "POINTS");
    expect(points.reduce((s, e) => s + e.amount, 0)).toBe(toCents(view.account.cash));
    const shares = ex.ledgerEntries(user, 500).filter((e) => e.asset === SYMBOL);
    expect(shares.reduce((s, e) => s + e.amount, 0)).toBe(35);
    expect(pos.concentration_pct).toBeCloseTo((toCents(pos.market_value) / toCents(view.equity)) * 100, 1);
  });
});

describe("preview", () => {
  it("estimates the fill against the book without placing anything", () => {
    const p = ex.previewOrder(user, order({ side: "buy", qty: 60, price: "103.00" }));
    expect(p).toEqual({ est_fill_qty: 60, est_avg_price: "102.94", est_slippage_pct: 0.1102, est_fee: "3.09", levels_consumed: 2 });
    expect(ex.listOrders(user, {})).toHaveLength(0);
    expect(ex.depth(5).asks.slice(0, 2)).toEqual(fixtures.depth.asks);

    expect(ex.previewOrder(user, order({ side: "buy", qty: 10, price: "102.50" }))).toMatchObject({ est_fill_qty: 0, est_avg_price: "0.00" });
    expect(ex.previewOrder(user, order({ side: "buy", qty: 10, price: "130.00" }))).toMatchObject({ would_reject: "price_out_of_band" });
    expect(ex.previewOrder(user, order({ side: "sell", qty: 10, type: "market" }))).toMatchObject({ would_reject: "insufficient_position" });
  });
});

describe("synthetic market", () => {
  it("prints trades, keeps the book two-sided inside the band, and fills resting user orders as maker", () => {
    const events: MockEvent[] = [];
    ex.subscribe((ev) => events.push(ev));
    const o = ex.placeOrder(user, order({ side: "buy", qty: 5, price: "102.60" }));
    expect(o.status).toBe("new");
    for (let i = 0; i < 400 && ex.order(user, o.id).status !== "filled"; i++) {
      clock += 500;
      ex.step();
      const d = ex.depth(5);
      expect(d.bids.length).toBeGreaterThan(0);
      expect(d.asks.length).toBeGreaterThan(0);
      expect(toCents(d.bids[0].price)).toBeLessThan(toCents(d.asks[0].price));
    }
    expect(ex.order(user, o.id)).toMatchObject({ status: "filled", filled: 5, filled_amount: "513.00" });
    expect(ex.listFills(user, {}).every((f) => f.liquidity === "maker" && f.price === "102.60")).toBe(true);
    expect(events.some((e) => e.kind === "fill" && e.account === user)).toBe(true);
    expect(events.some((e) => e.kind === "order" && e.account === user && e.order.status === "filled")).toBe(true);
    const seqs = events.filter((e) => e.kind === "trade" || e.kind === "book").map((e) => (e as { seq: number }).seq);
    expect(seqs.every((s, i) => i === 0 || s > seqs[i - 1])).toBe(true);

    for (let i = 0; i < 2000; i++) {
      clock += 500;
      ex.step();
    }
    const t = ex.ticker();
    expect(Math.abs(t.change_pct)).toBeLessThan(5);
    expect(t.trade_count).toBeGreaterThan(100);
    expect(toCents(ex.klines("1m", undefined, undefined, 1)[0].close)).toBe(toCents(t.last));
  });

  it("replays trades after a given seq, or reports the gap as too old", () => {
    const from = ex.currentSeq();
    ex.placeOrder(user, order({ side: "buy", qty: 30, type: "market" }));
    const missed = ex.tradesSince(from)!;
    expect(missed.map((m) => m.trade.price)).toEqual(["102.83", "103.00"]);
    expect(missed.every((m) => m.seq > from)).toBe(true);
    expect(ex.tradesSince(ex.currentSeq())).toEqual([]);
    expect(ex.tradesSince(1)).toBeNull();
  });
});

describe("halt", () => {
  it("voids resting orders, rejects new ones, and trades again after resuming", () => {
    const o = ex.placeOrder(user, order({ side: "buy", qty: 10, price: "102.50" }));
    ex.halt(600_000);
    expect(ex.stateJson()).toMatchObject({ phase: "halted", halt_reason: "manual", resume_at: START + 600_000 });
    expect(ex.order(user, o.id)).toMatchObject({ status: "canceled", cancel_reason: "halt" });
    expect(ex.accountView(user).available).toBe("100000.00");
    expect(ex.depth(5)).toMatchObject({ bids: [], asks: [] });
    expect(ex.placeOrder(user, order({ side: "buy", qty: 10, price: "102.50" }))).toMatchObject({
      status: "rejected",
      reject_code: "not_trading",
    });
    expect(ex.placeOrder(user, order({ side: "buy", qty: 10, type: "market" })).reject_code).toBe("not_trading");

    clock += 600_000;
    ex.step();
    expect(ex.stateJson()).toMatchObject({ phase: "continuous", resume_at: 0 });
    expect(ex.placeOrder(user, order({ side: "buy", qty: 10, type: "market" })).status).toBe("filled");
  });
});

describe("persistence", () => {
  it("keeps accounts, positions and open orders across a reload", () => {
    const storage = memoryStorage();
    const a = new MockExchange({ now: () => clock, seed: 7, storage });
    const { token } = a.register("keeper");
    const id = a.authenticate(token)!;
    a.placeOrder(id, order({ side: "buy", qty: 20, type: "market" }));
    const resting = a.placeOrder(id, order({ side: "buy", qty: 10, price: "102.50" }));
    const before = a.accountView(id);
    a.flush();

    const b = new MockExchange({ now: () => clock, seed: 7, storage });
    expect(b.authenticate(token)).toBe(id);
    expect(b.accountView(id).account).toEqual(before.account);
    expect(b.positionViews(id)[0]).toMatchObject({ qty: 20 });
    expect(b.listOrders(id, { open: true }).map((o) => o.id)).toEqual([resting.id]);
    expect(b.depth(5).bids[0]).toEqual({ price: "102.50", qty: 10, orders: 1 });
    expect(b.cancelOrder(id, resting.id).status).toBe("canceled");
    expect(Number(b.placeOrder(id, order({ side: "buy", qty: 1, type: "market" })).id)).toBeGreaterThan(Number(resting.id));

    b.reset();
    b.flush();
    expect(storage.data.size).toBe(0);
  });
});
