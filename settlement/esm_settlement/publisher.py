"""Client of contracts/internal-api.yaml: listings, match schedule, reference prices (daily roll and post-match), data-side halts.

The exchange is the only consumer. When it is not up yet, run
`python3 -m esm_settlement fake-exchange` and point --exchange-url at it.
"""

from __future__ import annotations

import json
import os
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Optional

from .store import SettlementStore


class ExchangeError(RuntimeError):
    def __init__(self, status: int, body: str, url: str):
        self.status, self.body, self.url = status, body, url
        super().__init__(f"HTTP {status} {url}: {body[:300]}")


class ExchangeClient:
    """Thin HTTP client for contracts/internal-api.yaml."""

    def __init__(self, base_url: str = "http://localhost:8080", token: Optional[str] = None, timeout: float = 30.0):
        self.base_url = base_url.rstrip("/")
        self.token = token if token is not None else os.environ.get("ESM_INTERNAL_TOKEN", "dev")
        self.timeout = timeout

    def _request(self, method: str, path: str, body: Optional[dict] = None) -> dict:
        data = None if body is None else json.dumps(body).encode()
        req = urllib.request.Request(
            self.base_url + path,
            data=data,
            method=method,
            headers={
                "Content-Type": "application/json",
                "Accept": "application/json",
                "X-Internal-Token": self.token,
            },
        )
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                raw = resp.read()
                return json.loads(raw) if raw else {}
        except urllib.error.HTTPError as err:
            raise ExchangeError(err.code, err.read().decode("utf-8", "replace"), req.full_url) from err

    def post_listing(self, body: dict) -> dict:
        return self._request("POST", "/internal/v1/listings", body)

    def put_match(self, body: dict) -> dict:
        return self._request("PUT", f"/internal/v1/matches/{body['id']}", body)

    def post_reference_prices(self, items: list[dict]) -> dict:
        return self._request("POST", "/internal/v1/reference-prices", {"items": items})

    def get_close(self, code: str) -> dict:
        return self._request("GET", f"/internal/v1/symbols/{code}/close")

    def post_halt(self, body: dict) -> dict:
        return self._request("POST", "/internal/v1/halts", body)

    def resume_halt(self, halt_id: str) -> dict:
        return self._request("POST", f"/internal/v1/halts/{halt_id}/resume")


def publish_listing(scope_dir: Path, code: str, client: ExchangeClient, dry_run: bool = False) -> dict:
    """POST the listing produced by the backfill. Idempotent on the exchange side (key = code)."""
    store = SettlementStore(scope_dir)
    listing = store.listing()
    if listing is None:
        raise RuntimeError("no listing.json; run the backfill first")
    if listing["stock"]["code"] != code:
        raise RuntimeError(f"listing.json is for {listing['stock']['code']}, not {code}")
    body = {
        "stock": listing["stock"],
        "initial": {**listing["initial"], "published_at": int(time.time() * 1000)},
        "prev_close": listing["prev_close"],
    }
    if dry_run:
        return {"dry_run": True, "request": body, "basis": listing.get("basis")}
    response = client.post_listing(body)
    return {"request": body, "response": response, "basis": listing.get("basis")}
