# Bulk Mark-Paid — DBA Schema, Locking & Migration Assessment

**Date:** 2026-12-29
**Feature:** `bulk-mark-paid`
**Status:** Proposed (Phase 2 complete; awaiting Phase 3 package approval)
**Canonical ADR:** `docs/adr/038-bulk-mark-paid-atomic-batch.md`
**Target Migration:** `migrations/196_bulk_mark_paid_batches.sql` (not yet written — Phase 4 only)

## Schema Design

### 1. New Table: `bulk_mark_paid_batches`
- `id UUID PRIMARY KEY DEFAULT gen_random_uuid()` — also serves as `otp_requests.batch_id` FK/binding.
- `batch_ref TEXT NOT NULL UNIQUE` — human-readable opaque server reference (`bulk_cash_<YYYYMMDDHHMMSS>_<hex>`).
- `property_id UUID NOT NULL REFERENCES properties(id)`
- `actor_user_id UUID NOT NULL REFERENCES users(id)`
- `status TEXT NOT NULL CHECK (status IN ('previewed','confirmed','expired','conflicted'))`
- `due_ids UUID[] NOT NULL`
- `snapshot_items JSONB NOT NULL` — deterministic sorted array of `{due_id, tenant_id, amount_paise, expected_status}`.
- `payload_hash TEXT NOT NULL` — SHA-256 hex digest of canonical snapshot.
- `expected_total_paise BIGINT NOT NULL CHECK (expected_total_paise > 0)`
- `idempotency_key TEXT`
- `settled_count INT`
- `total_settled_paise BIGINT`
- `committed_response_json JSONB`
- `expires_at TIMESTAMPTZ NOT NULL`
- `confirmed_at TIMESTAMPTZ`
- `created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`

### 2. Indexes & Constraints
- `ux_bulk_mark_paid_batches_prop_idem ON bulk_mark_paid_batches (property_id, idempotency_key) WHERE idempotency_key IS NOT NULL` — enforces durable per-property idempotency uniqueness.
- `idx_bulk_mark_paid_batches_prop_status_exp ON bulk_mark_paid_batches (property_id, status, expires_at)` — supports scoped lookup and non-destructive expiry sweeps (`WHERE status = 'previewed' AND expires_at < NOW()`; NEVER deletes `status = 'confirmed'`).
- `payments.batch_ref TEXT REFERENCES bulk_mark_paid_batches(batch_ref)` (nullable) + partial index `idx_payments_batch_ref ON payments (batch_ref) WHERE batch_ref IS NOT NULL`.
- **RLS:** Enable & `FORCE ROW LEVEL SECURITY` on `bulk_mark_paid_batches` with property-scoped policy matching `pgapp_app` (and appropriate grants for `pgapp_app`, `pgapp_worker`, `pgapp_maint` per ADR-018/020/030).

## Query & Lock Budget Assessment

- **Deadlock safety:** Exact match to `internal/postgres/intent_repo.go:265-336`:
  1. `bulk_mark_paid_batches` (`FOR UPDATE`, Level 0 — exclusive to this flow)
  2. `tenants` (`WHERE id = ANY($1) ORDER BY id ASC FOR UPDATE`, Level 1)
  3. `dues` (`WHERE id = ANY($1) ORDER BY due_date ASC, id ASC FOR UPDATE`, Level 2)
  4. `payment_intent_quarantine` (`status <> 'resolved' AND due_ids && $1::uuid[]`) + `payment_intents` / `payment_intent_dues` blocking check (Level 2.5)
  5. `otp_requests` (`UPDATE ... WHERE id=$1 AND used=FALSE`, Level 2.6)
  6. `dues` UPDATE, `payments` INSERT, `events` INSERT, `bulk_mark_paid_batches` UPDATE (Level 3)
- **Lock duration bound:** 50-due hard cap + `SET LOCAL lock_timeout = '5s'`. Existing indexes on `payment_intents(due_id)`, `payment_intent_dues(due_id)`, and `payment_intent_quarantine` (GIN on `due_ids` or small active set) keep Level 2.5 lookups sub-millisecond. Verify query plans with `EXPLAIN ANALYZE` in Phase 4/5 on PG17.

## Migration Safety & Rollback Plan

- **Expand-only DDL:** Creating a new table + adding a nullable column with a partial index is backward-compatible with running code.
- **Lock safety:** Start migration `196_bulk_mark_paid_batches.sql` with `SET lock_timeout = '5s';` so `TestGate07_LockSafetyStaticLinter` passes. On `payments`, adding a nullable column without a non-constant default is metadata-only in PG17; creating the partial index on `WHERE batch_ref IS NOT NULL` is near-instant on existing rows (0 matching rows).
- **Rollback plan:** If Phase 4/5 rollback is ever needed before production launch, drop `idx_payments_batch_ref`, drop `payments.batch_ref`, and drop `bulk_mark_paid_batches` (safe only when 0 committed production batches exist; once production launches, forward-fix only — never drop committed financial audit rows).
