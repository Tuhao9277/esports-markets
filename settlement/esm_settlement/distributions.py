"""Position-level mean/std for z-scores: same position, same event tier, rolling 90 days, with the two fallbacks of doc 3.2 (previous season, then all positions at 0.8 confidence). Also the 0-100 player rating used in the lineup term.

Everything is "as of the start of the series": a distribution or rating used
for a series only contains games that started before that series did.

Fallback order when fewer than `min_samples` rows are available:
  1 position_tier_90d       same position, same tier, last 90 days
  2 position_prev_season    same position, same tier, the whole previous season
  3 all_positions           same tier, all positions, last 90 days        (confidence 0.8)
  4 all_positions           same tier, all positions, previous season     (confidence 0.8)
  5 all_positions           all tiers, all positions, last 90 days        (confidence 0.8)
If none has enough rows the technical term is 0 and the disclosure says so.

Tiers are pooled across leagues (analysis item 6). Rows marked `rejected` are
left out; `review` rows are real results and stay in.
"""

from __future__ import annotations

import math
from typing import Optional

from . import formulas as f
from .dataset import Dataset, window

METRICS = ("kda", "kp", "dpm", "gpm", "vspm")
DAY = 86400


class _Series:
    """Rows sorted by time with prefix sums, so any window's mean/std is O(log n)."""

    def __init__(self, rows: list[dict]):
        self.ts = [r["ts"] for r in rows]
        self.n = {m: [0] for m in METRICS}
        self.s1 = {m: [0.0] for m in METRICS}
        self.s2 = {m: [0.0] for m in METRICS}
        for r in rows:
            for m in METRICS:
                x = r.get(m)
                self.n[m].append(self.n[m][-1] + (0 if x is None else 1))
                self.s1[m].append(self.s1[m][-1] + (0.0 if x is None else x))
                self.s2[m].append(self.s2[m][-1] + (0.0 if x is None else x * x))

    def stats(self, lo: float, hi: float) -> dict:
        i, j = window(self.ts, lo, hi)
        mean, std = {}, {}
        for m in METRICS:
            n = self.n[m][j] - self.n[m][i]
            if n == 0:
                continue
            mu = (self.s1[m][j] - self.s1[m][i]) / n
            var = max((self.s2[m][j] - self.s2[m][i]) / n - mu * mu, 0.0)
            mean[m], std[m] = mu, math.sqrt(var)
        return {"n": j - i, "mean": mean, "std": std}


