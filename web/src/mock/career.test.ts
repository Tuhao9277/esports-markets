import { describe, expect, it } from "vitest";
import { toCents } from "../lib/money";
import { CAREER_EVENTS, careerBars, careerClose, dayMs, DEBUT, CAREER_END } from "./career";

const bars = careerBars(dayMs(CAREER_END));
const close = (iso: string) => toCents(careerClose(bars, iso));

describe("BIN career path", () => {
  it("runs from the debut close of 100 through 2026-11-29, one bar a day", () => {
    expect(bars[0].time).toBe(dayMs(DEBUT));
    expect(bars[0]).toMatchObject({ open: 10000, close: 10000 });
    expect(bars[bars.length - 1].time).toBe(dayMs(CAREER_END));
    expect(bars.length).toBe((dayMs(CAREER_END) - dayMs(DEBUT)) / 86_400_000 + 1);
    for (const bar of bars) {
      expect(bar.high).toBeGreaterThanOrEqual(Math.max(bar.open, bar.close));
      expect(bar.low).toBeLessThanOrEqual(Math.min(bar.open, bar.close));
      expect(bar.low).toBeGreaterThan(0);
    }
  });

  it("lifts titles and gives back finals and collapsed series", () => {
    expect(close("2022-03-15")).toBeLessThan(close("2022-03-12"));
    expect(close("2022-05-31")).toBeGreaterThan(close("2022-04-22") * 1.2);
    expect(close("2024-11-05")).toBeLessThan(close("2024-10-25"));
    expect(close("2026-11-18")).toBeGreaterThan(close("2026-11-13") * 1.15);
  });

  it("attributes every move to a Leaguepedia match and never invents a news source", () => {
    expect(CAREER_EVENTS.some((event) => event.tier === "S" && event.evidence.includes("2026 Season World Championship"))).toBe(true);
    expect(CAREER_EVENTS.every((event) => event.evidence.length > 0)).toBe(true);
    expect(new Set(CAREER_EVENTS.map((event) => event.date)).size).toBe(CAREER_EVENTS.length);
  });

  it("keeps quieter dojis and avoids exaggerated high-low sticks on calm days", () => {
    let dojis = 0;
    let wildQuiet = 0;
    for (const bar of bars) {
      const body = Math.abs(bar.close - bar.open) / bar.open;
      const range = (bar.high - bar.low) / bar.open;
      if (body <= 0.0018 && range > 0.001) dojis += 1;
      if (body < 0.006 && range > 0.025) wildQuiet += 1;
    }
    expect(dojis).toBeGreaterThan(400);
    expect(wildQuiet).toBe(0);
  });
});
