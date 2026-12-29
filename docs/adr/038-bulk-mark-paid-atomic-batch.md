# ADR-038: Atomic Single-Transaction Bulk Mark-Paid with Batch-Bound Step-Up OTP and Cashfree Fencing

**Status:** Proposed
**Date:** 2026-12-29
**Feature:** `bulk-mark-paid`
**Author:** 10x-Team (Principal Architect + Staff Engineer + DBA + Security Engineer)
**Companion Artifacts:**
- API Contract, Idempotency Lifecycle & Verification Matrix: `.10x/specs/2026-12-29-bulk-mark-paid-design.md`
- Migration `196`–`198` DDL, Grants, Immutability Trigger & RLS: `.10x/decisions/dba/bulk-mark-paid.md`
- Security Threat Model & Controls: `.10x/decisions/security/bulk-mark-paid.md`
- Phase 4–5 Delivery Plan: `.10x/decisions/engineering-manager/bulk-mark-paid.md`

---

## Context

`pg-go` currently exposes `POST /api/owner/dues/bulk-mark-paid/preview` and `POST /api/owner/dues/bulk-mark-paid/confirm` (`internal/api/router_owner.go:36-37`, `internal/api/handlers_owner_dashboard.go:651-841`). Live inspection of `div_dev` established eight production-blocking defects:

1. **Non-atomic batch execution:** Confirm loops over `eligibleDues` calling `h.Payments.MarkCashPaid` in separate PostgreSQL transactions; a failure on due #k leaves dues #1..#(k-1) permanently committed.
2. **Missing step-up OTP:** Confirm checks only `confirmed_total_paise` with no step-up authentication.
3. **Missing `due_ids` canonicalization & duplicate rejection:** `BulkMarkPaidPreviewRequest.DueIDs` binds `[]uuid.UUID` without pre-DB validation, allowing duplicates (exact or case-variant) to double-count in Preview and partially commit in Confirm, while malformed UUIDs fall into Gin's `400` bind error.
4. **Silent cross-property skipping:** Preview silently skips missing or foreign-property dues instead of rejecting the invalid selection atomically without existence leakage.
5. **Missing durable idempotency:** Random `batch_ref` with no `Idempotency-Key` persistence breaks safe retries under timeouts, lost responses, or multi-replica failover.
6. **TOCTOU & Cashfree gateway race:** Unlocked `loadDuesByID` followed by per-due transactions in caller-supplied order does not fence against active/uncertain `payment_intents` (both `payment_intents.due_id` and `payment_intent_dues.due_id`) or unresolved `payment_intent_quarantine` rows. Furthermore, `ClaimInitiatingIntent` (`internal/postgres/intent_repo.go:330-335,488-493`) currently queries `payment_intent_quarantine` with `ORDER BY created_at ASC LIMIT 1 FOR UPDATE`, which is non-deterministic on equal `created_at` timestamps.
7. **Contract mismatch:** `CONTRACT.md:288` documents Confirm returning `total_amount_paise`, while the handler and tests return `total_settled_paise`.
8. **Unstructured `batch_ref` & missing outbox alignment:** `batch_ref` is concatenated into `payments.raw_note` instead of stored as a structured, composite-FK-enforced column, and batch commit must preserve `MarkCashPaid`/`PaymentRepo.Create` transactional outbox guarantees.

We must also preserve `pg-go`'s core invariants:
- Integer paise arithmetic and append-only double-entry ledger conservation (ADR-015, ADR-016).
- Universal top-down row-lock order across Cashfree intent creation (`internal/postgres/intent_repo.go:265-350`), gateway webhook settlement (`internal/payment/order_settlement.go:530-980`), and unapplied receipt / quarantine resolution (`internal/postgres/payment_repo.go:860-1120`, `internal/api/handlers_owner_unapplied.go:416-580`).
- Multi-replica HA safety: zero process-local state, PostgreSQL primary as single writer, fail-closed on DB uncertainty.

---

## Decision

