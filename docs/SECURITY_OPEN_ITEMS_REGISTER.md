# Security Audit Open-Items Register (Chunks 2 & 3)

Generated: 2026-12-20  
Scope: Implementation of KYC-01, KYC-02, KYC-03 across `pg-go` and `pg-react`, plus Chunk 2 & Chunk 3 verification tracking.  
**Note:** No staging configuration or provider sandbox credentials are claimed verified unless backed by live execution evidence.

## Implemented Fixes

| ID | Severity | Repo(s) | Summary | Status |
|---|---|---|---|---|
| KYC-01 | P1 | `pg-go` | Parsed `user_details.eaadhaar`, `document_consent`, and `document_consent_validity` in `GetDigiLockerStatus`; added `CanRetrieveAadhaarReason()` / `CanRetrieveAadhaar()`; enforced preflight check before claiming or calling `GetDigiLockerAadhaar`. Zero document requests when consent is missing, non-Aadhaar, or `eaadhaar != "Y"`. | Implemented & unit-tested |
| KYC-02 | P2 | `pg-go` | Added migration `migrations/175_kyc_digilocker_doc_fetch_state.sql` with 6-state machine (`not_started`, `in_flight`, `fetched`, `awaiting_provider`, `failed`, `outcome_unknown`), atomic `ClaimDigiLockerDocFetchTx`, `CompleteDigiLockerDocFetchTx`, and stale claim watchdog `MarkStaleDigiLockerDocFetchUnknown`. Removed document retrieval completely from `PollDigiLockerStatus`. HTTP 202 records `awaiting_provider` with no second request. Timeout records `outcome_unknown` with no automatic re-fetch. | Applied on `pg_test`, unit- & live-tested |
| KYC-03 | P2 | `pg-go`, `pg-react` | Aligned `DigiLockerConsentWindow = 10 * time.Minute` and `DigiLockerReconcileMinAge = 2 * time.Minute` (2–10m read-only reconciliation window, expiry runs before reconciliation). Added stale `in_flight` watchdog (`DigiLockerDocFetchStaleAfter = 5 * time.Minute`). Updated `TenantKYCCard.tsx` and all 4 locales (`en-IN`, `kn-IN`, `ta-IN`, `te-IN`) with 10-minute link validity notice, Aadhaar-linked prerequisite notice, expired session banner, and `Start New DigiLocker Session` CTA. | Implemented & verified (`tsc`, `i18n.test.ts`, Go tests) |

## Open External & Configuration Items

