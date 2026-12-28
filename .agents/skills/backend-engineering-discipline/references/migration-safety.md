# Migration Safety

A migration is a deployment-time operation against production PostgreSQL with live traffic. Treat every line as if it runs at peak traffic.

## The Discipline

Before committing any migration (`migrations/*.sql`), verify:
1. **Backward compatible** with the previous app version (rolling deploy safety).
2. **Forward compatible** with the next migration.
3. **Reversible** (or irreversibility explicitly named and accepted).
4. **Lock budget known:** estimate lock mode (`ACCESS EXCLUSIVE` vs `SHARE UPDATE EXCLUSIVE`) and duration.
5. **Tested against a realistic snapshot** / PG17 (not only an empty dev DB).

## The Six Dangerous Patterns

1. **`ALTER TABLE ... ADD COLUMN ... NOT NULL` without a constant default:**
   - On PG 11+, `ADD COLUMN ... NOT NULL DEFAULT <constant>` is fast (metadata-only).
   - If the default is non-constant/volatile or omitted: three-step it (add nullable → batched external backfill → `SET NOT NULL` via `NOT VALID` check or after verification).
2. **`DROP COLUMN` without a deprecation window:**
   - Stop writing (deploy) → stop reading (deploy) → drop column (next migration).
3. **Rename in one shot (`RENAME COLUMN` / `RENAME TABLE`):**
   - Add new column → dual-write → backfill & switch reads → drop old column.
4. **Adding an index without `CONCURRENTLY` on a hot table:**
   - Plain `CREATE INDEX` blocks writes (`SHARE` lock). Use `CREATE INDEX CONCURRENTLY` (outside a transaction block where supported by the runner, or document lock budget explicitly for small/new tables).
5. **Long-running data backfill inside a migration:**
   - Pull bulk `UPDATE`/`INSERT` backfills into separate, throttled, idempotent scripts; keep migrations focused on atomic schema changes.
6. **`ADD CONSTRAINT ... CHECK (...)` without `NOT VALID`:**
   - Use `ALTER TABLE ... ADD CONSTRAINT ... CHECK (...) NOT VALID;` followed by `ALTER TABLE ... VALIDATE CONSTRAINT ...;` (weaker lock, runs online).

## Review Checklist

- Does it touch a large/hot table? Every DDL lock is suspect until proven cheap.
- Are there any `DROP`, `RENAME`, `NOT NULL`, or unindexed FK adds?
- Is every new `FOREIGN KEY` indexed (child side) in the same migration?
- Is every new index on an existing table created `CONCURRENTLY` (or explicitly lock-budgeted)?
- Is there any bulk DML (`UPDATE`/`INSERT`) embedded in the migration?
- Is the down-migration (`.down.sql`) real and tested (not a stub)?
- For new `property_id` / tenant-scoped tables: are RLS policies and coverage tests updated (`scripts/sql/rls_coverage_test.sql`)?

## Quick Decision Guide

| Operation | Safe form | When risky |
|---|---|---|
| Add column | Nullable first or PG11+ constant `DEFAULT` | `NOT NULL` without default on large table |
| Drop column | Deprecate write, deprecate read, then drop | One-shot drop |
| Rename | Add-new, dual-write, switch, drop-old | One-shot rename |
| Add index | `CREATE INDEX CONCURRENTLY` | Plain `CREATE INDEX` on hot table |
| Add `CHECK` | `NOT VALID`, then `VALIDATE CONSTRAINT` | One-shot `ADD CONSTRAINT` |
| Backfill | External batched idempotent script | Inside the migration |
