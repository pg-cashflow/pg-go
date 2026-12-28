# Specification: P-2 — `unmatched_gateway_receipts.failure_reason` CHECK Constraint & Refund Webhook Persistence Reliability

## Problem Statement

1. **CHECK constraint mismatch (`SQLSTATE 23514`):**
   `unmatched_gateway_receipts.failure_reason` (`migrations/020_gateway_unmatched_and_refunds.sql:38`) only allows 6 values:
   `amount_mismatch`, `unknown_order`, `due_already_settled`, `session_superseded`, `duplicate_payment`, `payment_not_found`.
   Five production callers emit distinct failure reasons that are rejected with `SQLSTATE 23514`:
   - `currency_mismatch` (`internal/payment/order_settlement.go:285`)
   - `currency_missing` (`internal/payment/order_settlement.go:288`)
   - `missing_required_identity_fields` (`internal/api/handlers_pay_webhooks.go:651`)
   - `refund_payment_mismatch` (`internal/api/handlers_pay_webhooks.go:702`)
   - `refund_amount_mismatch` (`internal/api/handlers_pay_webhooks.go:716`)

2. **Silent webhook loss with HTTP 200:**
   In `internal/api/handlers_pay_webhooks.go` at lines 651, 702, and 716, when `RecordUnmatchedReceipt` returns an error, the handler logs the error, still marks `webhook_events.processing_status = 'unmatched'`, and returns **HTTP 200 OK** (unlike line 737 `payment_not_found`, which returns HTTP 500). Cashfree treats HTTP 200 as acknowledged and never retries, permanently losing the quarantined refund webhook evidence.

## Solution

1. **Forward-only migration (`migrations/186_expand_unmatched_receipt_failure_reasons.sql`):**
   - Leave historical migration `020` untouched.
   - Use `SET LOCAL lock_timeout = '5s';`.
   - Drop the existing `failure_reason` CHECK constraint (`unmatched_gateway_receipts_failure_reason_check`) and add the expanded constraint allowing all 11 values (the 6 existing values + the 5 missing values), preserving rejection of any unknown value (`23514`).
2. **Fail-closed webhook error handling (`internal/api/handlers_pay_webhooks.go:651, 702, 716`):**
   - When `RecordUnmatchedReceipt` fails on `missing_required_identity_fields`, `refund_payment_mismatch`, or `refund_amount_mismatch`, log the DB error with safe refund/order identifiers, do NOT mark `webhook_events` as `"unmatched"`, and return `HTTP 500` (`{"error": "record unmatched receipt failed"}`) so Cashfree retries.
   - Preserve `HTTP 200` when quarantine persistence succeeds (including idempotent duplicate deliveries).

## User Stories

1. **As a PostgreSQL persistence layer**, I want `unmatched_gateway_receipts.failure_reason` to accept all 6 existing values and all 5 newly authorized values (`currency_mismatch`, `currency_missing`, `missing_required_identity_fields`, `refund_payment_mismatch`, `refund_amount_mismatch`) while continuing to reject unknown values with `SQLSTATE 23514`.
   - Verification: `go test -count=1 -v ./internal/postgres -run TestP2_` (static + live PG18.7)

2. **As a Cashfree refund webhook handler**, I want `missing_required_identity_fields`, `refund_payment_mismatch`, and `refund_amount_mismatch` to return `HTTP 500` (without marking `webhook_events` as `"unmatched"`) if `RecordUnmatchedReceipt` fails, and return `HTTP 200` (marking `"unmatched"`) once persistence succeeds (including duplicate retry recovery after a transient DB failure).
   - Verification: `go test -count=1 -v ./internal/api -run TestP2_`

## Implementation

- `migrations/186_expand_unmatched_receipt_failure_reasons.sql`: forward-only migration expanding `unmatched_gateway_receipts_failure_reason_check`.
- `internal/api/handlers_pay_webhooks.go`: return HTTP 500 on `RecordUnmatchedReceipt` error at lines 651, 702, and 716.
- `internal/postgres/p2_failure_reason_check_test.go`: static invariant test for migration 186.
- `internal/postgres/p2_failure_reason_check_live_test.go`: live PG18.7 verification on Neon `pg_test` testing all 6 existing reasons, all 5 new reasons, unknown reason (`23514`), and migration repeatability.
- `internal/api/p2_webhook_unmatched_test.go`: unit tests for all 3 refund webhook branches (DB failure → HTTP 500 + webhook event NOT marked `"unmatched"`, transient recovery + duplicate retry → HTTP 200 + webhook event marked `"unmatched"`).

## Out-of-Scope
- Modifying historical migration `020`.
- `cashfree_poll.go:279` (`amount_mismatch` for `poll_non_inr_currency` — tracked separately).
- Blank `CFPaymentID` collision at `handlers_pay_webhooks.go:651` (tracked separately).
- `P-4`, `P-5`, and all previously closed findings.
- Production deployment (remains **HOLD**).

## Risks (Premortem)

| Cause | Probability | Impact | Mitigation |
|---|---|---|---|
| Existing `failure_reason` CHECK constraint has a non-default name on some DB instance | Low | Medium | Query `pg_constraint` dynamically in a `DO $$` block to drop any CHECK constraint on `unmatched_gateway_receipts` referencing `failure_reason`, then add named `unmatched_gateway_receipts_failure_reason_check` idempotently. |
| Marking `webhook_events` as `"unmatched"` before returning 500 would cause duplicate webhook delivery to be skipped on retry | Medium | High | Return `HTTP 500` immediately inside the `if err != nil` branch BEFORE calling `UpdateWebhookEventStatus(..., "unmatched", nil)`. Verify in unit tests. |
| Breaking existing webhook handler tests that expect HTTP 200 on quarantine success | Low | Medium | Preserve HTTP 200 when `RecordUnmatchedReceipt` returns `nil`; run existing webhook tests in `internal/api` alongside new `TestP2_` tests. |
