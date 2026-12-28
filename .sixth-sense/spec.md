# Specification: C-1 — FinanceRepo & PayoutRepo Transaction & RLS Enforcement

## Problem Statement

13 transactional write/read methods in `FinanceRepo` (`internal/postgres/finance_repo.go`, `internal/postgres/finance_repo_expense.go`) and `PayoutRepo` (`internal/postgres/payout_repo.go`) bypass `withinConfiguredTx` and call raw `r.pool.Begin(ctx)` directly, and `TryLockBatchDispatch` additionally executes raw `r.pool.QueryRow` (heartbeat) and `r.pool.Exec` (`unlock()`) outside any role/GUC-scoped transaction.

Under PostgreSQL `FORCE ROW LEVEL SECURITY` with `pgapp_app` (`NOBYPASSRLS`) and `pgapp_maint` (`NOBYPASSRLS`):
- Transactions that do not set `role` and `app.current_property_id` fail with SQLSTATE `42501` (RLS violation) or silently return 0 rows (`ErrNotFound`) on `expenses`, `financial_journal_entries`, `tenants`, `dues`, `payments`, `deposit_settlements`, `payout_batches`, `payout_items`, `payout_payees`, and `ledger_outbox`.
- Partial manual `set_config` calls (`ListUnbatchedPendingPayoutItemsPaginated`, `CreateBatchFromUnbatchedItems`, `InitiateBatchTransferTx`) fail to reset all 5 transaction-local GUCs, skip `SELECT current_user` verification, or hardcode `pgapp_app` even when the repository is configured with `DBRoleMaint`.
- `TryLockBatchDispatch`'s raw heartbeat query and `unlock()` cleanup fail under RLS, prematurely cancelling dispatch leases or leaving `dispatch_lease_token` uncleared.

## Solution

1. Introduce a shared, fail-closed property-scope resolver `resolveAppPropertyScope(ctx, txRole, propertyID)` in `internal/postgres/dbtx.go` with typed sentinel errors `ErrPropertyScopeMismatch` and `ErrPropertyScopeMissing`.
2. Migrate all 13 raw `r.pool.Begin(ctx)` sites (6 in `FinanceRepo`, 7 in `PayoutRepo`) and the 2 raw `r.pool` queries in `TryLockBatchDispatch` (heartbeat ownership check + `unlock()` token clear) to `withinConfiguredTx(ctx, r.pool, r.txRole, auditLabel, fn)`.
3. Preserve all existing `beginPlatformOpsTx` paths (`pgapp_platform_ops`) untouched.
4. Preserve post-commit `r.mirrorer` fast-path execution outside the transaction in `SettleDepartureUnderLock` and `DisburseDepartureCashUnderLock`.

## User Stories

1. **As an application request handler (`DBRoleApp`)**, I want `resolveAppPropertyScope` to enforce fail-closed property scope rules before opening a transaction:
   - Context missing + explicit non-nil `propertyID` → backfill `requestscope.WithPropertyID(ctx, propertyID)`.
   - Context present == explicit non-nil `propertyID` → preserve existing context.
   - Context present != explicit non-nil `propertyID` → reject with `ErrPropertyScopeMismatch` before opening a transaction.
   - Context missing + explicit `uuid.Nil` → reject with `ErrPropertyScopeMissing` before opening a transaction.
   - Context present + explicit `uuid.Nil` → preserve existing context.
   - Non-app roles (`DBRoleMaint`, `DBRoleWorker`, `DBRolePlatformOps`) → pass through unchanged (their `Within*Tx` helpers clear `app.current_*` GUCs and enforce their respective DB role).
   - Verification: `go test -count=1 -v ./internal/postgres -run TestC1_ResolveAppPropertyScope`

2. **As a finance service caller**, I want all 6 `FinanceRepo` atomic methods (`InsertCapitalAtomic`, `DecideApprovalAtomic`, `InsertExpenseAtomic`, `VoidExpenseAtomic`, `RecordExpensePaymentAtomic`, `InsertReimbursementAtomic`) to run inside `withinConfiguredTx` with `resolveAppPropertyScope`, so they succeed under `pgapp_app` `FORCE ROW LEVEL SECURITY` for the owning property and reject cross-property writes/reads.
   - Verification: `go test -count=1 -v ./internal/postgres -run TestC1_FinanceRepo` (unit + live PG18.7)

