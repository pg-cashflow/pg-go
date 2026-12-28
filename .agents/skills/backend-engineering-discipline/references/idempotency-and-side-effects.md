# Idempotency and Side Effects

Networks retry. Clients double-click. Queues and webhooks redeliver. Operators replay scripts. Code that only works when executed once does not work.

## The Discipline

For every state-changing operation, answer in one sentence:
> "What happens if this runs twice with the same input?"

The answer must be: **"the same observable outcome as if it ran once."**

## Idempotency Keys

Mandatory on client-driven mutations that move money (charges, refunds, payouts, settlements), send notifications (email, SMS, push, webhook), create user-visible financial/order records, or trigger downstream workflows:
- Client sends `Idempotency-Key` (UUID/token).
- Server stores `(idempotency_key, request_hash, response, status, expires_at)` in a shared persistent store (Postgres — never per-instance memory).
- On replay with the same key:
  - **Same request hash:** return the stored response.
  - **Different request hash:** return `409` / conflict code; do not re-execute.
- Commit the idempotency key and business-state write **in the same DB transaction**.

## Workers, Jobs, and Webhook Consumers

Assume **at-least-once** delivery:
- Derive a stable idempotency key from the message (e.g., provider event ID / Cashfree payment ID / payload hash).
- Deduplicate atomically in Postgres (`INSERT ... ON CONFLICT DO NOTHING`, unique constraint, or `UPDATE ... WHERE status = 'pending'`).
- Never use blind increments (`SET count = count + 1`) on redeliverable paths; use unique event rows or transactional outbox.

## The Outbox Pattern

Whenever a single operation must write to PostgreSQL **and** publish an event or call an external service:
1. In the **same DB transaction**, write the business row and an outbox row.
2. A separate publisher dispatches the outbox row using the outbox ID as the destination idempotency key and marks it sent.

## Outgoing Calls

- Assume network drops can hide a successful remote write.
- Pass idempotency keys whenever the third party supports them (Cashfree, payment/notification providers).
- **5xx / network timeout:** unknown state — safe to retry with exponential backoff + jitter, capped attempts, same idempotency key.
- **4xx:** do not retry (except documented transient codes like `429` / `408`).

## Side-Effect Discipline

**Never inside a DB transaction:**
- Send email, SMS, or push notifications
- Call third-party HTTP APIs
- Publish to external brokers

If the transaction rolls back, external side effects cannot be undone; if the external call stalls, DB row locks stay held.

## Quick Decision Guide

| Operation | Reflex |
|---|---|
| `POST` that moves money | Mandatory idempotency key, atomic with business write |
| Outgoing email / SMS / push | Background job / outbox, idempotent dispatch |
| Webhook receive (Cashfree, etc.) | Constant-time signature verify + idempotent dedup by provider event ID |
| Queue / job consumer | Dedup by event ID; plan for redelivery |
| Cross-store write (DB + third party) | Transactional outbox |
| 5xx from third party | Retry with backoff + jitter, same idempotency key |
| 4xx from third party | Do not retry; log and surface |
