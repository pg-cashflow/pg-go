# ADR-039: Independent Durable Database-Backed Authentication Audit Spool

- **Status:** Accepted (rev 7 finalized — `prepared_receipt_hold` manual-review hold added; architecture direction approved, implementation **not yet authorized**)
- **Date:** 2026-12-31
- **Context Branch:** `div_dev`
- **Extends:** Local JSONL spool design referenced in [ADR-035](035-deployment-vps-managed-postgres.md) (file adapter retained for local dev / single-host VPS)
- **Canonical ADR Index:** `.10x/adrs/_index.md` (pointer only — update upon approval)

## Context & Problem Statement

Today, authentication audit durability relies on an append-only local JSONL file (`internal/api/auth_audit_durable.go`, `AUTH_AUDIT_SPOOL_PATH`) paired with a transactional receipt table in the primary PostgreSQL database (`migrations/170_auth_audit_spool_receipts.sql`: `public.auth_audit_spool_receipts`).

While workable on a single host with a verified persistent local disk, this design fails in cloud/multi-replica deployments (e.g., Render):

1. **Ephemeral filesystems:** Render Free services cannot attach persistent disks; local files disappear on restart or deploy.
2. **Single-instance disk constraint:** Render persistent disks mount to one instance and disable zero-downtime deploys, preventing HA.
3. **Unbounded memory/I/O rewrite:** `AuthAuditDurableOutbox` reloads all pending JSONL events into memory, holds its mutex during flush, and rewrites the file after flushes.
4. **Weak startup validation:** `ValidateForRealDeployment()` checks absolute/non-`/tmp` paths but cannot prove the path is backed by a persistent mount.
5. **Silent receipt-cleanup failures:** `internal/api/auth_audit_durable.go:334-336` discards `DeleteSpoolReceipt` errors (`_ = ...`).

## Decision

Adopt an **independent durable database-backed authentication audit spool** as the target durability backend for `staging` and `production` (`AUTH_AUDIT_SPOOL_BACKEND=postgres`), retaining the existing JSONL adapter (`AUTH_AUDIT_SPOOL_BACKEND=file`) for local development and single-VPS deployments with verified persistent storage.

The spool database **must occupy a single authoritative, independent project/cluster failure domain** separate from the primary database.
- **No active-active dual-write:** Sending traffic through GSLB to two independently writable spool databases creates divergent audit streams and is prohibited.
- **Regional failure limitation:** A separate Neon project in Singapore isolates project-level, compute, credential, and schema failures, but does **not** survive a complete AWS Singapore regional outage; cross-region DR requires explicit external backup/replication.

### Initial-Release Boundary (P0)

**Automatic orphan classification and automatic orphan deletion are DISABLED in the first implementation.**
- Receipt-less `prepared` events that are not present in `public.auth_audit_events` remain **quarantined/retained** for manual reconciliation.
- No `pgapp_audit_spool_orphan_verifier` role, no `mark_spool_orphan_candidate(...)` function, and no `finalize_spool_orphan(...)` function are created in the first release.
- Automated orphan handling may only be introduced in a subsequent ADR revision after a concrete, verifiable orphan-attestation protocol (Section 5) is formally specified, implemented, and tested.

---

## 1. Storage Interface & Caller Compatibility

The new interface is a **deliberate breaking change** from the existing `auth.AuthAuditSpoolPreparer` (`Prepare(ev) (uuid.UUID, error)`), adding `context.Context` propagation for cancellation, timeouts, and DB operations:

Split producer and consumer into **two separate interfaces** matching the execution topology so API replicas never hold consumer lease-update or retention privileges:

```go
type AuthAuditSpoolProducer interface {
    // Prepare durably writes a transactional fallback event (state='prepared').
    // Caller MUST assign ev.ID (UUID) BEFORE the first call and reuse it on retries.
    Prepare(ctx context.Context, ev postgres.AuthAuditEvent) (uuid.UUID, error)

    // Enqueue durably writes a non-transactional audit event (state='queued').
    // Caller MUST assign ev.ID (UUID) BEFORE the first call and reuse it on retries.
    Enqueue(ctx context.Context, ev postgres.AuthAuditEvent) error

    Close() error
}

type AuthAuditSpoolConsumer interface {
    // Flush claims a bounded batch, replays into primary DB, and returns count acked.
    Flush(ctx context.Context, store AuthAuditStore, receiptStore AuthAuditReceiptStore) (int, error)
    PendingCount(ctx context.Context) (PendingCounts, error)
    Close() error
}
```

**Execution ownership:**

| Component | Credentials |
| --- | --- |
| API replicas | `pgapp_audit_spool_producer` only |
| Dedicated replay worker | `pgapp_audit_spool_consumer` + separate primary DB replay identity |
| Retention job | `pgapp_audit_spool_retention` (calls `SECURITY DEFINER` prune function only) |
| Legacy quarantine importer | Separate restricted import/reconciliation path (never ordinary producer/consumer) |
| Migration runner | DDL owner only — never runtime |

