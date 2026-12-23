# Chunks 2–5 Closure Register

**Date:** 2026-12-23  
**Release Decision:** **NO-GO**  
**Scoring Model:** Three equally weighted milestone gates per chunk — (1) Implementation, (2) Local Verification, (3) External Acceptance (33.3% each).

---

## 1. Verified Chunk Closure Percentages

| Chunk | Gate 1: Implementation | Gate 2: Local Verification | Gate 3: External Acceptance | Verified Progress | Remaining |
|---|---|---|---|---|---|
| **2. Auth & Access** | Complete | Complete (Windows offline + WSL `-race` `auth`/`mfa-bootstrap`; live RLS/IDOR rerun blocked on `TEST_DATABASE_URL`) | Open (`AUTH-01`/`AUTH-05`, `AUTH-03`, `AUTH-06`, 3-role staging journey) | **66.7%** (2/3) | **33.3%** |
| **3. KYC & DigiLocker** | Complete | Complete (Windows offline + WSL `-race` `kyc` + Gate 07 + `pg-react` i18n/tests) | Open (`C3-CF-01`, `KYC-06`/`C3-WH-01`, `KYC-05`/`C3-RET-02`, KMS drill) | **66.7%** (2/3) | **33.3%** |
| **4. Payments** | Complete | Complete (Windows offline + WSL `-race` `finance`; live PG17 blocked) | Open (final live PG17, timeout/webhook ordering, ledger-to-settlement recon) | **66.7%** (2/3) | **33.3%** |
| **5. Refunds & Payouts** | Complete (`REF-01` accepted, UI complete) | Complete (Windows offline + WSL `-race` `finance` + `pg-react` 59/59) | Open (`REF-02`, `POUT-01`, provider/settlement recon, M7 go-live checks) | **66.7%** (2/3) | **33.3%** |
| **Overall (12 gates)** | **4 / 4** | **4 / 4** | **0 / 4** | **66.7%** (8/12) | **33.3%** (4/12) |

> **Honesty note:** This session independently reproduced local offline Go/frontend verification and added WSL Ubuntu Linux `-race` coverage on 6 core packages plus `test_backup_db_pgpass.sh`. Because zero external acceptance gates were executed and live PostgreSQL 17 (`TEST_DATABASE_URL`) remains unavailable, overall milestone closure remains **66.7% (8/12)** — external acceptance evidence cannot be assumed.

---

## 2. Open & Blocked Items Register

