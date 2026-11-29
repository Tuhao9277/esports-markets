"""Unit tests that never touch the network: Elo, distributions, trading day, value engine, fake exchange."""

from __future__ import annotations

import json
import tempfile
import threading
import time
import unittest
import urllib.request
from pathlib import Path

from esm_settlement import formulas as f
from esm_settlement import tradingday
from esm_settlement.dataset import Dataset
from esm_settlement.distributions import Distributions
from esm_settlement.elo import EloBook, TeamAliases
from esm_settlement.fake_exchange import FakeExchange
from esm_settlement.params import load_params
from esm_settlement.pipeline import ValueEngine, money
from esm_settlement.publisher import ExchangeClient
from esm_settlement.validation import series_decided, validate_series


def _params():
    return load_params("v1")


class TradingDayTests(unittest.TestCase):
    def test_before_0915_is_main(self):
        # 2026-11-14 19:00 UTC = 2026-11-15 03:00 Asia/Shanghai → before 09:15 → main that day
        ts = tradingday.local_ts("2026-11-15", 3, 0)
        self.assertEqual(tradingday.session_for_end(ts), ("2026-11-15", "main"))

    def test_evening_is_result(self):
        ts = tradingday.local_ts("2026-11-14", 22, 0)
        self.assertEqual(tradingday.session_for_end(ts), ("2026-11-14", "result"))

    def test_too_late_for_result_rolls_next_main(self):
        # ends at 22:55, +10 min resume = 23:05 ≥ 23:00 → next day main
        ts = tradingday.local_ts("2026-11-14", 22, 55)
        self.assertEqual(tradingday.session_for_end(ts), ("2026-11-15", "main"))


class EloTests(unittest.TestCase):
    def test_rename_keeps_one_rating(self):
        aliases = TeamAliases([{"original_name": "Old FC", "new_name": "New FC", "date": "2020-01-01", "verb": "rebrand"}])
        self.assertEqual(aliases.canonical("Old FC"), aliases.canonical("New FC"))

    def test_build_and_as_of(self):
        p = _params()
        games = [
            {"game_id": "g1", "match_id": "m1", "tournament": "T", "team_a": "A", "team_b": "B", "winner": "A", "tier": "regular", "ts": 100, "datetime_utc": "2020-01-01 00:00:00"},
            {"game_id": "g2", "match_id": "m1", "tournament": "T", "team_a": "A", "team_b": "B", "winner": "B", "tier": "regular", "ts": 200, "datetime_utc": "2020-01-01 01:00:00"},
        ]
        book = EloBook.build(games, p)
        self.assertEqual(book.rating("A", 100), 1500.0)
        self.assertGreater(book.rating("A", 150), 1500.0)
        self.assertLess(book.rating("A", 250), book.rating("A", 150))
        self.assertAlmostEqual(book.tournament_mean("T", 250), 1500.0)


class ValueEngineTests(unittest.TestCase):
    def test_mean_reversion_only_day(self):
        p = _params()
        eng = ValueEngine(p, 200.0, "2026-01-14")
        eng.close_day()
        expected = 200.0 * (1.0 + f.mean_reversion(200.0, p["value"]["eta"], p["value"]["b_ref"]))
        self.assertAlmostEqual(eng.b, expected)

    def test_two_series_averaged_not_added(self):
        p = _params()
        eng = ValueEngine(p, 100.0, "2026-01-14")
        eng.settle("m1", 0.2, 3.0)
        mid = eng.b
        eng2 = ValueEngine(p, 100.0, "2026-01-14")
        eng2.settle("m1", 0.2, 3.0)
        eng2.settle("m2", 0.4, 3.0)
        # Averaging 0.2 and 0.4 → 0.3 raw day; bigger than one 0.2 series, smaller than 0.2+0.4.
        self.assertGreater(eng2.b, mid)
        one_big = ValueEngine(p, 100.0, "2026-01-14")
        one_big.settle("m", 0.6, 6.0)
        self.assertNotAlmostEqual(eng2.b, one_big.b)

    def test_money_format(self):
        self.assertEqual(money(102.524), "102.52")
        self.assertEqual(money(102.525), "102.53")


