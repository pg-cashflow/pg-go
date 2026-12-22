# M3 — KYC

**Current product policy (ADR-005, amended 2026-11-25):** OCR + UIDAI Secure QR + manual owner review. DigiLocker is voluntary and enabled by default (`FEATURE_KYC_DIGILOCKER=true`); operators may disable it explicitly via `FEATURE_KYC_DIGILOCKER=false`. Aadhaar OTP is disabled (`410 Gone`). Minor tenant onboarding/payment is disabled by default (`FEATURE_MINOR_ONBOARDING=false`) until DPDP Rule 10 verifiable parental consent is implemented. KYC does not block read-only tenant access to room, dues, or payment history; verified identity is required at payment dispatch.


**Sprint:** 8 · **ADR:** ADR-004, ADR-005, ADR-011

## Gate 8

- [x] Tenant KYC routes and jobs: document OCR, Secure QR verification, DigiLocker (voluntary, default on), manual review, consent, audit, expiry, and vacate purge. Aadhaar OTP endpoints return 410 by PG Cashflow product policy.
- [ ] R9-F7 identity projection audit *(C3-IDP-01..03 code fixes implemented & unit-tested, uncommitted; live PG17 RLS verification pending)*
- [ ] Cashfree Secure ID live sandbox schema & signed webhook test-vector sign-off (C3-CF-01, C3-WH-01)
