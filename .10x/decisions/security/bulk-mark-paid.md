# Bulk Mark-Paid — Security Engineer Threat Model & Controls

**Date:** 2026-12-29
**Feature:** `bulk-mark-paid`
**Status:** Proposed (Phase 2 amended to resolve C1–C5, B1–B4, and C6–C8 security findings; awaiting review before Phase 4 authorization)
**Canonical ADR:** `docs/adr/038-bulk-mark-paid-atomic-batch.md`
**Canonical Spec:** `.10x/specs/2026-12-29-bulk-mark-paid-design.md`

---

## 1. Assets, Principals & Trust Boundaries

- **Assets protected:** Outstanding due balances, cash payment ledger integrity, double-entry conservation, owner step-up OTP quota/integrity, idempotency replay integrity, cross-property tenant/financial isolation.
- **Authorized principal:** Property owner only (`ownerAuth` group in `internal/api/router_owner.go:36-37`, `RequireAuthoritativeAuth` + owner role). `actor_user_id` (`claims.UserID`) and `property_id` (`propertyIDFromClaims`) are derived exclusively from verified server JWT/DB context — never from request JSON.
- **Untrusted inputs:** `due_ids` (`[]string` on Preview), `batch_ref`, `otp`, `note`, and `Idempotency-Key` header.

---

## 2. Threat Model & Mandatory Security Controls (T1–T12)

