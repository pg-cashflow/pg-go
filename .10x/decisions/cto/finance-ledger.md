# Finance Ledger — Cto Discovery

**Evidence status:** Accepted repository baseline (2026-12-29, verified on `div_dev` at `07cd5d6`). Repository facts accepted; `[ROLE GUIDANCE]` and `[UNKNOWN]` operational items remain distinct and open. Acceptance of repository facts does not constitute architectural approval or release readiness.

## Domain summary

Finance and ledger behavior is concentrated in `internal/finance/`, with explicit finance invariants, journal-entry catalogue, PostgreSQL controls, reconciliation, and outbox/worker code.

## Observed evidence

- The finance package includes journal, ledger worker, balancer, mirror, payout dispatch, reconciliation, and concurrency/invariant tests. Source anchors: `internal/finance/journal.go`, `ledger_worker.go`, `balancer.go`, `mirror.go`, `payout_dispatcher.go`, and package tests.
- The project documents accounting invariants and journal entry types in `docs/finance/financial-invariants.md` and `docs/finance/journal-entry-catalogue.md`.
- Canonical ADRs 007–009, 015–016, 020, 023–024, 037 contain relevant liability, gateway clearing, payout lifecycle, ledger integrity, accounting-period, role/pool, invariant, and refund-dispatch decisions. See `docs/adr/README.md`.
- The checked-in migration sequence extends through 195 in this archive. Migrations 191 and 194 have finance-related titles.

## Role-specific interpretation

[ROLE GUIDANCE] Portfolio lens: identify why this domain matters to the rent/property operations product, what existing investments already cover, the cost of failure, and which questions need business-owner confirmation. Do not turn observed code into a new strategy decision.

- [ROLE GUIDANCE] Use `docs/finance/financial-invariants.md` and `docs/finance/journal-entry-catalogue.md` as the starting point before proposing finance-domain changes.
- [ROLE GUIDANCE] Treat migrations as immutable historical records and inspect the exact SQL before proposing follow-up changes.
- [ROLE GUIDANCE] A test name or documentation statement does not prove that the live production ledger is balanced; require fresh live evidence for operational claims.

## Unknowns and verification required

- [UNKNOWN] Current production ledger row counts, write rates, lock contention, backup/restore point objectives, and financial reconciliation SLOs are not established by source files alone.

## Source anchors

- `internal/finance/`
- `docs/finance/financial-invariants.md`
- `docs/finance/journal-entry-catalogue.md`
- `docs/adr/README.md`
- `migrations/191_harden_money_period_lock_and_journal_balance.sql`
- `migrations/194_revoke_financial_correction_runtime_mutations.sql`

## Confirmation rule

Observed repository facts were verified against live `div_dev` source and accepted on 2026-12-29 (Commit 4). `[ROLE GUIDANCE]` and `[UNKNOWN]` operational items remain distinct and open. Acceptance of repository facts does not constitute architectural approval or release readiness; resolve any future disagreement by inspecting current source and recording an explicit update.
