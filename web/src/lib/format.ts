import type { Money, TS } from "../api/types";
import { fromCents, toCents } from "./money";

const TZ = "Asia/Shanghai";

const timeFmt = new Intl.DateTimeFormat("zh-CN", { timeZone: TZ, hour: "2-digit", minute: "2-digit", second: "2-digit", hour12: false });
const hmFmt = new Intl.DateTimeFormat("zh-CN", { timeZone: TZ, hour: "2-digit", minute: "2-digit", hour12: false });
const dateTimeFmt = new Intl.DateTimeFormat("zh-CN", {
  timeZone: TZ,
  month: "2-digit",
  day: "2-digit",
  hour: "2-digit",
  minute: "2-digit",
  second: "2-digit",
  hour12: false,
});
const intFmt = new Intl.NumberFormat("zh-CN");

export const fmtTime = (ts: TS): string => timeFmt.format(ts);
export const fmtHM = (ts: TS): string => hmFmt.format(ts);
export const fmtDateTime = (ts: TS): string => dateTimeFmt.format(ts).replace(/\//g, "-");
export const fmtInt = (n: number): string => intFmt.format(n);

/** "18468.00" → "18,468.00". Works on the string so no precision is lost. */
export function fmtMoney(m: Money | undefined | null): string {
  if (m === undefined || m === null || m === "") return "--";
  const neg = m.startsWith("-");
  const [intPart, frac] = (neg ? m.slice(1) : m).split(".");
  const grouped = intPart.replace(/\B(?=(\d{3})+(?!\d))/g, ",");
  return `${neg ? "-" : ""}${grouped}${frac !== undefined ? `.${frac}` : ""}`;
}

export const fmtCents = (cents: number): string => fmtMoney(fromCents(cents));

/** A price of "0.00" means "none yet" throughout the contract (no trade, empty side). */
export function fmtPrice(m: Money | undefined | null): string {
  if (!m || toCents(m) === 0) return "--";
  return m;
}

export function fmtSignedMoney(m: Money | undefined | null): string {
  if (!m) return "--";
  const c = toCents(m);
  return `${c > 0 ? "+" : ""}${fmtMoney(m)}`;
}

export function fmtPct(pct: number | undefined | null, digits = 2, signed = true): string {
  if (pct === undefined || pct === null || !Number.isFinite(pct)) return "--";
  return `${signed && pct > 0 ? "+" : ""}${pct.toFixed(digits)}%`;
}

export function fmtNum(n: number | undefined | null, digits = 3): string {
  if (n === undefined || n === null || !Number.isFinite(n)) return "--";
  return n.toFixed(digits);
}

export type Direction = "up" | "down" | "flat";

export function direction(n: number): Direction {
  return n > 0 ? "up" : n < 0 ? "down" : "flat";
}

/** Direction of a price against a base price (both Money); flat when either is missing. */
export function priceDirection(price: Money | undefined, base: Money | undefined): Direction {
  if (!price || !base) return "flat";
  const p = toCents(price);
  const b = toCents(base);
  if (p === 0 || b === 0) return "flat";
  return direction(p - b);
}

/** Shanghai wall-clock time shifted into a UTC epoch (seconds), which is what lightweight-charts renders. */
export function chartTime(ts: TS): number {
  return Math.floor(ts / 1000) + 8 * 3600;
}

export function fmtCountdown(ms: number): string {
  if (ms <= 0) return "00:00";
  const total = Math.floor(ms / 1000);
  const h = Math.floor(total / 3600);
  const m = Math.floor((total % 3600) / 60);
  const s = total % 60;
  const mm = String(m).padStart(2, "0");
  const ss = String(s).padStart(2, "0");
  return h > 0 ? `${h}:${mm}:${ss}` : `${mm}:${ss}`;
}