Adopt **Approach A — Single-Transaction Atomic Batch with Durable Snapshot (`bulk_mark_paid_batches`), Pre-OTP Durable Idempotency, Tx-Aware Batch-Bound Step-Up OTP, Transactional Outbox Preservation, and Coordinated Cashfree Fencing**, upgrading the existing owner endpoints in place.

### 1. Owner-Only Authorization & Input / Cross-Property Fencing
- Keep Preview, Step-Up, and Confirm exclusively on `ownerAuth` (`internal/api/router_owner.go:36-37`); managers and tenants fail closed (`403`).
- `BulkMarkPaidPreviewRequest.DueIDs` MUST be `[]string` (canonicalized via `uuid.Parse` -> lowercase `u.String()`) and validated before any DB query or lock: empty array or `> 50` IDs fail with `422` (`payment.bulkInvalidDueCount`), malformed UUIDs fail with dedicated `422` (`payment.bulkInvalidDueID`, B3), and exact/case-variant duplicates fail with `422` (`payment.bulkDuplicateDue`), creating zero batch rows and consuming zero OTP quota.
- After pre-DB validation, Preview verifies all submitted dues belong to `property_id`; if any due is missing or belongs to another property, the entire Preview rejects with `404` (`{"error": "invalid_due_selection", "message": "One or more selected dues are unavailable.", "code": "payment.bulkInvalidDueSelection"}`) without leaking foreign existence or creating batch/OTP records.

### 2. Durable Preview Snapshot & Explicit Batch-Bound Step-Up
- **Preview (`POST /api/owner/dues/bulk-mark-paid/preview`):** Filters same-property dues (`pending`/`partial`, not blocked by Cashfree intents or unresolved quarantine), computes canonical SHA-256 `payload_hash` over sorted items, and persists an immutable `bulk_mark_paid_batches` row (`status = 'previewed'`, **10-minute TTL**, max **50 dues**). Zero OTPs dispatched; `0` eligible dues returns `batch_ref: ""` with no DB row.
- **Step-Up (`POST /api/owner/dues/bulk-mark-paid/step-up`):** Verifies `(batch_ref, property_id, actor_user_id == claims.UserID, status = 'previewed', now < expires_at)`, resolves `bulk_mark_paid_batches.id` (`UUID PK`), and binds `otp_requests.batch_id = batch.ID` (`UUID`) via `auth.Service.RequestStepUpOTPWithChannel(ctx, ownerPhone, "bulk_mark_paid", &batch.ID)` (B4: never store textual `batch_ref` in `otp_requests.batch_id`). `OTPTTL = 5 * time.Minute` (`internal/auth/service.go:22`) remains unchanged (ordinary login OTP semantics untouched), while Confirm enforces `now < batch.ExpiresAt`.

### 3. C1 — Exact Lock Acquisition Sequence & Cross-Path Reconciliation

Inside `POST /api/owner/dues/bulk-mark-paid/confirm`, execute **one** PostgreSQL transaction (`pgapp_app` `WithinTx`, `SET LOCAL lock_timeout = '5s'`) strictly adhering to this lock hierarchy:

