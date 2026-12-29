# Bulk Mark-Paid — DBA Schema, Locking & Migration Assessment

**Date:** 2026-12-29
**Feature:** `bulk-mark-paid`
**Status:** Proposed (Phase 2 amended to resolve C1–C5, B1–B4, and C6–C8 review findings; awaiting final review before Phase 4 authorization)
**Canonical ADR:** `docs/adr/038-bulk-mark-paid-atomic-batch.md`
**Canonical Spec:** `.10x/specs/2026-12-29-bulk-mark-paid-design.md`
**Target Migrations:** `migrations/196_bulk_mark_paid_batches.sql`, `migrations/197_payments_batch_ref_index.sql`, and `migrations/198_validate_payments_bulk_batch_fk.sql` (not yet written — Phase 4 only)

---

## 1. Verified `div_dev` Schema & Role Baseline

Every constraint, role, and policy in this document was verified directly against `div_dev`:
- `payments` (`migrations/001_initial.sql`, `045`, `046`, `141`, `163`, `180`): `045` adds `payments.property_id`, and `046_remediate_p0_invariants.sql:124-125` sets `property_id SET NOT NULL` **conditionally** (`IF NOT EXISTS (SELECT 1 FROM payments WHERE property_id IS NULL)`). Because migrations alone do not unconditionally prove `NOT NULL` in every live catalog, Migration `196` unconditionally adds `chk_payment_batch_requires_property CHECK (batch_ref IS NULL OR property_id IS NOT NULL) NOT VALID`, validated in Migration `198`, closing the PostgreSQL `MATCH SIMPLE` NULL-property composite FK loophole (`uq_payments_id_property UNIQUE (id, property_id)` also exists from `180`).
- Runtime roles (`internal/postgres/dbtx.go:57-73, 394-404`, `migrations/058, 069, 138, 144, 185, 188, 192, 194`): `pgapp_app`, `pgapp_maint`, `pgapp_worker`, `pgapp_platform_ops`. `migrations/144_role_inheritance_and_audit_access_fix.sql` enforces `WITH INHERIT FALSE, SET TRUE` on `pgapp_app` membership for `pgapp_maint` and `pgapp_worker` so `pgapp_maint` does not passively inherit `pgapp_app` privileges.
- Inherited default privileges (`migrations/057, 058, 069`): `ALTER DEFAULT PRIVILEGES` automatically grants table DML to `pgapp_app`, `pgapp_maint`, and `pgapp_worker` on newly created tables. Therefore, `196_bulk_mark_paid_batches.sql` MUST explicitly `REVOKE ALL` from `PUBLIC, pgapp_app, pgapp_worker, pgapp_platform_ops, pgapp_maint` before issuing minimal grants (pattern: `migrations/192_webhook_idempotency_claims_rls.sql`).
- PG18 OR short-circuit trap (`migrations/183, 188, 189`): RLS expressions combining `IS NULL` and `::uuid` MUST wrap `NULLIF(current_setting('app.current_property_id', true), '')` inside the `::uuid` cast so empty-string GUC resets never raise `SQLSTATE 22P02`.
- Migration static linter (`internal/postgres/migration_gate07_test.go:264-276`): Migrations `> 193` MUST use `SET LOCAL lock_timeout = '5s';` (never session-level `SET lock_timeout`), and `CREATE INDEX` on existing tables MUST use `CONCURRENTLY` in a separate `-- migrate:no-transaction` single-statement migration.
- Non-transactional runner (`internal/postgres/db.go:447-505`): `-- migrate:no-transaction` files MUST contain exactly one SQL statement and MUST execute over an unpooled direct connection (`DIRECT_URL` / `DATABASE_URL_UNPOOLED`); `Migrate()` fails closed on `-pooler.` / PgBouncer endpoints.
- Background workers (`internal/app/bootstrap.go:982-1032`, `cmd/*`): `runDaily` acquires distributed lease `jobs.AcquireJobLockFenced(ctx, bg.maintPool, "daily_cleanup")` (`bootstrap.go:983`) on `maintPool` (`pgapp_maint`), and `BulkMarkPaidRepo.ExpireAndCleanup` MUST execute inside `postgres.WithinMaintTx` (`dbtx.go:394-404`, `WithinMaintTx` at `398`, `SET LOCAL ROLE pgapp_maint` + `SELECT current_user = 'pgapp_maint'`). Zero `pgapp_worker` jobs touch `bulk_mark_paid_batches`.

---

## 2. Authoritative Migration `196_bulk_mark_paid_batches.sql` DDL

