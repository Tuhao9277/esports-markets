"""Beautify model OHLC on top of an event-driven close path.

Keeps each day's `close` (settlement RP / event story). Softens gap opens
versus the previous close, caps wild high–low extremes, and adds quieter
bars plus occasional dojis on uneventful days so charts look less like
raw open→close sticks.

Deterministic: same inputs always yield the same OHLC.
"""

from __future__ import annotations

import math
from typing import Iterable, Mapping, MutableMapping, Sequence

from . import formulas as f

# Soften overnight gaps: keep only this fraction of (raw_open − prev_close).
GAP_KEEP = 0.22
# Absolute gap after softening, as a fraction of prev_close (event days may
# still open a little away from the prior close).
MAX_GAP_FRAC = 0.012
# Soft cap on (high−low)/close. Large event bodies are allowed up to the body
# itself plus a modest wick budget.
MAX_RANGE_FRAC = 0.055
WICK_BUDGET = 0.008
# Quiet-day doji: body at most this fraction of close.
DOJI_BODY_FRAC = 0.0018
QUIET_WICK_FRAC = 0.0045


def _day_seed(trading_day: str) -> int:
    """Stable 32-bit seed from YYYY-MM-DD (no Python hash randomization)."""
    n = 0
    for ch in trading_day:
        n = (n * 131 + ord(ch)) & 0xFFFFFFFF
    return n or 1


def _unit(seed: int, k: int = 0) -> float:
    """Deterministic (0, 1) float from seed and a small counter."""
    x = (seed ^ (k * 0x9E3779B9)) & 0xFFFFFFFF
    x = (x * 1664525 + 1013904223) & 0xFFFFFFFF
    return (x + 1) / 4294967297.0


def _gaussian(seed: int, k: int) -> float:
    u = max(_unit(seed, k), 1e-12)
    v = _unit(seed, k + 17)
    return math.sqrt(-2.0 * math.log(u)) * math.cos(2.0 * math.pi * v)


def beautify_bar(
    *,
    trading_day: str,
    prev_close: float | None,
    raw_open: float,
    close: float,
    event_shock_pct: float = 0.0,
    match_ids: Sequence[str] | None = None,  # kept for callers; busy uses price action
) -> tuple[float, float, float, float]:
    """Return (open, high, low, close) with close unchanged."""
    del match_ids  # API compatibility with value_day rows
    close = float(close)
    raw_open = float(raw_open)
    seed = _day_seed(trading_day)
    shock = abs(float(event_shock_pct or 0.0))
    # "Busy" is about price action, not merely that a match settled that day.
    # Small match days can still print dojis; title / collapse shocks stay bold.
    close_jump = 0.0 if prev_close is None else abs(close - float(prev_close)) / max(abs(float(prev_close)), 1e-9)
    busy = shock >= 0.02 or close_jump >= 0.02

    if prev_close is None or prev_close <= 0:
        open_ = raw_open
    else:
        gap = raw_open - prev_close
        soft = prev_close + gap * GAP_KEEP
        max_gap = prev_close * MAX_GAP_FRAC
        # Event / match days may open a bit further; still far below raw gaps.
        if busy:
            max_gap *= 1.6
        soft = prev_close + f.clip(soft - prev_close, -max_gap, max_gap)
        open_ = soft

    # Quiet uneventful days → push toward a doji around close. Judge quiet from
    # the close path vs prior close (not the softened open), so a cleaned-up
    # gap open can still become a doji when the day had no real move.
    close_vs_prev = 0.0 if prev_close is None else abs(close - prev_close) / max(abs(prev_close), 1e-9)
    quiet = (not busy) and close_vs_prev < 0.008 and shock < 0.01
    if quiet and _unit(seed, 3) < 0.62:
        # Cross / near-doji: open ≈ close, small symmetric wicks.
        open_ = close * (1.0 + (_unit(seed, 4) - 0.5) * DOJI_BODY_FRAC * 2.0)
        wick = abs(close) * (QUIET_WICK_FRAC * (0.35 + 0.65 * _unit(seed, 5)))
        high = max(open_, close) + wick
        low = min(open_, close) - wick * (0.7 + 0.6 * _unit(seed, 6))
    else:
        move = close - open_
        # Natural wicks; larger on busy days, still capped.
        up = abs(_gaussian(seed, 8)) * (0.0025 + (0.004 if busy else 0.0015))
        down = abs(_gaussian(seed, 11)) * (0.0025 + (0.004 if busy else 0.0015))
        # Prefer a bit of wick on the side of the move so bars are not sticks.
        if move >= 0:
            up += 0.001
        else:
            down += 0.001
        body_hi = max(open_, close)
        body_lo = min(open_, close)
        high = body_hi * (1.0 + up)
        low = body_lo * (1.0 - down)

        # Soft-cap range; never shrink below the body.
        span = high - low
        max_span = max(abs(close) * MAX_RANGE_FRAC, abs(move) + abs(close) * WICK_BUDGET)
        if span > max_span and span > 0:
            scale = max_span / span
            mid = (high + low) / 2.0
            high = mid + (high - mid) * scale
            low = mid + (low - mid) * scale
            high = max(high, body_hi)
            low = min(low, body_lo)

    # Enforce OHLC invariants and positive prices.
    high = max(high, open_, close)
    low = min(low, open_, close)
    if low <= 0:
        low = min(open_, close) * 0.5 if min(open_, close) > 0 else 0.01
        if low <= 0:
            low = 0.01
        high = max(high, open_, close)

    open_ = f.round_price(open_)
    high = f.round_price(high)
    low = f.round_price(low)
    close_r = f.round_price(close)
    # Re-clamp after rounding so exchange import accepts the bar.
    high = max(high, open_, close_r)
    low = min(low, open_, close_r)
    if low <= 0:
        low = f.round_price(max(0.01, min(open_, close_r)))
    return open_, high, low, close_r