| Priority | ID | Item | Status | Owner | Unblock / Closure Condition |
|---|---|---|---|---|---|
| **P2 (Fixed)** | `ERR-PARITY-01` | Cross-repo error-code drift: `push.endpointInvalid` & `push.endpointConflict` added to `pg-go/internal/apierr/codes.go`, `pg-go/internal/apierr/error-codes.json`, `pg-react/src/i18n/error-codes.json`, and mapped in `TenantPushSubscribe` (`400`/`409`). | **FIXED (Offline Verified)** | Backend / Frontend | `npm run check:error-codes` exits `0` (`100 codes match byte-for-byte`), `TestAllCodes_MatchesErrorCodesJSONAndIncludesPushCodes` PASS, `TestTenantPushSubscribe_MapsErrorCodes` PASS, `TestAPIContract_ErrorEnvelopeSchema` PASS. Pre-existing `en-IN.ts` drift on unrelated `kyc.*`/`slot.*`/`onboarding.*`/`auth.mfa*`/`payment.refund*` keys noted separately. |
| **P1** | `PG17-2E` | Phase 2E live PostgreSQL 17 (`pg_test`) exact-version parity | **PENDING CI (PG 18.7 PASS)** | Backend / Infra | Live `pg_test` (PostgreSQL `18.7`) passed `DB-05` & webhook idempotency suites. Exact PG `17.x` parity requires hosted `.github/workflows/ci.yml` (`pgvector/pgvector:pg17`, `REQUIRE_DB=1`, `scripts/audit_skips.go`) after push authorization. |
| **P1** | `PG17-2F` | Phase 2F `DB-05` migration & live role-boundary verification | **PENDING CI (PG 18.7 PASS)** | Backend | `TestLivePlatformRefundRepo_DB05RoleBoundariesAndRollback` passed on `pg_test` (PG `18.7`, `22.75s`). Close only after exact PG `17.x` hosted CI run passes with zero skips. |
| **P1** | `C3-CF-01` | Cashfree Secure ID sandbox request/response fixtures | **OPEN** | Backend / Platform | Capture redacted fixtures per `CHUNK2_5_EXTERNAL_RUNBOOK.md` §2.1. |
| **P1** | `KYC-06` / `C3-WH-01` | Dedicated `CASHFREE_KYC_WEBHOOK_SECRET` & signed vectors | **OPEN** | Platform / Ops | Provision Secure ID secret in staging & pass signed/invalid/stale/duplicate tests. |
| **P1** | `C4-LIVE` | Chunk 4 live PG17, timeout/webhook-ordering & reconciliation | **OPEN / BLOCKED** | Backend / Finance | Execute §3 of runbook against `pg_test` + Cashfree PG sandbox. |
| **P1** | `REF-02` | Cashfree refund uniqueness, retries & lost-response recovery | **OPEN** | Backend / Ops | Execute §4.1 of runbook against Cashfree sandbox. |
| **P2** | `AUTH-01` / `AUTH-05` | Firebase SMS quotas, App Check, reCAPTCHA, toll-fraud, billing alerts | **OPEN** | Platform / Ops | Attach redacted console evidence per §1.1 of runbook. |
| **P2** | `AUTH-03` | Staging CORS & trusted proxy verification | **OPEN** | Platform / Ops | Run `scripts/verify/staging_auth_cors_probe.sh` & verify real client IP in logs. |
| **P2** | `AUTH-06` | Multi-replica cache disabled & cross-instance revocation | **OPEN** | Platform / Ops | Verify 2-replica staging revocation + DB outage `503`. |
| **P2** | `C2-JOURNEY` | Measured login journey for Owner, Manager, Tenant | **OPEN** | QA / Platform | Record staging p50/p95 latencies & status sequences for all 3 roles. |
| **P2** | `KYC-05` / `C3-RET-02` | Legal retention sign-off & purge verification | **OPEN** | Legal / Compliance / Ops | Written approval reconciled with DPDP (May 13, 2027) & UIDAI rules. |
| **P2** | `C3-KMS` | `KYC_DOC_CRYPTO_KEY` rotation drill & backup decrypt | **OPEN** | Platform / Ops | Execute rotation drill & `scripts/restore-test.sh` with `age` key. |
| **P2** | `POUT-01` | Merchant low-balance payout queuing configuration | **OPEN** | Ops / Finance | Confirm Payouts V2 queuing vs `REJECTED INSUFFICIENT_BALANCE` in sandbox. |
| **P2** | `C5-RECON` | Chunk 5 provider/settlement reconciliation & M7 checklist | **OPEN** | Finance / Ops | Signed reconciliation tie-out + M7 env/maker-checker confirmation. |
| **P2** | `CI-RACE-LINUX` | Hosted GitHub Actions Linux Go `-race ./...` + PG17 + 13 SHA-pinned workflows | **OPEN** | Platform / CI | Run `.github/workflows/ci.yml` on `ubuntu-latest` (including `internal/app` bootstrap fixes). |
| **Deferred** | `C3-MINOR-01` | DPDP Rule 10 guardian-consent controls | **DEFERRED (Launch-Safe)** | Product / Legal | Keep `FEATURE_MINOR_ONBOARDING=false` until implemented & legally approved. |
| **Blocked** | `CI-RACE-WIN` | Windows `go test -race` (`cgo.exe: exit status 2`) | **BLOCKED (Toolchain)** | Toolchain | Use WSL Ubuntu / hosted Linux CI for `-race`. |
| **Hold** | `DEPLOY` | Production deployment | **NOT EXECUTED** | Release Owner | Remain `NO-GO` until all P1/P2 gates pass. |

---

## 3. Recommended Closure Order

1. **Bootstrap remediation (`internal/app/bootstrap.go`)** is code-level complete (offline `gofmt`, `go vet`, `go test`); keep overall bootstrap security verification open until `CI-RACE-LINUX` and `PG17-2E` pass.
2. **Trigger hosted Linux CI** (`.github/workflows/ci.yml`) after explicit push authorization for full `go test -race ./...` + exact PG `17.x` service container (`pgvector/pgvector:pg17`, `REQUIRE_DB=1`, `scripts/audit_skips.go`).
3. **Close `PG17-2E` and `PG17-2F` (`DB-05`)** once exact PG `17.x` hosted CI logs confirm migration `179`, webhook concurrency/crash tests, and `DB-05` role-boundary/rollback tests passed with zero skips.
4. **Close Chunk 2 external checks** (`AUTH-01`/`05`, `AUTH-03`, `AUTH-06`, 3-role login journey).
5. **Close Chunk 3 provider, legal & KMS evidence** (`C3-CF-01`, `KYC-06`/`C3-WH-01`, `KYC-05`/`C3-RET-02`, `C3-KMS`).
6. **Close Chunk 4 live financial verification** (`C4-LIVE` webhook ordering & settlement reconciliation).
7. **Close Chunk 5 sandbox & reconciliation** (`REF-02`, `POUT-01`, `C5-RECON`, M7 checklist).

