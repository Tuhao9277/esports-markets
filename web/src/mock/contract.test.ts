// Holds the mock to contracts/openapi.yaml: every response the pages rely on is
// validated against the response schema of its path, with the schemas tightened
// so that a missing or misspelled field fails (the YAML itself marks nothing as
// required). If this passes, pages built on the mock see the same shapes the
// real gateway is specified to return.

import Ajv, { type ValidateFunction } from "ajv";
import { beforeEach, describe, expect, it } from "vitest";
import { parse } from "yaml";
import openapiText from "@contracts/openapi.yaml?raw";
import { api, setToken } from "../api/client";
import { resetTransport, setTransport } from "../api/transport";
import { MarketSocket } from "../api/ws";
import type { WsEnvelope } from "../api/types";
import { createMock, type MockInstance } from "./index";

type Json = Record<string, unknown>;

// Fields the contract allows to be absent (`omitempty` in exchange/pkg/types, `?` in api/types.ts).
const OPTIONAL: Record<string, string[]> = {
  SymbolState: ["auction_kind", "halt_reason", "halt_detail", "match_id"],
  SymbolView: ["next_match", "last_settlement"],
  Order: ["reject_code", "reject_detail", "cancel_reason"],
  OrderPreview: ["would_reject", "reject_detail"],
  ReferencePrice: ["settlement"],
  HaltEvent: ["symbol", "match_id", "detail"],
  Match: ["score"],
  Post: ["parent_id"],
};

function tighten(doc: Json): Json {
  const schemas = (doc.components as Json).schemas as Record<string, Json>;
  for (const [name, schema] of Object.entries(schemas)) {
    if (schema.type !== "object" || !schema.properties) continue;
    const optional = OPTIONAL[name] ?? [];
    schema.required = Object.keys(schema.properties as Json).filter((k) => !optional.includes(k));
    if (schema.additionalProperties === undefined) schema.additionalProperties = false;
    for (const prop of Object.values(schema.properties as Record<string, Json>)) {
      if (prop.type === "object" && prop.properties) prop.required = Object.keys(prop.properties as Json);
    }
  }
  return doc;
}

const doc = tighten(parse(openapiText) as Json);
const ajv = new Ajv({ strict: false, validateFormats: false, allErrors: true });
ajv.addSchema({ ...doc, $id: "openapi" });

