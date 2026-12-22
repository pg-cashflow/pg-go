# Chunks 2–5 External Verification Runbook

**Generated:** 2026-12-22  
**Release Decision:** **NO-GO** until all mandatory external acceptance gates below produce recorded, reproducible evidence.  
**Scope:** Staging, Firebase Console, Cashfree Sandbox, Live PostgreSQL 17 (`pg_test`), Linux CI, and Legal/Operations sign-off procedures.

---

## 0. Execution Prerequisites & Safety Rules

- **Never** run destructive or integration tests against `PROD_DATABASE_URL` or `STAGING_DATABASE_URL_UNPOOLED`.
- Use only an isolated PostgreSQL 17 `pg_test` database provided via `TEST_DATABASE_URL`.
- Never commit secrets, tokens, webhook secrets, or database passwords into either repository.
- Capture redacted request/response payloads, HTTP status codes, timestamps (UTC), and test command outputs as acceptance evidence.

---

## 1. Chunk 2 — Auth & Access External Checks

### 1.1 `AUTH-01` / `AUTH-05`: Firebase Phone Auth, Quotas, App Check & reCAPTCHA
**Owner:** Platform / Ops  
**Console paths:** Firebase Console (`FIREBASE_PROJECT_ID`) & Google Cloud Console.

1. **Authorized domains:** Firebase Console → Authentication → Settings → Authorized domains.
   - Verify only staging/production domains are listed (`localhost` removed or restricted to dev project).
2. **SMS quotas & region allowlist:** Identity Platform / Firebase Console → Quotas.
   - Record daily SMS send cap and verify country allowlist is restricted to target region (`+91`).
3. **SMS pumping / toll-fraud protection:** Authentication → Settings → SMS Pumping Protection.
   - Confirm enabled and set to block/challenge anomalous traffic.
4. **App Check:** Firebase Console → App Check.
   - Confirm reCAPTCHA Enterprise / Play Integrity / App Attest enforcement is enabled for web & mobile and backend env sets `APP_CHECK_ENABLED=true`.
5. **reCAPTCHA Enterprise:** Google Cloud Console → reCAPTCHA Enterprise.
   - Verify domain binding, score threshold, and absence of test keys.
6. **Anomaly test:** Send repeated OTP requests across multiple test numbers/IPs; verify throttling/challenge kicks in.
7. **Billing alerts:** Confirm Google Cloud Billing alert covers unexpected SMS/Identity Platform spend spikes.

**Evidence to attach:** Redacted console screenshots, quota values, and timestamped throttle test log.

### 1.2 `AUTH-03`: Staging CORS & Trusted Proxy Verification
**Owner:** Platform / Ops  
**Script:** `scripts/verify/staging_auth_cors_probe.sh`

```bash
STAGING_BASE_URL="https://staging-api.example.com" \
ALLOWED_ORIGIN="https://staging.example.com" \
bash scripts/verify/staging_auth_cors_probe.sh
```

**Pass criteria:**
- Hostile `Origin: https://evil.example.com` preflight is **not** echoed in `Access-Control-Allow-Origin`.
- Allowed staging origin is echoed where expected.
- Staging request logs show real proxy/client IP, **not** spoofed `X-Forwarded-For: 203.0.113.99`.

### 1.3 `AUTH-06`: Multi-Replica Cache & Cross-Instance Revocation
**Owner:** Platform / Ops  
**Reference:** `docs/security/AUTH-05-06-deployment-verification.md`

1. Verify every staging replica sets `AUTH_API_REPLICA_COUNT` to actual orchestrator replica count and `AUTH_CACHE_MODE=disabled` when `AUTH_API_REPLICA_COUNT > 1`.
2. Authenticate User U on Replica A → capture access JWT `T1` and refresh cookie `R1`.
3. Call `POST /api/auth/logout` on Replica B.
4. Immediately send `POST /api/auth/refresh` with `R1` to Replica A → expect **HTTP 401**.
5. Immediately send `GET /api/auth/sessions` with `T1` to Replica A → expect **HTTP 401 (`auth.accessRevoked`)**.
6. Simulate DB outage with `AUTH_CACHE_MODE=disabled` → expect **HTTP 503 (`service.unavailable`)** (fail closed).

### 1.4 Measured Login Journey (All 3 Roles)
**Owner:** QA / Platform  
Execute end-to-end login + session refresh + logout on staging for:
- Owner (including MFA step-up if enabled)
- Manager (including MFA enforcement)
- Tenant (including onboarding guard & KYC gate)

Record p50/p95 latency, HTTP status sequence, and pass/fail per role.

---

## 2. Chunk 3 — KYC External, Legal & Key-Custody Gates

