// REST surface of the mock: the paths, parameters and bodies of
// contracts/openapi.yaml (and the /api/v1/data proxy of contracts/data-api.yaml),
// answered by MockExchange. Anything the pages do not use yet answers 404.

import type { Interval } from "../api/types";
import { HttpError, type MockExchange } from "./exchange";
import { ALERT_DISCLAIMER, fixtures } from "./fixtures";

export interface MockResponse {
  status: number;
  body: unknown;
}

type Handler = (ctx: {
  params: string[];
  query: URLSearchParams;
  body: unknown;
  account: () => string;
}) => unknown;

const INTERVALS: Interval[] = ["1m", "5m", "15m", "1h", "1d"];

function intParam(query: URLSearchParams, name: string, fallback: number, max: number): number {
  const raw = query.get(name);
  if (raw === null) return fallback;
  const n = Number(raw);
  if (!Number.isInteger(n) || n < 1) throw new HttpError(400, "bad_request", `${name} 必须是正整数`);
  return Math.min(n, max);
}

function optionalInt(query: URLSearchParams, name: string): number | undefined {
  const raw = query.get(name);
  if (raw === null) return undefined;
  const n = Number(raw);
  if (!Number.isFinite(n)) throw new HttpError(400, "bad_request", `${name} 必须是毫秒时间戳`);
  return n;
}

