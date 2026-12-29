# Kyc — Cto Discovery

**Evidence status:** Accepted repository baseline (2026-12-29, verified on `div_dev` at `07cd5d6`). Repository facts accepted; `[ROLE GUIDANCE]` and `[UNKNOWN]` operational items remain distinct and open. Acceptance of repository facts does not constitute architectural approval or release readiness.

## Domain summary

KYC and identity code spans the KYC domain, Aadhaar QR/consent handling, Cashfree DigiLocker/KYC adapters, encrypted document handling, persistence, and expiry/reconciliation workers.

## Observed evidence

- The KYC domain includes service, consent, Cashfree adapter, document sniffing, inbox worker, and reconciler code. Source anchors: `internal/kyc/service.go`, `consent.go`, `cashfree_adapter.go`, `docsniff.go`, `inbox_worker.go`, and `reconciler.go`.
- Aadhaar-specific QR, consent, persistence, and secure QR logic is in `internal/aadhaar/`; Cashfree DigiLocker/KYC provider integration is in `internal/cashfree/digilocker.go` and `internal/cashfree/kyc.go`.
- The PostgreSQL KYC repository is `internal/postgres/kyc_repo.go`; module-level context is documented in `docs/modules/M3-kyc.md`.
- Configuration validation includes explicit KYC and provider credential/key checks. Source anchor: `internal/config/validate.go` and associated tests.
- Canonical ADRs 004, 005, 011, and 029 and migration 193 are relevant historical KYC decision/schema sources.

## Role-specific interpretation

[ROLE GUIDANCE] Portfolio lens: identify why this domain matters to the rent/property operations product, what existing investments already cover, the cost of failure, and which questions need business-owner confirmation. Do not turn observed code into a new strategy decision.

- [ROLE GUIDANCE] Inspect `internal/config/validate.go` and its tests before changing deployment requirements.
- [ROLE GUIDANCE] Verify the canonical ADR bodies and migration SQL before applying their rules to new work.
- [ROLE GUIDANCE] This discovery is not a legal or regulatory compliance assessment. Confirm applicable obligations with current authoritative legal/compliance owners before making compliance claims.

## Unknowns and verification required

- [UNKNOWN] Live provider consent configuration, webhook delivery, operational document-retention process, key rotation status, and production KYC review staffing are not established by source code.

## Canonical KYC ADR history and index discrepancy

- The body of `docs/adr/004-tenant-identity-digilocker.md` states that ADR-004 was superseded by ADR-005 on 2026-11-22 and is retained as a historical record.
- The body of `docs/adr/005-low-friction-tenant-kyc-policy.md` is Accepted as of 2026-11-22 and explicitly supersedes ADR-004 where they conflict.
- ADR-005 defines the current low-friction policy: Cashfree OCR may extract and prefill data but must not auto-approve; valid UIDAI Secure QR may provide evidence; manual owner review is the approval step; DigiLocker is enabled by default but may be disabled by operators; Aadhaar OTP is disabled as a product/accessibility decision; read-only tenant access remains available while KYC is pending; verified KYC is required at the financial-action boundary.
- `docs/adr/README.md` still lists ADR-004 as Accepted in its main inventory, which conflicts with both ADR bodies.
- The same README's Former ID table labels an older "Owner Offline Payment Proof & OCR Pipeline" record as "ADR-005 (superseded)", reusing the identifier now assigned to the current low-friction KYC ADR. This is an index-level identifier collision/ambiguity.
- [ROLE GUIDANCE] For KYC work, follow the current ADR-005 body where it supersedes ADR-004. Do not edit `docs/adr/` as part of this discovery reconciliation; canonical ADR/index maintenance requires a separate approved change.

## Source anchors

- `internal/kyc/`
- `internal/aadhaar/`
- `internal/cashfree/digilocker.go`
- `internal/cashfree/kyc.go`
- `internal/postgres/kyc_repo.go`
- `internal/config/validate.go`
- `docs/modules/M3-kyc.md`
- `docs/adr/README.md`

## Confirmation rule

Observed repository facts were verified against live `div_dev` source and accepted on 2026-12-29 (Commit 4). `[ROLE GUIDANCE]` and `[UNKNOWN]` operational items remain distinct and open. Acceptance of repository facts does not constitute architectural approval or release readiness; resolve any future disagreement by inspecting current source and recording an explicit update.
