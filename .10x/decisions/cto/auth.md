# Auth — Cto Discovery

**Evidence status:** `[DISCOVERED]` — reverse-engineered from the supplied repository snapshot; not yet user-confirmed.

## Domain summary

Authentication and authorization are implemented across Firebase identity verification, application JWT/session handling, OTP, TOTP/MFA, request scoping, manager capabilities, and PostgreSQL access controls.

## Observed evidence

- [DISCOVERED] The authentication package includes Firebase verification, OTP, JWT, middleware, TOTP, MFA service, and manager-MFA policy code. Source anchors: `internal/auth/firebase.go`, `internal/auth/otp.go`, `internal/auth/jwt.go`, `internal/auth/middleware.go`, `internal/auth/totp.go`, `internal/auth/mfa_service.go`, `internal/auth/manager_mfa_policy_test.go`.
- [DISCOVERED] Configuration validation requires explicit `AUTH_API_REPLICA_COUNT` and `AUTH_CACHE_MODE` in deployed environments; local auth cache is rejected when replica count is greater than one. Source anchor: `internal/config/validate.go` and `internal/config/staging_validate_test.go`.
- [DISCOVERED] Request property scope is part of the authorization boundary. Verify the current middleware and request-scope code before changing property identity propagation; do not treat a caller-supplied property header as trusted authority. Source anchor: `internal/requestscope/` and `internal/auth/middleware.go`.
- [DISCOVERED] The repository has explicit tests for OTP rate limiting, TOTP, MFA failure behavior, and auth-cache replica-mode constraints. Tests provide evidence of intended contracts, not proof of deployed configuration.

## Role-specific interpretation

[DISCOVERED] Portfolio lens: identify why this domain matters to the rent/property operations product, what existing investments already cover, the cost of failure, and which questions need business-owner confirmation. Do not turn observed code into a new strategy decision.

## Unknowns and verification required

- [DISCOVERED] Live staging/prod Firebase project settings, app allowlists, provider console settings, MFA enrollment state, and replica topology are not proven by this source snapshot.
- [DISCOVERED] A ZIP archive contains no commit history or working-tree metadata; current branch and uncommitted auth changes cannot be established from it.

## Source anchors

- `internal/auth/`
- `internal/requestscope/`
- `internal/config/validate.go`
- `internal/config/staging_validate_test.go`

## Confirmation rule

The user must confirm or correct these observations before `[DISCOVERED]` is removed. Any disagreement is resolved by inspecting current source and recording the correction; do not silently overwrite the historical discovery note.
