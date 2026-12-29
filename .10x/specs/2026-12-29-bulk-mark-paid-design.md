# Bulk Mark-Paid — Design Specification (`bulk-mark-paid`)

**Date:** 2026-12-29
**Status:** Proposed (Phase 0 complete; awaiting Phase 3 package approval before Phase 4 implementation)
**Feature Slug:** `bulk-mark-paid`
**Scope:** `pg-go` backend only (`pg-react` edits out of scope; coordinated frontend contract documented)
**Release Status:** HOLD (local-only workflow; no push or deployment authorized)

---

## 1. Problem Statement & Current Defects

PG Cashflow currently exposes `POST /api/owner/dues/bulk-mark-paid/preview` and `POST /api/owner/dues/bulk-mark-paid/confirm` (`internal/api/router_owner.go:36-37`, `internal/api/handlers_owner_dashboard.go:669-841`). However, inspecting the live `div_dev` implementation reveals seven critical/high defects:

1. **Non-atomic batch execution (Critical):** `BulkMarkCashPaidConfirm` loops over `eligibleDues` and calls `h.Payments.MarkCashPaid` in separate PostgreSQL transactions. A failure on due #k leaves dues #1..#(k-1) permanently committed.
2. **Missing step-up OTP (Critical):** Confirm checks only `confirmed_total_paise`; it enforces no step-up authentication.
3. **No `due_ids` deduplication (High):** Duplicate UUIDs in `due_ids` double-count totals in Preview and partially commit before failing in Confirm.
4. **No durable idempotency (High):** `batch_ref` is generated randomly per request with no `Idempotency-Key` persistence; HTTP timeouts or load-balancer retries fail or risk double execution.
5. **TOCTOU & Cashfree race (High):** Unlocked `loadDuesByID` read is followed by per-due transactions in caller-supplied order, with no check against active/in-flight `payment_intents` (single or multi-due `payment_intent_dues`) or unresolved `payment_intent_quarantine` rows.
6. **Contract mismatch (Medium):** `CONTRACT.md:288` documents Confirm returning `total_amount_paise`, whereas the handler and Go tests use `total_settled_paise`.
7. **Unstructured `batch_ref` (Medium):** `batch_ref` is concatenated into `payments.raw_note` instead of stored as a structured, indexed foreign-key/reference column.

---

## 2. Goals & Non-Goals

### Goals
- Guarantee all-or-nothing atomicity for confirmed bulk cash settlements inside a single PostgreSQL transaction.
- Enforce owner-only authorization (`ownerAuth`) and mandatory server-pinned, batch-bound step-up OTP (`purpose = "bulk_mark_paid"`) on every Confirm.
- Prevent double payment recognition by fencing against active/uncertain Cashfree `payment_intents` (`initiating`, `created`, `dispatch_unknown`, `needs_review`, `paid`) and unresolved `payment_intent_quarantine` records using the universal top-down lock order (`tenants` → `dues` → `payment_intent_quarantine` → `payment_intents`).
- Provide durable cross-replica idempotency via `Idempotency-Key` and a persistent `bulk_mark_paid_batches` table.
- Cap batch size at **50 dues** and Preview TTL at **10 minutes**.
- Reconcile `CONTRACT.md` to match the upgraded API contract without adding temporary response aliases.

### Non-Goals
- No manager delegation (`router_manager.go` stays unchanged; managers remain denied fail-closed).
- No partial cash payments (preserves D2 locked rule: exact remaining due amount only).
- No edits to sibling `pg-react` repository (coordinated frontend integration is documented only).
- No changes to single-due `POST /api/owner/dues/:id/mark-cash-paid` beyond preserving shared domain/ledger invariants.
- No production deployment or release-HOLD change.

---

## 3. Architecture Overview (Approach A — Selected)

