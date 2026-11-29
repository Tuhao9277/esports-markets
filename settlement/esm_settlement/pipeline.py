"""Settlement state machine PREHEAT -> FINALIZING -> VALIDATED -> PUBLISHED, or DELAYED (doc 8.4). Re-entrant; idempotency key match_id + version. Produces SettlementRecord (contracts/schemas/settlement.schema.json).

Three layers:
  compute_series   everything about one series that does not depend on B:
                   expectation, per-game R/T/MPS, S, DPS_raw, n_eff, validation
  ValueEngine      B through a trading day: mean reversion once a day, several
                   series of one day averaged by n_eff, then shrink → g → B
  run_daily        the delayed-settlement job (no live source yet): settle what
                   finished since the last run, publish the next main-session RP

The historical backfill (backfill.py) drives the same two lower layers, so a
backfilled record and a live one are computed by the same code.
"""

from __future__ import annotations

import hashlib
import json
import time
from typing import Callable, Optional

from . import formulas as f
from . import settings, tradingday
from .dataset import Dataset, build_clean, load_dataset
from .distributions import Distributions
from .elo import EloBook
from .expectation import expect
from .params import load_json, load_params
from .store import SettlementStore
from .validation import validate_series

STATUSES = ("PREHEAT", "FINALIZING", "VALIDATED", "PUBLISHED", "DELAYED")


class Delay(Exception):
    """The series cannot be settled yet; trading stays halted (doc 8.4)."""


class Context:
    """Dataset plus everything derived from it once: Elo history and distributions."""

    def __init__(self, data: Dataset, params: dict):
        self.data = data
        self.params = params
        self.elo = EloBook.build(data.games.values(), params, data.renames, data.matches.values())
        self.dist = Distributions(data, params)


def source_block(data: Dataset, match: dict) -> dict:
    return {
        "name": "Leaguepedia",
        "url": settings.LEAGUEPEDIA_URL,
        "license": settings.LEAGUEPEDIA_LICENSE,
        "fetched_at": match.get("fetched_at") or data.fetched_at,
    }


def fingerprint(match: dict, rows: list[dict]) -> str:
    """Hash of every input the record depends on directly; a change means the source corrected the series."""
    payload = {
        "format": match["format"],
        "score": [match["score_a"], match["score_b"]],
        "games": [[g["game_id"], g["winner"], g["duration_min"]] for g in match["games"]],
        "rows": [[r["game_id"], r["win"], r["kills"], r["deaths"], r["assists"], r["team_kills"], r["gold"], r["damage_to_champions"], r["vision_score"]] for r in rows],
    }
    return hashlib.sha256(json.dumps(payload, sort_keys=True).encode()).hexdigest()[:16]


