# Chunks 2–5 Verification Report

**Date:** 2026-12-22  
**Repositories Verified:**
- `pg-go`: branch `div_dev`, HEAD `b0acfc6` (2,045 regular files excluding `.git`)
- `pg-react`: branch `div_dev`, HEAD `e84fd12` (389 regular files excluding `.git`, `node_modules`, `dist`)

> **Inventory note:** The earlier archive snapshot listed 1,239 (`pg-go`) and 306 (`pg-react`) entries. The current local checkouts contain 2,045 and 389 regular files respectively (excluding `.git`, plus `node_modules`/`dist` for `pg-react`).

**Application Code Changes:** **0** (documentation and verification scripts only)  
**Remote Database Connections:** **0** (no `TEST_DATABASE_URL` provided; `TEST_PG_PERF_DATABASE_URL`, `DATABASE_URL_UNPOOLED`, `STAGING_DATABASE_URL_UNPOOLED`, and `PROD_DATABASE_URL` were not accessed)  
**Release Decision:** **NO-GO** (external gates, live PG17 verification, hosted CI, and one newly detected cross-repo error-code drift remain open)

---

## 1. Execution Summary

| Environment | Check | Command | Exit | Duration / Result |
|---|---|---|---|---|
| Windows Go `go1.26.12 windows/amd64` | Static vet | `go vet ./...` | `0` | **PASS** |
| Windows Go `go1.26.12 windows/amd64` | Lock-safety static linter | `go test -count=1 -v -run TestGate07_LockSafetyStaticLinter ./internal/postgres` | `0` | **PASS** (`4.79s`, pkg `5.098s`) |
| Windows Go `go1.26.12 windows/amd64` | Race detector probe | `go test -race -count=1 ./internal/config` | `1` | **BLOCKED** (`runtime/cgo: ...cgo.exe: exit status 2`) |
| Windows Go `go1.26.12 windows/amd64` | Chunk 2–5 offline Go tests (DB env vars cleared) | `go test -count=1 ./internal/config ./internal/auth ./internal/kyc ./internal/finance ./internal/api ./internal/postgres ./cmd/mfa-bootstrap ./cmd/join-pending-expiry ./cmd/cashfree-poll ./cmd/kyc-expiry` | `0` | **PASS** (10/10 packages; details below) |
| Windows Node `v26.13.1` | Frontend lint + parity checks | `npm run lint` | `0` | **PASS** (`oxlint` 0 errors/0 warnings, 245 files; palette/type ok; i18n 100% parity across 4 locales [1,338 keys], ratchet 552/552; policy parity 7 sections v`2026.11.3`) |
| Windows Node `v26.13.1` | Frontend error-code parity vs `pg-go` | `PG_GO_ERROR_CODES=...\pg-go\internal\apierr\error-codes.json npm run check:error-codes` | `1` | **FAIL — NEW DRIFT FOUND** (see Section 3) |
| Windows Node `v26.13.1` | Frontend tests & typecheck | `npm test` (`check-company.test.mjs` + `tsc -b` + `vitest run`) | `0` | **PASS** (`check-company` 7/7, `tsc -b` ok, Vitest **59/59 files, 330/330 tests**, `154.86s`) |
| WSL Ubuntu Linux (`6.6.87.2-microsoft-standard-WSL2`, bash 5.3.9, Python 3.14.4) | Backup `.pgpass` offline stub test | `bash deploy/systemd/tests/test_backup_db_pgpass.sh` | `0` | **PASS** (5/5 scenarios; note: WSL Ubuntu, distinct from hosted Linux CI) |
| WSL Ubuntu Linux (`go1.26.12 linux/amd64`) | Core Chunk 2–5 Go `-race` tests (DB env vars unset) | `go test -race -count=1 ./internal/config ./internal/auth ./internal/kyc ./internal/finance ./cmd/mfa-bootstrap ./cmd/join-pending-expiry` | `0` | **PASS** (6/6 packages; details below; WSL Ubuntu, distinct from hosted Linux CI) |
| Live PostgreSQL 17 | Phase 2E / live RLS / IDOR / KYC atomicity | *Not executed* | — | **BLOCKED — `TEST_DATABASE_URL` unavailable** |
| External Consoles / Legal | Firebase, Staging CORS, Cashfree Sandbox, Legal retention, KMS drill | *Not executed* | — | **OPEN** (see `CHUNK2_5_EXTERNAL_RUNBOOK.md`) |

### Per-Package Go Test Timings

