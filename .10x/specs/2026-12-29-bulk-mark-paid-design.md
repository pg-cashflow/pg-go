# Bulk Mark-Paid — Design Specification (`bulk-mark-paid`)

**Date:** 2026-12-29
**Status:** Proposed (Phase 0–3 design amended; awaiting user approval before Phase 4 implementation)
**Feature Slug:** `bulk-mark-paid`
**Scope:** `pg-go` backend only (`pg-react` edits out of scope; coordinated frontend contract documented)
**Release Status:** HOLD (local-only workflow; no push or deployment authorized)
**Related Artifacts:**
- Architectural Decision & C1 Lock Hierarchy: `docs/adr/038-bulk-mark-paid-atomic-batch.md`
- Migration `196`–`198` DDL, Grants, Immutability Trigger & RLS: `.10x/decisions/dba/bulk-mark-paid.md`
- Threat Model & Security Controls: `.10x/decisions/security/bulk-mark-paid.md`
- Phase 4–5 Delivery Plan & Task Slices: `.10x/decisions/engineering-manager/bulk-mark-paid.md`

---

## 1. Problem Statement & Current Defects

PG Cashflow currently exposes `POST /api/owner/dues/bulk-mark-paid/preview` and `POST /api/owner/dues/bulk-mark-paid/confirm` (`internal/api/router_owner.go:36-37`, `internal/api/handlers_owner_dashboard.go:651-841`). Inspecting the live `div_dev` implementation established eight production-blocking defects:

1. **Non-atomic batch execution (Critical):** `BulkMarkCashPaidConfirm` loops over `eligibleDues` calling `h.Payments.MarkCashPaid` in separate PostgreSQL transactions. A failure on due #k leaves dues #1..#(k-1) permanently committed.
2. **Missing step-up OTP (Critical):** Confirm validates only `confirmed_total_paise`; it enforces no step-up authentication.
3. **No `due_ids` canonicalization or duplicate rejection (High):** `BulkMarkPaidPreviewRequest.DueIDs` binds directly as `[]uuid.UUID` (`handlers_owner_dashboard.go:652`), allowing duplicate UUIDs (exact or case-variant) to double-count totals in Preview and partially commit before failing in Confirm, while malformed UUIDs fall into Gin's generic `400` bind error.
4. **Cross-property silent skipping & leakage risk (High):** Preview silently classifies missing or foreign-property dues into `skipped_dues` with `"not_found"` instead of rejecting invalid cross-property selections atomically without leaking foreign existence.
5. **No durable idempotency (High):** `batch_ref` is generated randomly per request with no `Idempotency-Key` persistence; HTTP timeouts, lost responses, or load-balancer retries fail or risk double execution.
6. **TOCTOU & Cashfree gateway race (High):** Unlocked `loadDuesByID` read is followed by per-due transactions in caller-supplied order, with no check against active/uncertain `payment_intents` (single-due `payment_intents.due_id` or multi-due `payment_intent_dues.due_id`) or unresolved `payment_intent_quarantine` rows.
7. **Contract mismatch (Medium):** `CONTRACT.md:288` documents Confirm returning `total_amount_paise`, whereas the handler and Go tests return `total_settled_paise`.
8. **Unstructured `batch_ref` & missing outbox alignment (Medium):** `batch_ref` is concatenated into `payments.raw_note` instead of stored as a structured, composite-FK-enforced column (`payments.batch_ref`), and batch domain/ledger/notification side effects must preserve `MarkCashPaid`/`PaymentRepo.Create` transactional outbox semantics.

---

## 2. Goals & Non-Goals

### Goals
- Guarantee all-or-nothing atomicity for confirmed bulk cash settlements inside a single PostgreSQL transaction (`SET LOCAL lock_timeout = '5s'`).
- Enforce owner-only authorization (`ownerAuth`) and mandatory server-pinned, batch-bound step-up OTP (`purpose = "bulk_mark_paid"`) on every new Confirm execution.
- Enforce pre-DB UUID parsing/canonicalization and duplicate rejection (`422 Unprocessable Entity`), plus atomic non-leaking cross-property/missing-due rejection (`404` `invalid_due_selection`).
- Prevent double payment recognition by fencing against all active/uncertain Cashfree `payment_intents` (`initiating`, `created`, `dispatch_unknown`, `needs_review`, `paid`) across both `payment_intents.due_id` and `payment_intent_dues.due_id`, plus all unresolved `payment_intent_quarantine` rows, using the universal top-down lock order (`docs/adr/038-bulk-mark-paid-atomic-batch.md`).
- Provide durable cross-replica idempotency with **pre-OTP replay** scoped by `(property_id, actor_user_id, idempotency_key)` and canonical SHA-256 `request_fingerprint`.
- Preserve all `MarkCashPaid` and `PaymentRepo.Create` side effects (`due.ApplyPayment`, `dues.Update`, `payments`, `payment_allocations`, `ledger_outbox_events`, `events`, `outbox_events`, and post-commit `fireSettle`) with strict transactional outbox guarantees.
- Cap batch size at **50 dues** and Preview TTL at **10 minutes**.
- Reconcile `CONTRACT.md` to match the upgraded API contract without adding temporary response aliases.

### Non-Goals
- No manager delegation (`router_manager.go` stays unchanged; managers and tenants remain fail-closed with `403`).
- No partial cash payments (preserves D2 locked rule: exact remaining due amount only).
- No edits to sibling `pg-react` repository (coordinated frontend follow-up is documented only).
- No changes to single-due `POST /api/owner/dues/:id/mark-cash-paid` or ordinary login OTP semantics beyond shared repository compatibility.
- No production deployment or release-HOLD change.

---

## 3. Authoritative Lifecycle & Architectural Contracts (C1–C5)

### 3.1 Step 1 — Preview (`POST /api/owner/dues/bulk-mark-paid/preview`)
1. Authenticate owner (`ownerAuth`) and resolve authoritative `(property_id, actor_user_id)` from server claims (`propertyIDFromClaims`, `userIDFromClaims`).
2. Bind JSON with `BulkMarkPaidPreviewRequest.DueIDs` typed as `[]string` (replacing `[]uuid.UUID` in `internal/api/handlers_owner_dashboard.go:652`) so malformed UUID elements do not fall into Gin's generic `400` bind error.
3. **Pre-DB Validation & Canonicalization (zero DB queries, zero locks, zero OTP quota):**
   - Reject empty `due_ids` (`len == 0`) or `len > 50` with HTTP `422` (`payment.bulkInvalidDueCount`).
   - Parse every string element with `uuid.Parse`, normalize to canonical lowercase `u.String()`, and check for duplicates in a single pass.
   - Reject any malformed UUID with HTTP `422` (`payment.bulkInvalidDueID`) and any exact or case-variant duplicate (including a 50-element payload containing a duplicate or identical UUIDs) with HTTP `422` (`payment.bulkDuplicateDue`). Do **not** silently deduplicate.
