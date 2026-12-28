# Specification: P-5 Follow-Up — Shared `cf_unmatched` Lock, Global Settled-Payment Check & `pgapp_app` RLS Scoping for `quarantineNonINR` and `amount_mismatch`

## Problem Statement

After P-5 closed, the independent second opinion identified a pre-existing Important gap in both `quarantineNonINR` and the `amount_mismatch` branch of `OrderSettlementService.SettleGatewayOrder` (`internal/payment/order_settlement.go`):

1. **Missing shared advisory lock:** Neither branch acquires `pg_advisory_xact_lock(hashtextextended("cf_unmatched:"+cfPaymentID, 0))`, so concurrent missing-currency, non-INR, `amount_mismatch`, and INR settlement deliveries can race.
2. **Missing global `payments.cf_payment_id` check:** An out-of-order late `currency_missing` (`UNKNOWN`) delivery arriving *after* a matching INR payment has already settled inserts an orphaned `held` `UNKNOWN` receipt (`payment_id = NULL`).
3. **Missing property scoping before `WithinTx`:** Zero production callers (`handlers_pay_checkout.go`, `cashfree_poll.go`, `payment_intent_quarantine.go`) attach `WithPropertyID` to `ctx`, and `SettleGatewayOrder` only set `requestscope.WithPropertyID(ctx, intent.PropertyID)` *after* `quarantineNonINR` and `amount_mismatch`. Under `unmatched_gateway_receipts` FORCE RLS (`pgapp_app`), inserts from worker/checkout/quarantine callers fail with `42501`.
4. **Silent `TxRole` fallback:** `runSingleTx` treated any `TxRole` other than `postgres.DBRoleWorker` as `postgres.DBRoleMaint` instead of rejecting invalid explicit values.

## Approved Design (Locked via `/grill-me`, Option 1 × 3)

### 1. Explicit `TxRole` Validation (No Silent Fallback)
- `NewOrderSettlementService`: `""` defaults to `postgres.DBRoleMaint` (backward compatibility); any explicit non-empty value is stored verbatim.
- `runSingleTx`:
  - `postgres.DBRoleWorker` → `postgres.WithinWorkerTx(ctx, s.pool, "order_settlement.settle", fn)`
  - `postgres.DBRoleMaint` → `postgres.WithinMaintTx(ctx, s.pool, "order_settlement.settle", fn)`
  - any other value → explicit error (fail closed, zero SQL executed).

### 2. Shared Transaction Helper: `runQuarantineTx`
Both `quarantineNonINR` and `amount_mismatch` (when `s.pool != nil`) execute through one shared helper `runQuarantineTx(ctx, orderID, cfPaymentID, intent, amountPaise, storeCurr, reason, rawPayload, suppressIfExactSettled)` with this exact single-transaction sequence:

1. Start ONE transaction via `runSingleTx` (`DBRoleWorker` or `DBRoleMaint`).
2. Acquire `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))` on `"cf_unmatched:"+cfPaymentID`. (Lock stays held across role downgrade until `COMMIT`/`ROLLBACK`.)
3. Global lookup on `payments` + `payment_intents` + `EXISTS(payment_allocations)` for exact `cf_payment_id` (while still privileged, before role downgrade):
   ```sql
   SELECT p.id,
          p.amount,
          COALESCE(p.property_id, '00000000-0000-0000-0000-000000000000'::uuid),
          p.provider,
          p.is_unapplied,
          COALESCE(pi.provider_order_id, ''),
          COALESCE(pi.status, ''),
          EXISTS (SELECT 1 FROM payment_allocations pa WHERE pa.payment_id = p.id) AS has_allocations
   FROM payments p
   LEFT JOIN payment_intents pi ON pi.cf_payment_id = p.cf_payment_id
   WHERE p.cf_payment_id = $1
   ORDER BY (CASE WHEN pi.provider_order_id = $2 THEN 0 ELSE 1 END), pi.created_at DESC NULLS LAST
   LIMIT 1
   ```
4. Resolve & validate authoritative `resolvedPropID` (while still privileged, before role downgrade):
   - If `intent.PropertyID != uuid.Nil`: use `intent.PropertyID`.
   - If `intent.PropertyID == uuid.Nil`: resolve from `payment_intents` matching `id = intent.ID` (or `provider_order_id = orderID` when `intent.ID == uuid.Nil`) AND `provider = 'cashfree'` AND `provider_order_id = orderID`. Require non-nil, valid `property_id`; otherwise fail closed (return error, zero receipt inserted).
5. Evaluate `isExactSettledPaymentMatch(existing, orderID, resolvedPropID, amountPaise)`:
   - `existing.provider == "cashfree"`
   - `existing.amount > 0 && existing.amount == amountPaise`
   - `resolvedPropID != uuid.Nil && existing.propertyID == resolvedPropID`
   - `strings.TrimSpace(orderID) != "" && existing.providerOrderID == orderID`
   - Genuinely settled: `existing.intentStatus == string(domain.IntentPaid) && (existing.hasAllocations || existing.isUnapplied)`
