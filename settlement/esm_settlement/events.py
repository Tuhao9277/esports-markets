"""Prestige / performance price shocks on top of the formula day (pricing-simulation-rules.md).

Positive shocks come from Leaguepedia TournamentResults (titles) and the
player page Individual Awards section. Negative shocks are performance-based
unless a news URL is supplied; invented headlines are never used.
"""

from __future__ import annotations

import csv
import json
import re
from pathlib import Path
from typing import Iterable, Optional

from . import tradingday
from .adapters import LeaguepediaAdapter, utc_now_iso
from .params import REPO_ROOT

EVENT_COLUMNS = [
    "event_id", "date", "player_code", "type", "grade", "shock_key", "pct",
    "title", "match_id", "tournament", "source_name", "source_url", "evidence",
    "has_independent_news", "note",
]


def load_impacts() -> dict:
    path = Path(__file__).with_name("event_impacts.json")
    with open(path, encoding="utf-8") as fh:
        return json.load(fh)


def _shock(impacts: dict, key: str) -> dict:
    row = impacts["shocks"][key]
    return {"shock_key": key, "pct": row["pct"], "grade": row["grade"], "label": row["label"]}


# --- fetch awards / titles into raw -------------------------------------------


def fetch_player_awards(adapter: LeaguepediaAdapter, player_link: str, refresh: bool = False) -> dict:
    """Parse the Individual Awards section of the player page; keep the raw wikitext."""
    import gzip
    import hashlib
    import urllib.parse

    partition = "individual_awards"
    path = adapter.raw_dir / "player_page" / f"{partition}.json.gz"

    def _entry(doc: dict) -> dict:
        return {
            "dataset": "player_page",
            "partition": partition,
            "file": str(path.relative_to(adapter.raw_dir)),
            "rows": 1 if doc.get("awards_wikitext") else 0,
            "pages": 1,
            "fetched_from": doc.get("fetched_at"),
            "fetched_to": doc.get("fetched_at"),
            "sha256": hashlib.sha256(path.read_bytes()).hexdigest(),
            "query": {"page": player_link, "section": "Individual Awards"},
        }

    if path.exists() and not refresh:
        with gzip.open(path, "rt", encoding="utf-8") as fh:
            return _entry(json.load(fh))

    params = urllib.parse.urlencode(
        {"action": "parse", "format": "json", "page": player_link, "prop": "wikitext|sections"}
    )
    url = adapter.client.endpoint + "?" + params
    body = adapter.client._opener(url, {"User-Agent": adapter.client.user_agent, "Accept": "application/json"})
    adapter.client.requests_made += 1
    data = json.loads(body)
    sections = data.get("parse", {}).get("sections", [])
    awards_idx = next((s["index"] for s in sections if "Individual Awards" in (s.get("line") or "")), None)
    awards_text = ""
    if awards_idx is not None:
        params2 = urllib.parse.urlencode(
            {"action": "parse", "format": "json", "page": player_link, "prop": "wikitext", "section": str(awards_idx)}
        )
        url2 = adapter.client.endpoint + "?" + params2
        if adapter.client._last_request is not None:
            wait = adapter.client.min_interval - (adapter.client._monotonic() - adapter.client._last_request)
            if wait > 0:
                adapter.client._sleep(wait)
        adapter.client._last_request = adapter.client._monotonic()
        body2 = adapter.client._opener(url2, {"User-Agent": adapter.client.user_agent, "Accept": "application/json"})
        adapter.client.requests_made += 1
        awards_text = json.loads(body2).get("parse", {}).get("wikitext", {}).get("*", "")

    doc = {
        "source": "Leaguepedia",
        "license": "CC BY-SA 3.0",
        "page": player_link,
        "fetched_at": utc_now_iso(),
        "url": url,
        "awards_section_index": awards_idx,
        "awards_wikitext": awards_text,
        "sections": sections,
    }
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_suffix(".tmp")
    with gzip.open(tmp, "wt", encoding="utf-8") as fh:
        json.dump(doc, fh, ensure_ascii=False)
    tmp.replace(path)
    return _entry(doc)


