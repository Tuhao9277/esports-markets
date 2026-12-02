"""Historical backfill: debut-day IPO at 100 through as_of (pricing-simulation-rules.md).

Overrides the old fixed listing_baseline (2026-01-14). Listing day = first
professional game day in the settlement data (出道日). Daily B/RP follow
formulas.py; prestige / performance shocks from events.py are applied on top.
"""

from __future__ import annotations

import csv
import gzip
import json
import re
from pathlib import Path

from . import formulas as f
from . import tradingday
from .adapters import LeaguepediaAdapter
from .dataset import load_dataset
from .events import (
    combine_day_shocks,
    fetch_player_awards,
    load_impacts,
    parse_awards_wikitext,
    performance_events,
    titles_from_raw,
    write_events,
)
from .ohlc_beautify import beautify_value_days
from .params import load_json, load_params
from .pipeline import Context, ValueEngine, compute_series, money, summary_of
from .store import SettlementStore


def _symbol(code: str) -> dict:
    for sym in load_json("symbols.json")["symbols"]:
        if sym["code"] == code:
            return sym
    raise KeyError(code)


def debut_day(data, player_id: str) -> str:
    """First trading day of the player's earliest finished series with an end time."""
    first = None
    for match in data.series_of_player(player_id):
        if match["status"] != "finished" or match["end_ts"] is None:
            continue
        day, _ = tradingday.session_for_end(match["end_ts"])
        if first is None or day < first:
            first = day
    if first is None:
        raise RuntimeError(f"no finished series for {player_id}; cannot determine debut day")
    return first


def ensure_event_sources(scope_dir: Path, player_id: str, teams: list[str], refresh: bool = False) -> None:
    """Fetch awards + per-team TournamentResults top-2 into raw/ (real Leaguepedia data only)."""
    adapter = LeaguepediaAdapter(Path(scope_dir) / "raw" / "leaguepedia")
    entries = []
    entries.append(fetch_player_awards(adapter, player_id, refresh=refresh))
    for team in teams:
        safe = re.sub(r"[^\w]+", "_", team)[:60]
        team_esc = team.replace('"', '\\"')
        entries.append(
            adapter.fetch_partition(
                "tournament_results",
                safe,
                {
                    "tables": "TournamentResults=TR",
                    "fields": "TR.OverviewPage,TR.Team,TR.Place,TR.Date",
                    "where": f"TR.Team=\"{team_esc}\" AND (TR.Place='1' OR TR.Place='2') AND TR.Date>='2019-01-01'",
                    "order_by": "TR.Date,TR.OverviewPage,TR._ID",
                },
                refresh=refresh,
            )
        )
    # merge into manifest if present
    manifest_path = adapter.raw_dir / "manifest.json"
    if manifest_path.exists():
        with open(manifest_path, encoding="utf-8") as fh:
            manifest = json.load(fh)
        by_key = {(e["dataset"], e["partition"]): e for e in manifest.get("files", [])}
        for e in entries:
            by_key[(e["dataset"], e["partition"])] = e
        manifest["files"] = sorted(by_key.values(), key=lambda e: (e["dataset"], e["partition"]))
        with open(manifest_path, "w", encoding="utf-8") as fh:
            json.dump(manifest, fh, ensure_ascii=False, indent=1)


def _load_awards_text(scope_dir: Path) -> tuple[str, str]:
    path = Path(scope_dir) / "raw" / "leaguepedia" / "player_page" / "individual_awards.json.gz"
    if not path.exists():
        return "", "https://lol.fandom.com"
    with gzip.open(path, "rt", encoding="utf-8") as fh:
        doc = json.load(fh)
    return doc.get("awards_wikitext") or "", f"https://lol.fandom.com/wiki/{doc.get('page', '').replace(' ', '_')}"


def _player_teams_by_tournament(data, player_id: str) -> dict[str, set[str]]:
    """Map tournament OverviewPage (and parent pages) → teams the player appeared for."""
    out: dict[str, set[str]] = {}
    for r in data.rows_by_player.get(player_id, []):
        t, team = r.get("tournament") or "", r.get("team")
        if not t or not team:
            continue
        parts = t.split("/")
        for i in range(1, len(parts) + 1):
            out.setdefault("/".join(parts[:i]), set()).add(team)
    return out


