# ADR-039: Independent Durable Database-Backed Authentication Audit Spool

- **Status:** Proposed (rev 5 — DB-enforced lifecycle functions & owner privilege fixes applied; awaiting formal approval)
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

The spool database **must occupy an independent project/cluster failure domain** separate from the primary database. *(Note: a separate Neon project in Singapore isolates project-level, compute, credential, and schema failures, but does **not** survive a complete AWS Singapore regional outage; cross-region DR requires explicit external backup/replication.)*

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
    PendingCount(ctx context.Context) (int, error)
    Close() error
}
```

**Execution ownership:**

| Component | Credentials |
| --- | --- |
| API replicas | `pgapp_audit_spool_producer` only |
| Dedicated replay worker | `pgapp_audit_spool_consumer` + separate primary DB replay identity |
| Retention job | `pgapp_audit_spool_retention` (calls `SECURITY DEFINER` prune function only) |
| Migration runner | DDL owner only — never runtime |

**Callers requiring update (when implementation is approved):**
- `internal/auth/atomic_audit.go` (`AuthAuditSpoolPreparer` → `AuthAuditSpoolProducer` + `RecordInTx`)
- `internal/api/handlers_public.go` (`Enqueue()` non-transactional fallback path)
- `internal/app/bootstrap.go` (backend selection, validation, split pool lifecycle & cleanup)
- Background replay worker and graceful shutdown (`cmd/server/main.go`)

**Caller-generated event IDs (ambiguous commit safety):** Callers **must** generate `ev.ID` (UUID) *before* the first call to `Prepare()` or `Enqueue()` and preserve it across every retry. If the spool DB commits but the network response drops, retrying with the same `ev.ID` resolves idempotently against the existing row and `payload_hash` (never minting a duplicate UUID).

**Backend selection & fail-closed startup validation:**
- Exactly one backend (`postgres` or `file`) must be explicitly selected in `staging` and `production`.
- Reject ambiguous config (both `AUTH_AUDIT_SPOOL_PATH` and `AUTH_AUDIT_SPOOL_DATABASE_URL` set without matching backend).
- Reject `AUTH_AUDIT_SPOOL_DATABASE_URL` colliding with host+database of `DATABASE_URL`, `DATABASE_MAINT_URL`, `DATABASE_WORKER_URL`, or `DATABASE_PLATFORM_OPS_URL`.
- For `file` mode in deployed envs, verify an actual persistent mount (not just `filepath.IsAbs` / non-`/tmp`).

---

## 2. Failure Mode Semantics & Event Classes (P0-01)

Do **not** treat all fallback writes identically. There are **three distinct paths**:

| Situation | Event State | Correct Behavior |
| --- | --- | --- |
| **Audit-table insert fails inside savepoint, primary `tx` still operational** | `prepared` | Write `prepared` row to spool DB, insert receipt in `tx`, commit business `tx`. Replay later after verifying receipt or existing audit row. |
| **Genuine primary DB outage** | `prepared` → `orphan_candidate` | Receipt cannot commit in primary DB. `RecordInTx` returns error; protected business `tx` **fails closed and rolls back**. Retain spool row until transaction finality is established — **do not replay as a committed business event**. |
| **Non-transactional audit event via `Enqueue()`** (`handlers_public.go`) | `queued` | Persist independently with no receipt requirement. Deliver to primary DB on its own retry policy once primary DB is reachable. |

---

## 3. Revised State Machine

Every transition from `leased` MUST be conditional on `WHERE id = $1 AND lease_token = $2 AND lease_generation = $3`.

```mermaid
stateDiagram-v2
    [*] --> queued: Enqueue succeeds
    [*] --> prepared: Prepare succeeds
    queued --> leased: Claim
    prepared --> leased: Claim (with receipt or finality check)
    leased --> retry: Transient failure
    retry --> leased: Retry time reached (claim)
    leased --> acked: Durable event confirmed + fenced ack
    leased --> orphan_candidate: Receipt absent AFTER transaction finality
    orphan_candidate --> orphaned: Safe deletion decision (verified)
    leased --> dead_letter: Permanent failure / hash conflict
    dead_letter --> leased: Audited manual requeue