**Callers requiring update (when implementation is approved):**
- `internal/auth/atomic_audit.go` (`AuthAuditSpoolPreparer` → `AuthAuditSpoolProducer` + `RecordInTx`)
- `internal/api/handlers_public.go` (`Enqueue()` non-transactional fallback path — must propagate errors, no ignored returns)
- `internal/app/bootstrap.go` (backend selection, validation, split pool lifecycle & cleanup)
- Background replay worker and graceful shutdown (`cmd/server/main.go`)

**Caller-generated event IDs (ambiguous commit safety):** Callers **must** generate `ev.ID` (UUID) *before* the first call to `Prepare()` or `Enqueue()` and preserve it across every retry. If the spool DB commits but the network response drops, retrying with the same `ev.ID` resolves idempotently against the existing row and `payload_hash` (never minting a duplicate UUID).

**Backend selection & fail-closed startup validation:**
- Exactly one backend (`postgres` or `file`) must be explicitly selected in `staging` and `production`.
- Reject ambiguous config (both `AUTH_AUDIT_SPOOL_PATH` and `AUTH_AUDIT_SPOOL_DATABASE_URL` set without matching backend).
- Reject `AUTH_AUDIT_SPOOL_DATABASE_URL` colliding with host+database of `DATABASE_URL`, `DATABASE_MAINT_URL`, `DATABASE_WORKER_URL`, or `DATABASE_PLATFORM_OPS_URL`.
- For `file` mode in deployed envs, verify an actual persistent mount (not just `filepath.IsAbs` / non-`/tmp`).

---

## 2. Failure Mode Semantics, Event Classes & Spool Outage Policy

Do **not** treat all fallback writes identically.

### Primary DB Failure Paths

| Situation | Event State | Correct Behavior |
| --- | --- | --- |
| **Audit-table insert fails inside savepoint, primary `tx` still operational** | `prepared` | Write `prepared` row to spool DB, insert receipt in `tx`, commit business `tx`. Replay later after verifying receipt or existing audit row. |
| **Genuine primary DB outage** | `prepared` (retained) | Receipt cannot commit in primary DB. `RecordInTx` returns `ErrAtomicAuditUnavailable`; protected business `tx` **fails closed and rolls back**. Retain spool row — **do not replay as a committed business event**, and **do not auto-delete**. |
| **Non-transactional audit event via `Enqueue()`** (`handlers_public.go`) | `queued` | Persist independently with no receipt requirement. Deliver to primary DB on its own retry policy once primary DB is reachable. |

### Spool DB Unavailable Policy (P1)

| Event Class | Spool Unavailable | Required Behavior |
| --- | --- | --- |
| `prepared` | Primary audit insert failed; spool write also fails (or backpressure ceiling hit). | Return `ErrAtomicAuditUnavailable`, roll back the protected business transaction, and mark the audit subsystem **degraded**. |
| `queued` | Independent enqueue cannot be persisted (or backpressure ceiling hit). | Return an explicit error, emit a critical structured log, and increment an error metric. **Never** silently discard the event. |

**Mandatory implementation constraints:**
1. Callers **must** propagate `Enqueue` errors — no ignored errors or best-effort success responses.
2. For security-sensitive operations whose audit record is mandatory, an enqueue failure **must** prevent the operation and return `503 Service Unavailable`.
3. Mark the audit dependency **degraded** without triggering liveness failures or automatic restart loops. Do **not** pull every API replica out of the load balancer merely because the spool DB is unavailable.

---

## 3. State Machine (Initial Release vs Deferred)

Every transition from `leased` MUST be conditional on `WHERE id = $1 AND lease_token = $2 AND lease_generation = $3`.

```mermaid
stateDiagram-v2
    [*] --> queued: Enqueue succeeds
    [*] --> prepared: Prepare succeeds
    [*] --> quarantined_legacy: Ambiguous JSONL import (separate path)
    queued --> leased: Claim
    prepared --> leased: Claim
    leased --> retry: Primary unavailable / degraded
    leased --> prepared_receipt_hold: Primary healthy; receipt & audit event absent
    retry --> leased: Retry time reached (claim)
    leased --> acked: Durable event confirmed + fenced ack
    leased --> dead_letter: Permanent failure / hash conflict
    dead_letter --> leased: Audited manual requeue
    prepared_receipt_hold --> leased: Audited manual reconciliation only
```

