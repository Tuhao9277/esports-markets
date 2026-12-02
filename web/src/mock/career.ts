// Simulated daily path for BIN from his debut to 2026-11-29.
//
// Debut and every event below are taken from the Leaguepedia extract in
// data/bin (CC BY-SA 3.0): debut 2019-02-25, titles only where he played and
// his team won the final, drops only from a lost final or a series whose KDA
// collapsed. Nothing here is a news article. Drops are marked
// 无独立新闻源. There is no FMVP flag in that extract, so a world title is
// the only S-level move.
//
// Magnitudes are this mock's illustration, not config/event_tiers.json
// (that file maps tournaments to settlement tiers). They are spread over
// several trading days so no single day jumps the whole amount.

import { fromCents } from "../lib/money";
import { gaussian, mulberry32 } from "./rng";

export const DEBUT = "2019-02-25";
export const CAREER_END = "2026-11-29";
const DAY = 86_400_000;

export interface CareerEvent {
  /** Shanghai trading day the move starts. */
  date: string;
  /** S worlds title, A league or international title, B cup or deep run, down a loss. */
  tier: "S" | "A" | "B" | "down";
  /** Total close-to-close move, spread evenly in log space across `span` days. */
  magnitude: number;
  span: number;
  /** Short chart label. Empty means the move is in the price but not marked. */
  marker: string;
  /** Leaguepedia match id, or a series id plus the stat that triggered a drop. */
  evidence: string;
}

// S +22% / 4 days. A +10% to +14% / 2–3 days. B +5% to +8% / 1–2 days.
// Drops −8% to −12% / 2–3 days.
export const CAREER_EVENTS: CareerEvent[] = [
  {
    date: "2020-10-25",
    tier: "B",
    magnitude: 0.08,
    span: 2,
    marker: "进决赛",
    evidence: "2020 Season World Championship/Main Event_Semifinals_2",
  },
  {
    date: "2020-10-31",
    tier: "down",
    magnitude: -0.12,
    span: 2,
    marker: "决赛失利",
    evidence: "2020 Season World Championship/Main Event_Finals_1",
  },
  {
    date: "2022-03-13",
    tier: "down",
    magnitude: -0.1,
    span: 2,
    marker: "低 KDA",
    evidence: "LPL/2022 Season/Spring Season_Week 8_15 KDA 0.20",
  },
  {
    date: "2022-04-23",
    tier: "A",
    magnitude: 0.12,
    span: 3,
    marker: "春季冠军",
    evidence: "LPL/2022 Season/Spring Playoffs_Finals_1",
  },
  {
    date: "2022-05-29",
    tier: "A",
    magnitude: 0.14,
    span: 3,
    marker: "MSI 冠军",
    evidence: "2022 Mid-Season Invitational_Finals_1",
  },
  {
    date: "2022-08-17",
    tier: "down",
    magnitude: -0.08,
    span: 2,
    marker: "季后赛出局",
    evidence: "LPL/2022 Season/Summer Playoffs_Round 1_2",
  },
  {
    date: "2022-12-27",
    tier: "B",
    magnitude: 0.05,
    span: 1,
    marker: "",
    evidence: "Demacia Cup 2022_Finals_1",
  },
  {
    date: "2023-05-21",
    tier: "down",
    magnitude: -0.1,
    span: 2,
    marker: "决赛失利",
    evidence: "2023 Mid-Season Invitational_Finals_1",
  },
  {
    date: "2023-11-11",
    tier: "down",
    magnitude: -0.1,
    span: 2,
    marker: "四强出局",
    evidence: "2023 Season World Championship/Main Event_Semifinals_1",
  },
  {
    date: "2024-01-06",
    tier: "B",
    magnitude: 0.05,
    span: 1,
    marker: "",
    evidence: "Demacia Cup 2023_Finals_1",
  },
  {
    date: "2024-04-20",
    tier: "A",
    magnitude: 0.12,
    span: 3,
    marker: "春季冠军",
    evidence: "LPL/2024 Season/Spring Playoffs_Finals_1",
  },
  {
    date: "2024-05-19",
    tier: "down",
    magnitude: -0.08,
    span: 2,
    marker: "决赛失利",
    evidence: "2024 Mid-Season Invitational_Finals_1",
  },
  {
    date: "2024-08-30",
    tier: "A",
    magnitude: 0.12,
    span: 3,
    marker: "夏季冠军",
    evidence: "LPL/2024 Season/Summer Playoffs_Finals_1",
  },
  {
    date: "2024-10-26",
    tier: "B",
    magnitude: 0.06,
    span: 2,
    marker: "进决赛",
    evidence: "2024 Season World Championship/Main Event_Semifinals_1",
  },
  {
    date: "2024-11-02",
    tier: "down",
    magnitude: -0.12,
    span: 3,
    marker: "决赛失利",
    evidence: "2024 Season World Championship/Main Event_Finals_1",
  },
  {
    date: "2025-09-21",
    tier: "A",
    magnitude: 0.12,
    span: 3,
    marker: "联赛冠军",
    evidence: "LPL/2025 Season/Grand Finals_Finals_1",
  },
  {
    date: "2025-10-25",
    tier: "down",
    magnitude: -0.08,
    span: 2,
    marker: "世界赛止步",
    evidence: "2025 Season World Championship/Main Event_Round 5_2",
  },
  {
    date: "2026-03-08",
    tier: "A",
    magnitude: 0.1,
    span: 2,
    marker: "赛段冠军",
    evidence: "LPL/2026 Season/Split 1 Playoffs_Finals_1",
  },
  {
    date: "2026-03-22",
    tier: "A",
    magnitude: 0.12,
    span: 3,
    marker: "First Stand",
    evidence: "2026 First Stand_Finals_1",
  },
  {
    date: "2026-04-23",
    tier: "down",
    magnitude: -0.08,
    span: 2,
    marker: "低 KDA",
    evidence: "LPL/2026 Season/Split 2_Week 4_4 KDA 0.46",
  },
  {
    date: "2026-06-14",
    tier: "A",
    magnitude: 0.1,
    span: 2,
    marker: "赛段冠军",
    evidence: "LPL/2026 Season/Split 2 Playoffs_Finals_1",
  },
  {
    date: "2026-11-14",
    tier: "S",
    magnitude: 0.22,
    span: 4,
    marker: "总决赛冠军",
    evidence: "2026 Season World Championship/Main Event_Finals_1",
  },
];

