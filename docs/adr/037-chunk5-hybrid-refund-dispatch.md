# ADR-037: Chunk 5 Hybrid Refund Dispatch Architecture

**Status:** Accepted  
**Date:** 2026-12-20  
**Deciders:** Divakar  
**Scope:** Chunk 5 — Refunds and Payouts (`internal/api/handlers_pay_refunds.go`, `internal/finance/payment_command_worker.go`, `internal/finance/refund_dispatcher.go`)

## Context

Refunding a tenant payment requires coordinating two systems without distributed two-phase commit:
1. PostgreSQL (refund request state, authorization, audit log, double-entry accounting)
2. Cashfree Refund API (external HTTP call with network latency, timeouts, and ambiguous failure modes)

Calling an external payment gateway while holding a database transaction open risks connection-pool exhaustion, lock contention, and orphaned external refunds on rollback. Relying purely on unqueued background polling delays user feedback and complicates idempotency.

## Options Considered

| Option | Design | Pros | Cons |
|---|---|---|---|
| **A. Synchronous** | Call Cashfree inside the HTTP request handler | Immediate gateway response | Blocks HTTP worker & DB pool; ambiguous timeouts leave DB/provider out of sync; hard to retry safely |
| **B. Jobs-only (polling)** | Write refund row; periodic cron scans table for pending refunds | No external calls in DB tx | Higher latency until next cron tick; weaker claim/lease isolation; polling load grows with table size |
| **C. Hybrid transactional outbox (Chosen)** | Atomically write refund record + command outbox row in one DB transaction; background worker claims leased row, calls Cashfree **outside** the DB transaction with a deterministic idempotency key, then records outcome | Atomic local intent; zero network I/O inside DB tx; deterministic idempotency; safe retry and quarantine of ambiguous outcomes; scales cleanly with worker separation | Slightly more state-machine code; requires worker health monitoring and reconciliation |

## Decision

Adopt **Option C — Hybrid transactional outbox** (already implemented in the repository):

1. **Atomic enqueue:** The HTTP handler (`internal/api/handlers_pay_refunds.go:352-370`) writes the refund request and its dispatch command outbox row inside a single PostgreSQL transaction.
2. **Out-of-transaction dispatch:** `internal/finance/payment_command_worker.go:178-195` performs all external Cashfree network calls **outside** any database transaction.
3. **Deterministic idempotency:** `internal/finance/refund_dispatcher.go:121-161` sends a deterministic idempotency key per refund command so retries cannot double-refund.
4. **Ambiguous outcome handling:** Timeouts and unknown provider responses (`internal/finance/refund_dispatcher.go:220-248`) transition into recoverable/reconciliation states rather than silently marking failed or re-issuing blind refunds.
5. **Failure isolation:** Refund dispatch does not share connection pools or request threads with tenant/owner read APIs.

## Scaling Fit (0–100 → Exponential Growth)

- **Year 1 (0–100 users):** Runs cleanly on PostgreSQL with the existing worker binary/loop — zero Redis, Kafka, or SQS cost.
- **Growth:** Move `payment_command_worker` onto a dedicated worker host without changing the outbox schema or HTTP contract.

## Consequences

- **Positive:** Eliminates DB-tx-held network calls, guarantees idempotent dispatch, preserves double-entry ledger integrity on crash/restart.
- **Required operational closure:** Configure live Cashfree payout/refund credentials, verify worker health alerting, and complete sandbox/live provider reconciliation evidence per `docs/M7-go-live-checklist.md`.