class Distributions:
    def __init__(self, data: Dataset, params: dict):
        cfg = params["zscore_distribution"]
        self.window_days = cfg["window_days"]
        self.min_samples = cfg["min_samples"]
        self.fallback_confidence = cfg["fallback_all_positions_confidence"]
        self.weights = params["scoring"]["tech_weights"]
        self.z_clip = params["scoring"]["z_clip"]
        self.min_games = params["assumptions"]["player_rating_min_games"]
        self.default_rating = params["assumptions"]["player_rating_default"]
        self.data = data

        usable = [r for r in data.rows if r.get("validation") != "rejected" and r.get("position") and r.get("tier")]
        usable.sort(key=lambda r: r["ts"])
        groups: dict[tuple, list[dict]] = {}
        for r in usable:
            season = data.season_of(r["tournament"])
            for key in (
                ("pt", r["position"], r["tier"]),
                ("t", r["tier"]),
                ("all",),
                ("pts", r["position"], r["tier"], season),
                ("ts", r["tier"], season),
            ):
                groups.setdefault(key, []).append(r)
        self._series = {key: _Series(rows) for key, rows in groups.items()}
        self._by_position: dict[str, list[dict]] = {}
        for r in usable:
            self._by_position.setdefault(r["position"], []).append(r)
        self._position_ts = {pos: [r["ts"] for r in rows] for pos, rows in self._by_position.items()}
        self._dist_cache: dict[tuple, Optional[dict]] = {}
        self._t_cache: dict[int, tuple] = {}
        self._rating_cache: dict[tuple, dict] = {}

    # -- distributions ----------------------------------------------------------

    def _stats(self, key: tuple, lo: float, hi: float) -> dict:
        series = self._series.get(key)
        return series.stats(lo, hi) if series else {"n": 0, "mean": {}, "std": {}}

    def distribution(self, position: str, tier: str, season: Optional[int], ts: float) -> Optional[dict]:
        """The distribution a game of this position/tier is scored against, as of ts."""
        cache_key = (position, tier, season, ts)
        if cache_key in self._dist_cache:
            return self._dist_cache[cache_key]
        lo = ts - self.window_days * DAY
        inf = float("inf")
        prev = season - 1 if season is not None else None
        candidates = [
            ("position_tier_90d", "same position, same tier, 90 days", 1.0, ("pt", position, tier), lo, ts),
            ("position_prev_season", f"same position, same tier, season {prev}", 1.0, ("pts", position, tier, prev), -inf, ts),
            ("all_positions", "all positions, same tier, 90 days", self.fallback_confidence, ("t", tier), lo, ts),
            ("all_positions", f"all positions, same tier, season {prev}", self.fallback_confidence, ("ts", tier, prev), -inf, ts),
            ("all_positions", "all positions, all tiers, 90 days", self.fallback_confidence, ("all",), lo, ts),
        ]
        result = None
        for source, scope, confidence, key, a, b in candidates:
            if "season" in scope and prev is None:
                continue
            stats = self._stats(key, a, b)
            if stats["n"] >= self.min_samples:
                result = {"source": source, "scope": scope, "n": stats["n"], "confidence": confidence, "mean": stats["mean"], "std": stats["std"]}
                break
        self._dist_cache[cache_key] = result
        return result

    def score_row(self, row: dict) -> tuple[float, dict, Optional[dict], list[str]]:
        """(T, z per metric, distribution, missing metrics) for one player-game row."""
        cached = self._t_cache.get(id(row))
        if cached is not None:
            return cached
        dist = self.distribution(row["position"], row["tier"], self.data.season_of(row["tournament"]), row["series_ts"])
        z: dict[str, Optional[float]] = {}
        for m in METRICS:
            x = row.get(m)
            if dist is None or x is None or m not in dist["mean"]:
                z[m] = None
            else:
                z[m] = f.zscore(x, dist["mean"][m], dist["std"][m], self.z_clip)
        t, missing = f.tech_score(z, self.weights, dist["confidence"] if dist else 1.0)
        result = (t, z, dist, missing)
        self._t_cache[id(row)] = result
        return result

    # -- ratings ----------------------------------------------------------------

    def _position_means(self, position: str, ts: float) -> dict[str, tuple[float, int]]:
        """player_id → (mean T, games) over the 90 days before ts, same position."""
        key = (position, ts)
        if key not in self._rating_cache:
            rows = self._by_position.get(position, [])
            i, j = window(self._position_ts.get(position, []), ts - self.window_days * DAY, ts)
            sums: dict[str, list] = {}
            for r in rows[i:j]:
                if r["series_ts"] >= ts:
                    continue
                acc = sums.setdefault(r["player_id"], [0.0, 0])
                acc[0] += self.score_row(r)[0]
                acc[1] += 1
            self._rating_cache[key] = {pid: (total / n, n) for pid, (total, n) in sums.items()}
        return self._rating_cache[key]

    def rating(self, player_id: str, position: str, ts: float) -> dict:
        """0-100 percentile of the player's 90-day mean T among same-position players with enough games.

        Fewer than `player_rating_min_games` games in the window → the default 50.
        Ties count half (mid-rank), so the percentile of the median player is 50.
        """
        means = self._position_means(position, ts)
        own = means.get(player_id)
        if own is None or own[1] < self.min_games:
            return {"rating": self.default_rating, "games": own[1] if own else 0, "mean_t": own[0] if own else None, "pool": None, "default": True}
        pool = [mean for mean, n in means.values() if n >= self.min_games]
        below = sum(1 for x in pool if x < own[0])
        equal = sum(1 for x in pool if x == own[0])
        return {"rating": 100.0 * (below + 0.5 * equal) / len(pool), "games": own[1], "mean_t": own[0], "pool": len(pool), "default": False}
