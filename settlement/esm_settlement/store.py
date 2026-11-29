"""Files the settlement service owns under data/<scope>/settlement.

  settlements.json       backfilled settlement records (model history before the listing)
  live_settlements.json  records produced after the listing by the daily run; every version is kept
  value_days.json/.csv   ValueDay rows from the backfill
  listing.json           the listing request body plus the basis it was computed from
  state.json             the live value state per symbol (B, the open trading day, what has been published)
  reviews.json           manual approvals for series held for review (doc 8.6)
"""

from __future__ import annotations

import json
import os
from pathlib import Path
from typing import Optional


class SettlementStore:
    def __init__(self, scope_dir: Path):
        self.dir = Path(scope_dir) / "settlement"

    def _read(self, name: str, default):
        path = self.dir / name
        if not path.exists():
            return default
        with open(path, encoding="utf-8") as fh:
            return json.load(fh)

    def _write(self, name: str, doc) -> Path:
        self.dir.mkdir(parents=True, exist_ok=True)
        path = self.dir / name
        tmp = path.with_suffix(path.suffix + ".tmp")
        with open(tmp, "w", encoding="utf-8") as fh:
            json.dump(doc, fh, ensure_ascii=False, indent=1)
        os.replace(tmp, path)
        return path

    # backfill outputs
    def write_backfill(self, settlements: dict, value_days: dict, listing: dict, summary: dict) -> None:
        self._write("settlements.json", settlements)
        self._write("value_days.json", value_days)
        self._write("listing.json", listing)
        self._write("summary.json", summary)

    def backfill_settlements(self) -> list[dict]:
        return self._read("settlements.json", {"items": []})["items"]

    def value_days(self) -> dict:
        return self._read("value_days.json", {"items": []})

    def listing(self) -> Optional[dict]:
        return self._read("listing.json", None)

    def summary(self) -> Optional[dict]:
        return self._read("summary.json", None)

    # live
    def live_settlements(self) -> list[dict]:
        return self._read("live_settlements.json", {"items": []})["items"]

    def save_live_settlements(self, items: list[dict]) -> None:
        self._write("live_settlements.json", {"items": items})

    def all_settlements(self) -> list[dict]:
        return self.backfill_settlements() + self.live_settlements()

    def state(self) -> dict:
        return self._read("state.json", {})

    def save_state(self, state: dict) -> None:
        self._write("state.json", state)

    def approved_reviews(self) -> set[str]:
        return set(self._read("reviews.json", {"approved": {}})["approved"])