| Level | Lock Target & SQL Ordering | Purpose & Short-Circuit / Failure Behavior |
|---|---|---|
| **Level -1** | `SELECT pg_advisory_xact_lock(hashtextextended('bulk_mark_paid:' \|\| $1 \|\| ':' \|\| $2 \|\| ':' \|\| $3, 0))` over `(property_id, actor_user_id, idempotency_key)` | Serializes concurrent identical or colliding requests from the same `(owner, property, Idempotency-Key)` before any table row lock. |
| **Level 0** | **Step 0a:** `SELECT ... FROM bulk_mark_paid_batches WHERE property_id = $1 AND actor_user_id = $2 AND idempotency_key = $3 FOR UPDATE`<br>**Step 0b (ONLY if Step 0a returned 0 rows):** `SELECT ... FROM bulk_mark_paid_batches WHERE batch_ref = $1 AND property_id = $2 FOR UPDATE` | Strict two-step short-circuit prevents locking two batch rows.<br>- If Step 0a hits `status = 'confirmed'` with matching `request_fingerprint` & `batch_ref`: **return stored `committed_response_json` (`200 OK`) immediately BEFORE OTP verification**.<br>- If Step 0a hits with mismatched `request_fingerprint` or `batch_ref`: **abort `409` (`payment.bulkIdempotencyConflict`)**.<br>- Step 0b runs only when Step 0a returns 0 rows: missing -> `404` (`payment.bulkBatchNotFound`), actor mismatch -> `403` (`auth.forbidden`), `status = 'confirmed'` -> `409` (`payment.bulkBatchAlreadyConfirmed`), `status <> 'previewed'` or `now >= expires_at` -> `410` (`payment.bulkPreviewExpired`). |
| **Level 1** | `SELECT id FROM tenants WHERE id = ANY($1::uuid[]) AND property_id = $2 ORDER BY id ASC FOR UPDATE` | Locks **every** participating tenant across the multi-tenant batch in ascending `id` order **before** any due lock. |
| **Level 2** | `SELECT ... FROM dues WHERE id = ANY($1::uuid[]) AND property_id = $2 ORDER BY due_date ASC, id ASC FOR UPDATE` | Locks all snapshot dues in `(due_date ASC, id ASC)` order; validates ownership, `pending`/`partial` status, exact `amount_paise`, and `payload_hash` parity (`409` `payment.bulkStalePreview` on drift). |
| **Level 2.5a** | `SELECT id, payment_intent_id, provider_order_id, status FROM payment_intent_quarantine WHERE status <> 'resolved' AND due_ids && $1::uuid[] ORDER BY created_at ASC, id ASC FOR UPDATE` | Locks **all** unresolved quarantine rows touching any requested due using the verified unique deterministic composite key `(created_at ASC, id ASC)` (`id` is `BIGSERIAL PRIMARY KEY`, breaking any `created_at` timestamp tie). Any hit -> rollback & `409` (`payment.bulkGatewayIntentInFlight`). |
| **Level 2.5b** | `SELECT id, status FROM payment_intents WHERE status IN ('initiating', 'created', 'dispatch_unknown', 'needs_review', 'paid') AND (due_id = ANY($1::uuid[]) OR id IN (SELECT payment_intent_id FROM payment_intent_dues WHERE due_id = ANY($1::uuid[]))) ORDER BY id ASC FOR UPDATE` | Locks all blocking intents across both `payment_intents.due_id` and `payment_intent_dues.due_id` in `id ASC` order. Any hit -> rollback & `409` (`payment.bulkGatewayIntentInFlight`). |
| **Level 2.6** | `txCtx := postgres.ContextWithTx(ctx, tx)` -> `VerifyStepUpOTPSpecific(txCtx, ...)` -> `OTPRepo.IncrementAttempts` (on `r.pool` outside tx) -> `OTPRepo.MarkUsed` (on `TxFromContext(txCtx)` inside tx): `UPDATE otp_requests SET used = TRUE WHERE id = $1 AND used = FALSE` | `WithinTx` does not attach `tx` to `ctx`, so `postgres.ContextWithTx(ctx, tx)` is required for `MarkUsed` to participate in `tx`; wrong-OTP attempts persist across rollbacks, while correct OTP consumption commits or rolls back atomically with financial writes. |
| **Level 3** | `dues` UPDATE -> `PaymentRepo.Create` (inserts `payments` with `batch_ref`, upserts `payment_allocations`, inserts `ledger_outbox_events`) -> `events` INSERT -> `outbox_events` INSERT (`OutboxRepo.InsertOutboxEventTx`) -> `bulk_mark_paid_batches` UPDATE (`WHERE status = 'previewed'`) -> **COMMIT** -> post-commit `fireSettle` | Atomic financial writes + transactional outbox + durable committed batch state. |