def fetch_titles(adapter: LeaguepediaAdapter, player_link: str, refresh: bool = False) -> dict:
    """TournamentResults rows where the player's team finished 1st or 2nd at an event he played."""
    link = player_link.replace('"', '\\"')
    query = {
        "tables": "TournamentResults=TR,ScoreboardPlayers=SP",
        "join_on": "TR.OverviewPage=SP.OverviewPage",
        "fields": "TR.OverviewPage,TR.Team,TR.Place,TR.Date",
        "where": f"SP.Link=\"{link}\" AND (TR.Place='1' OR TR.Place='2') AND TR.Team=SP.Team",
        "group_by": "TR.OverviewPage,TR.Team,TR.Place,TR.Date",
        "order_by": "TR.Date,TR.OverviewPage",
    }
    # Also pull parent Worlds page results (OverviewPage may be the parent, not Main Event).
    return adapter.fetch_partition("tournament_results", "player_top2", query, refresh=refresh)


# --- parse awards -------------------------------------------------------------


_AWARD_PATTERNS = [
    (r"First Stand Finals MVP[^\n]*\((\d{4})\)", "A_finals_mvp", "First Stand Finals MVP"),
    (r"Worlds Finals MVP[^\n]*\((\d{4})\)", "S_worlds_fmvp", "Worlds Finals MVP"),
    (r"World Championship Finals MVP[^\n]*\((\d{4})\)", "S_worlds_fmvp", "Worlds Finals MVP"),
    (r"LPL Finals MVP x(\d+)[^\n]*\(([^)]+)\)", "A_finals_mvp", "LPL Finals MVP"),
    (r"LPL 1st All-Pro Team x(\d+)[^\n]*\(([^)]+)\)", "B_allpro_first", "LPL 1st All-Pro"),
    (r"LPL 2nd All-Pro Team x(\d+)[^\n]*\(([^)]+)\)", "B_allpro_second", "LPL 2nd All-Pro"),
    (r"MSI Finals MVP[^\n]*\((\d{4})\)", "A_finals_mvp", "MSI Finals MVP"),
]


def _season_token_to_date(token: str) -> Optional[str]:
    """Map award season labels to a representative award date (end of that stage)."""
    token = token.strip()
    # bare year
    if re.fullmatch(r"\d{4}", token):
        return f"{token}-12-15"
    # Spring 2022 / Summer 2024 / Split 1 2026 / Split 2 2026
    m = re.match(r"(Spring|Summer|Split\s*1|Split\s*2|Split\s*3)\s*(\d{4})", token, re.I)
    if not m:
        return None
    stage, year = m.group(1).lower().replace(" ", ""), m.group(2)
    approx = {
        "spring": f"{year}-04-20",
        "summer": f"{year}-08-30",
        "split1": f"{year}-03-10",
        "split2": f"{year}-06-15",
        "split3": f"{year}-09-20",
    }
    return approx.get(stage)


def parse_awards_wikitext(text: str, player_code: str, impacts: dict, page_url: str) -> list[dict]:
    events = []
    for pattern, shock_key, label in _AWARD_PATTERNS:
        for m in re.finditer(pattern, text):
            groups = m.groups()
            if shock_key in ("A_finals_mvp", "S_worlds_fmvp") and len(groups) == 1 and groups[0].isdigit():
                dates = [f"{groups[0]}-12-15"] if shock_key == "S_worlds_fmvp" else [f"{groups[0]}-03-22"]
                # First Stand Finals MVP (2026) → use First Stand final date if year only
                if "First Stand" in label:
                    dates = [f"{groups[0]}-03-22"]
            elif len(groups) == 2 and not groups[0].isdigit():
                dates = [_season_token_to_date(groups[0])]
            elif len(groups) == 2:
                # xN (Season A, Season B, ...)
                seasons = [s.strip() for s in groups[1].split(",")]
                dates = [_season_token_to_date(s) for s in seasons]
            else:
                dates = []
            sh = _shock(impacts, shock_key)
            for i, day in enumerate(d for d in dates if d):
                eid = f"award:{shock_key}:{day}:{i}"
                events.append(
                    {
                        "event_id": eid,
                        "date": day,
                        "player_code": player_code,
                        "type": "award",
                        "grade": sh["grade"],
                        "shock_key": shock_key,
                        "pct": sh["pct"],
                        "title": f"{label} — {sh['label']}",
                        "match_id": None,
                        "tournament": None,
                        "source_name": "Leaguepedia",
                        "source_url": page_url,
                        "evidence": m.group(0).strip(),
                        "has_independent_news": False,
                        "note": "from player page Individual Awards; date approximated to stage end if only season given",
                    }
                )
    return events


