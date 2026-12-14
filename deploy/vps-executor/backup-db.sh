#!/usr/bin/env bash
# Transactionally consistent SQLite backup for Stock Manager (fixes B1).
#
# Why sequential live cp(DB) + cp(WAL) was unsafe:
#   Copying a live SQLite database and its WAL sequentially without a database
#   read lock or writer quiescence can straddle a concurrent commit + checkpoint,
#   producing a logically mixed snapshot even when `PRAGMA integrity_check=ok`.
#   Meanwhile, opening a live pure-Go `modernc.org/sqlite` database directly with
#   external C `libsqlite3` can truncate a 0-byte `-wal` file and cause
#   `SQLITE_IOERR_SHORT_READ (522)`.
#
# Consistent mechanism implemented here:
#   1. Stop the sole writer (`stock-manager.service`, scheduled at 06:15 SGT =
#      17:15 EST / 18:15 EDT, outside US regular trading hours) and verify the
#      unit is inactive and zero OS processes hold `stock-manager.db` open.
#   2. Copy the quiescent, cleanly closed database file set into a private
#      staging directory (never opening the live DB with C `libsqlite3`).
#   3. Immediately restart `stock-manager.service` (also guarded by an EXIT trap
#      so any failure still brings the service back up) and verify `/healthz`.
#   4. Compact the staged snapshot via `sqlite3 .backup` into a standalone file
#      and verify both `PRAGMA integrity_check=ok` and `schema_migrations` readability.
set -euo pipefail

DB="${SM_DB_PATH:-/opt/stock-manager/data/stock-manager.db}"
OUT_DIR="${SM_BACKUP_DIR:-/opt/stock-manager/backups}"
SERVICE_UNIT="${SM_SERVICE_UNIT:-stock-manager.service}"
HEALTHZ_URL="${SM_HEALTHZ_URL:-}"

if [ ! -f "$DB" ]; then
  exit 0
fi

umask 077
mkdir -p "$OUT_DIR"
TS=$(date +%Y%m%d-%H%M%S)
TMP="${OUT_DIR}/.stock-manager-${TS}.db.tmp"
DST="${OUT_DIR}/stock-manager-${TS}.db"
STAGE=$(mktemp -d "${OUT_DIR}/.stage-${TS}-XXXXXX")

WAS_ACTIVE=0
RESTARTED=0

restart_service_if_needed() {
  if [ "$WAS_ACTIVE" = "1" ] && [ "$RESTARTED" = "0" ]; then
    sudo -n /bin/systemctl start "$SERVICE_UNIT"
    RESTARTED=1
  fi
}

cleanup() {
  local rc=$?
  set +e
  restart_service_if_needed
  rm -rf "$STAGE" "$TMP"
  exit "$rc"
}
trap cleanup EXIT INT TERM

if /bin/systemctl is-active --quiet "$SERVICE_UNIT"; then
  WAS_ACTIVE=1
  sudo -n /bin/systemctl stop "$SERVICE_UNIT"
fi

# Verify the sole writer has fully exited and closed all file descriptors on $DB.
if /bin/systemctl is-active --quiet "$SERVICE_UNIT"; then
  echo "backup-db.sh: ${SERVICE_UNIT} is still active after stop; aborting backup" >&2
  exit 1
fi
if command -v fuser >/dev/null 2>&1; then
  if fuser "$DB" >/dev/null 2>&1; then
    echo "backup-db.sh: active process still holds ${DB}; aborting backup" >&2
    exit 1
  fi
fi

# Copy the quiescent file set while zero writers/checkpointers exist.
cp -p "$DB" "$STAGE/stock-manager.db"
if [ -s "${DB}-wal" ]; then
  cp -p "${DB}-wal" "$STAGE/stock-manager.db-wal"
fi

# Immediately bring the service back online before offline compaction/check.
restart_service_if_needed

if [ "$WAS_ACTIVE" = "1" ]; then
  for _ in 1 2 3 4 5; do
    if /bin/systemctl is-active --quiet "$SERVICE_UNIT"; then
      break
    fi
    sleep 1
  done
  if ! /bin/systemctl is-active --quiet "$SERVICE_UNIT"; then
    echo "backup-db.sh: ${SERVICE_UNIT} failed to return to active state" >&2
    exit 1
  fi
  if [ -n "$HEALTHZ_URL" ]; then
    curl -fsS --max-time 5 "$HEALTHZ_URL" >/dev/null
  fi
fi

# Compact staged copy into a clean standalone WAL-free SQLite file via VACUUM INTO and verify schema + integrity.
rm -f "$TMP"
sqlite3 "$STAGE/stock-manager.db" "PRAGMA busy_timeout=5000; VACUUM INTO '${TMP}';" >/dev/null
ic=$(sqlite3 "$TMP" "PRAGMA integrity_check;" 2>/dev/null || true)
mig_cnt=$(sqlite3 "$TMP" "SELECT COUNT(*) FROM schema_migrations;" 2>/dev/null || echo "0")
rules_cnt=$(sqlite3 "$TMP" "SELECT COUNT(*) FROM rules;" 2>/dev/null || echo "-1")

if [ "$ic" != "ok" ] || [ "${mig_cnt:-0}" -lt 1 ] || [ "${rules_cnt:--1}" -lt 0 ]; then
  echo "backup-db.sh: verification failed (integrity=${ic}, migrations=${mig_cnt}, rules=${rules_cnt})" >&2
  exit 1
fi

chmod 600 "$TMP"
mv "$TMP" "$DST"

# Retain latest 14 verified backups.
ls -1t "${OUT_DIR}"/stock-manager-*.db 2>/dev/null | tail -n +15 | xargs -r rm -f