def beautify_value_days(items: Iterable[MutableMapping]) -> list[dict]:
    """In-place-friendly rewrite of open/high/low; returns the same list of dicts."""
    out: list[dict] = []
    prev_close: float | None = None
    for row in items:
        d = dict(row)
        o, h, l, c = beautify_bar(
            trading_day=str(d["trading_day"]),
            prev_close=prev_close,
            raw_open=float(d["open"]),
            close=float(d["close"]),
            event_shock_pct=float(d.get("event_shock_pct") or 0.0),
            match_ids=d.get("match_ids") or [],
        )
        d["open"], d["high"], d["low"], d["close"] = o, h, l, c
        # Keep a trace for audits without changing the close path.
        d["ohlc_beautified"] = True
        out.append(d)
        prev_close = c
    return out


def gap_stats(items: Sequence[Mapping]) -> dict:
    """Simple before/after counters for notes and tests."""
    gaps_1 = 0
    gaps_2 = 0
    extreme_range = 0
    dojis = 0
    flat_sticks = 0
    prev = None
    for d in items:
        o, h, l, c = float(d["open"]), float(d["high"]), float(d["low"]), float(d["close"])
        if prev is not None and prev > 0:
            g = abs(o - prev) / prev
            if g > 0.01:
                gaps_1 += 1
            if g > 0.02:
                gaps_2 += 1
        body = abs(c - o) / max(abs(c), 1e-9)
        rng = (h - l) / max(abs(c), 1e-9)
        if body <= DOJI_BODY_FRAC and rng > 0.001:
            dojis += 1
        if rng > 0.04:
            extreme_range += 1
        if h == max(o, c) and l == min(o, c) and (h == o or l == o):
            flat_sticks += 1
        prev = c
    return {
        "n": len(items),
        "gap_gt_1pct": gaps_1,
        "gap_gt_2pct": gaps_2,
        "range_gt_4pct": extreme_range,
        "dojis": dojis,
        "flat_open_stick": flat_sticks,
    }