def compute_series(ctx: Context, match: dict, player_id: str, player_code: str, version: int = 1) -> dict:
    """The B-independent part of a SettlementRecord. Status FINALIZING if the checks pass, else DELAYED.

    A series that is still being played (not decided yet) comes back as
    PREHEAT with the games on record scored, which is the doc's "边打边算".
    """
    params = ctx.params
    scoring = params["scoring"]
    rows = sorted(
        (r for r in ctx.data.rows_by_player.get(player_id, []) if r["match_id"] == match["match_id"]),
        key=lambda r: (r["game_no"] if r["game_no"] is not None else 99, r["ts"]),
    )
    if not rows:
        raise Delay(f"{player_id} has no rows in {match['match_id']}")
    if match.get("tier") is None:
        raise Delay(f"tournament {match['tournament']} has no event tier")
    if match.get("format") not in f.WINS_NEEDED:
        raise Delay(f"unknown format for {match['match_id']}")

    team = rows[0]["team"]
    opponent = match["team_b"] if team == match["team_a"] else match["team_a"]
    own_score = match["score_a"] if team == match["team_a"] else match["score_b"]
    opp_score = match["score_b"] if team == match["team_a"] else match["score_a"]
    wins_needed = f.WINS_NEEDED[match["format"]]

    blocks = expect(ctx.data, ctx.elo, ctx.dist, params, match, team)
    ps = blocks["expectation"]["p_series"]
    omegas_by_game = dict(
        zip(
            (g["game_id"] for g in match["games"]),
            f.game_weights(len(match["games"]), wins_needed, scoring["game_weight"]["normal"], scoring["game_weight"]["decider"]),
        )
    )

    games, mps_values, omegas = [], [], []
    for row in rows:
        game = ctx.data.games[row["game_id"]]
        t, z, dist, missing = ctx.dist.score_row(row)
        r_value = f.surprise(row["win"], ps)
        mps = f.mps(r_value, t, scoring["alpha"])
        omega = omegas_by_game.get(row["game_id"], scoring["game_weight"]["normal"])
        games.append(
            {
                "game_id": row["game_id"],
                "game_no": game["game_no"],
                "result": "win" if row["win"] else "loss",
                "decider": omega != scoring["game_weight"]["normal"],
                "omega": omega,
                "R": r_value,
                "champion": row["champion"],
                "duration_min": row["duration_min"],
                "stats": {k: row.get(k) for k in ("kills", "deaths", "assists", "kda", "kp", "dpm", "gpm", "vspm", "csd15")},
                "z": z,
                "distribution": (
                    {k: dist[k] for k in ("source", "scope", "n", "confidence", "mean", "std")} if dist else None
                ),
                "missing": missing,
                "T": t,
                "mps": mps,
                "validation": row.get("validation"),
            }
        )
        mps_values.append(mps)
        omegas.append(omega)

    tier = match["tier"]
    level = params["event_tier_weight"][tier]
    s = f.series_score(mps_values, omegas)
    raw = f.dps_raw_series(s, level, blocks["expectation"]["icf"], blocks["opp_strength"]["O"])
    checks = validate_series(match, ctx.data.rows_by_game, player_id)
    decided = match["status"] == "finished" and match.get("winner") is not None
    if not decided:
        status = "PREHEAT"
    else:
        status = "FINALIZING" if checks["passed"] else "DELAYED"

    return {
        "match_id": match["match_id"],
        "version": version,
        "player_code": player_code,
        "params_version": params["version"],
        "status": status,
        "trading_day": None,
        "rp_session": None,
        "league": match.get("league"),
        "tournament": match["tournament"],
        "tier": tier,
        "L": level,
        "format": match["format"],
        "team": team,
        "opponent": opponent,
        "score": f"{own_score}:{opp_score}",
        "start_time": match["start_ts"] * 1000 if match["start_ts"] is not None else None,
        "end_time": int(match["end_ts"] * 1000) if match["end_ts"] is not None else None,
        "expectation": blocks["expectation"],
        "opp_strength": blocks["opp_strength"],
        "games": games,
        "S": s,
        "dps_raw": raw,
        "n_eff": sum(omegas),
        "data_source": source_block(ctx.data, match),
        "validation": checks,
        "input_fingerprint": fingerprint(match, rows),
        "published_at": None,
    }