```sql
-- Migration 196: Create bulk_mark_paid_batches with FORCE ROW LEVEL SECURITY,
-- composite property-scoped idempotency/batch invariants, and payments.batch_ref linkage.

SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS public.bulk_mark_paid_batches (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    batch_ref               TEXT NOT NULL,
    property_id             UUID NOT NULL REFERENCES public.properties(id),
    actor_user_id           UUID NOT NULL REFERENCES public.users(id),
    status                  TEXT NOT NULL CHECK (status IN ('previewed', 'confirmed', 'expired', 'conflicted')),
    due_ids                 UUID[] NOT NULL CHECK (CARDINALITY(due_ids) BETWEEN 1 AND 50),
    snapshot_items          JSONB NOT NULL,
    payload_hash            TEXT NOT NULL,
    expected_total_paise    BIGINT NOT NULL CHECK (expected_total_paise > 0),
    idempotency_key         TEXT,
    request_fingerprint     TEXT,
    settled_count           INT,
    total_settled_paise     BIGINT,
    committed_response_json JSONB,
    expires_at              TIMESTAMPTZ NOT NULL,
    confirmed_at            TIMESTAMPTZ,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT uq_bulk_mark_paid_batches_batch_ref
        UNIQUE (batch_ref),
    CONSTRAINT uq_bulk_mark_paid_batches_property_batch_ref
        UNIQUE (property_id, batch_ref),
    CONSTRAINT uq_bulk_mark_paid_idempotency
        UNIQUE (property_id, actor_user_id, idempotency_key),
    CONSTRAINT chk_bulk_mark_paid_confirmed_fields CHECK (
        (
            status = 'confirmed'
            AND idempotency_key IS NOT NULL
            AND request_fingerprint IS NOT NULL
            AND settled_count IS NOT NULL
            AND total_settled_paise IS NOT NULL
            AND committed_response_json IS NOT NULL
            AND confirmed_at IS NOT NULL
        )
        OR (
            status IN ('previewed', 'expired', 'conflicted')
            AND idempotency_key IS NULL
            AND request_fingerprint IS NULL
            AND settled_count IS NULL
            AND total_settled_paise IS NULL
            AND committed_response_json IS NULL
            AND confirmed_at IS NULL
        )
    )
);

-- Supporting indexes (property_id is already leading column of uq_bulk_mark_paid_batches_property_batch_ref
-- and uq_bulk_mark_paid_idempotency; add actor_user_id FK index and expiry/status sweep index).
CREATE INDEX IF NOT EXISTS idx_bulk_mark_paid_batches_prop_status_exp
    ON public.bulk_mark_paid_batches (property_id, status, expires_at);

CREATE INDEX IF NOT EXISTS idx_bulk_mark_paid_batches_actor_user_id
    ON public.bulk_mark_paid_batches (actor_user_id);

-- Counter inherited ALTER DEFAULT PRIVILEGES (migrations 057/058/069) before applying least-privilege grants.
REVOKE ALL PRIVILEGES ON TABLE public.bulk_mark_paid_batches
    FROM PUBLIC, pgapp_app, pgapp_worker, pgapp_platform_ops, pgapp_maint;

GRANT SELECT, INSERT, UPDATE ON TABLE public.bulk_mark_paid_batches TO pgapp_app;
GRANT SELECT, UPDATE, DELETE ON TABLE public.bulk_mark_paid_batches TO pgapp_maint;

-- pgapp_worker and pgapp_platform_ops intentionally receive ZERO grants and ZERO policies.
ALTER TABLE public.bulk_mark_paid_batches ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.bulk_mark_paid_batches FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS bulk_mark_paid_batches_app_select ON public.bulk_mark_paid_batches;
DROP POLICY IF EXISTS bulk_mark_paid_batches_app_insert ON public.bulk_mark_paid_batches;
DROP POLICY IF EXISTS bulk_mark_paid_batches_app_update ON public.bulk_mark_paid_batches;
DROP POLICY IF EXISTS bulk_mark_paid_batches_maint_select ON public.bulk_mark_paid_batches;
DROP POLICY IF EXISTS bulk_mark_paid_batches_maint_update ON public.bulk_mark_paid_batches;
DROP POLICY IF EXISTS bulk_mark_paid_batches_maint_delete ON public.bulk_mark_paid_batches;

-- pgapp_app: strictly property-scoped. Do NOT add `AND status = 'previewed'` to the UPDATE
-- USING clause: PostgreSQL evaluates FOR UPDATE policies during `SELECT ... FOR UPDATE`,
-- which would hide `confirmed` and `expired` rows from C4 Steps 0a/0b (breaking `200` pre-OTP
-- replay, `409 bulkIdempotencyConflict`, `409 bulkBatchAlreadyConfirmed`, and `410 bulkPreviewExpired`).
-- Confirmed-row immutability and full state-transition rules are enforced instead by
-- `trg_bulk_mark_paid_batches_lifecycle` below (plus `WHERE status = 'previewed'` on Confirm's UPDATE statement).
CREATE POLICY bulk_mark_paid_batches_app_select ON public.bulk_mark_paid_batches
    FOR SELECT
    TO pgapp_app
    USING (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

CREATE POLICY bulk_mark_paid_batches_app_insert ON public.bulk_mark_paid_batches
    FOR INSERT
    TO pgapp_app
    WITH CHECK (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

CREATE POLICY bulk_mark_paid_batches_app_update ON public.bulk_mark_paid_batches
    FOR UPDATE
    TO pgapp_app
    USING (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    )
    WITH CHECK (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

-- pgapp_maint: PG18 NULLIF guard; allowing NULLIF(current_setting('app.current_property_id', true), '') IS NULL
-- is INTENTIONAL for global cross-property `runDaily` maintenance cleanup and is strictly restricted to the
-- verified `pgapp_maint` role (never `pgapp_app`, where an unset GUC fails closed to NULL / 0 rows).
-- Maintenance UPDATE transitions stale previewed -> expired only;
-- maintenance DELETE is strictly restricted to status = 'expired' AND expires_at <= statement_timestamp() - INTERVAL '90 days'
-- (90-day operational retention proposal; active 'previewed', premature 'expired', 'confirmed',
-- and 'conflicted' audit rows cannot be deleted even by pgapp_maint).
CREATE POLICY bulk_mark_paid_batches_maint_select ON public.bulk_mark_paid_batches
    FOR SELECT
    TO pgapp_maint
    USING (
        NULLIF(current_setting('app.current_property_id', true), '') IS NULL
        OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

CREATE POLICY bulk_mark_paid_batches_maint_update ON public.bulk_mark_paid_batches
    FOR UPDATE
    TO pgapp_maint
    USING (
        (
            NULLIF(current_setting('app.current_property_id', true), '') IS NULL
            OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        )
        AND status = 'previewed'
    )
    WITH CHECK (
        (
            NULLIF(current_setting('app.current_property_id', true), '') IS NULL
            OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        )
        AND status = 'expired'
    );

CREATE POLICY bulk_mark_paid_batches_maint_delete ON public.bulk_mark_paid_batches
    FOR DELETE
    TO pgapp_maint
    USING (
        (
            NULLIF(current_setting('app.current_property_id', true), '') IS NULL
            OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        )
        AND status = 'expired'
        AND expires_at <= statement_timestamp() - INTERVAL '90 days'
    );

-- B1 State-Transition, Expiry & Immutability Guard: enforces valid lifecycle transitions across ALL roles
-- (INSERT previewed-only with NULL confirmation fields; UPDATE previewed -> confirmed|expired|conflicted
-- with immutable snapshot columns, clock_timestamp() >= OLD.expires_at barrier raising 'bulk_mark_paid preview expired',
-- and state-specific confirmation-field NULL/NOT-NULL consistency; DELETE expired >= 90 days post-expires_at only;
-- confirmed and conflicted are immutable and retained indefinitely).
CREATE OR REPLACE FUNCTION public.enforce_bulk_mark_paid_batches_lifecycle()
RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'previewed' THEN
            RAISE EXCEPTION 'bulk_mark_paid_batches INSERT must start in previewed status (got %)', NEW.status
                USING ERRCODE = 'check_violation';
        END IF;
        IF NEW.idempotency_key IS NOT NULL
            OR NEW.request_fingerprint IS NOT NULL
            OR NEW.settled_count IS NOT NULL
            OR NEW.total_settled_paise IS NOT NULL
            OR NEW.committed_response_json IS NOT NULL
            OR NEW.confirmed_at IS NOT NULL THEN
            RAISE EXCEPTION 'bulk_mark_paid_batches INSERT must not pre-populate confirmation fields'
                USING ERRCODE = 'check_violation';
        END IF;
        RETURN NEW;
    END IF;

    IF TG_OP = 'DELETE' THEN
        IF OLD.status <> 'expired'
            OR OLD.expires_at > statement_timestamp() - INTERVAL '90 days' THEN
            RAISE EXCEPTION 'bulk_mark_paid_batches row % in status % (expires_at %) cannot be deleted before 90-day expired retention window', OLD.batch_ref, OLD.status, OLD.expires_at
                USING ERRCODE = 'check_violation';
        END IF;
        RETURN OLD;
    END IF;

    -- TG_OP = 'UPDATE'
    IF OLD.status <> 'previewed' THEN
        RAISE EXCEPTION 'bulk_mark_paid_batches row % in terminal status % is immutable', OLD.batch_ref, OLD.status
            USING ERRCODE = 'check_violation';
    END IF;

    IF NEW.status NOT IN ('confirmed', 'expired', 'conflicted') THEN
        RAISE EXCEPTION 'bulk_mark_paid_batches invalid transition from previewed to %', NEW.status
            USING ERRCODE = 'check_violation';
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id
        OR NEW.batch_ref IS DISTINCT FROM OLD.batch_ref
        OR NEW.property_id IS DISTINCT FROM OLD.property_id
        OR NEW.actor_user_id IS DISTINCT FROM OLD.actor_user_id
        OR NEW.due_ids IS DISTINCT FROM OLD.due_ids
        OR NEW.snapshot_items IS DISTINCT FROM OLD.snapshot_items
        OR NEW.payload_hash IS DISTINCT FROM OLD.payload_hash
        OR NEW.expected_total_paise IS DISTINCT FROM OLD.expected_total_paise
        OR NEW.expires_at IS DISTINCT FROM OLD.expires_at
        OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'bulk_mark_paid_batches snapshot columns are immutable on UPDATE for %', OLD.batch_ref
            USING ERRCODE = 'check_violation';
    END IF;

    IF NEW.status = 'confirmed' AND clock_timestamp() >= OLD.expires_at THEN
        RAISE EXCEPTION 'bulk_mark_paid preview expired'
            USING ERRCODE = 'check_violation',
                  CONSTRAINT = 'chk_bulk_mark_paid_preview_not_expired';
    END IF;

    IF NEW.status = 'confirmed' THEN
        IF NEW.idempotency_key IS NULL
            OR NEW.request_fingerprint IS NULL
            OR NEW.settled_count IS NULL
            OR NEW.total_settled_paise IS NULL
            OR NEW.committed_response_json IS NULL
            OR NEW.confirmed_at IS NULL THEN
            RAISE EXCEPTION 'bulk_mark_paid_batches confirmed transition requires all confirmation fields for %', OLD.batch_ref
                USING ERRCODE = 'check_violation';
        END IF;
    ELSE
        -- NEW.status IN ('expired', 'conflicted')
        IF NEW.idempotency_key IS NOT NULL
            OR NEW.request_fingerprint IS NOT NULL
            OR NEW.settled_count IS NOT NULL
            OR NEW.total_settled_paise IS NOT NULL
            OR NEW.committed_response_json IS NOT NULL
            OR NEW.confirmed_at IS NOT NULL THEN
            RAISE EXCEPTION 'bulk_mark_paid_batches status % requires NULL confirmation fields for %', NEW.status, OLD.batch_ref
                USING ERRCODE = 'check_violation';
        END IF;
    END IF;

    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_bulk_mark_paid_batches_immutable ON public.bulk_mark_paid_batches;
DROP TRIGGER IF EXISTS trg_bulk_mark_paid_batches_lifecycle ON public.bulk_mark_paid_batches;
CREATE TRIGGER trg_bulk_mark_paid_batches_lifecycle
    BEFORE INSERT OR UPDATE OR DELETE ON public.bulk_mark_paid_batches
    FOR EACH ROW
    EXECUTE FUNCTION public.enforce_bulk_mark_paid_batches_lifecycle();

-- Additive nullable linkage on payments + unconditional NULL-property guard (B2) + composite DB-enforced
-- property isolation FK (both added NOT VALID in 196; validated separately in Migration 198 under
-- SHARE UPDATE EXCLUSIVE after 196 commits).
ALTER TABLE public.payments
    ADD COLUMN IF NOT EXISTS batch_ref TEXT;

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint
        WHERE conrelid = 'public.payments'::regclass
          AND conname = 'chk_payment_batch_requires_property'
    ) THEN
        ALTER TABLE public.payments
            ADD CONSTRAINT chk_payment_batch_requires_property
            CHECK (
                batch_ref IS NULL
                OR property_id IS NOT NULL
            )
            NOT VALID;
    END IF;

    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint
        WHERE conrelid = 'public.payments'::regclass
          AND conname = 'fk_payments_bulk_batch'
    ) THEN
        ALTER TABLE public.payments
            ADD CONSTRAINT fk_payments_bulk_batch
            FOREIGN KEY (property_id, batch_ref)
            REFERENCES public.bulk_mark_paid_batches (property_id, batch_ref)
            ON DELETE RESTRICT
            NOT VALID;
    END IF;
END;
$$;
```

