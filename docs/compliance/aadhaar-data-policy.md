# Aadhaar & Identity Verification Data Handling Policy

**Version**: 1.0  
**Effective Date**: September 2026  
**Applicability**: PG Cashflow Platform (`pg-go`)  
**Regulatory Framework**: Digital Personal Data Protection Act (DPDP Act 2023) Rule 8, Aadhaar and Other Laws (Amendment) Act 2019, and UIDAI Guidelines for Offline Verification Seeking Entities (OVSE).

---

## 1. Purpose Limitation

The PG Cashflow platform collects and processes tenant identity information solely for:
1. Verifying the identity of occupants admitted to paying guest (PG) hostels.
2. Complying with state and municipal police verification mandates for residential accommodations.
3. Preventing financial impersonation in rental security deposit returns and refunds.

Data collected under this policy is strictly barred from being used for commercial profiling, marketing, credit scoring, or secondary processing.

---

## 2. Data Minimisation & Prohibited Storage

In strict compliance with UIDAI regulations:
- **No Persistent Raw Aadhaar Storage**: The platform **never** accepts, persists, or logs 12-digit unmasked Aadhaar numbers in any database table, log file, or cache. Provider responses containing UID fields are decoded into mutable byte slices (`json.RawMessage`), checked for masking before converting to immutable Go strings, rejected if unmasked, and zeroed in memory before returning.
- **Allowed Attributes**:
  - `aadhaar_last4`: Only the last 4 digits (e.g. `"1234"`), stored as non-confidential display identifier.
  - `masked_uid`: Formatted as `"XXXXXXXX1234"`.
  - `identity_hash`: Salted HMAC-SHA256 representation used exclusively for deduplication and duplicate-tenant detection.
  - `name`, `dob`, `gender`, `care_of`, and address: Demographic attributes required for municipal tenant registry.
  - `attested_photo_bytes`: Standard facial biometric photograph extracted from UIDAI-signed QR or DigiLocker package for on-site manager badge matching, encrypted at rest with AES-256-GCM.
  - `document_bytes` & `ocr_data`: Uploaded identity document binaries and extracted verification demographics (for manual review fallbacks), encrypted at rest with AES-256-GCM and retained strictly for tenancy duration. Erased atomically upon `RevokeConsent`, tenant vacate (`VacateTenant`), or account closure.

---

## 3. Verification Architecture

The platform supports two verified identity ingress pathways, both designed to minimize third-party data transit:

### 3.1 Cashfree Secure ID (DigiLocker Gateway)
- Tenant completes Aadhaar authentication directly within government-hosted DigiLocker portal.
- Cashfree Secure ID webhook returns asynchronous verification status (`VERIFICATION_COMPLETED` / `VERIFICATION_FAILED`).
- Network requests fetching demographic documents execute outside database transactions to prevent connection exhaustion.

### 3.2 Offline UIDAI Secure QR Verifier
- On-premise scanning of physical Aadhaar paper QR or e-Aadhaar PDF QR.
- Decompresses and validates RSA-2048 SHA-256 digital signature directly against UIDAI Root Certificate (`internal/aadhaar/secureqr.go`).
- Operates completely offline with zero external network calls or vendor exposure.

---

## 4. Consent Lifecycle, Revocation & Legal Timing

> **Legal timing note (as of December 2026):** DPDP Act Sections 3–17 and DPDP Rules 2025 Rules 3 and 5–16 (including Rule 6 security safeguards, Rule 8 retention/erasure, and Rule 10 verifiable parental consent) follow the scheduled **May 13, 2027** commencement date. Aadhaar Act Section 8A offline-verification requirements (prior consent, disclosure of data/purpose/alternatives) apply independently.

### 4.1 Explicit Prior Consent
No identity verification or DigiLocker link generation can proceed without positive, affirmative tenant consent:
- Consent version, locale, and timestamp are recorded in `kyc_consent`.
- If consent is missing, operations fail closed with domain error `kyc.no_consent`.

### 4.2 Minor Protection & Adult-Only Launch Gate
- Minor tenant onboarding and payment access are **disabled by default** server-side (`FEATURE_MINOR_ONBOARDING=false`).
- Existing minor tenant records are preserved intact with payment access restricted (`MINOR_NOT_SUPPORTED`) until full DPDP Rule 10 verifiable guardian identity and adulthood checks are implemented and legally reviewed.

### 4.3 Atomic Erasure on Revocation (`RevokeConsent`) and Vacate
Separately from consent withdrawal itself, erasure upon revocation or end of tenancy executes atomically in PostgreSQL:
- Initiating consent revocation or tenant vacate acquires an exclusive `FOR UPDATE` row lock on the tenant record.
- The transaction simultaneously:
  1. Nullifies `masked_uid`, `identity_hash`, `aadhaar_last4`, and guardian PII fields.
  2. Nullifies `document_bytes`, `document_content_type`, `document_url`, `ocr_data`, and `attested_photo_bytes`, and resets `photo_stored = FALSE`.
  3. Deletes temporary `kyc_identity_hash_candidates` rows.
  4. Reconciles pending/processing/failed `kyc_webhook_inbox` rows for the tenant so delayed callbacks cannot repopulate PII.
  5. Preserves minimal consent/audit evidence in `kyc_consent` / `kyc_audit_log`.
- Following revocation, identity queries immediately return domain error `kyc.consent_revoked`.

### 4.4 Category-Specific Retention Schedule (Draft — Pending Legal Sign-Off)

| Data category | Active retention | On revoke / vacate | Notes |
|---|---|---|---|
| Uploaded source documents (`document_bytes`) | Manual review only / tenancy | Immediate purge | Also cleared on manual approve/reject |
| OCR output (`ocr_data`) | Tenancy / review | Immediate purge | Derived identity data |
| Attested photos (`attested_photo_bytes`) | Tenancy | Immediate purge | Encrypted AES-256-GCM |
| Masked UID & `aadhaar_last4` | Tenancy | Immediate purge | Never full 12-digit UID |
| Deduplication hashes & candidates | Tenancy | Immediate purge | Fresh KYC required on re-admission |
| Guardian PII | Tenancy (when enabled) | Immediate purge | Feature disabled at launch |
| Consent records (`kyc_consent`) | TBD (legal review) | Retain minimally | Evidence of original consent |
| Webhook inbox payloads (`kyc_webhook_inbox`) | 30 days after processing (`jobs.KYCInboxRetention`) | Pending items neutralized | Processed rows purged by scheduled expiry job (`internal/jobs/kyc_expiry.go:33`) |
| Security & audit logs (`kyc_audit_log`) | TBD (minimum statutory period) | Retain without source docs | Must not contain raw Aadhaar/VID |

---

## 5. Storage Security & Access Controls

1. **Isolation by Property (IDOR Protection)**:
   All identity verification records (`tenant_verifications`, `tenants`) are partitioned by `property_id`. All verification endpoints enforce that caller JWT claims match the resource's property boundary.
2. **In-Flight Lease Locking**:
   Concurrent verification requests for the same tenant are serialized using a 30-second distributed mutex lock lease (`TryAcquireInFlightLock`) backed by a 60-second cooldown on pending requests, preventing double-billing and replay attacks.
3. **Log Sanitization**:
   Application loggers strictly redact bearer tokens, identity hashes, and document payloads from stdout.
