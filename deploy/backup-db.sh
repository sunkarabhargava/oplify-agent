#!/usr/bin/env bash
set -euo pipefail

DB_PATH="${DB_PATH:-/opt/oplify-agent/agent.db}"
BACKUP_DIR="${BACKUP_DIR:-/opt/oplify-agent/backups}"
umask 077
mkdir -p "$BACKUP_DIR"

STAMP="$(date -u +%Y%m%d-%H%M%S)"
TMP_DB="$BACKUP_DIR/agent-$STAMP.db"
OUT_GZ="$BACKUP_DIR/agent-$STAMP.db.gz"

python3 - "$DB_PATH" "$TMP_DB" <<'PY'
import sqlite3, sys
src_path, dst_path = sys.argv[1], sys.argv[2]
src = sqlite3.connect(src_path, timeout=10.0)
dst = sqlite3.connect(dst_path)
with dst:
    src.backup(dst)
dst.close()
src.close()
PY

gzip -f "$TMP_DB"
cp -f "$OUT_GZ" "$BACKUP_DIR/agent-latest.db.gz"
chmod 600 "$OUT_GZ" "$BACKUP_DIR/agent-latest.db.gz"

# Keep the 7 most recent timestamped snapshots
ls -1t "$BACKUP_DIR"/agent-2*.db.gz 2>/dev/null | tail -n +8 | xargs -r rm -f
