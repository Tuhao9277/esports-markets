// TypeScript side of contracts/openapi.yaml, contracts/data-api.yaml and
// contracts/ws.md. Keep in sync with exchange/pkg/types.
//
// Money is a decimal string with two decimals ("102.52"); use toNumber() only
// for display and charts, never for arithmetic that is sent back.

export type Money = string;
export type TS = number; // Unix milliseconds
export type Side = "buy" | "sell";
export type OrderType = "limit" | "market";
export type OrderStatus = "new" | "partially_filled" | "filled" | "canceled" | "rejected";
export type Phase = "closed" | "auction" | "continuous" | "break" | "halted";
export type SessionKind = "main" | "result";
export type AuctionKind = "" | "open" | "close" | "post_match" | "periodic" | "ipo";
export type HaltReason =
  | ""
  | "pre_match"
  | "in_match"
  | "post_match_resume"
  | "awaiting_settlement"
  | "data_delay"
  | "player_event"
  | "manual"
  | "system"
  | "delisting";
export type Tier = "worlds" | "msi" | "playoffs" | "regular" | "cup" | "secondary" | "showmatch";
export type Position = "top" | "jungle" | "mid" | "bot" | "support";
export type Interval = "1m" | "5m" | "15m" | "1h" | "1d";
export type RejectCode =
  | "unknown_symbol"
  | "not_trading"
  | "auction_limit_only"
  | "no_cancel_window"
  | "price_out_of_band"
  | "invalid_tick"
  | "invalid_qty"
  | "max_order_qty"
  | "position_cap"
  | "insufficient_funds"
  | "insufficient_position"
  | "rate_limit"
  | "self_trade"
  | "restricted_account"
  | "duplicate_cl_ord_id"
  | "no_liquidity";

export const toNumber = (m: Money): number => Number(m);

export interface Account {
  id: string;
  nickname: string;
  kind: "user" | "mm" | "reserve" | "issuer" | "system";
  status: "active" | "restricted" | "frozen";
  cash: Money;
  frozen: Money;
  created_at: TS;
}

export interface AccountView {
  account: Account;
  available: Money;
  market_value: Money;
  equity: Money;
  realized_pnl: Money;
}

export interface Stock {
  code: string;
  name: string;
  game: string;
  region: string;
  team: string;
  team_short: string;
  position: Position;
  status: "inquiry" | "new" | "normal" | "st" | "delisted";
  listed_on: string;
  total_supply: number;
  float_shares: number;
  mm_inventory: number;
  ipo_price: Money;
  tick_size: Money;
  max_order_qty: number;
  position_cap: number;
  limit_pct: number;
  grade: "" | "A" | "B" | "C";
}

export interface SymbolState {
  symbol: string;
  trading_day: string;
  session: SessionKind;
  phase: Phase;
  auction_kind?: AuctionKind;
  halt_reason?: HaltReason;
  halt_detail?: string;
  b: number;
  rp: Money;
  limit_up: Money;
  limit_down: Money;
  prev_close: Money;
  last: Money;
  phase_ends_at: TS;
  resume_at: TS;
  resume_countdown_sec?: number;
  match_id?: string;
  low_info: boolean;
  ts: TS;
}

export interface MarketRules {
  timezone: string;
  continuous_start: string;
  continuous_end: string;
  post_match_resume_minutes: number;
  price_limits_pct: Record<string, number>;
  price_limits_daily_reset: boolean;
}

export interface Ticker {
  symbol: string;
  last: Money;
  prev_close: Money;
  open: Money;
  high: Money;
  low: Money;
  volume: number;
  turnover: Money;
  trade_count: number;
  best_bid: Money;
  best_ask: Money;
  change_pct: number;
  turnover_rate: number;
  ts: TS;
}

export interface MatchPlayerStat {
  symbol: string;
  team?: string;
  won?: boolean;
  kills?: number;
  deaths?: number;
  assists?: number;
  kda?: number;
}

export interface Match {
  id: string;
  league: string;
  tier: Tier;
  format: "BO1" | "BO3" | "BO5";
  start_time: TS;
  end_time: TS;
  status: "scheduled" | "delayed" | "live" | "finished" | "canceled";
  team_a: string;
  team_b: string;
  winner?: string;
  symbols: string[];
  p_series_a: number;
  score?: string;
  players?: MatchPlayerStat[];
}

