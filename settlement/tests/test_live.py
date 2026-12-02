"""Live match poller unit tests — no network."""

from __future__ import annotations

import json
import unittest
from pathlib import Path

from esm_settlement.live import (
    LiveMatchPoller,
    LolEsportsLiveProvider,
    MockLiveProvider,
    PandaScoreLiveProvider,
    empty_status,
    to_exchange_match,
)

BIN = {
    "code": "100001",
    "name": "BIN",
    "game": "lol",
    "team": "Bilibili Gaming",
    "team_short": "BLG",
    "source_ids": {
        "lolesports_team_code": "BLG",
        "lolesports_player_name": "Bin",
        "pandascore_team_name": "Bilibili Gaming",
    },
}


LIVE_EVENT = {
    "startTime": "2026-12-02T12:00:00Z",
    "state": "inProgress",
    "type": "match",
    "league": {"name": "LPL", "slug": "lpl", "id": "98767991314006698"},
    "match": {
        "id": "match-blg-1",
        "strategy": {"type": "bestOf", "count": 3},
        "teams": [
            {
                "code": "BLG",
                "name": "BILIBILI GAMING",
                "result": {"gameWins": 1, "outcome": None},
            },
            {
                "code": "TES",
                "name": "Top Esports",
                "result": {"gameWins": 0, "outcome": None},
            },
        ],
    },
}


class LolEsportsProviderTests(unittest.TestCase):
    def test_team_hit_marks_in_progress(self):
        def opener(url: str, headers: dict) -> bytes:
            self.assertIn("getLive", url)
            self.assertEqual(headers.get("x-api-key"), "test-key")
            return json.dumps({"data": {"schedule": {"events": [LIVE_EVENT]}}}).encode()

        from esm_settlement.live import HttpClient

        client = HttpClient(user_agent="test", min_interval=0, opener=opener, sleep=lambda _: None)
        provider = LolEsportsLiveProvider(
            cfg={
                "providers": {
                    "lolesports": {
                        "base_url": "https://example.test/gw",
                        "api_key_env": "LOLESPORTS_API_KEY",
                        "api_key_default": "test-key",
                        "locale": "en-US",
                        "min_interval_seconds": 0,
                        "user_agent": "test",
                    }
                }
            },
            client=client,
            api_key="test-key",
        )
        status = provider.poll_symbol(BIN)
        self.assertTrue(status["in_progress"])
        self.assertEqual(status["match_id"], "match-blg-1")
        self.assertEqual(status["team"], "BLG")
        self.assertEqual(status["opponent"], "TES")
        self.assertEqual(status["score_own"], 1)
        self.assertEqual(status["score_opp"], 0)
        self.assertEqual(status["best_of"], 3)
        self.assertEqual(status["league"], "LPL")
        self.assertEqual(status["source"], "lolesports")

    def test_no_live_events(self):
        def opener(url: str, headers: dict) -> bytes:
            return json.dumps({"data": {"schedule": {"events": []}}}).encode()

        from esm_settlement.live import HttpClient

        client = HttpClient(user_agent="test", min_interval=0, opener=opener, sleep=lambda _: None)
        provider = LolEsportsLiveProvider(
            cfg={
                "providers": {
                    "lolesports": {
                        "base_url": "https://example.test/gw",
                        "api_key_default": "test-key",
                        "locale": "en-US",
                        "min_interval_seconds": 0,
                        "user_agent": "test",
                    }
                }
            },
            client=client,
            api_key="test-key",
        )
        status = provider.poll_symbol(BIN)
        self.assertFalse(status["in_progress"])
        self.assertIsNone(status["match_id"])


class PollerTransitionTests(unittest.TestCase):
    def test_match_ended_at_on_transition(self):
        mock = MockLiveProvider(
            {
                "100001": {
                    "in_progress": True,
                    "match_id": "m1",
                    "team": "BLG",
                    "opponent": "TES",
                    "score_own": 2,
                    "score_opp": 1,
                    "best_of": 3,
                }
            }
        )
        poller = LiveMatchPoller(mock)
        first = poller.poll([BIN])[0]
        self.assertTrue(first["in_progress"])
        self.assertIsNone(first["match_ended_at"])

        mock.set_fixture(
            "100001",
            {
                "in_progress": False,
                "match_id": "m1",
                "team": "BLG",
                "opponent": "TES",
                "score_own": 2,
                "score_opp": 1,
                "best_of": 3,
                "team_won": True,
            },
        )
        second = poller.poll([BIN])[0]
        self.assertFalse(second["in_progress"])
        self.assertIsNotNone(second["match_ended_at"])
        self.assertEqual(second["match_id"], "m1")
        self.assertTrue(second["team_won"])

        exchange = to_exchange_match(second)
        self.assertEqual(exchange["status"], "finished")
        self.assertEqual(exchange["id"], "m1")
        self.assertEqual(exchange["symbols"], ["100001"])
        self.assertIsNotNone(exchange["end_time"])


class PandaScoreProviderTests(unittest.TestCase):
    def test_running_match_by_team(self):
        payload = [
            {
                "id": 42,
                "status": "running",
                "begin_at": "2026-12-02T12:00:00Z",
                "number_of_games": 3,
                "league": {"name": "LPL"},
                "opponents": [
                    {"score": 1, "opponent": {"name": "Bilibili Gaming", "acronym": "BLG"}},
                    {"score": 0, "opponent": {"name": "Top Esports", "acronym": "TES"}},
                ],
            }
        ]

        def opener(url: str, headers: dict) -> bytes:
            self.assertIn("/lol/matches/running", url)
            self.assertTrue(headers.get("Authorization", "").startswith("Bearer "))
            return json.dumps(payload).encode()

        from esm_settlement.live import HttpClient

        client = HttpClient(user_agent="test", min_interval=0, opener=opener, sleep=lambda _: None)
        provider = PandaScoreLiveProvider(
            cfg={
                "providers": {
                    "pandascore": {
                        "base_url": "https://api.example.test",
                        "token_env": "PANDASCORE_TOKEN",
                        "min_interval_seconds": 0,
                        "user_agent": "test",
                    }
                }
            },
            client=client,
            token="secret",
        )
        status = provider.poll_symbol(BIN)
        self.assertTrue(status["in_progress"])
        self.assertEqual(status["match_id"], "42")
        self.assertEqual(status["opponent"], "TES")


class ConfigPresentTests(unittest.TestCase):
    def test_live_match_config_exists(self):
        root = Path(__file__).resolve().parents[2]
        cfg = root / "config" / "live_match.json"
        self.assertTrue(cfg.exists())
        data = json.loads(cfg.read_text(encoding="utf-8"))
        self.assertEqual(data["default_provider"], "lolesports")
        self.assertIn("pandascore", data["providers"])

    def test_empty_status_shape(self):
        row = empty_status(BIN, "mock", "2026-12-02T00:00:00Z")
        for key in (
            "symbol",
            "symbol_code",
            "player",
            "in_progress",
            "match_ended_at",
            "source",
            "fetched_at",
        ):
            self.assertIn(key, row)


if __name__ == "__main__":
    unittest.main()
