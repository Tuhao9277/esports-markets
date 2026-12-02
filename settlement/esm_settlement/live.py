"""Live / in-progress match detection for listed players.

The exchange halts a symbol while that player's series is live
(contracts/internal-api.yaml PUT /internal/v1/matches/{id}). This module is the
thin poller the settlement process can call on a timer.

Providers
  lolesports  — free, no secret required (public site key). Primary for LoL.
  pandascore  — optional backup; needs PANDASCORE_TOKEN. Skipped when unset.
  mock        — fixtures for tests.

Output shape (one dict per listed symbol):

  {
    "symbol": "BIN",
    "symbol_code": "100001",
    "player": "Bin",
    "in_progress": false,
    "match_id": null,
    "match_ended_at": null,
    "started_at": null,
    "league": null,
    "team": null,
    "opponent": null,
    "score_own": null,
    "score_opp": null,
    "best_of": null,
    "team_won": null,
    "game": "lol",
    "source": "lolesports",
    "fetched_at": "2026-12-02T13:00:00Z"
  }
"""

from __future__ import annotations

import json
import os
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Callable, Optional, Protocol

from . import settings
from .params import REPO_ROOT, load_json


class LiveSourceError(RuntimeError):
    pass


def utc_now_iso() -> str:
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def load_live_config(path: Optional[Path] = None) -> dict:
    cfg_path = path or Path(os.environ.get("ESM_CONFIG_DIR", REPO_ROOT / "config")) / "live_match.json"
    with open(cfg_path, encoding="utf-8") as fh:
        return json.load(fh)


def empty_status(sym: dict, source: str, fetched_at: str) -> dict:
    return {
        "symbol": sym.get("name") or "",
        "symbol_code": sym.get("code") or "",
        "player": (sym.get("source_ids") or {}).get("lolesports_player_name")
        or (sym.get("source_ids") or {}).get("display_name")
        or sym.get("name")
        or "",
        "in_progress": False,
        "match_id": None,
        "match_ended_at": None,
        "started_at": None,
        "league": None,
        "team": sym.get("team_short") or sym.get("team") or None,
        "opponent": None,
        "score_own": None,
        "score_opp": None,
        "best_of": None,
        "team_won": None,
        "game": sym.get("game") or "lol",
        "source": source,
        "fetched_at": fetched_at,
    }


class LiveMatchProvider(Protocol):
    name: str

    def poll_symbol(self, sym: dict) -> dict:
        """Return a status dict for one listed symbol. Never invents results."""


# --- HTTP helper -------------------------------------------------------------


class HttpClient:
    """Injectable GET client with polite pacing (same pattern as CargoClient)."""

    def __init__(
        self,
        user_agent: str,
        min_interval: float = 2.0,
        opener: Optional[Callable[[str, dict], bytes]] = None,
        sleep: Callable[[float], None] = time.sleep,
        monotonic: Callable[[], float] = time.monotonic,
        timeout: float = 30.0,
    ):
        self.user_agent = user_agent
        self.min_interval = min_interval
        self._opener = opener or self._http_get
        self._sleep = sleep
        self._monotonic = monotonic
        self._timeout = timeout
        self._last_request: Optional[float] = None
        self.requests_made = 0

    def _http_get(self, url: str, headers: dict) -> bytes:
        req = urllib.request.Request(url, headers=headers)
        with urllib.request.urlopen(req, timeout=self._timeout) as resp:
            return resp.read()

    def get_json(self, url: str, headers: Optional[dict] = None) -> dict:
        hdrs = {"User-Agent": self.user_agent, "Accept": "application/json"}
        if headers:
            hdrs.update(headers)
        if self._last_request is not None:
            wait = self.min_interval - (self._monotonic() - self._last_request)
            if wait > 0:
                self._sleep(wait)
        self._last_request = self._monotonic()
        self.requests_made += 1
        try:
            body = self._opener(url, hdrs)
        except (urllib.error.URLError, TimeoutError, OSError) as err:
            raise LiveSourceError(f"GET failed: {err}; url={url}") from err
        try:
            return json.loads(body)
        except ValueError as err:
            raise LiveSourceError(f"invalid JSON from {url}: {err}") from err


# --- LoL Esports (primary) ---------------------------------------------------


