#!/usr/bin/env bash
# Daily Postgres dump → gzip → rclone upload to Cloudflare R2.
# Expected secrets/env: DATABASE_URL, R2_BUCKET, R2_ENDPOINT, R2_ACCESS_KEY_ID,
# R2_SECRET_ACCESS_KEY, and optionally RCLONE_CONFIG_R2_TYPE=s3.
set -euo pipefail
umask 077

: "${DATABASE_URL:?DATABASE_URL is required}"
: "${R2_BUCKET:?R2_BUCKET is required}"
: "${R2_ENDPOINT:?R2_ENDPOINT is required}"
: "${R2_ACCESS_KEY_ID:?R2_ACCESS_KEY_ID is required}"
: "${R2_SECRET_ACCESS_KEY:?R2_SECRET_ACCESS_KEY is required}"

APP_ENV="${APP_ENV:-production}"
case "$APP_ENV" in
  development|dev|test|local)
    ;;
  *)
    : "${BACKUP_AGE_RECIPIENT:?BACKUP_AGE_RECIPIENT must be set in ${APP_ENV}}"
    command -v age >/dev/null 2>&1 || { echo "age executable is required for encrypted backups" >&2; exit 1; }
    ;;
esac

STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT
OUT="${TMP_DIR}/pg-go-backup-${STAMP}.sql.gz"
ARTIFACT="$OUT"
REMOTE_EXT="sql.gz"

echo "Dumping database to ${OUT}"
pg_dump "$DATABASE_URL" | gzip -c > "$OUT"

if [[ -n "${BACKUP_AGE_RECIPIENT:-}" ]]; then
  ARTIFACT="${OUT}.age"
  REMOTE_EXT="sql.gz.age"
  age --recipient "$BACKUP_AGE_RECIPIENT" --output "$ARTIFACT" "$OUT"
  rm -f "$OUT"
fi

# Configure an ephemeral rclone remote named "r2" (S3-compatible).
export RCLONE_CONFIG_R2_TYPE="${RCLONE_CONFIG_R2_TYPE:-s3}"
export RCLONE_CONFIG_R2_PROVIDER="${RCLONE_CONFIG_R2_PROVIDER:-Cloudflare}"
export RCLONE_CONFIG_R2_ACCESS_KEY_ID="$R2_ACCESS_KEY_ID"
export RCLONE_CONFIG_R2_SECRET_ACCESS_KEY="$R2_SECRET_ACCESS_KEY"
export RCLONE_CONFIG_R2_ENDPOINT="$R2_ENDPOINT"
export RCLONE_CONFIG_R2_ACL="${RCLONE_CONFIG_R2_ACL:-private}"
export RCLONE_CONFIG_R2_NO_CHECK_BUCKET="${RCLONE_CONFIG_R2_NO_CHECK_BUCKET:-true}"

DEST="r2:${R2_BUCKET}/pg-go/${STAMP}.${REMOTE_EXT}"
echo "Uploading to ${DEST}"
rclone copyto "$ARTIFACT" "$DEST" --s3-upload-concurrency 4

echo "Backup complete: ${DEST}"