---

## 4. Clean-HEAD Verification Snapshot (2026-12-23)

- **Baseline committed HEADs:** `pg-go` at `d0a8c77`; `pg-react` at `873c329`.
- **Sequential cleanup commits (not pushed pending authorization):**
  - `pg-go` `09fbbbc`: removed flaky `Timeout: 2 * time.Second` override in `TestMetaWhatsAppSender_SendText_Success`, added `sync.Mutex` synchronization and JSON decode error assertion (`go vet ./internal/notification` PASS; Windows `go test -count=5` PASS `2.366s`; WSL Ubuntu `go test -race -count=5` PASS `1.168s`, 0 data races).
  - `pg-react` `239a305`: migrated deprecated Vitest 4 `test.poolOptions.forks.execArgv` to top-level `test.execArgv` in `vitest.config.ts` and wrapped async `vi.waitFor` assertions in `act(...)` via `waitForAct` in `src/test/platformFinance.test.tsx` (`npx tsc --noEmit` PASS; `platformFinance.test.tsx` 11/11 PASS `766ms`, 0 deprecation warnings, 0 `act()` warnings).
  - `pg-react` `5d17310`: audited all 14 extra legacy `error.*` keys across `pg-go` and `pg-react` — preserved 9 backend-emitted keys (`handlers_kyc.go` / `CONTRACT.md`), 2 active UI fallback keys (`error.kyc.revocationFailed`, `error.payment.refundHistoryFailed`), and 1 `CONTRACT.md`-documented key (`error.slot.room_full`); removed 2 proven-unused keys (`error.onboarding.room_master_missing`, `error.kyc.aadhaar_verify_failed`) from all 4 locale bundles (`npm run check:error-codes` PASS, 100 codes match byte-for-byte; `npx tsc --noEmit` PASS; `src/test/i18n.test.ts` 16/16 PASS `895ms`).
- **`pg-react` (`873c329` baseline):** `npm run check:error-codes` **PASS** (`EXIT=0`, 100 codes match byte-for-byte), `npx tsc --noEmit` **PASS** (`EXIT=0`), `npx vitest run i18n` **PASS** (`EXIT=0`, `src/test/i18n.test.ts` 16/16). All 4 locales have `0` missing `error.*` keys; 12 actively referenced/documented extra keys remain preserved.
- **`deploy/systemd/tests/test_backup_db_pgpass.sh` (WSL Ubuntu, `d0a8c77`):** **PASS** (`EXIT=0`, all 5 scenarios including IPv6 brackets).
- **Live `pg_test` (PostgreSQL `18.7`, not exact `17.x`):** migration `179_webhook_idempotency_claims.sql` applied; `TestLiveWebhookIdempotencyRepo_PG17ConcurrencyAndFencing` **PASS** (`5.83s`); `TestLiveWebhookIdempotency_CrashBoundaries` **PASS** (`18.28s`); `TestLivePlatformRefundRepo_DB05RoleBoundariesAndRollback` **PASS** (`22.75s`).
- **Full WSL Ubuntu `go test -race -count=1 ./...` (`d0a8c77`, owner terminal):** **0 data races across entire repo**; all packages **PASS** (including `internal/api` `61.074s`, `internal/app` `1.686s`, `internal/apierr` `1.254s`, `internal/kyc` `5.019s`, `internal/payment` `2.246s`, `internal/postgres` `19.441s`, `internal/jobs` `224.448s`). The lone parallel-load `httptest` timeout in `internal/notification` (`TestMetaWhatsAppSender_SendText_Success`, `3.04s`) was subsequently fixed and verified in `09fbbbc` (`-race -count=5`, `1.168s`, 0 data races).
- **Hosted CI PG `17.x` readiness (`.github/workflows/ci.yml`):** Verified workflow uses `pgvector/pgvector:pg17`, runs `go run ./cmd/migrate`, sets `REQUIRE_DB=1` and `TEST_DATABASE_URL`, runs `go test -race -v -coverprofile=coverage.out ./...`, and fails on any skip via `scripts/audit_skips.go`. Ready to run once push is authorized.
- **Open items retained:** hosted Linux CI `CI-RACE-LINUX`, exact PG `17.x` parity (`PG17-2E` / `PG17-2F` pending CI), 12 preserved extra locale keys (9 backend-emitted, 2 UI fallbacks, 1 contract-documented), external console/sandbox/legal gates, and rotation of the previously exposed `neondb_owner` password.
