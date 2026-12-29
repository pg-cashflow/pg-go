# ADR-038: Atomic Single-Transaction Bulk Mark-Paid with Batch-Bound Step-Up OTP and Cashfree Fencing

**Status:** Proposed
**Date:** 2026-12-29
**Feature:** `bulk-mark-paid`
**Author:** 10x-Team (Principal Architect + Staff Engineer + DBA + Security Engineer)

---

## Context

`pg-go` currently exposes `POST /api/owner/dues/bulk-mark-paid/preview` and `POST /api/owner/dues/bulk-mark-paid/confirm` (`internal/api/handlers_owner_dashboard.go:669-841`). Code inspection on `div_dev` established seven production-blocking defects:

1. **Non-atomic batch execution:** Confirm loops over `eligibleDues` calling `h.Payments.MarkCashPaid` in separate PostgreSQL transactions; a mid-batch failure leaves earlier dues permanently committed.
2. **Missing step-up OTP:** Confirm checks only `confirmed_total_paise` with no step-up authentication.
3. **Missing `due_ids` deduplication:** Duplicate UUIDs double-count in Preview and partially commit before failing in Confirm.
4. **Missing durable idempotency:** Random `batch_ref` with no `Idempotency-Key` persistence breaks safe retries under timeouts or multi-replica failover.
5. **TOCTOU & Cashfree gateway race:** Unlocked `loadDuesByID` followed by per-due transactions in caller-supplied order does not fence against active/uncertain `payment_intents` (single or multi-due `payment_intent_dues`) or unresolved `payment_intent_quarantine` rows.
6. **Contract mismatch:** `CONTRACT.md:288` documents Confirm returning `total_amount_paise`, while the handler and tests return `total_settled_paise`.
7. **Unstructured `batch_ref`:** `batch_ref` is only concatenated into `payments.raw_note` text.

We must also preserve `pg-go`'s core invariants:
- Integer paise arithmetic and append-only double-entry ledger conservation (ADR-015, ADR-016).
- Universal top-down row-lock order already used by Cashfree intent creation (`internal/postgres/intent_repo.go:265-336`) and payment settlement (`internal/payment/service.go:364-433`): `tenants` → `dues` (`ORDER BY due_date ASC, id ASC`) → `payment_intent_quarantine` → `payment_intents` → `payments`.
- Multi-replica HA safety: zero process-local state, PostgreSQL primary as single writer, fail-closed on DB uncertainty.

---

## Decision

Adopt **Approach A — Single-Transaction Atomic Batch with Durable Snapshot (`bulk_mark_paid_batches`), Tx-Aware Batch-Bound Step-Up OTP, and Cashfree Fencing**, upgrading the existing owner endpoints in place:

1. **Owner-Only Authorization (`ownerAuth`):** Keep Preview, Step-Up, and Confirm exclusively on `ownerAuth`. Managers and tenants fail closed (`403`).
2. **Durable Preview Snapshot (`bulk_mark_paid_batches`, Migration `196`):**
   - `POST /api/owner/dues/bulk-mark-paid/preview` deduplicates `due_ids` (hard cap **50 dues**), filters eligible pending/partial dues in the owner's property, excludes any due with a blocking `payment_intents` row (`initiating`, `created`, `dispatch_unknown`, `needs_review`, `paid` via either `payment_intents.due_id` or `payment_intent_dues.due_id`) or an unresolved `payment_intent_quarantine` row (`status <> 'resolved' AND due_ids && $1`), computes a canonical SHA-256 `payload_hash` over sorted eligible items, and persists an immutable snapshot with a **10-minute TTL** (`expires_at = now + 10m`).
   - Preview dispatches **no OTP** and performs **no financial writes**. If `eligible_count == 0`, no batch row is persisted (`batch_ref: ""`).
3. **Explicit Batch-Bound Step-Up OTP (`POST /api/owner/dues/bulk-mark-paid/step-up`):**
   - Accepts `{ "batch_ref": string }`, verifies `(owner, property, status='previewed', now < expires_at)` server-side, and calls `RequestStepUpOTPWithChannel(ctx, ownerPhone, "bulk_mark_paid", &batch.ID)` with OTP expiry capped at `min(defaultOTPTTL, batch.ExpiresAt)`.