class LolEsportsLiveProvider:
    """Unofficial lolesports.com persisted API.

    Detects in-progress series by team code (e.g. BLG for BIN). Player-level
    confirmation via live stats is optional and best-effort.
    """

    name = "lolesports"

    def __init__(
        self,
        cfg: Optional[dict] = None,
        client: Optional[HttpClient] = None,
        api_key: Optional[str] = None,
    ):
        live_cfg = cfg or load_live_config()
        self.provider_cfg = live_cfg["providers"]["lolesports"]
        self.base_url = self.provider_cfg["base_url"].rstrip("/")
        self.livestats_base = self.provider_cfg.get("livestats_base_url", "").rstrip("/")
        self.locale = self.provider_cfg.get("locale", "en-US")
        env_name = self.provider_cfg.get("api_key_env", "LOLESPORTS_API_KEY")
        self.api_key = api_key or os.environ.get(env_name) or self.provider_cfg.get("api_key_default") or ""
        self.client = client or HttpClient(
            user_agent=self.provider_cfg.get("user_agent", settings.LEAGUEPEDIA_USER_AGENT),
            min_interval=float(self.provider_cfg.get("min_interval_seconds", 2.0)),
        )

    def _headers(self) -> dict:
        return {"x-api-key": self.api_key}

    def _get(self, path: str, params: Optional[dict] = None) -> dict:
        query = {"hl": self.locale}
        if params:
            query.update(params)
        url = f"{self.base_url}/{path.lstrip('/')}?{urllib.parse.urlencode(query)}"
        return self.client.get_json(url, headers=self._headers())

    def fetch_live_events(self) -> list[dict]:
        data = self._get("getLive")
        events = (((data.get("data") or {}).get("schedule") or {}).get("events")) or []
        return [e for e in events if isinstance(e, dict)]

    def fetch_event_details(self, match_id: str) -> dict:
        return self._get("getEventDetails", {"id": match_id})

    def poll_symbol(self, sym: dict) -> dict:
        fetched_at = utc_now_iso()
        status = empty_status(sym, self.name, fetched_at)
        ids = sym.get("source_ids") or {}
        team_code = (ids.get("lolesports_team_code") or sym.get("team_short") or "").upper()
        if not team_code:
            return status

        events = self.fetch_live_events()
        hit = self._find_team_event(events, team_code)
        if hit is None:
            return status

        match = hit.get("match") or {}
        teams = match.get("teams") or []
        own, opp = self._split_teams(teams, team_code)
        strategy = match.get("strategy") or {}
        match_id = str(match.get("id") or hit.get("id") or "") or None
        state = (hit.get("state") or "").lower()
        in_progress = state in ("inprogress", "in_progress") or state == ""
        # getLive only returns ongoing events; treat any returned match as live
        # unless the payload explicitly says completed.
        if state == "completed":
            in_progress = False

        status.update(
            {
                "in_progress": in_progress,
                "match_id": match_id,
                "started_at": hit.get("startTime"),
                "league": ((hit.get("league") or {}).get("name") or (hit.get("league") or {}).get("slug")),
                "team": (own or {}).get("code") or team_code,
                "opponent": (opp or {}).get("code") or (opp or {}).get("name"),
                "score_own": _game_wins(own),
                "score_opp": _game_wins(opp),
                "best_of": strategy.get("count"),
                "team_won": _outcome_win(own) if not in_progress else None,
            }
        )
        return status

    @staticmethod
    def _find_team_event(events: list[dict], team_code: str) -> Optional[dict]:
        for event in events:
            if (event.get("type") or "match") not in ("match",):
                continue
            teams = ((event.get("match") or {}).get("teams")) or []
            for team in teams:
                code = (team.get("code") or "").upper()
                slug = (team.get("slug") or "").upper()
                name = (team.get("name") or "").upper()
                if code == team_code or slug == team_code or team_code in name:
                    return event
        return None

    @staticmethod
    def _split_teams(teams: list[dict], team_code: str) -> tuple[Optional[dict], Optional[dict]]:
        own = opp = None
        for team in teams:
            code = (team.get("code") or "").upper()
            if code == team_code:
                own = team
            else:
                opp = team
        return own, opp


def _game_wins(team: Optional[dict]) -> Optional[int]:
    if not team:
        return None
    result = team.get("result") or {}
    wins = result.get("gameWins")
    if wins is None:
        return None
    try:
        return int(wins)
    except (TypeError, ValueError):
        return None


def _outcome_win(team: Optional[dict]) -> Optional[bool]:
    if not team:
        return None
    outcome = ((team.get("result") or {}).get("outcome") or "").lower()
    if outcome == "win":
        return True
    if outcome == "loss":
        return False
    return None


# --- PandaScore (backup, optional token) -------------------------------------


