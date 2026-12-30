---
id: SS-0007
type: security
wave: 0
wave_slot: null
category: finance
status: ready
priority: P1
blocked_by: []
claimed_by: null
mode: HITL
parent: null
created_at: "2026-12-30T08:30:00Z"
updated_at: "2026-12-30T16:05:00Z"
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
- [ ] AC-01: Root cause of unexpected `outbox_events` `UPDATE` grant to `pgapp_app` and `financial_journal_entries` RLS/grant mismatch is documented with exact migration/line references.
- [ ] AC-02: A new forward-only migration (no editing applied migrations) restores least-privilege grants on `outbox_events` and reconciles `financial_journal_entries` RLS/grants without weakening either ratchet test.
- [ ] AC-03: `TestLiveSQL_RLSCoverage` and `TestLiveSQL_OutboxAppPrivilegeRatchet` pass on both fresh and upgrade migrations on PostgreSQL 17 (`REQUIRE_DB=1`).
- [ ] AC-04: Relevant financial lifecycle `MirrorPayment` tests pass under `pgapp_app` RLS without bypassing `FORCE ROW LEVEL SECURITY`.

## Test plan
- `AC-03` → `TestLiveSQL_RLSCoverage`, `TestLiveSQL_OutboxAppPrivilegeRatchet` → `$env:REQUIRE_DB="1"; go test -count=2 -v ./internal/postgres -run "TestLiveSQL_RLSCoverage|TestLiveSQL_OutboxAppPrivilegeRatchet"` (plus `-race` in Linux CI).

## Constraints
- Scope included: root-cause diagnosis, new forward-only SQL migration (or test-scope fix only if proven test-fixture bug — never weaken ratchet invariants), and regression verification on a separate authorized branch.
- Scope excluded: `SS-0001` / PR #4, T6 (`t6-remediation` / PR #3), `ci-maintenance`, T7 (`650c0fd`).
- Database requirement: isolated `TEST_DATABASE_URL` (PostgreSQL 17).
- External side effects: none without separate authorization.

## Decision history
- `2026-12-30`: Recorded as `P1` security issue (`ready`, `blocked_by: []`) from PR #4 CI run `52709499648`. No code or migration change authorized yet.
- `2026-12-30`: Prior commits `631d247` (`test(api): scope MirrorPayment and MirrorDepartureSettlement E2E callers`) and `40069c6` updated test-file RLS scoping (`e2e_money_lifecycle_test.go`, `e2e_feature_journey_test.go`).
- `2026-12-30`: **Tracker reconciliation (`goal/local-ci-tracker-verification`):** Moved from global `.sixth-sense/issues/_done/` to active `.sixth-sense/issues/t6-integration-blockers/` (`status: ready`) because all 4 ACs remain unchecked and live PG17 verification (`TEST_DATABASE_URL` unset) could not be run in this session. Must NOT be closed until AC-01..AC-04 are checked with reproducible evidence. Production remains **HOLD**.