4. **Single-Transaction Atomic Confirm (`POST /api/owner/dues/bulk-mark-paid/confirm`):**
   - Requires `Idempotency-Key` header and `{ "batch_ref", "otp", "note"? }`. Client-supplied due IDs or totals cannot override the persisted snapshot.
   - Executes inside ONE PostgreSQL transaction (`SET LOCAL lock_timeout = '5s'`) following strict deadlock-free lock order:
     - **Level 0:** `bulk_mark_paid_batches` (`FOR UPDATE` by `batch_ref` + `property_id`). Check durable idempotency first: if `status = 'confirmed'` and `idempotency_key` matches, return `committed_response_json` (`200`) even after `expires_at`; if `idempotency_key` differs or key was used on another batch, return `409`.
     - **Level 1:** Distinct `tenants` (`ORDER BY id ASC FOR UPDATE`).
     - **Level 2:** Snapshot `dues` (`ORDER BY due_date ASC, id ASC FOR UPDATE`) — identical to `intent_repo.go:286`. Revalidate property ownership, payable status, exact `amount_paise`, and `payload_hash` (any drift → rollback + `409 stale_preview`).
     - **Level 2.5:** Fence Cashfree: check `payment_intent_quarantine` (`status <> 'resolved' AND due_ids && $1`) and `payment_intents` / `payment_intent_dues` for blocking states (any hit → rollback + `409 gateway_intent_in_flight`).
     - **Level 2.6:** Verify & atomically consume OTP inside the same transaction via tx-aware `OTPRepo.MarkUsed` (`purpose = "bulk_mark_paid"`, `batch_id = batch.ID`). Failed-attempt increments (`IncrementAttempts`) remain on the connection pool outside tx rollback so brute-force lockout cannot be bypassed by inducing a rollback.
     - **Level 3:** Apply exact cash settlement per due, update `dues`, insert `payments` with structured nullable `payments.batch_ref` FK, publish `EvtCashPaymentRecorded` + `EvtDuePaid` events inside the tx, update `bulk_mark_paid_batches` (`status = 'confirmed'`, `idempotency_key`, `committed_response_json`), and **COMMIT**.
   - Post-commit: invoke `fireSettle` for each settled payment via the existing post-commit hook runner.
5. **Contract Reconciliation:** Update `CONTRACT.md` to document `POST /api/owner/dues/bulk-mark-paid/step-up`, the `Idempotency-Key` + `batch_ref` + `otp` Confirm contract, `total_amount_paise` on Preview, and `total_settled_paise` on Confirm (no temporary response aliases).

---

## Alternatives Considered

| Alternative | Pros | Cons | Why Not |
|---|---|---|---|
| **B. Async Outbox / Worker Saga** | Short HTTP transaction; decouples settlement from request latency | Breaks synchronous all-or-nothing UX; complicates Cashfree intent fencing; adds distributed state machine overhead | Over-engineered for ≤50 DB-local rows; violates "boring by default" |
| **C. Keep Per-Due Transactions + Compensating Voids** | Minimal handler refactor | Allows partial financial recognition on crash/failover; compensating voids conflict with append-only ledger invariants (ADR-015) | Unacceptable financial-integrity risk |
| **D. Introduce v2 Routes + Temporary Response Aliases** | Avoids breaking hypothetical external callers | Duplicates routes and response fields despite zero `pg-react` bulk callers and production being on HOLD | Unnecessary API debt |

---

## Consequences

### Positive
- True all-or-nothing financial atomicity across up to 50 dues in one PostgreSQL transaction.
- Zero deadlock cycle with Cashfree intent creation and webhook settlement (identical `tenants` → `dues` → `payment_intent_quarantine` → `payment_intents` lock order).
- Eliminates double payment recognition against in-flight or quarantined Cashfree orders.
- Cross-replica safe retries via durable `bulk_mark_paid_batches.committed_response_json` and `Idempotency-Key`.
- First-class `payments.batch_ref` FK enables exact batch auditing and lookup.

### Negative
- Confirm holds row locks on up to 50 dues + their tenants for the duration of one transaction (mitigated by 50-due cap, `SET LOCAL lock_timeout = '5s'`, and indexed intent lookups).
- Breaking contract change on `/api/owner/dues/bulk-mark-paid/confirm` requires coordinated `pg-react` implementation when frontend bulk UI is added (safe while production is on HOLD and `pg-react` has zero callers).

### Risks & Mitigations
- **Lock contention / timeout under concurrent billing or webhooks:** Mitigated by 50-due cap, `lock_timeout = '5s'`, deterministic lock ordering, and mandatory live PG17 concurrency tests (`REQUIRE_DB=1`).
- **Brute-force OTP bypass via deliberate tx rollback:** Mitigated by keeping `OTPRepo.IncrementAttempts` on the pool outside the batch tx while running `MarkUsed` inside the batch tx.
- **Post-commit `fireSettle` crash:** Existing ledger reconciler / `ledger_worker` (`internal/finance/ledger_worker.go`) provides eventual ledger convergence from committed `events` rows; verify in Phase 4/5 tests.

---

## Dependencies

- Depends on existing `internal/auth/service.go` (`RequestStepUpOTPWithChannel`, `VerifyStepUpOTPSpecific`), `internal/postgres/otp_repo.go`, `internal/postgres/intent_repo.go`, `internal/payment/service.go`, and `migrations/195_*`.
- Constrains future `pg-react` bulk mark-paid UI to follow the 3-step Preview → Step-Up → Confirm + `Idempotency-Key` flow.
- Constrains any future batch-size increase (>50) to require measured PG17 concurrency/latency evidence.