export function createMockServer(ex: MockExchange) {
  const known = (code: string): void => {
    if (code !== ex.symbol) throw new HttpError(404, "unknown_symbol", `标的 ${code} 不存在`);
  };
  const limit = (q: URLSearchParams) => intParam(q, "limit", 50, 500);

  const routes: [string, RegExp, Handler][] = [
    ["POST", /^\/api\/v1\/auth\/register$/, ({ body }) => ex.register((body as { nickname?: unknown } | null)?.nickname)],
    ["POST", /^\/api\/v1\/auth\/login$/, ({ body }) => ex.login((body as { nickname?: unknown } | null)?.nickname)],

    ["GET", /^\/api\/v1\/symbols$/, () => ({ items: [ex.symbolView()] })],
    ["GET", /^\/api\/v1\/tickers$/, () => ({ items: [ex.ticker()] })],
    [
      "GET",
      /^\/api\/v1\/symbols\/(\d{6})$/,
      ({ params }) => {
        known(params[0]);
        return ex.symbolView();
      },
    ],
    [
      "GET",
      /^\/api\/v1\/symbols\/(\d{6})\/halts$/,
      ({ params }) => {
        known(params[0]);
        return { items: [] };
      },
    ],
    [
      "GET",
      /^\/api\/v1\/symbols\/(\d{6})\/reference-prices$/,
      ({ params }) => {
        known(params[0]);
        return { items: ex.referencePrices() };
      },
    ],
    [
      "GET",
      /^\/api\/v1\/symbols\/(\d{6})\/depth$/,
      ({ params, query }) => {
        known(params[0]);
        const levels = query.get("levels") ?? "5";
        if (levels !== "5" && levels !== "10") throw new HttpError(400, "bad_request", "levels 只能是 5 或 10");
        return ex.depth(Number(levels));
      },
    ],
    [
      "GET",
      /^\/api\/v1\/symbols\/(\d{6})\/trades$/,
      ({ params, query }) => {
        known(params[0]);
        return { items: ex.recentTrades(limit(query)) };
      },
    ],
    [
      "GET",
      /^\/api\/v1\/symbols\/(\d{6})\/klines$/,
      ({ params, query }) => {
        known(params[0]);
        const interval = query.get("interval") as Interval | null;
        if (!interval || !INTERVALS.includes(interval)) {
          throw new HttpError(400, "bad_request", `interval 必须是 ${INTERVALS.join("/")} 之一`);
        }
        const items = ex.klines(interval, optionalInt(query, "from"), optionalInt(query, "to"), intParam(query, "limit", 500, 2000));
        return { items };
      },
    ],
    ["POST", /^\/api\/v1\/alerts\/([^/]+)\/report$/, () => ({})],
    [
      "GET",
      /^\/api\/v1\/symbols\/(\d{6})\/alerts$/,
      ({ params }) => {
        known(params[0]);
        const published = ex.referencePrices()[0].published_at;
        return { items: [{ ...fixtures.alert, trigger_at: published }], disclaimer: ALERT_DISCLAIMER };
      },
    ],

    ["POST", /^\/api\/v1\/orders$/, ({ body, account }) => ex.placeOrder(account(), body)],
    ["POST", /^\/api\/v1\/orders\/preview$/, ({ body, account }) => ex.previewOrder(account(), body)],
    [
      "GET",
      /^\/api\/v1\/orders$/,
      ({ query, account }) => ({
        items: ex.listOrders(account(), {
          symbol: query.get("symbol") ?? undefined,
          open: query.get("open") === "true",
          limit: limit(query),
        }),
      }),
    ],
    ["GET", /^\/api\/v1\/orders\/([^/]+)$/, ({ params, account }) => ex.order(account(), params[0])],
    ["DELETE", /^\/api\/v1\/orders\/([^/]+)$/, ({ params, account }) => ex.cancelOrder(account(), params[0])],
    [
      "GET",
      /^\/api\/v1\/fills$/,
      ({ query, account }) => ({
        items: ex.listFills(account(), { symbol: query.get("symbol") ?? undefined, limit: limit(query) }),
      }),
    ],

    ["GET", /^\/api\/v1\/account$/, ({ account }) => ex.accountView(account())],
    ["GET", /^\/api\/v1\/positions$/, ({ account }) => ({ items: ex.positionViews(account()) })],
    ["GET", /^\/api\/v1\/account\/ledger$/, ({ query, account }) => ({ items: ex.ledgerEntries(account(), limit(query)) })],
    ["GET", /^\/api\/v1\/account\/equity-curve$/, ({ account }) => ({ items: ex.equityCurve(account()) })],

    // Settlement service behind the gateway proxy. The list omits the per-game detail (data-api.yaml).
    [
      "GET",
      /^\/api\/v1\/data\/settlements$/,
      ({ query }) => {
        if (query.get("player_code") !== ex.symbol) return { items: [] };
        const { games: _games, ...summary } = fixtures.settlement;
        return { items: [summary] };
      },
    ],
    [
      "GET",
      /^\/api\/v1\/data\/settlements\/([^/]+)\/(\d{6})$/,
      ({ params }) => {
        const record = fixtures.settlement;
        if (decodeURIComponent(params[0]) !== record.match_id || params[1] !== record.player_code) {
          throw new HttpError(404, "not_found", "没有这条结算记录");
        }
        return record;
      },
    ],
    ["GET", /^\/api\/v1\/data\/value-history\/(\d{6})$/, () => ({ items: [] })],
  ];

  return function handle(method: string, url: string, token: string | null, bodyText?: string | null): MockResponse {
    const [path, search = ""] = url.split("?");
    const query = new URLSearchParams(search);
    try {
      for (const [m, re, handler] of routes) {
        if (m !== method) continue;
        const match = re.exec(path);
        if (!match) continue;
        let body: unknown = undefined;
        if (bodyText) {
          try {
            body = JSON.parse(bodyText);
          } catch {
            throw new HttpError(400, "bad_request", "请求体不是合法的 JSON");
          }
        }
        const account = () => {
          const id = ex.authenticate(token);
          if (!id) throw new HttpError(401, "unauthorized", "登录已失效，请重新登录");
          return id;
        };
        return { status: 200, body: handler({ params: match.slice(1), query, body, account }) };
      }
      throw new HttpError(404, "not_found", `mock 未实现 ${method} ${path}`);
    } catch (err) {
      if (err instanceof HttpError) return { status: err.status, body: { error: { code: err.code, message: err.message } } };
      throw err;
    }
  };
}

export type MockHandle = ReturnType<typeof createMockServer>;
