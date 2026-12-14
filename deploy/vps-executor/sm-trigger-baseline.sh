#!/usr/bin/env bash
# Pre-market daily_baseline trigger script (runs as ubuntu, never touches sm-executor).
# Passes Authorization header to curl via stdin (--config -) using bash builtin printf
# so the admin token never appears in /proc/<pid>/cmdline or any process argv (F1).
# Sends trading_date in America/New_York; accepts HTTP 201 or HTTP 409 error_code=="duplicate".
set -euo pipefail

CFG="/opt/stock-manager/config.yaml"
LISTEN=$(awk '$1 == "listen:" {gsub(/"/, "", $2); print $2}' "$CFG")
TOKEN=$(awk '$1 == "auth_token:" {gsub(/"/, "", $2); print $2}' "$CFG")
if [ -z "$LISTEN" ] || [ -z "$TOKEN" ]; then
  echo "Missing http.listen or http.auth_token in $CFG" >&2
  exit 1
fi

TRADING_DATE=$(TZ=America/New_York date +%Y-%m-%d)
PAYLOAD=$(printf '{"kind":"daily_baseline","trading_date":"%s","deadline_minutes":60}' "$TRADING_DATE")

TMP=$(mktemp)
trap 'rm -f "$TMP"' EXIT
CODE=$(printf 'header = "Authorization: Bearer %s"\n' "$TOKEN" | \
  curl -sS --max-time 35 --config - -o "$TMP" -w "%{http_code}" \
    -X POST \
    -H "Content-Type: application/json" \
    -d "$PAYLOAD" \
    "http://${LISTEN}/api/v1/analysis/request")

if [ "$CODE" = "201" ]; then
  echo "daily_baseline created for trading_date=${TRADING_DATE}"
  exit 0
fi
if [ "$CODE" = "409" ] && grep -q '"error_code":"duplicate"' "$TMP"; then
  echo "daily_baseline already exists for trading_date=${TRADING_DATE} (idempotent duplicate)"
  exit 0
fi

echo "daily_baseline trigger failed: HTTP ${CODE} body=$(cat "$TMP")" >&2
exit 1
