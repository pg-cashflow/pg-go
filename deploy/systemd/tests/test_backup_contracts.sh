#!/usr/bin/env bash
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
TMP_BASE="$(mktemp -d)"
trap 'rm -rf "$TMP_BASE"' EXIT

STUB_BIN="${TMP_BASE}/bin"
mkdir -p "$STUB_BIN"
LOG_FILE="${TMP_BASE}/calls.log"

cat > "${STUB_BIN}/pg_dump" <<'EOF'
#!/usr/bin/env bash
echo "pg_dump $*" >> "${TEST_LOG_FILE}"
for arg in "$@"; do
  if [[ "$arg" == --file=* ]]; then
    echo "dummy-dump" > "${arg#--file=}"
    exit 0
  fi
done
echo "dummy-sql"
EOF

cat > "${STUB_BIN}/rclone" <<'EOF'
#!/usr/bin/env bash
echo "rclone $*" >> "${TEST_LOG_FILE}"
EOF

cat > "${STUB_BIN}/sha256sum" <<'EOF'
#!/usr/bin/env bash
echo "0000000000000000000000000000000000000000000000000000000000000000  $1"
EOF

chmod +x "${STUB_BIN}/pg_dump" "${STUB_BIN}/rclone" "${STUB_BIN}/sha256sum"

# 1. Standalone scripts/backup-r2.sh must fail when R2_BUCKET is missing.
if env -i PATH="${STUB_BIN}:/usr/bin:/bin" APP_ENV="test" \
  DATABASE_URL="postgres://u:p@localhost/db" \
  R2_ENDPOINT="https://r2.example" \
  R2_ACCESS_KEY_ID="ak" R2_SECRET_ACCESS_KEY="sk" \
  bash "${REPO_ROOT}/scripts/backup-r2.sh" >/dev/null 2>&1; then
  echo "FAIL: backup-r2.sh should fail when R2_BUCKET is unset" >&2
  exit 1
fi

# 2. Standalone scripts/backup-r2.sh must fail in production when BACKUP_AGE_RECIPIENT is missing.
if env -i PATH="${STUB_BIN}:/usr/bin:/bin" APP_ENV="production" \
  DATABASE_URL="postgres://u:p@localhost/db" \
  R2_BUCKET="pg-backups" R2_ENDPOINT="https://r2.example" \
  R2_ACCESS_KEY_ID="ak" R2_SECRET_ACCESS_KEY="sk" \
  bash "${REPO_ROOT}/scripts/backup-r2.sh" >/dev/null 2>&1; then
  echo "FAIL: backup-r2.sh should require BACKUP_AGE_RECIPIENT in production" >&2
  exit 1
fi

# 3. Standalone scripts/backup-r2.sh constructs r2:<R2_BUCKET>/pg-go-backup-*.sql.gz
: > "$LOG_FILE"
env -i PATH="${STUB_BIN}:/usr/bin:/bin" TEST_LOG_FILE="$LOG_FILE" APP_ENV="test" \
  DATABASE_URL="postgres://u:p@localhost/db" \
  R2_BUCKET="pg-backups" R2_ENDPOINT="https://r2.example" \
  R2_ACCESS_KEY_ID="ak" R2_SECRET_ACCESS_KEY="sk" \
  bash "${REPO_ROOT}/scripts/backup-r2.sh" >/dev/null

grep -qE "rclone copyto .* r2:pg-backups/pg-go/.*\.sql\.gz" "$LOG_FILE" || {
  echo "FAIL: backup-r2.sh did not construct expected R2 destination" >&2
  cat "$LOG_FILE" >&2
  exit 1
}

# 4. Systemd deploy/systemd/backup-db.sh must fail when BACKUP_R2_BUCKET is missing.
if env -i PATH="${STUB_BIN}:/usr/bin:/bin" APP_ENV="test" \
  BACKUP_DATABASE_URL="postgres://u:p@localhost/db" \
  bash "${REPO_ROOT}/deploy/systemd/backup-db.sh" >/dev/null 2>&1; then
  echo "FAIL: backup-db.sh should fail when BACKUP_R2_BUCKET is unset" >&2
  exit 1
fi

# 5. Systemd deploy/systemd/backup-db.sh must fail in production when BACKUP_AGE_RECIPIENT is missing.
if env -i PATH="${STUB_BIN}:/usr/bin:/bin" APP_ENV="production" \
  BACKUP_DATABASE_URL="postgres://u:p@localhost/db" \
  BACKUP_R2_BUCKET="r2:pg-backups/prod" \
  bash "${REPO_ROOT}/deploy/systemd/backup-db.sh" >/dev/null 2>&1; then
  echo "FAIL: backup-db.sh should require BACKUP_AGE_RECIPIENT in production" >&2
  exit 1
fi

# 6. Systemd deploy/systemd/backup-db.sh constructs <BACKUP_R2_BUCKET>/pg_cashflow_*.dump and manifest.
: > "$LOG_FILE"
env -i PATH="${STUB_BIN}:/usr/bin:/bin" TEST_LOG_FILE="$LOG_FILE" APP_ENV="test" \
  BACKUP_DATABASE_URL="postgres://u:p@localhost/db" \
  BACKUP_R2_BUCKET="r2:pg-backups/prod" \
  bash "${REPO_ROOT}/deploy/systemd/backup-db.sh" >/dev/null

grep -qE "rclone copyto .* r2:pg-backups/prod/.*/pg_cashflow_.*\.dump" "$LOG_FILE" || {
  echo "FAIL: backup-db.sh did not upload dump to expected BACKUP_R2_BUCKET destination" >&2
  cat "$LOG_FILE" >&2
  exit 1
}
grep -qE "rclone copyto .* r2:pg-backups/prod/.*/pg_cashflow_.*\.manifest\.json" "$LOG_FILE" || {
  echo "FAIL: backup-db.sh did not upload manifest to expected BACKUP_R2_BUCKET destination" >&2
  cat "$LOG_FILE" >&2
  exit 1
}

echo "PASS: all backup contract tests passed"
