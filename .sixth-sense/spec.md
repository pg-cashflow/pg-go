# Specification: Migration 189 — Remaining Six Migration 069 `*_maint` RLS Policies `NULLIF` Fix

## Problem Statement

Migration 069 (`migrations/069_restrict_maint_rls_and_split_roles.sql:92-119`) created `*_maint` policies on 7 operational tables using an unguarded UUID cast inside an `OR` predicate:

```sql
NULLIF(current_setting('app.current_property_id', true), '') IS NULL
OR property_id = current_setting('app.current_property_id', true)::uuid
```

PostgreSQL does not guarantee short-circuit evaluation of `OR` predicates. When `app.current_property_id` is explicitly cleared to `''` (e.g., `WithinMaintTx` / `WithinWorkerTx`), the planner can evaluate `''::uuid` and raise `SQLSTATE 22P02` (`invalid input syntax for type uuid: ""`).

Migration 188 fixed `payments_maint`. Six operational policies remain affected:
1. `events_maint` (`events`)
2. `dues_maint` (`dues`)
3. `tenants_maint` (`tenants`)
4. `gateway_settlements_maint` (`gateway_settlements`)
5. `gateway_refunds_maint` (`gateway_refunds`)
6. `payment_reports_maint` (`payment_reports`)

## Approved Design (Locked via `/grill-me`, Option 1 × 2)

Single forward-only, idempotent migration `migrations/189_fix_remaining_maint_rls_nullif.sql` wrapping the cast in `NULLIF(..., '')::uuid` in both `USING` and `WITH CHECK` for all 6 tables while preserving:
- Exact GUC name: `app.current_property_id` (not `app.property_id`)
- Exact roles: `pgapp_maint, pgapp_worker`
- Exact command: `FOR ALL`
- Exact access semantics:
  - Unset (`NULL`): unscoped access
  - Empty (`''`): unscoped access (no `22P02`)
  - Valid property UUID: strictly scoped to that property
  - Malformed non-empty value: fails closed (`SQLSTATE 22P02`), never falls back to unscoped access

Historical migrations `069` and `188` and all `*_app` policies remain untouched.

## Premortem

| Failure Mode | Likelihood | Impact | Mitigation |
|---|---|---|---|
| Wrong GUC name (`app.property_id` instead of `app.current_property_id`) breaks all scoping | High | Critical | Explicitly preserve `app.current_property_id` verbatim from Migrations 069/188 and assert via `pg_policies` + live cross-property isolation tests. |
| Malformed non-empty GUC silently bypasses RLS | Low | Critical | `NULLIF('not-a-uuid', '')` is `'not-a-uuid'` (`IS NOT NULL`), so `::uuid` raises `22P02` fail-closed. Test explicitly on all 6 tables. |
| Partial migration leaves some policies fixed and others unguarded | Low | High | Single atomic migration loop over all 6 tables with `SET LOCAL lock_timeout = '5s';` and `DROP POLICY IF EXISTS` + `CREATE POLICY`. |
| Accidentally alters `*_app` or `*_platform_ops` policies | Low | Critical | Only drops/recreates `<tbl>_maint` for the 6 listed tables. Verify `pg_policies` after applying. |

## Out of Scope
- Historical migrations `069` and `188`
- All `*_app` and `*_platform_ops` policies
- Tightening operational-table unscoped semantics
- Referral credit clamping, 2 pre-existing API mock-wiring failures, Windows `-race` limitation
