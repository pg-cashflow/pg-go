# ADR-035: Production Deployment (VPS + Managed PostgreSQL)

**Status:** Accepted  
**Date:** 2026-10-14  
**Deciders:** Divakar  
**Builds on:** ADR-030 (job DB role), [`deploy/systemd/`](../../deploy/systemd/)

## Context

The repo ships a modular monolith (`cmd/server`) and twelve systemd timer jobs (eleven scheduled app jobs plus `pg-backup`) defined in `deploy/systemd/install.sh`. There is no container runtime in the tree. The ledger database must support backup and point-in-time recovery. A solo builder runs 20+ hours per week on this program.

## Decision

1. **PostgreSQL:** managed service (Neon or RDS) with PITR enabled for production and staging branches.
2. **Compute:** one small Linux VPS (Ubuntu, starting at 1 vCPU / 2 GB RAM) runs `cmd/server` and systemd timers from `deploy/systemd/`.
3. **Edge:** Cloudflare provides DNS, TLS/tunnel, and edge protection.
4. **Secrets:** three connection URLs in production — `DATABASE_URL` (`pgapp_app`), `DATABASE_MAINT_URL` (`pgapp_maint`), `DATABASE_WORKER_URL` (`pgapp_worker`) per ADR-030.
5. **Shared state in PostgreSQL:** rate limits, job leases, and outboxes stay in PostgreSQL. Do not add Redis or self-managed PgBouncer until measurements justify them.

Cloud Run, Cloud Scheduler, Redis, and standby VPS instances are **out of scope** for Year 1 (0–100 users) until measured thresholds force a split.

## Year 1 Availability & Recovery Objectives

Controlled best-effort availability (internal pilot targets, not a customer SLA):

| Metric | Year 1 Target |
|---|---|
| Monthly API availability | 99.5% (~3.6 h/month allowance) |
| VPS failure recovery (RTO) | ≤ 4 hours |
| Database recovery (RPO) | Neon PITR window (verify actual plan) |
| Independent encrypted backups | Daily minimum to R2 via `deploy/systemd/backup-db.sh` |
| Restore drill | Monthly via `scripts/restore-test.sh` (supports `.dump.age`, `.dump`, `.sql.gz`, `.sql`) |
| Payment ledger integrity | 100% double-entry invariant enforcement |

## Metric-Triggered Scaling Order

Do not scale on user count alone. Scale in this order:

1. **VPS CPU > 70% for 15 min / RAM saturation:** resize VPS vertically.
2. **Background jobs delay API requests or backlog breaches SLA:** separate worker binaries onto a dedicated worker host (verify distributed claiming before running duplicate loops).
3. **Sustained API capacity pressure (p95 > 300 ms server-side, or 99.9%+ availability requirement):** add API replica 2 with `AUTH_API_REPLICA_COUNT=2` and `AUTH_CACHE_MODE=disabled` (`internal/config/validate.go:315-328`).
4. **DB connections > 70% of budget or pool waits p95 > 50 ms:** tune pools and enable provider pooling / PgBouncer; keep migrations on the direct unpooled URL.
5. **Measured caching bottleneck after SQL/index tuning:** evaluate Redis.

## Consequences

- **Easier:** matches existing deploy artifacts; Track Q staging unblocks after VPS + staging DB exist.
- **Harder:** horizontal scale requires revisiting this ADR; jobs and API share one host initially.
- **Development:** local `cmd/server` against Neon is valid before VPS exists; production timers require the VPS.

## Action items

1. Provision VPS and install systemd units (`deploy/systemd/install.sh`).
2. Keep [`docs/runbooks/deploy_and_jobs.md`](../runbooks/deploy_and_jobs.md) as the operator runbook (failover drill references TEST_READINESS_SPEC RPO/RTO).
