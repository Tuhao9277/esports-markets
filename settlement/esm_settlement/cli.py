"""Command line: python3 -m esm_settlement <command>.

fetch          download raw data from Leaguepedia into data/<scope>/raw
clean          raw → data/<scope>/clean (contract-shaped CSV) + validation report
backfill       replay every series of the listed player, write settlements, value days, listing
serve          read-only data API on :8090 (contracts/data-api.yaml)
list           POST the listing (B, RP, prev_close) to the exchange
daily          delayed settlement + daily roll for one trading day
fake-exchange  in-memory stand-in for contracts/internal-api.yaml on :8080
beautify-ohlc  rewrite open/high/low on existing value_days (closes unchanged)
live-status    poll in-progress match state for listed symbols (halt signal)
"""

from __future__ import annotations

import argparse
import json
import sys
from datetime import datetime, timedelta, timezone

from . import settings
from .params import load_json


def _today_shanghai() -> str:
    now = datetime.now(timezone.utc) + timedelta(hours=settings.TIMEZONE_OFFSET_HOURS)
    return now.strftime("%Y-%m-%d")


def _symbol(code: str) -> dict:
    for sym in load_json("symbols.json")["symbols"]:
        if sym["code"] == code:
            return sym
    raise SystemExit(f"unknown symbol code {code}")


def cmd_fetch(args) -> int:
    from .adapters import LeaguepediaAdapter

    sym = _symbol(args.code)
    # One day past UTC today is enough for historical backfill; scheduled future
    # matches are pulled on the next incremental refresh.
    until = (datetime.now(timezone.utc) + timedelta(days=1)).strftime("%Y-%m-%d")
    adapter = LeaguepediaAdapter(settings.scope_dir(args.scope) / "raw" / "leaguepedia")
    manifest = adapter.fetch_all(
        sym["source_ids"]["leaguepedia_link"], until, refresh=args.refresh, refresh_from=args.refresh_from
    )
    total = sum(e["rows"] for e in manifest["files"])
    print(f"raw files: {len(manifest['files'])}, rows: {total}, requests this run: {adapter.client.requests_made}")
    return 0


def cmd_clean(args) -> int:
    from .dataset import build_clean

    report = build_clean(settings.scope_dir(args.scope), load_json("symbols.json")["symbols"])
    print(json.dumps(report["summary"], ensure_ascii=False, indent=1))
    return 0


def cmd_backfill(args) -> int:
    from .backfill import run_backfill

    summary = run_backfill(settings.scope_dir(args.scope), args.code, as_of=args.as_of or _today_shanghai())
    print(json.dumps(summary, ensure_ascii=False, indent=1))
    return 0


def cmd_serve(args) -> int:
    from .api import serve

    serve(settings.scope_dir(args.scope), host=args.host, port=args.port)
    return 0


def cmd_list(args) -> int:
    from .publisher import ExchangeClient, publish_listing

    client = ExchangeClient(args.exchange_url, token=args.token)
    result = publish_listing(settings.scope_dir(args.scope), args.code, client, dry_run=args.dry_run)
    print(json.dumps(result, ensure_ascii=False, indent=1))
    return 0


def cmd_daily(args) -> int:
    from .pipeline import run_daily
    from .publisher import ExchangeClient

    client = ExchangeClient(args.exchange_url, token=args.token)
    result = run_daily(
        settings.scope_dir(args.scope), args.code, client, trading_day=args.day or _today_shanghai(), refresh=not args.no_fetch
    )
    print(json.dumps(result, ensure_ascii=False, indent=1))
    return 0


def cmd_fake_exchange(args) -> int:
    from .fake_exchange import serve_fake_exchange

    serve_fake_exchange(host=args.host, port=args.port, token=args.token)
    return 0


