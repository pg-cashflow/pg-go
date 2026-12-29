# Bulk Mark-Paid — Security Engineer Threat Model

**Date:** 2026-12-29
**Feature:** `bulk-mark-paid`
**Status:** Proposed (Phase 2 complete; awaiting Phase 3 package approval)
**Canonical ADR:** `docs/adr/038-bulk-mark-paid-atomic-batch.md`

## Assets & Trust Boundaries

- **Assets protected:** Outstanding due balances, cash payment ledger integrity, double-entry conservation, owner step-up OTP quota/integrity, cross-property tenant isolation.
- **Trust boundary:** Authenticated HTTP requests on `ownerAuth` (`Authorization: Bearer <jwt>` + `Idempotency-Key` + JSON payload). Client-supplied `due_ids`, `batch_ref`, `otp`, and `note` are all untrusted.

## Threat Model & Controls

| Threat | Severity | Attack Vector | Required Control |
|---|---|---|---|
| **T1. Privilege escalation (Manager/Tenant)** | CRITICAL | Delegated manager or tenant calls `/owner/dues/bulk-mark-paid/*` directly | Routes stay strictly on `ownerAuth` (`RequireAuthoritativeAuth` + owner role); fail closed (`403`). Recheck `actor_user_id == claims.UserID` on Step-Up and Confirm. |
| **T2. Cross-property IDOR** | CRITICAL | Owner A passes Owner B's `due_ids` or `batch_ref` | Preview filters `due.PropertyID == pid` (`not_found` for foreign dues); Step-Up/Confirm query `WHERE batch_ref=$1 AND property_id=$2` + PostgreSQL `FORCE ROW LEVEL SECURITY` on `bulk_mark_paid_batches`. Return `404` (no existence oracle). |
| **T3. Payload tampering between Preview & Confirm** | HIGH | Attacker modifies `due_ids` or total after Preview/OTP | Confirm ignores client due lists/totals — loads immutable server snapshot by `batch_ref` and verifies recomputed SHA-256 `payload_hash` against stored hash under `FOR UPDATE` locks. |
| **T4. OTP purpose confusion / cross-batch replay** | CRITICAL | Attacker reuses a `login` or `payout_approval` OTP, or an OTP for Batch A on Batch B | Server-pinned `purpose = "bulk_mark_paid"` + `batch_id = batch.ID` (`VerifyStepUpOTPSpecific`). Client cannot supply `purpose` or `batch_id`. |
| **T5. OTP brute-force via intentional tx rollback** | HIGH | Attacker guesses OTP while forcing Confirm tx to roll back so `attempts` resets | `OTPRepo.IncrementAttempts` executes on `r.pool` outside the batch transaction (persists even on rollback); only `MarkUsed` participates in the batch transaction. |
| **T6. Concurrent OTP / Confirm replay** | HIGH | Two simultaneous Confirm requests with valid OTP race to double-settle | Level 0 `FOR UPDATE` lock on `bulk_mark_paid_batches` + tx-aware `UPDATE otp_requests SET used=TRUE WHERE id=$1 AND used=FALSE` + `UNIQUE(property_id, idempotency_key)` guarantees at most one financial commit. |
| **T7. Double payment recognition (Cash + Cashfree)** | CRITICAL | Owner marks cash paid while tenant's Cashfree checkout or quarantined order is in flight | Preview skips and Confirm hard-rejects (`409`) any due with blocking `payment_intents` (`initiating`, `created`, `dispatch_unknown`, `needs_review`, `paid`) or unresolved `payment_intent_quarantine`, serialized via shared `tenants -> dues` lock order. |
| **T8. OTP quota exhaustion / SMS bombing** | MEDIUM | Repeated Preview or Step-Up calls spam owner SMS/email | Preview sends zero OTPs; Step-Up reuses `RequestStepUpOTPWithChannel` cooldown and rate-limit enforcement. |
| **T9. PII / secret leakage in logs** | MEDIUM | Raw phone number or OTP logged on error | Never log raw phone or OTP; log only `batch_ref`, `property_id`, `actor_user_id`, error code. |

## Verification Requirements (for Phase 5)
- Direct unit/integration tests for T1–T9, plus live PG17 RLS cross-property test on `bulk_mark_paid_batches` and `gosec` / `gitleaks` / `govulncheck` clean pass.