| ID | Severity | Area | Current Evidence / Gap | Required Closure Action | Owner |
|---|---|---|---|---|---|
| AUTH-01 | P2 | Firebase phone login quotas & anti-abuse | Backend rate-limits token exchanges (`firebase_phone_limit.go`). Browser SMS requests go directly to Firebase. Firebase console quotas, App Check enforcement, and regional SMS allowlists are not verified in this environment. | Verify Firebase Auth SMS quotas, App Check, reCAPTCHA, and regional SMS allowlists in Firebase Console. Test repeated SMS sends across phones, IPs, and clients. | Platform / Ops |
| AUTH-02 | P1 | Tenant & property RLS / IDOR isolation | **VERIFIED ON `pg_test` (8/8 live RLS + 6/6 live route IDOR batches PASS)** | Executed via sanctioned `ALLOW_REMOTE_TEST_DB=1` against authorized direct `pg_test` (`ep-tiny-wildflower-b3hju00b.c-4.ap-southeast-1.aws.neon.tech` / `pg_test`). All 8/8 live PostgreSQL RLS tests PASS (`TestLiveIDOR_RLSIsolationAndForceRLS`, `TestLivePostgresFailClosedRLS`, `TestLiveSQL_RLSCoverage`, `TestLiveSQL_RLSPropertyScopeRatchet`, `TestLiveSQL_RLSDeepVerifyPG17`, `TestSamePropertyTenantIsolationLive`, `TestChunk2UsersRLSAndAuthGuardsLive`, and `TestLiveUsers_ForceRLSAndAuthLookupIsolation` after fixing hardcoded phone fixture collision). All 6/6 live route-level IDOR batch tests PASS (`TestIDORBatch1_ManagerRoutes_LivePG`, `TestIDORBatch2A_TenantRoutes_LivePG`, `TestIDORBatch2B_OwnerPaymentsAndRefunds_LivePG`, `TestIDORBatch2B_OwnerPayoutsSettlementsRecon_LivePG`, `TestIDORBatch3AB_OwnerKYCAndDepartures_LivePG`, `TestIDORBatch3CDE_OwnerOpsManagersAndReports_LivePG`). **Reminder:** rotate database password if previously exposed in chat. | Backend / QA |
| AUTH-03 | P2 | Staging CORS & trusted proxies | Code supports explicit `CORS_ALLOWED_ORIGINS` and trusted proxy configuration (`internal/api/router.go`, `router_middleware.go`). Actual staging runtime values are unverified here. | Inspect deployed staging `CORS_ALLOWED_ORIGINS` and `TrustedProxies`. Verify hostile origins, preflights, and spoofed `X-Forwarded-For` headers are rejected. | Platform / Ops |
| KYC-05 | P2 | KYC retention & deletion matrix | **Product principle confirmed by owner:** retain verified KYC state for as long as the user/tenancy remains active to minimize re-KYC friction, while deleting revoked/rejected/transient PII promptly. Exact retention periods for backups, audit logs, and provider records require formal sign-off (see matrix below). | Confirm exact statutory durations with legal/compliance, configure automated purge schedules and backup retention policy, and test deletion + restore behavior. | Legal / Compliance / Ops |
| KYC-06 | P2 | Cashfree Secure ID webhook signing secret | `internal/config/validate.go` strictly requires `CASHFREE_KYC_WEBHOOK_SECRET` (or `CASHFREE_KYC_WEBHOOK_SECRETS`) whenever Cashfree KYC credentials are set. Local `.env` contains `CASHFREE_WEBHOOK_SECRET` (PG webhook key) and does **not** set `CASHFREE_KYC_WEBHOOK_SECRET`. | Confirm staging sets `CASHFREE_KYC_WEBHOOK_SECRET` to the **Secure ID client secret** (not the Payment Gateway webhook secret). Test signed sandbox webhook delivery, stale timestamps, and invalid signatures. | Platform / Ops |

## Independent Verification Findings (Round 2)

