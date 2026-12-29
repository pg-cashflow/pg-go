# Bulk Mark-Paid — Engineering Manager Delivery Plan

**Date:** 2026-12-29
**Feature:** `bulk-mark-paid`
**Status:** Proposed (Phase 3 complete; **PAUSED** awaiting user approval before Phase 4 Sixth Sense implementation)
**Canonical ADR:** `docs/adr/038-bulk-mark-paid-atomic-batch.md`

## Execution Mode & Workflow Handoff

- **Execution engine:** Sixth Sense (`test-driven-development` + `backend-engineering-discipline` + `verification-before-completion` + read-only `requesting-code-review` / Dylan Dog + Opus second opinion).
- **Recommended concurrency:** **Serial vertical slices** (all slices share tightly coupled schema, `internal/payment`, `internal/postgres`, and `internal/api` contracts; serial execution avoids merge friction and keeps PostgreSQL `REQUIRE_DB=1` integration checks deterministic).
- **Backend discipline references to load in Phase 4:** `think-before-coding`, `auth-and-authorization`, `security-discipline`, `query-discipline`, `migration-safety`, `idempotency-and-side-effects`, `error-handling-as-design`, `testing-with-discernment`.

## Ordered Task Breakdown (Half-Day Vertical Slices)

| Order | Slice | Owner Lens | Estimate | Depends On | Deliverable & Verification Check |
|---|---|---|---|---|---|
| **T1** | **Schema Migration `196` & RLS** | DBA + SDE | 0.5 day | User approval | `migrations/196_bulk_mark_paid_batches.sql` (`SET lock_timeout = '5s'`, `bulk_mark_paid_batches` + indexes + `FORCE ROW LEVEL SECURITY` + `payments.batch_ref` + partial index). Verify: `TestGate07_LockSafetyStaticLinter` + live migration apply + RLS cross-property test. |
| **T2** | **Tx-Aware OTP Consumption & Domain Helpers** | SDE + Security | 0.25 day | T1 | `OTPRepo.MarkUsed` uses `TxFromContext(ctx)` while `IncrementAttempts` stays on `r.pool`; add `domain.PaymentIntentStatus.IsBlockingManualSettlement()` and `auth.PurposeBulkMarkPaid = "bulk_mark_paid"`. Verify: unit + live PG test proving tx rollback preserves `attempts` while reverting `used=FALSE`. |
| **T3** | **Repository Layer (`BulkMarkPaidRepo` + `PaymentRepo.batch_ref`)** | SDE + DBA | 0.5 day | T1 | `internal/postgres/bulk_mark_paid_repo.go` (CreateSnapshot, GetByRefForUpdate, LookupByIdempotencyKey, FindBlockingIntentsAndQuarantine, MarkConfirmed) + `PaymentRepo.Create` writes `batch_ref`. Verify: live PG17 repository tests + `EXPLAIN ANALYZE` on intent/quarantine fence queries. |
| **T4** | **Domain Service (`internal/payment/bulk_cash.go`)** | SDE + Senior | 0.5 day | T2, T3 | Preview (dedup, 50-cap, Cashfree/quarantine skip, canonical SHA-256 `payload_hash`, 10m TTL, 0-eligible no-persist), Step-Up (owner/property/expiry check → `RequestStepUpOTPWithChannel`), Confirm (single tx Level 0→3 locks, idempotency replay, hash revalidation, Cashfree fence, tx OTP consume, `ApplyPayment` + events + post-commit `fireSettle`). Verify: unit + live PG17 atomicity & rollback tests. |
| **T5** | **HTTP Handlers, Router, Error Codes & `CONTRACT.md`** | SDE + Staff | 0.5 day | T4 | Wire `POST /api/owner/dues/bulk-mark-paid/step-up` in `router_owner.go`, refactor `BulkMarkCashPaidPreview`/`Confirm` in `handlers_owner_dashboard.go` to thin boundary, register error codes in `internal/apierr/error-codes.json`, update `CONTRACT.md`, update `handlers_owner_dashboard_test.go`. Verify: `router_auth_coverage_test.go`, handler tests, error-code parity. |
| **T6** | **Concurrency, Cashfree Race, Security & Ledger Conservation Suite** | QA + Security + SDE | 0.5 day | T5 | Live PG17 (`REQUIRE_DB=1`) tests: 2-goroutine Confirm race (same & different `Idempotency-Key`), Cashfree `CreateIntent` vs Bulk Confirm race (0 deadlocks, never both succeed), unresolved quarantine block, manager/cross-property fail-closed, `make golden` double-entry conservation, `gosec`/`gitleaks`/`govulncheck`, Dylan Dog read-only review + Opus second opinion. |

**Total estimate:** 2.5–3.5 engineer-days (including uncertainty buffer for PG17 concurrency & RLS wiring).

## Key Delivery Risks & Mitigations

1. **RLS policy drift on `bulk_mark_paid_batches` (`pgapp_app` vs `pgapp_maint`):** Mitigate by copying exact RLS pattern from migrations `188`/`192` and running `TestLiveSQL_RLSCoverage` + `TestLiveSQL_RLSDeepVerifyPG17` in T1/T6.
2. **Existing `handlers_owner_dashboard_test.go` assertions expecting old non-OTP Confirm:** Mitigate by updating those tests explicitly in T5 to assert the hardened contract (no weak compatibility shims).
3. **Post-commit `fireSettle` ledger sync on multi-payment batches:** Mitigate by testing batch settlement end-to-end against `TestE2EMoneyLifecycle_DoubleEntryConservation` in T6.
