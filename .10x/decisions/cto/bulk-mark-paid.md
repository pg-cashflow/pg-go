# Bulk Mark-Paid — CTO Strategy Decision

**Date:** 2026-12-29
**Feature:** `bulk-mark-paid`
**Status:** Proposed (Phase 1 complete; awaiting Phase 3 package approval)
**Spec:** `.10x/specs/2026-12-29-bulk-mark-paid-design.md`

## Business Case & Problem Statement

PG owners collect cash rent from multiple tenants on rent day and currently face a hazardous choice: click single-due `mark-cash-paid` dozens of times or use the existing `/api/owner/dues/bulk-mark-paid/confirm` endpoint, which is **non-atomic**, lacks **step-up OTP**, lacks **idempotency**, fails to **deduplicate `due_ids`**, and does **not fence active Cashfree intents**. Shipping that existing handler to production would create real financial-integrity incidents (partial batch recognition, double recognition against Cashfree webhooks, and unauthorized cash fabrication).

## Build vs Buy / Alternatives Evaluated

| Option | Cost & Complexity | Risk | Verdict |
|---|---|---|---|
| **A. Remediate & harden existing `pg-go` endpoints in place (Recommended)** | ~2–3 engineering days; 1 expand-only migration (`196`); reuses existing PostgreSQL, `OTPRepo`, `payment_intents`, and `events` infrastructure | Low — boring PostgreSQL single-tx architecture, zero new external services | **Selected** |
| **B. Remove bulk endpoints; force single-due `mark-cash-paid` only** | Low code cost, high operational friction for PG owners on rent day (10–50 cash collections) | Medium — owners fall back to offline spreadsheets/delayed entry | Rejected |
| **C. Async workflow engine / external job queue** | High infra & ops burden; violates "boring by default" for a 50-row DB-local transaction | High — breaks synchronous all-or-nothing guarantee and complicates Cashfree fencing | Rejected |

## Strategic Direction & Reversibility

- **Door type:** Moderate (Two-way for API payload details while production is on HOLD; One-way for ledger/payment integrity invariants — hence full rigor).
- **Tech stack verdict:** Zero new dependencies. Stay strictly inside Go 1.26 modular monolith + PostgreSQL 17 (`pgx/v5`), reusing existing `otp_requests` (`purpose = "bulk_mark_paid"`), `payment_intents` / `payment_intent_quarantine`, and `events` outbox/post-commit settlement hooks.
- **Opportunity cost:** Small bounded investment that directly validates the integrated 10x-Team + Sixth Sense delivery pipeline on a real financial-core flow before lifting production HOLD.

## Risk Assessment

- **Blast radius if wrong:** Corrupted outstanding-dues balances, double payment recognition against Cashfree, or broken double-entry ledger conservation.
- **Mitigations:** Single PostgreSQL transaction, deterministic top-down lock ordering matching `intent_repo.go`, 50-due hard cap, mandatory server-pinned batch-bound OTP, durable `Idempotency-Key`, and live PostgreSQL concurrency tests (`REQUIRE_DB=1`) + `make golden` ledger conservation gate.
- **Release boundary:** Production remains on **HOLD** independently of this feature.

## Success Criteria & Review Point

- Zero partial-batch commits under injected mid-batch failures or concurrent Cashfree races.
- 100% of Confirm calls gated by owner-only auth + server-pinned `bulk_mark_paid` OTP + durable `Idempotency-Key`.
- Revisit batch cap (50) only after real production/load-test latency and lock-contention measurements exist.
