"""Data source adapters (doc 8.6 and 8.8).

One adapter per source. Every adapter returns rows shaped like
contracts/schemas/match.schema.json and player_game_stats.schema.json, keeps
the raw response on disk with its fetch time, and never fills a missing field
with a guess.
"""

from __future__ import annotations

import gzip
import hashlib
import html
import json
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone
from pathlib import Path
from typing import Callable, Iterable, Iterator, Optional, Protocol

from . import formulas as f
from . import settings


class StatsAdapter(Protocol):
    """Game-agnostic interface (doc 8.8). League of Legends is the first game."""

    game: str
    source_name: str

    def positions(self) -> list[str]: ...

    def fetch_tournaments(self, since: str, until: str) -> Iterable[dict]:
        """Tournament rows with league, region, level, playoff/qualifier flags."""

    def fetch_games(self, tournament: str) -> Iterable[dict]:
        """One row per game: teams, winner, duration, kills, start time."""

    def fetch_player_games(self, tournament: str) -> Iterable[dict]:
        """One row per player per game with the raw stat columns."""

    def normalize_player_game(self, raw: dict) -> dict:
        """Raw row → PlayerGameStats (derived kda, kp, dpm, gpm, vspm)."""


class SourceError(RuntimeError):
    pass


def utc_now_iso() -> str:
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


# --- Cargo HTTP client -------------------------------------------------------


class CargoClient:
    """Minimal Cargo API client: one query per call, polite pacing, retries.

    `opener(url, headers) -> bytes` is injectable so tests never touch the network.
    """

    def __init__(
        self,
        endpoint: str = settings.LEAGUEPEDIA_ENDPOINT,
        user_agent: str = settings.LEAGUEPEDIA_USER_AGENT,
        min_interval: float = settings.CARGO_MIN_INTERVAL_SECONDS,
        retries: tuple[float, ...] = (5.0, 15.0, 45.0, 90.0),
        opener: Optional[Callable[[str, dict], bytes]] = None,
        sleep: Callable[[float], None] = time.sleep,
        monotonic: Callable[[], float] = time.monotonic,
    ):
        self.endpoint = endpoint
        self.user_agent = user_agent
        self.min_interval = min_interval
        self.retries = retries
        self._opener = opener or self._http_get
        self._sleep = sleep
        self._monotonic = monotonic
        self._last_request = None
        self.requests_made = 0

    @staticmethod
    def _http_get(url: str, headers: dict) -> bytes:
        req = urllib.request.Request(url, headers=headers)
        with urllib.request.urlopen(req, timeout=60) as resp:
            return resp.read()

    def build_url(self, query: dict, limit: int, offset: int) -> str:
        params = {"action": "cargoquery", "format": "json", "limit": str(limit), "offset": str(offset)}
        for key in ("tables", "fields", "where", "join_on", "order_by", "group_by"):
            if query.get(key):
                params[key] = query[key]
        return self.endpoint + "?" + urllib.parse.urlencode(params)

    def query(self, query: dict, limit: int = settings.CARGO_PAGE_SIZE, offset: int = 0) -> tuple[str, dict]:
        """Returns (url, decoded response). Raises SourceError after the last retry."""
        url = self.build_url(query, limit, offset)
        last_error: Optional[Exception] = None
        for attempt in range(len(self.retries) + 1):
            if self._last_request is not None:
                wait = self.min_interval - (self._monotonic() - self._last_request)
                if wait > 0:
                    self._sleep(wait)
            self._last_request = self._monotonic()
            self.requests_made += 1
            try:
                body = self._opener(url, {"User-Agent": self.user_agent, "Accept": "application/json"})
                data = json.loads(body)
                if "error" in data:
                    raise SourceError(f"{data['error'].get('code')}: {data['error'].get('info')}")
                if "cargoquery" not in data:
                    raise SourceError("response has no cargoquery key")
                return url, data
            except (urllib.error.URLError, TimeoutError, OSError, ValueError, SourceError) as err:
                last_error = err
                if attempt < len(self.retries):
                    self._sleep(self.retries[attempt])
        raise SourceError(f"query failed after {len(self.retries) + 1} attempts: {last_error}; url={url}")

    def pages(self, query: dict, limit: int = settings.CARGO_PAGE_SIZE) -> Iterator[dict]:
        offset = 0
        while True:
            url, data = self.query(query, limit=limit, offset=offset)
            rows = data["cargoquery"]
            yield {"offset": offset, "url": url, "fetched_at": utc_now_iso(), "rows": len(rows), "response": data}
            if len(rows) < limit:
                return
            offset += limit


