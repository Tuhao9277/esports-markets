// The one seam between the pages and the backend. The API client and the
// WebSocket client only ever talk to the current transport, so swapping the
// real gateway for the in-browser mock (src/mock) changes nothing above it.

export interface SocketLike {
  readonly readyState: number;
  onopen: ((ev: unknown) => void) | null;
  onmessage: ((ev: { data: unknown }) => void) | null;
  onclose: ((ev: unknown) => void) | null;
  onerror: ((ev: unknown) => void) | null;
  send(data: string): void;
  close(): void;
}

/** Knobs of the mock backend, shown in the UI only in mock mode. */
export interface MockControl {
  /** Halts the symbol for `resumeInMs` (0 = resume time unknown), voiding resting orders. */
  halt(resumeInMs: number): void;
  resume(): void;
  /** Closes every WebSocket so the reconnect path can be exercised. */
  dropConnections(): void;
  /** Forgets all mock accounts, orders and positions. Reload the page afterwards. */
  reset(): void;
}

export interface Transport {
  mode: "live" | "mock";
  fetch(path: string, init: RequestInit): Promise<Response>;
  /** Opens the WebSocket of contracts/ws.md. */
  openSocket(): SocketLike;
  control?: MockControl;
}

const live: Transport = {
  mode: "live",
  fetch: (path, init) => fetch(path, init),
  openSocket: () => {
    const scheme = location.protocol === "https:" ? "wss" : "ws";
    // SocketLike is the subset of WebSocket the client uses; only the handler parameter types are narrower.
    return new WebSocket(`${scheme}://${location.host}/ws`) as unknown as SocketLike;
  },
};

let current: Transport = live;

export const getTransport = (): Transport => current;
export const setTransport = (t: Transport): void => {
  current = t;
};
export const resetTransport = (): void => {
  current = live;
};
