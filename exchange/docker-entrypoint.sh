#!/bin/sh
set -eu

ADDR="${ESM_ADDR:-:8080}"
CONFIG="${ESM_CONFIG:-/app/config}"
DATA="${ESM_DATA:-/app/var}"
WEB="${ESM_WEB-}"
NOW="${ESM_NOW:-}"

mkdir -p "$DATA"

set -- /app/exchange -addr "$ADDR" -config "$CONFIG" -data "$DATA" -web "$WEB"
if [ -n "$NOW" ]; then
  set -- "$@" -now "$NOW"
fi
exec "$@"
