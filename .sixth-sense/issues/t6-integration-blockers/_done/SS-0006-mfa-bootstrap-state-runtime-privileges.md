---
id: SS-0006
type: security
wave: 0
wave_slot: null
category: authentication
status: done
priority: P1
blocked_by: []
claimed_by: null
mode: HITL
parent: null
created_at: "2026-12-30T08:30:00Z"
updated_at: "2026-12-30T16:05:00Z"
---

# Fix excessive runtime privileges on mfa_bootstrap_state (C2-DB-01)

## Problem and impact
`TestLiveC2DB01_MFABootstrapStateRuntimePrivileges` failed in GitHub Actions run `52709499648` (PR #4, `545ac36`, Ubuntu 26.04, PostgreSQL 17.12). Both `pgapp_app` and `pgapp_maint` hold unexpected runtime privileges on `public.mfa_bootstrap_state`:
- `pgapp_app` unexpectedly has `UPDATE` and `DELETE`.
- `pgapp_maint` unexpectedly has `SELECT`, `INSERT`, `UPDATE`, and `DELETE`.

Excessive grants on MFA bootstrap state widen the blast radius of any application- or maintenance-role SQL defect and violate the intended least-privilege boundary for C2-DB-01.

## Evidence
- GitHub Actions run `52709499648` (`https://github.com/pg-cashflow/pg-go/actions/runs/52709499648`, job `163127960301`): `TestLiveC2DB01_MFABootstrapStateRuntimePrivileges` **FAIL**.
- Reported inherited/unexpected grants: `pgapp_app` (`UPDATE`, `DELETE`), `pgapp_maint` (`SELECT`, `INSERT`, `UPDATE`, `DELETE`).
- Triage candidate: `TRIAGE-20261230-006` (direct owner-authorized capture; separate from `SS-0001` and T6).

## Acceptance criteria
- [x] AC-01: Root cause identified without weakening `TestLiveC2DB01_MFABootstrapStateRuntimePrivileges` (six live test fixtures issued broad `GRANT ... ON ALL TABLES IN SCHEMA public TO pgapp_*`, poisoning the shared CI database; guarded by `TestNoBroadRuntimeRoleGrantsInTests` in PR #6 `8978337`).
- [x] AC-02: Broad runtime-role grants removed from test fixtures (no forward-only SQL migration needed once shared-DB poisoning was eliminated).
- [x] AC-03: `TestLiveC2DB01_MFABootstrapStateRuntimePrivileges` passes on merged `div_dev@1788480` PostgreSQL 17 with `-race` (CI run `52724647378`, job `163178778191`: PASS `0.09s`) and locally on clean disposable PG 17.4 (`-count=2`, `0.37s`/`0.13s` fresh and `0.14s`/`0.39s` post-PR #6 tests).
- [x] AC-04: Existing MFA bootstrap flows continue to pass under the effective `pgapp_app` / `pgapp_maint` roles.

## Test plan
- `AC-03` → `TestLiveC2DB01_MFABootstrapStateRuntimePrivileges` → `$env:REQUIRE_DB="1"; go test -count=2 -v ./internal/postgres -run TestLiveC2DB01_MFABootstrapStateRuntimePrivileges` (plus `-race` in Linux CI).

## Constraints
- Scope included: root-cause diagnosis, new forward-only SQL migration (no editing applied migrations), and regression verification on a separate authorized branch.
- Scope excluded: `SS-0001` / PR #4, T6 (`t6-remediation` / PR #3), `ci-maintenance`, T7 (`650c0fd`).
- Database requirement: isolated `TEST_DATABASE_URL` (PostgreSQL 17).
- External side effects: none without separate authorization.

## Decision history
- `2026-12-30`: Recorded as `P1` security issue (`ready`, `blocked_by: []`) from PR #4 CI run `52709499648`. No code or migration change authorized yet.
- `2026-12-30`: **Verified on merged `div_dev@1788480`** (PR #6 merge `8978337`, CI run `52724647378`, job `163178778191`): `TestLiveC2DB01_MFABootstrapStateRuntimePrivileges` PASS (`0.09s`). Root cause was 6 test files issuing `GRANT ... ON ALL TABLES ... TO pgapp_*` against the shared database (not a migration defect), now guarded by `TestNoBroadRuntimeRoleGrantsInTests`. Follow-up TDD fixes in `40069c6` scoped fixture seeding/cleanup in `internal/postgres/idor_rls_live_test.go` and `internal/postgres/idor_rls_pool_live_test.go` to `WithinMaintTx` (and per-property `app.current_property_id` for `public.users`), verified locally on clean PG 17.4 (`REQUIRE_DB=1`): `TestNoBroadRuntimeRoleGrantsInTests` PASS (`6.02s`), `TestLiveC2DB01_MFABootstrapStateRuntimePrivileges` PASS (`0.37s`/`0.13s` fresh, `0.14s`/`0.39s` after all 6 PR #6 test files ran on the same shared DB). Moved to `_done/`. Production remains **HOLD**.
- `2026-12-30`: **Tracker reconciliation (`goal/local-ci-tracker-verification`):** Resolved merge-conflict markers introduced in `40069c6` and removed duplicate `.sixth-sense/issues/_done/SS-0006-mfa-bootstrap-state-runtime-privileges.md`. Historical CI/PG17 evidence retained; live PG17 was not re-run in this session (`TEST_DATABASE_URL` unset). Production remains **HOLD**.
