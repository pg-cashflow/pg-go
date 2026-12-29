# Infra — Cto Discovery

**Evidence status:** `[DISCOVERED]` — reverse-engineered from the supplied repository snapshot; not yet user-confirmed.

## Domain summary

The repository contains a Go API/service, PostgreSQL migrations, background job binaries, CI/deploy workflows, and systemd scheduling artifacts. Checked-in deployment artifacts do not prove the live topology.

## Observed evidence

- [DISCOVERED] The README describes Phase 1 as a standalone Go API with Neon PostgreSQL; the production design serves the API and embedded React PWA from one HTTPS origin behind Cloudflare Tunnel because refresh-cookie and browser checks assume same-origin behavior. Source anchor: `README.md`.
- [DISCOVERED] `internal/app/bootstrap.go` is the application composition root. `cmd/` contains the HTTP server, migration utility, and multiple scheduled/background job commands listed in the root README.
- [DISCOVERED] CI uses a PostgreSQL 17 `pgvector/pgvector:pg17` service, applies migrations, and runs Go tests including race coverage and fuzz jobs. Source anchor: `.github/workflows/ci.yml`.
- [DISCOVERED] `deploy/systemd/` contains service/timer units and backup scripts. Its README describes systemd timers but also states that billing-cycle/reminder GitHub Actions cron remains the scheduler until systemd is installed and a repository variable changes. Treat live scheduler ownership as unverified.
- [DISCOVERED] There are 37 canonical ADR documents, 001–037, indexed in `docs/adr/README.md`. ADR-017, ADR-020, ADR-022, ADR-026, ADR-030, and ADR-035 are especially relevant to database/replica, pools, deployment, test isolation, worker DB role, and deployment target decisions.
- [DISCOVERED] The migration archive contains SQL files through prefix 195. `internal/postgres/migration_gate07_test.go` explicitly allows the historical duplicate prefix 170 for `170_auth_audit_spool_receipts.sql` and `170_mfa_bootstrap_canonical_identity.sql`; do not rename historical migrations.

## Role-specific interpretation

[DISCOVERED] Portfolio lens: identify why this domain matters to the rent/property operations product, what existing investments already cover, the cost of failure, and which questions need business-owner confirmation. Do not turn observed code into a new strategy decision.

## Unknowns and verification required

- [DISCOVERED] The supplied ZIP has no `.git` directory; branch name, HEAD, full commit history, and working-tree cleanliness cannot be verified.
- [DISCOVERED] No live HA topology, GSLB, load balancer, replica count, failover behavior, Cloudflare Tunnel health, systemd installation state, or management-to-gateway sync status is proven by the archive. Do not infer these from ADRs or templates.
- [DISCOVERED] The systemd scheduling document has a potentially stale/conditional deployment narrative; reconcile it against the actual host and CI variables before any operational change.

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