def _title_shock_key(tournament_meta: dict, place: str) -> Optional[str]:
    tier = tournament_meta.get("tier")
    league = (tournament_meta.get("league") or "").lower()
    overview = (tournament_meta.get("tournament") or tournament_meta.get("name") or "").lower()
    # Regional / seeded finals use league=World Championship in Leaguepedia but are not Worlds itself.
    is_worlds_main = tier == "worlds" or (
        "world championship" in overview and "regional" not in overview and "play-in" not in overview
    )
    is_first_stand = "first stand" in league or "first stand" in overview
    is_msi = tier == "msi" or "mid-season" in league or "mid-season" in overview
    if place == "1":
        if is_worlds_main:
            return "S_worlds_champion"
        if is_first_stand:
            return "A_first_stand_champion"
        if is_msi:
            return "A_msi_champion"
        if tier == "playoffs" or "playoffs" in overview or "grand finals" in overview or "regional finals" in overview:
            return "A_lpl_playoffs_champion"
        if tier == "regular":
            return "B_regular_first"
        if tier == "cup" or "cup" in overview or "demacia" in overview:
            return "B_cup_champion"
        return None
    if place == "2":
        if is_worlds_main:
            return "N_worlds_runner_up"
        if is_first_stand or is_msi:
            return "N_msi_runner_up"
        if tier == "playoffs" or "playoffs" in overview or "grand finals" in overview:
            return "N_playoffs_runner_up"
    return None


def titles_from_raw(adapter: LeaguepediaAdapter, tournaments: dict, player_code: str, impacts: dict) -> list[dict]:
    events = []
    for raw, fetched_at in adapter.iter_raw("tournament_results"):
        overview = raw.get("OverviewPage") or ""
        place = str(raw.get("Place") or "").strip()
        team = raw.get("Team") or ""
        day = (raw.get("Date") or "")[:10]
        if not day or place not in ("1", "2"):
            continue
        # Map parent Worlds page to worlds tier even when OverviewPage has no Main Event suffix.
        meta = dict(tournaments.get(overview) or {})
        if not meta.get("tier"):
            low = overview.lower()
            if "world championship" in low:
                meta = {"tier": "worlds", "league": "World Championship", "name": overview, "tournament": overview}
            elif "first stand" in low:
                meta = {"tier": "msi", "league": "First Stand", "name": overview, "tournament": overview}
            elif "mid-season invitational" in low:
                meta = {"tier": "msi", "league": "Mid-Season Invitational", "name": overview, "tournament": overview}
            elif "playoffs" in low or "grand finals" in low or "regional finals" in low:
                meta = {**meta, "tier": "playoffs", "league": meta.get("league") or "Tencent LoL Pro League", "name": overview, "tournament": overview}
            elif "demacia" in low or "cup" in low:
                meta = {**meta, "tier": "cup", "name": overview, "tournament": overview}
            elif re.search(r"/(spring|summer)\s*season$", overview, re.I) or re.search(r"/split\s*[123]$", overview, re.I):
                meta = {**meta, "tier": "regular", "name": overview, "tournament": overview}
        key = _title_shock_key(meta, place)
        if not key:
            continue
        sh = _shock(impacts, key)
        events.append(
            {
                "event_id": f"title:{overview}:{place}:{team}",
                "date": day,
                "player_code": player_code,
                "type": "title" if place == "1" else "runner_up",
                "grade": sh["grade"],
                "shock_key": key,
                "pct": sh["pct"],
                "title": f"{team} {place} @ {overview}",
                "match_id": None,
                "tournament": overview,
                "team": team,
                "source_name": "Leaguepedia",
                "source_url": f"https://lol.fandom.com/wiki/{overview.replace(' ', '_')}",
                "evidence": f"TournamentResults Place={place} Team={team} Date={day}",
                "has_independent_news": False,
                "note": "title/runner-up from Leaguepedia TournamentResults; kept only if player scored for that team there",
            }
        )
    return events


# --- performance events from a settled series ---------------------------------


