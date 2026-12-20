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

## Explicit Boundaries Maintained

- No deployment executed.
- No automatic KYC approval — all successful DigiLocker retrievals continue to route to `pending_manual_review` (ADR-005).
- Minor onboarding (`FEATURE_MINOR_ONBOARDING`) remains disabled and rejected by startup validation (DPDP Rule 10).
- No new authentication architecture introduced.
