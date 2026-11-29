# marketdata backfill

Put ValueDay JSON here (`*.json`). On startup, marketdata imports them as simulated 1d klines.

Example (BIN settlement output from the data pipeline):

```bash
mkdir -p exchange/var/marketdata/backfill
cp data/bin/settlement/value_days.json \
  exchange/var/marketdata/backfill/bin_value_days.json
```

This directory is gitignored except for this README; the DB and JSON live under `exchange/var/`.
