---
id: SS-0009
type: bug
wave: 0
wave_slot: null
category: finance
status: ready
priority: P1
blocked_by: []
claimed_by: null
mode: HITL
parent: null
created_at: "2027-01-01T15:35:00Z"
updated_at: "2027-01-01T15:35:00Z"
---

# Narrow CreateOrUpdateRefund non-tx fallback to SQLSTATE 23505 on uq_refund_idempotency

## Problem and impact
In `internal/postgres/payment_repo.go:1297-1302` (pre-existing from `31b81e9`), when `CreateOrUpdateRefund` fails outside a transaction (`*pgxpool.Pool`) with a non-empty `ref.IdempotencyKey`, it catches **any** database error (including unrelated unique violations like `uq_refunds_reference`, check/FK violations, period-lock rejections, or connectivity failures), loads the existing row by `(payment_id, idempotency_key)`, overwrites `*ref = *existing`, and silently returns `nil`.

This can conceal financial persistence failures and return stale refund state as though the write succeeded.

## Evidence
- Identified during Gate B Dylan Dog Hunter review of `f743454..fix/review-remediation` (`2027-01-01`).
- `internal/postgres/payment_repo.go:1297-1302`: unconditional `if err != nil && ref.IdempotencyKey != nil && *ref.IdempotencyKey != ""` fallback.
- Deliberately kept out of `fix/review-remediation` to preserve narrow remediation scope.

## Acceptance criteria
- [ ] AC-01: Reproduce expected (`uq_refund_idempotency` `23505`) and unexpected (`uq_refunds_reference` `23505`, check/FK violation, DB error) failures against isolated `TEST_DATABASE_URL` (`pg_test`).
- [ ] AC-02: Verify the exact constraint name and SQLSTATE in PostgreSQL 17.
- [ ] AC-03: Permit fallback strictly for `pgconn.PgError` with `Code == "23505"` and `ConstraintName == "uq_refund_idempotency"`.
- [ ] AC-04: Propagate every unrelated error unchanged (with appropriate wrapping).
- [ ] AC-05: Add live regression tests verifying concurrent duplicate requests return the canonical refund without creating duplicates, while unrelated `23505` / check violations return an error.

## Test plan
- `AC-01`..`AC-05` → isolated Neon `pg_test` via `REQUIRE_DB=1` + `ALLOW_REMOTE_TEST_DB=1` → `go test -v ./internal/postgres -run "TestCreateOrUpdateRefund_IdempotencyFallback"`.

## Constraints
- Scope included: `internal/postgres/payment_repo.go:1297-1302` and dedicated live regression test.
- Scope excluded: schema migrations, unrelated refund handlers, push/deploy.
- Database requirement: isolated `TEST_DATABASE_URL` (`pg_test`).
- External side effects: none.

## Decision history
- `2027-01-01`: Created from Gate B Dylan Dog review of `fix/review-remediation` as a separate financial-integrity follow-up. Release remains **HOLD**.