# --- Leaguepedia -------------------------------------------------------------

_T_FIELDS = "T.Name,T.OverviewPage,T.League,T.Region,T.TournamentLevel,T.IsQualifier,T.IsPlayoffs,T.IsOfficial,T.DateStart,T.Date,T.Year"
_SG_FIELDS = (
    "SG.OverviewPage,SG.Team1,SG.Team2,SG.WinTeam,SG.LossTeam,SG.DateTime_UTC,SG.Gamelength_Number,"
    "SG.Team1Kills,SG.Team2Kills,SG.Team1Gold,SG.Team2Gold,SG.N_GameInMatch,SG.GameId,SG.MatchId,SG.Patch"
)
_SP_FIELDS = (
    "SP.OverviewPage,SP.Name,SP.Link,SP.Champion,SP.Kills,SP.Deaths,SP.Assists,SP.Gold,SP.CS,"
    "SP.DamageToChampions,SP.VisionScore,SP.TeamKills,SP.TeamGold,SP.Team,SP.TeamVs,SP.DateTime_UTC,"
    "SP.PlayerWin,SP.Role,SP.GameId,SP.MatchId,SP.UniqueLine"
)
_MS_FIELDS = (
    "MS.MatchId,MS.OverviewPage,MS.Team1,MS.Team2,MS.Winner,MS.Team1Score,MS.Team2Score,MS.BestOf,"
    "MS.DateTime_UTC,MS.FF,MS.IsNullified,MS.Tab,MS.Round"
)

ROLE_TO_POSITION = {"Top": "top", "Jungle": "jungle", "Mid": "mid", "Bot": "bot", "Support": "support"}

FIELD_NOTES = {
    "tournaments": "Tournaments: Name, OverviewPage (tournament key), League, Region, TournamentLevel (Primary/Secondary/Showmatch), IsQualifier, IsPlayoffs, IsOfficial, DateStart, Date (end), Year",
    "team_renames": "TeamRenames: OriginalName, NewName, Date, Verb, IsSamePage",
    "players": "Players: ID, Name, NativeName, Team, Role, Country, Birthdate, OverviewPage (player key, equals ScoreboardPlayers.Link), IsRetired",
    "player_games": "ScoreboardPlayers rows of the listed player (all time): Kills, Deaths, Assists, Gold, CS, DamageToChampions, VisionScore, TeamKills, TeamGold, Team, TeamVs, DateTime_UTC (game start), PlayerWin, Role, Champion, GameId, MatchId, Link (player key)",
    "player_games_games": "ScoreboardGames rows of the listed player's games (all time): Team1, Team2, WinTeam, LossTeam, DateTime_UTC, Gamelength_Number (minutes), Team1Kills, Team2Kills, Team1Gold, Team2Gold, N_GameInMatch, GameId, MatchId, Patch",
    "scoreboard_games": "ScoreboardGames of every Primary/Showmatch-level tournament (same fields), used for team Elo and standings",
    "scoreboard_players": "ScoreboardPlayers of every Primary/Showmatch-level tournament (same fields), used for position z-score distributions and lineup ratings",
    "match_schedule": "MatchSchedule of every Primary/Showmatch-level tournament: MatchId, Team1, Team2, Winner (1/2), Team1Score, Team2Score, BestOf, DateTime_UTC (scheduled start), FF (forfeit), IsNullified, Tab, Round",
}


def _level_filter(alias: str = "T") -> str:
    return "(" + " OR ".join(f"{alias}.TournamentLevel='{lvl}'" for lvl in settings.CONTEXT_LEVELS) + ")"


def _month_ranges(start: str, end: str) -> list[tuple[str, str, str]]:
    """[(label 'YYYY-MM', from, to_exclusive)] covering [start, end)."""
    y, m = int(start[:4]), int(start[5:7])
    out = []
    while True:
        lo = f"{y:04d}-{m:02d}-01"
        ny, nm = (y + 1, 1) if m == 12 else (y, m + 1)
        hi = f"{ny:04d}-{nm:02d}-01"
        if lo >= end:
            return out
        out.append((f"{y:04d}-{m:02d}", max(lo, start), min(hi, end)))
        y, m = ny, nm


