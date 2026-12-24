# PG Cashflow — Consolidated P0 Remediation Register

**Date:** 2026-12-24  
**Status:** `Planning Baseline — All P0 #1–#4 Fixes On Implementation Hold`  
**Production Release:** **HOLD** (independent security, PG17, payment, KYC, legal, backup/restore, and operational gates remain open)  
**Discovery Baseline:** [2026-12-24-pg-cashflow-discovery.md](./2026-12-24-pg-cashflow-discovery.md)

---

## 1. Workstream Summary

| Workstream | Status | Priority | Authorization |
|---|---|---|---|
| **Manager W1 / W2 v7** | **Implemented, audited (A1–A5 fixed), & closed** (`6/6` `TestW12_*` incl. real `ResolveOwnerPropertyScope()` positive/negative Owner tests; `101/101` error-code parity; `tsc`/`lint`/`ManagerFieldOps.test.tsx`/`i18n.test.ts` green) | Closed *(pre-existing baseline exceptions preserved)* | Previously authorized & completed |
| **P0 #1 — `PayPanel`** | `AUDITED — FIX REQUIRED — IMPLEMENTATION ON HOLD` | **1** | **Not authorized** |
| **P0 #3 — Strict `ADR-009` Payouts** | `AUDITED — FIX REQUIRED — IMPLEMENTATION ON HOLD` | **2** | **Not authorized** |
| **P0 #4 — Global Search & Join Flow** | `AUDITED — FIX REQUIRED — IMPLEMENTATION ON HOLD` *(preferred first bounded implementation candidate)* | **3** | **Not authorized** |
| **P0 #2 — Formal Receipts** | `AUDITED — FIX REQUIRED — IMPLEMENTATION ON HOLD` | **4** | **Not authorized** |
| **Owner Bulk-Mark-Cash-Paid** | Deferred pending mandatory confirmation-policy security review (step-up OTP vs. threshold vs. amount re-entry) | Gated | **Not authorized** |

---

## 2. Detailed Finding Register

### P0 #1 — `PayPanel` (`pg-react` only)

| ID | Severity | Affected File(s) & Line(s) | Verified Evidence | Acceptance Criteria | Dependencies | Auth Status |
|---|---|---|---|---|---|---|
| **PP-01** | **Critical** | `pg-react/src/components/shared/PayPanel.tsx:316-335, 440-461` | Two simultaneous `<ProofUploadForm>` blocks render when `showFallbackForm === true` in `cashfree` mode. | Render exactly **one** cancellable `<ProofUploadForm>`; cancel returns cleanly to Cashfree CTA; success transitions to `submittedManual`. | None | **On Hold** |
| **PP-02** | **Critical** | `pg-react/src/components/shared/PayPanel.tsx:173-204, 218-229`; 4 locale catalogs | `MINOR_NOT_SUPPORTED` (returned by `payable.go:23-25`, `handlers_pay_checkout.go:179-185`) falls through to `"Already paid or waived"`. | Add explicit `MINOR_NOT_SUPPORTED` banner + localized `paypanel.minorNotSupported*` keys across `en-IN`, `kn-IN`, `ta-IN`, `te-IN`. | None | **On Hold** |
| **PP-03** | **Critical** | `pg-react/src/components/shared/PayPanel.tsx:218-229` | Any unhandled `!pay.payable` status falls through to `"Already paid or waived"`. | Never infer settlement from `payable: false`; treat `PAID` and `WAIVED` distinctly; fail closed to neutral unavailable messaging for unknown/missing/unsupported non-payable states. | PP-02 | **On Hold** |

**Required Tests:** 6 focused Vitest groups (`react-dom/client` + `act`): single fallback form, `MINOR_NOT_SUPPORTED`, unknown non-payable status, non-settled `CONFIRMING`/`CHECKING`/`STILL_PENDING`/`submittedManual`, terminal `PAID`/`WAIVED`, 4-locale i18n parity.

---

### P0 #3 — Strict `ADR-009` Payouts (`pg-react` cleanup; `pg-go` backend verified intact)