Three approaches were evaluated:
- **Approach A (Selected):** Single PostgreSQL transaction + durable `bulk_mark_paid_batches` snapshot table + tx-aware OTP consumption + structured `payments.batch_ref`.
- **Approach B (Rejected):** Async outbox/worker saga — breaks synchronous all-or-nothing confirmation and complicates Cashfree race fencing.
- **Approach C (Rejected):** Per-due transactions with compensating voids — fragile under crash/failover and incompatible with append-only ledger invariants (ADR-015).

### Lifecycle

```
1. POST /api/owner/dues/bulk-mark-paid/preview
   -> Authenticate owner (ownerAuth), deduplicate & cap due_ids (1..50)
   -> Filter eligible pending/partial dues in owner's property, excluding any due
      with an active/uncertain payment_intent or unresolved payment_intent_quarantine
   -> Compute canonical SHA-256 payload_hash over sorted eligible items
      (property_id, actor_user_id, currency="INR", sorted [(due_id, amount_paise, expected_status)])
   -> Persist immutable snapshot in bulk_mark_paid_batches (status='previewed', expires_at=now+10m)
   -> Return batch_ref, expires_at, eligible_count, total_amount_paise, eligible_dues, skipped_dues
   -> Zero SMS/email OTP dispatched; zero financial writes.

2. POST /api/owner/dues/bulk-mark-paid/step-up
   -> Authenticate owner (ownerAuth), validate batch_ref belongs to (owner, property),
      status='previewed', and now < expires_at
   -> Issue server-pinned step-up OTP via RequestStepUpOTPWithChannel(
        ctx, ownerPhone, "bulk_mark_paid", &batch.ID
      ) with OTP expiry capped at min(defaultOTPTTL, batch.ExpiresAt)
   -> Respect existing resend cooldowns and rate limits.

3. POST /api/owner/dues/bulk-mark-paid/confirm
   -> Authenticate owner (ownerAuth), require Idempotency-Key header, batch_ref, otp, optional note
   -> Single PostgreSQL transaction (SET LOCAL lock_timeout = '5s'):
      a. Lock bulk_mark_paid_batches row (FOR UPDATE) by batch_ref + property_id
      b. Idempotency check:
         - If status='confirmed' and idempotency_key matches -> return stored committed_response_json (HTTP 200) even if expires_at has passed
         - If status='confirmed' and idempotency_key differs -> HTTP 409 (batch_already_confirmed)
         - Check (property_id, idempotency_key) uniqueness -> if key reused for different batch_ref -> HTTP 409 (idempotency_key_conflict)
      c. Validate actor_user_id == owner, status == 'previewed', now < expires_at (else 409/410)
      d. Lock distinct tenants (ORDER BY id ASC FOR UPDATE)
      e. Lock all snapshot dues (ORDER BY due_date ASC, id ASC FOR UPDATE)
      f. Revalidate every due: still belongs to property, status & amount_paise match snapshot (recompute payload_hash == stored payload_hash; any drift -> rollback & HTTP 409 stale_preview)
      g. Fence Cashfree: check payment_intent_quarantine (status <> 'resolved' AND due_ids && $1)
         and payment_intents / payment_intent_dues (status IN ('initiating','created','dispatch_unknown','needs_review','paid'));
         any hit -> rollback & HTTP 409 gateway_intent_in_flight
      h. Verify & atomically consume OTP inside the same tx (purpose='bulk_mark_paid', batch_id=batch.ID);
         NOTE: wrong-OTP attempt increments execute on pool outside tx rollback so brute-force lockout holds!
      i. For each due in deterministic order:
         - Apply exact remaining cash payment (due.ApplyPayment)
         - Update dues row
         - Insert payments row with structured batch_ref
         - Publish EvtCashPaymentRecorded + EvtDuePaid events inside tx
      j. Update bulk_mark_paid_batches: status='confirmed', idempotency_key, confirmed_at, settled_count, total_settled_paise, committed_response_json
      k. COMMIT single PostgreSQL transaction
   -> Post-commit: invoke fireSettle for each settled payment (ledger journal & streak hooks) via existing post-commit runner
   -> Return HTTP 200 { batch_ref, settled_count, total_settled_paise, payments }
```