def _year_ranges(start: str, end: str) -> list[tuple[str, str, str]]:
    out = []
    for y in range(int(start[:4]), int(end[:4]) + 1):
        lo, hi = max(f"{y:04d}-01-01", start), min(f"{y + 1:04d}-01-01", end)
        if lo < hi:
            out.append((f"{y:04d}", lo, hi))
    return out


class LeaguepediaAdapter:
    """Leaguepedia Cargo API, the doc's L2 source for historical backfill.

    Endpoint: https://lol.fandom.com/api.php?action=cargoquery&format=json
    License: CC BY-SA 3.0; attribute "Leaguepedia" wherever the data is shown.
    Limits: 500 rows per query; page with offset; wait a few seconds between
    queries and send a descriptive User-Agent.

    Tables and fields confirmed reachable on 2026-11-29:
      Tournaments       Name, OverviewPage, League, Region, TournamentLevel,
                        IsQualifier, IsPlayoffs, IsOfficial, DateStart, Date, Year
      ScoreboardGames   OverviewPage, Team1, Team2, WinTeam, LossTeam,
                        DateTime_UTC, Gamelength_Number, Team1Kills, Team2Kills,
                        Team1Gold, Team2Gold, N_GameInMatch, GameId, MatchId, Patch
      ScoreboardPlayers OverviewPage, Name, Link, Champion, Kills, Deaths,
                        Assists, Gold, CS, DamageToChampions, VisionScore,
                        TeamKills, TeamGold, Team, TeamVs, DateTime_UTC,
                        PlayerWin, Role, GameId, MatchId
      Players           ID, Name, Team, Role, Country, Birthdate, OverviewPage
      MatchSchedule     MatchId, OverviewPage, Team1, Team2, Winner, Team1Score,
                        Team2Score, BestOf, DateTime_UTC, FF, IsNullified
      TeamRenames       OriginalName, NewName, Date, Verb, IsSamePage

    Not available from this source: CSD@15 / gold diff at 15, live data.

    Raw layout: <raw_dir>/<dataset>/<partition>.json.gz holds the query and
    every page exactly as returned, with URL and fetch time. manifest.json
    lists every file with row count and sha256.
    """

    game = "lol"
    source_name = "Leaguepedia"

    def __init__(self, raw_dir: Path, client: Optional[CargoClient] = None, log: Callable[[str], None] = print):
        self.raw_dir = Path(raw_dir)
        self.client = client or CargoClient()
        self.log = log

    def positions(self) -> list[str]:
        return ["top", "jungle", "mid", "bot", "support"]

    # -- raw storage ----------------------------------------------------------

    def _partition_path(self, dataset: str, partition: str) -> Path:
        return self.raw_dir / dataset / f"{partition}.json.gz"

    def fetch_partition(self, dataset: str, partition: str, query: dict, refresh: bool = False) -> dict:
        """Runs one paged query and writes it to disk. Skips an existing file unless refresh."""
        path = self._partition_path(dataset, partition)
        if path.exists() and not refresh:
            return self._manifest_entry(dataset, partition, path)
        pages = list(self.client.pages(query))
        doc = {
            "source": self.source_name,
            "endpoint": self.client.endpoint,
            "license": settings.LEAGUEPEDIA_LICENSE,
            "dataset": dataset,
            "partition": partition,
            "query": query,
            "pages": pages,
        }
        path.parent.mkdir(parents=True, exist_ok=True)
        tmp = path.with_suffix(".tmp")
        with gzip.open(tmp, "wt", encoding="utf-8") as fh:
            json.dump(doc, fh, ensure_ascii=False)
        tmp.replace(path)
        entry = self._manifest_entry(dataset, partition, path)
        self.log(f"fetched {dataset}/{partition}: {entry['rows']} rows in {len(pages)} page(s)")
        return entry

    def _manifest_entry(self, dataset: str, partition: str, path: Path) -> dict:
        with gzip.open(path, "rt", encoding="utf-8") as fh:
            doc = json.load(fh)
        fetched = [p["fetched_at"] for p in doc["pages"]]
        return {
            "dataset": dataset,
            "partition": partition,
            "file": str(path.relative_to(self.raw_dir)),
            "rows": sum(p["rows"] for p in doc["pages"]),
            "pages": len(doc["pages"]),
            "fetched_from": min(fetched) if fetched else None,
            "fetched_to": max(fetched) if fetched else None,
            "sha256": hashlib.sha256(path.read_bytes()).hexdigest(),
            "query": doc["query"],
        }

    def write_manifest(self, entries: list[dict]) -> dict:
        manifest = {
            "source": self.source_name,
            "endpoint": self.client.endpoint,
            "url": settings.LEAGUEPEDIA_URL,
            "license": settings.LEAGUEPEDIA_LICENSE,
            "attribution": "Data from Leaguepedia (lol.fandom.com), CC BY-SA 3.0",
            "user_agent": self.client.user_agent,
            "generated_at": utc_now_iso(),
            "field_notes": FIELD_NOTES,
            "files": sorted(entries, key=lambda e: (e["dataset"], e["partition"])),
        }
        self.raw_dir.mkdir(parents=True, exist_ok=True)
        with open(self.raw_dir / "manifest.json", "w", encoding="utf-8") as fh:
            json.dump(manifest, fh, ensure_ascii=False, indent=1)
        return manifest

    def iter_raw(self, dataset: str) -> Iterator[tuple[dict, str]]:
        """Yields (row, fetched_at) for every stored row of a dataset.

        Cargo returns `DateTime UTC` for a field named `DateTime_UTC`; keys are
        normalized back to underscores and values are HTML-unescaped.
        """
        folder = self.raw_dir / dataset
        if not folder.exists():
            return
        for path in sorted(folder.glob("*.json.gz")):
            with gzip.open(path, "rt", encoding="utf-8") as fh:
                doc = json.load(fh)
            for page in doc["pages"]:
                for item in page["response"]["cargoquery"]:
                    row = {
                        k.replace(" ", "_"): (html.unescape(v) if isinstance(v, str) else v)
                        for k, v in item["title"].items()
                    }
                    yield row, page["fetched_at"]

    # -- fetch plan -----------------------------------------------------------

    def plan(self, player_link: str, until: str) -> list[tuple[str, str, dict]]:
        """Every (dataset, partition, query) needed to price one player."""
        link = player_link.replace('"', '\\"')
        plan: list[tuple[str, str, dict]] = [
            ("tournaments", "all", {"tables": "Tournaments=T", "fields": _T_FIELDS, "order_by": "T.OverviewPage,T._ID"}),
            (
                "team_renames",
                "all",
                {"tables": "TeamRenames=TR", "fields": "TR.OriginalName,TR.NewName,TR.Date,TR.Verb,TR.IsSamePage", "order_by": "TR.Date,TR._ID"},
            ),
            (
                "players",
                "listed",
                {
                    "tables": "Players=P",
                    "fields": "P.ID,P.Name,P.NativeName,P.Team,P.Role,P.Country,P.Birthdate,P.OverviewPage,P.IsRetired",
                    "where": f'P.OverviewPage="{link}"',
                },
            ),
            (
                "player_games",
                "listed",
                {
                    "tables": "ScoreboardPlayers=SP",
                    "fields": _SP_FIELDS,
                    "where": f'SP.Link="{link}"',
                    "order_by": "SP.DateTime_UTC,SP.GameId,SP._ID",
                },
            ),
            (
                "player_games_games",
                "listed",
                {
                    "tables": "ScoreboardGames=SG,ScoreboardPlayers=SP",
                    "join_on": "SG.GameId=SP.GameId",
                    "fields": _SG_FIELDS,
                    "where": f'SP.Link="{link}"',
                    "order_by": "SG.DateTime_UTC,SG.GameId,SG._ID",
                },
            ),
        ]
        for label, lo, hi in _year_ranges(settings.ELO_HISTORY_START, until):
            plan.append(
                (
                    "scoreboard_games",
                    label,
                    {
                        "tables": "ScoreboardGames=SG,Tournaments=T",
                        "join_on": "SG.OverviewPage=T.OverviewPage",
                        "fields": _SG_FIELDS,
                        "where": f"{_level_filter()} AND SG.DateTime_UTC>='{lo}' AND SG.DateTime_UTC<'{hi}'",
                        "order_by": "SG.DateTime_UTC,SG.GameId,SG._ID",
                    },
                )
            )
            plan.append(
                (
                    "match_schedule",
                    label,
                    {
                        "tables": "MatchSchedule=MS,Tournaments=T",
                        "join_on": "MS.OverviewPage=T.OverviewPage",
                        "fields": _MS_FIELDS,
                        "where": f"{_level_filter()} AND MS.DateTime_UTC>='{lo}' AND MS.DateTime_UTC<'{hi}'",
                        "order_by": "MS.DateTime_UTC,MS.MatchId,MS._ID",
                    },
                )
            )
        for label, lo, hi in _month_ranges(settings.STATS_HISTORY_START, until):
            plan.append(
                (
                    "scoreboard_players",
                    label,
                    {
                        "tables": "ScoreboardPlayers=SP,Tournaments=T",
                        "join_on": "SP.OverviewPage=T.OverviewPage",
                        "fields": _SP_FIELDS,
                        "where": f"{_level_filter()} AND SP.DateTime_UTC>='{lo}' AND SP.DateTime_UTC<'{hi}'",
                        "order_by": "SP.DateTime_UTC,SP.GameId,SP._ID",
                    },
                )
            )
        return plan

    def fetch_all(self, player_link: str, until: str, refresh: bool = False, refresh_from: Optional[str] = None) -> dict:
        """Fetches the whole plan. `refresh_from` (YYYY-MM) re-fetches only partitions at or after that month
        plus the small unpartitioned datasets, which is what a daily incremental update needs."""
        entries = []
        for dataset, partition, query in self.plan(player_link, until):
            again = refresh
            if refresh_from is not None:
                again = again or partition in ("all", "listed") or partition >= refresh_from[: len(partition)]
            entries.append(self.fetch_partition(dataset, partition, query, refresh=again))
        return self.write_manifest(entries)

    # -- StatsAdapter ---------------------------------------------------------

    def fetch_tournaments(self, since: str, until: str) -> Iterable[dict]:
        for row, fetched_at in self.iter_raw("tournaments"):
            end = (row.get("Date") or "")[:10]
            start = (row.get("DateStart") or "")[:10]
            if (end and end < since) or (start and start > until):
                continue
            yield normalize_tournament(row, fetched_at)

    def fetch_games(self, tournament: str) -> Iterable[dict]:
        for dataset in ("scoreboard_games", "player_games_games"):
            for row, fetched_at in self.iter_raw(dataset):
                if row.get("OverviewPage") == tournament:
                    yield normalize_game(row, fetched_at)

    def fetch_player_games(self, tournament: str) -> Iterable[dict]:
        for dataset in ("scoreboard_players", "player_games"):
            for row, fetched_at in self.iter_raw(dataset):
                if row.get("OverviewPage") == tournament:
                    yield row

    def normalize_player_game(self, raw: dict, game: Optional[dict] = None, fetched_at: str = "") -> dict:
        return normalize_player_game(raw, game, fetched_at)


