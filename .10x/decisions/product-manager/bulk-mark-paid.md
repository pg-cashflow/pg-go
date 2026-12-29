# Bulk Mark-Paid — Product Manager Decision

**Date:** 2026-12-29
**Feature:** `bulk-mark-paid`
**Status:** Proposed (Phase 1 complete; awaiting Phase 3 package approval)
**Spec:** `.10x/specs/2026-12-29-bulk-mark-paid-design.md`

## Problem Statement

PG owners collecting cash from multiple tenants on rent day need a fast, trustworthy way to settle up to 50 pending dues in one confirmed action without risking partial settlement, accidental double-counting, or racing against a tenant's in-flight Cashfree online payment.

## Target User & Permissions

- **Primary user:** Property Owner (`ownerAuth`).
- **Explicitly excluded (MVP):** Delegated Managers (fail closed; no manager route or capability grant in this release) and Tenants.

## Scope & Prioritization

### P0 — Must Have (MVP)
1. **Preview (`POST /api/owner/dues/bulk-mark-paid/preview`):** Deduplicates `due_ids` (1..50 cap), filters eligible pending/partial dues in the owner's property, explicitly skips foreign/settled/active-Cashfree-intent/quarantined dues with machine-readable reasons, persists an expiring 10-minute snapshot (`batch_ref`, `payload_hash`), and returns `eligible_count`, `total_amount_paise`, `eligible_dues`, `skipped_dues`, `batch_ref`, `expires_at` — without sending any OTP.
2. **Explicit Step-Up OTP (`POST /api/owner/dues/bulk-mark-paid/step-up`):** Issues a `bulk_mark_paid` OTP bound to `(owner, property, batch_ref, payload_hash)` capped by Preview expiry, respecting resend cooldowns and attempt limits.
3. **Atomic Confirm (`POST /api/owner/dues/bulk-mark-paid/confirm`):** Requires `Idempotency-Key` header, `batch_ref`, and `otp`. Revalidates snapshot + Cashfree fencing under deterministic locks, consumes OTP and settles all dues in one PostgreSQL transaction, persists `payments.batch_ref` and durable response, and returns `{ batch_ref, settled_count, total_settled_paise, payments }`.
4. **Contract alignment:** Update `CONTRACT.md` and `internal/apierr/error-codes.json` to match the upgraded contract cleanly (no temporary response aliases).

### P1 — Should Have (Documented Follow-Up)
- Coordinated `pg-react` UI integration (separate repository; documented in spec, not edited here).

### P2/P3 — Explicit Out of Scope
- Delegated manager bulk mark-paid capability.
- Partial cash payments (D2 locked rule: exact remaining due amount only).
- Batches larger than 50 dues (owners split into multiple previews).
- Bulk undo/void endpoint.

## User Stories

- **US-1 (Preview):** As a PG owner, I want to preview a selected set of dues and see which ones are eligible versus skipped (including any active Cashfree payment in flight) before committing, so I never accidentally double-mark a tenant's rent.
- **US-2 (Step-Up Authorization):** As a PG owner, I want to explicitly request a one-time OTP bound to my previewed batch before confirming, so inspecting a preview does not waste OTP quota and no one can tamper with the batch total after preview.
- **US-3 (Atomic Confirm & Safe Retry):** As a PG owner, I want confirming the batch to either settle all previewed dues together or settle none of them, and safely return the same confirmation if my mobile connection drops and retries.

## Acceptance & Success Criteria

1. Preview never sends OTP or writes financial records; returns `eligible_count: 0, batch_ref: ""` when all requested dues are skipped.
2. Confirm rejects missing `Idempotency-Key` (`400`), non-owner callers (`403`), unknown/foreign `batch_ref` (`404`), expired preview (`410`), stale due/amount drift (`409`), active Cashfree intent or unresolved quarantine (`409`), wrong/expired/replayed/wrong-purpose OTP (`401`/`429`), and reused `Idempotency-Key` on a different batch (`409`).
3. Same `Idempotency-Key` retry on an already-committed batch returns the original HTTP 200 payload even after Preview TTL expires.
4. Zero partial-batch financial writes under any error, timeout, or concurrent race.
