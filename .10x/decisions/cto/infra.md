# Infra — Cto Discovery

**Evidence status:** Accepted repository baseline (2026-12-29, verified on `div_dev` at `07cd5d6`). Repository facts accepted; `[ROLE GUIDANCE]` and `[UNKNOWN]` operational items remain distinct and open. Acceptance of repository facts does not constitute architectural approval or release readiness.

## Domain summary

The repository contains a Go API/service, PostgreSQL migrations, background job binaries, CI/deploy workflows, and systemd scheduling artifacts. Checked-in deployment artifacts do not prove the live topology.

## Observed evidence

- The README describes Phase 1 as a standalone Go API with Neon PostgreSQL; the production design serves the API and embedded React PWA from one HTTPS origin behind Cloudflare Tunnel because refresh-cookie and browser checks assume same-origin behavior. Source anchor: `README.md`.
- `internal/app/bootstrap.go` is the application composition root. `cmd/` contains the HTTP server, migration utility, and multiple scheduled/background job commands listed in the root README.
- CI uses a PostgreSQL 17 `pgvector/pgvector:pg17` service, applies migrations, and runs Go tests including race coverage and fuzz jobs. Source anchor: `.github/workflows/ci.yml`.
- `deploy/systemd/` contains service/timer units and backup scripts. Its README describes systemd timers but also states that billing-cycle/reminder GitHub Actions cron remains the scheduler until systemd is installed and a repository variable changes.
- There are 37 canonical ADR documents, 001–037, indexed in `docs/adr/README.md`. ADR-017, ADR-020, ADR-022, ADR-026, ADR-030, and ADR-035 are especially relevant to database/replica, pools, deployment, test isolation, worker DB role, and deployment target decisions.
- The migration archive contains SQL files through prefix 195. `internal/postgres/migration_gate07_test.go` explicitly allows the historical duplicate prefix 170 for `170_auth_audit_spool_receipts.sql` and `170_mfa_bootstrap_canonical_identity.sql`.

- The original uploaded archive omitted `.git` metadata. Verified directly on the live `div_dev` checkout (2026-12-29): Commit 1 `f1f0071` (`feat(skills): integrate 10x-team with sixth-sense`), Commit 2 `eda45e7` (`state(discovery): initialize project knowledge`), and Commit 3 `07cd5d6` (`state(discovery): reconcile baseline evidence and handoff`), with a clean working tree prior to Commit 4.
- `go.mod` declares Go `1.26.12`; CI configures `actions/setup-go` with `go-version-file: go.mod`. On the local developer workstation, `go version` verifies `go version go1.26.12 windows/amd64` (environment scope: local Windows developer host only; exact CI runner and production build host binaries remain `[UNKNOWN]`). Source anchors: `go.mod` and `.github/workflows/ci.yml`.

## Role-specific interpretation

[ROLE GUIDANCE] Portfolio lens: identify why this domain matters to the rent/property operations product, what existing investments already cover, the cost of failure, and which questions need business-owner confirmation. Do not turn observed code into a new strategy decision.

- [ROLE GUIDANCE] Treat checked-in scheduler declarations as intent only; verify the installed host timers and active repository variables before relying on live scheduler ownership.
- [ROLE GUIDANCE] Do not rename historical migrations to resolve the duplicated prefix.
- [ROLE GUIDANCE] Before an operational change, reconcile the conditional systemd/GitHub Actions scheduling narrative against the actual host and repository variables.
- [ROLE GUIDANCE] Verify the local Go binary with `go version` and the exact runner version from the relevant CI log.

## Unknowns and verification required

- [UNKNOWN] Live HA topology, GSLB/load-balancer configuration, replica count, failover behavior, Cloudflare Tunnel health, and systemd installation state are not established by repository artifacts.

- [UNKNOWN] The installed Go toolchain in the live `div_dev` checkout and the exact Go version used by a particular CI run have not been independently sampled.

## Source anchors

- `README.md`
- `go.mod`
- `.github/workflows/ci.yml`
- `.github/workflows/deploy.yml`
- `internal/app/bootstrap.go`
- `cmd/`
- `deploy/systemd/README.md`
- `deploy/systemd/`
- `docs/adr/README.md`
- `internal/postgres/migration_gate07_test.go`
- `migrations/`

## Confirmation rule

Observed repository facts were verified against live `div_dev` source and accepted on 2026-12-29 (Commit 4). `[ROLE GUIDANCE]` and `[UNKNOWN]` operational items remain distinct and open. Acceptance of repository facts does not constitute architectural approval or release readiness; resolve any future disagreement by inspecting current source and recording an explicit update.
