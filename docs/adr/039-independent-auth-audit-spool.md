# ADR-039: Independent Durable Database-Backed Authentication Audit Spool

- **Status:** Proposed (draft for review — implementation not yet authorized)
- **Date:** 2026-12-31
- **Context Branch:** `div_dev`
- **Supersedes / Extends:** Local JSONL spool design referenced in [ADR-035](035-deployment-vps-managed-postgres.md) (file adapter retained for single-host/VPS deployments)
- **Canonical ADR Index:** `.10x/adrs/_index.md` (pointer only)

## Context & Problem Statement

Today, authentication audit durability relies on an append-only local JSONL file (`internal/api/auth_audit_durable.go`, `AUTH_AUDIT_SPOOL_PATH`) paired with a transactional receipt table in the primary PostgreSQL database (`migrations/170_auth_audit_spool_receipts.sql`: `public.auth_audit_spool_receipts`).

While this protocol prevents silent audit loss on a single host with a persistent local disk, it breaks down in cloud/multi-replica deployments (e.g., Render):

1. **Ephemeral filesystems:** Render Free services cannot attach persistent disks; local files vanish on restart or deploy.
2. **Single-instance disk constraint:** Render persistent disks mount to a single instance and disable zero-downtime deploys, blocking HA across multiple replicas.
3. **Unbounded memory/I/O rewrite:** `AuthAuditDurableOutbox` reloads the entire pending JSONL file into memory and rewrites the file after flushes.
4. **Weak startup validation:** `ValidateForRealDeployment()` checks that `AUTH_AUDIT_SPOOL_PATH` is absolute and outside temporary directories, but cannot prove the path is backed by a mounted persistent volume.

## Decision

Adopt an **independent durable database-backed authentication audit spool** as the target durability backend for `staging` and `production` (`AUTH_AUDIT_SPOOL_BACKEND=postgres`), while keeping the existing JSONL file adapter (`AUTH_AUDIT_SPOOL_BACKEND=file`) for single-VPS / local development.

The spool database **must be an independent PostgreSQL database/project** separate from the primary application database so a primary database outage does not simultaneously take down the fallback audit spool.

---

## 1. Storage Interface & Adapters

Introduce a backend-agnostic interface (preserving existing `auth.AuthAuditSpoolPreparer` semantics):

```go
type AuthAuditSpool interface {
    Prepare(ctx context.Context, ev postgres.AuthAuditEvent) (uuid.UUID, error)
    Enqueue(ctx context.Context, ev postgres.AuthAuditEvent) error
    Flush(ctx context.Context, store AuthAuditStore) (int, error)
    PendingCount(ctx context.Context) (int, error)
    Close() error
}
```

| Adapter | Selection Config | Intended Environment |
| --- | --- | --- |
| **Postgres (Target)** | `AUTH_AUDIT_SPOOL_BACKEND=postgres` + `AUTH_AUDIT_SPOOL_DATABASE_URL` | `staging`, `production`, multi-replica HA (Render) |
| **File (Legacy/Local)** | `AUTH_AUDIT_SPOOL_BACKEND=file` + `AUTH_AUDIT_SPOOL_PATH` | Local dev, single-host VPS with verified persistent mount |

**Startup validation rules (fail closed):**
- Exactly one backend must be selected in `staging` and `production`.
- Reject ambiguous configuration (both file path and spool DB URL set when backend is unspecified or mismatched).
- Reject `AUTH_AUDIT_SPOOL_DATABASE_URL` pointing to the same database/host/dbname as `DATABASE_URL`, `DATABASE_MAINT_URL`, `DATABASE_WORKER_URL`, or `DATABASE_PLATFORM_OPS_URL`.
- For `file` mode in deployed envs, verify the target path sits on an actual non-ephemeral mount (not just `filepath.IsAbs` / non-`/tmp`).

---

## 2. Event Preparation & Transactional Receipt Lifecycle

Preserve the existing savepoint + prepared-spool + receipt pattern (`internal/auth/atomic_audit.go`):

