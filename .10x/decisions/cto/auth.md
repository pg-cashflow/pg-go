# Auth — Cto Discovery

**Evidence status:** Accepted repository baseline (2026-12-29, verified on `div_dev` at `07cd5d6`). Repository facts accepted; `[ROLE GUIDANCE]` and `[UNKNOWN]` operational items remain distinct and open. Acceptance of repository facts does not constitute architectural approval or release readiness.

## Domain summary

Authentication and authorization are implemented across Firebase identity verification, application JWT/session handling, OTP, TOTP/MFA, request scoping, manager capabilities, and PostgreSQL access controls.

## Observed evidence

- The authentication package includes Firebase verification, OTP, JWT, middleware, TOTP, MFA service, and manager-MFA policy code. Source anchors: `internal/auth/firebase.go`, `internal/auth/otp.go`, `internal/auth/jwt.go`, `internal/auth/middleware.go`, `internal/auth/totp.go`, `internal/auth/mfa_service.go`, `internal/auth/manager_mfa_policy_test.go`.
- Configuration validation requires explicit `AUTH_API_REPLICA_COUNT` and `AUTH_CACHE_MODE` in deployed environments; local auth cache is rejected when replica count is greater than one. Source anchor: `internal/config/validate.go` and `internal/config/staging_validate_test.go`.
- Request property scope is part of the authorization boundary. Source anchor: `internal/requestscope/` and `internal/auth/middleware.go`.
- The repository has explicit tests for OTP rate limiting, TOTP, MFA failure behavior, and auth-cache replica-mode constraints. Tests provide evidence of intended contracts, not proof of deployed configuration.

- The original uploaded archive omitted `.git` metadata. Verified directly on the live `div_dev` checkout (2026-12-29): Commit 1 `f1f0071` (`feat(skills): integrate 10x-team with sixth-sense`), Commit 2 `eda45e7` (`state(discovery): initialize project knowledge`), and Commit 3 `07cd5d6` (`state(discovery): reconcile baseline evidence and handoff`), with a clean working tree prior to Commit 4.

## Role-specific interpretation

[ROLE GUIDANCE] Portfolio lens: identify why this domain matters to the rent/property operations product, what existing investments already cover, the cost of failure, and which questions need business-owner confirmation. Do not turn observed code into a new strategy decision.

- [ROLE GUIDANCE] Verify the current middleware and request-scope code before changing property identity propagation; do not treat a caller-supplied property header as trusted authority.

## Unknowns and verification required

- [UNKNOWN] Live staging/prod Firebase project settings, app allowlists, provider console settings, MFA enrollment state, and replica topology are not proven by this source snapshot.

## Source anchors

- `internal/auth/`
- `internal/requestscope/`
- `internal/config/validate.go`
- `internal/config/staging_validate_test.go`

## Confirmation rule

Observed repository facts were verified against live `div_dev` source and accepted on 2026-12-29 (Commit 4). `[ROLE GUIDANCE]` and `[UNKNOWN]` operational items remain distinct and open. Acceptance of repository facts does not constitute architectural approval or release readiness; resolve any future disagreement by inspecting current source and recording an explicit update.