### Design Notes on `196` Constraints & Outbox Tables
1. **Composite FK (`fk_payments_bulk_batch`) & Unconditional NULL-Property Guard (B2)**: Because PostgreSQL `MATCH SIMPLE` skips composite FK checks if *any* column is `NULL` (`batch_ref IS NULL` for non-bulk payments), a row with `batch_ref IS NOT NULL` and `property_id IS NULL` would bypass the composite FK if `payments.property_id` lacked `NOT NULL` (since Migration `046` set `NOT NULL` conditionally). Adding `chk_payment_batch_requires_property CHECK (batch_ref IS NULL OR property_id IS NOT NULL) NOT VALID` in `196` and validating it in `198` closes this loophole unconditionally while permitting existing non-bulk rows (`batch_ref IS NULL`) with zero backfill. `ON DELETE RESTRICT` provides hard storage-engine protection against deleting any referenced batch.
2. **Idempotency Uniqueness (`uq_bulk_mark_paid_idempotency`)**: Defined as `UNIQUE (property_id, actor_user_id, idempotency_key)` using standard SQL `NULLS DISTINCT` semantics so multiple unconfirmed `previewed` rows (`idempotency_key IS NULL`) coexist freely while any non-null `(property_id, actor_user_id, idempotency_key)` tuple is strictly unique.
3. **Three-Mechanism Event & Outbox Separation (C7)**:
   - `events` — persisted domain events (`events.NewPostgresPublisher(EventRepo.WithTx(tx))`).
   - `ledger_outbox_events` — durable financial journal mirroring enqueued inside `PaymentRepo.Create` (`pgapp_app`) and recovered idempotently by `LedgerOutboxWorker` (`internal/finance/ledger_outbox_worker.go` / `ledger_worker.go`), even if the process crashes after `COMMIT` before the fast post-commit `fireSettle` callback executes.
   - `outbox_events` — application notifications & external delivery (`OutboxRepo.InsertOutboxEventTx`, `migrations/131_outbox_app_least_privilege.sql` already grants `SELECT, INSERT` + sequence `USAGE` to `pgapp_app`; drained on `maintPool` as `pgapp_maint`). No grant changes to outbox tables are needed.