#### Windows offline (`-count=1`, DB env vars cleared)
| Package | Status | Time |
|---|---|---|
| `internal/config` | PASS | `3.216s` |
| `internal/auth` | PASS | `0.727s` |
| `internal/kyc` | PASS | `14.285s` |
| `internal/finance` | PASS | `9.772s` |
| `internal/api` | PASS | `27.927s` |
| `internal/postgres` | PASS | `6.095s` |
| `cmd/mfa-bootstrap` | PASS | `0.841s` |
| `cmd/join-pending-expiry` | PASS | `0.975s` |
| `cmd/cashfree-poll` | PASS | `1.024s` |
| `cmd/kyc-expiry` | PASS | `0.703s` |

#### WSL Ubuntu Linux (`-race -count=1`, DB env vars unset)
| Package | Status | Time |
|---|---|---|
| `internal/config` | PASS | `1.818s` |
| `internal/auth` | PASS | `1.366s` |
| `internal/kyc` | PASS | `2.252s` |
| `internal/finance` | PASS | `3.551s` |
| `cmd/mfa-bootstrap` | PASS | `1.188s` |
| `cmd/join-pending-expiry` | PASS | `1.092s` |

> **Scope distinction:** WSL Ubuntu ran 6 core Chunk 2–5 packages with `-race` and passed. It did **not** run `./internal/api`, `./internal/postgres`, or the full `./...` suite under `-race`, and it is **not** a substitute for hosted GitHub Actions Linux CI with a live PostgreSQL 17 service container.

### WSL Ubuntu Tooling Availability
- Present: `/usr/bin/bash` (5.3.9), `/usr/bin/python3` (3.14.4), `/usr/bin/go` (`go1.26.12 linux/amd64`), `/usr/bin/psql`, `/usr/bin/gcc`.
- Absent: `age` (required for `scripts/restore-test.sh` against real `.dump.age` artifacts).

---

## 2. New Findings Discovered in This Run

### `ERR-PARITY-01` (P2 — CI Gate Blocker): Cross-repo error-code drift
- **Command:** `PG_GO_ERROR_CODES=c:\Users\divak\Downloads\pg-go\internal\apierr\error-codes.json npm run check:error-codes` (in `pg-react`)
- **Output:**
  - `[DRIFT] Code "push.endpointInvalid" is in pg-react but missing from pg-go`
  - `[DRIFT] Code "push.endpointConflict" is in pg-react but missing from pg-go`
  - `[DRIFT] Length mismatch: pg-go has 98, pg-react has 100`
- **Impact:** Will fail the `frontend` job in `pg-go/.github/workflows/ci.yml` on the next CI run.
- **Action:** Not modified in this session (no app code changes authorized). Needs owner decision to add both codes to `pg-go/internal/apierr/error-codes.json` (or remove unused entries from `pg-react`).

### Informational Warning (Non-blocking)
- Vitest emitted a deprecation warning: `test.poolOptions` was removed in Vitest 4 (all previous `poolOptions` are top-level options).
- `src/test/platformFinance.test.tsx` logged one React `act(...)` warning on `DeadLetterDetailPanel` (test still passed).

---

## 3. Repeatable Verification Scripts Added

Created under `pg-go/scripts/verify/` (no app code modified):
1. `scripts/verify/run_chunk2_5_offline.sh` — Bash offline harness (unsets all DB env vars; supports `RUN_RACE=1` and optional `pg-react` checks).
2. `scripts/verify/run_chunk2_5_offline.ps1` — PowerShell offline harness (unsets all DB env vars; supports `-RunWslChecks`).
3. `scripts/verify/staging_auth_cors_probe.sh` — Read-only staging CORS preflight & spoofed `X-Forwarded-For` probe for `AUTH-03`.

---

## 4. Clean-HEAD Synchronization Update (2026-12-23)

