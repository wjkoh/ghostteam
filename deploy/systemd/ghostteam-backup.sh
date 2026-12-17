#!/usr/bin/env bash
set -euo pipefail

BUCKET="${BACKUP_GCS_BUCKET:?BACKUP_GCS_BUCKET must be set (e.g. gs://my-backups)}"
BUCKET="${BUCKET%/}"
DATA_DIR="${GHOSTTEAM_DATA_DIR:-/var/lib/ghostteam}"
DB_PATH="${DATA_DIR}/ghostteam.db"
MEDIA_DIR="${DATA_DIR}/media"
PRUNE_DAYS="${MEDIA_PRUNE_DAYS:-30}"

TS=$(date -u +%Y%m%dT%H%M%SZ)
TMPDIR=$(mktemp -d /tmp/ghostteam-backup.XXXXXX)
trap 'rm -rf "$TMPDIR"' EXIT

# Atomic WAL-safe SQLite online snapshot
python3 - "$DB_PATH" "$TMPDIR/ghostteam.db" << 'PYEOF'
import sqlite3, sys
src = sqlite3.connect(sys.argv[1], timeout=30)
dst = sqlite3.connect(sys.argv[2])
src.backup(dst)
dst.close()
src.close()
PYEOF

gzip -9 -c "$TMPDIR/ghostteam.db" > "$TMPDIR/ghostteam-${TS}.db.gz"
LOCAL_MD5=$(openssl md5 -binary "$TMPDIR/ghostteam-${TS}.db.gz" | base64)

OBJ="${BUCKET}/db/ghostteam-${TS}.db.gz"
gcloud storage cp --quiet "$TMPDIR/ghostteam-${TS}.db.gz" "$OBJ"
REMOTE_MD5=$(gcloud storage objects describe "$OBJ" --format="value(md5_hash)")
if [ "$LOCAL_MD5" != "$REMOTE_MD5" ]; then
  echo "ERROR: DB MD5 mismatch local=${LOCAL_MD5} remote=${REMOTE_MD5}" >&2
  exit 1
fi

PRUNED=0
if [ -d "$MEDIA_DIR" ]; then
  gcloud storage rsync --quiet --recursive "$MEDIA_DIR" "${BUCKET}/media"

  # Prune local MP3 files older than PRUNE_DAYS only after exact MD5 match in GCS.
  while IFS= read -r -d '' mp3; do
    base=$(basename "$mp3")
    remote_obj="${BUCKET}/media/${base}"
    local_mp3_md5=$(openssl md5 -binary "$mp3" | base64)
    remote_mp3_md5=$(gcloud storage objects describe "$remote_obj" --format="value(md5_hash)" 2>/dev/null || true)
    if [ -n "$remote_mp3_md5" ] && [ "$local_mp3_md5" = "$remote_mp3_md5" ]; then
      rm -f "$mp3"
      PRUNED=$((PRUNED + 1))
    fi
  done < <(find "$MEDIA_DIR" -maxdepth 1 -type f -name '*.mp3' -mtime "+${PRUNE_DAYS}" -print0)
fi

echo "BACKUP_OK obj=${OBJ} md5=${REMOTE_MD5} pruned_mp3=${PRUNED}"