1. Inside the protected business transaction `tx`, create `SAVEPOINT auth_audit_insert`.
2. Attempt direct insert into `public.auth_audit_events`.
   - **Success:** `RELEASE SAVEPOINT` and return `onCommit` marking readiness healthy (`db`).
3. On direct insert failure:
   - `ROLLBACK TO SAVEPOINT auth_audit_insert` and `RELEASE SAVEPOINT`.
   - Call `spool.Prepare(ctx, ev)` **on the independent spool DB** (writing state = `prepared`, original `event_id`, `created_at`, encrypted payload).
   - If `Prepare` fails: record total audit loss telemetry, mark readiness degraded (`total_audit_loss`), and **fail the business transaction closed** (`ErrAtomicAuditUnavailable`).
   - If `Prepare` succeeds: insert `(event_id, event_type, created_at)` into `public.auth_audit_spool_receipts` **inside `tx`**.
   - If receipt insert fails: record receipt failure telemetry (not total loss) and **roll back `tx`**.
   - Only after `tx.Commit()` succeeds may `onCommit` mark readiness healthy (`spool_prepared`).

**Spool record states:**
`prepared` → `leased` → `acked` (or `orphaned_deleted` after primary-reachable confirmation) / `dead_letter` (after max retries/age).

---

## 3. At-Least-Once Delivery & Idempotent Persistence

- Delivery guarantee is **at-least-once** from spool to `public.auth_audit_events`.
- Every spool row retains the original client/domain **`event_id` (UUID)**.
- Replay writes to `public.auth_audit_events` use **`ON CONFLICT (id) DO NOTHING`** (idempotent insert keyed by `event_id`).
- Receipt cleanup in `public.auth_audit_spool_receipts` deletes by `event_id` (`DELETE FROM auth_audit_spool_receipts WHERE event_id = $1`) only after the audit event is durably persisted.

---

## 4. Concurrent Consumers, Leases, Fencing & Recovery

Multiple API/worker replicas may flush the spool concurrently. To guarantee safe coordination without duplicate work or lost events:

- **Schema fields (conceptual — migration separate):** `id` (UUID PK), `state`, `attempt_count`, `next_attempt_at`, `lease_owner`, `lease_token` (UUID), `lease_generation` (BIGINT), `lease_expires_at`, `last_error`, `created_at`, `updated_at`, `acked_at`.
- **Claiming:** `FOR UPDATE SKIP LOCKED` selecting bounded batches where `state IN ('prepared', 'leased')` and (`state = 'prepared' AND next_attempt_at <= NOW()` OR `state = 'leased' AND lease_expires_at <= NOW()`).
- **Fencing:** Every claim increments `lease_generation` and assigns a fresh `lease_token`.
- **Conditional Ack / Transition:** Acknowledgement, retry update, orphan deletion, and dead-letter transitions MUST include `WHERE id = $1 AND lease_token = $2 AND lease_generation = $3`. A slow worker whose lease expired gets `0` rows affected and cannot overwrite a newer worker's state.
- **Bounded pool:** Spool DB uses its own small connection pool isolated from app, maint, worker, and platform-ops pools.

---

## 5. Failure Window Matrix (Non-Negotiable Invariants)

Because the independent spool DB and the primary DB **cannot** share one ordinary PostgreSQL transaction, the following failure windows are handled explicitly:

| Failure Window | Required Behavior |
| --- | --- |
| **Spool write succeeds; business transaction rolls back** | Row stays `prepared` with no receipt in primary DB. Only **after** the grace window (e.g. `>= 60s`) **and** a **healthy, verified primary DB query** confirming `HasSpoolReceipt(event_id) == false` may the consumer mark/remove it as an orphan. |
| **Business transaction commits; process crashes before ack** | Spool row remains `prepared` (or `leased` until lease expiry). Surviving/restarted consumer finds the matching receipt in `auth_audit_spool_receipts` and replays `ev` with its original `event_id`. |
| **Primary DB unavailable** | Retain event in `prepared`/`retry` state with bounded backoff. **Never** interpret a failed/unavailable receipt check as "missing receipt" and **never** run orphan cleanup while primary DB is unreachable or degraded. |
| **Audit insert succeeds; spool acknowledgement fails** | Spool lease expires and another consumer retries with the **original `event_id`**. Primary insert is idempotent (`ON CONFLICT DO NOTHING`), receipt is deleted idempotently, and spool ack completes. |
| **Lease expires during delivery** | New consumer claims row with incremented `lease_generation` + new `lease_token`. Idempotent audit insert prevents duplicate ledger records; fenced ack prevents stale worker from corrupting state. |

> **Hard Safety Rule:** Orphan deletion MUST require an explicit, error-free `(exists=false, err=nil)` response from a healthy primary DB after `orphan_grace`. Any DB error, timeout, or circuit-open state aborts orphan cleanup immediately and retains the event.

---

## 6. Retry Scheduling, Dead-Letter Handling & Retention

- **Retry policy:** Exponential backoff with jitter (e.g., `5s → 10s → 20s → ...` capped at `15m`) for transient primary DB errors.
- **Dead-letter:** Only permanent, non-transient serialization/schema errors (or exceeding explicit operator-configured max age, never mere primary DB downtime!) move a row to `dead_letter` with full error metadata and alert firing.
- **Retention:**
  - `acked` rows retained briefly (e.g., 7 days) for reconciliation audit, then pruned in bounded batches.
  - `orphaned_deleted` / `dead_letter` metadata retained longer (e.g., 30 days) for incident review before scheduled purge.
  - Never allow unbounded growth without alerting (see Section 8).

---

## 7. Payload Encryption, Redaction & Access Control

- **Encryption at rest:** Reuse AES-256-GCM envelope encryption for spool payload bytes using a **dedicated key** (distinct from `JWT_SECRET`, `TOTP_ENCRYPTION_KEY`, and `KYC_DOC_CRYPTO_KEY`) with versioned key ID for rotation.
- **Redaction before prepare:** Never persist raw OTPs, passwords, refresh/access tokens, Firebase ID tokens, raw phone numbers, or raw email addresses in spool payloads (use hashed/masked identifiers consistent with `auth_audit_events`).
- **Least-privilege access:**
  - Dedicated spool login role (`pgapp_audit_spool_writer`) granted only `SELECT, INSERT, UPDATE, DELETE` on the spool table; `NOSUPERUSER`, `NOBYPASSRLS`, no DDL rights.
  - TLS required (`sslmode=require` or stricter) on all spool DB connections.

---

## 8. Metrics, Backlog Alerts & Operational Recovery

Export Prometheus metrics (protected by `METRICS_SECRET` on `/metrics`):
- `auth_audit_spool_pending_count{backend}` (gauge)
- `auth_audit_spool_oldest_age_seconds{backend}` (gauge)
- `auth_audit_spool_dead_letter_count{backend}` (gauge)
- `auth_audit_spool_prepare_total{outcome}` (counter: `ok`, `error`)
- `auth_audit_spool_flush_total{outcome}` (counter: `acked`, `orphan_dropped`, `retry`, `dead_letter`, `fencing_conflict`)
- `auth_audit_spool_receipt_check_errors_total` (counter)

**Recommended alert thresholds:**
- `pending_count > 100` for 5m (warn) / `> 1000` (page)
- `oldest_age_seconds > 300` while primary DB is healthy (warn) / `> 1800` (page)
- `dead_letter_count > 0` (page)
- Any `auth_audit_spool_prepare_total{outcome="error"}` spike (page — protected auth ops are failing closed)

**Operational recovery:** Replay/requeue dead-letter rows strictly through an audited admin command/tool (resetting `state = 'prepared'`, `next_attempt_at = NOW()`, preserving audit trail) — never manual ad-hoc deletes.

---

## 9. Migration from Existing JSONL Files (Zero Event Loss)