---

## 3. Authoritative Migration `197_payments_batch_ref_index.sql` DDL

```sql
-- migrate:no-transaction
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_payments_property_batch_ref
    ON public.payments (property_id, batch_ref)
    WHERE batch_ref IS NOT NULL;
```

- **Why separate single-statement `-- migrate:no-transaction` file:**
  1. `internal/postgres/migration_gate07_test.go:264-276` (`F-P2-03`) forbids non-concurrent `CREATE INDEX` on existing tables (`payments`) in migrations `> 193`.
  2. `internal/postgres/db.go:447-464` enforces one SQL statement per `-- migrate:no-transaction` file so PostgreSQL does not wrap multi-statement queries in an implicit transaction (`SQLSTATE 25001`).
  3. **Operator requirement:** `db.go:467-473` fails closed if `-- migrate:no-transaction` runs against a pooled endpoint (`-pooler.` / PgBouncer / simple protocol). `cmd/migrate`, `AUTO_MIGRATE=1`, and `REQUIRE_DB=1` test runs applying `197` MUST provide an unpooled `DIRECT_URL` / `DATABASE_URL_UNPOOLED`.
- **C6 Failed Concurrent Index Recovery Procedure (NOT Automatic):** If `CREATE INDEX CONCURRENTLY` fails mid-build (e.g., lock timeout, connection drop, or cancellation), PostgreSQL leaves an **invalid** index (`pg_index.indisvalid = false`). A naive retry of `CREATE INDEX CONCURRENTLY IF NOT EXISTS` will **silently skip** because the index name already exists. Operators MUST run this 5-step recovery before considering Migration `197` complete:
  1. Inspect index validity: `SELECT c.relname, i.indisvalid, i.indisready FROM pg_class c JOIN pg_index i ON i.indexrelid = c.oid WHERE c.relname = 'idx_payments_property_batch_ref';`
  2. Confirm whether `indisvalid = false`.
  3. Drop the invalid index online over unpooled `DIRECT_URL`: `DROP INDEX CONCURRENTLY IF EXISTS public.idx_payments_property_batch_ref;`
  4. Re-run `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_payments_property_batch_ref ON public.payments (property_id, batch_ref) WHERE batch_ref IS NOT NULL;` over `DIRECT_URL`.
  5. Re-run step 1 and verify `indisvalid = true` and `indisready = true` before recording migration completion.

