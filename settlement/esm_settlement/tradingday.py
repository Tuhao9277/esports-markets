"""Which trading day and session a finished series belongs to (Asia/Shanghai).

Doc 2.4 plus docs/bin-requirements-analysis.md item 10:
  ended before 09:15            → that day's main session opens on the new RP, no result session
  ended 09:15 or later, and the
  result session can still open
  before 23:00                  → that day's result session
  ended too late for that       → the next day's main session
"""

from __future__ import annotations

from datetime import date, datetime, timedelta, timezone

from . import settings

_TZ = timezone(timedelta(hours=settings.TIMEZONE_OFFSET_HOURS))


def local(ts: float) -> datetime:
    return datetime.fromtimestamp(ts, _TZ)


def day_of(ts: float) -> str:
    return local(ts).strftime("%Y-%m-%d")


def add_days(day: str, n: int) -> str:
    return (date.fromisoformat(day) + timedelta(days=n)).isoformat()


def days_between(first: str, last: str) -> list[str]:
    """Inclusive on both ends; empty when last < first."""
    out, d, end = [], date.fromisoformat(first), date.fromisoformat(last)
    while d <= end:
        out.append(d.isoformat())
        d += timedelta(days=1)
    return out


def local_ts(day: str, hour: int, minute: int) -> int:
    d = date.fromisoformat(day)
    return int(datetime(d.year, d.month, d.day, hour, minute, tzinfo=_TZ).timestamp())


def session_for_end(end_ts: float) -> tuple[str, str]:
    """(trading_day, 'main' | 'result') for a series that ended at end_ts."""
    day = day_of(end_ts)
    if end_ts < local_ts(day, *settings.MAIN_RP_DEADLINE):
        return day, "main"
    if end_ts + settings.POST_MATCH_RESUME_MINUTES * 60 < local_ts(day, *settings.RESULT_SESSION_CLOSE):
        return day, "result"
    return add_days(day, 1), "main"