| Threat | Severity | Attack Vector | Required Control & Code/DB Anchor |
|---|---|---|---|
| **T1. Privilege escalation (Manager/Tenant)** | CRITICAL | Delegated manager or tenant invokes `/owner/dues/bulk-mark-paid/*` directly | Routes remain strictly on `ownerAuth`; Step-Up and Confirm verify `batch.ActorUserID == claims.UserID` (`403 auth.forbidden`). Managers cannot preview, request OTP, or confirm. |
| **T2. Cross-property IDOR & existence oracle** | CRITICAL | Owner A submits Owner B's `due_ids` (alone or mixed with Owner A's dues) to probe existence, amounts, or statuses | Preview validates every canonicalized UUID belongs to `property_id`. If **any** due is missing or belongs to another property, **reject the entire Preview with HTTP `404`**: `{"error": "invalid_due_selection", "message": "One or more selected dues are unavailable.", "code": "payment.bulkInvalidDueSelection"}` (zero skipped-due leak, zero batch row, zero OTP). Step-Up & Confirm filter `WHERE batch_ref = $1 AND property_id = $2` (`404 payment.bulkBatchNotFound`), reinforced by `FORCE ROW LEVEL SECURITY` on `bulk_mark_paid_batches`. |
| **T3. Payload tampering between Preview & Confirm** | HIGH | Attacker alters `due_ids`, amounts, or totals after Preview/OTP | Confirm accepts only `batch_ref`, `otp`, and optional `note` — never client `due_ids` or `confirmed_total_paise`. Confirm loads immutable server `snapshot_items`, recomputes canonical SHA-256 `payload_hash`, and verifies live `dues` under `FOR UPDATE` (`409 payment.bulkStalePreview` on any drift). |
| **T4. OTP purpose confusion / cross-batch replay (B4)** | CRITICAL | Attacker reuses a `login` or `payout_approval` OTP, uses Batch A's OTP on Batch B, or misbinds textual `batch_ref` into UUID `batch_id` | Step-Up & Confirm resolve textual `batch_ref` (`TEXT`) -> `bulk_mark_paid_batches.id` (`UUID PK`), then pin `purpose = "bulk_mark_paid"` (`auth.PurposeBulkMarkPaid`) and `batch_id = &batch.ID` (`UUID`) inside `RequestStepUpOTPWithChannel` / `VerifyStepUpOTPSpecific` (`internal/auth/service.go:384-421`). Never store textual `batch_ref` in `otp_requests.batch_id`; client cannot supply `purpose` or `batch_id`. |
| **T5. OTP brute-force via forced tx rollback (C5)** | HIGH | Attacker guesses OTPs while forcing Confirm tx failure (e.g., stale due or simulated error) so `otp_requests.attempts` rolls back | `OTPRepo.IncrementAttempts` (`internal/postgres/otp_repo.go:200`) MUST execute on `r.pool` outside the batch tx so failed attempts persist unconditionally (`attempts >= 5` -> `401 auth.otpLocked`). Conversely, `OTPRepo.MarkUsed` MUST inspect `TxFromContext(ctx)` and execute inside the batch tx so any tx rollback reverts `used = FALSE` while keeping `attempts` incremented. |
| **T6. Pre-OTP idempotency replay vs OTP tampering (C4)** | HIGH | (a) Client retries a committed Confirm after timeout/lost response with an already-consumed OTP; or (b) Attacker reuses an `Idempotency-Key` with a different `batch_ref` or `note`; or (c) Attacker targets an already-confirmed `batch_ref` with a new `Idempotency-Key` | Confirm MUST execute idempotency lookup **before** `VerifyStepUpOTPSpecific`: Auth -> Property -> Level -1 advisory lock -> Level 0a lookup by `(property_id, actor_user_id, idempotency_key)`. **Canonical `request_fingerprint`** = SHA-256 over `{"actor_user_id": "<uuid>", "batch_ref": "<ref>", "note": "<trimmed_note>", "property_id": "<uuid>"}` (**excluding** raw `otp` and `Idempotency-Key`). See §3 for full lifecycle proof. |
| **T7. Duplicate / malformed UUID bypass & DoS (B3)** | MEDIUM | Client sends >50 IDs, 50 IDs with duplicates, case-variant duplicates (`A...` vs `a...`), or malformed UUIDs | `BulkMarkPaidPreviewRequest.DueIDs` MUST be `[]string` (not `[]uuid.UUID`). Parse & canonicalize to lowercase `u.String()` and detect duplicates **before** any DB query or lock. Reject empty/`> 50` with `422 payment.bulkInvalidDueCount`, malformed UUID with dedicated `422 payment.bulkInvalidDueID`, and exact/case-variant duplicate with `422 payment.bulkDuplicateDue` (all registered in `codes.go` + `error-codes.json`), creating zero batches and consuming zero OTP quota. |
| **T8. Double payment recognition (Cash + Cashfree / Quarantine)** | CRITICAL | Owner confirms cash payment while tenant's Cashfree checkout or quarantined order is active | Shared monotonic lock order (`tenants -> dues -> payment_intent_quarantine -> payment_intents`) serializes Bulk Confirm with `ClaimInitiatingIntent` and `SettleGatewayOrder`. Confirm rejects (`409 payment.bulkGatewayIntentInFlight`) if ANY batch due has `payment_intents.status IN ('initiating', 'created', 'dispatch_unknown', 'needs_review', 'paid')` (via `due_id` OR `payment_intent_dues.due_id`) OR overlaps any unresolved `payment_intent_quarantine` row (`status <> 'resolved' AND due_ids && $1::uuid[]`). |
| **T9. Cross-actor / cross-property idempotency collision** | MEDIUM | Same `Idempotency-Key` string (e.g., UUID or client counter) used by two different owners or on two properties | `uq_bulk_mark_paid_idempotency` scopes uniqueness to `(property_id, actor_user_id, idempotency_key)` where both `property_id` and `actor_user_id` come from verified auth context. Level -1 advisory lock hashes the full tuple `bulk_mark_paid:<property_id>:<actor_user_id>:<idempotency_key>`. |
| **T10. OTP quota exhaustion / SMS bombing** | MEDIUM | Repeated Preview or Step-Up calls drain SMS/email quota | Preview sends zero OTPs. Step-Up calls `RequestStepUpOTPWithChannel` which enforces per-phone/purpose cooldown and rolling window quotas under `pg_advisory_xact_lock` (`429 auth.rateLimited`). |
| **T11. DB role over-privilege, state-transition bypass & RLS bypass (B1, B2)** | CRITICAL | Unrelated background worker role (`pgapp_worker`, `pgapp_platform_ops`) reads/mutates `bulk_mark_paid_batches`; `pgapp_app` directly inserts `status = 'confirmed'`; expired/conflicted batch is reactivated or deleted; or a payment with `batch_ref IS NOT NULL` and `property_id IS NULL` bypasses composite FK | Explicit `REVOKE ALL` counters `057/058/069` `ALTER DEFAULT PRIVILEGES`. `FORCE ROW LEVEL SECURITY` enabled. `pgapp_app` gets `SELECT, INSERT, UPDATE` (no `DELETE`; `app_update` scopes `property_id` so `SELECT ... FOR UPDATE` sees `confirmed`/`expired` rows for C4 Steps 0a/0b). `pgapp_maint` `UPDATE` is restricted to `previewed -> expired` only, and `DELETE` is restricted strictly to `status = 'expired'` only (`previewed`, `confirmed`, and `conflicted` cannot be deleted). Trigger `trg_bulk_mark_paid_batches_lifecycle` (`BEFORE INSERT OR UPDATE OR DELETE`) enforces `previewed`-only INSERT with NULL confirmation fields, immutable snapshot columns, no reactivation of `confirmed`/`expired`/`conflicted`, and `expired`-only DELETE across all roles. **`pgapp_worker` and `pgapp_platform_ops` receive ZERO grants and ZERO policies.** `chk_payment_batch_requires_property` (`NOT VALID` in `196`, validated in `198`) + `fk_payments_bulk_batch (property_id, batch_ref) ON DELETE RESTRICT` close the NULL-property composite FK loophole and block deleting referenced batches. |
| **T12. PII / secret leakage in logs & outbox** | MEDIUM | Raw OTP, phone number, or email logged on error or stored in `committed_response_json` / `outbox_events` | Never log raw `otp`, phone, or email; log only `batch_ref`, `property_id`, `actor_user_id`, and `apierr.Code`. `outbox_events` carries IDs only (`due_id`, `payment_id`, `tenant_id`). `committed_response_json` stores only `{batch_ref, settled_count, total_settled_paise, payments}` (no OTP/PII). |