---

## 3A. Authoritative Migration `198_validate_payments_bulk_batch_fk.sql` DDL

```sql
SET LOCAL lock_timeout = '5s';

ALTER TABLE public.payments
    VALIDATE CONSTRAINT chk_payment_batch_requires_property;

ALTER TABLE public.payments
    VALIDATE CONSTRAINT fk_payments_bulk_batch;
```

- **Why both `VALIDATE CONSTRAINT` statements MUST live in `198` (not `196`):** In `196`, `ALTER TABLE public.payments ADD COLUMN IF NOT EXISTS batch_ref TEXT;` acquires `ACCESS EXCLUSIVE` on `payments` and holds that lock until `196`'s transaction commits. Placing `VALIDATE CONSTRAINT` in `196` would force full-table scans under `196`'s already-held `ACCESS EXCLUSIVE` lock, blocking all concurrent reads and writes on `payments`. Moving both `VALIDATE CONSTRAINT` statements (`chk_payment_batch_requires_property` and `fk_payments_bulk_batch`) into `198` after `196` (and `197`) commits ensures both run strictly under `SHARE UPDATE EXCLUSIVE`, permitting concurrent `SELECT`, `INSERT`, `UPDATE`, and `DELETE` on `payments`. Note that `196` still acquires a brief metadata lock (`NOT VALID` does not mean lock-free) and MUST be tested under concurrent OLTP traffic.

---

## 4. C1 Lock Hierarchy & Cross-Path Deadlock Analysis

All participating concurrent writers acquire row locks strictly in monotonic level order inside a single PostgreSQL transaction:

