---
id: SS-0007
type: security
wave: 0
wave_slot: null
category: finance
status: done
priority: P1
blocked_by: []
claimed_by: null
mode: HITL
parent: null
created_at: "2026-12-30T08:30:00Z"
updated_at: "2026-12-30T10:19:00Z"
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
- [x] AC-01: Root cause of unexpected `outbox_events` `UPDATE` grant to `pgapp_app` and `financial_journal_entries` RLS/grant mismatch is documented with exact migration/line references.
- [x] AC-02: A new forward-only migration (no editing applied migrations) restores least-privilege grants on `outbox_events` and reconciles `financial_journal_entries` RLS/grants without weakening either ratchet test.
- [x] AC-03: `TestLiveSQL_RLSCoverage` and `TestLiveSQL_OutboxAppPrivilegeRatchet` pass on both fresh and upgrade migrations on PostgreSQL 17 (`REQUIRE_DB=1`).
- [x] AC-04: Relevant financial lifecycle `MirrorPayment` tests pass under `pgapp_app` RLS without bypassing `FORCE ROW LEVEL SECURITY`.

## Test plan
- `AC-03` → `TestLiveSQL_RLSCoverage`, `TestLiveSQL_OutboxAppPrivilegeRatchet` → `$env:REQUIRE_DB="1"; go test -count=2 -v ./internal/postgres -run "TestLiveSQL_RLSCoverage|TestLiveSQL_OutboxAppPrivilegeRatchet"` (plus `-race` in Linux CI).

## Constraints
- Scope included: root-cause diagnosis, new forward-only SQL migration (or test-scope fix only if proven test-fixture bug — never weaken ratchet invariants), and regression verification on a separate authorized branch.
- Scope excluded: `SS-0001` / PR #4, T6 (`t6-remediation` / PR #3), `ci-maintenance`, T7 (`650c0fd`).
- Database requirement: isolated `TEST_DATABASE_URL` (PostgreSQL 17).
- External side effects: none without separate authorization.

## Decision history
- `2026-12-30`: Recorded as `P1` security issue (`ready`, `blocked_by: []`) from PR #4 CI run `52709499648`. No code or migration change authorized yet.
- `2026-12-30`: **Root cause & fix verified (`done`):** (1) Unexpected `outbox_events` `UPDATE` grant came from 6 live test files issuing `GRANT ... ON ALL TABLES ... TO pgapp_*` against the shared DB, removed by PR #6 (`8978337`) and guarded by `TestNoBroadRuntimeRoleGrantsInTests`. (2) `MirrorPayment` rejected by `financial_journal_entries` RLS in `internal/api/e2e_money_lifecycle_test.go:216` and `internal/api/e2e_feature_journey_test.go:312` was a test-context scoping bug: bare `ctx` lacked `requestscope.WithPropertyID(ctx, propID)` while `financial_journal_entries` intentionally enforces strict property-scoped RLS for `pgapp_app`/`pgapp_maint`/`pgapp_worker`. Both E2E tests now pass `requestscope.WithPropertyID(ctx, propID)` without weakening RLS. Verified on PG 17.4 (`REQUIRE_DB=1`): `TestLiveSQL_RLSCoverage`, `TestLiveSQL_RLSPropertyScopeRatchet`, `TestLiveSQL_OutboxAppPrivilegeRatchet`, and `TestLiveSQL_RLSDeepVerifyPG17` all PASS both fresh (`-count=2`) and **after** all 6 PR #6 test files ran; `TestE2E_FullFeatureLifecycleJourney` PASS (`0.80s`, `Drift=0 paise`) and `TestE2EMoneyLifecycle_DoubleEntryConservation` PASS (`0.27s`, `Net drift = 0 paise`). Moved to `_done/`. Production remains **HOLD**.
