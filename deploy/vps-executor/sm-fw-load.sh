#!/usr/bin/env bash
set -euo pipefail

RULES_FILE="${1:-/etc/stock-manager/sm-egress.nft}"
ACTION="${2:-start}"

case "$ACTION" in
  start)
    if [ ! -f "$RULES_FILE" ]; then
      echo "Missing nftables rules file: $RULES_FILE" >&2
      exit 1
    fi
    # Ensure table exists before atomic check/load (idempotent, never touches other tables).
    nft add table inet sm_egress
    nft -c -f "$RULES_FILE"
    nft -f "$RULES_FILE"
    # Confirm table and output chain exist.
    nft list chain inet sm_egress output >/dev/null
    ;;
  stop)
    if nft list table inet sm_egress >/dev/null 2>&1; then
      nft delete table inet sm_egress
    fi
    ;;
  *)
    echo "Usage: $0 <rules-file> {start|stop}" >&2
    exit 2
    ;;
esac