- **Active states in the initial release:**
- `queued`: non-transactional event; no receipt required.
- `prepared`: transactional fallback event; requires receipt or proof of existing `auth_audit_events(id)`.
- `prepared_receipt_hold`: manual-review hold for a `prepared` event when the primary DB is **healthy**, yet neither a receipt nor a matching `auth_audit_events(id)` exists. **Explicitly excluded from `claim_spool_events()` and automatic retention** so workers do not continuously reclaim it and no transaction is prematurely assumed rolled back.
- `leased`: claimed by a single worker with `(lease_token, lease_generation, lease_expires_at)`.
- `retry`: transient failure while the primary DB is unavailable or degraded; scheduled with bounded exponential backoff + jitter.
- `acked`: confirmed durable in `public.auth_audit_events` with matching `payload_hash` and fenced ack complete.
- `dead_letter`: permanent failure (schema/serialization error, payload-hash conflict, or operator-configured non-downtime ceiling).
- `quarantined_legacy`: legacy JSONL record imported via the separate restricted quarantine path with `event_class = 'unknown'`. Excluded from replay, ordinary state transitions, and automatic pruning until operator-reconciled.

**Deferred states (NOT implemented in the first release):** `orphan_candidate`, `orphaned` (reserved pending future verifiable orphan-attestation protocol ADR revision).

---

## 4. Replay Recovery & Crash-Window Ordering

**Mandatory replay algorithm for `prepared` events (replaces delete-before-ack):**

1. **Check existing primary state (read-only first, authoritative read-write node):**
   - Query `public.auth_audit_events` by `id = event_id`.
   - If found: compare immutable **`payload_hash`**.
     - Match → event is **already durably committed**; jump directly to step 4 (ack).
     - NULL or mismatch → **data integrity violation**; emit critical alert, move to `dead_letter` (never silently accept).
2. **If not in `auth_audit_events`, check `public.auth_audit_spool_receipts` by `event_id`:**

| Primary Database Check | Required Action |
| --- | --- |
| Unavailable or degraded (any error/timeout) | Transition to `retry` with bounded exponential backoff + jitter. |
| Healthy, receipt **exists** | Proceed to step 3 (idempotent insert). |
| Healthy, receipt AND matching `auth_audit_events(id)` are **absent** | Transition to **`prepared_receipt_hold`** (manual-review hold). **Excluded from `claim_spool_events()` and automatic retention**; emit `auth_audit_spool_missing_receipt_total` + alert for manual reconciliation. |
| Matching `auth_audit_events(id)` exists (same `payload_hash`) | Jump to step 4 (ack with fencing). |
| Existing `auth_audit_events(id)` has NULL or different `payload_hash` | Transition to `dead_letter` + critical integrity alert. |
3. **Insert idempotently into `public.auth_audit_events` and commit:**
   - `INSERT ... ON CONFLICT (id) DO NOTHING` supplying canonical `payload_hash`, `event_class = 'prepared'`, and `schema_version`.
   - On conflict (`RowsAffected() == 0`), re-read stored `payload_hash` and compare. Match → continue; NULL or mismatch → critical integrity alert + `dead_letter`.
4. **Acknowledge spool FIRST (fenced):**
   - Call `audit_spool.ack_spool_event(id, lease_token, lease_generation)`.
   - If `0` rows affected, another worker holds the fence — record `fencing_conflict` metric and exit cleanly.
5. **Clean up primary receipt as a separately recoverable, observable operation:**
   - `DELETE FROM auth_audit_spool_receipts WHERE event_id = $1`.
   - **Do NOT ignore errors** (fixes `auth_audit_durable.go:334-336`). On failure, log `ERROR`, increment `auth_audit_spool_receipt_cleanup_errors_total`, and let the separate receipt-sweeper reclaim orphaned receipts whose `auth_audit_events(id)` already exists.

**Why this closes the crash window:** If step 3 commits and step 4 fails, the next worker runs step 1, finds `event_id` already present in `auth_audit_events` with a matching `payload_hash`, and safely acknowledges the spool — even if the receipt was later removed.

**Separate mandatory replay algorithm for `queued` events (no receipt required):**
1. Load the claimed `queued` event returned by `claim_spool_events(...)` and decrypt using its `key_id` + AAD.
2. Verify immutable `payload_hash` and `event_id` / `event_class == 'queued'`.
3. Check `public.auth_audit_events` by `id = event_id`:
   - If found: matching `payload_hash` → jump to step 5 (ack); NULL or mismatched `payload_hash` → critical integrity alert + `dead_letter` (never auto-acknowledge an unverified hash).
4. Insert into `public.auth_audit_events` (`INSERT ... ON CONFLICT (id) DO NOTHING`) supplying canonical `payload_hash`, `event_class = 'queued'`, and `schema_version`, then commit. On conflict, re-read and compare `payload_hash`.
5. Acknowledge the spool record via `audit_spool.ack_spool_event(id, lease_token, lease_generation)`.
6. On acknowledgement failure, the next worker recovers via step 3 (existing primary event with matching `payload_hash`).
7. **Never** perform receipt lookup or receipt cleanup for `queued` events — they never required a receipt.

