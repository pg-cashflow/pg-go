# Phased Scaling Playbook (0 → 100 → 10,000+ Users)

**Effective:** 2026-12-20  
**Related ADR:** [ADR-035](../adr/035-deployment-vps-managed-postgres.md)

## Principle

Build shared-state foundations from day one without paying for idle infrastructure in Year 1. Do **not** scale on user count alone — scale strictly on measured resource and SLA triggers.

## Year 1 Baseline (0–100 Users)

- **Edge:** Cloudflare (DNS, TLS/tunnel, edge protection)
- **Compute:** 1 Linux VPS (1 vCPU / 2 GB RAM) running `cmd/server` and 12 systemd timers (`deploy/systemd/install.sh`: 11 app jobs + `pg-backup`)
- **Database:** Managed Neon PostgreSQL (production + staging branches) with separate roles: `pgapp_app`, `pgapp_maint`, `pgapp_worker`
- **Shared state in PostgreSQL:** rate limits (`rate_limit_bucket`), job leases, and transactional outboxes
- **Not provisioned yet:** standby VPS, Redis, self-managed PgBouncer, Cloud Run / Cloud Scheduler

### Internal Reliability Objectives (Year 1)

| Metric | Target |
|---|---|
| Monthly API availability | 99.5% (~3.6 h/month allowance; pilot objective, not a customer SLA) |
| VPS failure recovery (RTO) | ≤ 4 hours |
| Database recovery (RPO) | Neon PITR window (verify actual plan) |
| Independent encrypted backups | Daily minimum to R2 via `deploy/systemd/backup-db.sh` |
| Restore drill | Monthly via `scripts/restore-test.sh` (`.dump.age`, `.dump`, `.sql.gz`, `.sql`) |
| Payment ledger integrity | 100% double-entry invariant enforcement |

## Metric-Triggered Scaling Order

| Step | Trigger | Action | Precondition / Guardrail |
|---|---|---|---|
| 1 | VPS CPU > 70% for 15 min or RAM saturation | Resize VPS vertically | Cheapest immediate step |
| 2 | Background jobs delay API requests or backlog breaches SLA | Move worker binaries to a dedicated worker host | Verify distributed claiming before running duplicate embedded loops in `cmd/server/main.go` |
| 3 | API server-side p95 > 300 ms, or 99.9%+ availability required | Add API replica 2 behind load balancer | Set `AUTH_API_REPLICA_COUNT=2` and `AUTH_CACHE_MODE=disabled` (`internal/config/validate.go:315-328`); ensure all rate limits are PG-backed |
| 4 | DB connections > 70% of budget or pool waits p95 > 50 ms | Tune connection pools and enable provider pooling / PgBouncer | Keep migrations on direct unpooled URL |
| 5 | Measured caching bottleneck after SQL/index tuning | Evaluate Redis | Never add Redis speculatively |

## Immediate Alerts

- **5xx error rate > 1% for 5 min:** investigate immediately.
- **Any ledger invariant failure:** halt affected payout/settlement batch and escalate.
