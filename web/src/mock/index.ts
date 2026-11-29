// Mock mode (`npm run dev:mock`): replaces the transport under the API and
// WebSocket clients with an in-browser stand-in for the gateway. Loaded with a
// dynamic import so none of it ships in a normal build.

import { setTransport, type MockControl, type Transport } from "../api/transport";
import { MockExchange, type MockOptions } from "./exchange";
import { createMockServer } from "./server";
import { MockSocketHub } from "./socket";

const STEP_MS = 500;

export interface MockInstance {
  exchange: MockExchange;
  hub: MockSocketHub;
  transport: Transport;
  control: MockControl;
}

export function createMock(opts: MockOptions & { latencyMs?: number; sync?: boolean } = {}): MockInstance {
  const exchange = new MockExchange(opts);
  const handle = createMockServer(exchange);
  const hub = new MockSocketHub(exchange, { now: opts.now, sync: opts.sync });
  const latency = opts.latencyMs ?? 0;

  const control: MockControl = {
    halt: (resumeInMs) => exchange.halt(resumeInMs),
    resume: () => exchange.resume(),
    dropConnections: () => hub.dropAll(),
    reset: () => exchange.reset(),
  };

  const transport: Transport = {
    mode: "mock",
    async fetch(path, init) {
      if (latency > 0) await new Promise((r) => setTimeout(r, latency));
      const headers = new Headers(init.headers);
      const auth = headers.get("Authorization");
      const token = auth?.startsWith("Bearer ") ? auth.slice(7) : null;
      const body = typeof init.body === "string" ? init.body : null;
      const res = handle(init.method ?? "GET", path, token, body);
      return new Response(JSON.stringify(res.body), {
        status: res.status,
        headers: { "Content-Type": "application/json" },
      });
    },
    openSocket: () => hub.open(),
    control,
  };

  return { exchange, hub, transport, control };
}

let installed: MockInstance | null = null;

/** Installs the mock as the app's transport and starts its synthetic market. */
export function installMock(): MockInstance {
  if (installed) return installed;
  const mock = createMock({ storage: window.localStorage, latencyMs: 40 });
  setTransport(mock.transport);
  mock.hub.start();
  setInterval(() => mock.exchange.step(), STEP_MS);
  window.addEventListener("beforeunload", () => mock.exchange.flush());
  installed = mock;
  return mock;
}
