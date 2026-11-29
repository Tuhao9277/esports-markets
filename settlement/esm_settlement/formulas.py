"""Chapter 3 of the requirements doc as pure functions.

Every published number must be reproducible from these functions plus
config/params.vN.json. No I/O, no state, no randomness. The doc's worked
examples (3.3 and 3.9) are pinned in tests/test_formulas.py.
"""

from __future__ import annotations

import math
from typing import Mapping, Optional, Sequence

WINS_NEEDED = {"BO1": 1, "BO3": 2, "BO5": 3}


def clip(x: float, lo: float, hi: float) -> float:
    return max(lo, min(hi, x))


# --- expectation (3.2, 3.3) -------------------------------------------------


def strength_delta(
    elo_team: float,
    elo_opp: float,
    lineup_advantage: float,
    rank_advantage: float,
    beta: float,
    gamma: float,
) -> float:
    """Δ = (Elo_team − Elo_opp) + β·A + γ·rank_advantage.

    rank_advantage is (opponent rank − own rank), so a better-placed team
    gets a positive term. The doc writes Rank_self − Rank_opp but describes
    rank as a strength prior; see docs/bin-requirements-analysis.md.
    """
    return (elo_team - elo_opp) + beta * lineup_advantage + gamma * rank_advantage


def lineup_advantage(
    self_ratings: Mapping[str, float],
    opp_ratings: Mapping[str, float],
    position_weights: Mapping[str, float],
) -> float:
    """A = Σ_pos w_pos (P_self,pos − P_opp,pos)."""
    return sum(w * (self_ratings[pos] - opp_ratings[pos]) for pos, w in position_weights.items())


def p_game(delta: float, scale: float = 400.0) -> float:
    return 1.0 / (1.0 + 10.0 ** (-delta / scale))


def p_series(p: float, wins_needed: int) -> float:
    """Probability of winning a best-of-(2n−1) given per-game probability p."""
    n = wins_needed
    total = 2 * n - 1
    return sum(math.comb(total, k) * p**k * (1.0 - p) ** (total - k) for k in range(n, total + 1))


def icf(p: float) -> float:
    """Information content factor 4p(1−p), with p the series win probability."""
    return 4.0 * p * (1.0 - p)


def is_low_info(p: float, high: float = 0.85, low: float = 0.15) -> bool:
    return p >= high or p <= low


# --- per-game score (3.2, 3.3) ----------------------------------------------


def surprise(win: bool, p_series_value: float) -> float:
    """R: 1 − p for a win, −p for a loss, so E[R] = 0."""
    return (1.0 - p_series_value) if win else -p_series_value


def kda(kills: int, deaths: int, assists: int) -> float:
    return (kills + assists) / max(deaths, 1)


def zscore(x: float, mean: float, std: float, z_clip: float = 3.0) -> float:
    if std <= 0:
        return 0.0
    return clip((x - mean) / std, -z_clip, z_clip)


def tech_score(
    z: Mapping[str, Optional[float]],
    weights: Mapping[str, float],
    confidence: float = 1.0,
) -> tuple[float, list[str]]:
    """T = Σ w_j z_j × confidence.

    A metric whose z is None is missing from the data source; its weight is
    spread over the remaining metrics in proportion, and its name is returned
    so the disclosure can say so.
    """
    present = {k: w for k, w in weights.items() if z.get(k) is not None}
    missing = sorted(k for k in weights if k not in present)
    total = sum(present.values())
    if total <= 0:
        return 0.0, missing
    t = sum(w / total * z[k] for k, w in present.items())
    return t * confidence, missing


def mps(r: float, t: float, alpha: float) -> float:
    return alpha * r + (1.0 - alpha) * t


# --- series and day (3.4–3.6) -----------------------------------------------


def game_weights(n_games: int, wins_needed: int, normal: float = 1.0, decider: float = 1.2) -> list[float]:
    """ω per game. Only a game played at full series length is a decider."""
    weights = [normal] * n_games
    if wins_needed > 1 and n_games == 2 * wins_needed - 1:
        weights[-1] = decider
    return weights


def series_score(mps_values: Sequence[float], omegas: Sequence[float]) -> float:
    return sum(w * m for w, m in zip(omegas, mps_values)) / sum(omegas)


def opp_strength(elo_opp: float, elo_league: float, theta: float) -> float:
    return (elo_opp / elo_league) ** theta


def dps_raw_series(s: float, tier_weight: float, icf_value: float, o: float) -> float:
    """DPS_raw = S · L · ICF · O for one series (3.3, 3.9)."""
    return s * tier_weight * icf_value * o


def dps_raw_day(series_raw: Sequence[float], series_n_eff: Sequence[float]) -> float:
    """Several series on one day are averaged, never added (3.4)."""
    return sum(n * r for r, n in zip(series_raw, series_n_eff)) / sum(series_n_eff)


def shrink(dps_raw: float, n_eff: float, k0: float, dps_clip: float = 1.0) -> float:
    return clip(dps_raw * n_eff / (n_eff + k0), -dps_clip, dps_clip)


# --- value and reference price (3.7) ----------------------------------------


def growth(dps: float, l_max: float, kappa: float) -> float:
    return l_max * math.tanh(kappa * dps)


def mean_reversion(b: float, eta: float, b_ref: float) -> float:
    return -eta * math.log(b / b_ref)


def next_b(b: float, g: float, eta: float, b_ref: float) -> float:
    return b * (1.0 + g + mean_reversion(b, eta, b_ref))


def reference_price(b_next: float, p_close: float, rho: float) -> float:
    """RP = B^(1−ρ) · P^ρ, unrounded. Round to the tick when publishing."""
    return b_next ** (1.0 - rho) * p_close**rho


def round_price(x: float) -> float:
    """Round half up to 0.01."""
    return math.floor(x * 100.0 + 0.5) / 100.0


# --- Elo (assumption: standard logistic Elo updated per game) ----------------


def elo_update(elo_a: float, elo_b: float, a_won: bool, k: float, scale: float = 400.0) -> tuple[float, float]:
    expected_a = p_game(elo_a - elo_b, scale)
    change = k * ((1.0 if a_won else 0.0) - expected_a)
    return elo_a + change, elo_b - change
