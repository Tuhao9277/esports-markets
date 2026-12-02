# BIN value_days (simulated 1d OHLC)

- Window: debut `2019-02-25` → `2026-11-29`
- `close` / B / RP path: settlement backfill (event shocks intact)
- `open` / `high` / `low`: `esm_settlement.ohlc_beautify` (soft gaps, quieter dojis)

Regenerate OHLC only:

```bash
cd settlement
ESM_DATA_DIR=../data ESM_CONFIG_DIR=../config python3 -m esm_settlement --scope bin beautify-ohlc
```