4. **Authoritative Property-Membership Gate (never silently skip missing or foreign dues):**
   - Query `dues` for all canonical `due_ids` using `pgapp_app` property-scoped query (`WHERE id = ANY($1::uuid[]) AND property_id = $2`).
   - If the returned count `< len(canonicalDueIDs)` (meaning **any** submitted `due_id` is missing or belongs to another property), reject the **entire** Preview request with **HTTP `404`**:
     ```json
     {
       "error": "invalid_due_selection",
       "message": "One or more selected dues are unavailable.",
       "code": "payment.bulkInvalidDueSelection"
     }
     ```
     *Contract note:* This handler-specific 404 body explicitly preserves the required `"error": "invalid_due_selection"` and `"message"` contract alongside `"code": "payment.bulkInvalidDueSelection"` from `apierr`. It leaks zero foreign due existence, foreign tenant/property IDs, foreign payment status, or which specific `due_id` failed, and creates zero batch or OTP records.
5. **Same-Property Eligibility & Cashfree Fencing Filter:**
   - All `due_ids` are now proven to belong to `property_id`.
   - Classify each due deterministically:
     - If `due.Status` is not `pending` or `partial` (e.g., `paid`, `waived`) -> append to `skipped_dues` with `reason = string(due.Status)`.
     - If due is blocked by an active/uncertain Cashfree intent (`payment_intents.status IN ('initiating', 'created', 'dispatch_unknown', 'needs_review', 'paid')` via `payment_intents.due_id` or `payment_intent_dues.due_id`) or any unresolved `payment_intent_quarantine` row (`status <> 'resolved' AND due_ids && $1::uuid[]`) -> append to `skipped_dues` with `reason = "gateway_intent_in_flight"`.
     - Otherwise -> append to `eligible_dues` (sorted canonically by `(due_date ASC, due_id ASC)`).
   - If `len(eligible_dues) == 0`: return `200 OK` with `batch_ref: ""`, `eligible_count: 0`, `total_amount_paise: 0`, `total_amount_rupees: 0`, `eligible_dues: []`, `skipped_dues`. Persist **no** `bulk_mark_paid_batches` row and send **no** OTP.
6. **Immutable Snapshot Persistence:**
   - Compute canonical SHA-256 `payload_hash` over canonical JSON:
     `{ "property_id": "<uuid>", "actor_user_id": "<uuid>", "currency": "INR", "items": [{ "due_id": "<uuid>", "tenant_id": "<uuid>", "amount_paise": <int64>, "expected_status": "<status>" }, ...] }` (sorted by `(due_date ASC, due_id ASC)`).
   - Generate opaque server `batch_ref` (`bulk_cash_<YYYYMMDDHHMMSS>_<random_hex_8>`).
   - Insert into `bulk_mark_paid_batches` (`status = 'previewed'`, `expires_at = now + 10m`).
   - Return `200 OK` with `batch_ref`, `expires_at`, `eligible_count`, `total_amount_paise`, `total_amount_rupees`, `eligible_dues`, `skipped_dues`. Zero OTP dispatched; zero financial writes.

### 3.2 Step 2 — Explicit Step-Up OTP (`POST /api/owner/dues/bulk-mark-paid/step-up`)
1. Authenticate owner (`ownerAuth`) and resolve `(property_id, actor_user_id)`.
2. Bind `{ "batch_ref": string }` (`400` `payment.bulkInvalidRequest` if blank).
3. Load `bulk_mark_paid_batches` by `(batch_ref, property_id)`:
   - Not found or property mismatch -> `404` `payment.bulkBatchNotFound`.
   - `actor_user_id != claims.UserID` -> `403` `auth.forbidden`.
   - `status == 'confirmed'` -> `409` `payment.bulkBatchAlreadyConfirmed`.
   - `status != 'previewed'` or `now >= expires_at` -> `410` `payment.bulkPreviewExpired`.
4. **Explicit OTP Identifier Mapping (B4):** `otp_requests.batch_id` is `UUID`, whereas the API accepts textual `batch_ref` (`TEXT`). Step-Up and Confirm MUST enforce:
   ```
   API receives batch_ref (TEXT)
     -> Server resolves bulk_mark_paid_batches.id (UUID PRIMARY KEY)
     -> OTP request binds otp_requests.batch_id = batch.ID (UUID)
     -> Verification requires the exact same batch.ID (UUID)
   ```
   Never attempt to store textual `batch_ref` in `otp_requests.batch_id`.
   Issue server-pinned step-up OTP via `auth.Service.RequestStepUpOTPWithChannel(ctx, ownerPhone, "bulk_mark_paid", &batch.ID)`:
   - `internal/auth/service.go:22` retains `OTPTTL = 5 * time.Minute` unchanged for all purposes (ordinary login OTP semantics untouched).
   - Add a dedicated `"bulk_mark_paid"` SMS template branch in `internal/auth/service.go:349-354` (alongside `"payout_approval"`).
   - Confirm enforces both OTP expiry (`5m`) and batch Preview TTL (`now < batch.ExpiresAt` -> `410` `payment.bulkPreviewExpired`), so a 5-minute OTP can never execute an expired 10-minute batch.
   - Reuses existing `OTPRepo.CreateWithQuota` cooldown and rate-limit protections (`429` `auth.rateLimited`, `422` `auth.noDeliveryChannel`).

### 3.3 Step 3 — Single-Transaction Atomic Confirm (`POST /api/owner/dues/bulk-mark-paid/confirm`)
1. **Pre-Transaction Request Binding & Canonical Fingerprinting:**
   - Authenticate owner (`ownerAuth`) and resolve authoritative `(property_id, actor_user_id)` strictly from server context (never from body/headers).
   - Require non-empty `Idempotency-Key` header (trimmed, max 128 chars; missing/blank/overlong -> `400` `payment.bulkInvalidRequest`).
   - Bind JSON `{ "batch_ref": string, "otp": string, "note"?: string }` (missing `batch_ref` or `otp` -> `400` `payment.bulkInvalidRequest`). Client-supplied due IDs or totals are neither accepted nor trusted.
   - Compute canonical SHA-256 `request_fingerprint` over:
     ```json
     {
       "actor_user_id": "<claims.UserID lowercase uuid>",
       "batch_ref": "<trimmed batch_ref>",
       "note": "<strings.TrimSpace(req.Note)>",
       "property_id": "<claims.PropertyID lowercase uuid>"
     }
     ```
     **Security & Replay Rule:** `request_fingerprint` explicitly **includes** `batch_ref` and every business-affecting confirmation field (`property_id`, `actor_user_id`, `batch_ref`, trimmed `note`) and explicitly **excludes** raw `otp` and `Idempotency-Key` itself so safe client retries (with the same or omitted/re-entered OTP after commit) match the original fingerprint.