- **Frozen code/test HEADs:** `pg-go` at `0967ee4` (baseline `d0a8c77` + `09fbbbc` + `0967ee4`); `pg-react` at `5d17310` (baseline `873c329` + `239a305` + `5d17310`).
- **Sequential remediation verified (all PASS):**
  - `pg-go` `09fbbbc` (`internal/notification/whatsapp_test.go`): removed flaky `Timeout: 2 * time.Second` override, added `sync.Mutex` synchronization + decode error check. `go vet ./internal/notification` (`0`), Windows `go test -count=5` (`2.366s`), WSL Ubuntu `go test -race -count=5` (`1.168s`, 0 data races).
  - `pg-react` `239a305` (`vitest.config.ts`, `src/test/platformFinance.test.tsx`): replaced deprecated Vitest 4 `test.poolOptions` with top-level `test.execArgv`; wrapped async `vi.waitFor` assertions in `act(...)` via `waitForAct`. `npx tsc --noEmit` (`0`), `platformFinance.test.tsx` (`11/11`, `766ms`, 0 deprecation warnings, 0 `act()` warnings).
  - `pg-react` `5d17310` (`src/i18n/messages/{en,kn,ta,te}-IN.ts`): audited all 14 extra legacy `error.*` keys — preserved 9 backend-emitted keys, 2 active UI fallbacks, and 1 `CONTRACT.md`-documented key; removed 2 proven-unused keys (`error.onboarding.room_master_missing`, `error.kyc.aadhaar_verify_failed`). `npm run check:error-codes` (`100/100` byte-for-byte), `npx tsc --noEmit` (`0`), `src/test/i18n.test.ts` (`16/16`, `895ms`).
  - `deploy/systemd/tests/test_backup_db_pgpass.sh` (WSL Ubuntu, `d0a8c77`): **PASS** (`5/5` scenarios including IPv6 brackets).
- **Database verification status (strict distinction):**
  - `DB-05` (`TestLivePlatformRefundRepo_DB05RoleBoundariesAndRollback`): **PASS — PG 18.7** (`22.75s`).
  - `WEBHOOK-IDEMPOTENCY-02` (`TestLiveWebhookIdempotencyRepo_PG17ConcurrencyAndFencing`, `TestLiveWebhookIdempotency_CrashBoundaries`): **PASS — PG 18.7** (`5.83s`, `18.28s`).
  - `PG17-2E` / `PG17-2F` exact PostgreSQL `17.x` parity: **NOT VERIFIED / PENDING CI** (hosted `.github/workflows/ci.yml` confirmed to provision `pgvector/pgvector:pg17`, run `cmd/migrate`, set `REQUIRE_DB=1` and `TEST_DATABASE_URL`, execute `go test -race -v ./...`, and fail on any skip via `scripts/audit_skips.go`).
- **Status summary:**
  - `ERR-PARITY-01`: **PASS** (`100/100` codes match byte-for-byte; 0 missing `error.*` keys across 4 locales).
  - `CI-RACE-LINUX`: **OPEN** (pending push & GitHub Actions run).
  - `PG17-2E` / `PG17-2F`: **NOT VERIFIED / PENDING CI** (PG `18.7` passed; exact PG `17.x` pending CI).
  - External/manual blockers (`neondb_owner` rotation, `AUTH-01/03/05/06`, `C3-CF-01`, `KYC-05/06`, `C3-KMS`, `REF-02`, `POUT-01`, `C5-RECON`, legal/compliance approvals): **OPEN / BLOCKED** (unchanged; not touched).
  - Push status: **NOT PUSHED** (awaiting explicit push authorization).
- **Release Decision:** **NO-GO** until hosted CI logs and external gates are independently reviewed.

---

## 5. Files Reviewed vs. Not Reviewed (This Session)

### Files read in full or inspected directly (10 files)
1. `pg-go/docs/SECURITY_OPEN_ITEMS_REGISTER.md`
2. `pg-go/docs/compliance/chunk3-external-dependencies.md`
3. `pg-go/docs/adr/037-chunk5-hybrid-refund-dispatch.md`
4. `pg-go/docs/security/AUTH-05-06-deployment-verification.md`
5. `pg-go/docs/M7-go-live-checklist.md`
6. `pg-go/deploy/systemd/tests/test_backup_db_pgpass.sh`
7. `pg-go/scripts/verify-live-db.sh`
8. `pg-go/.github/workflows/ci.yml` (lines 1–100)
9. `pg-react/package.json`
10. Directory/metadata listings only (`.env` key names only — no values read, `.github/workflows/`, `scripts/`, latest `migrations/` 170–178).

### Files not reviewed end-to-end in this session
- `pg-go`: 2,037 remaining regular files (executed via `go vet`, Gate 07, and Go test suites rather than manual line-by-line review).
- `pg-react`: 388 remaining regular files (executed via `oxlint`, `tsc -b`, parity scripts, and Vitest rather than manual line-by-line review).
- Historical audit reads recorded prior to this session remain documented in `docs/SECURITY_OPEN_ITEMS_REGISTER.md`.
