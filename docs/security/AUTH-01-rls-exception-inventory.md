# AUTH-01 — RLS Baseline Exception Inventory & Policy Assessment

**Status:** **Live PostgreSQL 17 verification COMPLETE (2026-12-19).** All 54 formerly baselined tables are confirmed `ENABLE ROW LEVEL SECURITY` + `FORCE ROW LEVEL SECURITY` with at least one policy, and all 54 stale entries have been removed from `_rls_baseline` in `scripts/sql/rls_property_scope_ratchet.sql`.

## 1. Baseline Count Reconciliation

- `scripts/sql/rls_property_scope_ratchet.sql` previously listed **54** explicit `INSERT INTO _rls_baseline` entries.
- Live PostgreSQL 17 verification on 2026-12-19 confirmed `protected=54 unprotected=0 total=54` across all 54 tables.
- Matches `scripts/sql/rls_coverage_test.sql`, where `debt_register` is already empty (`ARRAY[]::text[]`).
- **Completed:** All 54 stale entries have been removed from `_rls_baseline`. Any future `property_id` table added without `FORCE RLS` + policy will immediately fail `TestLiveSQL_RLSPropertyScopeRatchet`.

## 2. Complete 54-Table Inventory by Risk Class

### P0 — Financial & Ledger Tables
| Table | Migration | RLS & Policy Summary | Risk / Policy Caveat |
| --- | --- | --- | --- |
| `capital_transactions` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id`; `UPDATE`/`DELETE` revoked | Immutable ledger table; verify `pgapp_app` cannot `UPDATE`/`DELETE` |
| `expense_payments` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id`; `UPDATE`/`DELETE` revoked | Immutable payment record |
| `financial_corrections` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Verify correction audit trail |
| `ledger_control_overrides` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Also protected by immutable trigger (L-05) |
| `ledger_outbox_events` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id`; `pgapp_worker` `USING (true)` | Worker role requires cross-property outbox polling |
| `payment_commands` | 127, 142 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Verify platform-ops recovery path (142) |
| `daily_financial_rollups` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Derived financial rollup |
| `daily_settlement_balances` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Settlement balance state |
| `daily_settlement_balance_runs` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id`; immutable trigger | `UPDATE`/`DELETE` blocked by trigger |
| `period_tie_outs` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Closed periods frozen by `trg_tieout_closed_frozen` |
| `unmatched_gateway_receipts` | 094/127 | `FORCE RLS`; property-scoped policy | Verify quarantine/reconciliation access |
| `financial_categories` | 127 | `FORCE RLS`; `USING (property_id IS NULL OR property_id = current)` / `WITH CHECK (property_id = current)` | **Intentional hybrid:** global defaults (`property_id IS NULL`) are readable by all properties, but `INSERT`/`UPDATE` require `property_id = current_property_id` |

### P0 — Identity & Tenant Lifecycle Tables
| Table | Migration | RLS & Policy Summary | Risk / Policy Caveat |
| --- | --- | --- | --- |
| `users` | 153 | `FORCE RLS` with auth-lookup & property-scoped policies | Verify auth lookup policies do not allow arbitrary cross-tenant enumeration under `pgapp_app` |
| `join_requests` | 149 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Verify pending-join tenant flow sets `app.current_property_id` or uses dedicated auth path |
| `tenant_departures` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Verify tenant-level access restrictions in handlers |
| `tenant_streaks` | 128 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Tenant gamification state |

### P1 — Property Operations & Financial Configuration
| Table | Migration | RLS & Policy Summary | Risk / Policy Caveat |
| --- | --- | --- | --- |
| `approval_policies` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Owner-only config enforced at API layer |
| `approval_requests` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Maker-checker approval state |
| `attendance_records` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Staff attendance |
| `budgets` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Property budget config |
| `floors` | 128 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Property structure |
| `rooms` | 128 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Property structure |
| `hazards` | 149 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Maintenance/safety |
| `inspections` | 128 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Property inspections |
| `vendor_inspections` | 149 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Vendor inspections |
| `violations` | 149 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Compliance/rule violations |
| `leave_policies` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Staff leave rules |
| `manager_advances` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Manager cash advances |
| `manager_reimbursements` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Manager reimbursements |
| `staff_profiles` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Staff PII & roles |
| `wage_calculations` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Staff payroll |
| `property_finance_settings` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Finance config |
| `property_settings` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | General property config |
| `property_gamification_settings` | 149 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Gamification config |

### P2 — Analytics, Search, Notifications & Ancillary
| Table | Migration | RLS & Policy Summary | Risk / Policy Caveat |
| --- | --- | --- | --- |
| `expense_import_suggestions` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Import suggestions |
| `import_logs` | 149 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Bulk import audit |
| `forecast_snapshots` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Analytics |
| `kpi_snapshots` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Analytics |
| `roi_snapshots` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Analytics |
| `leakage_events` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Analytics |
| `recommendations` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Analytics |
| `meal_prep_actuals` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Meal operations |
| `meal_rsvps` | 149 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Tenant meal RSVP |
| `menu_polls` | 149 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Tenant meal polls |
| `meter_readings` | 128 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Utility readings |
| `notifications` | 128 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Verify tenant-recipient scoping in handlers |
| `outbox_events` | 128 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Notification outbox |
| `point_rules` | 149 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Gamification |
| `points_ledger` | 128 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Gamification |
| `redemptions` | 128 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Gamification |
| `referrals` | 128 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Gamification |
| `reward_liability_transactions` | 127 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Gamification liability |
| `rewards_catalog` | 149 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Gamification |
| `search_documents` | 149 | `FORCE RLS`; `pgapp_app` scoped by `app.current_property_id` | Verify search index does not leak across roles |

## 3. Live Verification Runbook (PostgreSQL 17 via Go/`pgx`)

`psql` is not required; all four SQL scripts execute via Go/`pgx` in `internal/postgres/rls_ratchet_sql_live_test.go` (stripping `psql` metacommands).

```powershell
$env:ALLOW_REMOTE_TEST_DB = '1'
$env:REQUIRE_DB = '1'
go test ./internal/postgres `
  -run '^TestLiveSQL_(RLSCoverage|RLSPropertyScopeRatchet|OutboxAppPrivilegeRatchet|RLSDeepVerifyPG17)$|^TestLiveIDOR_RLSIsolationAndForceRLS$|^TestLivePhase5_RLSPoolReuseAndConcurrency$' `
  -count=1 -v
```

### Verified Execution Results (2026-12-19, isolated `pg_test`, PostgreSQL 17)
- `TestLiveSQL_RLSCoverage` — **PASS**
- `TestLiveSQL_RLSPropertyScopeRatchet` (0 stale baseline entries) — **PASS**
- `TestLiveSQL_OutboxAppPrivilegeRatchet` — **PASS**
- `TestLiveSQL_RLSDeepVerifyPG17` — **PASS** (after matching migration 154's `app.current_role = 'tenant'` GUC in the smoke test)
- `TestLiveIDOR_RLSIsolationAndForceRLS` — **PASS**
- `TestLivePhase5_RLSPoolReuseAndConcurrency` (commit/rollback GUC reset, cross-property payment/due write isolation, concurrent pool reuse) — **PASS**