class ValueEngine:
    """B through trading days (doc 3.4, 3.6, 3.7).

    One trading day:  B_close = B_open × (1 + g + mr),  mr = −η ln(B_open / B_ref).
    g is 0 on a day without a series. Several series on one day are combined
    by n_eff-weighted mean of DPS_raw, shrunk with the day's total n_eff, and
    mapped to one g; they are never added.
    """

    def __init__(self, params: dict, b: float, day: str, series: Optional[list[dict]] = None, b_open: Optional[float] = None):
        self.scoring, self.value = params["scoring"], params["value"]
        self.day = day
        self.b_open = b if b_open is None else b_open
        self.b = b
        self.series = list(series or [])
        self.mr = f.mean_reversion(self.b_open, self.value["eta"], self.value["b_ref"])
        self.g = 0.0
        self._closed = False
        if self.series:
            self._combine()

    def _combine(self) -> dict:
        raws = [s["dps_raw"] for s in self.series]
        n_effs = [s["n_eff"] for s in self.series]
        raw_day = f.dps_raw_day(raws, n_effs)
        n_day = sum(n_effs)
        dps = f.shrink(raw_day, n_day, self.scoring["k0"], self.scoring["dps_clip"])
        self.g = f.growth(dps, self.value["l_max"], self.value["kappa"])
        return {"dps_raw": raw_day, "n_eff": n_day, "dps": dps, "g": self.g}

    def settle(self, match_id: str, dps_raw: float, n_eff: float) -> dict:
        """Adds one series to the open day and moves B. Returns the value fields of the record."""
        if self._closed:
            raise RuntimeError(f"day {self.day} already closed")
        b_before = self.b
        self.series.append({"match_id": match_id, "dps_raw": dps_raw, "n_eff": n_eff})
        day = self._combine()
        self.b = self.b_open * (1.0 + self.g + self.mr)
        return {
            "dps": day["dps"],
            "g": day["g"],
            "mean_reversion": self.mr,
            "b_before": b_before,
            "b_after": self.b,
            "day": {"trading_day": self.day, "b_open": self.b_open, "series": list(self.series), **day},
        }

    def close_day(self) -> float:
        """Idempotent. Mean reversion alone applies only once when there was no series."""
        if not self._closed:
            if not self.series:
                self.b = self.b_open * (1.0 + self.mr)
            self._closed = True
        return self.b

    def apply_external_shock(self, pct: float) -> float:
        """Multiply B after the formula day has been closed (prestige / performance events)."""
        if not self._closed:
            self.close_day()
        self.b = self.b * (1.0 + pct)
        return self.b

    def open_day(self, day: str) -> None:
        self.day, self.b_open, self.series, self.g = day, self.b, [], 0.0
        self.mr = f.mean_reversion(self.b_open, self.value["eta"], self.value["b_ref"])
        self._closed = False

    def advance_to(self, day: str) -> None:
        if day < self.day:
            raise ValueError(f"cannot move back from {self.day} to {day}")
        while self.day < day:
            self.close_day()
            self.open_day(tradingday.add_days(self.day, 1))

    def rho(self, tier: Optional[str] = None) -> float:
        return self.value["rho_worlds"] if tier == "worlds" else self.value["rho"]

    def reference_price(self, p_close: float, tier: Optional[str] = None) -> float:
        return f.round_price(f.reference_price(self.b, p_close, self.rho(tier)))

    def dump(self) -> dict:
        return {"day": self.day, "b_open": self.b_open, "b": self.b, "series": self.series, "closed": self._closed}


def money(x: float) -> str:
    return f"{f.round_price(x):.2f}"


def summary_of(record: dict) -> dict:
    """SettlementSummary of contracts/openapi.yaml."""
    return {
        "match_id": record["match_id"],
        "version": record["version"],
        "opponent": record["opponent"],
        "score": record["score"],
        "p_series": record["expectation"]["p_series"],
        "dps": record["dps"],
        "g": record["g"],
        "b_before": record["b_before"],
        "b_after": record["b_after"],
    }


def exchange_match(ctx: Context, match: dict, symbols_by_team: dict[str, list[str]]) -> dict:
    """Match of contracts/openapi.yaml for PUT /internal/v1/matches/{id}."""
    body = {
        "id": match["match_id"],
        "league": match.get("league") or "",
        "tier": match["tier"],
        "format": match["format"],
        "start_time": match["start_ts"] * 1000,
        "status": match["status"],
        "team_a": match["team_a"],
        "team_b": match["team_b"],
        "symbols": sorted(set(symbols_by_team.get(match["team_a"], []) + symbols_by_team.get(match["team_b"], []))),
        "score": f"{match['score_a']}:{match['score_b']}",
    }
    if match["end_ts"] is not None:
        body["end_time"] = int(match["end_ts"] * 1000)
    blocks = expect(ctx.data, ctx.elo, ctx.dist, ctx.params, match, match["team_a"])
    body["p_series_a"] = blocks["expectation"]["p_series"]
    return body


def _symbol(code: str) -> dict:
    for sym in load_json("symbols.json")["symbols"]:
        if sym["code"] == code:
            return sym
    raise KeyError(code)


