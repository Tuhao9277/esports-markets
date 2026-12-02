"""Paths and the defaults this module had to choose for itself.

Algorithm parameters live in /config/params.vN.json (owned by the core
worker). Everything below is either a path or a choice the contracts and the
parameter table leave open; each one is listed in settlement/README.md so it
can be moved into params when the owner agrees.
"""

from __future__ import annotations

import os
from pathlib import Path

from .params import REPO_ROOT

# --- paths -------------------------------------------------------------------

DEFAULT_SCOPE = "bin"


def data_root() -> Path:
    """<store>/data, a sibling of code/. Override with ESM_DATA_DIR."""
    return Path(os.environ.get("ESM_DATA_DIR", REPO_ROOT.parent / "data"))


def scope_dir(scope: str = DEFAULT_SCOPE) -> Path:
    return data_root() / scope


# --- data source -------------------------------------------------------------

LEAGUEPEDIA_ENDPOINT = "https://lol.fandom.com/api.php"
LEAGUEPEDIA_URL = "https://lol.fandom.com"
LEAGUEPEDIA_LICENSE = "CC BY-SA 3.0"
LEAGUEPEDIA_USER_AGENT = "esports-markets-settlement/0.1 (historical backfill via Cargo API; low request rate)"
CARGO_PAGE_SIZE = 500
CARGO_MIN_INTERVAL_SECONDS = 1.5

# Context needed to price one player: every team's results for Elo, and every
# player's stat lines for position distributions and lineup ratings.
CONTEXT_LEVELS = ("Primary", "Showmatch")
ELO_HISTORY_START = "2019-01-01"  # Bin's debut year; Elo starts at 1500 for everyone here
STATS_HISTORY_START = "2024-01-01"  # two seasons before the listing baseline (previous-season fallback)

# --- choices not covered by params.v1.json ------------------------------------

# Elo is rolled over every fetched game except show matches.
ELO_EXCLUDED_TIERS = ("showmatch",)
# Teams linked by a rename/rebrand in Leaguepedia's TeamRenames keep one rating.
ELO_FOLLOW_RENAMES = True
# z-score distributions and ratings only use data from before the series starts.
DISTRIBUTION_STD = "population"
# Standings used for the rank term: series win rate, then series wins, then game difference.
# Teams tied on all three share a rank. Only teams with at least one finished series are ranked.
RANK_TIERS = ("regular",)

# Doc 8.6 outlier thresholds (manual review).
OUTLIER_KDA = 20.0
OUTLIER_DPM = 1200.0

# Trading-day boundaries used to place a settlement (docs/bin-requirements-analysis.md item 10).
TIMEZONE_OFFSET_HOURS = 8  # Asia/Shanghai, no DST
MAIN_RP_DEADLINE = (9, 15)
RESULT_SESSION_CLOSE = (23, 0)
POST_MATCH_RESUME_MINUTES = 10

# --- live / in-progress match detection --------------------------------------
# See config/live_match.json and docs in the Project store:
# live-match-data-sources.md. Default provider needs no secret (public site key).
LIVE_DEFAULT_PROVIDER = "lolesports"
LIVE_POLL_INTERVAL_SECONDS = 30