class PandaScoreLiveProvider:
    """PandaScore REST backup. Requires PANDASCORE_TOKEN; raises if missing."""

    name = "pandascore"

    def __init__(
        self,
        cfg: Optional[dict] = None,
        client: Optional[HttpClient] = None,
        token: Optional[str] = None,
    ):
        live_cfg = cfg or load_live_config()
        self.provider_cfg = live_cfg["providers"]["pandascore"]
        self.base_url = self.provider_cfg["base_url"].rstrip("/")
        env_name = self.provider_cfg.get("token_env", "PANDASCORE_TOKEN")
        self.token = token if token is not None else os.environ.get(env_name, "")
        self.client = client or HttpClient(
            user_agent=self.provider_cfg.get("user_agent", "esports-markets-live/0.1"),
            min_interval=float(self.provider_cfg.get("min_interval_seconds", 2.0)),
        )

    def available(self) -> bool:
        return bool(self.token)

    def poll_symbol(self, sym: dict) -> dict:
        if not self.token:
            raise LiveSourceError("PANDASCORE_TOKEN is not set")
        fetched_at = utc_now_iso()
        status = empty_status(sym, self.name, fetched_at)
        ids = sym.get("source_ids") or {}
        team_name = (ids.get("pandascore_team_name") or sym.get("team") or "").lower()
        team_code = (ids.get("lolesports_team_code") or sym.get("team_short") or "").lower()
        player_id = ids.get("pandascore_player_id")

        url = f"{self.base_url}/lol/matches/running"
        data = self.client.get_json(url, headers={"Authorization": f"Bearer {self.token}"})
        if not isinstance(data, list):
            raise LiveSourceError("pandascore running matches response is not a list")

        for match in data:
            if player_id and not self._player_in_match(match, player_id):
                if not self._team_in_match(match, team_name, team_code):
                    continue
            elif not self._team_in_match(match, team_name, team_code):
                continue
            opponents = match.get("opponents") or []
            own, opp = self._split_opponents(opponents, team_name, team_code)
            status.update(
                {
                    "in_progress": (match.get("status") or "").lower() in ("running", "not_started")
                    or bool(match.get("live", {}).get("supported")),
                    "match_id": str(match.get("id")) if match.get("id") is not None else None,
                    "started_at": match.get("begin_at") or match.get("scheduled_at"),
                    "league": ((match.get("league") or {}).get("name")),
                    "team": _opp_code(own) or sym.get("team_short"),
                    "opponent": _opp_code(opp),
                    "score_own": _opp_score(own),
                    "score_opp": _opp_score(opp),
                    "best_of": match.get("number_of_games"),
                    "team_won": None,
                }
            )
            # Prefer explicit running status
            status["in_progress"] = (match.get("status") or "").lower() == "running"
            return status
        return status

    @staticmethod
    def _player_in_match(match: dict, player_id: Any) -> bool:
        try:
            want = int(player_id)
        except (TypeError, ValueError):
            want = player_id
        for game in match.get("games") or []:
            for player in game.get("players") or []:
                if player.get("id") == want:
                    return True
        return False

    @staticmethod
    def _team_in_match(match: dict, team_name: str, team_code: str) -> bool:
        for opp in match.get("opponents") or []:
            team = opp.get("opponent") or opp.get("team") or {}
            name = (team.get("name") or "").lower()
            acronym = (team.get("acronym") or "").lower()
            if team_code and acronym == team_code:
                return True
            if team_name and team_name in name:
                return True
        return False

    @staticmethod
    def _split_opponents(
        opponents: list[dict], team_name: str, team_code: str
    ) -> tuple[Optional[dict], Optional[dict]]:
        own = opp = None
        for item in opponents:
            team = item.get("opponent") or item.get("team") or {}
            name = (team.get("name") or "").lower()
            acronym = (team.get("acronym") or "").lower()
            if (team_code and acronym == team_code) or (team_name and team_name in name):
                own = item
            else:
                opp = item
        return own, opp


def _opp_code(item: Optional[dict]) -> Optional[str]:
    if not item:
        return None
    team = item.get("opponent") or item.get("team") or {}
    return team.get("acronym") or team.get("name")


def _opp_score(item: Optional[dict]) -> Optional[int]:
    if not item:
        return None
    score = item.get("score")
    if score is None:
        return None
    try:
        return int(score)
    except (TypeError, ValueError):
        return None


# --- Mock --------------------------------------------------------------------