| Lock Level | Object / Resource | Bulk Mark-Paid Confirm (`pgapp_app`) | Cashfree `ClaimInitiatingIntent` (`intent_repo.go:265-350`) | Webhook `SettleGatewayOrder` (`order_settlement.go:530-980`) | Receipt & Quarantine Resolution (`payment_repo.go:891-1120`, `handlers_owner_unapplied.go:416-580`) |
|---|---|---|---|---|---|
| **-1** | Transaction Advisory Lock | `pg_advisory_xact_lock(hashtextextended('bulk_mark_paid:' \|\| prop \|\| ':' \|\| actor \|\| ':' \|\| idem_key, 0))` | — | `pg_advisory_xact_lock(hashtextextended('cf_unmatched:' \|\| cf_payment_id, 0))` | — |
| **0a** | Gateway Receipt / Webhook Dedup | — | — | `unmatched_gateway_receipts` (`ORDER BY created_at DESC, id ASC LIMIT 1 FOR UPDATE`), then drop role to `pgapp_app`, `processed_webhook_events` | `unmatched_gateway_receipts` (`WHERE id = $1 FOR UPDATE`) |
| **0b** | Batch Row (short-circuited) | **Step 1a:** `bulk_mark_paid_batches` by `(property_id, actor_user_id, idempotency_key) FOR UPDATE`. **Stop immediately on hit.** **Step 1b (only if 1a empty):** by `(batch_ref, property_id) FOR UPDATE`. | — | — | — |
| **1** | Tenants | `tenants` `WHERE id = ANY($1) AND property_id = $2 ORDER BY id ASC FOR UPDATE` | `tenants` `WHERE id = $1 FOR UPDATE` | `tenants` `WHERE id = $1 FOR UPDATE` | `tenants` `WHERE id = $1 FOR UPDATE` |
| **2** | Dues | `dues` `WHERE id = ANY($1) AND property_id = $2 ORDER BY due_date ASC, id ASC FOR UPDATE` | `dues` `WHERE id = ANY($1) ORDER BY due_date ASC, id ASC FOR UPDATE` | `dues` via `GetDuesSnapshot` (`ORDER BY due_date ASC, id ASC`) | Refund path locks `dues` after `tenants`; credit path skips `dues` |
| **2.5a** | Quarantine Queue | `payment_intent_quarantine` `WHERE status <> 'resolved' AND due_ids && $1::uuid[] ORDER BY created_at ASC, id ASC FOR UPDATE` (**no `LIMIT 1`**; scan & retain all matching rows) | **Phase 4 C8 fix (`intent_repo.go:330` initial check AND `:488` post-supersession check):** update BOTH sites from `ORDER BY created_at ASC LIMIT 1 FOR UPDATE` to `ORDER BY created_at ASC, id ASC FOR UPDATE` and scan all matching unresolved rows | — | — |
| **2.5b** | Payment Intents | `payment_intents` `WHERE status IN ('initiating','created','dispatch_unknown','needs_review','paid') AND (due_id = ANY($1) OR id IN (SELECT payment_intent_id FROM payment_intent_dues WHERE due_id = ANY($1))) ORDER BY id ASC FOR UPDATE` | `payment_intents` (`FOR UPDATE`) | `payment_intents` (`FOR UPDATE`) | — |
| **2.6** | Step-Up OTP Consumption | `txCtx := postgres.ContextWithTx(ctx, tx)` -> `VerifyStepUpOTPSpecific` -> `IncrementAttempts` (`r.pool`) -> `otp_requests` (`UPDATE ... SET used = TRUE WHERE id = $1 AND used = FALSE` via `TxFromContext(txCtx)`) | — | — | — |
| **3** | Financial & Audit Writes | `dues` UPDATE -> `PaymentRepo.Create` (`payments` INSERT w/ `batch_ref` + `payment_allocations` upsert + `ledger_outbox_events` INSERT) -> `events` INSERT -> `outbox_events` INSERT -> `bulk_mark_paid_batches` UPDATE (`status='confirmed'`) | `payment_intents` INSERT (`initiating`) + `payment_intent_dues` INSERT | `dues` UPDATE -> `PaymentRepo.Create` -> `payment_intents` UPDATE | `payments` / `payment_allocations` / `gateway_refunds` -> `unmatched_gateway_receipts` UPDATE -> `resolveQuarantineIfReceiptsAreClosed` (`payment_intent_quarantine` UPDATE at end) |

### Deadlock-Freedom Proof
1. **No cycle between two Bulk Confirm transactions:** Level -1 serializes identical `(property_id, actor_user_id, idempotency_key)` requests before any table lock. For distinct keys, Step 1a vs Step 1b strictly locks at most **one** `bulk_mark_paid_batches` row per tx (short-circuit prevents locking row K then row B). Overlapping dues acquire `tenants` in `id ASC` order, then `dues` in `(due_date ASC, id ASC)` order, then `payment_intent_quarantine` in `(created_at ASC, id ASC)` order (`id` is `BIGSERIAL PRIMARY KEY`, breaking timestamp ties), then `payment_intents` in `id ASC` order.
2. **No cycle with Cashfree `ClaimInitiatingIntent`:** Both paths lock `tenants (id ASC)` -> `dues (due_date ASC, id ASC)` -> `payment_intent_quarantine (created_at ASC, id ASC)` -> `payment_intents (id ASC)`. Fixing `intent_repo.go:330-335,488-493` eliminates non-deterministic `created_at` tie ordering on quarantine rows.
3. **No cycle with Webhook Settlement (`SettleGatewayOrder`):** Webhook holds `unmatched_gateway_receipts` (Level 0a, disjoint from Bulk Confirm) before `tenants -> dues -> payment_intents` (Levels 1 -> 2 -> 2.5b), matching Bulk Confirm's downward order.
4. **No cycle with Receipt & Quarantine Resolution:** `ResolveUnmatchedReceiptAsCredit` and `processRefundUnappliedReceipt` lock `unmatched_gateway_receipts` -> `tenants` -> (`dues` -> `payments`) -> and update `payment_intent_quarantine` *at the end* (`resolveQuarantineIfReceiptsAreClosed`), never acquiring `tenants` or `dues` while holding a `payment_intent_quarantine` lock.

