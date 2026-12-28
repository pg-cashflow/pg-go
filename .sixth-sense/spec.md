# Specification: Remaining Quarantine Bypasses (`handlers_pay_webhooks.go:457` & `cashfree_poll.go:274-279`)

## Problem Statement

Three remaining Cashfree capture-quarantine paths bypass `OrderSettlementService`'s shared `runQuarantineTx` (`pg_advisory_xact_lock('cf_unmatched:' || cfPaymentID)`, global `payments.cf_payment_id` lookup, `escalatePrior` over prior `held UNKNOWN/currency_missing` receipts, authoritative `property_id` resolution, and property-scoped `pgapp_app` downgrade):

1. **`internal/api/handlers_pay_webhooks.go:455-465` (empty/non-INR `PAYMENT_SUCCESS_WEBHOOK`):**
   Rejects empty or non-INR `succ.PaymentCurrency` before `lookupWebhookIntentByOrderID`, marking `webhook_events` `'rejected'` (ignoring update errors) with zero `unmatched_gateway_receipts` row and zero `escalatePrior` escalation.
2. **`internal/jobs/cashfree_poll.go:278-279` (`NonINRCurrencyError`):**
   Calls `j.recordUnmatchedWithCurrency` directly (swallowing write errors) and wrongly records `failure_reason = "amount_mismatch"` instead of `"currency_mismatch"` / `"currency_missing"`.
3. **`internal/jobs/cashfree_poll.go:274-277` (`AmbiguousMultiCaptureError`):**
   Loops over `multiErr.Captures` calling `j.recordUnmatchedWithCurrency` directly (swallowing write errors) and bypassing `runQuarantineTx`.

## Approved Design (Locked via `/grill-me`, Option 1 × 3)

1. **`internal/api/handlers_pay_webhooks.go:455-465`:**
   - Remove the early reject of empty/non-INR `succ.PaymentCurrency`.
   - Let empty/non-INR `SUCCESS` webhooks flow through `lookupWebhookIntentByOrderID` → `SettleGatewayOrder` → `quarantineNonINR` → `runQuarantineTx`.
   - On lookup, transaction, or persistence error: return HTTP `500` so Cashfree retries.
   - On durable quarantine: skip `RecordProcessedEvent`, return HTTP `200`, and atomically update `webhook_events` (`'unmatched'`, `'currency_missing'` / `'currency_mismatch'`).
   - Update `handlers_pay_test.go:331` to assert the quarantine contract (including HTTP `500` retry on persistence failure).

2. **`internal/jobs/cashfree_poll.go:278-279` (`NonINRCurrencyError`):**
   - Remove the direct `j.recordUnmatchedWithCurrency(..., "amount_mismatch", ...)` call.
   - Delegate to `j.OrderSettler.SettleGatewayOrder(settleCtx, intent.ProviderOrderID, currErr.CFPaymentID, "", currErr.AmountPaise, currErr.Currency, &intentCopy, nil)`.
   - Empty/missing currency → `UNKNOWN` / `currency_missing`; explicit non-INR → `currency_mismatch`; never `amount_mismatch`.
   - On error, log the error and `continue` without calling `j.Intents.Touch` so the next poll retries.

3. **`internal/payment/order_settlement.go` + `internal/jobs/cashfree_poll.go:274-277` (`AmbiguousMultiCaptureError`):**
   - Add a narrowly scoped `QuarantineUnmatchedCapture(ctx, orderID, cfPaymentID, amountPaise, paymentCurrency, intent, rawPayload)` method on `OrderSettlementService` reusing `runQuarantineTx` with `reason = "duplicate_payment"` and `suppressIfExactSettled = false` (plus `s.pool == nil` fallback matching `quarantineNonINR`).
   - Never route `AmbiguousMultiCaptureError` through `SettleGatewayOrder` (which could settle a matching INR capture).
   - Normalize currency: blank → `"UNKNOWN"`, otherwise uppercased trimmed value.
   - Reject blank `cfPaymentID` with an error (fail closed).
   - In `cashfree_poll.go`, call `QuarantineUnmatchedCapture` for every capture; log and track `allPersisted := true`. Only call `j.Intents.Touch(ctx, intent.ID)` if all captures were durably quarantined (if any fails or `OrderSettler` does not implement the interface, log error and skip `Touch` so the next poll retries).
   - Test both cases: exact settled payment already exists, and no exact settled payment exists — both must quarantine as `duplicate_payment` rather than settle.

## Premortem

| Failure Mode | Likelihood | Impact | Mitigation |
|---|---|---|---|
| Routing `AmbiguousMultiCaptureError` through `SettleGatewayOrder` settles an INR capture | High | Critical | Dedicated `QuarantineUnmatchedCapture` calls `runQuarantineTx` directly with `reason="duplicate_payment"`, `suppressIfExactSettled=false`. Never enters settlement branch. |
| Empty currency `NonINRCurrencyError` classified as `amount_mismatch` or `currency_mismatch` | Med | High | `SettleGatewayOrder` already maps blank currency to `UNKNOWN`/`currency_missing` and non-INR to `currency_mismatch`. Verify both live on PG18.7. |
| One capture in `AmbiguousMultiCaptureError` fails to persist and intent gets touched anyway | Med | High | Track `allPersisted`; only call `j.Intents.Touch` after every capture returns `nil` error. |
| Non-INR webhook still drops silently or fails to escalate prior `held UNKNOWN/currency_missing` receipt | High | Critical | Flow through `SettleGatewayOrder` → `quarantineNonINR` → `runQuarantineTx` under `cf_unmatched` lock. Verify live on PG18.7. |
| Unparseable/blank `cf_payment_id` in `QuarantineUnmatchedCapture` inserts corrupt row | Low | Med | Validate `strings.TrimSpace(cfPaymentID) != ""` before calling `runQuarantineTx`. |

## Out of Scope
- Referral credit clamping, 2 pre-existing API mock-wiring failures, Windows `-race` limitation
- Uncommitted Migration 189 commit-boundary cleanup (awaiting user commit authorization)
- Unrelated polling or webhook handlers