| ID | Severity | Finding | Status | Evidence / Action |
|---|---|---|---|---|
| KYC-02-R1 | P1 | Document marked `fetched` before durable evidence storage | **FIXED & UNIT-TESTED** | `GetTenantName` moved before claim/Cashfree call in `internal/kyc/service.go`. Removed early `finalizeFetch(DocFetchFetched)`. Added atomic `SubmitManualReviewAndMarkFetchedTx` in `internal/postgres/kyc_repo.go` (reusing shared `submitManualReviewWithCandidatesInner`) with 3 bounded persistence retries using original bytes. Regression tests `TestKYC02R1_*` pass. |
| KYC-03-R1 | P2 | Separate 60s `KYCReconciler` lacked 10-minute upper bound | **FIXED & UNIT-TESTED** | Added `created_at > NOW() - INTERVAL '10 minutes'` to `ListStalePendingVerifications` and `ClaimDigiLockerDocFetchTx` in `internal/postgres/kyc_repo.go`. Enforced `DigiLockerLinkValidity = 10 * time.Minute` before and after provider status I/O in `internal/kyc/reconciler.go`. Updated `deploy/systemd/README.md`. Regression tests `TestKYCReconciler_DigiLocker_TenMinuteBoundary` pass. |
| MIG-175-R1 | P2 | Migration 175 missing `SET lock_timeout` | **FIXED** | Added `SET lock_timeout = '5s';` to `migrations/175_kyc_digilocker_doc_fetch_state.sql`. `TestGate07_LockSafetyStaticLinter` no longer flags migration 175. |
| MIG-174-R1 | P2 | Migration 174 missing `SET lock_timeout` | **RESOLVED (GRANDFATHERED)** | Migration 174 applied and recorded in `pg_test` `schema_migrations`; narrowly grandfathered in `internal/postgres/migration_gate07_test.go` to preserve checksum immutability. `TestGate07_LockSafetyStaticLinter` **PASS** (0.10s). |
| KYC-02-R2 | P2 | SQL claim concurrency & atomic tx lacked live PostgreSQL test | **PASS ON REAL `pg_test`** | Executed `TestLiveKYCRepo_DigiLockerDocFetchAtomicityAndBoundaries` via sanctioned `ALLOW_REMOTE_TEST_DB=1` against `pg_test` (**PASS**, 16.49s): 8-way concurrent claim race (1 win), claim mismatch rejection & rollback, atomic `pending_manual_review` + `fetched` commit, >10m expired claim rejection, and 2–10m `ListStalePendingVerifications` SQL bounds. Live run also caught & fixed a real production bug (`masked_uid CHAR(4)` vs Cashfree's 12-char `"xxxxxxxx5647"` — normalized in `submitManualReviewWithCandidatesInner`). |
| KYC-02-R3 | P3 | Provider error handling & systemd docs alignment | **FIXED & UNIT-TESTED** | `internal/kyc/service.go` now classifies only definitive 4xx provider errors as `failed`, while timeouts, 5xx, and ambiguous transport errors become `outcome_unknown`. `deploy/systemd/README.md` updated to document the 2–10 minute window, 60s reconciler, 5m expiry sweep, and KYC-02 durable claim policy. |

## Proposed KYC Data Retention Matrix (KYC-05 — Pending Formal Sign-Off)

Principle: *Keep verified KYC active for the duration of an active user/tenancy to reduce user friction; minimize and purge transient, rejected, expired, and revoked PII promptly.*

| Data Category | Recommended Policy | Status |
|---|---|---|
| Active verified KYC record (`masked_uid`, `verified_at`, status, trust tier) | Retain while tenant account/tenancy remains active; clear on consent revocation or account deletion (subject to statutory holds). | Aligned with owner principle; verify exact post-move-out window |
| Raw identity fields (`name`, `dob`, `gender` from DigiLocker) | Cleared immediately in memory after comparison and HMAC fingerprint generation (`internal/kyc/service.go`). | Verified in source |
| Encrypted KYC documents & attested photos | Retain while verification is active / under review (encrypted with 32-byte `KYC_DOC_CRYPTO_KEY`); purge immediately on revocation or configured post-closure window. | Pending staging key + backup deletion verification |
| Pending / failed / expired session records | Expire DigiLocker links at 10 minutes; clear transient PII on expiry/failure (`ExpireConsentWindowPendingDigiLocker`). | Verified in source |
| Consent evidence (server-owned text, version, IP, user agent, timestamp) | Retain as immutable legal/DPDP proof of consent while tenancy is active + statutory limitation period. | Needs legal confirmation of post-closure duration |
| `kyc_webhook_inbox` processed rows | Purge after 30 days (`jobs.KYCInboxRetention`). | Verified in source |
| KYC audit logs (non-PII action/actor/timestamp trail) | Retain for compliance/security forensics (no raw Aadhaar/PII stored). | Needs legal confirmation of retention window |
| Database backups | Follow encrypted rolling retention window; document restore scrub procedure so revoked/deleted KYC PII is not silently resurrected. | Unverified — requires infrastructure config |

## Chunk 5 — Refunds & Payouts Policy Decisions (Locked 2026-12-21)

### Architecture & Policy Decisions (REF-01 Closed)

| Area | Locked decision |
|---|---|
| Refund dispatch architecture | Keep hybrid transactional outbox + worker + webhook/poller reconciliation. Commit refund, allocations, and `payment_commands` atomically; commit worker claim before outbound HTTP dispatch. |
| Duplicate payment capture | Quarantine for owner review (`unmatched_gateway_receipts` / unapplied payment). No automatic gateway refund. |
| Confirmed departure balance | Create payout ledger entry (`payout_items` or `offline_cash` liability) only after deductions and verified payee checks. |
| Disputed deductions | Require owner approval. |
| Ambiguous refund settlement | Reconcile first. Never blindly retry. |
| Refund retries | Reuse deterministic `refund_id` and deterministic UUID `x-idempotency-key`. |
| **REF-02** | Keep open until Cashfree merchant sandbox verifies duplicate `refund_id` behavior (same key, new key, lost response, status lookup reconciliation). |
| **POUT-01** | Keep open until merchant low-balance queuing configuration is confirmed. Do **not** require `getBalance` preflight as a correctness guarantee. |

### Cashfree Documentation Corrections (2026-12-21)

1. Cashfree's public Create Refund reference documents `refund_id` uniqueness (3–40 alphanumeric chars) and idempotent `x-idempotency-key` UUID retries; it does **not** explicitly guarantee HTTP `409 Conflict` for duplicate `refund_id`. Never interpret every `409` as proof that the original refund succeeded.
2. `GET /payout/v1.2/getBalance` belongs to the **Balance V1.2 API** (response fields: `balance`, `availableBalance`), not Payouts V2. Use balance checks as an operational warning only — a preflight cannot prevent concurrent transfers from consuming the same funds.
3. Payouts V2 insufficient-balance rejection (`200 REJECTED INSUFFICIENT_BALANCE`) and low-balance transfer queuing (4-day default, configurable 1h–10d) are **distinct behaviors**; do not assume they are equivalent.
4. Merchant-specific behavior for both refunds and payouts requires sandbox evidence.

### Master Release-Gate Status (Reconciled 2026-12-22)

| Gate | Status | Evidence / Notes |
|---|---|---|
| Chunk 2 — Authentication (`A2-01`–`A2-05`, `A2-07` comment, `AUTH-01` matrix, P3 docs) | Source findings closed; external integration gates open | `AUTH-02` live-verified on `pg_test` (8/8 live RLS + 6/6 live route IDOR batches PASS). `AUTH-01` (Firebase Console SMS quotas/App Check/reCAPTCHA) and `AUTH-03` (staging CORS/trusted proxies) remain open. |
| Chunk 3 — KYC (`KYC-01`, `KYC-02`, `KYC-03`, `KYC-02-R1/R2/R3`, `MIG-175-R1`, `MIG-174-R1`) | Local code & `pg_test` DB checks passed; external sign-off open | `KYC-01` implemented & unit-tested; `KYC-02` applied on `pg_test`, unit- & live-tested (`TestLiveKYCRepo_DigiLockerDocFetchAtomicityAndBoundaries` PASS); `KYC-03` implemented & verified. External Cashfree fixtures (`C3-CF-01`), webhook signing (`KYC-06` / `C3-WH-01`), retention/legal sign-off (`KYC-05` / `C3-RET-02`), and KMS rotation drill remain open. |
| Chunk 4 — Payments (unit/handler/invariant tests, P3 lock-order note) | Provisionally accepted; final live PG & reconciliation evidence open | Final live PostgreSQL verification, provider timeout/webhook-ordering scenarios, and financial reconciliation evidence remain open. |
| Chunk 5 — Refunds & Payouts (hybrid architecture accepted, `REF-01` locked, batch approval UI added) | Architecture accepted; `REF-01` closed; frontend implemented; local audit & hardening complete; sandbox/config gates open | Backend migrations `176`/`178` & handlers verified (`TestPlatformPayoutBatchMakerChecker_RegressionSuite`, `TestPlatformApprovePayoutBatch_UsesSignedApprovalWhenSupported` PASS). Chunk 5 first-principles audit found no P0/P1 bypasses; hardened `loadAndValidatePendingBatchItemsTx` (loads complete `batch_id` item set up to `MaxPayoutBatchItems+1` and rejects non-pending items in Go). `go vet ./...` PASS, `TestGate07_LockSafetyStaticLinter` PASS, `./internal/finance` & `./internal/postgres` PASS. Platform payout batch approval frontend (`BatchApprovalsTab` in `pg-react/src/routes/platform/finance.tsx` + `@pg/types` + `src/api/platformFinance.ts` + all 4 locales) implemented and hardened; `pg-react` full suite (`oxlint` 0 errors/0 warnings, `tsc -b`, i18n 100% parity ratchet 552, **59/59 Vitest files, 330/330 tests**) PASS. `REF-02` and `POUT-01` remain open. |
| **AUTH-02** | **Verified on `pg_test`** | 8/8 live RLS + 6/6 live route IDOR batches PASS (reconciled from stale open entry). External password rotation reminder still applies if exposed. |
| **KYC-01 / KYC-02** | **Implemented / Live-tested** | Code & `pg_test` evidence recorded above (reconciled from stale open entry). Sandbox fixture confirmation remains tracked under `C3-CF-01` / `KYC-06`. |
| **AUTH-01 / AUTH-03** | Open (External / Staging) | Firebase Console quotas/App Check/reCAPTCHA; staging CORS & trusted proxies. |
| **KYC-05 / KYC-06 / C3-TEST-01 / C3-TEST-02** | Open (External / Legal / Ops) | Statutory retention sign-off, Secure ID webhook secret provisioning & vectors, KMS rotation drill, and remaining C3 test gates. |
| **REF-02 / POUT-01** | Open (External / Sandbox) | Cashfree refund uniqueness/retry sandbox verification; merchant low-balance queuing configuration. |
| **Linux Go 1.26.12 `-race` CI** | Green in WSL (CI run pending) | Full WSL Ubuntu `go test -race -count=1 ./...` passed every package except `internal/kyc` (`TestKYC02_ConcurrentWebhooks_OneDocRequest` race in `durableFetchFakeRepo`). Fixed in `internal/kyc/kyc_fixes_test.go` by returning shallow copies under `r.mu`; `go test -race -count=1 ./internal/kyc/...` **PASS** (`1.719s`, 0 data races). Hosted GitHub Actions `-race ./...` remains open. |
| **DB-05 (`platform_refund_repo.go`)** | **Verified live on `pg_test` (PG `18.7`)** | Added `WithinRefundRecoveryTx` (single connection/tx/commit, 4 explicit verified role phases: `pgapp_platform_ops` -> `pgapp_app(propID)` -> `pgapp_platform_ops` -> `pgapp_app(propID)`). All 7 outer `WithinTx` sites refactored; zero `WithinTx(` calls remain. `gofmt`, `go vet`, `TestWithinRefundRecoveryTx_NilPoolFailsClosed` (`-race`), and `TestLivePlatformRefundRepo_DB05RoleBoundariesAndRollback` **PASS** (`22.75s` on `pg_test`, PG `18.7`, not exact `17.x`: listing, sequential reads, stale-fence rollback, forced audit-failure rollback of both refund and command, 4-phase `ApplyRefundRequeue`, empty-property RLS returning 0 rows, and append-only audit trigger `P0001` confirmed). |
| **WEBHOOK-IDEMPOTENCY-02** | **Verified live on `pg_test` (PG `18.7`)** | Migration `179_webhook_idempotency_claims.sql` applied on `pg_test`. `TestLiveWebhookIdempotencyRepo_PG17ConcurrencyAndFencing` **PASS** (`5.83s`) and `TestLiveWebhookIdempotency_CrashBoundaries` **PASS** (`18.28s`, all 4 crash boundaries, `payments=1`, `payment_allocations=1`, `ledger_outbox_events=1`, `PAYMENT_SETTLED=1`, `409` payload conflict, `ErrStaleWebhookClaim` fencing, full cleanup). Live run also caught and fixed a real P1 RLS bug in `internal/payment/order_settlement.go` (`requestscope.WithPropertyID(ctx, intent.PropertyID)` before `WithinTx`). Note: `pg_test` is PostgreSQL `18.7`, not exact `17.x`. |
| **ERR-PARITY-01** | Fixed (Offline Verified; locale drift open) | See `docs/audits/chunk2-5-closure/CHUNK2_5_CLOSURE_REGISTER.md`: `push.endpointInvalid` & `push.endpointConflict` added to `internal/apierr/codes.go`, both `error-codes.json` files (100 codes byte-for-byte; `pg-react` committed at `7dcec5e`), `CONTRACT.md` (both tables), and mapped in `TenantPushSubscribe` (`400`/`409`). Global locale-key parity is **not** complete (unrelated `en-IN.ts` drift remains open as a separate task). |

## Explicit Boundaries Maintained

- No deployment executed.
- No automatic KYC approval — all successful DigiLocker retrievals continue to route to `pending_manual_review` (ADR-005).
- Minor onboarding (`FEATURE_MINOR_ONBOARDING`) remains disabled and rejected by startup validation (DPDP Rule 10).
- No new authentication architecture introduced.


## Offline Security Hardening Update (Phases 2A–2G, 2026-12-22)

- **WWO-01 / WWO-02:** Implemented & offline-tested (`cmd/cashfree-poll` `RefundLocker`/`RefundCommands`; `cmd/kyc-expiry` `KYCPublicKey` parsing & fail-closed startup). `RefundAlerter` remains optional pending standalone SMTP decision.
- **API-02 / API-03 / AUTH-A3:** Implemented & offline-tested (`RequireSameOrigin` scheme+host check; bounded `RequestIDMiddleware`; staging `AUTH_API_REPLICA_COUNT`/`AUTH_CACHE_MODE` sentinels).
- **Phase 2B.2 (CI):** All 13 `.github/workflows/*.yml` files pinned to verified 40-char commit SHAs with explicit least-privilege `permissions:`; YAML `13/13` valid. First live Actions run remains a release verification item.
- **DB-12 / DB-01 / DB-04 / Phase 2D.1:** `PaymentRepo.Create` & `ReconcileRefundTransition` switched to `PoolFromDB`; deterministic 5-GUC helpers (`WithinTx`, `WithinWorkerTx`, `WithinMaintTx`, `WithinPropertyTx`, `WithinPlatformOpsTx`) with live `current_user` re-verification on nested reuse; 47 mixed-pool call sites migrated; `bootstrap.go` (9) and `cmd/*` (8) tagged. `platform_refund_repo.go` (7 outer `WithinTx` sites) intentionally held pending live PG17 verification.
- **Phase 2G / 2G.1 / 2G.2 (offline):** `AUTH-A1` **closed offline** (both prod decrypt sites `mfa_service.go:287,352` verified using `decryptTOTPSecret`; retirement requires DB audit confirming zero legacy ciphertexts remain), `API-01` **closed offline** (all 5 handlers clean; 0 raw `err.Error()` JSON responses), `AUTH-A2` **closed offline** (Windows `icacls` `builtin\users` + SID check + 6/6 tests), `WWO-04` **closed offline** (fenced locks, timeouts, error logging, AND per-property `join_pending_ttl_days` via `RejectStalePendingForProperty` + `TestRunJoinPendingExpiry_PerPropertyTTL_WWO04` PASS), `WWO-06` (`.pgpass` + offline stub test `deploy/systemd/tests/test_backup_db_pgpass.sh`; Linux run pending), `WWO-07` (`parseVersionedKeysStrict` 6/6 PASS; Cashfree secret format check pending).
- **Round 3 Security Remediation (2026-12-22, commits `ea82bb5`–`bb90b60`):**
  - `DB-12` (`ea82bb5`): Repaired `stubCreateErrDBTX`/`stubCreateOKDBTX` with `stubTxDB` (`pgx.Tx` contract) and added `TestPaymentRepoCreate_FailsClosedOnNonTxDBTX`. Production fail-closed contract preserved. `go test -count=1 -run "TestPaymentRepoCreate" ./internal/postgres` **PASS**.
  - `WWO-04` (`2235949`): Extracted `run() error` in `cmd/join-pending-expiry/main.go` so deferred `release()` (10m TTL `ResourceLeaseManager`) and `pool.Close()` run on error; added `ctx.Err()` check and per-property error joining so a single property failure does not abort remaining properties. `go test -count=1 ./cmd/join-pending-expiry` **PASS**. Live PG17 `pgapp_worker` verification for `settings.Get` and `joins.RejectStalePendingForProperty` remains open under Phase 2E.
  - `DB-01` / `DB-04` (`79ab740`): Audited all 5 `ExecuteInTx` callers (all in `internal/postgres/refresh_token_repo.go`, `pgapp_app` ops) and enforced `checkNestedTxRole` + `verifyTxCurrentRole` for `pgapp_app` before reusing `TxFromContext`. `TestExecuteInTx_NestedRoleEnforcement` **PASS**.
  - `WWO-06` (`1d8d813`): Preserved IPv6 brackets in `deploy/systemd/backup-db.sh` `netloc` reconstruction and added IPv6 with-port/without-port cases to `deploy/systemd/tests/test_backup_db_pgpass.sh`. Git Bash + Python 3.12 run **PASS** (5/5 scenarios). Native Linux `bash`/`python3`/`libpq` CI run remains open.
  - `AUTH-A2` (`f28aa79`): Hardened `verifyWindowsACLOutput` to exact line-by-line ACE principal matching and added prefix-collision test (`HOST\operator2`). `go test -count=1 ./cmd/mfa-bootstrap` **PASS**.
  - Chunk 5 (`bb90b60`): Removed duplicate `EvidenceRef`/`EvidenceHash` empty-check blocks in `internal/api/handlers_platform_payouts.go`. `go test -count=1 -run "TestPlatform" ./internal/api` **PASS**.
  - `go vet ./...` **PASS** (exit 0). Windows `go test -race` blocked by `runtime/cgo` (`cgo.exe: exit status 2` on Windows Go 1.26.12); Linux CI `-race` run remains open.
- **Still Open / Blocked:** **Phase 2E / 2F (`PG17-2E`, `PG17-2F` / `DB-05`) exact PG `17.x` parity** (live `pg_test` PG `18.7` passed; exact PG `17.x` awaits hosted CI), **Linux Go 1.26.12 `-race` CI (`CI-RACE-LINUX`)**, **external/console/sandbox/legal gates** (`AUTH-01/03/05/06`, `C3-CF-01`, `KYC-05/06`, `C3-KMS`, `REF-02`, `POUT-01`, `C5-RECON`), and **rotation of the previously exposed `neondb_owner` password**.

## Clean-HEAD Synchronization Update (2026-12-23)

- **Frozen code/test HEADs prior to this doc sync:** `pg-go` at `0967ee4` (includes `d0a8c77`, `09fbbbc`, `0967ee4`); `pg-react` at `5d17310` (includes `873c329`, `239a305`, `5d17310`).
- **Sequential cleanup commits verified:**
  - `pg-go` `09fbbbc`: removed flaky `Timeout: 2 * time.Second` override in `TestMetaWhatsAppSender_SendText_Success` and added `sync.Mutex` synchronization + JSON decode error assertion (**PASS** — `go vet ./internal/notification`, Windows `go test -count=5` `2.366s`, WSL Ubuntu `go test -race -count=5` `1.168s`, 0 data races).
  - `pg-react` `239a305`: migrated deprecated Vitest 4 `test.poolOptions.forks.execArgv` to top-level `test.execArgv` and wrapped async `vi.waitFor` assertions in `act(...)` via `waitForAct` (**PASS** — `npx tsc --noEmit`, `platformFinance.test.tsx` `11/11` in `766ms`, 0 deprecation warnings, 0 `act()` warnings).
  - `pg-react` `5d17310`: audited 14 extra legacy `error.*` keys — preserved 9 backend-emitted keys, 2 UI fallback keys, and 1 `CONTRACT.md`-documented key; removed 2 proven-unused keys (`error.onboarding.room_master_missing`, `error.kyc.aadhaar_verify_failed`) across all 4 locales (**PASS** — `npm run check:error-codes` 100/100 byte-for-byte, `npx tsc --noEmit`, `src/test/i18n.test.ts` `16/16` in `895ms`).
- **Hosted CI & DB parity status:**
  - `DB-05` live integration (`TestLivePlatformRefundRepo_DB05RoleBoundariesAndRollback`): **PASS — PG 18.7** (`22.75s`).
  - `WEBHOOK-IDEMPOTENCY-02` live integration (`TestLiveWebhookIdempotencyRepo_PG17ConcurrencyAndFencing`, `TestLiveWebhookIdempotency_CrashBoundaries`): **PASS — PG 18.7** (`5.83s`, `18.28s`).
  - `CI-RACE-LINUX`: **OPEN** (pending push & GitHub Actions run of `.github/workflows/ci.yml`).
  - `PG17-2E` / `PG17-2F` exact PostgreSQL `17.x` parity: **NOT VERIFIED / PENDING CI** (`.github/workflows/ci.yml` confirmed to provision `pgvector/pgvector:pg17`, run `cmd/migrate`, set `REQUIRE_DB=1` and `TEST_DATABASE_URL`, run `go test -race -v ./...`, and enforce zero skips via `scripts/audit_skips.go`).
- **Explicitly unchanged manual blockers (OPEN):** `neondb_owner` credential rotation, `AUTH-01/03/05/06`, `C3-CF-01`, `KYC-05/06`, `C3-KMS`, `REF-02`, `POUT-01`, `C5-RECON`, and legal/compliance approvals. No `.env` edits, credential rotations, or external console calls performed.
- **Push status:** Not pushed pending explicit push authorization.
