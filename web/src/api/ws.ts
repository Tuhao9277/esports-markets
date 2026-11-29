import { getTransport, type SocketLike } from "./transport";
import type { WsClientOp, WsEnvelope, WsServerOp } from "./types";

// Client for contracts/ws.md: one shared connection, ref-counted channel
// subscriptions, automatic reconnect that reports the last seen seq per symbol
// so the server can replay what was missed (or send a fresh snapshot).

export type WsStatus = "idle" | "connecting" | "open" | "reconnecting";
export type WsHandler<T = unknown> = (env: WsEnvelope<T>) => void;

const OPEN = 1;
const PING_MS = 20_000;
const STALE_MS = 45_000;
const BACKOFF_MS = [500, 1_000, 2_000, 5_000, 10_000];
const PRIVATE_CHANNELS = new Set(["orders", "fills"]);
// Channels whose every message replaces the previous one: an out-of-order update must not regress the view.
const LATEST_WINS = /^(ticker|depth|state):/;

/** `trade:100001` → `100001`; private channels have no symbol. */
const symbolOf = (channel: string): string | null => channel.split(":")[1] ?? null;

export class MarketSocket {
  private socket: SocketLike | null = null;
  private status: WsStatus = "idle";
  private handlers = new Map<string, Set<WsHandler>>();
  private statusListeners = new Set<(s: WsStatus) => void>();
  private lastSeq = new Map<string, number>();
  private channelSeq = new Map<string, number>();
  private awaitingReset = new Set<string>();
  private token: string | null = null;
  private attempts = 0;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private pingTimer: ReturnType<typeof setInterval> | null = null;
  private lastMessageAt = 0;
  private closedByUs = false;

  getStatus(): WsStatus {
    return this.status;
  }

  onStatus(listener: (s: WsStatus) => void): () => void {
    this.statusListeners.add(listener);
    return () => this.statusListeners.delete(listener);
  }

  /** Listens to a channel; the returned function stops listening. Private channels need setToken(). */
  subscribe<T>(channel: string, handler: WsHandler<T>): () => void {
    let set = this.handlers.get(channel);
    const first = !set;
    if (!set) {
      set = new Set();
      this.handlers.set(channel, set);
    }
    set.add(handler as WsHandler);
    if (first && !PRIVATE_CHANNELS.has(channel)) this.send({ op: "subscribe", channels: [channel] });
    this.ensureConnected();

    return () => {
      const current = this.handlers.get(channel);
      if (!current) return;
      current.delete(handler as WsHandler);
      if (current.size > 0) return;
      this.handlers.delete(channel);
      this.channelSeq.delete(channel);
      if (!PRIVATE_CHANNELS.has(channel)) this.send({ op: "unsubscribe", channels: [channel] });
    };
  }

  /** Authenticates the connection for the private `orders` / `fills` channels; null signs out. */
  setToken(token: string | null): void {
    if (token === this.token) return;
    const hadToken = this.token !== null;
    this.token = token;
    if (token) {
      this.send({ op: "auth", token });
      this.ensureConnected();
    } else if (hadToken && this.socket) {
      // The protocol has no "unauth": drop the connection and come back anonymous.
      this.dropSocket();
      this.connect();
    }
  }

  close(): void {
    this.closedByUs = true;
    if (this.reconnectTimer) clearTimeout(this.reconnectTimer);
    this.reconnectTimer = null;
    this.dropSocket();
    this.setStatus("idle");
  }

  private ensureConnected(): void {
    if (this.socket || this.reconnectTimer) return;
    this.closedByUs = false;
    this.connect();
  }

  private connect(): void {
    this.setStatus(this.attempts > 0 ? "reconnecting" : "connecting");
    const socket = getTransport().openSocket();
    this.socket = socket;
    socket.onopen = () => {
      if (this.socket !== socket) return;
      this.attempts = 0;
      this.lastMessageAt = Date.now();
      this.setStatus("open");
      this.channelSeq.clear();
      this.awaitingReset = new Set(this.lastSeq.keys());
      if (this.token) this.send({ op: "auth", token: this.token });
      const channels = [...this.handlers.keys()].filter((c) => !PRIVATE_CHANNELS.has(c));
      if (channels.length > 0) {
        const op: WsClientOp = { op: "subscribe", channels };
        if (this.lastSeq.size > 0) op.last_seq = Object.fromEntries(this.lastSeq);
        this.send(op);
      }
      this.pingTimer = setInterval(() => this.heartbeat(), PING_MS);
    };
    socket.onmessage = (ev) => {
      if (this.socket !== socket) return;
      this.lastMessageAt = Date.now();
      this.dispatch(ev.data);
    };
    socket.onclose = () => {
      if (this.socket !== socket) return;
      this.dropSocket();
      this.scheduleReconnect();
    };
    socket.onerror = () => {
      // A close event always follows; reconnect is handled there.
    };
  }

  private heartbeat(): void {
    if (Date.now() - this.lastMessageAt > STALE_MS) {
      this.dropSocket();
      this.scheduleReconnect();
      return;
    }
    this.send({ op: "ping" });
  }

  private scheduleReconnect(): void {
    if (this.closedByUs || this.reconnectTimer) return;
    if (this.handlers.size === 0 && !this.token) {
      this.setStatus("idle");
      return;
    }
    const delay = BACKOFF_MS[Math.min(this.attempts, BACKOFF_MS.length - 1)];
    this.attempts++;
    this.setStatus("reconnecting");
    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = null;
      this.connect();
    }, delay);
  }

  private dropSocket(): void {
    if (this.pingTimer) clearInterval(this.pingTimer);
    this.pingTimer = null;
    const socket = this.socket;
    this.socket = null;
    if (!socket) return;
    socket.onopen = socket.onmessage = socket.onclose = socket.onerror = null;
    try {
      socket.close();
    } catch {
      // Already closed.
    }
  }

  private send(op: WsClientOp): void {
    if (this.socket && this.socket.readyState === OPEN) this.socket.send(JSON.stringify(op));
  }

  private dispatch(raw: unknown): void {
    if (typeof raw !== "string") return;
    let msg: WsEnvelope | WsServerOp;
    try {
      msg = JSON.parse(raw) as WsEnvelope | WsServerOp;
    } catch {
      return;
    }
    if ("op" in msg) {
      if (msg.op === "error") console.warn(`[ws] server error: ${msg.code}${msg.message ? ` ${msg.message}` : ""}`);
      return;
    }
    if (typeof msg.ch !== "string") return;

    if (LATEST_WINS.test(msg.ch)) {
      const seen = this.channelSeq.get(msg.ch);
      if (msg.type === "update" && seen !== undefined && msg.seq < seen) return;
      this.channelSeq.set(msg.ch, msg.seq);
    }
    const symbol = symbolOf(msg.ch);
    if (symbol) {
      // The first snapshot after a (re)connect means the server reset this symbol's stream.
      if (msg.type === "snapshot" && this.awaitingReset.delete(symbol)) this.lastSeq.set(symbol, msg.seq);
      else this.lastSeq.set(symbol, Math.max(this.lastSeq.get(symbol) ?? 0, msg.seq));
    }

    const set = this.handlers.get(msg.ch);
    if (!set) return;
    for (const handler of [...set]) handler(msg);
  }

  private setStatus(status: WsStatus): void {
    if (status === this.status) return;
    this.status = status;
    for (const l of [...this.statusListeners]) l(status);
  }
}

export const marketSocket = new MarketSocket();
