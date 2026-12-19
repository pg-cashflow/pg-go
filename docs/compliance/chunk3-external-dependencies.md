# Chunk 3 — External Dependencies & Closure Report

Status: **LOCAL REMEDIATIONS COMPLETE — EXTERNAL SIGN-OFF PENDING**

The following items from the Chunk 3 Cashfree KYC & DigiLocker audit cannot be closed by local code edits alone and require external merchant documentation, sandbox test fixtures, or qualified legal sign-off.

## 1. Open External Dependencies

| ID | Severity | Dependency | Required Evidence to Close |
| --- | --- | --- | --- |
| C3-CF-01 | P1 | Cashfree Secure ID API contract | Merchant-specific Secure ID integration guide and real sandbox request/response fixtures for `/digilocker` create (`user_flow`), status, and `/digilocker/document/AADHAAR` (`uid`, `aadhaar_number`, `year_of_birth`, `photo_link`, `status`). |
| C3-WH-01 | P1 | Cashfree Secure ID webhook signature contract | Signed Secure ID webhook test vectors confirming exact secret provisioning, HMAC input (`timestamp + rawBody`), Base64 encoding, and timestamp tolerance rules. Code now enforces dedicated `CASHFREE_KYC_WEBHOOK_SECRET` with zero fallback to `CashfreeSecret`. |
| C3-RET-02 | P2 | Retention schedule & legal sign-off | Qualified legal review confirming retention periods for `kyc_consent`, `kyc_webhook_inbox` TTL cleanup, and `kyc_audit_log` (reconciling DPDP Act/Rules commencing May 13, 2027 and UIDAI offline-verification regulations). |
| C3-MINOR-01 | Deferred (Launch-Safe) | DPDP Rule 10 verifiable parental consent | Currently gated off server-side via `FEATURE_MINOR_ONBOARDING=false`. Before May 13, 2027, implement and legally approve adult guardian identity/age verification before enabling. |
| Key Custody | Operational | Production KMS / key rotation | Runbook and executed drill demonstrating `KYC_DOC_CRYPTO_KEY` rotation, historical ciphertext decryption, and backup restoration. |

## 2. Locally Remediated Findings

- **C3-WH-01 (code side):** Removed fallback from `CASHFREE_KYC_WEBHOOK_SECRET` to general `CashfreeSecret`; returns fail-closed HTTP 503 if missing; added startup validation in `internal/config/validate.go`.
- **C3-WH-02:** Event deduplication hash in `CashfreeKYCWebhook` now hashes `ts + ":" + raw` verified bytes before clearing `raw`.
- **C3-DATA-01:** `GetDigiLockerAadhaar` decodes `uid` / `aadhaar_number` as mutable `json.RawMessage` byte slices, validates masking before allocating a Go string, and zeroes response buffers before returning.
- **C3-RET-01:** `VacateTenant` transaction now atomically purges `masked_uid`, `identity_hash`, `attested_photo_bytes`, `document_bytes`, `document_content_type`, `document_url`, `ocr_data`, `kyc_identity_hash_candidates`, tenant `aadhaar_last4`/guardian PII, and neutralizes pending `kyc_webhook_inbox` entries while preserving minimal consent/audit records.
- **C3-MINOR-01 (code side):** Added `FEATURE_MINOR_ONBOARDING` (default `false`), wired through `config` -> `bootstrap` -> `api.Deps`. Minor payment access returns `MINOR_NOT_SUPPORTED` and guardian consent endpoints return HTTP 403 when disabled, preserving existing minor records.
- **C3-REC-01:** Added `ListStalePendingVerifications` to `KYCRepo` and updated `KYCReconciler.ReconcileBatch` to reconcile stale `pending` DigiLocker sessions (>2m) alongside `request_unknown`.
- **C3-STATE-01:** Unified expiry transitions (`ExpireVerificationTx` for `LINK_EXPIRED`, `CONSENT_EXPIRED`, and `EXPIRED` status) in `ProcessDigiLockerCallback` and made `failed` terminal for subsequent callbacks.
- **C3-RETRY-01:** Separated HTTP 429 from 401/403 in `InitiateDigiLocker`; 429 parses `Retry-After`, marks `request_unknown` instead of expiring the verification, and returns `ErrProviderUnavailable`.
- **C3-UX-01:** Updated `pg-react/src/routes/tenant/kyc-return.tsx` to explicitly render `expired` and `revoked` states with restart/fallback actions.
- **C3-CONSENT-01:** Added canonical consent version `v1.1` in `internal/kyc/consent.go` specifying data categories, purposes, recipients, retention, erasure, and withdrawal rights while keeping `v1.0` intact for existing records.
- **C3-CONFIG-01:** Aligned `docs/modules/M3-kyc.md` and `docs/compliance/aadhaar-data-policy.md` with current runtime defaults and DPDP legal timing.
