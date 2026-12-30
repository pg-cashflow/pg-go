---
id: SS-0007
type: security
wave: 0
wave_slot: null
category: finance
status: in_progress
priority: P1
blocked_by: []
claimed_by: null
mode: HITL
parent: null
created_at: "2026-12-30T08:30:00Z"
updated_at: "2026-12-30T10:10:00Z"
---

# Fix financial_journal_entries and outbox_events privilege-ratchet and RLS failures

## Problem and impact
`TestLiveSQL_RLSCoverage` and `TestLiveSQL_OutboxAppPrivilegeRatchet` failed in GitHub Actions run `52709499648` (PR #4, `545ac36`, Ubuntu 26.04, PostgreSQL 17.12), reporting unexpected runtime privileges / RLS enforcement errors on:
- `public.financial_journal_entries` (also observed as `MirrorPayment` rejected by `financial_journal_entries` RLS in financial lifecycle tests)
- `public.outbox_events` (`pgapp_app` has unexpected `UPDATE` capability)

These represent financial-ledger security-boundary failures and must be triaged and remediated independently rather than dismissed as CI noise or mixed into `SS-0001`.

## Evidence
- GitHub Actions run `52709499648` (`https://github.com/pg-cashflow/pg-go/actions/runs/52709499648`, job `163127960301`):
  - `TestLiveSQL_RLSCoverage` **FAIL**
  - `TestLiveSQL_OutboxAppPrivilegeRatchet` **FAIL** (`pgapp_app` unexpected `UPDATE` capability on `outbox_events`)
  - Financial lifecycle `MirrorPayment` rejected by `financial_journal_entries` RLS.
- Triage candidate: `TRIAGE-20261230-007` (direct owner-authorized capture; separate from `SS-0001` and T6).

## Acceptance criteria
- [x] AC-01: Root cause documented — `outbox_events` / `financial_journal_entries` ratchet failures came from six test fixtures issuing broad `GRANT ... ON ALL TABLES IN SCHEMA public TO pgapp_*` (fixed in PR #6 `8978337` with `TestNoBroadRuntimeRoleGrantsInTests`); `MirrorPayment` E2E `SQLSTATE 42501` came from `e2e_money_lifecycle_test.go` and `e2e_feature_journey_test.go` calling `financeSvc.MirrorPayment` (and `MirrorDepartureSettlement`) without `requestscope.WithPropertyID`.
- [x] AC-02: Broad runtime-role grants removed without weakening either ratchet test (PR #6 `8978337`); RLS policies and `FORCE ROW LEVEL SECURITY` remain intact.
- [x] AC-03: `TestLiveSQL_RLSCoverage` (`0.06s`) and `TestLiveSQL_OutboxAppPrivilegeRatchet` (`0.06s`) PASS on merged `div_dev@1788480` (CI run `52724647378`, job `163178778191`).
- [ ] AC-04: Relevant financial lifecycle `MirrorPayment` tests pass under `pgapp_app` RLS without bypassing `FORCE ROW LEVEL SECURITY` (fix applied locally on `fix/post-merge-remediation` via `requestscope.WithPropertyID`; pending live PG17 / CI re-verification before moving `SS-0007` to `_done/`).

## Test plan
- `AC-03` → `TestLiveSQL_RLSCoverage`, `TestLiveSQL_OutboxAppPrivilegeRatchet` → `$env:REQUIRE_DB="1"; go test -count=2 -v ./internal/postgres -run "TestLiveSQL_RLSCoverage|TestLiveSQL_OutboxAppPrivilegeRatchet"` (plus `-race` in Linux CI).

## Constraints
- Scope included: root-cause diagnosis, new forward-only SQL migration (or test-scope fix only if proven test-fixture bug — never weaken ratchet invariants), and regression verification on a separate authorized branch.
- Scope excluded: `SS-0001` / PR #4, T6 (`t6-remediation` / PR #3), `ci-maintenance`, T7 (`650c0fd`).
- Database requirement: isolated `TEST_DATABASE_URL` (PostgreSQL 17).
- External side effects: none without separate authorization.

## Decision history
- `2026-12-30`: Recorded as `P1` security issue (`ready`, `blocked_by: []`) from PR #4 CI run `52709499648`. No code or migration change authorized yet.
- `2026-12-30`: **Partial verification on merged `div_dev@1788480`** (PR #6 merge `8978337`, CI run `52724647378`, job `163178778191`): `TestLiveSQL_RLSCoverage` PASS (`0.06s`) and `TestLiveSQL_OutboxAppPrivilegeRatchet` PASS (`0.06s`). `TestE2E_FullFeatureLifecycleJourney` and `TestE2EMoneyLifecycle_DoubleEntryConservation` still failed with `SQLSTATE 42501` on `MirrorPayment` because they passed an unscoped `ctx`. Scoped both callers with `requestscope.WithPropertyID(ctx, propID)` locally on `fix/post-merge-remediation`; keeping `SS-0007` `in_progress` until live PG17 / CI verifies AC-04. Production remains **HOLD**.