export interface SettlementSummary {
  match_id: string;
  version: number;
  opponent: string;
  score: string;
  p_series: number;
  dps: number;
  g: number;
  b_before: number;
  b_after: number;
}

export interface SymbolView {
  stock: Stock;
  state: SymbolState;
  ticker: Ticker;
  next_match?: Match;
  last_settlement?: SettlementSummary;
}

export interface Level {
  price: Money;
  qty: number;
  orders: number;
}

export interface DepthSnapshot {
  symbol: string;
  seq: number;
  ts: TS;
  bids: Level[];
  asks: Level[];
  indicative_price: Money;
  indicative_qty: number;
}

export interface Trade {
  id: string;
  symbol: string;
  price: Money;
  qty: number;
  taker_side: Side;
  kind: "continuous" | "auction";
  trading_day: string;
  session: SessionKind;
  ts: TS;
  buy_order_id: string;
  sell_order_id: string;
}

export interface Kline {
  symbol: string;
  interval: Interval;
  time: TS;
  open: Money;
  high: Money;
  low: Money;
  close: Money;
  volume: number;
  turnover: Money;
  simulated: boolean;
}

export interface NewOrderRequest {
  cl_ord_id: string;
  symbol: string;
  side: Side;
  type: OrderType;
  price?: Money;
  qty: number;
  auto_relist?: boolean;
}

export interface Order {
  id: string;
  cl_ord_id: string;
  account_id: string;
  symbol: string;
  side: Side;
  type: OrderType;
  price: Money;
  qty: number;
  filled: number;
  filled_amount: Money;
  fee: Money;
  status: OrderStatus;
  reject_code?: RejectCode;
  reject_detail?: string;
  cancel_reason?: "user" | "halt" | "session_end" | "risk" | "band_changed";
  auto_relist: boolean;
  trading_day: string;
  session: SessionKind;
  created_at: TS;
  updated_at: TS;
}

export interface OrderPreview {
  would_reject?: RejectCode;
  reject_detail?: string;
  est_fill_qty: number;
  est_avg_price: Money;
  est_slippage_pct: number;
  est_fee: Money;
  levels_consumed: number;
}

export interface Fill {
  trade_id: string;
  order_id: string;
  symbol: string;
  side: Side;
  price: Money;
  qty: number;
  fee: Money;
  liquidity: "maker" | "taker" | "auction";
  ts: TS;
}

export interface PositionView {
  symbol: string;
  name: string;
  qty: number;
  frozen: number;
  avg_cost: Money;
  last: Money;
  market_value: Money;
  unrealized_pnl: Money;
  realized_pnl: Money;
  concentration_pct: number;
}

export interface LedgerEntry {
  id: string;
  tx_id: string;
  account_id: string;
  /** "POINTS" or a symbol code. */
  asset: string;
  /** Signed; cents for POINTS, shares for stocks. */
  amount: number;
  balance_after: number;
  ref_type: "trade" | "fee" | "grant" | "rebate" | "reserve_transfer" | "listing" | "delisting";
  ref_id: string;
  ts: TS;
}

export interface EquityPoint {
  trading_day: string;
  equity: Money;
}

export interface HaltEvent {
  id: string;
  scope: "symbol" | "match" | "market";
  symbol?: string;
  match_id?: string;
  reason: HaltReason;
  detail?: string;
  start_at: TS;
  end_at: TS;
}

export interface ReferencePrice {
  symbol: string;
  trading_day: string;
  session: SessionKind;
  b: number;
  rp: Money;
  source: { kind: "settlement" | "daily_roll" | "listing" | "correction"; match_id?: string; version: number };
  params_version: string;
  published_at: TS;
  settlement?: SettlementSummary;
}

export interface AlertCause {
  id: string;
  kind: string;
  phrase: string;
  confidence: number;
  source_ref: string;
}

