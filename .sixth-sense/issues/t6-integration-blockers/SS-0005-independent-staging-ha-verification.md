---
id: SS-0005
type: task
wave: 0
wave_slot: null
category: infrastructure
status: blocked
priority: P0
blocked_by: []
claimed_by: null
mode: HITL
parent: null
created_at: "2026-12-30T06:58:00Z"
updated_at: "2026-12-30T06:59:30Z"
---

# Complete independent staging HA verification before lifting Production HOLD

## Problem and impact
All T6 verification so far ran against local disposable PostgreSQL 17.4 instances or single-runner GitHub Actions Postgres containers. Those tests prove database-level invariants and single-process/dual-pool logic, **not** production multi-replica availability behind a real load balancer, failover behavior, or staging-scale migration timing. Production deployment of Bulk Mark-Paid therefore remains on **HOLD**.

## Evidence
- PR #3 (`5052363`): `#19` online DDL test uses direct SQL writers on a 25,000-row synthetic table, not production `BulkCashService.Confirm` at live staging scale.
- `.10x/` operational discovery baselines keep live replica topology, failover, load balancing, and Cloudflare Tunnel health marked `[UNKNOWN]`.
- Legacy ticket `R.Q` (staging cutover) previously noted staging infrastructure was not provisioned.
- Triage candidate: `TRIAGE-20261230-005` (direct owner-authorized capture).

## Acceptance criteria
- [ ] AC-01: Two independent application replicas run behind the real staging load balancer against the staging PostgreSQL database.
- [ ] AC-02: Confirm retries with the same `Idempotency-Key` routed across Replica A → Replica B return identical responses with exactly one durable payment, allocation set, event, and outbox record.
- [ ] AC-03: Migrations `196` → `197` (`-- migrate:no-transaction`) → `198` execute cleanly over unpooled `DIRECT_URL` / `DATABASE_URL_UNPOOLED` against a staging clone sized to live `payments` row count, with recorded duration and zero prolonged lock stalls.
- [ ] AC-04: Replica failover / restart during in-flight Confirm leaves OTP unused on rollback and recovers pending `ledger_outbox_events` and `outbox_events` via the durable dispatcher.
- [ ] AC-05: Independent sign-off report is recorded before any request to lift Production **HOLD**.

## Test plan
- `AC-01`..`AC-04` → Staging runbook execution with captured HTTP logs, SQL row-count conservation queries, `EXPLAIN`/timing output, and dispatcher recovery evidence.
- `AC-05` → Written sign-off artifact reviewed by project owner.

## Constraints
- Scope included: staging environment verification and evidence capture only.
- Scope excluded: production credentials, production migrations, production deployment, or merging T7 (`650c0fd`).
- Database requirement: isolated staging PostgreSQL database (never production).
- External side effects: staging deployment/execution (requires separate explicit authorization).

## Decision history
- `2026-12-30`: Recorded as `P0` release-gate blocker (`blocked` until `SS-0001`–`SS-0003` close and staging infrastructure is authorized). Production remains **HOLD**.
- `2026-12-30`: Corrected artificial dependency edges: set `blocked_by: []`. Staging HA remains `blocked` on its real prerequisites (provisioned two-replica staging environment, deployable build, load-balancer access, and staging PostgreSQL failover observability), not on `SS-0002` (frontend CI credential) or `SS-0003` (Gitleaks workflow).
