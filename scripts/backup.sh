#!/usr/bin/env bash
# Database Backup Script
# Creates a compressed PostgreSQL dump and uploads to Cloudflare R2 if configured,
# or saves to a local backup directory.
set -euo pipefail
umask 077

: "${DATABASE_URL:?DATABASE_URL is required}"

APP_ENV="${APP_ENV:-production}"
case "$APP_ENV" in
  development|dev|test|local)
    ;;
  *)
    : "${BACKUP_AGE_RECIPIENT:?BACKUP_AGE_RECIPIENT must be set in ${APP_ENV}}"
    command -v age >/dev/null 2>&1 || { echo "age executable is required for encrypted backups" >&2; exit 1; }
    ;;
esac

BACKUP_DIR="${BACKUP_DIR:-/tmp/pg-backups}"
mkdir -p "$BACKUP_DIR"

STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT
TMP_OUT="${TMP_DIR}/pg-go-backup-${STAMP}.sql.gz"

echo "Creating compressed backup..."
pg_dump "$DATABASE_URL" | gzip -c > "$TMP_OUT"

if [[ -n "${BACKUP_AGE_RECIPIENT:-}" ]]; then
  OUT="${BACKUP_DIR}/pg-go-backup-${STAMP}.sql.gz.age"
  age --recipient "$BACKUP_AGE_RECIPIENT" --output "$OUT" "$TMP_OUT"
  rm -f "$TMP_OUT"
else
  OUT="${BACKUP_DIR}/pg-go-backup-${STAMP}.sql.gz"
  mv "$TMP_OUT" "$OUT"
fi
echo "Backup created successfully ($(du -h "$OUT" | cut -f1))."

# If R2 environment variables are present, upload via rclone
if [[ -n "${R2_BUCKET:-}" && -n "${R2_ENDPOINT:-}" && -n "${R2_ACCESS_KEY_ID:-}" && -n "${R2_SECRET_ACCESS_KEY:-}" ]]; then
    export RCLONE_CONFIG_R2_TYPE="${RCLONE_CONFIG_R2_TYPE:-s3}"
    export RCLONE_CONFIG_R2_PROVIDER="${RCLONE_CONFIG_R2_PROVIDER:-Cloudflare}"
    export RCLONE_CONFIG_R2_ACCESS_KEY_ID="$R2_ACCESS_KEY_ID"
    export RCLONE_CONFIG_R2_SECRET_ACCESS_KEY="$R2_SECRET_ACCESS_KEY"
    export RCLONE_CONFIG_R2_ENDPOINT="$R2_ENDPOINT"
    export RCLONE_CONFIG_R2_ACL="${RCLONE_CONFIG_R2_ACL:-private}"
    export RCLONE_CONFIG_R2_NO_CHECK_BUCKET="${RCLONE_CONFIG_R2_NO_CHECK_BUCKET:-true}"

    DEST="r2:${R2_BUCKET}/pg-go/$(basename "$OUT")"
    echo "Uploading to R2: ${DEST}..."
    rclone copyto "$OUT" "$DEST" --s3-upload-concurrency 4
    echo "R2 upload complete."
fi

echo "Backup process finished: ${OUT}"