2. **Single PostgreSQL Transaction (`pgapp_app` `WithinTx`, `SET LOCAL lock_timeout = '5s'`):**
   Executes the exact C1 lock hierarchy defined in `docs/adr/038-bulk-mark-paid-atomic-batch.md`:
   - **Level -1 (Idempotency Advisory Lock):** `pg_advisory_xact_lock(hashtextextended('bulk_mark_paid:' || property_id || ':' || actor_user_id || ':' || idempotency_key, 0))` — serializes concurrent identical or colliding `(property_id, actor_user_id, idempotency_key)` requests before any row lock.
   - **Level 0 (Pre-OTP Idempotency Lookup & Batch Row Lock — Short-Circuit):**
     - **Step 0a:** `SELECT ... FROM bulk_mark_paid_batches WHERE property_id = $1 AND actor_user_id = $2 AND idempotency_key = $3 FOR UPDATE`.
       - **If found:**
         - If `status == 'confirmed'` and `request_fingerprint == computedFingerprint` and `batch_ref == req.BatchRef`: **SHORT-CIRCUIT & RETURN `200 OK` with persisted `committed_response_json` BEFORE OTP verification** (even if OTP is already `used = TRUE` or `expires_at` has elapsed).
         - Otherwise (`request_fingerprint != computedFingerprint`, `batch_ref != req.BatchRef`, or key bound to non-confirmed state): **ABORT & RETURN `409` (`payment.bulkIdempotencyConflict`)** without proceeding to Step 0b or OTP verification.
     - **Step 0b (ONLY if Step 0a returned 0 rows):** `SELECT ... FROM bulk_mark_paid_batches WHERE batch_ref = $1 AND property_id = $2 FOR UPDATE`.
       - Not found -> `404` `payment.bulkBatchNotFound`.
       - `actor_user_id != claims.UserID` -> `403` `auth.forbidden`.
       - `status == 'confirmed'` -> **ABORT & RETURN `409` (`payment.bulkBatchAlreadyConfirmed`)** (a different `Idempotency-Key` targeting an already-confirmed batch never executes again).
       - `status != 'previewed'` or `now >= expires_at` -> **ABORT & RETURN `410` (`payment.bulkPreviewExpired`)**.
   - **Level 1 (`tenants`):** Lock all distinct participating tenants in `ORDER BY id ASC FOR UPDATE` (`WHERE id = ANY($1::uuid[]) AND property_id = $2`).
   - **Level 2 (`dues`):** Lock all snapshot dues in `ORDER BY due_date ASC, id ASC FOR UPDATE` (`WHERE id = ANY($1::uuid[]) AND property_id = $2`). Verify every snapshot due exists, still belongs to `property_id`, is `pending`/`partial`, has unchanged `amount_paise`, and recomputed `payload_hash == batch.PayloadHash` (any drift -> rollback & `409` `payment.bulkStalePreview`).
   - **Level 2.5a (`payment_intent_quarantine`):** Lock **all** matching unresolved quarantine rows (`WHERE status <> 'resolved' AND due_ids && $1::uuid[] ORDER BY created_at ASC, id ASC FOR UPDATE`). Any hit -> rollback & `409` `payment.bulkGatewayIntentInFlight`.
   - **Level 2.5b (`payment_intents`):** Lock all blocking intents across both `payment_intents.due_id` and `payment_intent_dues.due_id` (`WHERE status IN ('initiating', 'created', 'dispatch_unknown', 'needs_review', 'paid') AND (...) ORDER BY id ASC FOR UPDATE`). Any hit -> rollback & `409` `payment.bulkGatewayIntentInFlight`.
   - **Level 2.6 (C5 Tx-Aware OTP Verification & Consumption + B4 UUID Mapping):**
     - **Explicit Tx Context Propagation & UUID Binding:** Because `postgres.WithinTx` passes `tx` to its callback without attaching `tx` to `ctx`, Confirm MUST derive `txCtx := postgres.ContextWithTx(ctx, tx)` and pass `batch.ID` (`UUID`, resolved from `batch_ref` in Level 0b — never textual `batch_ref`) into `VerifyStepUpOTPSpecific(txCtx, ownerPhone, req.OTP, "bulk_mark_paid", &batch.ID)`.
     - Load `LatestUnusedByPurpose(txCtx, ownerPhone, "bulk_mark_paid", &batch.ID)`.
     - Verify expiry (`401` `auth.otpExpired`) and `attempts < 5` (`401` `auth.otpLocked`).
     - Call `OTPRepo.IncrementAttempts(txCtx, otpReq.ID)` on **`r.pool` (outside batch tx)** so wrong-OTP attempts persist independently of batch transaction rollback.
     - Verify OTP hash (`401` `auth.invalidOtp` on mismatch, rolling back the batch tx while preserving the incremented attempt count).
     - Call `OTPRepo.MarkUsed(txCtx, otpReq.ID)` which inspects `TxFromContext(txCtx)` and executes on **`tx` (inside batch tx)**:
       - `UPDATE otp_requests SET used = TRUE WHERE id = $1 AND used = FALSE` (`RowsAffected() == 0` -> rollback & `401` `auth.invalidOtp`).
       - If any later step in the transaction fails (e.g., payment #50 fails), PostgreSQL rolls back `otp_requests.used = TRUE`, leaving `used = FALSE` so the legitimate owner is not locked out by a server-side failure.
       - When `TxFromContext(ctx)` is absent (e.g., ordinary login OTP), `OTPRepo.MarkUsed` continues using `r.pool` unchanged.
   - **Level 3 (C2 Financial Writes & Transactional Outbox — Inside Same Tx):**
     For each locked due in deterministic `(due_date ASC, id ASC)` order:
     1. Validate `due.Amount == snapshotItem.AmountPaise` (D2 exact cash settlement).
     2. `credit := due.ApplyPayment(amountPaise, at)` and `dueRepo.Update(ctx, due)` (and `addTenantCredit` if `credit > 0`, matching `MarkCashPaid`).
     3. Insert payment via **`PaymentRepo.WithTx(tx).Create(ctx, p)`** with `p.BatchRef = &batch.BatchRef` (preserving `PaymentRepo.Create` guarantees: `payments` INSERT with `batch_ref`, `payment_allocations` upsert `ON CONFLICT (payment_id, due_id) DO UPDATE`, and `ledger_outbox_events` enqueue with `idempotency_key = "payment_mirror:" + p.ID.String()` `ON CONFLICT (idempotency_key) DO NOTHING`).
     4. Publish `EvtCashPaymentRecorded` and `EvtDuePaidOnTime` / `EvtDuePaidLate` via `events.NewPostgresPublisher(eventRepo.WithTx(tx))` (`events` table INSERT inside tx — **never** `events.DispatchPublisher`!).
     5. Enqueue notification outbox event via `OutboxRepo.InsertOutboxEventTx(ctx, tx, &domain.OutboxEvent{...})` into `outbox_events` with `EventType = string(duePaidEvt)`, `PropertyID = due.PropertyID`, `TenantID = &due.TenantID`, `ActorRole = "owner"`, `DedupKey = ptr("bulk_due_paid:" + p.ID.String())`, and IDs-only JSON payload (`due_id`, `payment_id`, `batch_ref`) — matching Migration `161` `uq_outbox_events_dedup_key` and `notification.Resolver` (`internal/notification/resolver.go:46`).
     6. Update `bulk_mark_paid_batches` with `WHERE id = $1 AND status = 'previewed'` setting `status = 'confirmed'`, `idempotency_key`, `request_fingerprint`, `confirmed_at = at`, `settled_count`, `total_settled_paise`, `committed_response_json`.
   - **COMMIT:** Single atomic commit persists all 50 dues, payments, allocations, `ledger_outbox_events`, `events`, `outbox_events`, `otp_requests.used = TRUE`, and `bulk_mark_paid_batches`.
3. **Three-Mechanism Separation & Post-Commit Crash Recovery (C2 / C7):**
   - Distinguish the three separate persistence/delivery mechanisms explicitly:
     | Mechanism | Table / Writer | Responsibility & Recovery |
     |---|---|---|
     | **Domain Events** | `events` via `events.NewPostgresPublisher(EventRepo.WithTx(tx))` | Persisted domain audit trail inside the batch tx |
     | **Financial Journal Mirroring** | `ledger_outbox_events` via `PaymentRepo.Create` inside the batch tx | Durable financial ledger outbox; `LedgerOutboxWorker` (`ledger_outbox_worker.go` / `ledger_worker.go`) guarantees idempotent recovery if the process crashes after `COMMIT` before `fireSettle` runs |
     | **Application Notifications** | `outbox_events` via `OutboxRepo.InsertOutboxEventTx` inside the batch tx | Durable async notification outbox drained by `notification.Dispatcher` + `WhatsAppPoller` (`FOR UPDATE SKIP LOCKED`, idempotent dedup, restart recovery) |
   - **Never** publish external events, dispatch WhatsApp/push notifications, or execute network calls before `COMMIT`.
   - `fireSettle` (invoked via `postgres.AddPostCommit`) is a **fast post-commit callback**, NOT itself a durable worker. If the process crashes after PostgreSQL `COMMIT` and before `fireSettle` executes, `LedgerOutboxWorker` still recovers from `ledger_outbox_events` and posts the double-entry journal idempotently.
   - Return `200 OK` `{ "batch_ref": string, "settled_count": int, "total_settled_paise": int64, "payments": Payment[] }`.

---

## 4. C4 Complete Idempotency Lifecycle Matrix

Uniqueness scope is enforced at database level by `CONSTRAINT uq_bulk_mark_paid_idempotency UNIQUE (property_id, actor_user_id, idempotency_key)` (where `property_id` comes from authoritative property authorization and `actor_user_id` comes from authenticated server context), with `batch_ref` independently unique (`uq_bulk_mark_paid_batches_batch_ref` and `uq_bulk_mark_paid_batches_property_batch_ref`).

**Operational Retention Proposal & State/Reference Retention Rules:**
- **90-day operational retention proposal:** Expired unconfirmed previews (`status = 'expired'`) become eligible for deletion only **90 days after `expires_at`** (`expires_at <= statement_timestamp() - INTERVAL '90 days'`). This 90-day window is an **operational retention proposal**—it is **not** a verified legal or statutory financial-record retention requirement; **any applicable longer legal, regulatory, tax, or contractual retention requirement takes precedence** and must override automated purge before production rollout.
- **State & reference rules:**
  - `previewed`: **Never deleted** (stale previews transition to `expired` via `runDaily` `UPDATE` once `expires_at < statement_timestamp() - INTERVAL '1 hour'`, then wait 90 days past `expires_at`).
  - `expired`: Eligible for deletion **only** when `expires_at <= statement_timestamp() - INTERVAL '90 days'` and unreferenced by `payments`.
  - `conflicted`: **Retained indefinitely** (never deleted; immutable terminal audit record).
  - `confirmed`: **Retained indefinitely** (never deleted; immutable financial/idempotency audit record).
  - Any batch referenced by a payment: **Never deleted** (`fk_payments_bulk_batch ... ON DELETE RESTRICT`).

| # | Scenario | Locking & Lookup Path | HTTP Status & Code | State / Side Effects |
|---|---|---|---|---|
| **1** | **Same owner + property + key + same `request_fingerprint`** (retry after commit, even if OTP is `used=TRUE` and/or `expires_at` elapsed) | Level -1 advisory lock -> Step 0a finds `status = 'confirmed'` with matching `request_fingerprint` & `batch_ref` -> **short-circuits pre-OTP** | `200 OK` (exact stored `committed_response_json`) | Zero OTP check/mutation; zero financial writes; identical `payments[]` and `batch_ref` returned |
| **2** | **Same owner + property + key + different payload/fingerprint** (e.g., different `batch_ref` or different `note`) | Level -1 advisory lock -> Step 0a finds existing key with `request_fingerprint != computed` or `batch_ref != req.BatchRef` -> **short-circuits pre-OTP** | `409 Conflict` (`payment.bulkIdempotencyConflict`) | Zero OTP consumption; zero financial writes; original committed batch untouched |
| **3** | **Different owner OR different property + same `Idempotency-Key`** | Level -1 key & `uq_bulk_mark_paid_idempotency` include `(property_id, actor_user_id, idempotency_key)` -> Step 0a returns 0 rows -> Step 0b proceeds independently | Independent execution (`200 OK` if valid) | Completely isolated from other owner's or other property's idempotency namespace |
| **4** | **Different `Idempotency-Key` targeting an already-confirmed `batch_ref`** | Level -1 advisory lock -> Step 0a returns 0 rows -> Step 0b locks `batch_ref` row with `status = 'confirmed'` | `409 Conflict` (`payment.bulkBatchAlreadyConfirmed`) | Never executes again; original payment/OTP rows untouched |
| **5** | **Concurrent identical requests** (double-click / simultaneous retries) | Request A & B serialize on Level -1 `pg_advisory_xact_lock` -> A executes & commits -> B enters Step 0a, sees committed row matching fingerprint pre-OTP | Both receive `200 OK` with identical `committed_response_json` | Exactly **1** financial execution and **1** OTP consumption |
| **6** | **HTTP timeout / network drop / lost response after DB commit** (or retry routed to Replica B) | Retry hits any stateless API replica -> reads PostgreSQL primary -> Step 0a returns persisted `committed_response_json` pre-OTP | `200 OK` (original committed result) | Zero duplicate payments; zero OTP replay error |
| **7** | **Transaction rollback** (e.g., DB error on payment 50, stale due drift, or Cashfree race) | PostgreSQL rolls back entire single transaction; `idempotency_key` is NOT persisted on `bulk_mark_paid_batches` | `409` / `500` depending on failure | Zero `payments`/`dues`/`events`/`outbox_events` writes; **`otp_requests.used` remains `FALSE`**; key can be safely retried |
| **8** | **Expired unconfirmed batch** (`status = 'previewed'` and `now >= expires_at`) | Step 0a returns 0 rows -> Step 0b sees `now >= expires_at` | `410 Gone` (`payment.bulkPreviewExpired`) | Zero OTP consumption; zero financial writes; caller must re-preview |
| **9** | **Expired-window but already-committed batch** (`status = 'confirmed'` and `now >= expires_at`) | Record preserved permanently (never deleted/expired by cleanup; `ON DELETE RESTRICT` FK from `payments`); same-key retry hits Step 0a | `200 OK` (historical `committed_response_json`) | Historical audit trail & `payments.batch_ref` FK preserved indefinitely |

---

## 5. API Contract & `apierr.Code` Registry (`CONTRACT.md` Alignment)

All three routes live on `ownerAuth` (`internal/api/router_owner.go`):

| Method | Path | Headers & Request Body | Response (`200 OK`) |
|---|---|---|---|
| `POST` | `/api/owner/dues/bulk-mark-paid/preview` | `{ "due_ids": string[] }` (1..50 valid, unique UUID strings after canonicalization; pre-DB validation) | `{ "batch_ref": string, "expires_at": RFC3339, "eligible_count": int, "total_amount_paise": int64, "total_amount_rupees": float64, "eligible_dues": EligibleDueItem[], "skipped_dues": SkippedDueItem[] }` |
| `POST` | `/api/owner/dues/bulk-mark-paid/step-up` | `{ "batch_ref": string }` | `{ "batch_ref": string, "channel": string, "destination": string, "expires_at": RFC3339 }` |
| `POST` | `/api/owner/dues/bulk-mark-paid/confirm` | Header: `Idempotency-Key: <non-empty string>`<br>Body: `{ "batch_ref": string, "otp": string, "note"?: string }` | `{ "batch_ref": string, "settled_count": int, "total_settled_paise": int64, "payments": Payment[] }` |

### Complete `apierr.Code` Registry
Every new code below matches `internal/apierr/codes_test.go:19` (`^[a-z]+\.[a-zA-Z0-9_]+$` — lowercase `[a-z]+` domain prefix `payment` with zero underscores before `.`) and MUST be registered 1:1 in both `internal/apierr/codes.go` (`AllCodes`) and `internal/apierr/error-codes.json`:

| HTTP | `apierr.Code` Constant | String Value | `error` Field | Trigger Condition |
|---|---|---|---|---|
| `400` | `CodePaymentBulkInvalidRequest` | `payment.bulkInvalidRequest` | human-readable message | Missing/blank/overlong `Idempotency-Key`, malformed Step-Up/Confirm JSON, missing `batch_ref` or `otp` |
| `422` | `CodePaymentBulkInvalidDueCount` | `payment.bulkInvalidDueCount` | `"due_ids must contain between 1 and 50 dues"` | Empty `due_ids` (`len == 0`) or `len > 50` (pre-DB) |
| `422` | `CodePaymentBulkInvalidDueID` | `payment.bulkInvalidDueID` | `"due_ids contains a malformed UUID"` | Any element in `due_ids` fails `uuid.Parse` (pre-DB; B3 dedicated 422 code) |
| `422` | `CodePaymentBulkDuplicateDue` | `payment.bulkDuplicateDue` | `"due_ids contains duplicate due IDs"` | Exact duplicate or case-variant duplicate in `due_ids` after canonicalization (pre-DB) |
| `404` | `CodePaymentBulkInvalidDueSelection` | `payment.bulkInvalidDueSelection` | `"invalid_due_selection"` (with `"message": "One or more selected dues are unavailable."`) | Any `due_id` in Preview is missing or belongs to another property (atomic whole-batch rejection; zero existence leak) |
| `404` | `CodePaymentBulkBatchNotFound` | `payment.bulkBatchNotFound` | `"batch not found"` | Unknown `batch_ref` or property mismatch on Step-Up / Confirm |
| `409` | `CodePaymentBulkStalePreview` | `payment.bulkStalePreview` | `"batch preview is stale; please re-preview"` | Any snapshot due status or `amount_paise` drifted since Preview |
| `409` | `CodePaymentBulkGatewayIntentInFlight` | `payment.bulkGatewayIntentInFlight` | `"one or more dues have an active or quarantined gateway payment"` | Active/uncertain `payment_intents` (direct or `payment_intent_dues`) or unresolved `payment_intent_quarantine` row |
| `409` | `CodePaymentBulkIdempotencyConflict` | `payment.bulkIdempotencyConflict` | `"idempotency key already used with different request payload"` | Same `(property_id, actor_user_id, idempotency_key)` reused with different `request_fingerprint` or `batch_ref` |
| `409` | `CodePaymentBulkBatchAlreadyConfirmed` | `payment.bulkBatchAlreadyConfirmed` | `"batch has already been confirmed"` | Different `Idempotency-Key` targeting an already-confirmed `batch_ref` |
| `410` | `CodePaymentBulkPreviewExpired` | `payment.bulkPreviewExpired` | `"batch preview has expired; please re-preview"` | `now >= expires_at` on unconfirmed (`status = 'previewed'`) batch |
| `403` | *(existing)* `CodeAuthForbidden` | `auth.forbidden` | `"forbidden"` | Non-owner role or `batch.actor_user_id != claims.UserID` |
| `401` | *(existing)* `CodeAuthInvalidOtp` / `OtpExpired` / `OtpLocked` | `auth.invalidOtp` / `auth.otpExpired` / `auth.otpLocked` | existing messages | Wrong, expired, used, or locked step-up OTP |
| `429` | *(existing)* `CodeAuthRateLimited` | `auth.rateLimited` | existing message | Step-Up OTP cooldown or window quota exceeded |
| `422` | *(existing)* `CodeAuthNoDeliveryChannel` | `auth.noDeliveryChannel` | existing message | Neither SMS nor Email channel configured for owner |

---

## 6. Data Model & Migration Summary (Migrations `196`–`198`)

Full DDL, constraints, grants, immutability trigger, PG18 `NULLIF` RLS policies, and online safety checks live in `.10x/decisions/dba/bulk-mark-paid.md`. Summary:
1. **`migrations/196_bulk_mark_paid_batches.sql`** (begins with `SET LOCAL lock_timeout = '5s';` per `internal/postgres/migration_gate07_test.go:264-276`):
   - Creates `public.bulk_mark_paid_batches` with `uq_bulk_mark_paid_batches_batch_ref UNIQUE (batch_ref)`, `uq_bulk_mark_paid_batches_property_batch_ref UNIQUE (property_id, batch_ref)`, `uq_bulk_mark_paid_idempotency UNIQUE (property_id, actor_user_id, idempotency_key)`, `request_fingerprint TEXT`, `committed_response_json JSONB`, and symmetric `chk_bulk_mark_paid_confirmed_fields` (all 6 confirmation fields—`idempotency_key`, `request_fingerprint`, `settled_count`, `total_settled_paise`, `committed_response_json`, `confirmed_at`—MUST be `NOT NULL` for `confirmed` and `NULL` for `previewed`, `expired`, and `conflicted`).
   - `REVOKE ALL ... FROM PUBLIC, pgapp_app, pgapp_worker, pgapp_platform_ops, pgapp_maint` followed by least-privilege `GRANT`s (`pgapp_app`: `SELECT, INSERT, UPDATE`; `pgapp_maint`: `SELECT, UPDATE, DELETE` with `UPDATE` limited to `previewed -> expired` and `DELETE` strictly `status = 'expired' AND expires_at <= statement_timestamp() - INTERVAL '90 days'` via `bulk_mark_paid_batches_maint_delete`; zero grants to `pgapp_worker` or `pgapp_platform_ops`) + `FORCE ROW LEVEL SECURITY`:
     - `bulk_mark_paid_batches_app_update` scopes strictly by `property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid` (WITHOUT `AND status = 'previewed'` in RLS `USING`, so `SELECT ... FOR UPDATE` still sees `confirmed`/`expired` rows for C4 Steps 0a/0b).
     - **Intentional global maintenance scope on `pgapp_maint`:** `bulk_mark_paid_batches_maint_{select,update,delete}` deliberately allow `NULLIF(current_setting('app.current_property_id', true), '') IS NULL` so global `runDaily` maintenance cleanup can operate across properties; this unrestricted-property clause is strictly restricted to the verified `pgapp_maint` role (`rolsuper = false`, `rolbypassrls = false`), whereas `pgapp_app` policies fail closed (0 rows) whenever `app.current_property_id` is unset.
     - **Effective DELETE RLS & `runDaily` role verification:** Phase 4/5 MUST inspect `pg_policies`, `pg_roles`, and `pg_auth_members` (including `PUBLIC` and inherited roles such as `pgapp_app`, noting `migrations/144_role_inheritance_and_audit_access_fix.sql` applied `WITH INHERIT FALSE, SET TRUE` to `pgapp_maint`) to assert `bulk_mark_paid_batches_maint_delete` is the sole applicable `DELETE`/`ALL` policy for `pgapp_maint` (zero permissive OR bypass), `relrowsecurity = true` and `relforcerowsecurity = true`, and that `runDaily` (`internal/app/bootstrap.go:982-1032`, `AcquireJobLockFenced` at `983`) runs cleanup through `postgres.WithinMaintTx` as `pgapp_maint` (`rolsuper = false`, `rolbypassrls = false`, `tableowner <> 'pgapp_maint'`), backed by live PG17 execution proof.
     - Full state-transition, expiry, confirmation-field & deletion integrity (B1) lives in `BEFORE INSERT OR UPDATE OR DELETE` trigger `trg_bulk_mark_paid_batches_lifecycle` (`enforce_bulk_mark_paid_batches_lifecycle()`): `INSERT` must be `previewed` with all 6 confirmation fields `NULL`; `UPDATE` allows `previewed -> confirmed|expired|conflicted` with immutable snapshot columns, rejects `previewed -> confirmed` when `clock_timestamp() >= OLD.expires_at` (`RAISE EXCEPTION 'bulk_mark_paid preview expired' USING ERRCODE = 'check_violation', CONSTRAINT = 'chk_bulk_mark_paid_preview_not_expired'`) as a final DB integrity barrier, enforces all 6 confirmation fields `NOT NULL` for `confirmed` and `NULL` for `expired`/`conflicted`, and blocks all updates on terminal statuses; `DELETE` independently rejects `OLD.status <> 'expired' OR OLD.expires_at > statement_timestamp() - INTERVAL '90 days'` (`check_violation`) even if RLS is bypassed (`previewed`, `conflicted`, `confirmed`, and premature `expired` rows protected).
     - **Go `pgconn.PgError` -> HTTP `410` translation (lock-wait expiry race):** Because Confirm can enter while valid, wait on a DB row lock, and expire before `UPDATE`, `BulkMarkPaidRepo.MarkConfirmed` MUST translate ONLY this specific trigger error into `ErrPreviewExpired` (mapped to HTTP `410` `payment.bulkPreviewExpired`, never HTTP `500`), leaving all unrelated `23514` violations as internal integrity errors:
       ```go
       var pgErr *pgconn.PgError
       if errors.As(err, &pgErr) &&
           pgErr.Code == "23514" &&
           (pgErr.ConstraintName == "chk_bulk_mark_paid_preview_not_expired" ||
               (pgErr.ConstraintName == "" &&
                   pgErr.Message == "bulk_mark_paid preview expired")) {
           return ErrPreviewExpired
       }
       ```
   - Adds nullable `payments.batch_ref TEXT`, unconditional `CONSTRAINT chk_payment_batch_requires_property CHECK (batch_ref IS NULL OR property_id IS NOT NULL) NOT VALID` (B2: closes NULL-property composite FK loophole), and composite `CONSTRAINT fk_payments_bulk_batch FOREIGN KEY (property_id, batch_ref) REFERENCES public.bulk_mark_paid_batches (property_id, batch_ref) ON DELETE RESTRICT NOT VALID`.
2. **`migrations/197_payments_batch_ref_index.sql`** (`-- migrate:no-transaction`, single statement, executed over unpooled `DIRECT_URL` per `internal/postgres/db.go:467`):
   - `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_payments_property_batch_ref ON public.payments (property_id, batch_ref) WHERE batch_ref IS NOT NULL;`
   - **C6 manual recovery required on failure:** inspect `pg_index.indisvalid`, drop invalid index via `DROP INDEX CONCURRENTLY`, retry creation over `DIRECT_URL`, verify `indisvalid = true` (see `.10x/decisions/dba/bulk-mark-paid.md`).
3. **`migrations/198_validate_payments_bulk_batch_fk.sql`** (separate transaction after `196` commits, so both `VALIDATE CONSTRAINT` calls run under `SHARE UPDATE EXCLUSIVE` instead of inheriting `196`'s `ACCESS EXCLUSIVE` lock):
   - `SET LOCAL lock_timeout = '5s'; ALTER TABLE public.payments VALIDATE CONSTRAINT chk_payment_batch_requires_property; ALTER TABLE public.payments VALIDATE CONSTRAINT fk_payments_bulk_batch;`

---

## 7. Mandatory Phase 4 Verification Matrix (Aligned with 32-Item EM Matrix: 25 Core/Hardening Rows + 5 New B1/API-Race Items + Migration Validation)

Every item below MUST pass against live PostgreSQL 17 (`REQUIRE_DB=1`) and Go unit/integration tests before Phase 5 completion (rows `1`–`25` map to EM items `#1`–`#27` where EM `#18`–`#19` are also tracked in `.10x/decisions/engineering-manager/bulk-mark-paid.md`; rows `26`–`30` align 1:1 with EM items `#28`–`#32`):

| # | Verification Scenario | Precondition / Setup | Execution | Expected Outcome & Invariant Asserted |
|---|---|---|---|---|
| **1** | **50 dues -> Success** | 50 eligible open dues across multiple tenants in Property A | Preview -> Step-Up -> Confirm (single tx) | `200 OK`, `settled_count = 50`, 50 `payments` with `batch_ref`, 50 `payment_allocations`, 50 `ledger_outbox_events`, 50 `outbox_events`, `100` `events` (`EvtCashPaymentRecorded` + `EvtDuePaid*`), `otp_requests.used = TRUE`, `bulk_mark_paid_batches.status = 'confirmed'` |
| **2** | **51 dues -> Rejected** | 51 valid open due IDs in Property A | `POST /preview` | `422` (`payment.bulkInvalidDueCount`), zero DB queries/batch rows, zero OTP quota consumed |
| **3** | **Duplicate due IDs -> Rejected** | Test variants: (a) 2 identical UUIDs, (b) 2 case-variant UUIDs, (c) 50 IDs containing 1 duplicate, (d) malformed UUID, (e) empty `[]` | `POST /preview` | `422` (`payment.bulkDuplicateDue` / `payment.bulkInvalidDueCount`), zero DB queries/batch rows, zero OTP quota consumed; never silently deduplicated |
| **4** | **Cross-property due -> Rejected** | 1 valid due in Property A + 1 due in Property B (or non-existent UUID) | `POST /preview` | Entire request rejected with `404` `{"error":"invalid_due_selection","message":"One or more selected dues are unavailable.","code":"payment.bulkInvalidDueSelection"}`; zero foreign due existence leaked; zero batch/OTP rows created |
| **5** | **Active Cashfree intent -> Entire batch rejected** | Test variants across `initiating`, `created`, `dispatch_unknown`, `needs_review`, `paid` on both `payment_intents.due_id` and `payment_intent_dues.due_id` | Preview & Confirm (race after Preview) | Preview puts blocked due in `skipped_dues` (`gateway_intent_in_flight`); if intent created between Preview & Confirm, Confirm rejects entire batch with `409` (`payment.bulkGatewayIntentInFlight`), zero partial settlements |
| **6** | **Quarantine record -> Entire batch rejected** | Unresolved `payment_intent_quarantine` (`status IN ('pending','termination_requested','needs_review')`) with `due_ids && batch.due_ids` | Preview & Confirm | Preview skips (`gateway_intent_in_flight`); Confirm rejects entire batch with `409` (`payment.bulkGatewayIntentInFlight`), zero partial settlements |
| **7** | **Concurrent cash batches -> No duplicate recognition** | 2 concurrent Confirm requests on overlapping dues (same key vs different batch/key) | Goroutines A & B race | Serialized via Level -1 / Level 1–2 locks; at most 1 cash settlement per due; loser gets `200` pre-OTP replay (same key) or `409` (`payment.bulkStalePreview` / `payment.bulkBatchAlreadyConfirmed`); zero duplicate payments |
| **8** | **Concurrent Cashfree creation -> Serialized safely** | Goroutine A runs `ClaimInitiatingIntent`; Goroutine B runs Bulk Confirm on overlapping due | Live PG17 race with barrier | Zero deadlocks; at most 1 operation wins due-state transition; loser fails cleanly (`409` / `ErrPaymentIntentQuarantinePending` or `ErrDueNotOpen`) |
| **9** | **Webhook during confirmation -> No double settlement** | Goroutine A runs `OrderSettlementService.SettleGatewayOrder`; Goroutine B runs Bulk Confirm on overlapping due + receipt/quarantine resolution | Live PG17 deadlock & ownership race | Zero deadlocks (`40P01` count = 0); due settled at most once; loser either routes capture to unapplied receipt (`OutcomeSettled` unapplied) or Bulk Confirm rejects `409` |
| **10** | **OTP replay -> Rejected** | Confirm batch A cleanly (`used = TRUE`), then submit fresh batch B (or new key on batch A) with same OTP; also test `login` / `payout_approval` OTP on Confirm | `POST /confirm` | `401` (`auth.invalidOtp`) or `409` (`payment.bulkBatchAlreadyConfirmed`); wrong-attempt counter incremented outside tx; zero financial writes |
| **11** | **OTP consumption followed by rollback -> OTP remains unused** | Valid OTP verified & `OTPRepo.MarkUsed` executed inside batch tx, followed by injected DB failure on payment #50 | `POST /confirm` -> rollback | `otp_requests.used` remains `FALSE` (legitimate retry with same OTP succeeds), while wrong-OTP test verifies `attempts` increments persist independently on `r.pool` |
| **12** | **Failure on payment 50 -> No partial financial writes** | 50-due batch with failure injected on item #50 inside tx | `POST /confirm` | All 50 `dues` remain `pending`/`partial`, 0 `payments`, 0 `payment_allocations`, 0 `ledger_outbox_events`, 0 `events`, 0 `outbox_events`, `bulk_mark_paid_batches.status = 'previewed'` |
| **13** | **Lost response after commit -> Original result returned** | Confirm commits cleanly; caller drops response and retries with same `(property_id, actor_user_id, idempotency_key)` and same `request_fingerprint` (even after `expires_at` and with used OTP); also test mismatched payload with same key | Retry `POST /confirm` | Same fingerprint returns `200 OK` with exact `committed_response_json` pre-OTP; different fingerprint/batch returns `409` (`payment.bulkIdempotencyConflict`) |
| **14** | **Replica B receives retry -> Same durable result** | Execute Preview on Handler Instance A, Step-Up on Instance B, Confirm on Instance A, retry Confirm on Instance B (separate Go service instances, shared PG17 primary, zero shared memory) | Cross-instance HTTP calls | Step-Up, Confirm, and Retry succeed identically across instances; zero process-local state |
| **15** | **RLS isolation -> No cross-property access** | Owner/connection scoped to Property B queries/mutates Property A's `bulk_mark_paid_batches` & `payments` as `pgapp_app`; verify `pgapp_worker` & `pgapp_platform_ops` denied | Live PG17 `TestLiveSQL_RLSCoverage` + `TestLiveSQL_RLSDeepVerifyPG17` | Zero rows visible/mutable across properties; `pgapp_app` `DELETE` denied; `pgapp_maint` `DELETE` on `status='confirmed'` denied; `pgapp_worker` receives permission denied |
| **16** | **Financial ledger conservation (separated)** | Settle multi-due bulk cash batch, inspect tx-time allocations & outbox, then drain `LedgerOutboxWorker` & `notification.Dispatcher` | `TestE2EMoneyLifecycle_DoubleEntryConservation` + `make golden` | Two separate assertions: (a) at tx commit: `SUM(payment_allocations.amount_paise) == SUM(payments.amount)` and every `ledger_outbox_events` payload matches its payment & allocation; (b) after durable ledger worker completion: `SUM(journal_lines.debit) == SUM(journal_lines.credit)` with zero duplicate entries |
| **17** | **Live PG17 deadlock stress matrix** | Concurrent overlapping bulk batches + `ClaimInitiatingIntent` (with C8 fix at both `intent_repo.go:330` & `:488`) + `SettleGatewayOrder` + receipt/quarantine resolution | Multi-goroutine PG17 stress test (`REQUIRE_DB=1`) | Zero PostgreSQL `40P01` deadlock errors and zero payment ownership violations |
| **18** | **B1: Direct INSERT with `confirmed` / non-`previewed` status** | Attempt `INSERT INTO bulk_mark_paid_batches` with `status = 'confirmed'` (or `'expired'`/`'conflicted'` or non-NULL confirmation fields) as `pgapp_app` | Live PG17 trigger test | Rejected (`check_violation`) by `trg_bulk_mark_paid_batches_lifecycle` |
| **19** | **B1: Expired/conflicted reactivation & active/conflicted DELETE** | Attempt `UPDATE` on `confirmed`, `expired`, or `conflicted` batch back to `previewed`/`confirmed`; attempt `DELETE` on `previewed`, `confirmed`, or `conflicted` batch as `pgapp_maint` | Live PG17 trigger & RLS test | All rejected; `pgapp_maint` `DELETE` succeeds ONLY on unreferenced `status = 'expired'` rows |
| **20** | **B2: Payment with `batch_ref` and `NULL property_id`** | Attempt `INSERT`/`UPDATE` on `payments` with `batch_ref IS NOT NULL` and `property_id IS NULL`; test `batch_ref=NULL, property_id=NULL` (allowed), both populated (allowed), and `VALIDATE CONSTRAINT` failing on invalid historical row | Live PG17 constraint test | Rejected by `chk_payment_batch_requires_property`; concurrent valid payment inserts allowed during `198` validation |
| **21** | **B3: Malformed UUID in `due_ids`** | Submit non-UUID string in `POST /preview` `due_ids` | Handler test | HTTP `422` with registered `payment.bulkInvalidDueID` (never `400`), zero DB/OTP |
| **22** | **B4: OTP `batch_ref` -> `batch.id` UUID mapping** | Issue Step-Up via textual `batch_ref`, inspect `otp_requests.batch_id == batch.id` (`UUID`), verify Confirm rejects OTP bound to any other `batch.id` | Live PG17 + auth service test | Only exact `batch.id` (`UUID`) passes verification; textual `batch_ref` never written to `batch_id` |
| **23** | **C6: Failed concurrent index recovery** | Simulate invalid `idx_payments_property_batch_ref` (`indisvalid = false`), run recovery runbook (`pg_index.indisvalid` check -> `DROP INDEX CONCURRENTLY` -> recreate over `DIRECT_URL` -> verify `indisvalid = true`) | Live PG17 migration recovery test | Invalid index detected, dropped online, rebuilt cleanly, verified `indisvalid = true` |
| **24** | **C7: Process crash after COMMIT before `fireSettle`** | Commit bulk batch with `fireSettle` disabled/aborted before execution; start `LedgerOutboxWorker` | Live PG17 crash-recovery test | Durable `ledger_outbox_events` recovered and double-entry journal posted idempotently (`SUM(debit) == SUM(credit)`) |
| **25** | **C8: Multiple unresolved quarantine records** | Seed 2+ unresolved `payment_intent_quarantine` rows with identical `created_at` timestamps overlapping batch dues; run both `ClaimInitiatingIntent` (initial `:330` & post-supersession `:488`) and Bulk Confirm | Live PG17 concurrency test | All matching unresolved quarantine rows locked deterministically in `(created_at ASC, id ASC)` order (no `LIMIT 1`), zero deadlocks |
| **26 (EM #28)** | **B1: Expired preview cannot transition to confirmed through direct SQL** | Seed `previewed` batch with `expires_at <= clock_timestamp()` | Direct `UPDATE bulk_mark_paid_batches SET status = 'confirmed', ... WHERE status = 'previewed'` with valid confirmation fields (plus application Confirm comparison) | Rejected by `trg_bulk_mark_paid_batches_lifecycle` with `ERRCODE = 'check_violation'` (`23514`) and message `'bulk_mark_paid preview expired'`, while application Confirm continues returning HTTP `410` (`payment.bulkPreviewExpired`) |
| **27 (EM #29)** | **B1: Expired batch cannot be deleted before its retention deadline** | Seed `expired` rows with `expires_at > statement_timestamp() - INTERVAL '90 days'` vs `<= statement_timestamp() - INTERVAL '90 days'`; inspect `pg_policies`, `pg_roles`, `pg_auth_members`, `pg_class` | Execute `DELETE` as `pgapp_maint` (`WithinMaintTx` / `runDaily`) and as table owner/superuser; verify effective DELETE policy composition | Premature `expired` row deletes 0 rows under RLS (`bulk_mark_paid_batches_maint_delete`) and is independently rejected (`23514`) by `trg_bulk_mark_paid_batches_lifecycle` even if RLS is bypassed; effective DELETE policy composition across `pgapp_maint`, `PUBLIC`, and inherited roles has zero permissive OR bypass, `FORCE ROW LEVEL SECURITY` enabled, `pgapp_maint` `NOSUPERUSER`/`NOBYPASSRLS`/non-owner; `DELETE` succeeds ONLY when `status = 'expired' AND expires_at <= statement_timestamp() - INTERVAL '90 days'` and unreferenced by `payments` |
| **28 (EM #30)** | **B1: Confirmed and conflicted records cannot be deleted by maintenance** | Seed `confirmed` and `conflicted` batches (including `expires_at` > 90 days ago, plus payment-referenced `confirmed` batch) | Execute `DELETE` via `pgapp_maint` (`WithinMaintTx` / `runDaily`) and direct SQL | Blocked by effective RLS (`bulk_mark_paid_batches_maint_delete`), rejected (`23514`) by `trg_bulk_mark_paid_batches_lifecycle`, and blocked by `fk_payments_bulk_batch` (`ON DELETE RESTRICT`) when referenced by `payments` |
| **29 (EM #31)** | **B1: State-specific confirmation fields cannot become inconsistent** | Seed rows attempting non-NULL confirmation fields on `previewed`/`expired`/`conflicted`, or NULL confirmation field on `confirmed` | Direct SQL `INSERT` / `UPDATE` against `bulk_mark_paid_batches` | Rejected (`23514` `check_violation`) by both `trg_bulk_mark_paid_batches_lifecycle` and `chk_bulk_mark_paid_confirmed_fields` |
| **30 (EM #32)** | **B1: Lock-wait expiry race through Confirm API -> HTTP 410 (`PgError` translation)** | Seed valid `previewed` batch with short remaining TTL; concurrent tx holds row lock on a target due/tenant so Confirm passes pre-tx checks, blocks waiting for lock, and preview expires before `MarkConfirmed` `UPDATE` executes; plus unit cases for `PgError` translation | Execute actual `POST /api/owner/dues/bulk-mark-paid/confirm` API + unit tests for `chk_bulk_mark_paid_preview_not_expired`, empty-`ConstraintName` exact-message fallback, and unrelated `23514` | Trigger raises `23514` (`CONSTRAINT = 'chk_bulk_mark_paid_preview_not_expired'`); Confirm API returns HTTP **`410`** (`payment.bulkPreviewExpired`, NOT `500`), zero financial writes (`payments`, `dues`, `events`, `outbox_events`), and `otp_requests.used = FALSE`; unrelated named `23514` stays internal error (`500`) |

### Migration Validation Requirement (Invalid Existing Data Cannot Silently Pass)
- **Existing invalid `payments` rows (`Migration 198`):** Before running `198_validate_payments_bulk_batch_fk.sql`, seed invalid `payments` rows (`batch_ref IS NOT NULL AND property_id IS NULL`, and orphan `(property_id, batch_ref)`) and assert `VALIDATE CONSTRAINT chk_payment_batch_requires_property` fails with `check_violation` (`23514`) and `VALIDATE CONSTRAINT fk_payments_bulk_batch` fails with `foreign_key_violation` (`23503`).
- **Existing invalid `bulk_mark_paid_batches` rows (`chk_bulk_mark_paid_confirmed_fields`):** Because `196` uses `CREATE TABLE IF NOT EXISTS`, Phase 4/5 live PG17 validation MUST prove in an isolated test schema/copy that pre-existing inconsistent rows (`confirmed` with NULL confirmation field; `previewed`/`expired`/`conflicted` with non-NULL confirmation field) fail `ALTER TABLE ... ADD CONSTRAINT chk_bulk_mark_paid_confirmed_fields ... NOT VALID` + `ALTER TABLE ... VALIDATE CONSTRAINT chk_bulk_mark_paid_confirmed_fields` with `SQLSTATE 23514`, and verify fresh `196` execution leaves `pg_constraint.convalidated = true`.

---

## 8. Coordinated `pg-react` Follow-Up (Out of Scope Here)

Documented for future `pg-react` work (not modified in `pg-go`):
- Update bulk mark-paid flow to Preview (`due_ids: string[]`, max 50) -> Step-Up (`/step-up`) -> Confirm (`/confirm` + `Idempotency-Key` + `batch_ref` + `otp` + optional `note`).
- Handle `422` (`payment.bulkInvalidDueCount`, `payment.bulkInvalidDueID`, `payment.bulkDuplicateDue`), `404` (`payment.bulkInvalidDueSelection`), `409` (`payment.bulkStalePreview`, `payment.bulkGatewayIntentInFlight`, `payment.bulkIdempotencyConflict`, `payment.bulkBatchAlreadyConfirmed`), and `410` (`payment.bulkPreviewExpired`) cleanly without double-submitting.
- Display server-returned `total_settled_paise` on Confirm success.