const pointer = (s: string) => s.replace(/~/g, "~0").replace(/\//g, "~1");

function responseValidator(method: string, path: string): ValidateFunction {
  const ref = `openapi#/paths/${pointer(path)}/${method}/responses/200/content/${pointer("application/json")}/schema`;
  const validate = ajv.compile({ $ref: ref });
  // A list endpoint must actually carry its list.
  return Object.assign((data: unknown) => validate(data) && (!("items" in listProbe(method, path)) || Array.isArray((data as Json).items)), {
    get errors() {
      return validate.errors;
    },
  }) as unknown as ValidateFunction;
}

function listProbe(method: string, path: string): Json {
  const paths = doc.paths as Record<string, Record<string, Json>>;
  const schema = ((((paths[path][method].responses as Json)["200"] as Json).content as Json)["application/json"] as Json)
    .schema as Json;
  return (schema.properties as Json) ?? {};
}

const schemaValidator = (name: string): ValidateFunction => ajv.compile({ $ref: `openapi#/components/schemas/${name}` });

let mock: MockInstance;
let clock: number;
let calls: { method: string; path: string; status: number; body: unknown }[];

function expectValid(validate: ValidateFunction, data: unknown): void {
  const ok = validate(data);
  expect(ok ? null : JSON.stringify(validate.errors, null, 2)).toBeNull();
}

/** The body of the most recent call, validated against the contract path it maps to. */
function expectLastCall(method: string, contractPath: string): void {
  const call = calls[calls.length - 1];
  expect(call.method).toBe(method.toUpperCase());
  expect(call.status).toBe(200);
  expectValid(responseValidator(method, contractPath), call.body);
}

beforeEach(() => {
  clock = Date.parse("2026-11-29T20:30:00+08:00");
  mock = createMock({ now: () => clock, seed: 11, sync: true });
  calls = [];
  setTransport({
    ...mock.transport,
    async fetch(path, init) {
      const res = await mock.transport.fetch(path, init);
      calls.push({ method: init.method ?? "GET", path, status: res.status, body: await res.clone().json() });
      return res;
    },
  });
  localStorage.clear();
  return () => resetTransport();
});

describe("mock REST responses match openapi.yaml", () => {
  it("public market data", async () => {
    await api.symbols();
    expectLastCall("get", "/api/v1/symbols");
    await api.symbol("100001");
    expectLastCall("get", "/api/v1/symbols/{code}");
    await api.tickers();
    expectLastCall("get", "/api/v1/tickers");
    await api.depth("100001", 10);
    expectLastCall("get", "/api/v1/symbols/{code}/depth");
    await api.trades("100001");
    expectLastCall("get", "/api/v1/symbols/{code}/trades");
    for (const interval of ["1m", "5m", "15m", "1h", "1d"] as const) {
      const bars = await api.klines("100001", interval, { limit: 50 });
      expectLastCall("get", "/api/v1/symbols/{code}/klines");
      expect(bars.length).toBeGreaterThan(0);
      expect(bars.every((b) => b.interval === interval)).toBe(true);
    }
    await api.referencePrices("100001");
    expectLastCall("get", "/api/v1/symbols/{code}/reference-prices");
    await api.halts("100001");
    expectLastCall("get", "/api/v1/symbols/{code}/halts");
    const alerts = await api.alerts("100001");
    expectLastCall("get", "/api/v1/symbols/{code}/alerts");
    expect(alerts.disclaimer).toContain("不构成交易建议");
  });

  it("auth, trading and account", async () => {
    const reg = await api.register("contract");
    expectLastCall("post", "/api/v1/auth/register");
    setToken(reg.token);

    const filled = await api.placeOrder({ cl_ord_id: "c-1", symbol: "100001", side: "buy", type: "market", qty: 30 });
    expectLastCall("post", "/api/v1/orders");
    expect(filled.status).toBe("filled");
    const resting = await api.placeOrder({ cl_ord_id: "c-2", symbol: "100001", side: "sell", type: "limit", price: "104.00", qty: 10 });
    expectLastCall("post", "/api/v1/orders");
    const rejected = await api.placeOrder({ cl_ord_id: "c-3", symbol: "100001", side: "buy", type: "limit", price: "200.00", qty: 1 });
    expectLastCall("post", "/api/v1/orders");
    expect(rejected).toMatchObject({ status: "rejected", reject_code: "price_out_of_band" });

    await api.previewOrder({ cl_ord_id: "c-4", symbol: "100001", side: "buy", type: "limit", price: "103.00", qty: 60 });
    expectLastCall("post", "/api/v1/orders/preview");
    await api.previewOrder({ cl_ord_id: "c-5", symbol: "100001", side: "buy", type: "limit", price: "200.00", qty: 60 });
    expectLastCall("post", "/api/v1/orders/preview");

    expect(await api.orders({ symbol: "100001" })).toHaveLength(3);
    expectLastCall("get", "/api/v1/orders");
    expect((await api.orders({ open: true })).map((o) => o.id)).toEqual([resting.id]);
    await api.order(resting.id);
    expectLastCall("get", "/api/v1/orders/{id}");
    await api.cancelOrder(resting.id);
    expectLastCall("delete", "/api/v1/orders/{id}");
    expect((await api.fills({ symbol: "100001" })).length).toBeGreaterThan(0);
    expectLastCall("get", "/api/v1/fills");

    await api.account();
    expectLastCall("get", "/api/v1/account");
    expect(await api.positions()).toHaveLength(1);
    expectLastCall("get", "/api/v1/positions");
    expect((await api.ledger()).length).toBeGreaterThan(3);
    expectLastCall("get", "/api/v1/account/ledger");
    expect(await api.equityCurve()).toHaveLength(1);
    expectLastCall("get", "/api/v1/account/equity-curve");

    setToken(null);
    await api.login("contract");
    expectLastCall("post", "/api/v1/auth/login");
  });

  it("answers errors with the contract's error envelope", async () => {
    await expect(api.account()).rejects.toMatchObject({ status: 401, code: "unauthorized" });
    await expect(api.symbol("999999")).rejects.toMatchObject({ status: 404 });
    await expect(api.login("nobody")).rejects.toMatchObject({ status: 404 });
    await expect(api.liquidity("100001")).rejects.toMatchObject({ status: 404, code: "not_found" });
    for (const call of calls) {
      expect(call.body).toEqual({ error: { code: expect.any(String), message: expect.any(String) } });
    }
  });

  it("serves the settlement disclosure of data-api.yaml through the gateway path", async () => {
    const list = await api.settlements("100001");
    expect(list).toHaveLength(1);
    expect(list[0].games).toBeUndefined();
    const detail = await api.settlement(list[0].match_id, "100001");
    expect(detail.games).toHaveLength(3);
    expect(detail).toMatchObject({ dps: 0.145, g: 0.051, b_after: 105.1 });
  });
});

describe("mock WebSocket messages match ws.md", () => {
  const dataSchema: Record<string, string> = {
    ticker: "Ticker",
    depth: "DepthSnapshot",
    trade: "Trade",
    kline: "Kline",
    state: "SymbolState",
    orders: "Order",
    fills: "Fill",
  };
  const tick = () => new Promise((r) => setTimeout(r, 0));

  it("sends snapshots, updates and private pushes in the documented envelope", async () => {
    const reg = await api.register("socket");
    setToken(reg.token);
    const ws = new MarketSocket();
    const got: WsEnvelope[] = [];
    const channels = ["ticker:100001", "depth:100001", "trade:100001", "state:100001", "kline:100001:1m", "orders", "fills"];
    for (const ch of channels) ws.subscribe(ch, (env) => got.push(env));
    ws.setToken(reg.token);
    await tick();

    const snapshots = got.filter((e) => e.type === "snapshot").map((e) => e.ch);
    expect(snapshots.sort()).toEqual(["depth:100001", "state:100001", "ticker:100001", "trade:100001"]);
    const tradeSnapshot = got.find((e) => e.ch === "trade:100001")!.data as { ts: number }[];
    expect(tradeSnapshot).toHaveLength(12);
    expect(tradeSnapshot[0].ts).toBeLessThan(tradeSnapshot[11].ts);
    expect((got.find((e) => e.ch === "depth:100001")!.data as { asks: unknown[] }).asks).toHaveLength(10);

    got.length = 0;
    await api.placeOrder({ cl_ord_id: "w-1", symbol: "100001", side: "buy", type: "market", qty: 30 });
    mock.control.halt(60_000);
    await tick();

    const seen = new Set(got.map((e) => e.ch));
    expect([...seen].sort()).toEqual([...channels].sort());
    expect(got.every((e) => e.type === "update")).toBe(true);
    for (const env of got) {
      expect(Object.keys(env).sort()).toEqual(["ch", "data", "seq", "ts", "type"]);
      expectValid(schemaValidator(dataSchema[env.ch.split(":")[0]]), env.data);
    }
    expect(got.filter((e) => e.ch === "fills")).toHaveLength(2);
    expect(got.filter((e) => e.ch === "state:100001").pop()!.data).toMatchObject({ phase: "halted" });
    ws.close();
  });
});