6. Decision under lock:
   - **If `suppressIfExactSettled && exactMatch`** (i.e. late `currency_missing`/`UNKNOWN`, or exact settled duplicate in `amount_mismatch`):
     - Do NOT insert an unmatched receipt, payment, allocation, or outbox event.
     - If `hasEvtID`, update `webhook_events` to `'processed'` (`error_message = NULL`).
     - Return `OutcomeAlreadyProcessed, nil`.
   - **Otherwise** (no existing payment, conflicting non-INR currency such as `USD`, mismatched amount, mismatched property, mismatched order, or existing payment not demonstrably settled):
     - Check for any existing `held` `UNKNOWN`/`currency_missing` receipt for `(cashfree, cf_payment_id)` while still privileged:
       - If cross-property (`prior.property_id IS NULL` or `!= resolvedPropID`), escalate `failure_reason` to `'duplicate_payment'` with a non-leaking generic note (no incoming property/order/amount details) so a later `INR` delivery for the original property cannot auto-settle over the conflict, mark `webhook_events` `'unmatched'`, and return `OutcomeQuarantined, nil`.
     - Switch to `pgapp_app` within the **same** transaction: `set_config('role', 'pgapp_app', true)`, clear `app.current_user_id`/`app.current_tenant_id`/`app.current_role`, set `app.current_property_id = resolvedPropID.String()`.
     - Verify `SELECT current_user` == `"pgapp_app"` AND `SELECT current_setting('app.current_property_id', true)` == `resolvedPropID.String()`.
     - If same-property conflict over an existing `held` `UNKNOWN`/`currency_missing` receipt (`storeCurr != 'UNKNOWN'`, `reason != 'currency_missing'`, `amountPaise != priorAmt`, or `orderID != priorOrder`), escalate `currency` / `failure_reason` (`'amount_mismatch'` or `'duplicate_payment'` when `reason == 'currency_missing'`) and append `resolution_notes` so a later `INR` delivery cannot auto-settle over the conflict.
     - Otherwise insert unmatched receipt via `RecordUnmatchedReceiptWithCurrency` (keeping original `storeCurr` and `reason`).
     - If `hasEvtID`, update `webhook_events` to `'unmatched'` with `&reason`.
     - Return `OutcomeQuarantined, nil`.

### 3. Branch Policies
- **`quarantineNonINR`:** `suppressIfExactSettled = (storeCurr == "UNKNOWN" && reason == "currency_missing")`. Conflicting non-INR currencies (e.g. `"USD"`) always have `suppressIfExactSettled = false` and remain quarantined.
- **`amount_mismatch`:**
  - Live DB path (`s.pool != nil`): `suppressIfExactSettled = true` with `storeCurr = "INR"`, `reason = "amount_mismatch"`. Exact settled duplicate returns `OutcomeAlreadyProcessed`; any mismatch/unsettled/absent payment records the `amount_mismatch` receipt and returns `OutcomeQuarantined, nil`.
  - No-pool fallback (`s.pool == nil`): unchanged (`return "", fmt.Errorf("settle amount mismatch: ...")`) to preserve existing unit-test contracts.

## User Stories
1. Late `currency_missing` (`UNKNOWN`) after matching settled INR payment returns `OutcomeAlreadyProcessed`, marks `webhook_events` `'processed'`, and inserts zero unmatched receipts/payments/allocations/mirrors.
2. Conflicting non-INR (`USD`) or property/amount/order-mismatched delivery after settled INR payment still records an auditable unmatched receipt and returns `OutcomeQuarantined` without mutating the settled payment.
3. `amount_mismatch` from `cashfree-poll` (`DBRoleWorker`) or checkout/quarantine (no `WithPropertyID` in `ctx`) runs under the shared lock, resolves missing `intent.PropertyID` authoritatively (or fails closed), switches to `pgapp_app`, records the receipt, and returns `OutcomeQuarantined` (or `OutcomeAlreadyProcessed` on exact settled duplicate).
4. Concurrent `UNKNOWN`, `INR`, and `amount_mismatch` deliveries serialize cleanly on `cf_unmatched:<cfPaymentID>` with zero duplicate payments or orphaned `held UNKNOWN` receipts.
5. Invalid explicit `TxRole` fails closed without silent fallback to `DBRoleMaint`.

## Premortem
| Failure Mode | Likelihood | Impact | Mitigation |
|---|---|---|---|
| `amount_mismatch` or `quarantineNonINR` suppresses a genuine USD/amount/property anomaly because `cf_payment_id` exists | High | Critical | Only suppress when `isExactSettledPaymentMatch` passes AND (`currency_missing`/`UNKNOWN` or exact `amount_mismatch` duplicate). Non-INR currencies always set `suppressIfExactSettled = false`. |
| Role downgrade to `pgapp_app` drops `cf_unmatched` advisory lock or fails `42501` | Low | Critical | PostgreSQL advisory xact locks persist across `SET LOCAL ROLE` until commit/rollback; verify `current_user == 'pgapp_app'` and `app.current_property_id == resolvedPropID` right before insert. |
| Missing `intent.PropertyID` causes `42501` or cross-property receipt write | Med | Critical | Authoritatively resolve `property_id` from `payment_intents` (matching `provider = 'cashfree'` and `provider_order_id = orderID`) while still privileged; fail closed if nil/mismatched. |
| Concurrent `UNKNOWN` vs `INR` leaves orphaned `held UNKNOWN` receipt | High | Important | Both branches acquire `pg_advisory_xact_lock(hashtextextended("cf_unmatched:"+cfPaymentID, 0))` in one tx before inspecting `payments` / `unmatched_gateway_receipts`. |
| Existing `order_settlement_test.go` / `c4_set_01_test.go` break on `amount_mismatch` | Med | Med | Keep `s.pool == nil` fallback returning `"settle amount mismatch: ..."` unchanged. |

## Out of Scope
- `P-6` refund validation error unwrapping / terminal retry
- `cashfree_poll.go:279` non-INR polling reason
- Pre-existing `internal/api` mock-wiring failures
- `SettleRefund` activation