---

## 3. Pre-OTP Idempotency Replay & `request_fingerprint` Rules (C4)

1. **Exact Confirm Execution Order:**
   1. Authenticate owner (`ownerAuth`) -> resolve authoritative `property_id` and `actor_user_id`.
   2. Validate `Idempotency-Key` header (required, non-empty, `<= 128` printable ASCII chars -> `400 payment.bulkInvalidRequest`) and JSON body (`batch_ref`, `otp`, optional `note`).
   3. Compute canonical SHA-256 `request_fingerprint` over normalized JSON:
      `{"actor_user_id":"<uuid>","batch_ref":"<batch_ref>","note":"<strings.TrimSpace(note)>","property_id":"<uuid>"}`
      - **Included:** `property_id`, `actor_user_id`, `batch_ref`, and trimmed `note` (every business-affecting confirmation field).
      - **Excluded:** raw `otp` and `Idempotency-Key` header itself.
      - **Security rationale for excluding `otp`:** Once the initial Confirm commits, the OTP row is marked `used = TRUE` in the same transaction. If `otp` were included in `request_fingerprint` or verified before idempotency lookup, legitimate network retries (or a retry with a typo/expired/consumed OTP on an already-committed request) would either fail `VerifyStepUpOTPSpecific` with `401` or create a false conflict, breaking idempotent retry safety after lost responses. Conversely, `otp` is still strictly verified before any non-replayed state mutation or financial write occurs.
   4. Inside a single `pgapp_app` `WithinTx` (`SET LOCAL lock_timeout = '5s'`):
      - Acquire Level -1 `pg_advisory_xact_lock(hashtextextended('bulk_mark_paid:' || property_id || ':' || actor_user_id || ':' || idempotency_key, 0))`.
      - **Level 0a (`idempotency_key` lookup FIRST, pre-OTP):** `SELECT ... FROM bulk_mark_paid_batches WHERE property_id = $1 AND actor_user_id = $2 AND idempotency_key = $3 FOR UPDATE`.
        - If row found and `status = 'confirmed'`:
          - If `request_fingerprint == computed`: return stored `committed_response_json` (`200 OK`) immediately — even if the OTP is consumed or `expires_at` has passed.
          - If `request_fingerprint != computed`: return `409 Conflict` (`payment.bulkIdempotencyConflict`).
      - **Level 0b (`batch_ref` lookup, only if Level 0a returned zero rows):** `SELECT ... FROM bulk_mark_paid_batches WHERE batch_ref = $1 AND property_id = $2 FOR UPDATE`.
        - If missing -> `404 payment.bulkBatchNotFound`.
        - If `actor_user_id != claims.UserID` -> `403 auth.forbidden`.
        - If `status == 'confirmed'` (meaning a *different* `Idempotency-Key` targeted an already-confirmed batch) -> `409 Conflict` (`payment.bulkBatchAlreadyConfirmed`); never executes again.
        - If `status != 'previewed'` or `now >= expires_at` -> `410 Gone` (`payment.bulkPreviewExpired`).
      - **Only now** continue strict C1 downward lock acquisition before consuming OTP and committing writes:
        - Level 1: `tenants` (`ORDER BY id ASC FOR UPDATE`)
        - Level 2: `dues` (`ORDER BY due_date ASC, id ASC FOR UPDATE`)
        - Level 2.5a: `payment_intent_quarantine` (`ORDER BY created_at ASC, id ASC FOR UPDATE`)
        - Level 2.5b: `payment_intents` (`ORDER BY id ASC FOR UPDATE`, enforcing Cashfree/quarantine fence)
        - Level 2.6: `txCtx := postgres.ContextWithTx(ctx, tx)` -> `VerifyStepUpOTPSpecific` -> `IncrementAttempts` (`r.pool`) -> `MarkUsed` (`TxFromContext(txCtx)`)
        - Level 3: financial writes (`dues`, `PaymentRepo.Create`, `events`, `outbox_events`, `bulk_mark_paid_batches` `UPDATE ... WHERE status = 'previewed'`) -> `COMMIT`.