```

- `queued`: non-transactional event; no receipt required.
- `prepared`: transactional fallback event; requires receipt or proof of existing `auth_audit_events(id)`.
- `leased`: claimed by a single worker with `(lease_token, lease_generation, lease_expires_at)`.
- `retry`: transient failure; scheduled with bounded exponential backoff + jitter.
- `acked`: confirmed durable in `public.auth_audit_events` with matching `payload_hash` and fenced ack complete.
- `orphan_candidate`: receipt invisible after provable transaction finality; retained for safe reconciliation (not deleted immediately).
- `orphaned`: verified non-committed orphan approved for retention-window pruning.
- `dead_letter`: permanent failure (schema/serialization error, payload-hash conflict, or operator-configured non-downtime ceiling).

---

## 4. Replay Recovery & Crash-Window Ordering (P0-03)

**Mandatory replay algorithm for `prepared` events (replaces delete-before-ack):**

1. **Check existing primary state (read-only first):**
   - Query `public.auth_audit_events` by `id = event_id`.
   - If found: compare immutable **`payload_hash`**.
     - Match → event is **already durably committed**; jump directly to step 4 (ack).
     - Mismatch → **data integrity violation**; emit critical alert, move to `dead_letter` (never silently accept).
2. **If not in `auth_audit_events`, check `public.auth_audit_spool_receipts` by `event_id`:**
   - If receipt exists → proceed to step 3.
   - If receipt is absent:
     - If primary DB returned any error/timeout/degraded signal → transition to `retry` (abort orphan check!).
     - If primary DB is healthy AND transaction finality is **proven** (Section 5) → transition to `orphan_candidate`.
     - Otherwise (transaction could still be open) → transition to `retry` and keep event intact.
3. **Insert idempotently into `public.auth_audit_events` and commit:**
   - `INSERT ... ON CONFLICT (id) DO NOTHING`.
   - On conflict (`RowsAffected() == 0`), re-read stored `payload_hash` and compare. Match → continue; mismatch → critical integrity alert + `dead_letter`.
4. **Acknowledge spool FIRST (fenced):**
   - `UPDATE audit_spool SET state = 'acked', acked_at = NOW(), updated_at = NOW() WHERE id = $1 AND lease_token = $2 AND lease_generation = $3`.
   - If `0` rows affected, another worker holds the fence — record `fencing_conflict` metric and exit cleanly.
5. **Clean up primary receipt as a separately recoverable, observable operation:**
   - `DELETE FROM auth_audit_spool_receipts WHERE event_id = $1`.
   - **Do NOT ignore errors** (fixes `auth_audit_durable.go:334-336`). On failure, log `ERROR`, increment `auth_audit_spool_receipt_cleanup_errors_total`, and let the separate receipt-sweeper reclaim orphaned receipts whose `auth_audit_events(id)` already exists.

**Why this closes the crash window:** If step 3 commits and step 4 fails, the next worker runs step 1, finds `event_id` already present in `auth_audit_events` with a matching `payload_hash`, and safely acknowledges the spool — even if the receipt was later removed.

**Separate mandatory replay algorithm for `queued` events (no receipt required):**
1. Load the claimed `queued` event and decrypt using its `key_id` + AAD.
2. Verify immutable `payload_hash` and `event_id` / `event_class == 'queued'`.
3. Check `public.auth_audit_events` by `id = event_id`:
   - If found: matching `payload_hash` → jump to step 5 (ack); NULL or mismatched `payload_hash` → critical integrity alert + `dead_letter` (never auto-acknowledge an unverified hash).
4. Insert into `public.auth_audit_events` (`INSERT ... ON CONFLICT (id) DO NOTHING`) supplying canonical `payload_hash`, `event_class = 'queued'`, and `schema_version`, then commit. On conflict, re-read and compare `payload_hash`.
5. Acknowledge the spool record using `(lease_token, lease_generation)`.
6. On acknowledgement failure, the next worker recovers via step 3 (existing primary event with matching `payload_hash`).
7. **Never** perform receipt lookup or receipt cleanup for `queued` events — they never required a receipt, so missing receipts must never classify them as `orphan_candidate`.

---

## 5. Transaction Finality & Orphan Safety (P0-02)

PostgreSQL read-committed visibility does **not** expose uncommitted receipts from an in-flight transaction. A fixed 60-second grace period **cannot** prove rollback.

**Enforceable finality contract required before automatic transition to `orphan_candidate`:**
1. Every database login role executing `RecordInTx` **must** enforce server-side PostgreSQL 17+/18 **`transaction_timeout`** alongside shorter statement and idle timeouts (note: PostgreSQL ignores `transaction_timeout` if it is `<= statement_timeout` or `<= idle_in_transaction_session_timeout`):

   | Setting | Illustrative Value (not yet approved prod value) |
   | --- | --- |
   | `statement_timeout` | `30s` |
   | `idle_in_transaction_session_timeout` | `30s` |
   | `transaction_timeout` | `45s` |
   | Application transaction `context.WithTimeout` | `40s` |
   | `orphan_finality_threshold` | `>= 5m` |

2. **Role-setting mutability qualification:** PostgreSQL role settings (`ALTER ROLE ... SET transaction_timeout`) establish session *defaults*, which are not inherently immutable against `SET`. Therefore:
   - Apply `transaction_timeout`, `statement_timeout`, and `idle_in_transaction_session_timeout` to every login role executing `RecordInTx`.
   - Verify the effective values on fresh connections at startup.
   - Prohibit application code from overriding these limits (`SET transaction_timeout = 0`, etc.).
   - Require **authoritative primary-database reads** (never a potentially lagging read replica) for every receipt and `auth_audit_events` check used in orphan decisions.
3. **Prepared transactions (`PREPARE TRANSACTION` / 2PC) are explicitly prohibited** on this application path (and disabled at database config level where supported, `max_prepared_transactions = 0`) because PostgreSQL's `transaction_timeout` does **not** apply to prepared transactions.
4. `orphan_finality_threshold` MUST exceed the worst-case enforced `transaction_timeout` plus clock-skew margin (e.g. `>= 3x` `transaction_timeout`, minimum `5m`).
5. Only when **all three** hold may a consumer move a `prepared` event to `orphan_candidate`:
   - `NOW() - spool.created_at >= orphan_finality_threshold`
   - Primary DB (authoritative read-write node) health check and receipt lookup succeed with `err == nil` and `exists == false`
   - `public.auth_audit_events(id)` does not exist (`err == nil` and `exists == false`)
6. **Never** delete directly on first observation: `orphan_candidate` retains the encrypted payload through an additional reconciliation/retention hold before moving to `orphaned`.
7. If server-side `transaction_timeout` is **not** provably enforced for a connection pool, automatic orphan deletion MUST be disabled (manual/audited review only).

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

## 7. Concurrent Consumers, Leases, Fencing & Bounded Pools

- **Schema fields (conceptual — migration separate):** `id` (UUID PK), `event_class` (`queued` | `prepared`), `state`, `payload_hash` (TEXT NOT NULL), `key_id` (TEXT NOT NULL), `nonce` (BYTEA NOT NULL), `ciphertext` (BYTEA NOT NULL), `attempt_count`, `next_attempt_at`, `lease_owner`, `lease_token` (UUID), `lease_generation` (BIGINT), `lease_expires_at`, `last_error`, `created_at`, `updated_at`, `acked_at`.
- **Claiming:** `FOR UPDATE SKIP LOCKED`, bounded batch size (e.g., max 50), no global process mutex held across network I/O.
- **Fencing:** Every claim assigns a fresh `lease_token` and increments `lease_generation`.
- **Bounded resources:** Dedicated small connection pool per replica (e.g., `max_conns=2..4`), strict payload size limit (e.g., `64 KiB`), and bounded backlog alerting/backpressure.

---

## 8. Encryption, Redaction & Split Least-Privilege Roles

### AES-256-GCM Contract
- **Nonce:** 96-bit cryptographically random nonce (`crypto/rand`) generated uniquely per encrypted row under each key. Because random 96-bit nonces have probabilistic (not absolute) uniqueness, enforce a **per-key invocation limit** (rotate key well below `2^32` encryptions, e.g., ≤ `10^7` rows or every 90 days, whichever comes first).
- **AAD (Additional Authenticated Data):** `event_id || "|" || schema_version || "|" || event_class` (binds ciphertext to its exact row identity and format version).
- **Key ID & Rotation:** Dedicated `AUTH_AUDIT_SPOOL_ENCRYPTION_KEYS` map (`<key_id>:<64-hex-key>,...`) plus `AUTH_AUDIT_SPOOL_ACTIVE_KEY_ID` (distinct from `JWT_SECRET`, `TOTP_ENCRYPTION_KEY`, `KYC_DOC_CRYPTO_KEY`). New writes use the active key; consumers decrypt using the row's `key_id` so pending backlogs remain decryptable during rotation.
- **Custody & Recovery:** Keys stored only in secret manager / Render Secret env; encrypted backup required for disaster recovery. Loss of a key while rows referencing `key_id` remain pending makes those rows unrecoverable (`dead_letter` + alert).
- **Field allowlist (not blocklist-only):** Serialize only explicitly allowlisted audit metadata fields (`event_id`, `event_type`, `actor_id_hash`, `property_id`, `outcome`, `reason_code`, `ip_hash`, `request_id`, `created_at`). Raw OTPs, passwords, tokens, phone numbers, and email addresses are structurally excluded.

### Separate Database Permissions (Database-Enforced Lifecycle — No Direct DML Bypass)

Runtime roles must **not** receive unrestricted `INSERT`/`UPDATE`/`DELETE` privileges on `audit_spool.events`. All state creation, lease transitions, and pruning go through narrowly scoped **`SECURITY DEFINER`** functions owned by dedicated **`NOLOGIN`** owner roles (`SET search_path = pg_catalog, audit_spool, pg_temp`, fully qualified references, `REVOKE ALL ... FROM PUBLIC` and `GRANT EXECUTE` in the same transaction as `CREATE FUNCTION`, no dynamic SQL).

| Identity | Minimum Permissions | Purpose |
| --- | --- | --- |
| `pgapp_audit_spool_producer` | `EXECUTE` on `audit_spool.insert_spool_event(event_id, event_class, payload_hash, key_id, nonce, ciphertext, schema_version)` only (no direct table `INSERT`/`UPDATE`/`DELETE`) | Validates `event_class IN ('queued', 'prepared')`, derives initial `state = event_class`, validates `payload_hash`/required fields, detects same-ID/different-hash conflicts, returns existing event identity on legitimate retry |
| `pgapp_audit_spool_consumer` | `SELECT` + `EXECUTE` on lifecycle functions only (**no direct table `UPDATE`/`DELETE`**): `claim_spool_events`, `ack_spool_event`, `retry_spool_event`, `mark_spool_dead_letter`, `mark_spool_orphan_candidate` | Database enforces allowed state transitions and `(lease_token, lease_generation)` fencing on every mutation — a buggy/compromised worker cannot skip states, steal leases, or ack unprocessed rows |
| `pgapp_audit_spool_retention` | `EXECUTE` on `audit_spool.prune_spool_events(...)` only (**no direct table `DELETE`**) | Fixed predicate (`state IN ('acked', 'orphaned')` past min retention), hard max batch size, audited execution counts; separates `orphaned` payload clearing from metadata retention |
| `pgapp_audit_spool_function_owner` (`NOLOGIN`) | Minimum `SELECT (state, created_at, acked_at)` + `DELETE` (retention) and column-scoped `INSERT`/`UPDATE` (producer/consumer functions) on `audit_spool.events` | Dedicated function owner; cannot log in directly |
| Migration owner | DDL | Schema migrations only — never runtime |
| **Primary DB replay role** | `INSERT`/`SELECT` on `public.auth_audit_events`, `SELECT`/`DELETE` on `public.auth_audit_spool_receipts` | Distinct from spool roles; RLS-scoped so it cannot modify unrelated authentication records; spool credentials grant **no** primary DB access |

*(Note: A permanent `CHECK (state = event_class)` constraint is **not** used because valid events must transition `prepared → leased → retry → leased → acked`. Instead, `insert_spool_event(...)` enforces the initial state at insert time, and the consumer lifecycle functions enforce all subsequent transitions.)*

**`SECURITY DEFINER` function hardening contract (mandatory for all spool functions):**
- `SET search_path = pg_catalog, audit_spool, pg_temp` on every function definition.
- Fully qualify every table and function reference.
- Owned by dedicated **`NOLOGIN`** `pgapp_audit_spool_function_owner` holding only the exact columns needed (`SELECT (state, created_at, acked_at)` + `DELETE` for pruning, etc.).
- `REVOKE ALL ON FUNCTION ... FROM PUBLIC;` and explicit `GRANT EXECUTE` executed in the **same transaction** as `CREATE FUNCTION`.
- Prohibit dynamic SQL (`EXECUTE`) unless separately justified and parameterized.
- Enforce a hard maximum batch size and minimum retention period inside `prune_spool_events(...)`; record audited execution counts.
- Separate `orphaned` payload clearing from metadata retention.

TLS (`sslmode=require` or stricter) is mandatory on all spool connections.

---

## 9. Zero-Loss JSONL Migration & Cutover Barrier

1. Deploy code supporting both `file` and `postgres` backends (keeping `file` active initially).
2. Provision the independent spool Neon project in **Singapore** (`aws-ap-southeast-1`) with the 3 split runtime roles.
3. **Cutover barrier (mandatory):**
   - Stop accepting new fallback writes to the old JSONL file (brief maintenance fence or drain old writer process cleanly to exit).
   - Capture final file checksum and byte boundary.
4. Import every valid JSONL record into the Postgres spool preserving original `event_id`, computing `payload_hash`, encrypting with the active `key_id`, and marking `prepared` vs `queued`.
5. **Verify beyond row counts:** Verify exact set equality of `event_id`s, `payload_hash`es, and `prepared`/`queued` states against the frozen JSONL snapshot, and reconcile all `prepared` events against `public.auth_audit_spool_receipts`.
6. Switch `AUTH_AUDIT_SPOOL_BACKEND=postgres` and start/deploy replicas.
7. Retain the original JSONL archive read-only through the acceptance window before secure deletion.

---

## 10. Durability Contract, Provider Verification & DR Objectives (P0-04)

Distinguish three **separate** durability claims (do **not** conflate them):

| Layer | Contract | Note |
| --- | --- | --- |
| **1. Acknowledged `Prepare()`** | Returned `nil` only after PostgreSQL commits to spool WAL storage (`synchronous_commit = on`). | Protects against single-process crash and primary DB rollback/outage. |
| **2. Provider failover durability** | Bounded by the actual Neon storage replication & regional availability guarantees of the chosen tier/region. | Must be explicitly verified against provider SLA before claiming zero-loss under regional disaster. **If the spool loses acknowledged writes during a regional catastrophe, primary receipts (`event_id`, `event_type`, `created_at`) cannot reconstruct the lost payload.** |
| **3. Backup / PITR objectives** | **Target objectives** (not yet tested guarantees): PITR retention ≥ 24h (staging) / ≥ 7d (prod); target RTO ≤ 15m; target RPO depends on verified provider WAL durability (do **not** advertise `RPO ≤ 1m` alongside an unconditional no-loss guarantee). | Must be validated by a real restore drill before production sign-off. |

---

## 11. Metrics & Alerting

- `auth_audit_spool_pending_count{backend,event_class}`
- `auth_audit_spool_oldest_age_seconds{backend,event_class}`
- `auth_audit_spool_orphan_candidate_count`
- `auth_audit_spool_dead_letter_count`
- `auth_audit_spool_prepare_total{outcome}` (`ok`, `error`, `ambiguous_resolved`)
- `auth_audit_spool_flush_total{outcome}` (`acked`, `orphan_candidate`, `retry`, `dead_letter`, `fencing_conflict`, `payload_hash_conflict`)
- `auth_audit_spool_receipt_cleanup_errors_total`

**Hard principle:** Never discard an authentication audit event solely because a receipt is temporarily invisible, a transaction is still running, or a delivery acknowledgement failed.

---

## Acceptance Tests (Required Before Production Sign-Off)

| Test | Pass Condition |
| --- | --- |
| Primary DB truly unavailable during `prepared` fallback | Business `tx` fails closed; event **not** falsely replayed as committed |
| Primary `tx` stays open longer than old 60s grace | `prepared` event is **not** deleted prematurely |
| Audit insert commits, receipt deletes, spool ACK fails | Retry detects existing `auth_audit_events(id)` + matching hash and safely acks |
| Receipt cleanup fails | Error logged + metric incremented; recoverable by sweeper (never ignored) |
| Event ID reused with different payload | Critical integrity alert + `dead_letter`; no silent acceptance |
| Two consumers claim concurrently | Only valid `(lease_token, lease_generation)` can transition |
| Stale worker acknowledges after lease expiry | `0` rows affected; `fencing_conflict` metric incremented |
| Spool DB drops connection after commit | Retry resolves ambiguous commit by original `event_id` + `payload_hash` |
| JSONL writes attempted during migration | Cutover barrier prevents omitted events; IDs + hashes + states match |
| Key rotation during backlog | Pending rows encrypted with old `key_id` remain decryptable |
| Producer attempts to create `acked` event (PG17+) | Database rejects it via `insert_spool_event(...)` |
| Consumer attempts direct lifecycle `UPDATE` (PG17+) | Database denies permission |
| Consumer acks with stale fencing generation (PG17+) | `0` rows changed via `ack_spool_event(...)` |
| Retention function called for unauthorized state (PG17+) | No deletion |
| Retention login attempts direct `DELETE` (PG17+) | Permission denied |

## Crisis Scenario (Final Review Verification)

Two Singapore API replicas write `prepared` events to the independent spool:
1. Primary DB becomes unavailable for `E1`: receipt cannot commit, business `tx` fails closed; `E1` is **retained** until finality is proven (never replayed as committed, never silently deleted).
2. Business transaction `T2` stays open longer than the old 60s grace window: `E2` stays untouched in `prepared`/`retry` because `orphan_finality_threshold` exceeds enforced max `tx` lifetime.
3. Business transaction `T3` commits and Replica A inserts `E3` into `auth_audit_events`, then loses its lease before spool ack: Replica B claims `E3` with `lease_generation = N+1`, sees `E3` already exists with matching `payload_hash`, safely acks, and cleans up the receipt observably. Replica A's late ack affects `0` rows.

## Open Prerequisites Before Implementation

- [ ] Review & approve ADR-039 rev 5.
- [ ] Update `.10x/adrs/_index.md` and `docs/adr/README.md` upon approval.
- [ ] Close remaining Gate 1 items (bootstrap pool-failure/cleanup integration test + Linux CI `-race`).
- [ ] Verify Neon storage durability & PITR settings for the intended staging/production spool tier.
