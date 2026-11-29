"""Read-only HTTP server for contracts/data-api.yaml on :8090.

Serves cleaned matches, player games, settlements and the value-day history
from data/<scope>/. No write paths. Attribution for Leaguepedia is on every
response that carries source data.
"""

from __future__ import annotations

import json
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Optional
from urllib.parse import parse_qs, urlparse

from . import settings
from .dataset import load_dataset, read_csv
from .params import load_json
from .store import SettlementStore


class DataApi:
    def __init__(self, scope_dir: Path):
        self.scope_dir = Path(scope_dir)
        self.store = SettlementStore(scope_dir)
        self._reload()

    def _reload(self) -> None:
        self.data = load_dataset(self.scope_dir)
        self.symbols = {s["code"]: s for s in load_json("symbols.json")["symbols"]}
        self.players = {p["code"]: p for p in self.data.players}
        self.listed_rows = read_csv(self.scope_dir / "clean" / "player_game_stats.csv")
        self.validation = {}
        report = self.scope_dir / "clean" / "validation_report.json"
        if report.exists():
            with open(report, encoding="utf-8") as fh:
                self.validation = json.load(fh)
        self.loaded_at = time.time()

    def handle(self, method: str, path: str, query: dict) -> tuple[int, dict]:
        if method != "GET":
            return 405, {"error": "method not allowed"}
        if path == "/healthz":
            return 200, {"ok": True, "scope": self.scope_dir.name, "loaded_at": self.loaded_at}
        if path == "/data/v1/sources":
            return 200, self._sources()
        if path.startswith("/data/v1/players/"):
            return self._players(path, query)
        if path == "/data/v1/matches" or path.startswith("/data/v1/matches/"):
            return self._matches(path, query)
        if path == "/data/v1/settlements" or path.startswith("/data/v1/settlements/"):
            return self._settlements(path, query)
        if path.startswith("/data/v1/value-history/"):
            return self._value_history(path)
        return 404, {"error": "not found"}

    def _attribution(self) -> dict:
        return {
            "name": "Leaguepedia",
            "url": settings.LEAGUEPEDIA_URL,
            "license": settings.LEAGUEPEDIA_LICENSE,
            "attribution": "Data from Leaguepedia (lol.fandom.com), CC BY-SA 3.0",
            "fetched_at": self.data.fetched_at,
        }

    def _sources(self) -> dict:
        manifest_path = self.scope_dir / "raw" / "leaguepedia" / "manifest.json"
        manifest = {}
        if manifest_path.exists():
            with open(manifest_path, encoding="utf-8") as fh:
                manifest = json.load(fh)
        return {
            "sources": [
                {
                    **self._attribution(),
                    "files": len(manifest.get("files", [])),
                    "rows": sum(f.get("rows", 0) for f in manifest.get("files", [])),
                    "generated_at": manifest.get("generated_at"),
                    "field_notes": manifest.get("field_notes"),
                }
            ],
            "validation": self.validation.get("summary"),
            "settlement": self.store.summary(),
        }

    def _players(self, path: str, query: dict) -> tuple[int, dict]:
        parts = path.strip("/").split("/")
        # /data/v1/players/{code}[/games|/season-stats]
        if len(parts) < 4:
            return 404, {"error": "not found"}
        code = parts[3]
        symbol = self.symbols.get(code)
        if symbol is None:
            return 404, {"error": "unknown player"}
        profile = self.players.get(code, {})
        if len(parts) == 4:
            return 200, {
                "code": code,
                "name": symbol["name"],
                "game": symbol["game"],
                "region": symbol["region"],
                "position": symbol["position"],
                "team": symbol["team"],
                "team_short": symbol["team_short"],
                "listing_baseline": symbol["listing_baseline"],
                "source_ids": symbol["source_ids"],
                "profile": profile,
                "source": self._attribution(),
            }
        if parts[4] == "games":
            rows = [r for r in self.listed_rows if r.get("player_code") == code]
            lo, hi = query.get("from", [None])[0], query.get("to", [None])[0]
            if lo:
                rows = [r for r in rows if (r.get("datetime_utc") or "")[:10] >= lo]
            if hi:
                rows = [r for r in rows if (r.get("datetime_utc") or "")[:10] <= hi]
            limit = int(query.get("limit", ["100"])[0])
            rows = rows[-limit:] if limit > 0 else rows
            return 200, {"items": rows, "source": self._attribution()}
        if parts[4] == "season-stats":
            season = query.get("season", [None])[0]
            rows = [r for r in self.listed_rows if r.get("player_code") == code and r.get("validation") != "rejected"]
            if season:
                year = int(season)
                rows = [r for r in rows if (r.get("datetime_utc") or "").startswith(str(year))]
            if not rows:
                return 200, {"season": season, "games": 0, "source": self._attribution()}
            n = len(rows)
            wins = sum(1 for r in rows if r.get("win"))
            def avg(key):
                vals = [r[key] for r in rows if r.get(key) is not None]
                return sum(vals) / len(vals) if vals else None
            return 200, {
                "season": season or "all",
                "games": n,
                "wins": wins,
                "win_rate": wins / n,
                "kda": avg("kda"),
                "kp": avg("kp"),
                "dpm": avg("dpm"),
                "gpm": avg("gpm"),
                "vspm": avg("vspm"),
                "source": self._attribution(),
            }
        return 404, {"error": "not found"}

    def _matches(self, path: str, query: dict) -> tuple[int, dict]:
        parts = path.strip("/").split("/")
        if len(parts) == 4:
            match = self.data.matches.get(parts[3])
            if match is None:
                return 404, {"error": "unknown match"}
            return 200, self._match_view(match)
        items = list(self.data.matches.values())
        lo, hi = query.get("from", [None])[0], query.get("to", [None])[0]
        player_code = query.get("player_code", [None])[0]
        team = query.get("team", [None])[0]
        status = query.get("status", [None])[0]
        if lo:
            items = [m for m in items if (m.get("start_time_utc") or "")[:10] >= lo]
        if hi:
            items = [m for m in items if (m.get("start_time_utc") or "")[:10] <= hi]
        if status:
            items = [m for m in items if m.get("status") == status]
        if team:
            items = [m for m in items if team in (m.get("team_a"), m.get("team_b"))]
        if player_code:
            symbol = self.symbols.get(player_code)
            if symbol is None:
                return 404, {"error": "unknown player"}
            player_id = symbol["source_ids"]["leaguepedia_link"]
            match_ids = {r["match_id"] for r in self.data.rows_by_player.get(player_id, [])}
            items = [m for m in items if m["match_id"] in match_ids]
        items.sort(key=lambda m: (m.get("start_time_utc") or "", m["match_id"]))
        return 200, {"items": [self._match_view(m, include_games=False) for m in items], "source": self._attribution()}

    def _match_view(self, match: dict, include_games: bool = True) -> dict:
        view = {
            "match_id": match["match_id"],
            "tournament": match.get("tournament"),
            "league": match.get("league"),
            "region": match.get("region"),
            "tier": match.get("tier"),
            "format": match.get("format"),
            "start_time_utc": match.get("start_time_utc"),
            "end_time_utc": match.get("end_time_utc"),
            "status": match.get("status"),
            "team_a": match.get("team_a"),
            "team_b": match.get("team_b"),
            "score_a": match.get("score_a"),
            "score_b": match.get("score_b"),
            "winner": match.get("winner"),
            "source": match.get("source"),
            "fetched_at": match.get("fetched_at"),
        }
        if include_games:
            view["games"] = [
                {
                    "game_id": g["game_id"],
                    "game_no": g.get("game_no"),
                    "datetime_utc": g.get("datetime_utc"),
                    "winner": g.get("winner"),
                    "duration_min": g.get("duration_min"),
                    "team_a_kills": g.get("team_a_kills"),
                    "team_b_kills": g.get("team_b_kills"),
                    "patch": g.get("patch"),
                }
                for g in match.get("games", [])
            ]
        return view

    def _settlements(self, path: str, query: dict) -> tuple[int, dict]:
        parts = path.strip("/").split("/")
        items = self.store.all_settlements()
        if len(parts) == 3:
            code = query.get("player_code", [None])[0]
            if not code:
                return 422, {"error": "player_code required"}
            limit = int(query.get("limit", ["50"])[0])
            rows = [r for r in items if r.get("player_code") == code]
            rows.sort(key=lambda r: (r.get("end_time") or 0, r.get("match_id")), reverse=True)
            slim = []
            for r in rows[:limit]:
                slim.append({k: r[k] for k in r if k != "games"})
            return 200, {"items": slim}
        if len(parts) == 5:
            match_id, code = parts[3], parts[4]
            version = query.get("version", [None])[0]
            candidates = [r for r in items if r.get("match_id") == match_id and r.get("player_code") == code]
            if not candidates:
                return 404, {"error": "settlement not found"}
            if version is not None:
                candidates = [r for r in candidates if r.get("version") == int(version)]
                if not candidates:
                    return 404, {"error": "version not found"}
            record = max(candidates, key=lambda r: r.get("version", 0))
            return 200, record
        return 404, {"error": "not found"}

    def _value_history(self, path: str) -> tuple[int, dict]:
        code = path.rstrip("/").rsplit("/", 1)[-1]
        doc = self.store.value_days()
        items = [d for d in doc.get("items", []) if d.get("code") == code]
        return 200, {"items": items, "simulated": True, "note": "模型数据 / simulated data"}


def serve(scope_dir: Path, host: str = "0.0.0.0", port: int = 8090) -> None:
    api = DataApi(scope_dir)

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, fmt, *args):
            print(f"[data-api] {self.address_string()} {fmt % args}")

        def do_GET(self):
            parsed = urlparse(self.path)
            status, payload = api.handle("GET", parsed.path, parse_qs(parsed.query))
            data = json.dumps(payload, ensure_ascii=False).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json; charset=utf-8")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def do_POST(self):
            if urlparse(self.path).path == "/admin/reload":
                api._reload()
                data = b'{"ok":true}'
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)
                return
            self.send_response(405)
            self.end_headers()

    server = ThreadingHTTPServer((host, port), Handler)
    print(f"data-api listening on http://{host}:{port} (scope={scope_dir})")
    server.serve_forever()