#### Cross-Path Lock Ordering Matrix (Zero AB-BA Deadlock Proof)

| Path | Verified Entry Locks | Shared Core Lock Order (`div_dev`) | Post-Core / Terminal Locks | Cycle Safety Against Bulk Confirm |
|---|---|---|---|---|
| **Bulk Confirm** (this ADR) | `pg_advisory_xact_lock('bulk_mark_paid:...')` -> `bulk_mark_paid_batches` | `tenants (id ASC)` -> `dues (due_date ASC, id ASC)` -> `payment_intent_quarantine (created_at ASC, id ASC)` -> `payment_intents (id ASC)` | `otp_requests` -> `payments` -> `payment_allocations` -> `ledger_outbox_events` -> `events` -> `outbox_events` | Reference hierarchy. |
| **Cashfree Checkout `ClaimInitiatingIntent`** (`internal/postgres/intent_repo.go:265-350,488-493`) | None | `tenants (id)` -> `dues (due_date ASC, id ASC)` -> `payment_intent_quarantine` (**Phase 4 C8 MUST fix BOTH call sites — initial inspection at line `330` AND post-supersession verification at line `488` — from `ORDER BY created_at ASC LIMIT 1` to `ORDER BY created_at ASC, id ASC` without `LIMIT 1`, scanning and retaining all matching unresolved rows**) -> `payment_intents (id)` | `payment_intents` / `payment_intent_dues` INSERT | Identical `tenants -> dues -> quarantine -> intents` direction; zero AB-BA cycles. |
| **Webhook / Poller `OrderSettlementService.SettleGatewayOrder`** (`internal/payment/order_settlement.go:530-980`) | `pg_advisory_xact_lock('cf_unmatched:' \|\| cfPaymentID)` -> `unmatched_gateway_receipts (created_at DESC, id ASC LIMIT 1 FOR UPDATE)` -> drop role to `pgapp_app` -> `processed_webhook_events` | `tenants (id)` -> `dues (due_date ASC, id ASC)` -> `payment_intents (id)` | `payments` -> `payment_allocations` -> `dues` -> `unmatched_gateway_receipts` / `ledger_outbox_events` | Entry locks (`cf_unmatched` / `unmatched_gateway_receipts`) are disjoint from Bulk Confirm; core `tenants -> dues -> payment_intents` is strictly identical. |
| **Receipt & Quarantine Resolution** (`ResolveUnmatchedReceiptAsCredit` `payment_repo.go:891-1120`; `processRefundUnappliedReceipt` `handlers_owner_unapplied.go:416-580`; `resolveQuarantineIfReceiptsAreClosed` `payment_repo.go:860-885`; `PaymentIntentQuarantineRepo.MarkResolved` `payment_intent_quarantine_repo.go:216-278`) | `unmatched_gateway_receipts FOR UPDATE` (or standalone `MarkResolved` single-table `UPDATE payment_intent_quarantine`) | `tenants (id)` -> (refund path: `dues` -> `payments` -> `payment_allocations` -> `gateway_refunds`) -> `payment_intent_quarantine` UPDATE (only **after** `tenants`/`dues`/`payments`) | `outbox_events` / `ledger_outbox_events` | Receipt resolution acquires `payment_intent_quarantine` **after** `tenants`/`dues` and **never** acquires `tenants` or `dues` after locking `payment_intent_quarantine`; `MarkResolved` touches only `payment_intent_quarantine` (and reads `unmatched_gateway_receipts`). Zero AB-BA cycles. |

**Mandatory Live PG17 Deadlock Verification:** Phase 4 MUST include a live PostgreSQL concurrency & deadlock test (`REQUIRE_DB=1`) exercising: (a) concurrent overlapping bulk batches, (b) bulk batch vs `ClaimInitiatingIntent`, (c) bulk batch vs `OrderSettlementService.SettleGatewayOrder`, and (d) overlapping bulk batches vs receipt & quarantine resolution — proving zero PostgreSQL `40P01` deadlock errors and zero payment ownership violations.

