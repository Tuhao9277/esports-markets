"""Raw → clean, and the in-memory view of the clean data that every later step reads.

Clean layout (data/<scope>/clean), columns as in contracts/schemas:
  tournaments.csv                     one row per tournament, with the doc 3.5 tier
  games.csv                           one row per game (match_games)
  matches.csv                         one row per series (matches)
  player_game_stats.csv               the listed players' rows only (PlayerGameStats)
  context_player_game_stats.csv.gz    every player's rows in the context window, same columns
  team_renames.csv                    rename edges used to keep one Elo per team
  players.json                        profiles of the listed players
  validation_report.json              counts and every flagged row or series
"""

from __future__ import annotations

import csv
import gzip
import json
from bisect import bisect_left
from calendar import timegm
from dataclasses import dataclass, field
from pathlib import Path
from time import strptime
from typing import Iterable, Optional

from . import validation
from .adapters import (
    LeaguepediaAdapter,
    normalize_game,
    normalize_player_game,
    normalize_schedule,
    normalize_tournament,
    utc_now_iso,
)
from .params import load_json

TOURNAMENT_COLUMNS = [
    "tournament", "name", "league", "region", "level", "is_qualifier", "is_playoffs", "is_official",
    "date_start", "date_end", "year", "tier", "tier_assumption", "source", "fetched_at",
]
GAME_COLUMNS = [
    "game_id", "match_id", "game_no", "datetime_utc", "tournament", "tier", "team_a", "team_b", "winner",
    "duration_min", "team_a_kills", "team_b_kills", "team_a_gold", "team_b_gold", "patch", "source", "fetched_at",
]
MATCH_COLUMNS = [
    "match_id", "tournament", "league", "region", "tier", "format", "format_source", "start_time_utc",
    "end_time_utc", "status", "team_a", "team_b", "score_a", "score_b", "winner", "games_on_record",
    "forfeit", "source", "fetched_at",
]
PLAYER_COLUMNS = [
    "game_id", "match_id", "game_no", "datetime_utc", "tournament", "tier", "team", "opponent", "player_id",
    "player_name", "player_code", "position", "champion", "win", "kills", "deaths", "assists", "team_kills",
    "gold", "cs", "damage_to_champions", "vision_score", "duration_min", "kda", "kp", "dpm", "gpm", "vspm",
    "csd15", "validation", "source", "fetched_at",
]
RENAME_COLUMNS = ["original_name", "new_name", "date", "verb"]

_INT = {"game_no", "year", "team_a_kills", "team_b_kills", "team_a_gold", "team_b_gold", "score_a", "score_b",
        "games_on_record", "kills", "deaths", "assists", "team_kills", "gold", "cs", "damage_to_champions", "vision_score"}
_FLOAT = {"duration_min", "kda", "kp", "dpm", "gpm", "vspm", "csd15"}
_BOOL = {"is_qualifier", "is_playoffs", "is_official", "tier_assumption", "win", "forfeit"}


def parse_utc(text: str) -> int:
    """'YYYY-MM-DD HH:MM:SS' (UTC) → Unix seconds."""
    return timegm(strptime(text[:19], "%Y-%m-%d %H:%M:%S"))


def format_utc(ts: float) -> str:
    from datetime import datetime, timezone

    return datetime.fromtimestamp(ts, timezone.utc).strftime("%Y-%m-%d %H:%M:%S")


# --- tier mapping --------------------------------------------------------------


def tier_of(tournament: dict, rules: list[dict]) -> tuple[Optional[str], bool]:
    """First matching rule of config/event_tiers.json. Returns (tier, is_assumption)."""
    facts = {
        "tournament_level": tournament.get("level"),
        "league": tournament.get("league"),
        "region": tournament.get("region"),
        "is_playoffs": tournament.get("is_playoffs"),
        "is_qualifier": tournament.get("is_qualifier"),
    }
    for rule in rules:
        if all(facts.get(key) == want for key, want in rule["when"].items()):
            return rule["tier"], bool(rule.get("assumption"))
    return None, False