| ID | Severity | Affected File(s) & Line(s) | Verified Evidence | Acceptance Criteria | Dependencies | Auth Status |
|---|---|---|---|---|---|---|
| **PAY-01** | **Critical** | `pg-react/src/routes/owner/payouts.tsx:416-423` | `Review & Approve` button renders on `draft` batches, opening obsolete modal. | Remove Owner approve button; render status reflecting actual backend batch lifecycle *(confirm before labelling every `draft` batch as queued for Platform Ops)*. | Verify exact `draft` → approval-case transition semantics | **On Hold** |
| **PAY-02** | **Critical** | `pg-react/src/components/owner/BatchApprovalModal.tsx:50-125` | Obsolete solo-owner step-up OTP approval UI contradicts amended ADR-009. | Remove approve/OTP UI (or replace with read-only summary); zero Owner self-approval path. | PAY-01 | **On Hold** |
| **PAY-03** | **Critical** | `pg-react/src/api/payouts.ts:110-133`; `src/lib/usePayouts.ts:13-14, 116-126` | Calls deleted `POST /owner/payouts/batches/:id/approve*` (`router_owner.go:181-182`). | Delete obsolete hooks/API calls; zero references to `/owner/payouts/batches/:id/approve*` remain in `src/`. | PAY-02 | **On Hold** |
| **PAY-04** | **Medium** | `pg-react/src/test/batchC.test.ts:67` | References `BatchApprovalModal.tsx`. | Update test and add Vitest coverage for `draft`, `approved` (`dispatch`/`CSV`), and `completed` (`export`) states. | PAY-02 | **On Hold** |

**Explicit `UNKNOWN`:** Live PostgreSQL 17 concurrent/duplicate approval safety (`PG17-2E/2F`) remains open.

---

### P0 #4 — Global Search & Join Onboarding (`pg-react`; backend invite lifecycle checked)

| ID | Severity | Affected File(s) & Line(s) | Verified Evidence | Acceptance Criteria | Dependencies | Auth Status |
|---|---|---|---|---|---|---|
| **SRCH-01** | **Critical** | `pg-go/internal/api/handlers_search.go:126-134`; `pg-react/src/api/search.ts:15-21`; `GlobalSearch.tsx:83-91` | Backend omits `path`; frontend runs `new URL(undefined, origin)` → **`/undefined`** 404 on every API hit. | Derive deterministic role-aware routes from `(role, type, id)` (or agree single contract) with same-origin + leading-`/` guard; zero `/undefined` navigations. | None | **On Hold** |
| **SRCH-02** | **Medium** | `pg-react/src/lib/navIndex.ts:11-58` | `OWNER_NAV` omits `/owner/payouts` & `/owner/attendance` (13 vs 15); `platform_ops` returns `[]`. | Add missing owner routes and appropriate `platform_ops` entries. | None | **On Hold** |
| **SRCH-03** | **Low** | `pg-react/src/components/search/GlobalSearch.tsx:83-91` | No guard against missing/empty/external `path`. | Validate `u.origin === window.location.origin` and leading `/` before navigating. | SRCH-01 | **On Hold** |
| **JOIN-01** | **Critical** | `pg-react/src/components/owner/SlotInviteCard.tsx:128-133`; `src/router.tsx:268-274` | `RequireJoin` redirects unauthenticated `/join?code=CODE` → `/landing`, dropping `?code=`. | Preserve `?code=` via `setInviteCode(...)` / forward safely through `/login` into `/join`. | Verify backend invite replay/phone-bound tests | **On Hold** |
| **JOIN-02** | **High** | `pg-react/src/routes/invite.tsx:14-36` | Never reads `?code=` / `?invite=`; silent return on empty submit (`line 28`). | Prefill/lookup `?code=` / `?invite=`; show inline validation error on empty submit. | JOIN-01 | **On Hold** |
| **JOIN-03** | **Medium** | `pg-react/src/routes/invite.tsx:49-89` | Hardcoded English strings. | Localize across `en-IN`, `kn-IN`, `ta-IN`, `te-IN`. | JOIN-02 | **On Hold** |