### 4. C2–C5 Architectural Invariants (Cross-Referenced)
- **C2 / C7 (Side Effects & Three-Mechanism Outbox Separation):** Confirm executes `due.ApplyPayment`, `dues.Update`, `PaymentRepo.WithTx(tx).Create` (extended to persist `payments.batch_ref`, preserving `payment_allocations` upsert & `ledger_outbox_events` enqueue for durable journal mirroring), `events.NewPostgresPublisher(eventRepo.WithTx(tx))` (`events` table: `EvtCashPaymentRecorded`, `EvtDuePaidOnTime`/`EvtDuePaidLate`), and `OutboxRepo.InsertOutboxEventTx` (`outbox_events` table for async notifications with `DedupKey = "bulk_due_paid:" + p.ID.String()`). External dispatch NEVER runs before `COMMIT`. `fireSettle` (via `postgres.AddPostCommit`) is a fast post-commit callback, not a durable worker; if the process crashes after `COMMIT` before `fireSettle` runs, `LedgerOutboxWorker` (`ledger_outbox_worker.go` / `ledger_worker.go`) recovers from `ledger_outbox_events` and posts the journal idempotently, while `notification.Dispatcher` + `WhatsAppPoller` recover `outbox_events`.
- **C3 (Cashfree Concurrency Fencing):** Shared `tenants -> dues (due_date ASC, id ASC)` locks serialize `ClaimInitiatingIntent` and Bulk Confirm. Fencing checks the full active/uncertain set `('initiating', 'created', 'dispatch_unknown', 'needs_review', 'paid')` across both `payment_intents.due_id` and `payment_intent_dues.due_id`, plus all unresolved `payment_intent_quarantine` rows (`status <> 'resolved' AND due_ids && $1::uuid[]`).
- **C4 (Pre-OTP Idempotency Lifecycle & Operational Retention Proposal):** Scoped by `uq_bulk_mark_paid_idempotency UNIQUE (property_id, actor_user_id, idempotency_key)` with canonical SHA-256 `request_fingerprint` over `(property_id, actor_user_id, batch_ref, trimmed note)` (excluding raw `otp` and `Idempotency-Key`). Level 0 Step 0a replays committed responses before OTP verification and rejects fingerprint mismatches with `409 payment.bulkIdempotencyConflict`; Step 0b rejects different-key confirmations on confirmed batches with `409 payment.bulkBatchAlreadyConfirmed`. **Retention rules:** expired unconfirmed previews (`status = 'expired'`) are purged only **90 days after `expires_at`** (`expires_at <= statement_timestamp() - INTERVAL '90 days'`); this **90-day** window is an **operational retention proposal** (NOT a verified legal or statutory financial-record retention requirement; any applicable longer legal, regulatory, tax, or contractual retention requirement takes precedence). `previewed` rows are never deleted (stale rows transition to `expired` via `runDaily` before waiting 90 days), `conflicted` and `confirmed` rows are retained indefinitely, and any batch referenced by a payment is never deleted (`fk_payments_bulk_batch ... ON DELETE RESTRICT`). Full 9-case matrix lives in `.10x/specs/2026-12-29-bulk-mark-paid-design.md`.
- **C5 (Tx-Aware OTP Semantics):** Confirm derives `txCtx := postgres.ContextWithTx(ctx, tx)` before calling `VerifyStepUpOTPSpecific(txCtx, ...)` (because `WithinTx` does not automatically attach `tx` to `ctx`). `OTPRepo.MarkUsed` checks `TxFromContext(ctx)` (falling back to `r.pool` when no tx is in context, keeping ordinary login OTP unchanged); `OTPRepo.IncrementAttempts` remains on `r.pool` outside batch tx rollback.