---

## 5. Transaction Finality Limitation & Future Orphan-Attestation Requirements (P0)

### Why Role-Level `transaction_timeout` Does Not Prove Finality

PostgreSQL 17/18 exposes `transaction_timeout` with `pg_settings.context = 'user'`, meaning **any user session can override it with `SET` / `SET LOCAL transaction_timeout = 0`**. A role-level `ALTER ROLE ... SET transaction_timeout` is therefore a **default, not an immutable ceiling**. In addition, `transaction_timeout` does **not** apply to prepared transactions (`PREPARE TRANSACTION` / 2PC).

Therefore, **timeout settings alone cannot establish transaction finality**, and automatic orphan classification/deletion is **disabled** in the initial release.

**Required verification test (on an isolated PG17/18 test DB, not production):**
```sql
SELECT name, setting, context
FROM pg_settings
WHERE name IN (
    'transaction_timeout',
    'statement_timeout',
    'idle_in_transaction_session_timeout'
);

BEGIN;
SET LOCAL transaction_timeout = 0;
SHOW transaction_timeout;
ROLLBACK;
```

### Mandatory Requirements for Any Future Automated Orphan-Attestation Protocol

Before a future ADR revision may enable `pgapp_audit_spool_orphan_verifier`, `orphan_candidate`, or `orphaned`, it must specify:
1. **Issuer identity:** Dedicated trusted verifier principal with narrow authority (separate from ordinary replay consumers).
2. **Authoritative primary-database evidence:** Read-write primary proof (never a replica) establishing transaction finality beyond any possible in-flight or prepared transaction (e.g., `max_prepared_transactions = 0` plus explicit transaction-ID / session-finality evidence).
3. **Cryptographic signature verification:** Asymmetric signature (not a bare boolean such as `primary_receipt_missing=true`) verified before the spool database accepts the state transition.
4. **Event/hash binding:** Attestation must bind exact `event_id`, `event_class = 'prepared'`, and canonical `payload_hash`.
5. **Replay protection & expiry:** Unique nonce/ID and short expiration window so stale attestations cannot be reused.
6. **Audit trail:** Durable, append-only record of issuer, timestamp, evidence reference, and disposition.

---

## 6. Idempotency, Primary Ledger Schema & Payload-Hash Conflict Detection

- **Required forward migration on primary DB (`public.auth_audit_events` — currently missing these columns per `migrations/152_auth_audit_events.sql`):**
  1. Add columns: `payload_hash TEXT`, `event_class TEXT`, `schema_version SMALLINT`.
  2. Every new direct insert and spool replay MUST supply canonical `payload_hash` (SHA-256 hex of canonical serialized payload + `event_id` + `event_type` + `event_class` + `schema_version`).
  3. Enforce immutability via trigger/permissions so `payload_hash`, `event_class`, and `schema_version` cannot be modified after insert.
  4. **Existing rows with `NULL` `payload_hash`:** Never auto-acknowledge a spool replay against a pre-migration row whose `payload_hash` is `NULL`; emit an integrity alert and move to `dead_letter` for explicit operator review.
  5. Grant only the minimum `INSERT`/`SELECT` and RLS policies needed by the separate primary DB replay identity.
- **Same ID + same hash + same `event_class`:** legitimate retry → idempotent success.
- **Same ID + different hash, different `event_class`, or `NULL` stored hash:** integrity violation → critical alert + `dead_letter`; **never** silently ignored.

---

## 7. Concurrent Consumers, Resource Budget & Backpressure Contract

- **Schema fields (conceptual — migration separate):** `id` (UUID PK), `event_class` (`queued` | `prepared`), `state`, `payload_hash` (TEXT NOT NULL), `key_id` (TEXT NOT NULL), `nonce` (BYTEA NOT NULL), `ciphertext` (BYTEA NOT NULL), `attempt_count`, `next_attempt_at`, `lease_owner`, `lease_token` (UUID), `lease_generation` (BIGINT), `lease_expires_at`, `last_error`, `created_at`, `updated_at`, `acked_at`.
- **Claiming:** `FOR UPDATE SKIP LOCKED` inside `audit_spool.claim_spool_events(max_batch)` with hard internal batch cap (`<= 50`), no global process mutex held across network I/O.
- **Fencing:** Every claim assigns a fresh `lease_token` and increments `lease_generation`.

### Resource & Backpressure Contract

