import { describe, expect, it } from "vitest";
import { fmtMoney, fmtPct, fmtPrice } from "./format";
import { feeCents, fromCents, parseCents, priceBand, toCents } from "./money";

describe("money", () => {
  it("parses decimal strings into integer cents without floats", () => {
    expect(parseCents("102.52")).toBe(10252);
    expect(parseCents("102.5")).toBe(10250);
    expect(parseCents("102")).toBe(10200);
    expect(parseCents("-0.07")).toBe(-7);
    expect(parseCents("0.29")).toBe(29);
    expect(parseCents("1.005")).toBeNull();
    expect(parseCents("abc")).toBeNull();
    expect(parseCents("")).toBeNull();
    expect(parseCents("1e3")).toBeNull();
  });

  it("round-trips through the wire format", () => {
    for (const m of ["0.00", "0.01", "102.52", "18468.00", "-12.30"]) expect(fromCents(toCents(m))).toBe(m);
    expect(() => toCents("12.345")).toThrow();
  });

  it("matches the Go fee and price band helpers", () => {
    // fixtures/order.json: 10 × 102.60 = 1026.00 → fee 0.51
    expect(feeCents(102600, 500, 1)).toBe(51);
    expect(feeCents(100, 500, 1)).toBe(1);
    // fixtures/symbol_view.json: RP 102.52 ±20% → [82.02, 123.02]
    expect(priceBand(10252, 20)).toEqual([8202, 12302]);
  });
});

describe("format", () => {
  it("groups thousands on the string", () => {
    expect(fmtMoney("18468.00")).toBe("18,468.00");
    expect(fmtMoney("-1234567.80")).toBe("-1,234,567.80");
    expect(fmtMoney("999.99")).toBe("999.99");
    expect(fmtMoney(undefined)).toBe("--");
  });

  it("shows a zero price as missing", () => {
    expect(fmtPrice("0.00")).toBe("--");
    expect(fmtPrice("102.60")).toBe("102.60");
  });

  it("signs percentages", () => {
    expect(fmtPct(0.08)).toBe("+0.08%");
    expect(fmtPct(-1.5)).toBe("-1.50%");
    expect(fmtPct(0)).toBe("0.00%");
  });
});