### 5. Schema, RLS & Contract Reconciliation
- Migrations `196_bulk_mark_paid_batches.sql` (`SET LOCAL lock_timeout = '5s'`, `bulk_mark_paid_batches` with symmetric `chk_bulk_mark_paid_confirmed_fields` + `payments.batch_ref` + unconditional `chk_payment_batch_requires_property CHECK (batch_ref IS NULL OR property_id IS NOT NULL) NOT VALID` [B2] + `fk_payments_bulk_batch ... NOT VALID`), `197_payments_batch_ref_index.sql` (`-- migrate:no-transaction`, single-statement `CREATE INDEX CONCURRENTLY idx_payments_property_batch_ref` with explicit manual `pg_index.indisvalid` failure-recovery runbook [C6]), and `198_validate_payments_bulk_batch_fk.sql` (`SET LOCAL lock_timeout = '5s'; VALIDATE CONSTRAINT chk_payment_batch_requires_property; VALIDATE CONSTRAINT fk_payments_bulk_batch;` in a separate transaction under `SHARE UPDATE EXCLUSIVE`) enforce DB-level property isolation (`FORCE ROW LEVEL SECURITY` + least-privilege `pgapp_app` / `pgapp_maint` policies, zero grants to `pgapp_worker` / `pgapp_platform_ops`) and composite FK `payments (property_id, batch_ref) -> bulk_mark_paid_batches (property_id, batch_ref) ON DELETE RESTRICT` (`.10x/decisions/dba/bulk-mark-paid.md`).
- `bulk_mark_paid_batches_app_update` scopes strictly by `property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid` (so `SELECT ... FOR UPDATE` in Step 0a/0b sees `confirmed`/`expired` rows). `bulk_mark_paid_batches_maint_delete` (`FOR DELETE TO pgapp_maint`) keeps the `app.current_property_id` `NULLIF` predicate and enforces `AND status = 'expired' AND expires_at <= statement_timestamp() - INTERVAL '90 days'`. Phase 4/5 verification MUST inspect `pg_policies`, `pg_roles`, and `pg_auth_members` (including `PUBLIC` and inherited roles such as `pgapp_app`, noting `migrations/144_role_inheritance_and_audit_access_fix.sql` applied `WITH INHERIT FALSE, SET TRUE` to `pgapp_maint`) to prove zero permissive OR-bypass of the 90-day boundary, verify `FORCE ROW LEVEL SECURITY` (`relrowsecurity = true AND relforcerowsecurity = true`), verify the `runDaily` role (`pgapp_maint` via `postgres.WithinMaintTx` at `internal/app/bootstrap.go:982-1032`, `AcquireJobLockFenced` at `983`) has `rolsuper = false`, `rolbypassrls = false`, and `tableowner <> 'pgapp_maint'`, and produce live PG17 execution proof of retention enforcement.
- Full B1 lifecycle, expiry, confirmation-field, and deletion integrity lives in `BEFORE INSERT OR UPDATE OR DELETE` trigger `trg_bulk_mark_paid_batches_lifecycle` (`enforce_bulk_mark_paid_batches_lifecycle()`): `INSERT` must start in `previewed` with all 6 confirmation fields `NULL`; `UPDATE` allows `previewed -> confirmed|expired|conflicted` with immutable snapshot columns, checks `NEW.status = 'confirmed' AND clock_timestamp() >= OLD.expires_at` and raises `'bulk_mark_paid preview expired'` (`ERRCODE = 'check_violation'`) as a final DB integrity barrier (while Confirm retains HTTP `410` `payment.bulkPreviewExpired`), enforces all 6 confirmation fields (`idempotency_key`, `request_fingerprint`, `settled_count`, `total_settled_paise`, `committed_response_json`, `confirmed_at`) `NOT NULL` for `confirmed` and `NULL` for `previewed`/`expired`/`conflicted` (mirroring `chk_bulk_mark_paid_confirmed_fields`), and blocks updates on terminal statuses; `DELETE` independently rejects `OLD.status <> 'expired' OR OLD.expires_at > statement_timestamp() - INTERVAL '90 days'` (`check_violation`) across all roles. Migration validation MUST prove pre-existing invalid rows (`payments` and `bulk_mark_paid_batches`) cannot silently pass constraint validation.
- `CONTRACT.md` and `internal/apierr/codes.go` + `error-codes.json` are updated in place to document `POST /api/owner/dues/bulk-mark-paid/step-up`, `Idempotency-Key`, `total_settled_paise`, and the `payment.bulk*` error codes (`.10x/specs/2026-12-29-bulk-mark-paid-design.md`).