def performance_events(record: dict, impacts: dict, loss_streak: int) -> list[dict]:
    """Objective performance shocks; always note when there is no independent news source."""
    out = []
    day = record["trading_day"]
    code = record["player_code"]
    mid = record["match_id"]
    won = record["score"].split(":")
    team_won = int(won[0]) > int(won[1])
    kdas = [g["stats"]["kda"] for g in record["games"] if g["stats"].get("kda") is not None]
    avg_kda = sum(kdas) / len(kdas) if kdas else None
    ts = [g["T"] for g in record["games"]]
    avg_t = sum(ts) / len(ts) if ts else 0.0
    source = {
        "source_name": "Leaguepedia",
        "source_url": (record.get("data_source") or {}).get("url") or "https://lol.fandom.com",
        "has_independent_news": False,
        "note": "表现型冲击；无独立新闻源 — triggered by match stats only",
    }

    if team_won and avg_kda is not None and avg_kda >= 8.0 and record["format"] in ("BO3", "BO5"):
        sh = _shock(impacts, "B_highlight_series")
        out.append(
            {
                "event_id": f"perf:highlight:{mid}",
                "date": day,
                "player_code": code,
                "type": "performance_up",
                "grade": sh["grade"],
                "shock_key": "B_highlight_series",
                "pct": sh["pct"],
                "title": f"高光胜场 avg KDA {avg_kda:.2f} vs {record['opponent']}",
                "match_id": mid,
                "tournament": record.get("tournament"),
                "evidence": f"avg_kda={avg_kda:.3f}; score={record['score']}",
                **source,
            }
        )

    if not team_won and avg_kda is not None:
        min_kda = min(kdas)
        if avg_kda < 1.0 or min_kda <= 0.25:
            key = "N_performance_collapse_heavy"
        elif avg_kda < 1.8 and avg_t < -0.5:
            key = "N_performance_collapse_medium"
        elif avg_kda < 2.2:
            key = "N_performance_collapse_light"
        else:
            key = None
        if key:
            sh = _shock(impacts, key)
            out.append(
                {
                    "event_id": f"perf:collapse:{mid}",
                    "date": day,
                    "player_code": code,
                    "type": "performance_down",
                    "grade": sh["grade"],
                    "shock_key": key,
                    "pct": sh["pct"],
                    "title": f"{sh['label']} vs {record['opponent']} (avg KDA {avg_kda:.2f}, min {min_kda:.2f})",
                    "match_id": mid,
                    "tournament": record.get("tournament"),
                    "evidence": f"avg_kda={avg_kda:.3f}; min_kda={min_kda:.3f}; avg_T={avg_t:.3f}; score={record['score']}",
                    **source,
                }
            )

    if not team_won and loss_streak in (3, 5):
        key = "N_loss_streak_3" if loss_streak == 3 else "N_loss_streak_5"
        sh = _shock(impacts, key)
        out.append(
            {
                "event_id": f"perf:streak:{loss_streak}:{mid}",
                "date": day,
                "player_code": code,
                "type": "performance_down",
                "grade": sh["grade"],
                "shock_key": key,
                "pct": sh["pct"],
                "title": f"{sh['label']}（止于 {record['opponent']}）",
                "match_id": mid,
                "tournament": record.get("tournament"),
                "evidence": f"consecutive_series_losses={loss_streak}",
                **source,
            }
        )
    return out


def combine_day_shocks(events: list[dict], impacts: dict) -> tuple[float, list[dict]]:
    """Product of (1+pct), then clamp combined move to max_abs_combined_pct_per_day."""
    if not events:
        return 0.0, []
    cap = impacts["rules"]["max_abs_combined_pct_per_day"]
    factor = 1.0
    for e in events:
        factor *= 1.0 + e["pct"]
    combined = factor - 1.0
    if combined > cap:
        combined = cap
    elif combined < -cap:
        combined = -cap
    return combined, events


def write_events(path: Path, events: list[dict]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    events = sorted(events, key=lambda e: (e["date"], e["event_id"]))
    with open(path.with_suffix(".json"), "w", encoding="utf-8") as fh:
        json.dump({"generated_at": utc_now_iso(), "items": events}, fh, ensure_ascii=False, indent=1)
    with open(path.with_suffix(".csv"), "w", encoding="utf-8", newline="") as fh:
        writer = csv.DictWriter(fh, fieldnames=EVENT_COLUMNS, lineterminator="\n")
        writer.writeheader()
        for e in events:
            writer.writerow({k: ("" if e.get(k) is None else e.get(k)) for k in EVENT_COLUMNS})