# --- normalization (raw row → clean row) -------------------------------------


def _int(value) -> Optional[int]:
    if value is None or value == "":
        return None
    try:
        return int(value)
    except (TypeError, ValueError):
        try:
            return int(float(value))
        except (TypeError, ValueError):
            return None


def _float(value) -> Optional[float]:
    if value is None or value == "":
        return None
    try:
        return float(value)
    except (TypeError, ValueError):
        return None


def _flag(value) -> bool:
    return str(value).strip().lower() in ("1", "yes", "true")


def normalize_tournament(raw: dict, fetched_at: str) -> dict:
    return {
        "tournament": raw.get("OverviewPage") or "",
        "name": raw.get("Name") or "",
        "league": raw.get("League") or "",
        "region": raw.get("Region") or "",
        "level": raw.get("TournamentLevel") or "",
        "is_qualifier": _flag(raw.get("IsQualifier")),
        "is_playoffs": _flag(raw.get("IsPlayoffs")),
        "is_official": _flag(raw.get("IsOfficial")),
        "date_start": (raw.get("DateStart") or "")[:10],
        "date_end": (raw.get("Date") or "")[:10],
        "year": _int(raw.get("Year")),
        "source": "Leaguepedia",
        "fetched_at": fetched_at,
    }


def normalize_game(raw: dict, fetched_at: str) -> dict:
    duration = _float(raw.get("Gamelength_Number"))
    return {
        "game_id": raw.get("GameId") or "",
        "match_id": raw.get("MatchId") or "",
        "game_no": _int(raw.get("N_GameInMatch")),
        "datetime_utc": raw.get("DateTime_UTC") or "",
        "tournament": raw.get("OverviewPage") or "",
        "team_a": raw.get("Team1") or "",
        "team_b": raw.get("Team2") or "",
        "winner": raw.get("WinTeam") or "",
        "duration_min": duration,
        "team_a_kills": _int(raw.get("Team1Kills")),
        "team_b_kills": _int(raw.get("Team2Kills")),
        "team_a_gold": _int(raw.get("Team1Gold")),
        "team_b_gold": _int(raw.get("Team2Gold")),
        "patch": raw.get("Patch") or "",
        "source": "Leaguepedia",
        "fetched_at": fetched_at,
    }