---

## 5. Cleanup Protection & Forward Recovery Strategy

1. **Automated Cleanup (`runDaily` via `postgres.WithinMaintTx` as `pgapp_maint` in `internal/app/bootstrap.go:982-1032`, `AcquireJobLockFenced` at `983`):**
   - **Operational Retention Proposal Notice:** The **90-day** post-expiry window below (`expires_at <= statement_timestamp() - INTERVAL '90 days'`) is an **operational retention proposal**—it is **not** a verified legal or statutory financial-record retention requirement; **any applicable longer legal, regulatory, tax, or contractual retention requirement takes precedence** and must override automated purge before production rollout.
   - **State & Reference Retention Rules:**
     - `previewed`: **Never deleted** (transitions to `expired` via Step A once `expires_at < statement_timestamp() - INTERVAL '1 hour'`, then waits 90 days past `expires_at`).
     - `expired`: Eligible for deletion **only** when `expires_at <= statement_timestamp() - INTERVAL '90 days'` and unreferenced by `payments`.
     - `conflicted`: **Retained indefinitely** (never deleted; immutable terminal audit record).
     - `confirmed`: **Retained indefinitely** (never deleted; immutable financial/idempotency audit record).
     - Any batch referenced by a payment: **Never deleted** (`fk_payments_bulk_batch ... ON DELETE RESTRICT`).
   - **Authoritative Cleanup SQL (inside `postgres.WithinMaintTx(jobCtx, bg.maintPool, "bulk_mark_paid_cleanup", ...)`):**
     - Step A (expire stale unconfirmed previews — never delete `previewed`):
       ```sql
       UPDATE public.bulk_mark_paid_batches
       SET status = 'expired'
       WHERE status = 'previewed'
         AND expires_at < statement_timestamp() - INTERVAL '1 hour';
       ```
     - Step B (purge expired unconfirmed previews past the 90-day operational retention proposal):
       ```sql
       DELETE FROM public.bulk_mark_paid_batches
       WHERE status = 'expired'
         AND expires_at <= statement_timestamp() - INTERVAL '90 days';
       ```
   - **Four-layer protection against deleting or mutating active, confirmed, conflicted, or premature expired audit records:**
     1. Cleanup `DELETE` strictly filters `status = 'expired' AND expires_at <= statement_timestamp() - INTERVAL '90 days'` (never deletes active `previewed`, premature `expired`, `confirmed`, or `conflicted` rows).
     2. `pgapp_maint` RLS `UPDATE` enforces `status = 'previewed'` -> `status = 'expired'` only; `pgapp_maint` RLS `DELETE` (`bulk_mark_paid_batches_maint_delete`) enforces `status = 'expired' AND expires_at <= statement_timestamp() - INTERVAL '90 days'` only; `pgapp_app` has zero `DELETE` privilege or policy.
     3. `trg_bulk_mark_paid_batches_lifecycle` (`BEFORE INSERT OR UPDATE OR DELETE`) blocks direct non-`previewed` `INSERT`, blocks any `UPDATE` on terminal statuses (`confirmed`, `expired`, `conflicted`) or snapshot-column mutation, enforces `clock_timestamp() >= OLD.expires_at` expiry barrier on `previewed -> confirmed` (`'bulk_mark_paid preview expired'`, `ERRCODE = 'check_violation'` while application Confirm retains HTTP `410` `payment.bulkPreviewExpired`), enforces all 6 confirmation fields `NOT NULL` for `confirmed` and `NULL` for `previewed`/`expired`/`conflicted` (mirroring `chk_bulk_mark_paid_confirmed_fields`), and independently rejects `DELETE` whenever `OLD.status <> 'expired' OR OLD.expires_at > statement_timestamp() - INTERVAL '90 days'` across all roles (even if RLS is bypassed).
     4. `fk_payments_bulk_batch` (`ON DELETE RESTRICT`) + `chk_payment_batch_requires_property` enforce storage-engine referential integrity and property isolation on every referenced batch.
   - **Effective DELETE RLS Composition & `runDaily` Role Privilege Verification (Mandatory):**
     Because PostgreSQL `PERMISSIVE` policies combine with `OR` across all policies matching `DELETE` or `ALL` for the executing role, `PUBLIC`, and any inherited role (`pg_has_role('pgapp_maint', r, 'MEMBER')`), Phase 4/5 MUST verify against live PG17:
     - Query `pg_policies` + `pg_roles` + `pg_auth_members` on `public.bulk_mark_paid_batches` to enumerate all `DELETE`/`ALL` policies applicable to `pgapp_maint`, `PUBLIC`, or any inherited role (including `pgapp_app`, where Migration `144` enforced `WITH INHERIT FALSE, SET TRUE`), asserting `bulk_mark_paid_batches_maint_delete` is the **sole** applicable `DELETE`/`ALL` policy (zero `PUBLIC`, inherited-role, or `USING (true)` bypass policies).
     - Assert `relrowsecurity = true` and `relforcerowsecurity = true` (`FORCE ROW LEVEL SECURITY`) on `public.bulk_mark_paid_batches`.
     - Verify `runDaily` executes via `maintPool` + `postgres.WithinMaintTx` as `pgapp_maint` (`rolsuper = false`, `rolbypassrls = false`, `tableowner <> 'pgapp_maint'`, matching `internal/postgres/guard.go:124-141`).
     - Record live PG17 execution proof under `SET LOCAL ROLE pgapp_maint` demonstrating `DELETE` deletes only `status = 'expired' AND expires_at <= statement_timestamp() - INTERVAL '90 days'` and rejects premature `expired`, `previewed`, `conflicted`, and `confirmed` rows.
