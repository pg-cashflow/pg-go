#!/usr/bin/env bash
set -euo pipefail

# Repeatable offline verification harness for Chunks 2–5 (pg-go + optional pg-react).
# Never connects to remote databases; unsets DB env vars before running Go tests.
#
# Usage:
#   bash scripts/verify/run_chunk2_5_offline.sh
#   RUN_RACE=1 bash scripts/verify/run_chunk2_5_offline.sh
#   PG_REACT_DIR=../pg-react bash scripts/verify/run_chunk2_5_offline.sh

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
PG_REACT_DIR="${PG_REACT_DIR:-${REPO_ROOT}/../pg-react}"
RUN_RACE="${RUN_RACE:-0}"
FAILURES=0

cd "$REPO_ROOT"
unset TEST_DATABASE_URL DATABASE_URL DATABASE_URL_UNPOOLED STAGING_DATABASE_URL STAGING_DATABASE_URL_UNPOOLED PROD_DATABASE_URL REQUIRE_DB ALLOW_REMOTE_TEST_DB || true

run_step() {
  local name="$1"
  shift
  echo
  echo "=== [STEP] ${name} ==="
  if "$@"; then
    echo "=== [PASS] ${name} ==="
  else
    echo "=== [FAIL] ${name} (exit $?) ==="
    FAILURES=$((FAILURES + 1))
  fi
}

run_step "go version" go version
run_step "go vet ./..." go vet ./...
run_step "Gate 07 lock-safety linter" go test -count=1 -v -run TestGate07_LockSafetyStaticLinter ./internal/postgres

RACE_FLAG=""
if [[ "$RUN_RACE" == "1" ]]; then
  RACE_FLAG="-race"
fi

# shellcheck disable=SC2086
run_step "Chunk 2-5 core Go tests (${RACE_FLAG:-no-race})" \
  go test ${RACE_FLAG} -count=1 \
    ./internal/config \
    ./internal/auth \
    ./internal/kyc \
    ./internal/finance \
    ./internal/api \
    ./internal/postgres \
    ./cmd/mfa-bootstrap \
    ./cmd/join-pending-expiry \
    ./cmd/cashfree-poll \
    ./cmd/kyc-expiry

run_step "backup-db.sh pgpass offline stub test" bash deploy/systemd/tests/test_backup_db_pgpass.sh

if [[ -d "$PG_REACT_DIR" ]]; then
  run_step "pg-react lint (oxlint + palette + typography + i18n + policy parity)" \
    env --chdir="$PG_REACT_DIR" npm run lint
  run_step "pg-react error-code parity vs pg-go" \
    env --chdir="$PG_REACT_DIR" PG_GO_ERROR_CODES="${REPO_ROOT}/internal/apierr/error-codes.json" npm run check:error-codes
  run_step "pg-react test (check-company + tsc -b + vitest)" \
    env --chdir="$PG_REACT_DIR" npm test
else
  echo "=== [SKIP] pg-react not found at ${PG_REACT_DIR} ==="
fi

echo
echo "=== SUMMARY ==="
echo "Total failed steps: ${FAILURES}"
exit "$FAILURES"
