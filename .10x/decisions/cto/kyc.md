# Kyc — Cto Discovery

**Evidence status:** `[DISCOVERED]` — reverse-engineered from the supplied repository snapshot; not yet user-confirmed.

## Domain summary

KYC and identity code spans the KYC domain, Aadhaar QR/consent handling, Cashfree DigiLocker/KYC adapters, encrypted document handling, persistence, and expiry/reconciliation workers.

## Observed evidence

- [DISCOVERED] The KYC domain includes service, consent, Cashfree adapter, document sniffing, inbox worker, and reconciler code. Source anchors: `internal/kyc/service.go`, `consent.go`, `cashfree_adapter.go`, `docsniff.go`, `inbox_worker.go`, and `reconciler.go`.
- [DISCOVERED] Aadhaar-specific QR, consent, persistence, and secure QR logic is in `internal/aadhaar/`; Cashfree DigiLocker/KYC provider integration is in `internal/cashfree/digilocker.go` and `internal/cashfree/kyc.go`.
- [DISCOVERED] The PostgreSQL KYC repository is `internal/postgres/kyc_repo.go`; module-level context is documented in `docs/modules/M3-kyc.md`.
- [DISCOVERED] Configuration validation includes explicit KYC and provider credential/key checks. Inspect `internal/config/validate.go` and associated tests before changing deployment requirements.
- [DISCOVERED] Canonical ADRs 004, 005, 011, 029 and migration 193 are relevant historical decision sources; verify each body and current code before applying its rules to new work.

## Role-specific interpretation

[DISCOVERED] Portfolio lens: identify why this domain matters to the rent/property operations product, what existing investments already cover, the cost of failure, and which questions need business-owner confirmation. Do not turn observed code into a new strategy decision.

## Unknowns and verification required

- [DISCOVERED] Live provider consent configuration, webhook delivery, operational document-retention process, key rotation status, and production KYC review staffing are not established by source code.
- [DISCOVERED] This discovery is not a legal or regulatory compliance assessment. Confirm applicable obligations with current authoritative legal/compliance owners before making compliance claims.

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

The user must confirm or correct these observations before `[DISCOVERED]` is removed. Any disagreement is resolved by inspecting current source and recording the correction; do not silently overwrite the historical discovery note.