---

## 4. Explicit Zero-Access Proof for `pgapp_worker` & `pgapp_platform_ops`

1. Verified in `internal/app/bootstrap.go:973-981` and `cmd/*`: no `pgapp_worker` or `pgapp_platform_ops` job reads, writes, or sweeps `bulk_mark_paid_batches` (daily expiry/cleanup runs in `runDaily` on `maintPool` as `pgapp_maint`).
2. Migration `196` executes `REVOKE ALL PRIVILEGES ON TABLE public.bulk_mark_paid_batches FROM PUBLIC, pgapp_app, pgapp_worker, pgapp_platform_ops, pgapp_maint;` to negate `ALTER DEFAULT PRIVILEGES` inherited from Migrations `057`, `058`, and `069`, then grants ONLY `pgapp_app` (`SELECT, INSERT, UPDATE`) and `pgapp_maint` (`SELECT, UPDATE, DELETE`) with zero grants and zero RLS policies for `pgapp_worker` or `pgapp_platform_ops`.
3. Phase 5 live PG17 verification MUST assert `has_table_privilege('pgapp_worker', 'public.bulk_mark_paid_batches', 'SELECT/INSERT/UPDATE/DELETE') = false` and `has_table_privilege('pgapp_platform_ops', 'public.bulk_mark_paid_batches', 'SELECT/INSERT/UPDATE/DELETE') = false`, alongside `TestLiveSQL_RLSCoverage` and `TestLiveSQL_RLSDeepVerifyPG17`.

---

## 5. Phase 5 Security Verification Gates

- Unit & live PG17 (`REQUIRE_DB=1`) tests covering T1–T12 (including cross-property `404 invalid_due_selection`, `422` duplicate/case-variant UUID rejection, C5 rollback preserving `attempts` while reverting `used=FALSE`, pre-OTP replay after consumed OTP, `409 payment.bulkIdempotencyConflict`, `409 payment.bulkBatchAlreadyConfirmed`, and PG17 RLS cross-property + role privilege isolation).
- Clean runs of `gosec`, `gitleaks`, and `govulncheck` before Phase 6 handoff.