# --- CSV helpers ---------------------------------------------------------------


def _cell(value) -> str:
    if value is None:
        return ""
    if value is True:
        return "true"
    if value is False:
        return "false"
    if isinstance(value, float):
        return repr(value)
    return str(value)


def _open_text(path: Path, mode: str):
    if path.suffix == ".gz":
        return gzip.open(path, mode + "t", encoding="utf-8", newline="")
    return open(path, mode, encoding="utf-8", newline="")


def write_csv(path: Path, columns: list[str], rows: Iterable[dict]) -> int:
    path.parent.mkdir(parents=True, exist_ok=True)
    n = 0
    with _open_text(path, "w") as fh:
        writer = csv.writer(fh, lineterminator="\n")
        writer.writerow(columns)
        for row in rows:
            writer.writerow([_cell(row.get(c)) for c in columns])
            n += 1
    return n


def read_csv(path: Path) -> list[dict]:
    if not path.exists():
        return []
    out = []
    with _open_text(path, "r") as fh:
        for raw in csv.DictReader(fh):
            row = {}
            for key, value in raw.items():
                if value == "":
                    row[key] = None
                elif key in _INT:
                    row[key] = int(value)
                elif key in _FLOAT:
                    row[key] = float(value)
                elif key in _BOOL:
                    row[key] = value == "true"
                else:
                    row[key] = value
            out.append(row)
    return out


# --- raw → clean ---------------------------------------------------------------


def _build_match(match_id: str, games: list[dict], schedule: Optional[dict], tournaments: dict, fetched_cutoff: str) -> Optional[dict]:
    games = sorted(games, key=lambda g: (g["game_no"] if g["game_no"] is not None else 99, g["datetime_utc"]))
    tournament_key = games[0]["tournament"] if games else schedule["tournament"]
    tournament = tournaments.get(tournament_key, {})
    if games:
        team_a, team_b = games[0]["team_a"], games[0]["team_b"]
        if schedule and {schedule["team_a"], schedule["team_b"]} == {team_a, team_b}:
            team_a, team_b = schedule["team_a"], schedule["team_b"]
        score_a = sum(1 for g in games if g["winner"] == team_a)
        score_b = sum(1 for g in games if g["winner"] == team_b)
    else:
        team_a, team_b = schedule["team_a"], schedule["team_b"]
        score_a, score_b = schedule["score_a"] or 0, schedule["score_b"] or 0
        if not team_a or not team_b or "TBD" in (team_a, team_b):
            return None

    fmt, fmt_source = None, None
    best_of = schedule.get("best_of") if schedule else None
    if best_of in (1, 3, 5):
        fmt, fmt_source = f"BO{best_of}", "schedule"
    elif best_of is None and games:
        inferred = {1: "BO1", 2: "BO3", 3: "BO5"}.get(max(score_a, score_b))
        if inferred:
            fmt, fmt_source = inferred, "inferred_from_score"

    start = games[0]["datetime_utc"] if games else schedule["datetime_utc"]
    end = None
    winner = None
    decided = validation.series_decided(fmt, score_a, score_b)
    if games:
        last = games[-1]
        if last["datetime_utc"] and last["duration_min"]:
            end = format_utc(parse_utc(last["datetime_utc"]) + last["duration_min"] * 60)
        if decided:
            winner = team_a if score_a > score_b else team_b
        status = "finished" if decided or (last["datetime_utc"] and last["datetime_utc"] < fetched_cutoff) else "live"
    else:
        if schedule.get("nullified"):
            status = "canceled"
        elif schedule.get("winner_no") in (1, 2):
            status = "finished"
            winner = team_a if schedule["winner_no"] == 1 else team_b
        elif start and start >= fetched_cutoff:
            status = "scheduled"
        else:
            # Scheduled time has passed and the source has neither a result nor a scoreboard.
            status = "delayed"

    fetched = [g["fetched_at"] for g in games] + ([schedule["fetched_at"]] if schedule else [])
    return {
        "match_id": match_id,
        "tournament": tournament_key,
        "league": tournament.get("league"),
        "region": tournament.get("region"),
        "tier": tournament.get("tier"),
        "format": fmt,
        "format_source": fmt_source,
        "start_time_utc": start or None,
        "end_time_utc": end,
        "status": status,
        "team_a": team_a,
        "team_b": team_b,
        "score_a": score_a,
        "score_b": score_b,
        "winner": winner,
        "games_on_record": len(games),
        "forfeit": bool(schedule and schedule.get("forfeit")),
        "source": "Leaguepedia",
        "fetched_at": max(fetched) if fetched else None,
    }


