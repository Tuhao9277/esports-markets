import { getTransport } from "./transport";
import type {
  Account,
  AccountView,
  Alert,
  ApiError,
  DepthSnapshot,
  EquityPoint,
  Fill,
  HaltEvent,
  Interval,
  Kline,
  LedgerEntry,
  LiquidityView,
  NewOrderRequest,
  Order,
  OrderPreview,
  PositionView,
  ReferencePrice,
  SettlementRecord,
  SymbolView,
  Ticker,
  Trade,
  ValueDay,
} from "./types";

const TOKEN_KEY = "esm_token";

export const getToken = (): string | null => localStorage.getItem(TOKEN_KEY);
export const setToken = (token: string | null): void => {
  if (token) localStorage.setItem(TOKEN_KEY, token);
  else localStorage.removeItem(TOKEN_KEY);
};

export class ApiFailure extends Error {
  constructor(
    public status: number,
    public code: string,
    message: string,
  ) {
    super(message);
  }
}

let onUnauthorized: (() => void) | null = null;
/** Called when an authenticated request comes back 401, i.e. the stored token is no longer valid. */
export const setUnauthorizedHandler = (fn: (() => void) | null): void => {
  onUnauthorized = fn;
};

async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = {};
  const token = getToken();
  if (token) headers.Authorization = `Bearer ${token}`;
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const res = await getTransport().fetch(path, {
    method,
    headers,
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (!res.ok) {
    let code = "http_error";
    let message = res.statusText;
    try {
      const parsed = (await res.json()) as ApiError;
      code = parsed.error.code;
      message = parsed.error.message;
    } catch {
      // Non-JSON error body: keep the status text.
    }
    if (res.status === 401 && token) onUnauthorized?.();
    throw new ApiFailure(res.status, code, message);
  }
  return (await res.json()) as T;
}

const list = <T>(path: string) => request<{ items: T[] }>("GET", path).then((r) => r.items ?? []);

function query(params: Record<string, string | number | boolean | undefined>): string {
  const parts = Object.entries(params)
    .filter(([, v]) => v !== undefined)
    .map(([k, v]) => `${k}=${encodeURIComponent(String(v))}`);
  return parts.length ? `?${parts.join("&")}` : "";
}

export interface AuthResult {
  token: string;
  account: Account;
}

export const api = {
  register: (nickname: string) => request<AuthResult>("POST", "/api/v1/auth/register", { nickname }),
  login: (nickname: string) => request<AuthResult>("POST", "/api/v1/auth/login", { nickname }),

  symbols: () => list<SymbolView>("/api/v1/symbols"),
  symbol: (code: string) => request<SymbolView>("GET", `/api/v1/symbols/${code}`),
  halts: (code: string, limit = 50) => list<HaltEvent>(`/api/v1/symbols/${code}/halts${query({ limit })}`),
  referencePrices: (code: string, limit = 50) =>
    list<ReferencePrice>(`/api/v1/symbols/${code}/reference-prices${query({ limit })}`),
  depth: (code: string, levels: 5 | 10 = 5) =>
    request<DepthSnapshot>("GET", `/api/v1/symbols/${code}/depth${query({ levels })}`),
  trades: (code: string, limit = 50) => list<Trade>(`/api/v1/symbols/${code}/trades${query({ limit })}`),
  klines: (code: string, interval: Interval, opts: { limit?: number; from?: number; to?: number } = {}) =>
    list<Kline>(`/api/v1/symbols/${code}/klines${query({ interval, limit: opts.limit ?? 500, from: opts.from, to: opts.to })}`),
  tickers: () => list<Ticker>("/api/v1/tickers"),
  alerts: (code: string, limit = 50) =>
    request<{ items: Alert[]; disclaimer?: string }>("GET", `/api/v1/symbols/${code}/alerts${query({ limit })}`),
  reportAlert: (id: string, reason: string) => request<Record<string, never>>("POST", `/api/v1/alerts/${id}/report`, { reason }),
  liquidity: (code: string) => request<LiquidityView>("GET", `/api/v1/symbols/${code}/liquidity`),

  placeOrder: (req: NewOrderRequest) => request<Order>("POST", "/api/v1/orders", req),
  previewOrder: (req: NewOrderRequest) => request<OrderPreview>("POST", "/api/v1/orders/preview", req),
  cancelOrder: (id: string) => request<Order>("DELETE", `/api/v1/orders/${id}`),
  order: (id: string) => request<Order>("GET", `/api/v1/orders/${id}`),
  orders: (opts: { symbol?: string; open?: boolean; limit?: number } = {}) =>
    list<Order>(`/api/v1/orders${query({ symbol: opts.symbol, open: opts.open, limit: opts.limit })}`),
  fills: (opts: { symbol?: string; limit?: number } = {}) =>
    list<Fill>(`/api/v1/fills${query({ symbol: opts.symbol, limit: opts.limit })}`),

  account: () => request<AccountView>("GET", "/api/v1/account"),
  positions: () => list<PositionView>("/api/v1/positions"),
  ledger: (limit = 100) => list<LedgerEntry>(`/api/v1/account/ledger${query({ limit })}`),
  equityCurve: () => list<EquityPoint>("/api/v1/account/equity-curve"),

  settlements: (code: string, limit = 50) =>
    list<SettlementRecord>(`/api/v1/data/settlements${query({ player_code: code, limit })}`),
  settlement: (matchId: string, code: string) =>
    request<SettlementRecord>("GET", `/api/v1/data/settlements/${encodeURIComponent(matchId)}/${code}`),
  valueHistory: (code: string) => list<ValueDay>(`/api/v1/data/value-history/${code}`),
};