2. **Forward Recovery Strategy:**
   - **Pre-production (0 confirmed production batches):** Revert code and issue a new forward migration dropping `idx_payments_property_batch_ref`, `fk_payments_bulk_batch`, `chk_payment_batch_requires_property`, `payments.batch_ref`, `trg_bulk_mark_paid_batches_lifecycle`, `enforce_bulk_mark_paid_batches_lifecycle()`, and `bulk_mark_paid_batches` (never edit applied `196`/`197`/`198` files).
   - **Post-production launch (any confirmed batch exists):** **Forward-fix only.** Never drop `bulk_mark_paid_batches` or `payments.batch_ref`. If a schema defect or operational incident occurs, disable new confirmations via feature/route guard while preserving existing `confirmed` rows for idempotent replay, audit, and `fk_payments_bulk_batch` integrity; repair via additive forward migrations only.

---

## 6. Production-Scale Online Lock & Load Verification Plan

`SET LOCAL lock_timeout = '5s';` alone prevents runaway DDL lock queues from hanging the app, **but is NOT proof of online safety under production load**. Phase 4/5 MUST verify online safety on PG17 across Migrations `196`–`198` as follows:
1. **DDL Lock-Mode Verification (`196` -> `197` -> `198`):**
   - `196` `ADD COLUMN batch_ref TEXT` (no non-constant default): metadata-only `ACCESS EXCLUSIVE` (<1 ms) in PG17.
   - `196` `ADD CONSTRAINT fk_payments_bulk_batch ... NOT VALID`: brief metadata-only check without scanning `payments`; `196` commits immediately without running `VALIDATE CONSTRAINT`.
   - `197` `CREATE INDEX CONCURRENTLY`: acquires `SHARE UPDATE EXCLUSIVE` only, never blocking OLTP reads/writes on `payments`.
   - `198` `VALIDATE CONSTRAINT fk_payments_bulk_batch`: runs in its own transaction after `196` commits, acquiring only `SHARE UPDATE EXCLUSIVE` (permits concurrent `SELECT`, `INSERT`, `UPDATE`, `DELETE` on `payments` while scanning).
2. **Concurrent Production-Scale Load Verification (`REQUIRE_DB=1` + `DIRECT_URL`):**
   - Seed `payments` (e.g., >= 100k rows), `dues`, `tenants`, `payment_intents`, and `payment_intent_quarantine` in a test database.
   - Run continuous concurrent writers (`PaymentRepo.Create`, `ClaimInitiatingIntent`, `BulkCashService.Confirm`) in background goroutines while applying `196` -> `197` -> `198` over `DIRECT_URL`.
   - Assert zero blocked OLTP transactions > 50 ms, zero `deadlock_detected` (`40P01`) errors, and inspect `EXPLAIN (ANALYZE, BUFFERS)` on Level 2.5 quarantine/intent fence queries and `idx_payments_property_batch_ref` lookups to verify index-only / bitmap-index scans (`< 2 ms` per 50-due batch).
3. **Migration Validation (Invalid Existing Data Cannot Silently Pass):**
   - **Pre-existing invalid `payments` rows (`Migration 198`):** Seed invalid `payments` rows (`batch_ref IS NOT NULL AND property_id IS NULL`, and orphan `(property_id, batch_ref)`) before applying `198_validate_payments_bulk_batch_fk.sql`; assert `VALIDATE CONSTRAINT chk_payment_batch_requires_property` fails with `check_violation` (`23514`) and `VALIDATE CONSTRAINT fk_payments_bulk_batch` fails with `foreign_key_violation` (`23503`) rather than silently passing.
   - **Pre-existing invalid `bulk_mark_paid_batches` rows (`chk_bulk_mark_paid_confirmed_fields`):** Because `196` uses `CREATE TABLE IF NOT EXISTS`, Phase 4/5 live PG17 validation MUST prove in an isolated test schema/copy that pre-existing inconsistent rows (`confirmed` with NULL confirmation field; `previewed`/`expired`/`conflicted` with non-NULL confirmation field) fail `ALTER TABLE ... ADD CONSTRAINT chk_bulk_mark_paid_confirmed_fields ... NOT VALID` + `ALTER TABLE ... VALIDATE CONSTRAINT chk_bulk_mark_paid_confirmed_fields` with `SQLSTATE 23514`, and verify fresh `196` execution yields `pg_constraint.convalidated = true` on `chk_bulk_mark_paid_confirmed_fields`.
