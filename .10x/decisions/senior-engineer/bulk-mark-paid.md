# Bulk Mark-Paid — Senior Engineer Implementation Approach

**Date:** 2026-12-29
**Feature:** `bulk-mark-paid`
**Status:** Proposed (Phase 3 complete; **PAUSED** awaiting user approval before Phase 4 Sixth Sense implementation)
**Canonical ADR:** `docs/adr/038-bulk-mark-paid-atomic-batch.md`

## File-by-File Implementation Plan (Not Yet Executed)

1. **`migrations/196_bulk_mark_paid_batches.sql` (new):**
   - Begin with `SET lock_timeout = '5s';`.
   - Create `bulk_mark_paid_batches` with `CHECK` constraints, `ux_bulk_mark_paid_batches_prop_idem`, `idx_bulk_mark_paid_batches_prop_status_exp`, `ENABLE ROW LEVEL SECURITY`, `FORCE ROW LEVEL SECURITY`, property-scoped policy, and role grants (`pgapp_app`, `pgapp_worker`, `pgapp_maint`).
   - `ALTER TABLE payments ADD COLUMN IF NOT EXISTS batch_ref TEXT REFERENCES bulk_mark_paid_batches(batch_ref);` + `CREATE INDEX IF NOT EXISTS idx_payments_batch_ref ON payments (batch_ref) WHERE batch_ref IS NOT NULL;`.
2. **`internal/domain/join.go` & `internal/domain/payment.go` (edit):**
   - Add `(s PaymentIntentStatus) IsBlockingManualSettlement() bool` returning `true` for `IntentInitiating`, `IntentCreated`, `IntentDispatchUnknown`, `IntentNeedsReview`, `IntentPaid`.
   - Add `BatchRef *string` (`json:"batch_ref,omitempty"`) to `domain.Payment` and define `BulkMarkPaidBatch` / `BulkMarkPaidSnapshotItem` structs.
3. **`internal/postgres/otp_repo.go` & `internal/auth/service.go` (edit):**
   - In `OTPRepo.MarkUsed(ctx, id)`: check `if tx, ok := TxFromContext(ctx); ok { ... }` so `UPDATE otp_requests SET used=TRUE WHERE id=$1 AND used=FALSE` participates in the caller's transaction.
   - Keep `OTPRepo.IncrementAttempts(ctx, id)` on `r.pool.Exec` so failed OTP guesses ALWAYS persist even when Confirm rolls back!
   - Export `const PurposeBulkMarkPaid = "bulk_mark_paid"` in `internal/auth/service.go`; add optional `expiresAtCap *time.Time` (or helper `RequestStepUpOTPWithCap`) so OTP expiry never exceeds `batch.ExpiresAt`.
4. **`internal/postgres/bulk_mark_paid_repo.go` (new) & `internal/postgres/payment_repo.go` (edit):**
   - Implement `CreateSnapshot`, `GetByRefForUpdate`, `FindByIdempotencyKey`, `FindBlockingDueIDs` (single SQL query checking `payment_intent_quarantine WHERE status <> 'resolved' AND due_ids && $1` UNION `payment_intents` by `due_id` UNION `payment_intent_dues` JOIN `payment_intents` where status in blocking set), and `MarkConfirmed`.
   - Update `PaymentRepo.Create` (and `Select` scan columns) to persist/read `batch_ref`.
