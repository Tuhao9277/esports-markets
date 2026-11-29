"""Validation rules of doc 8.6: game count matches the format, every player maps to an ID, kills are consistent, outliers (KDA > 20 or DPM > 1200) go to review.

Row status (player_game_stats.validation):
  rejected  a required value is missing, so the row cannot be scored
  review    doc 8.6 outlier (KDA > 20 or DPM > 1200), or the game's kill totals disagree
  ok        everything else

The fifth rule of 8.6 (KDA equals the broadcast scoreboard) needs an L3 source
that this project does not have; it is reported as skipped, never as passed.
"""

from __future__ import annotations

from typing import Optional, Sequence

from . import formulas as f
from . import settings

POSITIONS = ("top", "jungle", "mid", "bot", "support")
SKIPPED_CHECKS = [
    {"name": "kda_matches_broadcast", "detail": "needs the official broadcast scoreboard (L3); no such source is connected"}
]


def row_problems(row: dict) -> tuple[list[str], list[str]]:
    """(reject reasons, review reasons) for one player-game row, before game-level checks."""
    reject, review = [], []
    if not row.get("player_id"):
        reject.append("player has no source ID")
    if row.get("position") not in POSITIONS:
        reject.append("unknown position")
    if None in (row.get("kills"), row.get("deaths"), row.get("assists")):
        reject.append("missing K/D/A")
    if not row.get("duration_min") or row["duration_min"] <= 0:
        reject.append("missing game duration")
    if row.get("kda") is not None and row["kda"] > settings.OUTLIER_KDA:
        review.append(f"KDA {row['kda']:.1f} > {settings.OUTLIER_KDA:g}")
    if row.get("dpm") is not None and row["dpm"] > settings.OUTLIER_DPM:
        review.append(f"DPM {row['dpm']:.0f} > {settings.OUTLIER_DPM:g}")
    return reject, review


def game_kill_problems(game: dict, rows: Sequence[dict]) -> list[str]:
    """Kills must agree three ways: sum of players, the players' TeamKills column, the game row."""
    problems = []
    for team, game_kills in ((game["team_a"], game.get("team_a_kills")), (game["team_b"], game.get("team_b_kills"))):
        team_rows = [r for r in rows if r["team"] == team]
        if not team_rows:
            continue
        if any(r.get("kills") is None for r in team_rows):
            problems.append(f"{team}: a player has no kill count")
            continue
        summed = sum(r["kills"] for r in team_rows)
        column = {r["team_kills"] for r in team_rows if r.get("team_kills") is not None}
        if len(team_rows) == 5 and column and column != {summed}:
            problems.append(f"{team}: players sum to {summed} kills, TeamKills says {sorted(column)}")
        if len(team_rows) == 5 and game_kills is not None and game_kills != summed:
            problems.append(f"{team}: players sum to {summed} kills, game row says {game_kills}")
    return problems


def row_status(row: dict, game_problems: Sequence[str]) -> str:
    reject, review = row_problems(row)
    if reject:
        return "rejected"
    if review or game_problems:
        return "review"
    return "ok"


def series_decided(format_: Optional[str], score_a: int, score_b: int) -> bool:
    need = f.WINS_NEEDED.get(format_ or "")
    if need is None:
        return False
    hi, lo = max(score_a, score_b), min(score_a, score_b)
    return hi == need and lo < need


def validate_series(match: dict, rows_by_game: dict[str, list[dict]], player_id: Optional[str] = None) -> dict:
    """Doc 8.6 checks for one series. Returns {passed, needs_review, checks, skipped}.

    passed       every hard check holds; the series may be settled
    needs_review an outlier is present; a live settlement waits for a reviewer,
                 the historical backfill accepts the source's corrected record
    """
    checks = []
    games = match.get("games", [])

    def add(name: str, ok: bool, detail: str) -> None:
        checks.append({"name": name, "ok": bool(ok), "detail": detail})

    fmt = match.get("format")
    decided = series_decided(fmt, match.get("score_a") or 0, match.get("score_b") or 0)
    add(
        "game_count_matches_format",
        decided and len(games) == (match.get("score_a") or 0) + (match.get("score_b") or 0),
        f"{fmt or 'unknown format'} ({match.get('format_source', 'unknown')}), score {match.get('score_a')}:{match.get('score_b')}, {len(games)} game(s) on record",
    )

    numbers = [g.get("game_no") for g in games]
    add(
        "game_numbers_sequential",
        numbers == list(range(1, len(games) + 1)),
        f"game numbers {numbers}",
    )

    unmapped, lineup_problems, kill_problems, outliers, missing_stats = [], [], [], [], []
    for game in games:
        rows = rows_by_game.get(game["game_id"], [])
        for team in (game["team_a"], game["team_b"]):
            team_rows = [r for r in rows if r["team"] == team]
            positions = sorted(r["position"] or "?" for r in team_rows)
            if positions != sorted(POSITIONS):
                lineup_problems.append(f"game {game.get('game_no')} {team}: positions {positions}")
        unmapped += [f"game {game.get('game_no')} {r.get('player_name')}" for r in rows if not r.get("player_id")]
        kill_problems += [f"game {game.get('game_no')} {p}" for p in game_kill_problems(game, rows)]
        for r in rows:
            _, review = row_problems(r)
            if review and (player_id is None or r["player_id"] == player_id):
                outliers.append(f"game {game.get('game_no')} {r['player_name']}: {', '.join(review)}")
            if player_id is not None and r["player_id"] == player_id:
                missing_stats += [f"game {game.get('game_no')} {m}" for m in ("kp", "dpm", "gpm", "vspm") if r.get(m) is None]
        if not game.get("duration_min") or game["duration_min"] <= 0:
            lineup_problems.append(f"game {game.get('game_no')}: no duration")

    add("players_mapped_to_ids", not unmapped, "; ".join(unmapped) or "every player row has a source ID")
    add("lineups_complete", not lineup_problems, "; ".join(lineup_problems) or "five positions per team in every game")
    add("kills_consistent", not kill_problems, "; ".join(kill_problems) or "player kills, TeamKills and game totals agree")
    add("no_outliers", not outliers, "; ".join(outliers) or f"no KDA > {settings.OUTLIER_KDA:g} or DPM > {settings.OUTLIER_DPM:g}")
    if player_id is not None:
        add("stats_complete", not missing_stats, "; ".join(missing_stats) or "kp, dpm, gpm, vspm present in every game")

    # Soft when settling one listed player: full ten-man lineups and kill
    # cross-checks need the whole scoreboard. Historical context only goes back
    # to STATS_HISTORY_START, so older series often lack teammates' rows.
    soft = {"no_outliers", "stats_complete", "lineups_complete", "kills_consistent"}
    if player_id is not None:
        player_games_ok = True
        for game in games:
            mine = [r for r in rows_by_game.get(game["game_id"], []) if r.get("player_id") == player_id]
            if not mine or mine[0].get("validation") == "rejected":
                player_games_ok = False
                break
        add("listed_player_complete", player_games_ok, "listed player has a usable row in every game")
    hard = [c for c in checks if c["name"] not in soft]
    return {
        "passed": all(c["ok"] for c in hard),
        "needs_review": bool(outliers),
        "checks": checks,
        "skipped": list(SKIPPED_CHECKS),
    }