---

## 4. API Contract (`CONTRACT.md` Alignment)

All three routes live on `ownerAuth` (`internal/api/router_owner.go`):

| Method | Path | Request | Response (200) |
|---|---|---|---|
| `POST` | `/api/owner/dues/bulk-mark-paid/preview` | `{ "due_ids": uuid[] }` (1..50 unique IDs after dedup; raw input capped at 50) | `{ "batch_ref": string, "expires_at": RFC3339, "eligible_count": int, "total_amount_paise": int64, "total_amount_rupees": float64, "eligible_dues": EligibleDueItem[], "skipped_dues": SkippedDueItem[] }` |
| `POST` | `/api/owner/dues/bulk-mark-paid/step-up` | `{ "batch_ref": string }` | `{ "batch_ref": string, "channel": string, "destination": string, "expires_at": RFC3339 }` |
| `POST` | `/api/owner/dues/bulk-mark-paid/confirm` | Header: `Idempotency-Key: <non-empty string>`<br>Body: `{ "batch_ref": string, "otp": string, "note"?: string }` | `{ "batch_ref": string, "settled_count": int, "total_settled_paise": int64, "payments": Payment[] }` |

### Error Codes (aligned with `internal/apierr/error-codes.json`)
- `400` `bulk_mark_paid.invalid_request` — empty `due_ids`, >50 `due_ids`, missing `Idempotency-Key`, missing `batch_ref` or `otp`.
- `403` `auth.forbidden` — non-owner role (managers/tenants fail closed) or actor mismatch on `batch_ref`.
- `404` `bulk_mark_paid.batch_not_found` — unknown `batch_ref` or property mismatch (no cross-property existence leak).
- `409` `bulk_mark_paid.stale_preview` — any due status/amount drifted since Preview; caller must re-preview.
- `409` `bulk_mark_paid.gateway_intent_in_flight` — any due has an active/uncertain Cashfree intent or unresolved quarantine record.
- `409` `bulk_mark_paid.idempotency_conflict` — `Idempotency-Key` reused for a different `batch_ref`, or batch already confirmed with a different key.
- `410` `bulk_mark_paid.preview_expired` — Preview TTL (10m) elapsed before confirmation.
- `401` / `429` — existing step-up OTP invalid/expired/locked/cooldown error codes.

---

## 5. Data Model & Migration Summary (Migration `196`)

1. **New table `bulk_mark_paid_batches`:**
   - `id UUID PRIMARY KEY DEFAULT gen_random_uuid()`
   - `batch_ref TEXT NOT NULL UNIQUE`
   - `property_id UUID NOT NULL REFERENCES properties(id)`
   - `actor_user_id UUID NOT NULL REFERENCES users(id)`
   - `status TEXT NOT NULL CHECK (status IN ('previewed','confirmed','expired','conflicted'))`
   - `due_ids UUID[] NOT NULL`
   - `snapshot_items JSONB NOT NULL` (sorted `[{due_id, tenant_id, amount_paise, expected_status}]`)
   - `payload_hash TEXT NOT NULL` (hex SHA-256)
   - `expected_total_paise BIGINT NOT NULL CHECK (expected_total_paise > 0)`
   - `idempotency_key TEXT`
   - `settled_count INT`
   - `total_settled_paise BIGINT`
   - `committed_response_json JSONB`
   - `expires_at TIMESTAMPTZ NOT NULL`
   - `confirmed_at TIMESTAMPTZ`
   - `created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`
   - Unique partial index: `UNIQUE (property_id, idempotency_key) WHERE idempotency_key IS NOT NULL`
   - Index: `(property_id, status, expires_at)` for scoped lookups and non-destructive expiry cleanup (never deletes `status = 'confirmed'` rows).
   - RLS enabled + forced (`FORCE ROW LEVEL SECURITY`) matching property-scoped `pgapp_app` policy.