3. **As a payout & departure caller**, I want all 6 non-lease `PayoutRepo` transaction methods (`ListUnbatchedPendingPayoutItemsPaginated`, `CreateBatchFromUnbatchedItems`, `InitiateBatchTransferTx`, `ReconcilePayoutItemWithOutbox`, `SettleDepartureUnderLock`, `DisburseDepartureCashUnderLock`) to run inside `withinConfiguredTx` with `resolveAppPropertyScope`, preserving post-commit `r.mirrorer` calls (and running post-commit `ledger_outbox_events` mark-processed inside a role/property-scoped tx) while supporting `DBRoleApp` across all 6 methods and `DBRoleMaint` on the background payout dispatch/reconciliation paths (`TryLockBatchDispatch`, `InitiateBatchTransferTx`, `ReconcilePayoutItemWithOutbox`) consistent with migration 069's strict financial-table RLS isolation.
   - Verification: `go test -count=1 -v ./internal/postgres -run TestC1_PayoutRepo` (unit + live PG18.7)

4. **As a payout dispatcher (`DBRoleApp` or `DBRoleMaint`)**, I want `TryLockBatchDispatch` to execute its fence increment transaction, heartbeat ownership check, and `unlock()` token clear via `withinConfiguredTx`, preserving `requestscope.PropertyIDFromContext(ctx)` into background heartbeat/unlock contexts for `DBRoleApp` and preserving all fencing-token and ownership predicates.
   - Verification: `go test -count=1 -v ./internal/postgres -run TestC1_TryLockBatchDispatch` (live PG18.7)

5. **As a security auditor**, I want zero remaining raw `r.pool.Begin(ctx)` calls in `finance_repo.go`, `finance_repo_expense.go`, and `payout_repo.go` (outside `beginPlatformOpsTx`).
   - Verification: `go test -count=1 -v ./internal/postgres -run TestC1_NoRawPoolBegin`

## Implementation

### Interfaces & Signatures
- `internal/postgres/dbtx.go`:
  - `var ErrPropertyScopeMismatch = errors.New("postgres: property scope mismatch")`
  - `var ErrPropertyScopeMissing = errors.New("postgres: property scope required")`
  - `func resolveAppPropertyScope(ctx context.Context, txRole string, propertyID uuid.UUID) (context.Context, error)`
- `internal/postgres/finance_repo.go`: `InsertCapitalAtomic`, `DecideApprovalAtomic` → `resolveAppPropertyScope` + `withinConfiguredTx`.
- `internal/postgres/finance_repo_expense.go`: `InsertExpenseAtomic`, `VoidExpenseAtomic`, `RecordExpensePaymentAtomic`, `InsertReimbursementAtomic` → `resolveAppPropertyScope` + `withinConfiguredTx`.
- `internal/postgres/payout_repo.go`: `ListUnbatchedPendingPayoutItemsPaginated`, `CreateBatchFromUnbatchedItems`, `TryLockBatchDispatch` (fence tx + heartbeat SELECT + `unlock()` UPDATE), `InitiateBatchTransferTx`, `ReconcilePayoutItemWithOutbox`, `SettleDepartureUnderLock`, `DisburseDepartureCashUnderLock` → `resolveAppPropertyScope` + `withinConfiguredTx`.
- `migrations/183_fix_payout_batches_maint_rls_nullif.sql`: forward-only migration wrapping `current_setting('app.current_property_id', true)` in `NULLIF(..., '')` in `payout_batches_maint` to prevent PostgreSQL `OR` short-circuit `22P02` errors under `WithinMaintTx`/`WithinWorkerTx`.
- No signature changes to exported repository methods.

## Testing Decisions
- Unit tests (`internal/postgres/c1_tx_rls_test.go`):
  - Table-driven tests for `resolveAppPropertyScope` covering all 5 context/explicit-ID matrix cases + non-app roles (`DBRoleMaint`, `DBRoleWorker`, `DBRolePlatformOps`).
  - Fail-closed pre-tx mismatch/missing-scope checks on `FinanceRepo` and `PayoutRepo` methods (verifying rejection before opening a tx, even with nil pool).
  - Static source invariant test asserting zero raw `r.pool.Begin(` calls remain in `finance_repo.go`, `finance_repo_expense.go`, and `payout_repo.go` (excluding `beginPlatformOpsTx`).
