# Chunks 2–5 Requirement-to-Evidence Traceability Matrix

**Date:** 2026-12-22  
**Legend:**
- **PASS (Local)** — Verified in this session on Windows/WSL offline without remote DB.
- **PASS (Prior Recorded)** — Recorded as passing in repository docs; **not** independently rerun in this session (e.g., requires `TEST_DATABASE_URL`).
- **FAIL** — Failed in this session.
- **BLOCKED** — Cannot run in this session due to missing prerequisite (`TEST_DATABASE_URL`, Windows `cgo`, `age`, etc.).
- **OPEN (External)** — Requires external console, Cashfree sandbox, staging runtime, or legal sign-off.

---

## Chunk 2 — Auth & Access

| ID | Requirement / Gate | Source / Script Reference | Current Status | Evidence (This Session vs. Prior) | Owner |
|---|---|---|---|---|---|
| `AUTH-02` | Tenant & property RLS / IDOR isolation | `docs/SECURITY_OPEN_ITEMS_REGISTER.md` | **PASS (Prior Recorded) / BLOCKED (Live Rerun)** | Prior: 8/8 live RLS + 6/6 live route IDOR batches PASS on `pg_test`. This session: live rerun `BLOCKED — TEST_DATABASE_URL unavailable`. Offline `internal/auth` & `internal/api` PASS (Windows), `internal/auth` `-race` PASS (WSL Ubuntu). | Backend / QA |
| `AUTH-01` / `AUTH-05` | Firebase SMS quotas, App Check, reCAPTCHA, toll-fraud, billing alerts | `docs/security/AUTH-05-06-deployment-verification.md` | **OPEN (External)** | Backend rate limits verified in unit tests; Firebase/GCP console settings unverified. | Platform / Ops |
| `AUTH-03` | Staging CORS allowlist & trusted proxy verification | `scripts/verify/staging_auth_cors_probe.sh` | **OPEN (External)** | Code supports explicit origins & trusted proxies; staging runtime unverified. | Platform / Ops |
| `AUTH-06` | Multi-replica cache disabled & cross-instance revocation | `docs/security/AUTH-05-06-deployment-verification.md` | **OPEN (External)** | Startup guard implemented; 2-replica staging revocation + DB-loss 503 test unverified. | Platform / Ops |
| `C2-JOURNEY` | Measured login journey for Owner, Manager, Tenant | `docs/audits/chunk2-5-closure/CHUNK2_5_EXTERNAL_RUNBOOK.md` | **OPEN (External)** | Staging end-to-end latency/flow evidence not yet recorded. | QA / Platform |
| `AUTH-A1` / `AUTH-A2` / `AUTH-A3` | Legacy decrypt retirement, Windows ACL, replica sentinels | `docs/SECURITY_OPEN_ITEMS_REGISTER.md` | **PASS (Local)** | `cmd/mfa-bootstrap` PASS (Windows & WSL Ubuntu `-race`). DB audit for zero legacy ciphertexts remains external. | Backend / Ops |

---

## Chunk 3 — KYC & DigiLocker

| ID | Requirement / Gate | Source / Script Reference | Current Status | Evidence (This Session vs. Prior) | Owner |
|---|---|---|---|---|---|
| `KYC-01` | DigiLocker preflight consent & `eaadhaar == "Y"` check | `internal/kyc`, `docs/SECURITY_OPEN_ITEMS_REGISTER.md` | **PASS (Local)** | `internal/kyc` PASS (Windows `14.285s`, WSL Ubuntu `-race` `2.252s`). | Backend |
| `KYC-02` / `KYC-02-R1/R2/R3` | 6-state doc-fetch machine, atomic claim & durable manual-review commit | `migrations/175_kyc_digilocker_doc_fetch_state.sql`, `internal/kyc`, `internal/postgres` | **PASS (Local) / BLOCKED (Live Rerun)** | Local unit & `-race` PASS (WSL Ubuntu). Prior live `TestLiveKYCRepo_DigiLockerDocFetchAtomicityAndBoundaries` recorded PASS on `pg_test` (16.49s); rerun blocked on `TEST_DATABASE_URL`. | Backend |
| `KYC-03` / `KYC-03-R1` | 10m link validity, 2–10m reconcile window, UI notices in 4 locales | `pg-react` `kycOnboardingGate.test.tsx`, `i18n.test.ts` | **PASS (Local)** | `pg-react` `npm run lint` (100% i18n parity, 1,338 keys) & Vitest 59/59 PASS. `cmd/kyc-expiry` PASS (`0.703s`). | Backend / Frontend |
| `MIG-175-R1` / `MIG-174-R1` | Lock safety static linter (`SET lock_timeout`) | `internal/postgres/migration_gate07_test.go` | **PASS (Local)** | `TestGate07_LockSafetyStaticLinter` PASS (`4.79s`). | Backend |
| `C3-CF-01` | Cashfree Secure ID sandbox request/response fixtures | `docs/compliance/chunk3-external-dependencies.md` | **OPEN (External)** | Real sandbox fixtures for `/digilocker` create, status, and document endpoints not yet captured. | Backend / Platform |
| `KYC-06` / `C3-WH-01` | Dedicated `CASHFREE_KYC_WEBHOOK_SECRET` & signed webhook vectors | `docs/compliance/chunk3-external-dependencies.md` | **OPEN (External)** | Fail-closed config check passes locally; staging secret provisioning & signed sandbox vectors open. | Platform / Ops |
| `KYC-05` / `C3-RET-02` | Legal retention approval (DPDP Act/Rules & UIDAI) | `docs/compliance/chunk3-external-dependencies.md` | **OPEN (External)** | Product principle recorded; written legal durations & backup purge test open. | Legal / Compliance / Ops |
| `C3-KMS` | `KYC_DOC_CRYPTO_KEY` rotation drill & backup decrypt | `docs/compliance/chunk3-external-dependencies.md` | **OPEN (External)** | Rotation drill not yet executed; `age` absent in WSL Ubuntu. | Platform / Ops |
| `C3-MINOR-01` | DPDP Rule 10 guardian-consent controls | `docs/compliance/chunk3-external-dependencies.md` | **DEFERRED (Launch-Safe)** | Gated off via `FEATURE_MINOR_ONBOARDING=false` (rejected at startup if enabled). | Product / Legal |

