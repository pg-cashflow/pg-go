---
id: SS-0009
type: bug
wave: 0
wave_slot: null
category: finance
status: done
priority: P1
blocked_by: []
claimed_by: null
mode: HITL
parent: null
created_at: "2027-01-01T15:35:00Z"
updated_at: "2027-01-02T02:30:00Z"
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
- [x] AC-01: Reproduce expected (`uq_refund_idempotency` `23505`) and unexpected (`uq_refunds_reference` `23505`, check/FK violation, DB error) failures against isolated `TEST_DATABASE_URL` (`pg_test`). *(RED reproduced on both unit and live Neon `pg_test`; note: connectivity/lookup error fault injection is covered in the unit suite rather than injected against live `pg_test`.)*
- [x] AC-02: Verify the exact constraint name and SQLSTATE in PostgreSQL 17. *(Verified against `migrations/020_gateway_unmatched_and_refunds.sql:220` and live Neon `pg_test`: SQLSTATE `23505` with `ConstraintName == "uq_refund_idempotency"`, distinct from `"uq_refunds_reference"`.)*
- [x] AC-03: Permit fallback strictly for `pgconn.PgError` with `Code == "23505"` and `ConstraintName == "uq_refund_idempotency"`. *(Implemented in `internal/postgres/payment_repo.go:1298-1301`, also guarded by `!hasCtxTx && !isDBTx` via `TxFromContext(ctx)` and `r.db.(pgx.Tx)`.)*
- [x] AC-04: Propagate every unrelated error unchanged (with appropriate wrapping). *(Unrelated errors fall through to `return err`; lookup failure after a legitimate `23505` on `uq_refund_idempotency` preserves both errors via dual `%w`.)*
- [x] AC-05: Add live regression tests verifying concurrent duplicate requests return the canonical refund without creating duplicates, while unrelated `23505` / check violations return an error. *(Added `TestCreateOrUpdateRefund_IdempotencyFallback_Unit` [8/8 PASS] and `TestCreateOrUpdateRefund_IdempotencyFallback_LivePG` [6/6 PASS], including 4-worker concurrent duplicate test and real `pgx.Tx` `23505` without `25P02`.)*

## Test plan
- `AC-01`..`AC-05` → isolated Neon `pg_test` via `REQUIRE_DB=1` + `ALLOW_REMOTE_TEST_DB=1` → `go test -v ./internal/postgres -run "TestCreateOrUpdateRefund_IdempotencyFallback"`.

## Constraints
- Scope included: `internal/postgres/payment_repo.go:1297-1302` and dedicated live regression test.
- Scope excluded: schema migrations, unrelated refund handlers, push/deploy.
- Database requirement: isolated `TEST_DATABASE_URL` (`pg_test`).
- External side effects: none.

## Decision history
- `2027-01-01`: Created from Gate B Dylan Dog review of `fix/review-remediation` as a separate financial-integrity follow-up. Release remains **HOLD**.
- `2027-01-02`: **Implemented & committed** on dedicated branch `fix/ss-0009-refund-idempotency-fallback` as `65e5c05` (base frozen `fix/review-remediation` at `67281f3`):
  - `internal/postgres/payment_repo.go:1297-1312`: narrowed fallback strictly to `!hasCtxTx && !isDBTx && errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "uq_refund_idempotency"`, preserving both `err` and `getErr` via dual `%w` on lookup failure.
  - `internal/postgres/ss0009_refund_idempotency_fallback_test.go`: 8/8 unit subtests PASS, 6/6 live Neon `pg_test` subtests PASS (`TestREF02_CreateOrUpdateRefund*` 3/3 PASS; `ok github.com/pg-cashflow/pg-go/internal/postgres 17.042s`).
  - `go vet ./...`: PASS (exit 0).
  - `go build ./...`: PASS (exit 0).
  - **Remaining qualification (unchanged, outside SS-0009 scope):** `go test -short ./internal/postgres ./internal/api ./internal/jobs` passed `internal/postgres` (`12.841s`) and `internal/jobs` (`0.521s`), with 6 pre-existing unrelated `internal/api` failures tracked separately (`TestFeatureBudget_OwnerUpsertsAndManagerIsRefused`, `TestClassifyBankTransaction_Success`, `TestConfirmBankTransactionMatch_Success`, `TestRefundBankTransaction_Success`, `TestTenantAadhaarValidatesLast4Format`, `TestTenantAadhaarPersistsNameOverride`).
- `2027-01-02`: **Final independent Dylan Dog Hunter re-review** (`67281f3..65e5c05`): **`Ready to Close`** — 0 Critical, 0 Important, 0 Minor (`>=60` confidence). All prior review findings verified resolved (`TxFromContext(ctx)` guard, `23P01` + `uq_refund_idempotency` unit test, real `pgx.Tx` `23505` live subtest). Moved to `_done/`. No push, PR, merge, migration, or deployment. Production remains **HOLD**.