- Live PostgreSQL 18.7 tests (`internal/postgres/c1_tx_rls_live_test.go`, gated by `REQUIRE_DB=1` + `TEST_DATABASE_URL` + `ALLOW_REMOTE_TEST_DB=1` on Neon `pg_test`):
  - `FinanceRepo`: `InsertCapitalAtomic`, `InsertExpenseAtomic`, `RecordExpensePaymentAtomic`, `VoidExpenseAtomic`, `DecideApprovalAtomic`, `InsertReimbursementAtomic` under `pgapp_app` (backfill, matching scope, cross-property rejection).
  - `PayoutRepo`: `ListUnbatchedPendingPayoutItemsPaginated`, `CreateBatchFromUnbatchedItems`, `InitiateBatchTransferTx`, `ReconcilePayoutItemWithOutbox`, `DisburseDepartureCashUnderLock`, `SettleDepartureUnderLock` under `pgapp_app` (+ cross-property rejection) and `InitiateBatchTransferTx`, `ReconcilePayoutItemWithOutbox`, `TryLockBatchDispatch` under `DBRoleMaint` (matching migration 069's strict financial-table isolation).
  - `TryLockBatchDispatch`: RLS-scoped fence acquisition under `pgapp_app` and `DBRoleMaint`, heartbeat ownership check for correct property, cross-property heartbeat/acquisition rejection, token-matched `unlock()`, stale-token `unlock()` rejection, context cancellation cleanup, and concurrent dispatch attempts.
  - Zero-leak teardown using `SET LOCAL app.ledger_maintenance = 'on'` where needed.

## Out-of-Scope
- `beginPlatformOpsTx` (`pgapp_platform_ops`) — intentionally privileged.
- `P-3`/`C-2` (next in Batch 2), Batch 3 (`P-1`, `P-2`, `P-4`, `P-5`), `ReferralRepo.SubtractTenantCreditBalance`, `P-6`, and the 2 pre-existing `internal/api` mock-wiring failures.
- Production deployment (remains **HOLD**).

## Risks (Premortem)

| Cause | Probability | Impact | Mitigation |
|---|---|---|---|
| `TryLockBatchDispatch` heartbeat/unlock runs on `context.Background()`, losing `requestscope.PropertyIDFromContext(ctx)` under `DBRoleApp`, causing RLS to hide `payout_batches` and cancel active leases | High | High | Capture verified `ctxPropID` before spawning heartbeat/unlock closures and attach via `requestscope.WithPropertyID(bgCtx, ctxPropID)` when `r.txRole` is `""`/`DBRoleApp`; verify with live PG18.7 heartbeat + unlock tests. |
| `SettleDepartureUnderLock` calls `r.db.QueryRow` before opening tx; if `ctx` has `propA` while `params.DepartureID` belongs to `propB`, `r.db` (`ScopedDB`) hides row or `resolveAppPropertyScope` catches mismatch | Medium | High | Keep unlocked lookup on `r.db`, then pass resolved `propertyID` through `resolveAppPropertyScope(ctx, r.txRole, propertyID)` before opening `withinConfiguredTx` so both `ScopedDB` and raw-pool callers fail closed. |
| `SettleDepartureUnderLock` / `DisburseDepartureCashUnderLock` inline `r.mirrorer` runs inside `withinConfiguredTx` instead of after commit, risking nested tx or failed-commit mirror leak | Medium | High | Keep `r.mirrorer` and `markOutboxProcessed` strictly AFTER `withinConfiguredTx` returns `nil`, and execute `markOutboxProcessed` inside `withinConfiguredTx` so it succeeds under `FORCE RLS`. |
| Nil pointer dereference on `*domain.CapitalTransaction` / `*domain.Expense` / `*domain.ApprovalRequest` / `*domain.ExpensePayment` / `*domain.ManagerReimbursement` before `resolveAppPropertyScope` | Low | Medium | Guard nil struct pointers explicitly at function entry with a descriptive error before accessing `.PropertyID`. |
| `WithinTx` requires `SELECT current_user = 'pgapp_app'`; if a caller connects as a role that cannot `SET LOCAL ROLE pgapp_app`, `WithinTx` fails closed | Low | Low | Accepted behavior — matches all 17 existing `withinConfiguredTx` methods in `FinanceRepo` and `PayoutRepo`. Live PG18.7 test verifies `neondb_owner` can `SET LOCAL ROLE pgapp_app` and `pgapp_maint`. |
