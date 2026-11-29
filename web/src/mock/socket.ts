// WebSocket surface of the mock: the ops, envelope and channels of
// contracts/ws.md, fed by MockExchange events.

import type { SocketLike } from "../api/transport";
import type { Interval, WsClientOp, WsEnvelope } from "../api/types";
import type { MockEvent, MockExchange } from "./exchange";

const AGGREGATE_MS = 500;
const MAX_SYMBOLS = 20;
const CHANNEL_RE = /^(ticker|depth|trade|state|alert):(\d{6})$|^kline:(\d{6}):(1m|5m|15m|1h|1d)$/;

const CONNECTING = 0;
const OPEN = 1;
const CLOSED = 3;

class MockSocket implements SocketLike {
  readyState = CONNECTING;
  onopen: ((ev: unknown) => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  onclose: ((ev: unknown) => void) | null = null;
  onerror: ((ev: unknown) => void) | null = null;

  channels = new Set<string>();
  account: string | null = null;

  constructor(private hub: MockSocketHub) {}

  send(data: string): void {
    if (this.readyState !== OPEN) return;
    this.hub.receive(this, data);
  }

  close(): void {
    if (this.readyState === CLOSED) return;
    this.readyState = CLOSED;
    this.hub.remove(this);
    this.onclose?.({});
  }

  /** Messages arrive asynchronously, in order, like on a real socket. */
  deliver(message: unknown): void {
    const data = JSON.stringify(message);
    queueMicrotask(() => {
      if (this.readyState === OPEN) this.onmessage?.({ data });
    });
  }
}

export class MockSocketHub {
  private sockets = new Set<MockSocket>();
  private dirty = { book: false, ticker: false, kline: false };
  private timer: ReturnType<typeof setInterval> | null = null;

  constructor(
    private ex: MockExchange,
    private opts: { now?: () => number; sync?: boolean } = {},
  ) {
    ex.subscribe((ev) => this.onEvent(ev));
  }

  /** Starts the 500ms aggregation of depth, ticker and kline pushes. */
  start(): void {
    if (!this.timer) this.timer = setInterval(() => this.flush(), AGGREGATE_MS);
  }

  stop(): void {
    if (this.timer) clearInterval(this.timer);
    this.timer = null;
  }

  open(): SocketLike {
    const socket = new MockSocket(this);
    this.sockets.add(socket);
    const connect = () => {
      if (socket.readyState !== CONNECTING) return;
      socket.readyState = OPEN;
      socket.onopen?.({});
    };
    if (this.opts.sync) queueMicrotask(connect);
    else setTimeout(connect, 30);
    return socket;
  }

  /** Mock control: drops every connection, as a network blip would. */
  dropAll(): void {
    for (const s of [...this.sockets]) s.close();
  }

  remove(socket: MockSocket): void {
    this.sockets.delete(socket);
  }

  receive(socket: MockSocket, raw: string): void {
    let op: WsClientOp;
    try {
      op = JSON.parse(raw) as WsClientOp;
    } catch {
      socket.deliver({ op: "error", code: "bad_request" });
      return;
    }
    switch (op.op) {
      case "ping":
        socket.deliver({ op: "pong", ts: this.now() });
        return;
      case "auth": {
        const account = this.ex.authenticate(op.token);
        if (!account) {
          socket.deliver({ op: "error", code: "unauthorized" });
          return;
        }
        socket.account = account;
        socket.deliver({ op: "authed", account_id: account });
        return;
      }
      case "unsubscribe":
        for (const ch of op.channels ?? []) socket.channels.delete(ch);
        return;
      case "subscribe":
        this.subscribe(socket, op.channels ?? [], op.last_seq ?? {});
        return;
      default:
        socket.deliver({ op: "error", code: "bad_request" });
    }
  }

  private subscribe(socket: MockSocket, channels: string[], lastSeq: Record<string, number>): void {
    const valid = channels.filter((ch) => CHANNEL_RE.test(ch));
    if (valid.length !== channels.length) socket.deliver({ op: "error", code: "unknown_channel" });
    const symbols = new Set([...socket.channels, ...valid].map((ch) => ch.split(":")[1]));
    if (symbols.size > MAX_SYMBOLS) {
      socket.deliver({ op: "error", code: "too_many_symbols" });
      return;
    }
    socket.deliver({ op: "subscribed", channels: valid });
    for (const ch of valid) {
      socket.channels.add(ch);
      const [kind, code] = ch.split(":");
      if (code !== this.ex.symbol) continue;
      const seq = this.ex.currentSeq();
      switch (kind) {
        case "ticker":
          socket.deliver(this.envelope(ch, "snapshot", seq, this.ex.ticker()));
          break;
        case "depth":
          socket.deliver(this.envelope(ch, "snapshot", seq, this.ex.depth(10)));
          break;
        case "state":
          socket.deliver(this.envelope(ch, "snapshot", seq, this.ex.stateJson()));
          break;
        case "trade": {
          const missed = lastSeq[code] !== undefined ? this.ex.tradesSince(lastSeq[code]) : null;
          if (missed) {
            for (const m of missed) socket.deliver(this.envelope(ch, "update", m.seq, m.trade));
          } else {
            socket.deliver(this.envelope(ch, "snapshot", seq, this.ex.recentTrades(50).reverse()));
          }
          break;
        }
        // kline and alert: no snapshot, history comes from REST.
      }
    }
  }

  private onEvent(ev: MockEvent): void {
    switch (ev.kind) {
      case "trade":
        this.broadcast(`trade:${this.ex.symbol}`, "update", ev.seq, ev.trade);
        this.dirty.ticker = true;
        this.dirty.kline = true;
        break;
      case "book":
        this.dirty.book = true;
        this.dirty.ticker = true;
        break;
      case "state":
        this.broadcast(`state:${this.ex.symbol}`, "update", ev.seq, this.ex.stateJson());
        break;
      case "order":
        this.deliverPrivate(ev.account, "orders", ev.order);
        break;
      case "fill":
        this.deliverPrivate(ev.account, "fills", ev.fill);
        break;
    }
    if (this.opts.sync) this.flush();
  }

  private flush(): void {
    const seq = this.ex.currentSeq();
    const code = this.ex.symbol;
    if (this.dirty.book) this.broadcast(`depth:${code}`, "update", seq, this.ex.depth(10));
    if (this.dirty.ticker) this.broadcast(`ticker:${code}`, "update", seq, this.ex.ticker());
    if (this.dirty.kline) {
      const intervals = new Set<Interval>();
      for (const s of this.sockets) {
        for (const ch of s.channels) if (ch.startsWith(`kline:${code}:`)) intervals.add(ch.split(":")[2] as Interval);
      }
      for (const interval of intervals) {
        const bar = this.ex.currentKline(interval);
        if (bar) this.broadcast(`kline:${code}:${interval}`, "update", seq, bar);
      }
    }
    this.dirty = { book: false, ticker: false, kline: false };
  }

  private broadcast(ch: string, type: WsEnvelope["type"], seq: number, data: unknown): void {
    for (const s of this.sockets) if (s.channels.has(ch)) s.deliver(this.envelope(ch, type, seq, data));
  }

  private deliverPrivate(account: string, ch: string, data: unknown): void {
    for (const s of this.sockets) {
      if (s.account === account) s.deliver(this.envelope(ch, "update", this.ex.currentSeq(), data));
    }
  }

  private envelope(ch: string, type: WsEnvelope["type"], seq: number, data: unknown): WsEnvelope {
    return { ch, type, seq, ts: this.now(), data };
  }

  private now(): number {
    return (this.opts.now ?? Date.now)();
  }
}
