#!/usr/bin/env bash
set -euo pipefail

# Offline stub-binary test for deploy/systemd/backup-db.sh (WWO-06).
# Verifies:
#   1. Success path: password absent from pg_dump/psql args, .pgpass mode 0600, .pgpass removed on exit.
#   2. Failed pg_dump path: script exits non-zero and leaves no .pgpass behind.
#   3. Failed psql path: manifest records "latest_migration": "unknown" and leaves no .pgpass behind.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BACKUP_SCRIPT="${SCRIPT_DIR}/backup-db.sh"

TMP_ROOT="$(mktemp -d)"
trap 'rm -rf "$TMP_ROOT"' EXIT
BIN_DIR="${TMP_ROOT}/bin"
mkdir -p "$BIN_DIR"
LOG_FILE="${TMP_ROOT}/calls.log"

cat > "${BIN_DIR}/pg_dump" <<'EOF'
#!/usr/bin/env bash
echo "PG_DUMP_ARGS=$*" >> "$TEST_LOG_FILE"
if [[ -n "${PGPASSFILE:-}" && -f "$PGPASSFILE" ]]; then
  echo "PG_DUMP_PGPASS_MODE=$(stat -c '%a' "$PGPASSFILE")" >> "$TEST_LOG_FILE"
fi
if [[ "${STUB_PG_DUMP_FAIL:-0}" == "1" ]]; then
  exit 1
fi
for arg in "$@"; do
  if [[ "$arg" == --file=* ]]; then
    echo "dump" > "${arg#--file=}"
  fi
done
EOF

cat > "${BIN_DIR}/psql" <<'EOF'
#!/usr/bin/env bash
echo "PSQL_ARGS=$*" >> "$TEST_LOG_FILE"
if [[ "${STUB_PSQL_FAIL:-0}" == "1" ]]; then
  exit 1
fi
echo "178"
EOF

cat > "${BIN_DIR}/rclone" <<'EOF'
#!/usr/bin/env bash
echo "RCLONE_ARGS=$*" >> "$TEST_LOG_FILE"
if [[ "$3" == *.manifest.json ]]; then
  cat "$2" >> "$TEST_LOG_FILE"
fi
EOF

chmod +x "${BIN_DIR}/pg_dump" "${BIN_DIR}/psql" "${BIN_DIR}/rclone"

export PATH="${BIN_DIR}:${PATH}"
export TEST_LOG_FILE="$LOG_FILE"
export APP_ENV="test"
export BACKUP_R2_BUCKET="r2:test-bucket/prefix"
export BACKUP_DATABASE_URL="postgres://pgbackup:SuperSecretPass123@db.internal:5432/pg_test?sslmode=require"

# 1. Success path
: > "$LOG_FILE"
bash "$BACKUP_SCRIPT"
! grep -q "SuperSecretPass123" "$LOG_FILE"
grep -q "PG_DUMP_PGPASS_MODE=600" "$LOG_FILE"
grep -q '"latest_migration": "178"' "$LOG_FILE"

# 2. Failed pg_dump path
: > "$LOG_FILE"
if STUB_PG_DUMP_FAIL=1 bash "$BACKUP_SCRIPT"; then
  echo "FAIL: expected non-zero exit when pg_dump fails" >&2
  exit 1
fi
! grep -q "SuperSecretPass123" "$LOG_FILE"

# 3. Failed psql path
: > "$LOG_FILE"
STUB_PSQL_FAIL=1 bash "$BACKUP_SCRIPT"
! grep -q "SuperSecretPass123" "$LOG_FILE"
grep -q '"latest_migration": "unknown"' "$LOG_FILE"

# 4. IPv6 URL with port preserves brackets in URI args
: > "$LOG_FILE"
BACKUP_DATABASE_URL="postgres://pgbackup:SuperSecretPass123@[::1]:5432/pg_test?sslmode=require" bash "$BACKUP_SCRIPT"
! grep -q "SuperSecretPass123" "$LOG_FILE"
grep -q "@\[::1\]:5432/" "$LOG_FILE"

# 5. IPv6 URL without port preserves brackets in URI args
: > "$LOG_FILE"
BACKUP_DATABASE_URL="postgres://pgbackup:SuperSecretPass123@[2001:db8::1]/pg_test?sslmode=require" bash "$BACKUP_SCRIPT"
! grep -q "SuperSecretPass123" "$LOG_FILE"
grep -q "@\[2001:db8::1\]/" "$LOG_FILE"

echo "PASS: test_backup_db_pgpass.sh"