5. **`internal/payment/bulk_cash.go` (new):**
   - `PreviewBulkCashPaid(ctx, propID, actorID, dueIDs)`: validate `1..50`, deduplicate preserving deterministic order, load dues + blocking Cashfree/quarantine due IDs, partition into `eligible` / `skipped` (`not_found`, `already_settled`, `gateway_intent_in_flight`), compute SHA-256 `payload_hash` over sorted canonical JSON (`property_id`, `actor_user_id`, `currency: "INR"`, sorted `[{due_id, amount_paise, expected_status}]`). If `len(eligible) == 0`, return without persisting. Otherwise persist `bulk_mark_paid_batches` with `expires_at = now + 10m`.
   - `RequestBulkCashPaidStepUp(ctx, propID, actorID, ownerPhone, batchRef)`: load batch, verify owner+property+`status='previewed'`+unexpired, call `RequestStepUpOTPWithCap(ctx, ownerPhone, PurposeBulkMarkPaid, &batch.ID, batch.ExpiresAt)`.
   - `ConfirmBulkCashPaid(ctx, propID, actorID, ownerPhone, batchRef, otp, idempotencyKey, note)`:
     - Single `s.runInTx` with `SET LOCAL lock_timeout = '5s'`:
       - Level 0: lock `bulk_mark_paid_batches` `FOR UPDATE`; handle idempotent replay (`status='confirmed'` + same key → return stored JSON) and key conflict (`409`); check `actor_user_id`, `status='previewed'`, `now < expires_at`.
       - Level 1: lock distinct `tenants` `ORDER BY id ASC FOR UPDATE`.
       - Level 2: lock snapshot `dues` `ORDER BY due_date ASC, id ASC FOR UPDATE`; verify count, property, payable status, exact amounts, and recomputed `payload_hash == batch.PayloadHash` (else `ErrStalePreview`).
       - Level 2.5: call `FindBlockingDueIDs` inside tx (any hit → `ErrGatewayIntentInFlight`).
       - Level 2.6: verify & consume OTP via `VerifyStepUpOTPSpecific(txCtx, ownerPhone, otp, PurposeBulkMarkPaid, &batch.ID)`.
       - Level 3: apply `due.ApplyPayment(due.Amount, at)`, update `dues`, insert `payments` with `BatchRef: &batch.BatchRef`, publish `EvtCashPaymentRecorded` + `EvtDuePaid`, persist `committed_response_json` and `status='confirmed'` on `bulk_mark_paid_batches`.
     - Post-commit: invoke `s.fireSettle` for each settled payment.
6. **`internal/api/router_owner.go`, `internal/api/handlers_owner_dashboard.go`, `internal/api/deps.go`, `internal/apierr/error-codes.json`, `CONTRACT.md` (edit):**
   - Register `ownerAuth.POST("/dues/bulk-mark-paid/step-up", h.BulkMarkCashPaidStepUp)`.
   - Wire `BulkMarkCashPaidPreview`, `BulkMarkCashPaidStepUp`, `BulkMarkCashPaidConfirm` as thin handlers with `Idempotency-Key` header extraction and error-code mapping.
   - Update `internal/apierr/error-codes.json` and `CONTRACT.md` Rev 14 (no response aliases).

## Tricky Gotchas to Watch in Phase 4

1. **Idempotency replay on expired batch:** Check `status == 'confirmed' && idempotency_key == key` **BEFORE** checking `now >= expires_at` so a delayed retry after commit still receives HTTP 200!
2. **Idempotency key reused across two different `batch_ref`s:** If `idempotency_key` already exists on another row for the same `property_id`, the unique partial index `ux_bulk_mark_paid_batches_prop_idem` (and an upfront lookup inside Level 0) catches it and returns `409 bulk_mark_paid.idempotency_conflict`.
3. **Lock order with `intent_repo.go`:** `dues` MUST be locked `ORDER BY due_date ASC, id ASC FOR UPDATE` (NOT `ORDER BY id ASC` alone!) to match `internal/postgres/intent_repo.go:286` verbatim.
4. **Post-commit `fireSettle` inside `runInTx`:** Capture `settledPayments` slice copy and register post-commit hooks cleanly after `COMMIT` returns `nil` (never fire before commit).

## Rollback Strategy

- **Before merge/release (local `div_dev`):** Revert Phase 4 commits cleanly; drop migration `196` objects on test DBs if applied.
- **After future production launch:** Forward-fix only; never drop `bulk_mark_paid_batches` or `payments.batch_ref` once live financial batches exist.