**Backend Invite Lifecycle Evidence (Read-Only Check):**
- `GET /api/join/invite/:code` (`router_api.go:20`, `handlers_join.go:21-36`): IP rate-limited (`60/min`, burst `100`), generic `404 { "error": "invalid invite code" }` (no enumeration leakage).
- `slotinvite.Service` (`internal/slotinvite/service.go:60-115`): serialized `postgres.WithinTx` (`FOR UPDATE` room lock), default **14-day TTL**, explicit `Revoke` and `ExpireDue` job (`cmd/slot-invite-expiry`).
- Phone-bound mismatch returns `403 CodeSlotBoundPhone` (`handlers_join_waitlist.go:90-91`).
- **Remaining `UNKNOWN`:** Confirm exact expired/reused/revoked end-to-end DB tests on PG17 before launch.

---

### P0 #2 — Formal Receipts (`pg-react` UI + optional `pg-go` hardening)

| ID | Severity | Affected File(s) & Line(s) | Verified Evidence | Acceptance Criteria | Dependencies | Auth Status |
|---|---|---|---|---|---|---|
| **RCPT-01** | **Critical** | `pg-react/src/api/tenant.ts:1-54`; `src/routes/tenant/payments.tsx:87-115` | `GET /tenant/payments/:id/receipt` never called; no receipt view/download UI. | Add `getPaymentReceipt(paymentId)` and an authoritative printable receipt view *(do not assume PDF generation is required)* with 4-locale strings. | Product confirmation of official receipt format | **On Hold** |
| **RCPT-02** | **High** | `pg-go/internal/api/handlers_tenant.go:262-279` | Payload omits `cf_payment_id` / `provider_payment_id`, display names, and refund/reversal status. | Inspect canonical payment & refund tables first; surface refund/reversal status so refunded payments never look retained. | Separate backend scope approval | **On Hold** |
| **RCPT-03** | **Medium** | `pg-go/internal/api/handlers_tenant.go:262-265` | Checks `p.TenantID != t.ID` only (no `p.PropertyID != t.PropertyID`). | Add defense-in-depth property check + regression test. | Separate backend scope approval | **On Hold** |
| **RCPT-04** | **Medium** | `pg-go/internal/api/handlers_tenant.go:249-280` | Relies on `payments` table row presence without explicit `MatchedAt` / refund guard. | Verify `MatchedAt` and refund lifecycle invariants explicitly. | RCPT-02 | **On Hold** |
| **RCPT-05** | **Medium** | `pg-react/src/routes/tenant/payments.tsx:91-108` | Copy button `p-1` (`~20px`); always green `AmountBadge` even if refunded. | Raise touch target to `>= 44×44 px` and display accurate refunded/partial-refund state. | RCPT-01, RCPT-02 | **On Hold** |

**Explicit `UNKNOWN`:** Live PostgreSQL 17 and end-to-end rendered receipt verification.

---

## 3. Known Pre-Existing Baseline Exceptions (Unchanged)

- **`pg-go`:** `internal/web` `TestCacheControlHeaders` (`404` on `/fonts/ibm-plex-sans-21.woff2` from stale embedded `dist/`).
- **`pg-react`:** 8 Vitest files on Node `v26.13.1` (`auth.test.ts`, `client.test.ts`, `contract.test.ts`, `refunds.test.ts`, `timeout.test.ts`, `financeIdempotency.test.ts`, `refreshMfaFlags.test.ts`, `usePayDue.test.tsx`).

---

## 4. Open Production Hard NO-GO Gates

- Reconcile **Neon vs. PG-LIVE VM (`ADR-035`)** + CI-on-hold release gate.
- Execute `CI-RACE-LINUX` and `PG17-2E/2F` on PostgreSQL 17.
- Close `REF-02`, `POUT-01`, `AUTH-01/03`, `KYC-05/06`, `C3-CF-01`, `C3-KMS`.
- Rotate exposed `neondb_owner` password.
- Obtain legal sign-off on KYC retention schedule (`aadhaar-data-policy.md` §4.4).
- Complete authenticated read-only Chrome audits & moderated silent usability tests (T1, T2, O1–O3, J1, W2).