| Control | Initial Policy |
| --- | --- |
| Producer pool | Max **2 connections** per API replica |
| Consumer pool | Max **2 connections** per replay-worker replica |
| Replay batch | Max **50 events** |
| Event payload | Max **64 KiB** |
| Raw batch payload | ~**3.2 MiB** max (before decryption, serialization & driver buffers) |
| Backlog warning | **10,000** pending events, OR configured byte warning threshold (whichever occurs first) |
| Hard backlog ceiling | Candidate **50,000** events (NOTE: 50,000 × 64 KiB ≈ **3.05 GiB raw** before indexes/overhead), **subject to verified storage budget**; explicit **byte ceiling is also mandatory** |

**Required environment variables (`AUTH_AUDIT_SPOOL_*`):**
- `AUTH_AUDIT_SPOOL_PRODUCER_MAX_CONNS` (local dev default `2`, range `1–2`)
- `AUTH_AUDIT_SPOOL_WORKER_MAX_CONNS` (local dev default `2`, range `1–2`)
- `AUTH_AUDIT_SPOOL_BATCH_MAX` (local dev default `50`, range `1–50`)
- `AUTH_AUDIT_SPOOL_MAX_EVENT_BYTES` (local dev default `65536`, hard max `64 KiB`)
- `AUTH_AUDIT_SPOOL_BACKLOG_WARN_EVENTS` (local dev default `10000`, `< MAX_EVENTS`)
- `AUTH_AUDIT_SPOOL_BACKLOG_MAX_EVENTS` (local dev default `50000`)
- `AUTH_AUDIT_SPOOL_BACKLOG_WARN_BYTES` (explicit local value, `< MAX_BYTES`)
- `AUTH_AUDIT_SPOOL_BACKLOG_MAX_BYTES` (explicit positive value; **mandatory** in deployed envs)
- `AUTH_AUDIT_SPOOL_BACKLOG_RESUME_EVENTS` (`< WARN_EVENTS` for hysteresis)
- `AUTH_AUDIT_SPOOL_BACKLOG_RESUME_BYTES` (`< WARN_BYTES` for hysteresis)
- `AUTH_AUDIT_SPOOL_GLOBAL_MAX_CONNS` (verified global ceiling across all replicas + ops + monitoring)

Development defaults apply **only** to local development; `staging` and `production` **must** supply explicit, capacity-verified values before deployment or cutover.

**Global connection budget formula:**

$$C_{\text{spool}} = 2 A_{\max} + 2 W_{\max} + C_{\text{ops}} + C_{\text{monitoring}}$$

Where:
- $A_{\max}$ = maximum API replicas.
- $W_{\max}$ = maximum replay-worker replicas.
- $C_{\text{ops}}$ = reserved migration and administrative connections.
- $C_{\text{monitoring}}$ = reserved health and monitoring connections.

$C_{\text{spool}}$ must remain within the confirmed Neon connection allocation with operational headroom. Phase 1 **must** establish the actual Neon allocation, max replica counts, storage capacity, and safety reserve; config validation must reject missing or excessive limits. Staging cutover remains blocked until those values are verified.

**Backpressure behavior:**
1. At the **warning threshold** (count or bytes), alert and report backlog age. Continue accepting writes.
2. At either **hard ceiling** (event count or stored bytes), reject new spool writes — do **not** silently drop or overwrite events.
   - `prepared`: return `ErrAtomicAuditUnavailable` and roll back the protected business transaction.
   - `queued`: return an explicit error, emit a critical log, and increment the failure metric (audit-mandatory ops must not report success).
3. Resume admission only after backlog falls below a configured **recovery threshold** (hysteresis prevents rapid admission/rejection oscillation).
4. Count `queued`, `prepared`, `leased`, and `retry` as active pending work. Account for `prepared_receipt_hold`, `dead_letter`, and `quarantined_legacy` in **storage consumption** even when excluded from replayable backlog counts.

---

## 8. Encryption, Redaction & Split Least-Privilege Roles

### AES-256-GCM Contract
- **Nonce:** 96-bit cryptographically random nonce (`crypto/rand`) generated uniquely per encrypted row under each key. Enforce a **per-key invocation limit** (rotate key well below $2^{32}$ encryptions, e.g., ≤ $10^7$ rows or every 90 days, whichever comes first).
- **AAD (Additional Authenticated Data):** `event_id || "|" || schema_version || "|" || event_class` (binds ciphertext to its exact row identity and format version).
- **Key ID & Rotation:** Dedicated `AUTH_AUDIT_SPOOL_ENCRYPTION_KEYS` map (`<key_id>:<64-hex-key>,...`) plus `AUTH_AUDIT_SPOOL_ACTIVE_KEY_ID` (distinct from `JWT_SECRET`, `TOTP_ENCRYPTION_KEY`, `KYC_DOC_CRYPTO_KEY`). New writes use the active key; consumers decrypt using the row's `key_id` so pending backlogs remain decryptable during rotation.
- **Custody & Recovery:** Keys stored only in secret manager / Render Secret env; encrypted backup required for disaster recovery. Loss of a key while rows referencing `key_id` remain pending makes those rows unrecoverable (`dead_letter` + alert).
- **Field allowlist (not blocklist-only):** Serialize only explicitly allowlisted audit metadata fields (`event_id`, `event_type`, `actor_id_hash`, `property_id`, `outcome`, `reason_code`, `ip_hash`, `request_id`, `created_at`). Raw OTPs, passwords, tokens, phone numbers, and email addresses are structurally excluded.

