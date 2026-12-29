# Infra — Cto Discovery

**Evidence status:** `[DISCOVERED]` — reverse-engineered from the supplied repository snapshot; not yet user-confirmed.

## Domain summary

The repository contains a Go API/service, PostgreSQL migrations, background job binaries, CI/deploy workflows, and systemd scheduling artifacts. Checked-in deployment artifacts do not prove the live topology.

## Observed evidence

- [DISCOVERED] The README describes Phase 1 as a standalone Go API with Neon PostgreSQL; the production design serves the API and embedded React PWA from one HTTPS origin behind Cloudflare Tunnel because refresh-cookie and browser checks assume same-origin behavior. Source anchor: `README.md`.
- [DISCOVERED] `internal/app/bootstrap.go` is the application composition root. `cmd/` contains the HTTP server, migration utility, and multiple scheduled/background job commands listed in the root README.
- [DISCOVERED] CI uses a PostgreSQL 17 `pgvector/pgvector:pg17` service, applies migrations, and runs Go tests including race coverage and fuzz jobs. Source anchor: `.github/workflows/ci.yml`.
- [DISCOVERED] `deploy/systemd/` contains service/timer units and backup scripts. Its README describes systemd timers but also states that billing-cycle/reminder GitHub Actions cron remains the scheduler until systemd is installed and a repository variable changes.
- [DISCOVERED] There are 37 canonical ADR documents, 001–037, indexed in `docs/adr/README.md`. ADR-017, ADR-020, ADR-022, ADR-026, ADR-030, and ADR-035 are especially relevant to database/replica, pools, deployment, test isolation, worker DB role, and deployment target decisions.
- [DISCOVERED] The migration archive contains SQL files through prefix 195. `internal/postgres/migration_gate07_test.go` explicitly allows the historical duplicate prefix 170 for `170_auth_audit_spool_receipts.sql` and `170_mfa_bootstrap_canonical_identity.sql`.

- [DISCOVERED] The original uploaded archive omitted `.git` metadata. Later user-provided terminal output dated 2026-12-29 reports the live `div_dev` checkout at Commit 1 `f1f0071` and Commit 2 `eda45e7`, with a clean working tree immediately after Commit 2. This terminal evidence was not independently re-run inside the archive environment; recheck the actual checkout before staging Commit 3.
- [DISCOVERED] `go.mod` declares Go `1.26.12`; CI configures `actions/setup-go` with `go-version-file: go.mod`. This establishes the module/CI version input, not the Go binary currently installed in the live developer checkout. Source anchors: `go.mod` and `.github/workflows/ci.yml`.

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

The user must confirm or correct these observations before `[DISCOVERED]` is removed. Any disagreement is resolved by inspecting current source and recording the correction; do not silently overwrite the historical discovery note.