### 2.1 `C3-CF-01`: Cashfree Secure ID Sandbox Fixtures
**Owner:** Backend / Platform  
Capture real Cashfree Secure ID sandbox request/response fixtures (redacting any personal data) for:
1. `/digilocker` session create (`user_flow`, `verification_id`, link expiry).
2. `/digilocker` status poll:
   - Pending (before consent)
   - Authenticated with `eaadhaar: "Y"` and valid `document_consent`
   - Authenticated with `eaadhaar != "Y"` or missing Aadhaar consent (confirm zero document fetch call)
   - Expired (`LINK_EXPIRED`, `CONSENT_EXPIRED`, `EXPIRED`)
3. `/digilocker/document/AADHAAR`:
   - `200 OK` (verify `uid`/`aadhaar_number` masking, `year_of_birth`, `photo_link`, `status`)
   - `202` (`awaiting_provider` — verify no second request fired)
   - Definitive `4xx` (`failed`) vs timeout/`5xx` (`outcome_unknown`)

### 2.2 `KYC-06` / `C3-WH-01`: Cashfree Secure ID Webhook Signing Secret & Vectors
**Owner:** Platform / Ops  
1. Confirm staging sets `CASHFREE_KYC_WEBHOOK_SECRET` (or `CASHFREE_KYC_WEBHOOK_SECRETS`) to the **Secure ID client secret** — **not** `CASHFREE_WEBHOOK_SECRET` (PG webhook secret).
2. Send signed sandbox webhook with valid `x-webhook-timestamp` + `x-webhook-signature` (Base64 HMAC-SHA256 of `timestamp + rawBody`) → expect `200 OK`.
3. Replay with invalid signature → expect rejection (`401`/`400`).
4. Replay with stale timestamp outside tolerance → expect rejection.
5. Replay duplicate event → verify deduplication in `kyc_webhook_inbox`.

### 2.3 `KYC-05` / `C3-RET-02`: Legal Retention Approval & Purge Verification
**Owner:** Legal / Compliance / Ops  
1. Obtain written legal sign-off for post-closure retention durations for:
   - Active/post-move-out KYC record metadata (`masked_uid`, `verified_at`, status, trust tier)
   - Encrypted KYC documents & attested photos
   - `kyc_consent` (immutable DPDP proof of consent)
   - `kyc_webhook_inbox` (currently 30-day purge via `jobs.KYCInboxRetention`)
   - `kyc_audit_log` (non-PII action/actor/timestamp trail)
   - Database backup rolling retention & restore-scrub procedure
2. Reconcile against DPDP Act/Rules (commencing May 13, 2027) and UIDAI offline-verification regulations.
3. Verify automated purge jobs and execute a deletion + backup restore scrub test in staging/test env.

### 2.4 KMS / `KYC_DOC_CRYPTO_KEY` Rotation Drill
**Owner:** Platform / Ops  
1. Execute rotation drill per runbook: add new `KYC_DOC_CRYPTO_KEY` version while keeping previous key readable.
2. Verify historical encrypted KYC document decryption succeeds with old key version.
3. Verify new uploads encrypt with the active key version.
4. Restore an encrypted backup artifact using `scripts/restore-test.sh` and `BACKUP_AGE_IDENTITY`, and confirm decrypt works.

### 2.5 `C3-MINOR-01`: Guardian-Consent Controls (Deferred / Launch-Safe)
**Owner:** Product / Legal / Backend  
- Remains **gated off** (`FEATURE_MINOR_ONBOARDING=false`) and rejected by startup validation if enabled prematurely.
- Before enabling (target before May 13, 2027), implement and legally approve DPDP Rule 10 verifiable parental consent (adult guardian identity/age verification).

---

## 3. Chunk 4 — Payments Live Verification

**Owner:** Backend / QA / Finance  
Requires isolated `TEST_DATABASE_URL` (`pg_test`, PostgreSQL 17) and Cashfree PG sandbox.

1. Run live PostgreSQL verification suite (see Section 5.1).
2. Provider timeout & webhook-ordering tests:
   - Order created → timeout on synchronous status check → webhook arrives late (`PAYMENT_SUCCESS_WEBHOOK`).
   - Duplicate webhook delivery (idempotent ledger write, single receipt).
   - Out-of-order webhook (`USER_DROPPED` / `FAILED` arriving after `SUCCESS` must not downgrade paid state).
3. Ledger-to-settlement reconciliation evidence:
   - Capture sandbox settlement batch report vs PostgreSQL double-entry ledger totals.
   - Verify zero unexplained variance (gross captured − gateway fees − refunds = net settled).

---

## 4. Chunk 5 — Refunds & Payouts Sandbox Verification

**Owner:** Backend / Finance / Ops  
Reference: `docs/adr/037-chunk5-hybrid-refund-dispatch.md` & `docs/M7-go-live-checklist.md`.

