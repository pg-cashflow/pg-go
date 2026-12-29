# Bulk Mark-Paid — Principal Architect Decision

**Date:** 2026-12-29
**Feature:** `bulk-mark-paid`
**Status:** Proposed (Phase 2 complete; awaiting Phase 3 package approval)
**Canonical ADR:** `docs/adr/038-bulk-mark-paid-atomic-batch.md`
**Spec:** `.10x/specs/2026-12-29-bulk-mark-paid-design.md`

## Component Boundaries & Ownership

1. **HTTP Layer (`internal/api/handlers_owner_dashboard.go`, `router_owner.go`):**
   - Thin boundary only: extract `property_id` + `user_id` from `ownerAuth` claims, validate request shape (`1..50` `due_ids`, non-empty `Idempotency-Key`, `batch_ref`, `otp`), delegate to `BulkMarkPaidService`, map domain errors via `internal/apierr`.
   - Removes the current anti-pattern of looping `h.Payments.MarkCashPaid` in the HTTP handler.
2. **Payment / Batch Domain Service (`internal/payment/bulk_cash.go`):**
   - Owns Preview deduplication, canonical SHA-256 `payload_hash` computation, Step-Up eligibility validation, and single-transaction Confirm orchestration.
   - Reuses `due.ApplyPayment`, `EvtCashPaymentRecorded`, `EvtDuePaid`, and `fireSettle` post-commit hooks — zero duplicated settlement math.
3. **Persistence Layer (`internal/postgres/bulk_mark_paid_repo.go`, `internal/postgres/otp_repo.go`, `internal/postgres/payment_repo.go`):**
   - `BulkMarkPaidRepo`: CRUD + `FOR UPDATE` locking on `bulk_mark_paid_batches`, Cashfree intent + quarantine fencing queries (`payment_intent_quarantine`, `payment_intents`, `payment_intent_dues`), and idempotency lookup.
   - `OTPRepo`: tx-aware `MarkUsed` (uses `TxFromContext(ctx)` when present) while keeping `IncrementAttempts` on `r.pool` so failed attempts commit even on tx rollback.
   - `PaymentRepo.Create`: persists nullable `payments.batch_ref`.

## Data Flow & Universal Lock Order

```
Confirm Tx (SET LOCAL lock_timeout = '5s'):
  Level 0:   bulk_mark_paid_batches (FOR UPDATE by batch_ref + property_id)
             -> idempotency replay check (returns stored JSON if confirmed + same key)
  Level 1:   tenants (ORDER BY id ASC FOR UPDATE)
  Level 2:   dues (ORDER BY due_date ASC, id ASC FOR UPDATE)  [matches intent_repo.go:286]
             -> revalidate property_id, status, amount_paise, payload_hash
  Level 2.5: payment_intent_quarantine (status <> 'resolved' AND due_ids && $1)
             + payment_intents / payment_intent_dues (blocking statuses)
  Level 2.6: otp_requests (tx-aware MarkUsed for purpose='bulk_mark_paid', batch_id=batch.ID)
  Level 3:   dues UPDATE + payments INSERT (with batch_ref) + events INSERT
             + bulk_mark_paid_batches UPDATE (status='confirmed', committed_response_json)
  COMMIT -> post-commit fireSettle per settled payment
```

## Failure Modes & Recovery

- **Mid-batch DB error / constraint failure:** Entire PostgreSQL tx rolls back; zero payments, zero due updates, zero events, OTP remains unconsumed.
- **API replica crash after COMMIT, before HTTP 200:** Client retries with same `Idempotency-Key` on any replica → Level 0 lock finds `status='confirmed'` + matching `idempotency_key` → returns exact `committed_response_json` (even if `expires_at` has elapsed).
- **Concurrent Cashfree intent creation vs Bulk Confirm:** Both lock `tenants` → `dues` (`due_date ASC, id ASC`) → `payment_intent_quarantine` → `payment_intents`. Strictly serialized, zero deadlock cycle; whichever commits first blocks the other.
- **DB primary failover / read-only error:** Fails closed; no in-memory cache or sticky-session fallback.