export interface CareerBar {
  time: number;
  open: number;
  high: number;
  low: number;
  close: number;
}

export const dayMs = (iso: string): number => Date.parse(`${iso}T00:00:00+08:00`);

/** One bar per Shanghai day from the debut through `endMs` (capped at 2026-11-29). Prices are integer cents. */
export function careerBars(endMs: number): CareerBar[] {
  const start = dayMs(DEBUT);
  const end = Math.min(dayMs(CAREER_END), endMs);
  if (end < start) return [];
  const shocks = new Map<number, number>();
  const anchorOn = new Map<number, true>();
  for (const event of CAREER_EVENTS) {
    const begin = dayMs(event.date);
    const step = (1 + event.magnitude) ** (1 / event.span) - 1;
    for (let i = 0; i < event.span; i++) shocks.set(begin + i * DAY, (shocks.get(begin + i * DAY) ?? 0) + step);
    anchorOn.set(begin + (event.span - 1) * DAY, true);
  }

  const rng = mulberry32(20190225);
  const bars: CareerBar[] = [];
  let price = 100;
  let anchor = 100;
  for (let time = start; time <= end; time += DAY) {
    // Continuous open (= prior close): no overnight gap opens. Shape lives in the body/wicks.
    let open = price;
    const shock = shocks.get(time) ?? 0;
    if (time !== start) {
      // Quieter drift on non-event days; event days still take the full shock path.
      const noise = gaussian(rng) * (shock === 0 ? 0.0022 : 0.0035);
      const pull = (0.02 * (anchor - price)) / price;
      price *= 1 + noise + pull + shock;
      if (price < 20) price = 20;
    }
    if (anchorOn.has(time)) anchor = price;

    // Uneventful days: lean into dojis / small bodies so quiet stretches look natural.
    const quiet = shock === 0 && Math.abs(price - open) / Math.max(open, 1e-9) < 0.006;
    if (quiet && rng() < 0.48) {
      open = price * (1 + (rng() - 0.5) * 0.0016);
    }

    const bodyHi = Math.max(open, price);
    const bodyLo = Math.min(open, price);
    const wickScale = shock === 0 ? 0.0022 : 0.0035;
    let high = bodyHi * (1 + Math.abs(gaussian(rng)) * wickScale);
    let low = bodyLo * (1 - Math.abs(gaussian(rng)) * wickScale);
    // Cap exaggerated high–low extremes; never shrink below the body.
    const maxRange = Math.max(Math.abs(price - open) * 1.8, open * (shock === 0 ? 0.012 : 0.04));
    if (high - low > maxRange) {
      const mid = (high + low) / 2;
      high = Math.max(bodyHi, mid + maxRange / 2);
      low = Math.min(bodyLo, mid - maxRange / 2);
    }
    bars.push({
      time,
      open: toCents(open),
      high: toCents(high),
      low: toCents(Math.max(low, 0.01)),
      close: toCents(price),
    });
  }
  return bars;
}

function toCents(yuan: number): number {
  return Math.round(yuan * 100);
}

export function careerMarkers(): { time: string; text: string; up: boolean }[] {
  return CAREER_EVENTS.filter((event) => event.marker).map((event) => ({
    time: event.date,
    text: event.marker,
    up: event.magnitude > 0,
  }));
}

/** Closes keyed by trading day, for tests and the chart note. */
export function careerClose(bars: CareerBar[], iso: string): string {
  const bar = bars.find((item) => item.time === dayMs(iso));
  if (!bar) throw new Error(`no career bar on ${iso}`);
  return fromCents(bar.close);
}
