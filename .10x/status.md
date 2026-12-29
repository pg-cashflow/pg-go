# 10x-Team Project Status — pg-go

**As of:** 2026-12-29
**Phase:** Phase 4 Slice T3 Complete — Paused Awaiting Authorization for T4 (`bulk-mark-paid`)
**Active Feature:** `bulk-mark-paid` ([spec](specs/2026-12-29-bulk-mark-paid-design.md) · [ADR-038](../docs/adr/038-bulk-mark-paid-atomic-batch.md))
**Release status:** HOLD
**Execution status:** Phase 4 Slices **T1** (`2395661`), **T2** (`4c7e08c`, `933db47`), and **T3** (`6e25436`, `c641600`, `6e85682` + amended T3 verification-gap follow-up commit) complete and verified with `-count=2` repeatability on the same disposable local PG 17.4 DB (`REQUIRE_DB=1`): Gap 1 both C8 quarantine call sites (`intent_repo.go:328` initial inspection deterministic `pg_stat_activity`/`pg_blocking_pids(pid)` lock-wait proof + `SKIP LOCKED` + initial `LIMIT 1` negative check FAIL; `intent_repo.go:500` post-supersession independent-ID MVCC `xmin` + `xmax = pg_current_xact_id()::xid` 2/2 proof + post-supersession `LIMIT 1` negative check FAIL) + production crisis concurrency PASS; Gap 2 extracted `runDailyCleanup(ctx, bg)` fenced lease, two-replica contention, pre-/post-lease cancellation, recovery, 6-case retention matrix, and isolated SQLSTATE `23503` (`fk_payments_bulk_batch`) proof on eligible >90d expired batch PASS (`internal/app` `-count=2` `1.270s`); Gap 3 role-accurate `EXPLAIN (ANALYZE, BUFFERS)` under `pgapp_maint` and `pgapp_app` with unique `runID` fixtures and safeguarded transactional `t.Cleanup` (`-count=2` PASS, zero new migrations/indexes). **PAUSED — T4–T6 remain unauthorized pending user review of T3.**

## Scope completed

- 10x-Team umbrella skill and twelve on-demand role references are integrated under `.agents/skills/10x-team/`.
- Sixth Sense routing is integrated in `AGENTS.md` and `.agents/skills/using-sixth-sense/SKILL.md`; Sixth Sense remains the TDD, implementation, review, and verification engine.
- All twelve role decision folders have `_index.md` files.
- Six discovery domains (`auth`, `finance-ledger`, `payments`, `kyc`, `search`, `infra`) have source-verified, user-accepted repository baselines across the six discovery roles (`cto`, `architect`, `staff-engineer`, `dba`, `devops`, `sde`).
- `.10x/adrs/_index.md` points to `docs/adr/` as the sole canonical ADR repository.
- C1–C5 evidence corrections were committed in Commit 3 (`07cd5d6`), and all 36 domain baselines were source-verified and accepted in Commit 4.

## Evidence label contract

- Plain observed statements under `## Observed evidence` (and accepted KYC ADR history) represent source-verified, user-accepted repository facts as of `div_dev` Commit 3 (`07cd5d6`). Acceptance records what the repository contains; it does not approve historical architecture or release readiness.
- `[DISCOVERED]` is reserved for future reverse-engineered observations that have not yet been user-confirmed.
- `[ROLE GUIDANCE]` means role-specific recommendations, constraints, or review lenses. It is not a claim about repository state.
- `[UNKNOWN]` means repository evidence does not establish the fact; runtime, provider, account, host, or operator evidence is still required.

## Repository observations (accepted)

- `go.mod` declares Go `1.26.12`; `.github/workflows/ci.yml` configures `actions/setup-go` from `go-version-file: go.mod`. On the local developer workstation, `go version` verifies `go version go1.26.12 windows/amd64` (environment scope: local Windows developer host only; exact CI runner and production build host binaries remain `[UNKNOWN]`).
- The module declares Gin `1.12.0` and pgx/v5 `5.10.0`; PostgreSQL/Neon is the configured persistence platform described by repository documentation.
- The repository describes `pg-go` as a Go modular service with a separate `pg-react` Phase 2 repository.
- The canonical ADR directory contains 37 numbered ADR bodies, `001` through `037`.
- The migration directory contains 196 SQL files with numeric prefixes through `195`. Prefix `170` is duplicated for two historical files and is explicitly allowlisted by `internal/postgres/migration_gate07_test.go`.
- CI configures a PostgreSQL 17 pgvector service and runs migration/test/security workflows. CI configuration does not prove production availability or topology.
- Deployment documentation describes systemd services/timers and retains a conditional GitHub Actions cron path until systemd is installed and the repository variable is changed. Actual live scheduler ownership remains `[UNKNOWN]`.

## Git evidence and provenance

- The original uploaded ZIP snapshot omitted `.git` metadata, so initial archive-only analysis could not establish branch, HEAD, history, or working-tree status.
- Verified directly on the live `div_dev` checkout (2026-12-29):
  - Commit 1: `f1f0071` — `feat(skills): integrate 10x-team with sixth-sense` (15 files)
  - Commit 2: `eda45e7` — `state(discovery): initialize project knowledge` (53 files, `.10x/` only)
  - Commit 3: `07cd5d6` — `state(discovery): reconcile baseline evidence and handoff` (39 files, `.10x/` only)
  - Commit 4: `state(discovery): accept verified repository baseline` (`.10x/` only)
- All commits are local-only on `div_dev`; no push or deployment has occurred.

## Known documentation discrepancy (open maintenance item)

- Severity: Documentation inconsistency; Status: Open, remediation deferred; Canonical source: `docs/adr/README.md`.
- The current ADR-004 body says it is superseded by ADR-005. The ADR-005 body says it supersedes ADR-004 where they conflict.
- `docs/adr/README.md` still lists ADR-004 as Accepted, and its Former ID table reuses `ADR-005` for an older owner-payment-proof/OCR item. This is recorded in the six KYC domain baselines and `.10x/adrs/_index.md`. `docs/adr/` is intentionally untouched.

## Open operational unknowns (`[UNKNOWN]`)

- Exact Go binary used by a specific CI runner or production build host (local Windows workstation verified as `go1.26.12 windows/amd64`; verify CI via a live CI run log).
- Live staging/production HA topology, replica/failover behavior, load-balancer/GSLB configuration, and Cloudflare Tunnel health.
- Installed systemd timers versus active GitHub Actions cron/scheduler variables (`SYSTEMD_SCHEDULER`).
- Live database roles/grants, provider console configuration, webhook delivery health, secrets, and production runtime state.
- Current live reconciliation, backup/restore, and operational SLO evidence.

No live production or staging verification was performed as part of this repository discovery.

## Gate to next phase

**Discovery baseline accepted.** Incoming tasks now follow the routing policy in `AGENTS.md` (Sixth Sense directly for bugs and small well-defined changes; 10x-Team Phase 0 Brainstorming for new features, strategy, or architectural changes). Keep production release status on **HOLD** and keep all `[UNKNOWN]` operational items open until live evidence is gathered.
