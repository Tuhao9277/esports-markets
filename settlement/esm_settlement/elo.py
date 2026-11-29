"""Team Elo, rolled forward game by game over every fetched match (doc 3.2). Output: rating of any team as of any time, plus the mean Elo of a tournament's teams for the opponent-strength term.

Defaults (params.v1.json `assumptions`): every team starts at 1500, K = 24 per
game, no season reset. Regions only meet at international events, so ratings
of different regions are aligned by those games alone.

Choices made here (settings.py): show matches do not move Elo; teams linked by
a rename in Leaguepedia's TeamRenames table share one rating.
"""

from __future__ import annotations

from bisect import bisect_left
from typing import Iterable, Optional

from . import formulas as f
from . import settings


class TeamAliases:
    """Union of team names connected by rename edges."""

    def __init__(self, renames: Iterable[dict] = ()):
        self._parent: dict[str, str] = {}
        if settings.ELO_FOLLOW_RENAMES:
            for edge in renames:
                self._union(edge["original_name"], edge["new_name"])

    def _find(self, name: str) -> str:
        root = name
        while self._parent.get(root, root) != root:
            root = self._parent[root]
        while self._parent.get(name, name) != root:
            self._parent[name], name = root, self._parent[name]
        return root

    def _union(self, a: str, b: str) -> None:
        ra, rb = self._find(a), self._find(b)
        if ra != rb:
            self._parent[ra] = rb

    def canonical(self, name: str) -> str:
        return self._find(name)


class EloBook:
    """Ratings of every team at every point in time.

    Feed games in any order through `build`; lookups are by time, and a rating
    "as of t" only reflects games that started before t.
    """

    def __init__(self, initial: float, k: float, scale: float = 400.0, aliases: Optional[TeamAliases] = None):
        self.initial, self.k, self.scale = initial, k, scale
        self.aliases = aliases or TeamAliases()
        self._times: dict[str, list[int]] = {}
        self._ratings: dict[str, list[float]] = {}
        self._tournament_teams: dict[str, set[str]] = {}
        self.games_used = 0
        self.games_skipped = 0

    @classmethod
    def build(cls, games: Iterable[dict], params: dict, renames: Iterable[dict] = (), schedule_matches: Iterable[dict] = ()) -> "EloBook":
        book = cls(
            params["assumptions"]["elo_initial"],
            params["assumptions"]["elo_k_per_game"],
            params["expectation"]["elo_scale"],
            TeamAliases(renames),
        )
        for game in sorted(games, key=lambda g: (g["ts"], g["game_id"])):
            book._add(game)
        for match in schedule_matches:
            for team in (match["team_a"], match["team_b"]):
                if team:
                    book._tournament_teams.setdefault(match["tournament"], set()).add(book.aliases.canonical(team))
        return book

    def _add(self, game: dict) -> None:
        a, b = self.aliases.canonical(game["team_a"]), self.aliases.canonical(game["team_b"])
        self._tournament_teams.setdefault(game["tournament"], set()).update((a, b))
        winner = self.aliases.canonical(game["winner"]) if game.get("winner") else None
        if game.get("tier") in settings.ELO_EXCLUDED_TIERS or game.get("tier") is None or winner not in (a, b) or a == b:
            self.games_skipped += 1
            return
        ra, rb = self._last(a), self._last(b)
        na, nb = f.elo_update(ra, rb, winner == a, self.k, self.scale)
        for team, rating in ((a, na), (b, nb)):
            self._times.setdefault(team, []).append(game["ts"])
            self._ratings.setdefault(team, []).append(rating)
        self.games_used += 1

    def _last(self, team: str) -> float:
        ratings = self._ratings.get(team)
        return ratings[-1] if ratings else self.initial

    def rating(self, team: str, ts: float) -> float:
        """Rating from games that started strictly before ts."""
        team = self.aliases.canonical(team)
        times = self._times.get(team)
        if not times:
            return self.initial
        i = bisect_left(times, ts)
        return self._ratings[team][i - 1] if i > 0 else self.initial

    def games_before(self, team: str, ts: float) -> int:
        times = self._times.get(self.aliases.canonical(team))
        return bisect_left(times, ts) if times else 0

    def tournament_teams(self, tournament: str) -> list[str]:
        return sorted(self._tournament_teams.get(tournament, ()))

    def tournament_mean(self, tournament: str, ts: float) -> Optional[float]:
        """Mean rating, as of ts, of every team that takes part in the tournament."""
        teams = self._tournament_teams.get(tournament)
        if not teams:
            return None
        return sum(self.rating(t, ts) for t in teams) / len(teams)

    def snapshot(self, ts: float, teams: Optional[Iterable[str]] = None) -> dict[str, float]:
        names = teams if teams is not None else self._ratings.keys()
        return {t: self.rating(t, ts) for t in names}