class MockLiveProvider:
    """Deterministic fixture provider. No network."""

    name = "mock"

    def __init__(self, fixtures: Optional[dict[str, dict]] = None):
        # keyed by symbol code
        self.fixtures = fixtures or {}

    def set_fixture(self, symbol_code: str, status: dict) -> None:
        self.fixtures[symbol_code] = status

    def poll_symbol(self, sym: dict) -> dict:
        fetched_at = utc_now_iso()
        code = sym.get("code") or ""
        base = empty_status(sym, self.name, fetched_at)
        override = self.fixtures.get(code)
        if not override:
            return base
        out = dict(base)
        out.update(override)
        out["source"] = self.name
        out["fetched_at"] = fetched_at
        out["symbol"] = sym.get("name") or out.get("symbol")
        out["symbol_code"] = code
        return out


# --- Poller (stateful match-end detection) -----------------------------------


class LiveMatchPoller:
    """Polls one provider and tracks in_progress → ended transitions."""

    def __init__(self, provider: LiveMatchProvider):
        self.provider = provider
        self._prev: dict[str, dict] = {}

    def poll(self, symbols: list[dict]) -> list[dict]:
        results = []
        for sym in symbols:
            if (sym.get("game") or "lol") != "lol" and getattr(self.provider, "name", "") == "lolesports":
                # LoL-only provider; leave a stub row for other games.
                status = empty_status(sym, self.provider.name, utc_now_iso())
                status["in_progress"] = False
                results.append(status)
                continue
            status = self.provider.poll_symbol(sym)
            code = status.get("symbol_code") or sym.get("code") or ""
            prev = self._prev.get(code)
            if prev and prev.get("in_progress") and not status.get("in_progress"):
                status["match_ended_at"] = status.get("fetched_at")
                if not status.get("match_id"):
                    status["match_id"] = prev.get("match_id")
                if status.get("team_won") is None and prev.get("score_own") is not None:
                    # Carry last known scoreboard if the ended payload is sparse.
                    for key in ("score_own", "score_opp", "opponent", "league", "best_of", "team"):
                        if status.get(key) is None:
                            status[key] = prev.get(key)
            elif status.get("in_progress"):
                status["match_ended_at"] = None
            self._prev[code] = dict(status)
            results.append(status)
        return results


def build_provider(name: Optional[str] = None, cfg: Optional[dict] = None) -> LiveMatchProvider:
    live_cfg = cfg or load_live_config()
    choice = (name or live_cfg.get("default_provider") or "lolesports").lower()
    if choice == "lolesports":
        return LolEsportsLiveProvider(cfg=live_cfg)
    if choice == "pandascore":
        return PandaScoreLiveProvider(cfg=live_cfg)
    if choice == "mock":
        return MockLiveProvider()
    raise LiveSourceError(f"unknown live provider: {choice}")


def poll_listed(
    provider_name: Optional[str] = None,
    symbols: Optional[list[dict]] = None,
    poller: Optional[LiveMatchPoller] = None,
) -> list[dict]:
    """One-shot convenience: load symbols.json and poll."""
    syms = symbols if symbols is not None else load_json("symbols.json")["symbols"]
    provider = build_provider(provider_name) if poller is None else poller.provider
    active = poller or LiveMatchPoller(provider)
    return active.poll(syms)


def to_exchange_match(status: dict) -> dict:
    """Map a poller status row to the internal Match payload (partial).

    Caller fills Symbols and posts to PUT /internal/v1/matches/{match_id}.
    """
    in_progress = bool(status.get("in_progress"))
    ended = bool(status.get("match_ended_at"))
    if in_progress:
        match_status = "live"
    elif ended or status.get("team_won") is not None:
        match_status = "finished"
    else:
        match_status = "scheduled"

    start_ms = _iso_to_ms(status.get("started_at"))
    end_ms = _iso_to_ms(status.get("match_ended_at"))
    best_of = status.get("best_of")
    fmt = None
    if best_of in (1, 3, 5):
        fmt = f"BO{best_of}"

    return {
        "id": status.get("match_id") or "",
        "league": status.get("league") or "",
        "format": fmt,
        "status": match_status,
        "start_time": start_ms,
        "end_time": end_ms,
        "team_a": status.get("team") or "",
        "team_b": status.get("opponent") or "",
        "score_a": status.get("score_own"),
        "score_b": status.get("score_opp"),
        "symbols": [status.get("symbol_code")] if status.get("symbol_code") else [],
    }


def _iso_to_ms(value: Optional[str]) -> Optional[int]:
    if not value:
        return None
    text = value.replace("Z", "+00:00")
    try:
        dt = datetime.fromisoformat(text)
    except ValueError:
        return None
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=timezone.utc)
    return int(dt.timestamp() * 1000)
