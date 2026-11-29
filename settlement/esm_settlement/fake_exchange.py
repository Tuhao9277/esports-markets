"""In-memory stand-in for contracts/internal-api.yaml.

Enough for the settlement service to exercise listing, schedule sync, close
lookups, reference-price publish, and data-side halts without the Go exchange.
State is kept in process memory; restarting clears it.
"""

from __future__ import annotations

import json
import os
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Optional
from urllib.parse import urlparse


class FakeExchange:
    def __init__(self, token: Optional[str] = None):
        self.token = token if token is not None else os.environ.get("ESM_INTERNAL_TOKEN", "dev")
        self.lock = threading.Lock()
        self.listings: dict[str, dict] = {}
        self.matches: dict[str, dict] = {}
        self.reference_prices: dict[tuple, dict] = {}  # (symbol, trading_day, session, version)
        self.closes: dict[str, dict] = {}
        self.halts: dict[str, dict] = {}
        self._halt_seq = 0

    def _auth(self, headers) -> Optional[str]:
        got = headers.get("X-Internal-Token")
        if got != self.token:
            return "unauthorized"
        return None

    def handle(self, method: str, path: str, body: Optional[dict], headers) -> tuple[int, dict]:
        if method == "GET" and path == "/healthz":
            return 200, {"ok": True, "listings": len(self.listings), "reference_prices": len(self.reference_prices)}
        err = self._auth(headers)
        if err:
            return 401, {"error": err}
        with self.lock:
            if method == "POST" and path == "/internal/v1/listings":
                return self._listing(body or {})
            if method == "PUT" and path.startswith("/internal/v1/matches/"):
                return self._put_match(path.rsplit("/", 1)[-1], body or {})
            if method == "POST" and path == "/internal/v1/reference-prices":
                return self._reference_prices(body or {})
            if method == "GET" and path.startswith("/internal/v1/symbols/") and path.endswith("/close"):
                code = path.split("/")[4]
                return self._close(code)
            if method == "POST" and path == "/internal/v1/halts":
                return self._halt(body or {})
            if method == "POST" and path.startswith("/internal/v1/halts/") and path.endswith("/resume"):
                return self._resume(path.split("/")[4])
            return 404, {"error": "not found"}

    def _listing(self, body: dict) -> tuple[int, dict]:
        stock, initial = body.get("stock") or {}, body.get("initial") or {}
        code = stock.get("code")
        if not code or not initial:
            return 422, {"error": "stock.code and initial required"}
        existing = self.listings.get(code)
        payload = {"stock": stock, "initial": initial, "prev_close": body.get("prev_close")}
        if existing is not None:
            if existing["stock"] == stock and existing["initial"]["b"] == initial.get("b") and existing["initial"]["rp"] == initial.get("rp"):
                return 200, {"status": "already_listed", "symbol": code}
            return 409, {"error": "listing content differs"}
        self.listings[code] = payload
        # Seed the close the settlement service will ask for on the next daily roll.
        close = body.get("prev_close") or initial.get("rp")
        self.closes[code] = {
            "symbol": code,
            "trading_day": initial.get("trading_day"),
            "session": initial.get("session", "main"),
            "closed": True,
            "close": close,
            "had_trades": False,
            "b": initial.get("b"),
            "rp": initial.get("rp"),
        }
        key = (code, initial.get("trading_day"), initial.get("session"), (initial.get("source") or {}).get("version", 1))
        self.reference_prices[key] = initial
        return 200, {"status": "listed", "symbol": code}

    def _put_match(self, match_id: str, body: dict) -> tuple[int, dict]:
        body = {**body, "id": match_id}
        self.matches[match_id] = body
        return 200, {"status": "ok", "id": match_id}

    def _reference_prices(self, body: dict) -> tuple[int, dict]:
        items = body.get("items") or []
        if not items:
            return 422, {"error": "items required"}
        for item in items:
            symbol, day, session = item.get("symbol"), item.get("trading_day"), item.get("session")
            version = (item.get("source") or {}).get("version", 1)
            if not symbol or not day or not session:
                return 422, {"error": "symbol, trading_day, session required"}
            if not item.get("rp") or float(item["rp"]) <= 0:
                return 422, {"error": "rp must be positive"}
            key = (symbol, day, session, version)
            existing = self.reference_prices.get(key)
            if existing is not None and (
                existing.get("b") != item.get("b") or existing.get("rp") != item.get("rp")
            ):
                return 409, {"error": "idempotency conflict", "key": list(key)}
            self.reference_prices[key] = item
            self.closes[symbol] = {
                "symbol": symbol,
                "trading_day": day,
                "session": session,
                "closed": True,
                "close": item["rp"],
                "had_trades": False,
                "b": item.get("b"),
                "rp": item.get("rp"),
            }
        return 200, {"status": "published", "count": len(items)}

    def _close(self, code: str) -> tuple[int, dict]:
        close = self.closes.get(code)
        if close is None:
            return 404, {"error": "unknown symbol"}
        return 200, close

    def _halt(self, body: dict) -> tuple[int, dict]:
        self._halt_seq += 1
        halt_id = f"halt-{self._halt_seq}"
        event = {
            "id": halt_id,
            "scope": body.get("scope"),
            "symbol": body.get("symbol"),
            "match_id": body.get("match_id"),
            "reason": body.get("reason"),
            "detail": body.get("detail"),
            "start_at": int(time.time() * 1000),
            "end_at": None,
        }
        self.halts[halt_id] = event
        return 200, event

    def _resume(self, halt_id: str) -> tuple[int, dict]:
        halt = self.halts.get(halt_id)
        if halt is None:
            return 404, {"error": "unknown halt"}
        halt["end_at"] = int(time.time() * 1000)
        return 200, {"status": "resumed", "id": halt_id}


def serve_fake_exchange(host: str = "127.0.0.1", port: int = 8080, token: Optional[str] = None) -> None:
    exchange = FakeExchange(token=token)

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, fmt, *args):
            print(f"[fake-exchange] {self.address_string()} {fmt % args}")

        def _handle(self, method: str) -> None:
            length = int(self.headers.get("Content-Length") or 0)
            raw = self.rfile.read(length) if length else b""
            body = json.loads(raw) if raw else None
            path = urlparse(self.path).path
            status, payload = exchange.handle(method, path, body, self.headers)
            data = json.dumps(payload).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def do_GET(self):
            self._handle("GET")

        def do_POST(self):
            self._handle("POST")

        def do_PUT(self):
            self._handle("PUT")

    server = ThreadingHTTPServer((host, port), Handler)
    print(f"fake exchange listening on http://{host}:{port}")
    server.serve_forever()