### Separate Database Permissions (Initial Release — Zero Direct DML / Zero Direct Consumer SELECT)

Runtime roles must **not** receive direct `INSERT`/`UPDATE`/`DELETE` privileges on `audit_spool.events`. The consumer role must **not** receive direct `SELECT` on `audit_spool.events`.

| Identity | Minimum Permissions | Purpose |
| --- | --- | --- |
| `pgapp_audit_spool_producer` | `EXECUTE` on `audit_spool.insert_spool_event(event_id, event_class, payload_hash, key_id, nonce, ciphertext, schema_version)` only | Validates `event_class IN ('queued', 'prepared')`, derives initial `state = event_class`, validates **hash format** (64-hex) and duplicate-identity consistency |
| `pgapp_audit_spool_consumer` | **`EXECUTE` only** (NO direct `SELECT`/`UPDATE`/`DELETE`): `claim_spool_events(max_batch)`, `ack_spool_event`, `retry_spool_event`, `mark_spool_dead_letter`, `pending_count()` | `claim_spool_events` enforces hard batch limit internally and returns **only replay-required fields** (`id`, `event_class`, `payload_hash`, `key_id`, `nonce`, `ciphertext`, `schema_version`, `attempt_count`, `lease_token`, `lease_generation`, `lease_expires_at`). `pending_count()` returns aggregate counts only |
| `pgapp_audit_spool_retention` | `EXECUTE` on `audit_spool.prune_spool_events(...)` only (no direct table `DELETE`) | Fixed predicate (`state = 'acked'` past min retention in initial release), hard max batch size, audited execution counts |
| `pgapp_audit_spool_producer_fn` (`NOLOGIN`) | `SELECT (id, payload_hash, event_class)` + `INSERT` (initial-state columns only) on `audit_spool.events` | Dedicated owner for `insert_spool_event(...)` only — **no `UPDATE` or `DELETE`** |
| `pgapp_audit_spool_consumer_fn` (`NOLOGIN`) | `SELECT` (full replay/count cols) + column-scoped `UPDATE` on lifecycle/lease cols on `audit_spool.events` | Dedicated owner for consumer functions only — **no `INSERT` or `DELETE`** |
| `pgapp_audit_spool_retention_fn` (`NOLOGIN`) | `SELECT (state, created_at, acked_at)` + `DELETE` on `audit_spool.events` | Dedicated owner for `prune_spool_events(...)` only — **no `INSERT` or `UPDATE`** |
| Legacy quarantine importer | Separate restricted import/reconciliation path (`quarantined_legacy` table/functions) | Never granted to producer or consumer runtime identities |
| Migration owner | DDL | Schema migrations only — never runtime |
| **Primary DB replay role** | `INSERT`/`SELECT` on `public.auth_audit_events`, `SELECT`/`DELETE` on `public.auth_audit_spool_receipts` | Distinct from spool roles; RLS-scoped; spool credentials grant **no** primary DB access |

**Payload-hash verification split:**
- The **trusted producer** (Go code) computes the canonical SHA-256 `payload_hash` over plaintext + `event_id` + `event_type` + `event_class` + `schema_version` *before* encryption.
- `insert_spool_event(...)` receives only encrypted bytes (`nonce`, `ciphertext`), so it validates **hash format** (64-hex SHA-256) and **duplicate-identity consistency** (`id` + `payload_hash` + `event_class`).
- The **consumer** decrypts the ciphertext, **independently recomputes** the canonical plaintext hash, and triggers a critical integrity alert + `mark_spool_dead_letter(...)` on mismatch.

**`SECURITY DEFINER` function hardening contract (mandatory for all spool functions):**
- `REVOKE CREATE ON SCHEMA audit_spool FROM PUBLIC;` so runtime roles cannot create shadowing objects in the `search_path`.
- `SET search_path = pg_catalog, audit_spool, pg_temp` on every function definition.
- Fully qualify every table and function reference.
- Owned by its dedicated **`NOLOGIN`** family owner (`*_producer_fn`, `*_consumer_fn`, `*_retention_fn`) holding **only** the exact privileges that function family requires.
- `REVOKE ALL ON FUNCTION ... FROM PUBLIC;` and explicit `GRANT EXECUTE` executed in the **same transaction** as `CREATE FUNCTION`.
- Prohibit dynamic SQL (`EXECUTE`) unless separately justified and parameterized.
- Enforce a hard maximum batch size and minimum retention period inside `prune_spool_events(...)`; record audited execution counts.
- TLS (`sslmode=require` or stricter) is mandatory on all spool connections.