def build_static_events(scope_dir: Path, data, player_id: str, code: str, impacts: dict) -> list[dict]:
    adapter = LeaguepediaAdapter(Path(scope_dir) / "raw" / "leaguepedia")
    events = titles_from_raw(adapter, data.tournaments, code, impacts)
    played = _player_teams_by_tournament(data, player_id)
    events = [
        e for e in events
        if e.get("team") and e["team"] in (played.get(e.get("tournament") or "") or set())
    ]
    awards_text, page_url = _load_awards_text(scope_dir)
    events += parse_awards_wikitext(awards_text, code, impacts, page_url)
    return events


def run_backfill(scope_dir: Path, code: str, as_of: str) -> dict:
    params = load_params("v1")
    symbol = _symbol(code)
    player_id = symbol["source_ids"]["leaguepedia_link"]
    impacts = load_impacts()
    market = load_json("market.json")

    data = load_dataset(scope_dir)
    baseline = debut_day(data, player_id)
    if as_of < baseline:
        raise ValueError(f"as_of {as_of} is before debut day {baseline}")

    teams = sorted({r["team"] for r in data.rows_by_player.get(player_id, []) if r.get("team")})
    ensure_event_sources(scope_dir, player_id, teams)
    # reload adapter-backed titles after fetch
    data = load_dataset(scope_dir)
    ctx = Context(data, params)

    static_events = build_static_events(scope_dir, data, player_id, code, impacts)

    by_day: dict[str, list[tuple[dict, dict]]] = {}
    skipped, delayed = [], []
    for match in data.series_of_player(player_id):
        if match["status"] != "finished" or match["end_ts"] is None:
            skipped.append(
                {
                    "match_id": match["match_id"],
                    "reason": f"status={match['status']}"
                    + ("" if match["end_ts"] is not None else ", no end time"),
                }
            )
            continue
        day, session = tradingday.session_for_end(match["end_ts"])
        if day < baseline or day > as_of:
            continue
        try:
            record = compute_series(ctx, match, player_id, code)
        except Exception as err:
            delayed.append({"match_id": match["match_id"], "reason": str(err)})
            continue
        if record["status"] != "FINALIZING":
            delayed.append(
                {
                    "match_id": match["match_id"],
                    "reason": "validation failed",
                    "failed_checks": [c["name"] for c in record["validation"]["checks"] if not c["ok"]],
                }
            )
            continue
        record["trading_day"], record["rp_session"] = day, session
        by_day.setdefault(day, []).append((match, record))

    static_by_day: dict[str, list[dict]] = {}
    for e in static_events:
        day = e["date"]
        if not (baseline <= day <= as_of):
            continue
        # Prefer the settlement trading day when the title date is the eve of it.
        nxt = tradingday.add_days(day, 1)
        if day not in by_day and nxt in by_day:
            e = {
                **e,
                "date": nxt,
                "note": (e.get("note") or "") + f"; applied on settlement day {nxt} (TournamentResults Date was {day})",
            }
            day = nxt
        static_by_day.setdefault(day, []).append(e)

    engine = ValueEngine(params, params["value"]["ipo_price"], baseline)
    p_close = params["value"]["ipo_price"]
    settlements: list[dict] = []
    value_days: list[dict] = []
    all_events: list[dict] = []
    applied_ids: set[str] = set()
    loss_streak = 0
    days = tradingday.days_between(baseline, as_of)

    for day in days:
        engine.advance_to(day)
        b_open = engine.b_open
        match_ids = []
        day_items = by_day.get(day, [])
        main_items = [(m, r) for m, r in day_items if r["rp_session"] == "main"]
        result_items = [(m, r) for m, r in day_items if r["rp_session"] == "result"]
        day_perf_events: list[dict] = []

        for match, record in main_items:
            own, opp = record["score"].split(":")
            won = int(own) > int(opp)
            loss_streak = 0 if won else loss_streak + 1
            day_perf_events += performance_events(record, impacts, loss_streak)
            record.update(engine.settle(match["match_id"], record["dps_raw"], record["n_eff"]))
            match_ids.append(match["match_id"])
            settlements.append(record)

        rp_main = engine.reference_price(p_close, main_items[-1][1]["tier"] if main_items else None)
        for record in (r for _, r in main_items):
            record["p_close"] = p_close
            record["rp_next"] = f.round_price(
                f.reference_price(record["b_after"], p_close, engine.rho(record["tier"]))
            )

        for match, record in result_items:
            own, opp = record["score"].split(":")
            won = int(own) > int(opp)
            loss_streak = 0 if won else loss_streak + 1
            day_perf_events += performance_events(record, impacts, loss_streak)
            record.update(engine.settle(match["match_id"], record["dps_raw"], record["n_eff"]))
            match_ids.append(match["match_id"])
            settlements.append(record)

        engine.close_day()
        b_after_formula = engine.b

        # Events on top of the formula day (must use apply_external_shock so a later
        # advance_to does not re-close and wipe the prestige move).
        candidates = []
        for e in static_by_day.get(day, []) + day_perf_events:
            if e["event_id"] in applied_ids:
                continue
            candidates.append(e)
            applied_ids.add(e["event_id"])
        combined, applied = combine_day_shocks(candidates, impacts)
        for e in applied:
            e["applied_pct"] = e["pct"]
            all_events.append(e)
        if combined != 0.0:
            engine.apply_external_shock(combined)
        b_close = engine.b

        # Align title dates that fall on the calendar finals date with the
        # trading day of the settlement when they differ (e.g. Worlds ending after midnight UTC).
        # Already handled: shock date from TournamentResults; series day may be next local day.

        rp_result = None
        if result_items:
            rp_result = engine.reference_price(rp_main, result_items[-1][1]["tier"])
            for record in (r for _, r in result_items):
                record["p_close"] = rp_main
                record["rp_next"] = f.round_price(
                    f.reference_price(record["b_after"], rp_main, engine.rho(record["tier"]))
                )
        # Main RP / model OHLC use post-shock B when there is no separate result session,
        # or when result session exists, close follows result RP on shocked B.
        if combined != 0.0 and not result_items:
            rp_main = engine.reference_price(p_close, main_items[-1][1]["tier"] if main_items else None)
        elif combined != 0.0 and result_items:
            rp_result = engine.reference_price(rp_main, result_items[-1][1]["tier"])

        close = rp_result if rp_result is not None else rp_main
        open_, high, low = rp_main, max(rp_main, close), min(rp_main, close)
        value_days.append(
            {
                "code": code,
                "trading_day": day,
                "b_open": b_open,
                "b_close": b_close,
                "b_after_formula": b_after_formula,
                "event_shock_pct": combined,
                "event_ids": [e["event_id"] for e in applied],
                "g": engine.g,
                "mean_reversion": engine.mr,
                "rp_main": rp_main,
                "rp_result": rp_result,
                "open": open_,
                "high": high,
                "low": low,
                "close": close,
                "match_ids": match_ids,
                "simulated": True,
            }
        )
        p_close = close
        for record in (r for _, r in day_items):
            record["status"] = "PUBLISHED"
            record["published_at"] = None

    write_events(Path(scope_dir) / "events", all_events)

    # Soften gap opens / stick OHLC into more natural candles; closes stay put.
    value_days = beautify_value_days(value_days)

    last = value_days[-1]
    listing_rp = last["rp_main"] if last["rp_result"] is None else last["rp_result"]
    stock_defaults = market["stock_defaults"]
    listing = {
        "stock": {
            "code": code,
            "name": symbol["name"],
            "game": symbol["game"],
            "region": symbol["region"],
            "team": symbol["team"],
            "team_short": symbol["team_short"],
            "position": symbol["position"],
            "status": "normal",
            "listed_on": as_of,
            "total_supply": stock_defaults["total_supply"],
            "float_shares": stock_defaults["float_shares"],
            "mm_inventory": stock_defaults["mm_inventory"],
            "ipo_price": stock_defaults["ipo_price"],
            "tick_size": market["orders"]["tick_size"],
            "max_order_qty": market["orders"]["max_order_qty"],
            "position_cap": market["orders"]["position_cap"],
            "limit_pct": market["price_limits_pct"]["normal"],
            "grade": "",
        },
        "initial": {
            "symbol": code,
            "trading_day": as_of,
            "session": "main",
            "b": last["b_close"],
            "rp": money(listing_rp),
            "source": {"kind": "listing", "version": 1},
            "params_version": params["version"],
            "published_at": None,
        },
        "prev_close": money(last["close"]),
        "basis": {
            "listing_baseline": baseline,
            "listing_baseline_rule": "debut_day",
            "config_listing_baseline_was": symbol.get("listing_baseline"),
            "as_of": as_of,
            "b_open_baseline": params["value"]["ipo_price"],
            "b_close": last["b_close"],
            "rp": listing_rp,
            "model_close": last["close"],
            "last_match_day": next((d["trading_day"] for d in reversed(value_days) if d["match_ids"]), None),
            "settlements": len(settlements),
            "value_days": len(value_days),
            "events": len(all_events),
            "simulated": True,
            "note": "Debut-day IPO at 100; formula day + event shocks. Model P path; not exchange closes.",
        },
    }
    if last["match_ids"]:
        last_record = next(r for r in reversed(settlements) if r["match_id"] == last["match_ids"][-1])
        listing["initial"]["settlement"] = summary_of(last_record)
        listing["initial"]["source"] = {
            "kind": "listing",
            "match_id": last_record["match_id"],
            "version": last_record["version"],
        }

    # Key event highlights: every S/A/runner-up, plus the largest performance moves.
    prestige = [e for e in all_events if e["grade"] in ("S", "A") or "runner" in e["shock_key"]]
    heavy = [e for e in all_events if e["grade"] == "N_heavy" and e not in prestige]
    highlights = sorted(prestige, key=lambda e: e["date"]) + sorted(heavy, key=lambda e: (e["date"], -abs(e["pct"])))[:25]

    summary = {
        "code": code,
        "name": symbol["name"],
        "player_id": player_id,
        "listing_baseline": baseline,
        "listing_baseline_rule": "debut_day",
        "as_of": as_of,
        "b": last["b_close"],
        "rp": listing_rp,
        "model_close": last["close"],
        "settlements": len(settlements),
        "value_days": len(value_days),
        "match_days": sum(1 for d in value_days if d["match_ids"]),
        "events": len(all_events),
        "event_highlights": [
            {"date": e["date"], "title": e["title"], "pct": e["pct"], "grade": e["grade"], "shock_key": e["shock_key"]}
            for e in highlights[:40]
        ],
        "skipped_count": len(skipped),
        "delayed": delayed[:20],
        "delayed_count": len(delayed),
        "elo_games_used": ctx.elo.games_used,
        "first_settled_day": next((d["trading_day"] for d in value_days if d["match_ids"]), None),
        "last_settled_day": next((d["trading_day"] for d in reversed(value_days) if d["match_ids"]), None),
        "gaps": {
            "series_in_window": sum(1 for m in data.series_of_player(player_id) if m.get("end_ts") and baseline <= tradingday.session_for_end(m["end_ts"])[0] <= as_of),
            "settled": len(settlements),
            "delayed": len(delayed),
            "csd15": "always null",
            "negative_news": "no independent news URLs found; down moves are performance-triggered and labeled",
            "live_source": "none — delayed settlement only",
        },
    }

    store = SettlementStore(scope_dir)
    store.write_backfill(
        {"code": code, "items": settlements},
        {"code": code, "items": value_days, "simulated": True},
        listing,
        summary,
    )
    _write_value_days_csv(store.dir / "value_days.csv", value_days)
    return summary


def _write_value_days_csv(path: Path, items: list[dict]) -> None:
    columns = [
        "code", "trading_day", "b_open", "b_close", "b_after_formula", "event_shock_pct",
        "g", "mean_reversion", "rp_main", "rp_result", "open", "high", "low", "close",
        "match_ids", "event_ids", "simulated",
    ]
    path.parent.mkdir(parents=True, exist_ok=True)
    with open(path, "w", encoding="utf-8", newline="") as fh:
        writer = csv.writer(fh, lineterminator="\n")
        writer.writerow(columns)
        for row in items:
            writer.writerow(
                [
                    row["code"],
                    row["trading_day"],
                    row["b_open"],
                    row["b_close"],
                    row["b_after_formula"],
                    row["event_shock_pct"],
                    row["g"],
                    row["mean_reversion"],
                    row["rp_main"],
                    "" if row["rp_result"] is None else row["rp_result"],
                    row["open"],
                    row["high"],
                    row["low"],
                    row["close"],
                    "|".join(row["match_ids"]),
                    "|".join(row["event_ids"]),
                    "true",
                ]
            )
