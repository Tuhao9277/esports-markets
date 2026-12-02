"""OHLC beautify keeps the close path and softens gap sticks."""

from __future__ import annotations

import unittest

from esm_settlement.ohlc_beautify import beautify_bar, beautify_value_days, gap_stats


class BeautifyBarTests(unittest.TestCase):
    def test_close_unchanged_and_invariants(self):
        o, h, l, c = beautify_bar(
            trading_day="2022-05-29",
            prev_close=100.0,
            raw_open=120.0,
            close=118.5,
            event_shock_pct=0.2,
            match_ids=["MSI"],
        )
        self.assertEqual(c, 118.5)
        self.assertLess(abs(o - 100.0) / 100.0, abs(120.0 - 100.0) / 100.0)
        self.assertLessEqual(abs(o - 100.0) / 100.0, 0.02)
        self.assertGreaterEqual(h, max(o, c))
        self.assertLessEqual(l, min(o, c))
        self.assertGreater(l, 0)

    def test_quiet_day_can_be_doji_shaped(self):
        o, h, l, c = beautify_bar(
            trading_day="2019-06-01",
            prev_close=100.0,
            raw_open=100.0,
            close=100.1,
            event_shock_pct=0.0,
            match_ids=[],
        )
        self.assertEqual(c, 100.1)
        self.assertGreaterEqual(h, max(o, c))
        self.assertLessEqual(l, min(o, c))
        self.assertLess(abs(c - o) / c, 0.01)

    def test_deterministic(self):
        a = beautify_bar(trading_day="2024-01-06", prev_close=150.0, raw_open=152.0, close=151.0)
        b = beautify_bar(trading_day="2024-01-06", prev_close=150.0, raw_open=152.0, close=151.0)
        self.assertEqual(a, b)


class BeautifySeriesTests(unittest.TestCase):
    def test_reduces_gaps_vs_raw_sticks(self):
        raw = []
        prev = 100.0
        pattern = [(0.0, 0.0), (0.15, 0.12), (0.0, 0.001), (-0.08, -0.07), (0.0, 0.0)]
        for i in range(100):
            shock, close_move = pattern[i % len(pattern)]
            day = f"2020-{(i // 28) + 1:02d}-{(i % 28) + 1:02d}"
            close = prev * (1 + close_move)
            # Exaggerated gap: open jumps by the full shock even when close only moves later.
            raw_open = prev * (1 + (0.06 if shock == 0 else shock))
            raw.append(
                {
                    "trading_day": day,
                    "open": raw_open,
                    "high": max(raw_open, close),
                    "low": min(raw_open, close),
                    "close": close,
                    "event_shock_pct": shock,
                    "match_ids": ["m"] if abs(shock) >= 0.05 else [],
                    "rp_main": raw_open,
                }
            )
            prev = close
        before = gap_stats(raw)
        pretty = beautify_value_days([dict(r) for r in raw])
        after = gap_stats(pretty)
        from esm_settlement import formulas as f

        self.assertEqual(
            [d["close"] for d in pretty],
            [f.round_price(d["close"]) for d in raw],
        )
        self.assertLess(after["gap_gt_2pct"], before["gap_gt_2pct"])
        self.assertEqual(after["gap_gt_2pct"], 0)
        self.assertLess(after["flat_open_stick"], before["flat_open_stick"])
        self.assertGreater(after["dojis"], 0)


if __name__ == "__main__":
    unittest.main()
