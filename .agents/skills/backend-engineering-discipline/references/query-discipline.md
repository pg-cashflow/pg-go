# Query Discipline

Most "the app is slow" stories are "the data access is slow". Most data-access problems are obvious in advance when you inspect the query plan.

## The Discipline

For any non-trivial query, before it ships:
1. **Read the plan:** run `EXPLAIN ANALYZE` on a realistic dataset; eyeball the plan, not just timing.
2. **Confirm the access path:** Index Scan or Bitmap Index Scan on hot paths, not Seq Scan on large tables.
3. **Confirm the join order:** smallest filtered set drives the join.
4. **Bound the result:** every list query has a `LIMIT`. Always.
5. **Suspect N+1:** any query inside a loop or per-row serializer is N+1 until proven otherwise.

## N+1 Detection

- **Smell:** a `for` loop over query results containing another DB query, or per-row lazy loading.
- **Fix:** batch at the data layer via `JOIN`, `ANY($1)` / `VALUES` join, or CTEs. Query count must not scale with row count.

## Pagination

- **Default:** cursor (keyset) pagination:
  ```sql
  SELECT id, created_at, ...
  FROM events
  WHERE (created_at, id) < ($1, $2)
  ORDER BY created_at DESC, id DESC
  LIMIT 50;
  ```
  `O(log N)`, stable under inserts, does not leak counts.
- **Offset pagination:** acceptable only for small, stable, admin-only lists. Past a few thousand rows, `OFFSET` latency cliffs.

## Indexes Match Queries

- Leading columns of a composite index `(a, b, c)` must match filter and ordering (`WHERE a = ?`, `WHERE a = ? AND b = ?`, `WHERE a = ? AND b = ? ORDER BY c`). It does not serve `WHERE b = ?` alone.
- Use **partial indexes** for hot constant filters (`CREATE INDEX ... WHERE status = 'pending'`).
- Use **functional indexes** for case-insensitive lookups (`lower(email)`).
- Always index child-side Foreign Keys.
- Verify with `EXPLAIN ANALYZE`.

## SQL / Driver Hygiene (`pgx/v5`)

- Avoid `SELECT *` on hot paths; list explicit columns to reduce bandwidth and enable index-only scans.
- Always check `rows.Err()` after iterating `pgx.Rows` and `defer rows.Close()`.
- Keep transactions as short as possible: **no third-party/network calls inside a DB transaction**.
- For read-modify-write patterns, choose `SELECT ... FOR UPDATE` or optimistic concurrency (version column) at design time.
- Long-running reports should not hold write locks or long transactions.

## Anti-Patterns

- `SELECT COUNT(*)` on unbounded large tables on every page load.
- `SELECT DISTINCT` to hide a broken duplicate-producing join.
- Application-side joins in Go memory instead of SQL joins.
- `IN (...)` with thousands of parameters (use `= ANY($1)` array binding or `VALUES` / temp table).
- Unbounded `ORDER BY` without a matching index (sorts to disk).
- `ILIKE '%foo%'` on large tables without `pg_trgm` / FTS (`tsvector`) indexing.

## Quick Decision Guide

| Question | Default | Deviate when |
|---|---|---|
| Pagination style | Cursor (keyset) | Tiny admin list with stable data |
| Default `LIMIT` on lists | 50 to 100 | Explicit bounded operator query |
| `EXPLAIN` before merge for new queries? | Yes | Trivial single-row lookup by PK |
| Index every FK? | Yes (child side) | Tiny static lookup table |
| Long reports | Snapshot / read replica | Strong-consistency requirement |