---

## 9. Zero-Loss JSONL Migration, Legacy Quarantine & Cutover Barrier

1. Deploy code supporting both `file` and `postgres` backends (keeping `file` active initially).
2. Provision the independent spool Neon project in **Singapore** (`aws-ap-southeast-1`) with the split runtime roles and verified connection/storage budgets.
3. **Cutover barrier (mandatory):**
   - Stop accepting new fallback writes to the old JSONL file (brief maintenance fence or drain old writer process cleanly to exit).
   - Capture final file checksum and byte boundary.
4. Import every valid JSONL record into the Postgres spool preserving original `event_id`.
5. **Never guess a legacy record's class (`prepared` vs `queued`):**
   - If the record's class can be proven reliably, compute canonical `payload_hash`, encrypt with the active `key_id`, and import into `prepared` or `queued`.
   - If the record's class **cannot** be proven reliably, import it via the **separate restricted quarantine path** with:
     - `state = 'quarantined_legacy'`, `event_class = 'unknown'`
     - **Automatic replay:** prohibited
     - **Automatic deletion:** prohibited (preserved through deploys, restarts & retention sweeps)
     - **Preserved fields:** original JSONL record bytes, original `event_id` (when parseable), source filename, byte offset, source-file checksum, import timestamp, quarantine reason, and **SHA-256 of raw record bytes** *(do **not** label this raw-record hash as the canonical `payload_hash`; compute canonical `payload_hash` only after reliable classification)*
     - **Reconciliation rules:** Operator establishes class from reliable evidence (e.g., matching primary receipt or original caller path) with an audit trail (operator, timestamp, evidence, decision): proven `prepared` → reconcile against primary receipt/audit-event state; proven `queued` → queued replay algorithm; still ambiguous → stay quarantined; conflicting evidence → escalate for manual investigation.
6. **Verify beyond row counts:** Verify exact set equality of `event_id`s, `payload_hash`es, and `prepared`/`queued`/`quarantined_legacy` classifications against the frozen JSONL snapshot, and reconcile all `prepared` events against `public.auth_audit_spool_receipts`.
7. Switch `AUTH_AUDIT_SPOOL_BACKEND=postgres` and start/deploy replicas.
8. Retain the original JSONL archive read-only until every record has been reconciled or formally dispositioned.

---

## 10. Durability Contract, Provider Verification & DR Objectives

| Layer | Contract | Note |
| --- | --- | --- |
| **1. Acknowledged `Prepare()`** | Returned `nil` only after PostgreSQL commits to spool WAL storage (`synchronous_commit = on`). | Protects against single-process crash and primary DB rollback/outage. |
| **2. Provider failover durability** | Bounded by the actual Neon storage replication & regional availability guarantees of the chosen tier/region. | Must be explicitly verified against provider SLA before claiming zero-loss under regional disaster. **If the spool loses acknowledged writes during a regional catastrophe, primary receipts (`event_id`, `event_type`, `created_at`) cannot reconstruct the lost payload.** |
| **3. Backup / PITR objectives** | **Target objectives** (not yet tested guarantees): PITR retention ≥ 24h (staging) / ≥ 7d (prod); target RTO ≤ 15m; target RPO depends on verified provider WAL durability. | Must be validated by a real restore drill before production sign-off. |

---

## 11. Metrics & Alerting

- `auth_audit_spool_pending_count{backend,event_class}`
- `auth_audit_spool_oldest_age_seconds{backend,event_class}`
- `auth_audit_spool_storage_bytes{state}`
- `auth_audit_spool_prepared_receipt_hold_count`
- `auth_audit_spool_dead_letter_count`
- `auth_audit_spool_quarantined_legacy_count`
- `auth_audit_spool_missing_receipt_total`
- `auth_audit_spool_prepare_total{outcome}` (`ok`, `error`, `ambiguous_resolved`, `backpressure_rejected`)
- `auth_audit_spool_flush_total{outcome}` (`acked`, `retry`, `dead_letter`, `fencing_conflict`, `payload_hash_conflict`)
- `auth_audit_spool_receipt_cleanup_errors_total`

**Hard principle:** Never discard an authentication audit event solely because a receipt is temporarily invisible, a transaction is still running, or a delivery acknowledgement failed.

---

## Phased Implementation Plan (Post-Approval, Separate Gates & Commits)