export interface Alert {
  id: string;
  symbol: string;
  kind: "surge" | "plunge" | "volume" | "limit_lock" | "limit_break" | "book_shift" | "resume" | "block_trade";
  trigger_at: TS;
  facts: Record<string, unknown>;
  causes: AlertCause[];
  narrative: string;
  narrative_source: "template" | "model" | "fallback";
  confidence: "high" | "medium" | "low";
}

export interface LiquidityView {
  symbol: string;
  trading_day: string;
  grade: string;
  lq: number;
  act: number;
  turnover_rate: number;
  depth_2pct: number;
  spread_pct: number;
  trade_count: number;
  holders: number;
  followers: number;
  heat_24h: number;
  low_liquidity_flag: boolean;
}

export interface Post {
  id: string;
  symbol: string;
  author: string;
  content: string;
  parent_id?: string;
  likes: number;
  liked_by_me: boolean;
  created_at: TS;
}

// --- data API (settlement service, proxied under /api/v1/data) --------------

export interface SettlementGame {
  game_id?: string;
  game_no: number;
  result: "win" | "loss";
  decider?: boolean;
  omega: number;
  R: number;
  champion?: string;
  duration_min?: number;
  stats: {
    kills: number;
    deaths: number;
    assists: number;
    kda: number;
    kp: number | null;
    dpm: number | null;
    gpm: number | null;
    vspm: number | null;
    csd15: number | null;
  };
  z: Record<string, number | null>;
  distribution?: {
    source: "position_tier_90d" | "position_prev_season" | "all_positions";
    n: number;
    confidence: number;
    mean?: Record<string, number>;
    std?: Record<string, number>;
  };
  missing?: string[];
  T: number;
  mps: number;
}

export interface SettlementRecord {
  match_id: string;
  version: number;
  player_code: string;
  params_version: string;
  status: "PREHEAT" | "FINALIZING" | "VALIDATED" | "PUBLISHED" | "DELAYED";
  trading_day: string;
  rp_session?: SessionKind;
  league?: string;
  tournament?: string;
  tier: Tier;
  L?: number;
  format: "BO1" | "BO3" | "BO5";
  team?: string;
  opponent?: string;
  score?: string;
  start_time?: TS;
  end_time?: TS;
  expectation: {
    elo_team: number;
    elo_opp: number;
    lineup?: {
      position: Position;
      weight: number;
      self_player: string;
      self_rating: number;
      opp_player: string;
      opp_rating: number;
    }[];
    A?: number;
    beta_A?: number;
    rank_self?: number | null;
    rank_opp?: number | null;
    rank_term?: number;
    delta: number;
    p_game: number;
    p_series: number;
    icf: number;
    low_info?: boolean;
  };
  opp_strength?: { elo_opp: number; elo_league: number; O: number };
  games: SettlementGame[];
  S: number;
  dps_raw: number;
  n_eff: number;
  dps: number;
  g: number;
  mean_reversion?: number;
  b_before: number;
  b_after: number;
  p_close?: number | null;
  rp_next?: number | null;
  data_source?: { name: string; url?: string; license?: string; fetched_at?: string };
  validation?: { passed: boolean; checks: { name: string; ok: boolean; detail?: string }[] };
  published_at?: TS | null;
}

export interface ValueDay {
  code: string;
  trading_day: string;
  b_open: number;
  b_close: number;
  g?: number;
  mean_reversion?: number;
  rp_main: number;
  rp_result?: number | null;
  open: number;
  high: number;
  low: number;
  close: number;
  match_ids?: string[];
  simulated: true;
}

// --- WebSocket (contracts/ws.md) -------------------------------------------

export interface WsEnvelope<T = unknown> {
  ch: string;
  type: "snapshot" | "update";
  seq: number;
  ts: TS;
  data: T;
}

export type WsServerOp =
  | { op: "subscribed"; channels: string[] }
  | { op: "authed"; account_id: string }
  | { op: "pong"; ts: TS }
  | { op: "error"; code: string; message?: string };

export type WsClientOp =
  | { op: "subscribe"; channels: string[]; last_seq?: Record<string, number> }
  | { op: "unsubscribe"; channels: string[] }
  | { op: "auth"; token: string }
  | { op: "ping" };

export interface ApiError {
  error: { code: string; message: string };
}