2. **Alter table `payments`:**
   - `ADD COLUMN IF NOT EXISTS batch_ref TEXT REFERENCES bulk_mark_paid_batches(batch_ref)` (nullable; backward-compatible expand-only change).
   - Partial index `idx_payments_batch_ref ON payments (batch_ref) WHERE batch_ref IS NOT NULL`.
3. **Migration safety:** `SET lock_timeout = '5s';` at top of migration `196_bulk_mark_paid_batches.sql`; expand-only DDL; rollback script documented in DBA decision record.

---

## 6. Concurrency, HA & Failure Modes

- **Universal Lock Order:** `bulk_mark_paid_batches` (Level 0) → `tenants` (`ORDER BY id ASC`, Level 1) → `dues` (`ORDER BY due_date ASC, id ASC`, Level 2) → `payment_intent_quarantine` / `payment_intents` (Level 2.5) → `otp_requests` (Level 2.6) → `payments` / `events` (Level 3). Matches `internal/postgres/intent_repo.go:265-336` and `internal/payment/service.go:364-433`, eliminating deadlock cycles with Cashfree intent creation and webhook settlement.
- **Multi-Replica HA:** Zero process-local state. Batch snapshots, OTP challenges, and idempotency keys live in PostgreSQL primary. Any API replica can handle Preview, Step-Up, Confirm, or retry after HTTP response loss.
- **Primary Failover / DB Uncertainty:** Fails closed on DB error or read-only replica; previously committed batches replay safely via `Idempotency-Key` once primary write ownership is restored.
- **Preview with 0 Eligible Dues:** If all requested `due_ids` are skipped (e.g., already paid or gateway intent in flight), Preview returns HTTP 200 with `eligible_count: 0`, `batch_ref: ""` (no batch row persisted; nothing to confirm).

---

## 7. Testing & Verification Strategy (for Phase 4–5 Sixth Sense)

1. **Unit & Handler Tests:** Deduplication, >50 cap rejection, 0-eligible preview, owner-only RBAC / manager fail-closed, missing `Idempotency-Key`, invalid/wrong-purpose/wrong-batch/expired/replayed OTP, stale preview 409, response schema parity.
2. **Live PostgreSQL Concurrency & Atomicity Tests (`REQUIRE_DB=1`):**
   - Mid-batch failure injection rolls back ALL payments, dues updates, events, AND OTP `used` flag (while wrong-OTP attempt counter persists).
   - Concurrent Confirm race (2 goroutines with same/different `Idempotency-Key`): exactly 1 financial write; same-key retry returns identical response; different-key concurrent confirm gets 409.
   - Concurrent Cashfree intent creation vs Bulk Mark-Paid Confirm on overlapping dues: serialized cleanly, zero deadlocks, never both succeed.
   - Unresolved `payment_intent_quarantine` blocks Preview and Confirm.
   - Double-entry ledger conservation (`TestE2EMoneyLifecycle_DoubleEntryConservation` / `make golden`) passes after bulk cash batch.
3. **Security & Migration Gates:** RLS isolation test on `bulk_mark_paid_batches` across properties; `TestGate07_LockSafetyStaticLinter` passes on migration 196.

---

## 8. Coordinated `pg-react` Follow-Up (Out of Scope Here)

Documented for future `pg-react` work (not modified in `pg-go`):
- Add `previewBulkMarkPaid`, `requestBulkMarkPaidStepUp`, and `confirmBulkMarkPaid` API clients.
- Enforce `Idempotency-Key` generation per confirmation attempt and disable double-submit.
- Render `skipped_dues` reasons (including `gateway_intent_in_flight`) and `expires_at` countdown.
- Handle `409` (`stale_preview`, `gateway_intent_in_flight`) and `410` (`preview_expired`) by prompting fresh Preview + fresh OTP.
- Display server-returned `total_settled_paise` on success.
