# Payments — Cto Discovery

**Evidence status:** Accepted repository baseline (2026-12-29, verified on `div_dev` at `07cd5d6`). Repository facts accepted; `[ROLE GUIDANCE]` and `[UNKNOWN]` operational items remain distinct and open. Acceptance of repository facts does not constitute architectural approval or release readiness.

## Domain summary

Payment flows span the payment domain, Cashfree adapters/webhooks/settlement/payout/refund clients, PostgreSQL persistence, finance ledger integration, and reconciliation workers.

## Observed evidence

- The `internal/payment/` package contains intent lifecycle, matching, Cashfree adapter, concurrency, and settlement tests. The `internal/cashfree/` package contains API client, webhook, settlement, refund classification/validation, payout client/transfer, and bank/KYC integration files.
- `cmd/cashfree-poll` is a separate missed-webhook settlement/reconciliation command; the README describes it as a fallback poller.
- Migrations 179, 180, and 192 are named for webhook idempotency claims, reconciliation exceptions, and RLS on webhook idempotency claims.
- Canonical ADRs 006, 008, 009, 031, 034, and 037 are relevant to Cashfree ingress, clearing reconciliation, payout approvals, webhook secret policy, payout webhook parity, and hybrid refund dispatch.

## Role-specific interpretation

[ROLE GUIDANCE] Portfolio lens: identify why this domain matters to the rent/property operations product, what existing investments already cover, the cost of failure, and which questions need business-owner confirmation. Do not turn observed code into a new strategy decision.

- [ROLE GUIDANCE] Do not assume the poller is installed or scheduled in a live environment without host/runtime evidence.
- [ROLE GUIDANCE] Inspect constraints, grants, and policies before changing webhook idempotency or reconciliation tables.
- [ROLE GUIDANCE] Treat Cashfree network calls and webhook processing as external trust boundaries. Preserve idempotency, signature verification, durable state transitions, and fail-closed handling when changing these paths.
- [ROLE GUIDANCE] Do not claim exactly-once provider behavior; verify the idempotency and reconciliation contract at each persistence boundary.

## Unknowns and verification required

- [UNKNOWN] Live Cashfree account settings, webhook delivery health, provider rate limits, actual settlement lag, payout balance, and currently configured polling schedules are not confirmed by the repository archive.

## Source anchors

- `internal/payment/`
- `internal/cashfree/`
- `cmd/cashfree-poll/`
- `migrations/179_webhook_idempotency_claims.sql`
- `migrations/180_payment_reconciliation_exceptions.sql`
- `migrations/192_webhook_idempotency_claims_rls.sql`
- `docs/adr/README.md`

## Confirmation rule

Observed repository facts were verified against live `div_dev` source and accepted on 2026-12-29 (Commit 4). `[ROLE GUIDANCE]` and `[UNKNOWN]` operational items remain distinct and open. Acceptance of repository facts does not constitute architectural approval or release readiness; resolve any future disagreement by inspecting current source and recording an explicit update.
