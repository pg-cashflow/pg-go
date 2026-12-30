---
id: SS-0001
type: bug
wave: 0
wave_slot: null
category: authorization
status: done
priority: P1
blocked_by: []
claimed_by: null
mode: HITL
parent: null
created_at: "2026-12-30T06:58:00Z"
<<<<<<<< HEAD:.sixth-sense/issues/_done/SS-0001-capability-2pl-baseline-timeout.md
updated_at: "2026-12-30T10:19:00Z"
========
updated_at: "2026-12-30T10:10:00Z"
>>>>>>>> f9cc7f87abfe1cb302016a08d1a710582a3c5922:.sixth-sense/issues/t6-integration-blockers/_done/SS-0001-capability-2pl-baseline-timeout.md
---

# Fix Capability 2PL live test timeout caused by missing requestscope context

## Problem and impact
`TestLivePostgres_Capability_2PL_MutationPrecedesRevocation` hangs for the full 10-minute Go test timeout on both baseline `ad7a401` and PR #3 (`5052363`), aborting the CI `Unit & Integration Tests (Race Detector & Coverage)` job and skipping all downstream ledger, trigger, RLS ratchet, fuzz, and `go vet` gates.

Root cause (baseline test-harness defect, not introduced by T6): the test calls `WithinTx` with `context.Background()` (no property, user, or role scope). Under `pgapp_app` RLS policies (`157_auth_rls_and_session_invalidation.sql`), `AssertCapabilityTx` cannot see the manager row, returns `ErrManagerInactive`, and the mutation goroutine exits before closing `tx1Locked`. The revocation goroutine blocks indefinitely on `<-tx1Locked` and the main goroutine blocks indefinitely on `wg.Wait()`.

## Evidence
- GitHub Actions baseline run `52664098587` (`ad7a401`): `panic: test timed out after 10m0s running tests: TestLivePostgres_Capability_2PL_MutationPrecedesRevocation`.
- GitHub Actions PR #3 run `52695185951` (`5052363`, job `163081171873`): identical 10-minute timeout in `TestLivePostgres_Capability_2PL_MutationPrecedesRevocation`.
- Goroutine dump: worker blocked on `<-tx1Locked` at `capability_concurrency_live_test.go:102`; main blocked on `wg.Wait()` at line `113`. `tx1Committed` is closed but never consumed.
- Triage candidate: `TRIAGE-20261230-001` (direct owner-authorized capture; separate baseline remediation backlog).

## Acceptance criteria
- [x] AC-01: Manager mutation transaction uses `requestscope` populated with `propID`, `managerID`, and role `"manager"`.
- [x] AC-02: Owner revocation transaction uses `requestscope` populated with `propID`, `ownerID`, and role `"owner"`.
- [x] AC-03: Synchronization channels use bounded `context.WithTimeout` + `select` so neither goroutine can hang indefinitely on unexpected error.
- [x] AC-04: Test deterministically observes PostgreSQL lock wait via `pg_stat_activity` + `pg_blocking_pids` and verifies revocation commits only after mutation commits.
- [x] AC-05: Test passes `-race` on Linux PG 17.12 well under 30 seconds (PR #4 run `52709499648`, job `163127960301`: `0.16s` and `0.16s`, zero race warnings, original 10-minute timeout eliminated).
<<<<<<<< HEAD:.sixth-sense/issues/_done/SS-0001-capability-2pl-baseline-timeout.md
- [x] AC-06: PR #4 is merged into `div_dev` and the merged commit is verified before moving `SS-0001` to `_done/`.
========
- [x] AC-06: PR #4 is merged into `div_dev` (`9d8eddb`) and the merged commit is verified on `div_dev@1788480` (CI run `52724647378`, job `163178778191`: `0.36s` and `0.30s`, total job `5m37s`, zero hang).
>>>>>>>> f9cc7f87abfe1cb302016a08d1a710582a3c5922:.sixth-sense/issues/t6-integration-blockers/_done/SS-0001-capability-2pl-baseline-timeout.md

## Test plan
- `AC-01`..`AC-05` → `TestLivePostgres_Capability_2PL_MutationPrecedesRevocation` → `$env:REQUIRE_DB="1"; go test -count=2 -v ./internal/postgres -run TestLivePostgres_Capability_2PL_MutationPrecedesRevocation` (and `-race` in Linux CI).

## Constraints
- Scope included: `capability_concurrency_live_test.go` only, on a separate baseline-remediation branch from `origin/div_dev` (`ad7a401`).
- Scope excluded: T6 branch (`t6-remediation`), T7 (`650c0fd`), production RLS policies, global test timeout increases.
- Database requirement: isolated `TEST_DATABASE_URL` (PostgreSQL 17).
- External side effects: none.

## Decision history
- `2026-12-30`: Recorded as `P1` baseline blocker separate from T6 (`5052363`). Authorization to modify code/branches has **not** yet been granted.
- `2026-12-30`: Local fix committed on `fix/capability-2pl-test` (`545ac36`, `+264/-67`, local PG 17.4 `2/2 PASS` in `3.350s`).
- `2026-12-30`: Authorized push and dedicated PR opened: https://github.com/pg-cashflow/pg-go/pull/4 (`div_dev@ad7a401` ← `fix/capability-2pl-test@545ac36`). Linux PG 17 `-race` CI verification in progress; no merge authorized.
- `2026-12-30`: **Linux PG 17.12 `-race` evidence accepted** (run `52709499648`, job `163127960301`, `go test -race -v -coverprofile=coverage.out ./... -timeout 10m`): `TestLivePostgres_Capability_2PL_MutationPrecedesRevocation` PASS (`0.16s`), `TestLivePostgres_Capability_2PL_ConcurrentRevocation_BlocksAndDenies` PASS (`0.16s`), zero race-detector warnings, original 10-minute timeout did not reproduce. Aggregate CI still failed due to unrelated baseline/security failures (tracked separately, incl. `SS-0006` and `SS-0007`). Status remains `in_progress` until PR #4 is merged into `div_dev` and the merged commit is verified; then move to `_done/`. Production remains **HOLD**.
<<<<<<<< HEAD:.sixth-sense/issues/_done/SS-0001-capability-2pl-baseline-timeout.md
- `2026-12-30`: **Merged & verified locally (`done`):** PR #4 merged into `div_dev` as `9d8eddb`. Verified on clean disposable PostgreSQL 17.4 (`REQUIRE_DB=1`, `-count=2`): `TestLivePostgres_Capability_2PL_MutationPrecedesRevocation` PASS (`0.56s`/`0.64s`), `TestLivePostgres_Capability_2PL_ConcurrentRevocation_BlocksAndDenies` PASS (`0.54s`/`0.48s`). Moved to `_done/`. Production remains **HOLD**.
========
- `2026-12-30`: **Verified on merged `div_dev@1788480`** (PR #4 merge `9d8eddb`, CI run `52724647378`, job `163178778191`): `TestLivePostgres_Capability_2PL_MutationPrecedesRevocation` PASS (`0.36s`), `TestLivePostgres_Capability_2PL_ConcurrentRevocation_BlocksAndDenies` PASS (`0.30s`), job completed in `5m37s` with zero hang. Moved to `_done/`. Production remains **HOLD**.
>>>>>>>> f9cc7f87abfe1cb302016a08d1a710582a3c5922:.sixth-sense/issues/t6-integration-blockers/_done/SS-0001-capability-2pl-baseline-timeout.md
