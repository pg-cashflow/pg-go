# Payments — Cto Discovery

**Evidence status:** `[DISCOVERED]` — reverse-engineered from the supplied repository snapshot; not yet user-confirmed.

## Domain summary

Payment flows span the payment domain, Cashfree adapters/webhooks/settlement/payout/refund clients, PostgreSQL persistence, finance ledger integration, and reconciliation workers.

## Observed evidence

- [DISCOVERED] The `internal/payment/` package contains intent lifecycle, matching, Cashfree adapter, concurrency, and settlement tests. The `internal/cashfree/` package contains API client, webhook, settlement, refund classification/validation, payout client/transfer, and bank/KYC integration files.
- [DISCOVERED] `cmd/cashfree-poll` is a separate missed-webhook settlement/reconciliation command; the README describes it as a fallback poller. Do not assume it is actually installed or scheduled in a live environment.
- [DISCOVERED] Migrations 179, 180, and 192 are named for webhook idempotency claims, reconciliation exceptions, and RLS on webhook idempotency claims. Inspect constraints, grants, and policies before changing these tables.
- [DISCOVERED] Canonical ADRs 006, 008, 009, 031, 034, and 037 are relevant to Cashfree ingress, clearing reconciliation, payout approvals, webhook secret policy, payout webhook parity, and hybrid refund dispatch.
- [DISCOVERED] Cashfree network calls and webhook processing are external trust boundaries. Preserve idempotency, signature verification, durable state transitions, and fail-closed handling when changing these paths.

## Role-specific interpretation

[DISCOVERED] Portfolio lens: identify why this domain matters to the rent/property operations product, what existing investments already cover, the cost of failure, and which questions need business-owner confirmation. Do not turn observed code into a new strategy decision.

## Unknowns and verification required

- [DISCOVERED] Live Cashfree account settings, webhook delivery health, provider rate limits, actual settlement lag, payout balance, and currently configured polling schedules are not confirmed by the repository archive.
- [DISCOVERED] Do not claim exactly-once provider behavior; verify the idempotency and reconciliation contract at each persistence boundary.

## Source anchors

- `internal/payment/`
- `internal/cashfree/`
- `cmd/cashfree-poll/`
- `migrations/179_webhook_idempotency_claims.sql`
- `migrations/180_payment_reconciliation_exceptions.sql`
- `migrations/192_webhook_idempotency_claims_rls.sql`
- `docs/adr/README.md`

## Confirmation rule

The user must confirm or correct these observations before `[DISCOVERED]` is removed. Any disagreement is resolved by inspecting current source and recording the correction; do not silently overwrite the historical discovery note.