1. **Database foundation:** separate `spool_migrations/` directory + dedicated `cmd/spool-migrate/` runner (never discovered or applied by `cmd/migrate`; separate migration ledger, DB lock, identity verification, and URL collision rejection; API/worker fail closed on incompatible schema version), separate `NOLOGIN` function owners, runtime roles, grants, RLS where applicable, `quarantined_legacy` import table/functions, and migration tests on PostgreSQL 17/18.
2. **Producer:** caller-generated IDs, canonical hash, AES-GCM encryption, idempotent `Prepare` and `Enqueue`, bounded connection pools, backpressure, and explicit failure behavior.
3. **Replay worker:** bounded `claim_spool_events`, `SKIP LOCKED`, lease fencing, receipt verification, primary event hash comparison, retry, and dead-letter handling (no automated orphan deletion).
4. **Staging cutover:** freeze the JSONL writer, import and reconcile every record (quarantining ambiguous ones), compare IDs/hashes/classes, then switch the backend.
5. **Production gate:** restore drill, provider durability evidence, backlog recovery test, and multi-replica failure test.

---

## Acceptance Tests (Required Before Production Sign-Off)

| Test | Pass Condition |
| --- | --- |
| Primary DB healthy, receipt & audit event absent | Transitions to `prepared_receipt_hold`; excluded from `claim_spool_events()` and automatic retention; no continuous worker reclaim |
| Primary DB degraded during `Prepare()`, then recovers with unresolved tx | Event retained without premature replay/deletion; business `tx` fails closed if spool write also fails |
| Spool DB unavailable for `prepared` | Returns `ErrAtomicAuditUnavailable`, rolls back business `tx`, marks dependency degraded (no liveness restart loop) |
| Spool DB unavailable for `queued` | Explicit error propagated, critical log + metric incremented; audit-mandatory ops return `503` |
| Backpressure hard ceiling hit (count or bytes) | New writes rejected (`prepared` rolls back, `queued` returns error); resumes only below recovery threshold (hysteresis) |
| Audit insert commits, receipt deletes, spool ACK fails | Retry detects existing `auth_audit_events(id)` + matching hash and safely acks |
| Receipt cleanup fails | Error logged + metric incremented; recoverable by sweeper (never ignored) |
| Event ID reused with different payload | Critical integrity alert + `dead_letter`; no silent acceptance |
| Two consumers claim concurrently | Only valid `(lease_token, lease_generation)` can transition |
| Stale worker acknowledges after lease expiry | `0` rows affected; `fencing_conflict` metric incremented |
| Spool DB drops connection after commit | Retry resolves ambiguous commit by original `event_id` + `payload_hash` |
| JSONL cutover with ambiguous-class records | Ambiguous records enter `quarantined_legacy` (excluded from replay & retention); exact classifiable IDs/hashes/classes match |
| Key rotation during backlog | Pending rows encrypted with old `key_id` remain decryptable |
| Producer attempts to create `acked` event (PG17+) | Database rejects it via `insert_spool_event(...)` |
| Consumer attempts direct `SELECT` / `UPDATE` / `DELETE` (PG17+) | Database denies permission |
| Consumer acks with stale fencing generation (PG17+) | `0` rows changed via `ack_spool_event(...)` |
| Retention function called for non-`acked` state (PG17+) | No deletion |
| Retention login attempts direct `DELETE` (PG17+) | Permission denied |
| Producer function owner attempts `DELETE` (PG17+) | Permission denied |
| Consumer function owner attempts `INSERT` (PG17+) | Permission denied |
| Retention function owner attempts `INSERT` (PG17+) | Permission denied |
| Producer supplies malformed `payload_hash` (PG17+) | Rejected by `insert_spool_event(...)` |
| Consumer decrypts payload with incorrect hash | Integrity alert + `dead_letter` |

## Crisis Scenario (Final Review Verification)

Two Singapore API replicas write to the single authoritative spool database:
1. Primary PostgreSQL becomes unavailable while Replica A writes a `prepared` event with a committed receipt (`E1`) and Replica B writes a `prepared` event whose business transaction rolled back (`E2`).
2. The worker must replay `E1` (valid receipt), **retain `E2` without a receipt** (never auto-deleting it or inventing a committed business event), and drain the backlog without duplicate audit records when primary recovers.
3. A stale worker's late acknowledgement after lease expiry must affect `0` rows. Neither worker can `SELECT` or `UPDATE` spool rows directly.

## Open Prerequisites Before Implementation

- [x] Review & formally approve ADR-039 rev 7 (direction approved; `prepared_receipt_hold` clarified).
- [x] Update `.10x/adrs/_index.md` and `docs/adr/README.md` upon approval.
- [ ] Verify actual Neon connection allocation, max API/worker replica counts, storage capacity, and safety reserve for Phase 1.
- [ ] Close remaining Gate 1 items (bootstrap pool-failure/cleanup integration test + Linux CI `-race`).
- [ ] Verify Neon storage durability & PITR settings for the intended staging/production spool tier.
- [ ] Authorize Phase 1 implementation separately (not yet authorized).