1. Deploy code supporting **dual-mode config** (`file` and `postgres`), keeping existing single-instance `file` mode unchanged.
2. Provision the independent spool Neon project/database in **Singapore** (`aws-ap-southeast-1`) with least-privilege `pgapp_audit_spool_writer` role.
3. For any existing host with a non-empty JSONL spool:
   - Run a one-time idempotent import CLI reading every JSONL line and upserting into the Postgres spool table keyed by original `event_id` (`ON CONFLICT (id) DO NOTHING`).
   - Verify `imported_count == jsonl_valid_count` and check `pending_count` matches.
4. Switch `AUTH_AUDIT_SPOOL_BACKEND=postgres` and restart/deploy.
5. Verify flush drains all imported events into `public.auth_audit_events` and deletes corresponding `auth_audit_spool_receipts`.
6. Retain the old JSONL file read-only as a backup archive until post-cutover verification window closes, then remove.

---

## 10. Backup, RPO & Disaster-Recovery Requirements

- **Point-in-Time Recovery (PITR):** Enable continuous WAL archiving / Neon history retention (≥ 24h in staging, ≥ 7d in production) on the independent spool database.
- **RPO:** Target **RPO ≤ 1 minute** (synchronous commit on the spool DB ensures every `Prepare()` that returned `nil` is durable on primary spool storage before business `tx.Commit()`).
- **RTO:** Target **RTO ≤ 15 minutes** for spool DB restoration/failover.
- **Outage posture:** If the **spool DB** is unavailable while **primary DB** is healthy, direct `auth_audit_events` inserts continue normally; only fallback-path transactions fail closed (`ErrAtomicAuditUnavailable`). If **both** primary and spool DBs are unavailable, protected auth operations fail closed — zero silent audit loss.

---

## Rejected Alternatives

| Alternative | Why Rejected |
| --- | --- |
| **Render persistent disk + JSONL file** | Restricts service to 1 instance, disables zero-downtime deploys, and keeps full-backlog memory/rewrite cost. Acceptable only as a temporary single-instance staging compromise. |
| **Spool table inside the primary Neon DB** | Defeats the entire purpose of fallback durability: a primary DB outage takes down both `auth_audit_events` and the spool simultaneously. |
| **In-memory queue only** | Loses committed auth audit events on process crash, OOM, or rolling deploy restart. |
| **Best-effort / drop-on-failure audit logging** | Violates security auditability and fails closed requirements. |

---

## Crisis Exercise (Acceptance Scenario)

Two Singapore API replicas enqueue authentication events while the **primary database becomes unavailable** and the **independent spool remains available**:
1. Replica A writes event `E1` to the spool DB; primary DB returns connection errors.
   - `E1` remains in `prepared`/`retry` state. Orphan cleanup **does not run** because primary DB is unhealthy.
2. Primary DB recovers. Consumer on Replica A inserts `E1` into `public.auth_audit_events` and then **loses its lease** before sending the spool ack.
3. Consumer on Replica B claims `E1` with `lease_generation = N+1` and fresh `lease_token`.
4. Replica B retries inserting `E1` (`ON CONFLICT (id) DO NOTHING` → 0 duplicate ledger rows), deletes the receipt idempotently, and acknowledges `E1` with its valid fence.
5. If Replica A wakes up and attempts a stale ack with `lease_generation = N`, it receives `0` rows affected and logs a fencing conflict metric without corrupting state.

## Acceptance Criteria (Before Implementation Approval)

- [ ] ADR reviewed and approved by owner.
- [ ] Separate spool database/project provisioned in Singapore (`aws-ap-southeast-1`).
- [ ] Dedicated migration & encryption-key rotation design reviewed.
- [ ] Unit + integration tests covering all 5 failure windows, fenced-lease expiry, orphan-safety during primary DB outage, idempotent replay, redaction, and JSONL import.
- [ ] Remaining Gate 1 checks closed (bootstrap pool-failure/cleanup integration test + Linux CI `-race`).
