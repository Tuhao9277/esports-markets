import type { Money } from "../api/types";

// Money on the wire is a decimal string with exactly two decimals. Anything
// that is sent back to the server goes through integer cents, never floats.

const MONEY_RE = /^-?\d+(\.\d{1,2})?$/;

/** Parses "102.52", "102.5" or "102" into integer cents; null if malformed or more than two decimals. */
export function parseCents(input: string): number | null {
  const s = input.trim();
  if (!MONEY_RE.test(s)) return null;
  const neg = s.startsWith("-");
  const [intPart, frac = ""] = (neg ? s.slice(1) : s).split(".");
  const cents = Number(intPart) * 100 + Number(frac.padEnd(2, "0"));
  if (!Number.isSafeInteger(cents)) return null;
  return neg ? -cents : cents;
}

export function toCents(m: Money): number {
  const c = parseCents(m);
  if (c === null) throw new Error(`malformed money value: ${JSON.stringify(m)}`);
  return c;
}

export function fromCents(cents: number): Money {
  const neg = cents < 0;
  const v = Math.abs(Math.round(cents));
  const s = `${Math.floor(v / 100)}.${String(v % 100).padStart(2, "0")}`;
  return neg ? `-${s}` : s;
}

/** amount × ppm / 1e6, rounded half up; mirrors exchange/pkg/types.MulPPM. */
export function mulPPM(amountCents: number, ppm: number): number {
  return Math.floor((amountCents * ppm + 500_000) / 1_000_000);
}

/** Fee for one side of a fill; mirrors exchange/pkg/types.Fee. */
export function feeCents(amountCents: number, ratePPM: number, minFeeCents: number): number {
  return Math.max(mulPPM(amountCents, ratePPM), minFeeCents);
}

/** [rp×(1−pct%), rp×(1+pct%)] rounded inward to the cent; mirrors exchange/pkg/types.PriceBand. */
export function priceBand(rpCents: number, pct: number): [number, number] {
  return [Math.floor((rpCents * (100 - pct) + 99) / 100), Math.floor((rpCents * (100 + pct)) / 100)];
}