def normalize_schedule(raw: dict, fetched_at: str) -> dict:
    return {
        "match_id": raw.get("MatchId") or "",
        "tournament": raw.get("OverviewPage") or "",
        "team_a": raw.get("Team1") or "",
        "team_b": raw.get("Team2") or "",
        "winner_no": _int(raw.get("Winner")),
        "score_a": _int(raw.get("Team1Score")),
        "score_b": _int(raw.get("Team2Score")),
        "best_of": _int(raw.get("BestOf")),
        "datetime_utc": raw.get("DateTime_UTC") or "",
        "forfeit": bool(raw.get("FF")),
        "nullified": _flag(raw.get("IsNullified")),
        "tab": raw.get("Tab") or "",
        "source": "Leaguepedia",
        "fetched_at": fetched_at,
    }


def normalize_player_game(raw: dict, game: Optional[dict], fetched_at: str) -> dict:
    """Raw ScoreboardPlayers row (+ its game row for the duration) → PlayerGameStats.

    A stat the source left empty stays None; derived metrics that need it are
    None too. Nothing is imputed.
    """
    kills, deaths, assists = _int(raw.get("Kills")), _int(raw.get("Deaths")), _int(raw.get("Assists"))
    team_kills = _int(raw.get("TeamKills"))
    gold, cs = _int(raw.get("Gold")), _int(raw.get("CS"))
    damage, vision = _int(raw.get("DamageToChampions")), _int(raw.get("VisionScore"))
    duration = game.get("duration_min") if game else None
    has_kda = None not in (kills, deaths, assists)
    usable_duration = duration is not None and duration > 0

    def per_min(value: Optional[int]) -> Optional[float]:
        return value / duration if (value is not None and usable_duration) else None

    return {
        "game_id": raw.get("GameId") or "",
        "match_id": raw.get("MatchId") or "",
        "game_no": game.get("game_no") if game else None,
        "datetime_utc": raw.get("DateTime_UTC") or (game.get("datetime_utc") if game else ""),
        "tournament": raw.get("OverviewPage") or "",
        "tier": None,
        "team": raw.get("Team") or "",
        "opponent": raw.get("TeamVs") or "",
        "player_id": raw.get("Link") or "",
        "player_name": raw.get("Name") or "",
        "player_code": None,
        "position": ROLE_TO_POSITION.get(raw.get("Role") or ""),
        "champion": raw.get("Champion") or "",
        "win": _flag(raw.get("PlayerWin")),
        "kills": kills,
        "deaths": deaths,
        "assists": assists,
        "team_kills": team_kills,
        "gold": gold,
        "cs": cs,
        "damage_to_champions": damage,
        "vision_score": vision,
        "duration_min": duration,
        "kda": f.kda(kills, deaths, assists) if has_kda else None,
        "kp": (kills + assists) / team_kills if (has_kda and team_kills) else None,
        "dpm": per_min(damage),
        "gpm": per_min(gold),
        "vspm": per_min(vision),
        "csd15": None,
        "validation": None,
        "source": "Leaguepedia",
        "fetched_at": fetched_at,
    }