---

## Alternatives Considered

| Alternative | Pros | Cons | Why Not |
|---|---|---|---|
| **B. Async Outbox / Worker Saga** | Short HTTP transaction; decouples settlement from request latency | Breaks synchronous all-or-nothing UX; complicates Cashfree intent fencing; adds distributed state machine overhead | Over-engineered for <=50 DB-local rows; violates "boring by default" |
| **C. Keep Per-Due Transactions + Compensating Voids** | Minimal handler refactor | Allows partial financial recognition on crash/failover; compensating voids conflict with append-only ledger invariants (ADR-015) | Unacceptable financial-integrity risk |
| **D. Introduce v2 Routes + Temporary Response Aliases** | Avoids breaking hypothetical external callers | Duplicates routes and response fields despite zero `pg-react` bulk callers and production being on HOLD | Unnecessary API debt |

---

## Consequences

### Positive
- True all-or-nothing financial atomicity across up to 50 dues in one PostgreSQL transaction.
- Zero deadlock cycles across Bulk Confirm, Cashfree `ClaimInitiatingIntent`, Cashfree `SettleGatewayOrder`, and receipt/quarantine resolution (`(created_at ASC, id ASC)` deterministic quarantine ordering).
- Eliminates double payment recognition against in-flight or quarantined Cashfree orders.
- Cross-replica safe pre-OTP idempotency retries via durable `bulk_mark_paid_batches.committed_response_json`.
- Database-enforced property isolation (`FORCE ROW LEVEL SECURITY`) and composite FK `payments (property_id, batch_ref) -> bulk_mark_paid_batches (property_id, batch_ref) ON DELETE RESTRICT`.

### Negative
- Confirm holds row locks on up to 50 dues + their tenants for the duration of one transaction (mitigated by 50-due cap, `SET LOCAL lock_timeout = '5s'`, and indexed intent/quarantine lookups).
- Breaking contract change on `/api/owner/dues/bulk-mark-paid/confirm` requires coordinated `pg-react` implementation when frontend bulk UI is added (safe while production is on HOLD and `pg-react` has zero callers).

### Risks & Mitigations
- **Lock contention / timeout under concurrent billing or webhooks:** Mitigated by 50-due cap, `SET LOCAL lock_timeout = '5s'`, universal lock ordering, and mandatory live PG17 deadlock/concurrency tests (`REQUIRE_DB=1`).
- **Brute-force OTP bypass via deliberate tx rollback:** Mitigated by keeping `OTPRepo.IncrementAttempts` on `r.pool` outside the batch tx while running `MarkUsed` inside the batch tx.
- **Post-commit `fireSettle` / notification crash:** Existing `LedgerOutboxWorker` (`ledger_outbox_events`) and `notification.Dispatcher` (`outbox_events`) guarantee idempotent post-commit dispatch and restart recovery.

---

## Dependencies

- Depends on existing `internal/auth/service.go` (`RequestStepUpOTPWithChannel`, `VerifyStepUpOTPSpecific`), `internal/postgres/otp_repo.go`, `internal/postgres/intent_repo.go` (including fixing lines `330-335,488-493` to `ORDER BY created_at ASC, id ASC`), `internal/payment/service.go`, `internal/payment/order_settlement.go`, `internal/postgres/outbox_repo.go`, and `migrations/195_*`.
- Constrains future `pg-react` bulk mark-paid UI to follow the 3-step Preview -> Step-Up -> Confirm + `Idempotency-Key` flow.
- Constrains any future batch-size increase (>50) to require measured PG17 concurrency/latency evidence.