### 4.1 `REF-02`: Cashfree Refund Uniqueness, Retries & Lost-Response Recovery
1. Submit refund with deterministic `refund_id` and UUID `x-idempotency-key` → record exact HTTP status and body.
2. Retry same `refund_id` with **same** `x-idempotency-key` → confirm idempotent response, single refund created.
3. Retry same `refund_id` with **different** `x-idempotency-key` → record exact Cashfree status/body (do **not** assume HTTP 409 proves success).
4. Simulate lost response (client timeout after dispatch) → verify worker marks ambiguous state and **reconciles first** via status lookup before any retry.
5. Verify no duplicate refund occurs at Cashfree or in PostgreSQL allocations/ledger.

### 4.2 `POUT-01`: Merchant Low-Balance Payout Behavior
1. Confirm merchant Payouts V2 low-balance queuing configuration with Cashfree support/dashboard (4-day default, configurable 1h–10d vs immediate `200 REJECTED INSUFFICIENT_BALANCE`).
2. Test payout transfer when Balance V1.2 `availableBalance` is insufficient; record exact webhook/status payload.
3. Verify `getBalance` is treated only as an operational warning, not a correctness guarantee.

### 4.3 Provider & Settlement Reconciliation + M7 Go-Live Checks
1. Verify `CF_PAYOUT_CLIENT_ID`, `CF_PAYOUT_CLIENT_SECRET`, `CF_PAYOUT_FUNDSOURCE_ID`, `CF_PAYOUT_WEBHOOK_SECRET`, `PAYOUT_ENCRYPTION_SECRET`, `PAYOUT_CHECKSUM_SECRET` (distinct from `JWT_SECRET`).
2. Confirm Platform Operations two-person maker-checker flow for payout batch approval & release (no owner-only bypass).
3. Produce signed reconciliation evidence matching Cashfree refund/payout reports to PostgreSQL ledger entries.

---

## 5. Cross-Cutting Infrastructure & CI Gates

### 5.1 Phase 2E — Live PostgreSQL 17 Verification (`pg_test`)
**Status:** `BLOCKED — TEST_DATABASE_URL unavailable`  
**Owner:** Backend / Infra

Once an isolated PostgreSQL 17 `pg_test` URL is supplied via `TEST_DATABASE_URL`:

```bash
export TEST_DATABASE_URL="postgres://<user>:<pass>@<host>:5432/pg_test?sslmode=require"
bash scripts/verify-live-db.sh
```

Or on Windows PowerShell:

```powershell
$env:TEST_DATABASE_URL = "postgres://<user>:<pass>@<host>:5432/pg_test?sslmode=require"
.\scripts\verify-live-db.ps1
```

Specifically confirm:
- Migration dry-run/apply through latest migration (`178_platform_ops_payout_approval_snapshots.sql`).
- `TestLiveKYCRepo_DigiLockerDocFetchAtomicityAndBoundaries`
- All 8 live RLS tests + 6 live route-level IDOR batch tests.
- `pgapp_worker` permissions for `settings.Get` and `joins.RejectStalePendingForProperty` (`WWO-04`).
- `platform_refund_repo.go` 7 outer `WithinTx` sites (`DB-01`/`DB-04`).
- SQL control scripts (`ledger_controls_test.sql`, `ledger_trigger_coverage_test.sql`, `rls_coverage_test.sql`, `rls_property_scope_ratchet.sql`).

### 5.2 Phase 2F — `DB-05` Migration
**Status:** Blocked on Phase 2E completion.  
**Owner:** Backend

Execute only after Phase 2E passes on live PostgreSQL 17 `pg_test`.

### 5.3 Hosted Linux Go 1.26.12 `-race` CI & Backup Verification
**Owner:** Platform / CI  
1. Trigger `.github/workflows/ci.yml` on GitHub Actions (`ubuntu-latest`) to verify:
   - All 13 SHA-pinned workflows execute cleanly on their first live run.
   - Full `go test -race ./...` passes on hosted Linux CI with PostgreSQL 17 service container.
   - Frontend job passes (`npm ci`, `npm audit --audit-level=high`, `npm run lint`, `npm run check:error-codes`, `npm run test`, `npm run build`).
   - **Pre-requisite blocker discovered 2026-12-22:** Resolve `check:error-codes` drift (`push.endpointInvalid` and `push.endpointConflict` present in `pg-react` [100 codes], missing from `pg-go` [98 codes]) before CI frontend job can go green.
2. Execute native Linux backup verification in CI/staging host (`deploy/systemd/tests/test_backup_db_pgpass.sh`) and full encrypted restore drill (`scripts/restore-test.sh` with `BACKUP_AGE_IDENTITY` against a real `.dump.age` artifact).

### 5.4 Deployment Hold
- Deployment remains **NOT EXECUTED / NO-GO** until Sections 1–5.3 have attached passing evidence and formal release sign-off.