class ValidationTests(unittest.TestCase):
    def test_series_decided(self):
        self.assertTrue(series_decided("BO3", 2, 1))
        self.assertFalse(series_decided("BO3", 1, 1))
        self.assertTrue(series_decided("BO5", 3, 0))
        self.assertFalse(series_decided("BO5", 2, 1))

    def test_validate_passes_clean_bo1(self):
        match = {
            "match_id": "m",
            "format": "BO1",
            "format_source": "schedule",
            "score_a": 1,
            "score_b": 0,
            "games": [
                {
                    "game_id": "g1",
                    "game_no": 1,
                    "team_a": "A",
                    "team_b": "B",
                    "team_a_kills": 10,
                    "team_b_kills": 5,
                    "duration_min": 30.0,
                }
            ],
        }
        rows = {
            "g1": [
                {"team": "A", "player_id": f"a{i}", "player_name": f"a{i}", "position": pos, "kills": 2, "deaths": 1, "assists": 3, "team_kills": 10, "kda": 5.0, "dpm": 400.0, "kp": 0.5, "gpm": 400.0, "vspm": 1.0}
                for i, pos in enumerate(["top", "jungle", "mid", "bot", "support"])
            ]
            + [
                {"team": "B", "player_id": f"b{i}", "player_name": f"b{i}", "position": pos, "kills": 1, "deaths": 2, "assists": 1, "team_kills": 5, "kda": 1.0, "dpm": 300.0, "kp": 0.4, "gpm": 350.0, "vspm": 1.0}
                for i, pos in enumerate(["top", "jungle", "mid", "bot", "support"])
            ]
        }
        # Fix kill sums to match team totals
        rows["g1"][0]["kills"] = 2
        rows["g1"][1]["kills"] = 2
        rows["g1"][2]["kills"] = 2
        rows["g1"][3]["kills"] = 2
        rows["g1"][4]["kills"] = 2
        rows["g1"][5]["kills"] = 1
        rows["g1"][6]["kills"] = 1
        rows["g1"][7]["kills"] = 1
        rows["g1"][8]["kills"] = 1
        rows["g1"][9]["kills"] = 1
        result = validate_series(match, rows, "a0")
        self.assertTrue(result["passed"], result["checks"])


class FakeExchangeTests(unittest.TestCase):
    def test_listing_close_and_rp(self):
        fx = FakeExchange(token="t")
        status, _ = fx.handle(
            "POST",
            "/internal/v1/listings",
            {
                "stock": {"code": "100001", "name": "BIN"},
                "initial": {
                    "symbol": "100001",
                    "trading_day": "2026-11-29",
                    "session": "main",
                    "b": 110.0,
                    "rp": "108.50",
                    "source": {"kind": "listing", "version": 1},
                },
                "prev_close": "108.50",
            },
            {"X-Internal-Token": "t"},
        )
        self.assertEqual(status, 200)
        status, close = fx.handle("GET", "/internal/v1/symbols/100001/close", None, {"X-Internal-Token": "t"})
        self.assertEqual(status, 200)
        self.assertEqual(close["close"], "108.50")
        status, _ = fx.handle(
            "POST",
            "/internal/v1/reference-prices",
            {
                "items": [
                    {
                        "symbol": "100001",
                        "trading_day": "2026-11-30",
                        "session": "main",
                        "b": 110.1,
                        "rp": "109.00",
                        "source": {"kind": "daily_roll", "version": 1},
                        "params_version": "v1",
                    }
                ]
            },
            {"X-Internal-Token": "t"},
        )
        self.assertEqual(status, 200)
        status, close = fx.handle("GET", "/internal/v1/symbols/100001/close", None, {"X-Internal-Token": "t"})
        self.assertEqual(close["close"], "109.00")


class DistributionsSmoke(unittest.TestCase):
    def test_empty_data_returns_default_rating(self):
        data = Dataset({}, {}, {}, [])
        dist = Distributions(data, _params())
        rating = dist.rating("nobody", "top", 1_700_000_000)
        self.assertTrue(rating["default"])
        self.assertEqual(rating["rating"], 50.0)


if __name__ == "__main__":
    unittest.main()
