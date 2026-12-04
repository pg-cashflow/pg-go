#!/usr/bin/env bash
set -euo pipefail
umask 077

# Nightly PostgreSQL backup to Cloudflare R2 (custom archive + manifest).
# Required environment variables:
#   BACKUP_DATABASE_URL  - PostgreSQL URI for a role permitted to read all rows across RLS tables (never pgapp_app).
#   BACKUP_R2_BUCKET     - Cloudflare R2 bucket/prefix (e.g., r2:pg-cashflow-backups/prod or s3://pg-cashflow-backups/prod).
# Optional:
#   R2_ENDPOINT_URL      - Required when using AWS CLI for R2 (e.g., https://<account_id>.r2.cloudflarestorage.com).
#   BACKUP_UPLOAD_TOOL   - "rclone" (default) or "aws".
#   BACKUP_AGE_RECIPIENT - age public key for client-side encryption before upload (recommended).

: "${BACKUP_DATABASE_URL:?BACKUP_DATABASE_URL must be set}"
: "${BACKUP_R2_BUCKET:?BACKUP_R2_BUCKET must be set}"

APP_ENV="${APP_ENV:-production}"
case "$APP_ENV" in
  development|dev|test|local)
    ;;
  *)
    : "${BACKUP_AGE_RECIPIENT:?BACKUP_AGE_RECIPIENT must be set in ${APP_ENV}}"
    command -v age >/dev/null 2>&1 || { echo "age executable is required for encrypted backups" >&2; exit 1; }
    ;;
esac

UPLOAD_TOOL="${BACKUP_UPLOAD_TOOL:-rclone}"
STAMP_UTC="$(date -u +%Y%m%dT%H%M%SZ)"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

DUMP_FILE="${TMP_DIR}/pg_cashflow_${STAMP_UTC}.dump"
ARTIFACT_FILE="$DUMP_FILE"
MANIFEST_FILE="${TMP_DIR}/pg_cashflow_${STAMP_UTC}.manifest.json"

pg_dump \
  --format=custom \
  --no-owner \
  --no-privileges \
  --file="$DUMP_FILE" \
  "$BACKUP_DATABASE_URL"

if [[ -n "${BACKUP_AGE_RECIPIENT:-}" ]]; then
  ARTIFACT_FILE="${DUMP_FILE}.age"
  age --recipient "$BACKUP_AGE_RECIPIENT" --output "$ARTIFACT_FILE" "$DUMP_FILE"
  rm -f "$DUMP_FILE"
fi

SHA256_SUM="$(sha256sum "$ARTIFACT_FILE" | awk '{print $1}')"
BYTE_SIZE="$(wc -c < "$ARTIFACT_FILE" | tr -d '[:space:]')"
LATEST_MIGRATION="$(psql "$BACKUP_DATABASE_URL" -Atqc "SELECT COALESCE(MAX(version::text), 'unknown') FROM schema_migrations" 2>/dev/null || echo "unknown")"

cat > "$MANIFEST_FILE" <<EOF
{
  "timestamp_utc": "${STAMP_UTC}",
  "artifact": "$(basename "$ARTIFACT_FILE")",
  "sha256": "${SHA256_SUM}",
  "size_bytes": ${BYTE_SIZE},
  "latest_migration": "${LATEST_MIGRATION}",
  "encrypted": $( [[ -n "${BACKUP_AGE_RECIPIENT:-}" ]] && echo "true" || echo "false" )
}
EOF

DEST_BASE="${BACKUP_R2_BUCKET%/}/${STAMP_UTC}"

case "$UPLOAD_TOOL" in
  rclone)
    rclone copyto "$ARTIFACT_FILE" "${DEST_BASE}/$(basename "$ARTIFACT_FILE")"
    rclone copyto "$MANIFEST_FILE" "${DEST_BASE}/$(basename "$MANIFEST_FILE")"
    ;;
  aws)
    : "${R2_ENDPOINT_URL:?R2_ENDPOINT_URL must be set when BACKUP_UPLOAD_TOOL=aws}"
    aws s3 cp "$ARTIFACT_FILE" "${DEST_BASE}/$(basename "$ARTIFACT_FILE")" --endpoint-url "$R2_ENDPOINT_URL"
    aws s3 cp "$MANIFEST_FILE" "${DEST_BASE}/$(basename "$MANIFEST_FILE")" --endpoint-url "$R2_ENDPOINT_URL"
    ;;
  *)
    echo "Unsupported BACKUP_UPLOAD_TOOL: $UPLOAD_TOOL (expected 'rclone' or 'aws')" >&2
    exit 1
    ;;
esac

echo "Backup completed: ${DEST_BASE}/$(basename "$ARTIFACT_FILE") (sha256=${SHA256_SUM})"
