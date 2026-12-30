# Bulk Mark-Paid — Phase 5–6 QA, Security & Operational Readiness Review

**Date:** 2026-12-30
**Feature:** `bulk-mark-paid` ([spec](../specs/2026-12-29-bulk-mark-paid-design.md) · [ADR-038](../../docs/adr/038-bulk-mark-paid-atomic-batch.md))
**Branch:** `div_dev`
**Slices Completed:** **T1 → T7** (local-only; zero push, zero deploy)
**Production Release Status:** **HOLD** (explicit separate authorization required before merge to `dev`/`main`, push, migration rollout, or deployment)

---

## 1. Slice Commit Ledger (`div_dev`)

| Slice | Commits | Scope & Verdict |
|---|---|---|
| **T1** | `65a54dd`, `2395661`, `72ea269` | ADR-038 Accepted; migrations `196`–`198`, lifecycle trigger, 90-day retention RLS, composite FK + NULL-property check — **Accepted** |
| **T2** | `4c7e08c`, `3e54ca9`, `933db47` | Tx-aware `OTPRepo.MarkUsed`, `PurposeBulkMarkPaid`, fail-closed `IsBlockingManualSettlement()` — **Accepted** |
| **T3** | `6e25436`, `c641600`, `6e85682`, `f636b12` | `BulkMarkPaidRepo`, `Payment.BatchRef`, C8 dual-path quarantine lock fixes, `runDailyCleanup`, role-accurate `EXPLAIN (ANALYZE, BUFFERS)` — **Accepted** |
| **T4** | `651b724`, `af91fdc`, `9ad4631` | `BulkCashService` (`Preview`, `StepUp`, `Confirm`), snapshot hash integrity, real durable outbox recovery — **Accepted** |
| **T5** | `443edd2` | 11 `payment.bulk*` error codes, `CONTRACT.md`, bootstrap wiring, `POST /step-up`, server-derived identity, 128-char `Idempotency-Key` cap, independent per-sentinel error tests — **Accepted** |
| **T6** | `0113eb2`, `f8c99ac`, `4920488`, `ad7a401` | Live PG 17.4 `#1`, `#8`, `#9`, `#12`, `#14`, `#16`, `#17`, `#19` (25k+ rows, non-empty `192 kB` partial index, granted `ShareUpdateExclusiveLock`, `<= 50 ms` bounds on `197`/`198`, `<= 500 ms` on `196`), `#32` lock-wait expiry race → HTTP `410`, plus `LedgerOutboxWorker.dispatch` RLS property-scope fix — **Verified** (`#19` accepted; overall awaiting final sign-off) |
| **T7** | *(this commit)* | Full production `api.NewRouter` integration test, explicit Step-Up unmasked-phone-leak assertion, `LedgerOutboxWorker.dispatch` `uuid.Nil` parent-scope clearing hardening, `go vet`, `gosec`, `gitleaks`, Dylan Dog read-only adversarial review — **Complete** |

---

## 2. T7 Verification Evidence

| Gate | Command / Scope | Result |
|---|---|---|
| **Full Production Router Chain + Phone Masking (`REQUIRE_DB=1`, `-count=2`)** | `TestBulkMarkPaid_ProductionRouterChainAndPhoneMasking_LivePG` (`api.NewRouter`, `RequireAuthoritativeAuth`, `ResolveOwnerPropertyScope` w/ `property_owners`, `401` unauth, `200` Preview/StepUp/Confirm/Replay, zero unmasked phone leakage) | **PASS** (`2/2`, `7.873s`) |
| **`LedgerOutboxWorker` Nil-Property Hardening** | `TestLedgerOutboxWorker_DispatchSetsPropertyScope` (proves `evt.PropertyID == uuid.Nil` clears inherited parent context) | **PASS** (`0.529s`) |
| **Static Analysis (`go vet`)** | `go vet ./internal/... ./cmd/...` | **PASS** (exit `0`, zero findings) |
| **Security Scan (`gosec`)** | `gosec -quiet ./internal/apierr/... ./internal/payment/... ./internal/finance/... ./internal/api/...` (95 files, 37,759 LOC) | **0 findings in `bulk-mark-paid` files** (1 pre-existing `G304` in unrelated `internal/api/auth_audit_durable.go:358`) |
| **Secret Scan (`gitleaks`)** | `gitleaks detect --source . --log-opts="65a54dd..HEAD" --no-banner` (17 commits, 376.58 KB) | **PASS** (exit `0`, no leaks found) |
| **Vulnerability Scan (`govulncheck`)** | `govulncheck ./internal/apierr/... ./internal/payment/... ./internal/finance/... ./internal/api/...` | **INTERRUPTED** (>6 min without output; re-run in CI with outbound vuln-DB access before release) |
| **Dylan Dog Read-Only Adversarial Review** | Two-pass triage + hunter across `ledger_worker.go`, `handlers_owner_dashboard.go`, `bulk_cash.go`, `bulk_mark_paid_repo.go`, `migrations/196_bulk_mark_paid_batches.sql` | **PASS** (0 defects at confidence ≥ 80) |

---

## 3. Operational Readiness & Rollout Runbook (Phase 6 — Production Remains HOLD)

1. **Migration Prerequisite:** Apply `196` → `197` (`-- migrate:no-transaction`) → `198` strictly over an **unpooled** `DIRECT_URL` / `DATABASE_URL_UNPOOLED` (`internal/postgres/db.go:467-473` fails closed on pooled endpoints).
2. **Invalid Concurrent Index Recovery (C6):** If `197` fails mid-build, inspect `pg_index.indisvalid`, run `DROP INDEX CONCURRENTLY public.idx_payments_property_batch_ref;`, re-run `197` over `DIRECT_URL`, and verify `indisvalid = true` before running `198`.
3. **Retention & Maintenance Role:** `runDailyCleanup` executes via `postgres.WithinMaintTx` as `pgapp_maint` (`NOSUPERUSER`, `NOBYPASSRLS`). Only unreferenced `status = 'expired'` batches with `expires_at <= statement_timestamp() - INTERVAL '90 days'` may be deleted; `confirmed` and `conflicted` records are retained permanently.
4. **Open Pre-Release Items (Non-Code):**
   - Run `govulncheck` in CI (with fast vuln-DB access).
   - Separate fix/triage for pre-existing `gosec G304` in `internal/api/auth_audit_durable.go:358` (unrelated to `bulk-mark-paid`).
   - Verify production-scale DDL duration against staging clone sized to live `payments` row count before scheduling production migration window.
   - Explicit user authorization required before merging to `dev`/`main`, pushing, or lifting Production **HOLD**.