def run_daily(
    scope_dir,
    code: str,
    client,
    trading_day: str,
    refresh: bool = True,
    now: Callable[[], float] = time.time,
    adapter=None,
) -> dict:
    """Delayed settlement for one trading day (doc 8.6: no L1 source → the next main session carries the result).

    Run before 09:15 Asia/Shanghai. Steps, all re-entrant:
      1 refresh the source data (optional) and rebuild the clean files
      2 PUT the schedule and results of the listed player's team to the exchange
      3 settle every series that finished since the last run and is not settled yet
      4 on a failed check or an unapproved outlier: record DELAYED, POST a data_delay halt, publish nothing
      5 otherwise read the last close from the exchange and POST the main-session RP
        (source.kind = settlement when a series was settled, else daily_roll)
    Nothing is persisted until the exchange has accepted the RP, so a failed run can simply be repeated.
    """
    params = load_params("v1")
    symbol = _symbol(code)
    player_id = symbol["source_ids"]["leaguepedia_link"]
    store = SettlementStore(scope_dir)

    if refresh:
        from .adapters import LeaguepediaAdapter

        adapter = adapter or LeaguepediaAdapter(scope_dir / "raw" / "leaguepedia")
        month = tradingday.add_days(trading_day, -45)[:7]
        until = tradingday.add_days(trading_day, 1)
        adapter.fetch_all(player_id, until, refresh_from=month)
        build_clean(scope_dir, load_json("symbols.json")["symbols"])

    ctx = Context(load_dataset(scope_dir), params)
    state = store.state().get(code)
    if state is None:
        listing = store.listing()
        if listing is None:
            raise RuntimeError("no listing.json; run the backfill first")
        state = {
            "engine": {"day": listing["initial"]["trading_day"], "b_open": listing["initial"]["b"], "b": listing["initial"]["b"], "series": []},
            "settled": {r["match_id"]: {"version": r["version"], "fingerprint": r.get("input_fingerprint")} for r in store.backfill_settlements()},
            "published": {},
            "halt_id": None,
        }
    if trading_day in state["published"]:
        # Already published for this day: resend the identical payload (idempotent on the exchange side).
        client.post_reference_prices(state["published"][trading_day])
        return {"trading_day": trading_day, "status": "already_published", "items": state["published"][trading_day]}

    eng = state["engine"]
    engine = ValueEngine(params, eng["b"], eng["day"], eng["series"], eng["b_open"])
    engine.advance_to(trading_day)

    # 2 schedule
    team = symbol["team"]
    now_ts = now()
    synced = 0
    for match in ctx.data.matches.values():
        if team not in (match["team_a"], match["team_b"]) or match["start_ts"] is None:
            continue
        if not (now_ts - 3 * 86400 <= match["start_ts"] <= now_ts + 30 * 86400):
            continue
        if match.get("tier") is None or match.get("format") not in f.WINS_NEEDED:
            continue
        client.put_match(exchange_match(ctx, match, {team: [code]}))
        synced += 1

    # 3 settle — only series that finished on or after the listing baseline and
    # whose natural trading day is on or before the day being published. Everything
    # before the baseline was already priced into the listing B via the backfill.
    approved = store.approved_reviews()
    live_records = store.live_settlements()
    new_records, delayed = [], []
    # Prefer the backfill's debut-day baseline; fall back to config for older runs.
    listing_doc = store.listing() or {}
    baseline = (listing_doc.get("basis") or {}).get("listing_baseline") or symbol["listing_baseline"]
    for match in ctx.data.series_of_player(player_id):
        if match["match_id"] in state["settled"] or match["status"] != "finished":
            continue
        if match["end_ts"] is None or match["end_ts"] >= now_ts:
            continue
        natural_day, natural_session = tradingday.session_for_end(match["end_ts"])
        if natural_day < baseline or natural_day > trading_day:
            continue
        try:
            record = compute_series(ctx, match, player_id, code)
        except Delay as err:
            delayed.append({"match_id": match["match_id"], "reason": str(err)})
            continue
        record["trading_day"], record["rp_session"] = trading_day, "main"
        record["delayed_settlement"] = True
        record["natural_trading_day"], record["natural_session"] = natural_day, natural_session
        if record["status"] != "FINALIZING":
            delayed.append({"match_id": match["match_id"], "reason": "validation failed", "record": record})
            continue
        if record["validation"]["needs_review"] and match["match_id"] not in approved:
            record["status"] = "DELAYED"
            delayed.append({"match_id": match["match_id"], "reason": "outlier held for manual review", "record": record})
            continue
        record.update(engine.settle(match["match_id"], record["dps_raw"], record["n_eff"]))
        record["status"] = "VALIDATED"
        new_records.append(record)

    # Source corrections of already settled series are detected and reported; re-pricing them
    # (source.kind = correction) is not automated yet.
    corrections = []
    for match in ctx.data.series_of_player(player_id):
        known = state["settled"].get(match["match_id"])
        if not known or not known.get("fingerprint") or match["end_ts"] is None or match["end_ts"] < now_ts - 60 * 86400:
            continue
        rows = [r for r in ctx.data.rows_by_player[player_id] if r["match_id"] == match["match_id"]]
        rows.sort(key=lambda r: (r["game_no"] if r["game_no"] is not None else 99, r["ts"]))
        if fingerprint(match, rows) != known["fingerprint"]:
            corrections.append(match["match_id"])

    # 4 delayed → halt, publish nothing
    if delayed:
        for item in delayed:
            if "record" in item:
                item["record"]["status"] = "DELAYED"
                live_records = [r for r in live_records if not (r["match_id"] == item["match_id"] and r["status"] == "DELAYED")]
                live_records.append(item["record"])
        store.save_live_settlements(live_records)
        detail = "; ".join(f"{d['match_id']}: {d['reason']}" for d in delayed)
        halt = client.post_halt({"scope": "symbol", "symbol": code, "reason": "data_delay", "detail": detail[:500]})
        state["halt_id"] = (halt or {}).get("id") or state.get("halt_id")
        all_state = store.state()
        all_state[code] = state
        store.save_state(all_state)
        return {"trading_day": trading_day, "status": "delayed", "delayed": [{k: v for k, v in d.items() if k != "record"} for d in delayed], "matches_synced": synced, "corrections_detected": corrections}

    # 5 publish
    close = client.get_close(code)
    p_close = float(close["close"])
    last = new_records[-1] if new_records else None
    rp = engine.reference_price(p_close, last["tier"] if last else None)
    published_at = int(now_ts * 1000)
    item = {
        "symbol": code,
        "trading_day": trading_day,
        "session": "main",
        "b": engine.b,
        "rp": money(rp),
        "source": {"kind": "settlement", "match_id": last["match_id"], "version": last["version"]} if last else {"kind": "daily_roll", "version": 1},
        "params_version": params["version"],
        "published_at": published_at,
    }
    for record in new_records:
        record["p_close"] = p_close
        record["rp_next"] = f.round_price(f.reference_price(record["b_after"], p_close, engine.rho(record["tier"])))
    if last:
        item["settlement"] = summary_of(last)
    client.post_reference_prices([item])
    if state.get("halt_id"):
        client.resume_halt(state["halt_id"])
        state["halt_id"] = None

    for record in new_records:
        record["status"] = "PUBLISHED"
        record["published_at"] = published_at
        state["settled"][record["match_id"]] = {"version": record["version"], "fingerprint": record["input_fingerprint"]}
    live_records = [r for r in live_records if not (r["status"] == "DELAYED" and r["match_id"] in state["settled"])]
    store.save_live_settlements(live_records + new_records)
    state["engine"] = engine.dump()
    state["published"][trading_day] = [item]
    all_state = store.state()
    all_state[code] = state
    store.save_state(all_state)
    return {
        "trading_day": trading_day,
        "status": "published",
        "items": [item],
        "settled": [r["match_id"] for r in new_records],
        "matches_synced": synced,
        "p_close": p_close,
        "corrections_detected": corrections,
    }