---

## Chunk 4 — Payments

| ID | Requirement / Gate | Source / Script Reference | Current Status | Evidence (This Session vs. Prior) | Owner |
|---|---|---|---|---|---|
| `C4-LOCAL` | Payment unit, handler, invariant & race tests | `internal/finance`, `internal/api`, `internal/postgres` | **PASS (Local)** | Windows offline PASS (`internal/finance` `9.772s`, `internal/api` `27.927s`, `internal/postgres` `6.095s`). WSL Ubuntu `-race` PASS (`internal/finance` `3.551s`). | Backend |
| `C4-LIVE-PG` | Final live PostgreSQL 17 verification | `scripts/verify-live-db.sh` | **BLOCKED** | `TEST_DATABASE_URL` unavailable. | Backend / Infra |
| `C4-WEBHOOK` | Provider timeout & webhook-ordering tests (duplicate, late, out-of-order) | `CHUNK2_5_EXTERNAL_RUNBOOK.md` §3 | **OPEN (External)** | Requires Cashfree PG sandbox + live `pg_test`. | Backend / QA |
| `C4-RECON` | Ledger-to-settlement reconciliation evidence | `CHUNK2_5_EXTERNAL_RUNBOOK.md` §3 | **OPEN (External)** | Sandbox settlement report vs double-entry ledger tie-out pending. | Finance / QA |

---

## Chunk 5 — Refunds & Payouts

| ID | Requirement / Gate | Source / Script Reference | Current Status | Evidence (This Session vs. Prior) | Owner |
|---|---|---|---|---|---|
| `REF-01` | Hybrid transactional outbox refund architecture | `docs/adr/037-chunk5-hybrid-refund-dispatch.md` | **PASS (Accepted)** | ADR-037 accepted; `internal/finance` PASS (Windows & WSL Ubuntu `-race`); `cmd/cashfree-poll` PASS (`1.024s`). | Backend |
| `C5-UI` | Platform payout batch approval UI & safety tests | `pg-react` (`platformFinance.test.tsx`, `refundApprovalsPanel.test.tsx`, `refundSafety.test.tsx`) | **PASS (Local)** | Vitest 59/59 files, 330/330 tests PASS; `oxlint` 0 errors/0 warnings. | Frontend |
| `REF-02` | Cashfree sandbox refund uniqueness, retries & lost-response recovery | `docs/SECURITY_OPEN_ITEMS_REGISTER.md` | **OPEN (External)** | Sandbox verification for same/different `x-idempotency-key` and lost response open. | Backend / Ops |
| `POUT-01` | Merchant low-balance payout queuing config | `docs/SECURITY_OPEN_ITEMS_REGISTER.md` | **OPEN (External)** | Cashfree Payouts V2 queuing vs `REJECTED INSUFFICIENT_BALANCE` unverified. | Ops / Finance |
| `C5-RECON` | Provider & settlement reconciliation + M7 go-live checklist | `docs/M7-go-live-checklist.md` | **OPEN (External)** | Payout env secrets, maker-checker live check, and signed reconciliation pending. | Finance / Ops |

---

## Cross-Cutting Blockers

| ID | Gate | Current Status | Evidence | Owner |
|---|---|---|---|---|
| `ERR-PARITY-01` | Cross-repo error-code parity (`pg-react` vs `pg-go`) | **FAIL (New)** | `pg-react` has `push.endpointInvalid` and `push.endpointConflict` (100 codes); `pg-go` has 98. Will break CI `frontend` job. | Backend / Frontend |
| `CI-RACE-WIN` | Windows `go test -race` | **BLOCKED** | `runtime/cgo: ...cgo.exe: exit status 2` on Windows Go `go1.26.12`. | Toolchain |
| `CI-RACE-WSL` | WSL Ubuntu core `-race` (6 packages) | **PASS (Local WSL)** | `internal/config`, `internal/auth`, `internal/kyc`, `internal/finance`, `cmd/mfa-bootstrap`, `cmd/join-pending-expiry` PASS. | Backend |
| `CI-RACE-LINUX` | Hosted GitHub Actions Linux Go `-race ./...` + PG17 | **OPEN (CI)** | First live run of 13 SHA-pinned workflows pending. | Platform / CI |
| `PG17-2E` | Phase 2E live PostgreSQL 17 (`pg_test`) | **BLOCKED** | `TEST_DATABASE_URL` unavailable (other `.env` DB URLs unauthorized). | Backend / Infra |
| `PG17-2F` | Phase 2F `DB-05` migration | **BLOCKED** | Depends on Phase 2E completion. | Backend |
| `BAK-PGPASS` | `test_backup_db_pgpass.sh` (native Linux) | **PASS (Local WSL) / OPEN (CI)** | Passed 5/5 scenarios in WSL Ubuntu (`bash 5.3.9`, `python3 3.14.4`). Hosted CI run & `age` restore drill still open. | Platform / Ops |
| `DEPLOY` | Production deployment | **NOT EXECUTED** | Held pending closure of all release gates (`NO-GO`). | Release Owner |