def build_clean(scope_dir: Path, symbols: list[dict]) -> dict:
    """Reads data/<scope>/raw/leaguepedia, writes data/<scope>/clean. Returns the validation report."""
    scope_dir = Path(scope_dir)
    adapter = LeaguepediaAdapter(scope_dir / "raw" / "leaguepedia")
    clean = scope_dir / "clean"
    rules = load_json("event_tiers.json")["rules"]
    # Leaguepedia Link is usually the page title; a few older rows use a different
    # casing (e.g. "bin (Chen Ze-Bin)"). Match case-insensitively, keep the config spelling.
    codes = {s["source_ids"]["leaguepedia_link"].casefold(): (s["code"], s["source_ids"]["leaguepedia_link"]) for s in symbols}

    tournaments: dict[str, dict] = {}
    for raw, fetched_at in adapter.iter_raw("tournaments"):
        t = normalize_tournament(raw, fetched_at)
        if not t["tournament"]:
            continue
        t["tier"], t["tier_assumption"] = tier_of(t, rules)
        tournaments[t["tournament"]] = t

    games: dict[str, dict] = {}
    dropped_games = []
    for dataset in ("scoreboard_games", "player_games_games"):
        for raw, fetched_at in adapter.iter_raw(dataset):
            g = normalize_game(raw, fetched_at)
            if not g["game_id"] or not g["match_id"] or not g["datetime_utc"]:
                dropped_games.append({"game_id": g["game_id"], "reason": "no game id, match id or start time"})
                continue
            g["tier"] = tournaments.get(g["tournament"], {}).get("tier")
            games[g["game_id"]] = g

    schedule: dict[str, dict] = {}
    for raw, fetched_at in adapter.iter_raw("match_schedule"):
        s = normalize_schedule(raw, fetched_at)
        if s["match_id"]:
            schedule[s["match_id"]] = s

    rows: dict[tuple, dict] = {}
    orphan_rows = 0
    for dataset in ("scoreboard_players", "player_games"):
        for raw, fetched_at in adapter.iter_raw(dataset):
            game = games.get(raw.get("GameId") or "")
            if game is None:
                orphan_rows += 1
                continue
            row = normalize_player_game(raw, game, fetched_at)
            row["tier"] = game["tier"]
            mapped = codes.get((row["player_id"] or "").casefold())
            if mapped:
                row["player_code"], row["player_id"] = mapped
            rows[(row["game_id"], row["team"], row["player_id"] or row["player_name"], row["position"])] = row

    rows_by_game: dict[str, list[dict]] = {}
    for row in rows.values():
        rows_by_game.setdefault(row["game_id"], []).append(row)

    flagged_rows = []
    counts = {"ok": 0, "review": 0, "rejected": 0}
    for game_id, game_rows in rows_by_game.items():
        problems = validation.game_kill_problems(games[game_id], game_rows)
        for row in game_rows:
            row["validation"] = validation.row_status(row, problems)
            counts[row["validation"]] += 1
            if row["validation"] != "ok" and row["player_code"]:
                reject, review = validation.row_problems(row)
                flagged_rows.append(
                    {"game_id": game_id, "player_id": row["player_id"], "status": row["validation"], "reasons": reject + review + problems}
                )

    fetched_all = [g["fetched_at"] for g in games.values()]
    cutoff_iso = min(fetched_all) if fetched_all else utc_now_iso()
    # A series whose last game started more than 12 hours before the fetch is over even if the source shows it undecided.
    cutoff = format_utc(parse_utc(cutoff_iso.replace("T", " ").replace("Z", "")) - 12 * 3600)
    now_text = cutoff_iso.replace("T", " ").replace("Z", "")

    games_by_match: dict[str, list[dict]] = {}
    for g in games.values():
        games_by_match.setdefault(g["match_id"], []).append(g)
    matches = []
    for match_id in sorted(set(games_by_match) | set(schedule)):
        m = _build_match(match_id, games_by_match.get(match_id, []), schedule.get(match_id), tournaments, cutoff if match_id in games_by_match else now_text)
        if m is not None:
            matches.append(m)
    matches.sort(key=lambda m: (m["start_time_utc"] or "", m["match_id"]))

    renames = []
    for raw, _ in adapter.iter_raw("team_renames"):
        if raw.get("OriginalName") and raw.get("NewName"):
            renames.append({"original_name": raw["OriginalName"], "new_name": raw["NewName"], "date": (raw.get("Date") or "")[:10], "verb": raw.get("Verb")})

    players = []
    for raw, fetched_at in adapter.iter_raw("players"):
        link = raw.get("OverviewPage") or ""
        mapped = codes.get(link.casefold())
        if mapped:
            code, canonical = mapped
            players.append({
                "code": code, "player_id": canonical, "ign": raw.get("ID"), "name": raw.get("Name"),
                "native_name": raw.get("NativeName"), "team": raw.get("Team"), "role": raw.get("Role"),
                "country": raw.get("Country"), "birthdate": (raw.get("Birthdate") or "")[:10] or None,
                "retired": str(raw.get("IsRetired")) == "1", "source": "Leaguepedia", "fetched_at": fetched_at,
            })

    ordered_rows = sorted(rows.values(), key=lambda r: (r["datetime_utc"], r["game_id"], r["team"], r["position"] or ""))
    ordered_games = sorted(games.values(), key=lambda g: (g["datetime_utc"], g["game_id"]))
    listed_rows = [r for r in ordered_rows if r["player_code"]]

    write_csv(clean / "tournaments.csv", TOURNAMENT_COLUMNS, sorted(tournaments.values(), key=lambda t: t["tournament"]))
    write_csv(clean / "games.csv", GAME_COLUMNS, ordered_games)
    write_csv(clean / "matches.csv", MATCH_COLUMNS, matches)
    write_csv(clean / "player_game_stats.csv", PLAYER_COLUMNS, listed_rows)
    write_csv(clean / "context_player_game_stats.csv.gz", PLAYER_COLUMNS, ordered_rows)
    write_csv(clean / "team_renames.csv", RENAME_COLUMNS, renames)
    with open(clean / "players.json", "w", encoding="utf-8") as fh:
        json.dump(players, fh, ensure_ascii=False, indent=1)

    listed_counts = {"ok": 0, "review": 0, "rejected": 0}
    for r in listed_rows:
        listed_counts[r["validation"]] += 1
    untiered = sorted({g["tournament"] for g in games.values() if g["tier"] is None})
    odd_matches = [m["match_id"] for m in matches if m["games_on_record"] and (m["format"] is None or not validation.series_decided(m["format"], m["score_a"], m["score_b"]))]
    report = {
        "generated_at": utc_now_iso(),
        "summary": {
            "tournaments": len(tournaments),
            "games": len(games),
            "matches": len(matches),
            "player_rows_context": len(ordered_rows),
            "player_rows_listed": len(listed_rows),
            "listed_first_game_utc": listed_rows[0]["datetime_utc"] if listed_rows else None,
            "listed_last_game_utc": listed_rows[-1]["datetime_utc"] if listed_rows else None,
            "row_validation_context": counts,
            "row_validation_listed": listed_counts,
            "games_dropped": len(dropped_games),
            "player_rows_without_game": orphan_rows,
            "tournaments_without_tier": len(untiered),
            "matches_with_undecided_or_unknown_format": len(odd_matches),
        },
        "skipped_checks": validation.SKIPPED_CHECKS,
        "listed_rows_flagged": flagged_rows,
        "games_dropped": dropped_games,
        "tournaments_without_tier": untiered,
        "matches_with_undecided_or_unknown_format": odd_matches,
    }
    with open(clean / "validation_report.json", "w", encoding="utf-8") as fh:
        json.dump(report, fh, ensure_ascii=False, indent=1)
    return report


