# Migration Rollback and Recovery Strategy

## 1. Core Invariants

1. **Forward-only, immutable migrations:** `internal/postgres/db.go` (`Migrate`) records the SHA-256 checksum of every applied migration in `schema_migrations.checksum` and refuses to run if an applied migration file is modified on disk. Never edit an applied migration (`001`–`154`, including grandfathered `143_platform_refund_requeue_limit_and_payout_case_events.sql`).
2. **Single outer transaction per migration:** `Migrate()` wraps each migration in an advisory-locked transaction (`pg_advisory_xact_lock(0x50474D4947524154)`). `validateMigrationTransactionBoundaries` rejects top-level `BEGIN;`, `COMMIT;`, `START TRANSACTION;`, or `ROLLBACK;` in new migrations so `schema_migrations` updates remain atomic with the DDL.
3. **Lock-timeout protection:** Every DDL migration after `064` sets `SET lock_timeout = '5s';` so `ALTER TABLE` / `VALIDATE CONSTRAINT` aborts safely instead of queueing behind long-running queries.

## 2. Batch 3 Migrations (`155` and `156`)

### Migration `155_validate_legacy_not_valid_constraints.sql`
- **Action:** Runs targeted preflight cleanups and `VALIDATE CONSTRAINT` on the 7 legacy `NOT VALID` constraints from `064` (`property_finance_settings`, `approval_policies`) and `093` (`unmatched_gateway_receipts`).
- **Fail-closed guard:** Raises an exception if `unmatched_gateway_receipts` has `resolution_action = 'refunded'` with `resolution_refund_id IS NULL`. Because `Migrate()` runs `155` inside a transaction, any `RAISE EXCEPTION` or `lock_timeout` rolls back `155` cleanly with zero partial state.
- **Recovery / Rollback:**
  - If `155` fails on `lock_timeout`, retry during low traffic; it is idempotent (`WHERE NOT convalidated`).
  - If `155` fails on orphan `refunded` receipts, inspect and link `resolution_refund_id` before re-running `migrate`.
  - If a validated constraint must be relaxed after deployment, issue a **new** forward migration (`157_...sql`) dropping/replacing the constraint rather than editing `155`.

### Migration `156_convert_remaining_paise_columns_to_bigint.sql`
- **Action:** Widens `property_gamification_settings.{point_value_paise, monthly_budget_paise, electricity_tariff_paise}` and `vendor_inspections.penalty_paise` from `INT` to `BIGINT` (`SET lock_timeout = '5s'`).
- **Recovery / Rollback:**
  - `ALTER COLUMN ... TYPE BIGINT` requires an `ACCESS EXCLUSIVE` lock briefly; if `lock_timeout` triggers, the migration rolls back cleanly and can be retried.
  - Because `INT -> BIGINT` is a widening conversion, no data is lost. Do **not** blindly downcast `BIGINT -> INT` if any row exceeds `2147483647`. If an emergency schema revert is ever required before any >32-bit value is written, restore the pre-migration Neon branch / `pg_dump` snapshot or apply a forward migration after verifying `MAX(col) <= 2147483647`.

## 3. Pre-Deploy Backup & Isolated Verification Gate

Before applying `155` and `156` to staging or production:
1. Take a pre-migration snapshot / Neon branch (`pg_dump` or Neon branch).
2. Run the full live PostgreSQL verification suite against the isolated `pg_test` / Neon test branch:
   ```powershell
   $env:REQUIRE_DB = "1"
   $env:TEST_DATABASE_URL = "postgres://.../pg_test?sslmode=require"
   go test -v -count=1 ./internal/postgres -run "TestGate07|TestBatch3_Live|TestRoleGrants|TestRLS|TestAuthAuditAndUsersRLS|TestTenantRLS|TestRefundApprovalRLS"
   ```
3. Verify `Migrate()` idempotency (two consecutive runs exit 0) and inspect `pg_constraint.convalidated = true` and `information_schema.columns.data_type = 'bigint'`.
