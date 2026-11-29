"""Pre-match expectation for a series from data known before it starts: Elo, lineup advantage A, standings rank, then p_game, p_series, ICF (doc 3.3).

Inputs, all as of the first game's start time:
  Elo       EloBook.rating for both teams
  lineup    the five players each side fielded in game 1, rated 0-100 by Distributions.rating
  rank      league-stage standings recomputed from results (the source has no historical standings)
"""

from __future__ import annotations

from typing import Optional

from . import formulas as f
from . import settings
from .dataset import Dataset
from .distributions import Distributions
from .elo import EloBook
from .validation import POSITIONS


def standings(data: Dataset, tournament: str, ts: float, aliases=None) -> dict[str, dict]:
    """team → {rank, series_w, series_l, game_w, game_l} from series of this tournament that ended before ts.

    Order: series win rate, series wins, game difference. Teams equal on all
    three share a rank (1, 2, 2, 4). A team with no finished series is absent.
    """
    table: dict[str, dict] = {}
    for m in data.matches.values():
        if m["tournament"] != tournament or m["status"] != "finished" or not m.get("winner"):
            continue
        end = m["end_ts"] if m["end_ts"] is not None else m["start_ts"]
        if end is None or end >= ts:
            continue
        for team, own, other in ((m["team_a"], m["score_a"], m["score_b"]), (m["team_b"], m["score_b"], m["score_a"])):
            row = table.setdefault(team, {"series_w": 0, "series_l": 0, "game_w": 0, "game_l": 0})
            row["series_w" if m["winner"] == team else "series_l"] += 1
            row["game_w"] += own or 0
            row["game_l"] += other or 0

    def key(row: dict) -> tuple:
        played = row["series_w"] + row["series_l"]
        return (row["series_w"] / played, row["series_w"], row["game_w"] - row["game_l"])

    ordered = sorted(table.items(), key=lambda kv: key(kv[1]), reverse=True)
    for i, (team, row) in enumerate(ordered):
        if i > 0 and key(row) == key(ordered[i - 1][1]):
            row["rank"] = ordered[i - 1][1]["rank"]
        else:
            row["rank"] = i + 1
    return table


def lineups(data: Dataset, match: dict) -> dict[str, dict[str, dict]]:
    """team → position → player row, taken from the first game on record."""
    out: dict[str, dict[str, dict]] = {match["team_a"]: {}, match["team_b"]: {}}
    if not match["games"]:
        return out
    for row in data.rows_by_game.get(match["games"][0]["game_id"], []):
        if row["team"] in out and row["position"]:
            out[row["team"]][row["position"]] = row
    return out


def expect(data: Dataset, elo: EloBook, dist: Distributions, params: dict, match: dict, team: str) -> dict:
    """The `expectation` and `opp_strength` blocks of a settlement record, from `team`'s side."""
    cfg = params["expectation"]
    opponent = match["team_b"] if team == match["team_a"] else match["team_a"]
    ts = match["start_ts"]
    elo_team, elo_opp = elo.rating(team, ts), elo.rating(opponent, ts)

    sides = lineups(data, match)
    weights = cfg["position_weights"]
    lineup, self_ratings, opp_ratings, notes = [], {}, {}, []
    for pos in POSITIONS:
        own, opp = sides.get(team, {}).get(pos), sides.get(opponent, {}).get(pos)
        entry = {"position": pos, "weight": weights[pos]}
        for prefix, row, target in (("self", own, self_ratings), ("opp", opp, opp_ratings)):
            if row is None:
                rating = {"rating": dist.default_rating, "games": 0, "default": True}
                notes.append(f"{pos}: no {prefix} player on record, rated {dist.default_rating:g}")
                entry[f"{prefix}_player"] = None
            else:
                rating = dist.rating(row["player_id"], pos, ts)
                entry[f"{prefix}_player"] = row["player_name"]
            entry[f"{prefix}_rating"] = rating["rating"]
            entry[f"{prefix}_games_90d"] = rating["games"]
            entry[f"{prefix}_default"] = rating["default"]
            target[pos] = rating["rating"]
        lineup.append(entry)
    a = f.lineup_advantage(self_ratings, opp_ratings, weights)

    rank_self = rank_opp = None
    rank_term = 0.0
    if match.get("tier") in settings.RANK_TIERS:
        table = standings(data, match["tournament"], ts)
        if team in table and opponent in table:
            rank_self, rank_opp = table[team]["rank"], table[opponent]["rank"]
            rank_term = cfg["gamma"] * (rank_opp - rank_self)

    delta = f.strength_delta(elo_team, elo_opp, a, (rank_opp - rank_self) if rank_self is not None else 0.0, cfg["beta"], cfg["gamma"])
    pg = f.p_game(delta, cfg["elo_scale"])
    wins_needed = f.WINS_NEEDED[match["format"]]
    ps = f.p_series(pg, wins_needed)

    elo_league = elo.tournament_mean(match["tournament"], ts)
    if elo_league is None:
        elo_league = elo.initial
    o = f.opp_strength(elo_opp, elo_league, params["scoring"]["theta"])

    return {
        "expectation": {
            "elo_team": elo_team,
            "elo_opp": elo_opp,
            "lineup": lineup,
            "A": a,
            "beta_A": cfg["beta"] * a,
            "rank_self": rank_self,
            "rank_opp": rank_opp,
            "rank_term": rank_term,
            "delta": delta,
            "p_game": pg,
            "p_series": ps,
            "icf": f.icf(ps),
            "low_info": f.is_low_info(ps, cfg["lopsided_high"], cfg["lopsided_low"]),
            "notes": notes,
        },
        "opp_strength": {
            "elo_opp": elo_opp,
            "elo_league": elo_league,
            "league_teams": len(elo.tournament_teams(match["tournament"])),
            "O": o,
        },
    }
