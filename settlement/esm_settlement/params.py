"""Loads the versioned algorithm parameters from /config."""

from __future__ import annotations

import json
import os
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]


def config_dir() -> Path:
    return Path(os.environ.get("ESM_CONFIG_DIR", REPO_ROOT / "config"))


def load_params(version: str = "v1") -> dict:
    with open(config_dir() / f"params.{version}.json", encoding="utf-8") as fh:
        params = json.load(fh)
    if params["version"] != version:
        raise ValueError(f"params file says {params['version']}, expected {version}")
    return params


def load_json(name: str) -> dict:
    with open(config_dir() / name, encoding="utf-8") as fh:
        return json.load(fh)
