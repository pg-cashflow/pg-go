#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
PASS=0
FAIL=0

assert_ok() {
  local name="$1"
  shift
  if "$@"; then
    echo "PASS: $name"
    PASS=$((PASS + 1))
  else
    echo "FAIL: $name" >&2
    FAIL=$((FAIL + 1))
  fi
}

assert_fail() {
  local name="$1"
  shift
  if "$@"; then
    echo "FAIL (expected non-zero): $name" >&2
    FAIL=$((FAIL + 1))
  else
    echo "PASS: $name"
    PASS=$((PASS + 1))
  fi
}

# 1. C10-01: Every .timer in deploy/systemd must be listed in install.sh
test_install_lists_all_timers() {
  local install_sh="${ROOT_DIR}/deploy/systemd/install.sh"
  local timer_file base_name
  local count=0
  for timer_file in "${ROOT_DIR}"/deploy/systemd/*.timer; do
    base_name="$(basename "$timer_file" .timer)"
    grep -q "\"${base_name}\"" "$install_sh" || {
      echo "missing timer in install.sh: ${base_name}" >&2
      return 1
    }
    count=$((count + 1))
  done
  [[ "$count" -eq 12 ]]
}

# Create isolated stub bin for backup script tests
STUB_BIN="$(mktemp -d)"
trap 'rm -rf "$STUB_BIN"' EXIT

cat > "${STUB_BIN}/pg_dump" <<'EOF'
#!/usr/bin/env bash
out=""
for arg in "$@"; do
  case "$arg" in
    --file=*) out="${arg#--file=}" ;;
  esac
done
if [[ -n "$out" ]]; then
  printf 'DUMMY_PG_DUMP' > "$out"
else
  printf 'DUMMY_PG_DUMP'
fi
EOF

cat > "${STUB_BIN}/age" <<'EOF'
#!/usr/bin/env bash
out=""
in=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --recipient|-r) shift 2 ;;
    --output|-o) out="$2"; shift 2 ;;
    *) in="$1"; shift ;;
  esac
done
printf 'AGE_ENCRYPTED:%s' "$(cat "$in")" > "$out"
EOF

cat > "${STUB_BIN}/psql" <<'EOF'
#!/usr/bin/env bash
echo "154"
EOF

cat > "${STUB_BIN}/rclone" <<'EOF'
#!/usr/bin/env bash
if [[ "${MOCK_RCLONE_FAIL:-0}" == "1" ]]; then
  exit 1
fi
exit 0
EOF

chmod +x "${STUB_BIN}/pg_dump" "${STUB_BIN}/age" "${STUB_BIN}/psql" "${STUB_BIN}/rclone"

# 2. C10-02: backup-db.sh must fail closed without BACKUP_AGE_RECIPIENT in production
test_backup_db_requires_age_in_prod() {
  env -i PATH="${STUB_BIN}:${PATH}" \
    BACKUP_DATABASE_URL="postgres://user:pass@localhost:5432/db" \
    BACKUP_R2_BUCKET="r2:bucket/prod" \
    APP_ENV="production" \
    bash "${ROOT_DIR}/deploy/systemd/backup-db.sh" >/dev/null 2>&1
}

# 3. C10-02: backup-db.sh succeeds with BACKUP_AGE_RECIPIENT and cleans temp dir even on rclone failure
test_backup_db_encrypts_and_cleans_on_fail() {
  local tmp_root
  tmp_root="$(mktemp -d)"
  ! env -i PATH="${STUB_BIN}:${PATH}" TMPDIR="$tmp_root" MOCK_RCLONE_FAIL=1 \
    BACKUP_DATABASE_URL="postgres://user:pass@localhost:5432/db" \
    BACKUP_R2_BUCKET="r2:bucket/prod" \
    BACKUP_AGE_RECIPIENT="age1testrecipient" \
    APP_ENV="production" \
    bash "${ROOT_DIR}/deploy/systemd/backup-db.sh" >/dev/null 2>&1
  local leftover
  leftover="$(find "$tmp_root" -mindepth 1 | wc -l)"
  rm -rf "$tmp_root"
  [[ "$leftover" -eq 0 ]]
}

# 4. C10-02: backup-r2.sh must fail closed without BACKUP_AGE_RECIPIENT in production
test_backup_r2_requires_age_in_prod() {
  env -i PATH="${STUB_BIN}:${PATH}" \
    DATABASE_URL="postgres://user:pass@localhost:5432/db" \
    R2_BUCKET="bucket" \
    R2_ENDPOINT="https://example.r2.cloudflarestorage.com" \
    R2_ACCESS_KEY_ID="k" \
    R2_SECRET_ACCESS_KEY="s" \
    APP_ENV="production" \
    bash "${ROOT_DIR}/scripts/backup-r2.sh" >/dev/null 2>&1
}

# 5. C10-02: backup.sh must fail closed without BACKUP_AGE_RECIPIENT in production
test_backup_sh_requires_age_in_prod() {
  local bdir
  bdir="$(mktemp -d)"
  local rc=0
  env -i PATH="${STUB_BIN}:${PATH}" \
    DATABASE_URL="postgres://user:pass@localhost:5432/db" \
    BACKUP_DIR="$bdir" \
    APP_ENV="production" \
    bash "${ROOT_DIR}/scripts/backup.sh" >/dev/null 2>&1 || rc=$?
  rm -rf "$bdir"
  return "$rc"
}

# 6. C10-02: backup.sh with BACKUP_AGE_RECIPIENT leaves only .age file, no plaintext .sql.gz
test_backup_sh_encrypts_only_age() {
  local bdir
  bdir="$(mktemp -d)"
  env -i PATH="${STUB_BIN}:${PATH}" \
    DATABASE_URL="postgres://user:pass@localhost:5432/db" \
    BACKUP_DIR="$bdir" \
    BACKUP_AGE_RECIPIENT="age1testrecipient" \
    APP_ENV="production" \
    bash "${ROOT_DIR}/scripts/backup.sh" >/dev/null 2>&1
  local gz_count age_count
  gz_count="$(find "$bdir" -name '*.sql.gz' | wc -l)"
  age_count="$(find "$bdir" -name '*.sql.gz.age' | wc -l)"
  rm -rf "$bdir"
  [[ "$gz_count" -eq 0 && "$age_count" -eq 1 ]]
}

# 7. C10-05: ci.yml disables persist-credentials on both checkouts in frontend job
test_ci_yml_no_persist_creds() {
  local ci_yml="${ROOT_DIR}/.github/workflows/ci.yml"
  local count
  count="$(grep -c 'persist-credentials: false' "$ci_yml" || true)"
  [[ "$count" -ge 2 ]]
}

# 8. C10-06: ci.yml runs npm audit in frontend job
test_ci_yml_runs_npm_audit() {
  local ci_yml="${ROOT_DIR}/.github/workflows/ci.yml"
  grep -q 'npm audit' "$ci_yml"
}

assert_ok   "C10-01 install.sh includes all 12 systemd timers" test_install_lists_all_timers
assert_fail "C10-02 backup-db.sh fails without BACKUP_AGE_RECIPIENT in prod" test_backup_db_requires_age_in_prod
assert_ok   "C10-02 backup-db.sh cleans tmp on rclone failure" test_backup_db_encrypts_and_cleans_on_fail
assert_fail "C10-02 backup-r2.sh fails without BACKUP_AGE_RECIPIENT in prod" test_backup_r2_requires_age_in_prod
assert_fail "C10-02 backup.sh fails without BACKUP_AGE_RECIPIENT in prod" test_backup_sh_requires_age_in_prod
assert_ok   "C10-02 backup.sh produces only .age artifact" test_backup_sh_encrypts_only_age
assert_ok   "C10-05 ci.yml sets persist-credentials: false" test_ci_yml_no_persist_creds
assert_ok   "C10-06 ci.yml runs npm audit" test_ci_yml_runs_npm_audit

echo "Summary: ${PASS} passed, ${FAIL} failed"
[[ "$FAIL" -eq 0 ]]
