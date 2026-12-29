# Staff Engineer — Decision Index

**Status:** Repository discovery baseline accepted (2026-12-29); operational `[UNKNOWN]` items remain open and acceptance of observed facts does not approve architecture or release readiness.

## Cross-cutting operating rule

Do not treat reverse-engineered observations as accepted decisions. Verify `[DISCOVERED]` records against the current branch and relevant production evidence before relying on them. Keep one feature/domain per file and update this index whenever a record is added, accepted, superseded, or closed.

## Initial coverage

Accepted repository domain baselines: auth, finance-ledger, payments, kyc, search, infra (operational `[UNKNOWN]` items remain open)

## Active feature decisions

- [`bulk-mark-paid`](bulk-mark-paid.md) — Thin handler extraction, reuse of `PaymentIntentStatus` & `OTPRepo`, error-code parity, PII-safe logging (Proposed — ADR-038).