def cmd_beautify_ohlc(args) -> int:
    """Re-run candle shaping on an already-written value_days.json (no Leaguepedia)."""
    from pathlib import Path

    from .backfill import _write_value_days_csv
    from .ohlc_beautify import beautify_value_days, gap_stats
    from .store import SettlementStore

    scope = settings.scope_dir(args.scope)
    store = SettlementStore(scope)
    doc = store.value_days()
    items = doc.get("items") or []
    if not items:
        raise SystemExit(f"no value_days in {store.dir}")
    before = gap_stats(items)
    # Strip prior beautify flags so a second pass starts from stored OHLC.
    # Prefer raw open≈rp_main when present so re-runs stay stable.
    rawish = []
    for row in items:
        d = dict(row)
        if d.get("rp_main") is not None:
            d["open"] = float(d["rp_main"])
            close = float(d["close"])
            d["high"] = max(float(d["open"]), close)
            d["low"] = min(float(d["open"]), close)
        d.pop("ohlc_beautified", None)
        rawish.append(d)
    pretty = beautify_value_days(rawish)
    after = gap_stats(pretty)
    out_doc = {"code": doc.get("code") or args.code, "items": pretty, "simulated": True, "ohlc_beautified": True}
    store._write("value_days.json", out_doc)
    _write_value_days_csv(Path(store.dir) / "value_days.csv", pretty)
    print(json.dumps({"before": before, "after": after, "path": str(store.dir / "value_days.json")}, ensure_ascii=False, indent=1))
    return 0


def cmd_live_status(args) -> int:
    from .live import LiveMatchPoller, build_provider, poll_listed, to_exchange_match

    if args.provider == "mock":
        provider = build_provider("mock")
        rows = LiveMatchPoller(provider).poll([_symbol(args.code)])
    else:
        rows = poll_listed(provider_name=args.provider, symbols=[_symbol(args.code)])
    if args.as_exchange:
        out = [to_exchange_match(r) for r in rows]
        print(json.dumps(out if len(out) != 1 else out[0], ensure_ascii=False, indent=1))
    else:
        print(json.dumps(rows if len(rows) != 1 else rows[0], ensure_ascii=False, indent=1))
    return 0


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(prog="esm_settlement", description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--scope", default=settings.DEFAULT_SCOPE, help="data/<scope>, default bin")
    parser.add_argument("--code", default="100001", help="symbol code, default 100001 (BIN)")
    sub = parser.add_subparsers(dest="command", required=True)

    p = sub.add_parser("fetch")
    p.add_argument("--refresh", action="store_true", help="re-download everything")
    p.add_argument("--refresh-from", help="YYYY-MM: re-download partitions from this month on")
    p.set_defaults(func=cmd_fetch)

    p = sub.add_parser("clean")
    p.set_defaults(func=cmd_clean)

    p = sub.add_parser("backfill")
    p.add_argument("--as-of", help="listing trading day YYYY-MM-DD (Asia/Shanghai), default today")
    p.set_defaults(func=cmd_backfill)

    p = sub.add_parser("serve")
    p.add_argument("--host", default="0.0.0.0")
    p.add_argument("--port", type=int, default=8090)
    p.set_defaults(func=cmd_serve)

    for name, func in (("list", cmd_list), ("daily", cmd_daily)):
        p = sub.add_parser(name)
        p.add_argument("--exchange-url", default="http://localhost:8080")
        p.add_argument("--token", default=None, help="X-Internal-Token, default $ESM_INTERNAL_TOKEN")
        if name == "list":
            p.add_argument("--dry-run", action="store_true", help="print the request without sending it")
        else:
            p.add_argument("--day", help="trading day YYYY-MM-DD, default today")
            p.add_argument("--no-fetch", action="store_true", help="settle from the data already on disk")
        p.set_defaults(func=func)

    p = sub.add_parser("fake-exchange")
    p.add_argument("--host", default="127.0.0.1")
    p.add_argument("--port", type=int, default=8080)
    p.add_argument("--token", default=None)
    p.set_defaults(func=cmd_fake_exchange)

    p = sub.add_parser("beautify-ohlc")
    p.set_defaults(func=cmd_beautify_ohlc)

    p = sub.add_parser("live-status", help="poll in-progress match state for halt/resume")
    p.add_argument(
        "--provider",
        default=None,
        help="lolesports (default), pandascore (needs PANDASCORE_TOKEN), or mock",
    )
    p.add_argument(
        "--as-exchange",
        action="store_true",
        help="print the partial Match payload for PUT /internal/v1/matches/{id}",
    )
    p.set_defaults(func=cmd_live_status)

    args = parser.parse_args(argv)
    return args.func(args)


if __name__ == "__main__":
    sys.exit(main())