# --- in-memory view ------------------------------------------------------------


@dataclass
class Dataset:
    tournaments: dict[str, dict]
    games: dict[str, dict]
    matches: dict[str, dict]
    rows: list[dict]
    renames: list[dict] = field(default_factory=list)
    players: list[dict] = field(default_factory=list)
    rows_by_game: dict[str, list[dict]] = field(default_factory=dict)
    rows_by_player: dict[str, list[dict]] = field(default_factory=dict)
    fetched_at: Optional[str] = None

    def __post_init__(self):
        for g in self.games.values():
            g["ts"] = parse_utc(g["datetime_utc"])
        for m in self.matches.values():
            m["games"] = []
            m["start_ts"] = parse_utc(m["start_time_utc"]) if m.get("start_time_utc") else None
            m["end_ts"] = parse_utc(m["end_time_utc"]) if m.get("end_time_utc") else None
        for g in sorted(self.games.values(), key=lambda g: (g["game_no"] if g["game_no"] is not None else 99, g["ts"])):
            if g["match_id"] in self.matches:
                self.matches[g["match_id"]]["games"].append(g)
        self.rows.sort(key=lambda r: (r["datetime_utc"], r["game_id"]))
        for r in self.rows:
            game = self.games.get(r["game_id"])
            r["ts"] = game["ts"] if game else parse_utc(r["datetime_utc"])
            match = self.matches.get(r["match_id"])
            # Everything computed "as of" a row uses the start of its series, so no game of the same series leaks in.
            r["series_ts"] = match["start_ts"] if match and match["start_ts"] is not None else r["ts"]
            self.rows_by_game.setdefault(r["game_id"], []).append(r)
            if r["player_id"]:
                self.rows_by_player.setdefault(r["player_id"], []).append(r)
        stamps = [m["fetched_at"] for m in self.matches.values() if m.get("fetched_at")]
        if self.fetched_at is None and stamps:
            self.fetched_at = max(stamps)

    def season_of(self, tournament: str) -> Optional[int]:
        return (self.tournaments.get(tournament) or {}).get("year")

    def series_of_player(self, player_id: str) -> list[dict]:
        """Matches the player appeared in, by start time."""
        seen, out = set(), []
        for r in self.rows_by_player.get(player_id, []):
            if r["match_id"] not in seen and r["match_id"] in self.matches:
                seen.add(r["match_id"])
                out.append(self.matches[r["match_id"]])
        out.sort(key=lambda m: (m["start_ts"] or 0, m["match_id"]))
        return out


def load_dataset(scope_dir: Path) -> Dataset:
    clean = Path(scope_dir) / "clean"
    tournaments = {t["tournament"]: t for t in read_csv(clean / "tournaments.csv")}
    games = {g["game_id"]: g for g in read_csv(clean / "games.csv")}
    matches = {m["match_id"]: m for m in read_csv(clean / "matches.csv")}
    rows = read_csv(clean / "context_player_game_stats.csv.gz")
    if not rows:
        rows = read_csv(clean / "player_game_stats.csv")
    players = []
    if (clean / "players.json").exists():
        with open(clean / "players.json", encoding="utf-8") as fh:
            players = json.load(fh)
    return Dataset(tournaments, games, matches, rows, read_csv(clean / "team_renames.csv"), players)


def window(sorted_ts: list[int], lo: float, hi: float) -> tuple[int, int]:
    """Index range of timestamps in [lo, hi)."""
    return bisect_left(sorted_ts, lo), bisect_left(sorted_ts, hi)
