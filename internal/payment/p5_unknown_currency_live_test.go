package payment

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestP5_EvaluatePriorHeldReceipt(t *testing.T) {
	propID := uuid.New()
	otherPropID := uuid.New()

	base := priorHeldReceipt{
		id:            uuid.New(),
		orderID:       "ord_p5_1",
		propertyID:    &propID,
		amountPaise:   100000,
		currency:      "UNKNOWN",
		failureReason: "currency_missing",
	}

	if reason, ok := evaluatePriorHeldReceipt(base, "ord_p5_1", propID, 100000); !ok || reason != "" {
		t.Fatalf("exact match rejected: ok=%v reason=%q", ok, reason)
	}

	cases := []struct {
		name       string
		mutate     func(*priorHeldReceipt)
		orderID    string
		propID     uuid.UUID
		amount     int64
		wantReason string
	}{
		{"order_mismatch", func(_ *priorHeldReceipt) {}, "ord_other", propID, 100000, "prior_receipt_order_mismatch"},
		{"amount_mismatch", func(_ *priorHeldReceipt) {}, "ord_p5_1", propID, 99999, "prior_receipt_amount_mismatch"},
		{"property_mismatch", func(_ *priorHeldReceipt) {}, "ord_p5_1", otherPropID, 100000, "prior_receipt_property_mismatch"},
		{"nil_property", func(r *priorHeldReceipt) { r.propertyID = nil }, "ord_p5_1", propID, 100000, "prior_receipt_property_mismatch"},
		{"zero_expected_property", func(_ *priorHeldReceipt) {}, "ord_p5_1", uuid.Nil, 100000, "prior_receipt_property_mismatch"},
		{"non_unknown_currency_usd", func(r *priorHeldReceipt) { r.currency = "USD" }, "ord_p5_1", propID, 100000, "prior_receipt_currency_mismatch"},
		{"non_unknown_currency_inr", func(r *priorHeldReceipt) { r.currency = "INR" }, "ord_p5_1", propID, 100000, "prior_receipt_currency_mismatch"},
		{"wrong_failure_reason", func(r *priorHeldReceipt) { r.failureReason = "amount_mismatch" }, "ord_p5_1", propID, 100000, "prior_receipt_reason_not_currency_missing"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := base
			tc.mutate(&r)
			reason, ok := evaluatePriorHeldReceipt(r, tc.orderID, tc.propID, tc.amount)
			if ok {
				t.Fatalf("case %s unexpectedly matched", tc.name)
			}
			if reason != tc.wantReason {
				t.Fatalf("case %s reason=%q, want %q", tc.name, reason, tc.wantReason)
			}
		})
	}
}

func TestP5_LivePG_UnknownCurrencyRecovery(t *testing.T) {
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect (%v)", err))
	}
	defer pool.Close()

	var dbName, pgVersion string
	if err := pool.QueryRow(ctx, `SELECT current_database(), version()`).Scan(&dbName, &pgVersion); err != nil {
		t.Fatalf("metadata: %v", err)
	}
	t.Logf("Target verified: db=%s version=%s", dbName, pgVersion)
	if dbName != "pg_test" {
		t.Fatalf("unexpected database %q; expected pg_test", dbName)
	}
	if err := postgres.Migrate(ctx, pool, "../../migrations"); err != nil {
		t.Fatalf("apply migrations (incl. 187): %v", err)
	}
	if err := postgres.Migrate(ctx, pool, "../../migrations"); err != nil {
		t.Fatalf("repeat Migrate (idempotency): %v", err)
	}

	propA := uuid.New()
	propB := uuid.New()
	suffix := propA.String()[:6]
	for _, p := range []struct {
		id    uuid.UUID
		name  string
		code  string
		email string
	}{
		{propA, "P5 PG A", "P5A" + suffix[:5], "p5a-" + suffix + "@test.com"},
		{propB, "P5 PG B", "P5B" + suffix[:5], "p5b-" + suffix + "@test.com"},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
			VALUES ($1, $2, '5 Test Rd', '+919999900005', 'p5@upi', 'P5 Owner', $3, $4)`,
			p.id, p.name, p.email, p.code,
		); err != nil {
			t.Fatalf("insert property %s: %v", p.name, err)
		}
	}
	var webhookIDs []uuid.UUID
	var processedRefs []string
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanCancel()
		for _, wid := range webhookIDs {
			_, _ = pool.Exec(cleanCtx, `DELETE FROM webhook_events WHERE id = $1`, wid)
		}
		for _, ref := range processedRefs {
			_, _ = pool.Exec(cleanCtx, `DELETE FROM processed_webhook_events WHERE provider = 'cashfree' AND provider_reference_id = $1`, ref)
		}
		for _, pid := range []uuid.UUID{propA, propB} {
			_, _ = pool.Exec(cleanCtx, `DELETE FROM ledger_outbox_events WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_allocations WHERE due_id IN (SELECT id FROM dues WHERE property_id = $1)`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_intent_dues WHERE payment_intent_id IN (SELECT id FROM payment_intents WHERE property_id = $1)`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM unmatched_gateway_receipts WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM payments WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_intents WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM dues WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, pid)
		}
	}()

	makeTenant := func(t *testing.T, pid uuid.UUID, label string) uuid.UUID {
		t.Helper()
		tid := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status, credit_balance_paise)
			VALUES ($1, $2, $3, $4, 100000, 1, 'active', 0)`,
			tid, pid, label, fmt.Sprintf("+91%010d", (time.Now().UnixNano()+int64(tid[0])*37+int64(tid[1])*13)%10000000000),
		); err != nil {
			t.Fatalf("insert tenant %s: %v", label, err)
		}
		return tid
	}

	pStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	pEnd := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	dueDate := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	insertDue := func(t *testing.T, pid, tid uuid.UUID, amt int64, status domain.DueStatus) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO dues (id, due_code, tenant_id, property_id, kind, amount, original_amount, period_start, period_end, due_date, status)
			VALUES ($1, $2, $3, $4, 'rent', $5, $5, $6, $7, $8, $9)`,
			id, id.String()[:8], tid, pid, amt, pStart, pEnd, dueDate, string(status),
		); err != nil {
			t.Fatalf("insert due: %v", err)
		}
		return id
	}

	insertIntent := func(t *testing.T, pid, dueID uuid.UUID, orderID string, amt int64, status domain.PaymentIntentStatus) *domain.PaymentIntent {
		t.Helper()
		id := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO payment_intents (id, property_id, due_id, provider, provider_order_id, amount_paise, status)
			VALUES ($1, $2, $3, 'cashfree', $4, $5, $6)`,
			id, pid, dueID, orderID, amt, string(status),
		); err != nil {
			t.Fatalf("insert intent: %v", err)
		}
		return &domain.PaymentIntent{
			ID:              id,
			PropertyID:      pid,
			DueID:           dueID,
			ProviderOrderID: orderID,
			AmountPaise:     amt,
			Status:          status,
		}
	}

	insertWebhook := func(t *testing.T, orderID, cfID string) uuid.UUID {
		t.Helper()
		wid := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO webhook_events (id, provider, event_type, provider_reference_id, raw_payload, processing_status)
			VALUES ($1, 'cashfree', 'PAYMENT_SUCCESS_WEBHOOK', $2, '{}'::jsonb, 'received')`,
			wid, orderID+"_"+cfID,
		); err != nil {
			t.Fatalf("insert webhook_event: %v", err)
		}
		webhookIDs = append(webhookIDs, wid)
		return wid
	}

	insertReceipt := func(t *testing.T, pid, intentID, dueID, tid uuid.UUID, orderID, cfID string, amt int64, curr, reason string) uuid.UUID {
		t.Helper()
		rid := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO unmatched_gateway_receipts (
				id, property_id, payment_intent_id, due_id, tenant_id,
				provider, provider_order_id, provider_payment_id, cf_payment_id,
				amount_paise, currency, failure_reason, raw_payload, status
			) VALUES ($1, $2, $3, $4, $5, 'cashfree', $6, $7, $7, $8, $9, $10, '{}'::jsonb, 'held')`,
			rid, pid, intentID, dueID, tid, orderID, cfID, amt, curr, reason,
		); err != nil {
			t.Fatalf("insert receipt: %v", err)
		}
		return rid
	}

	payRepo := postgres.NewPaymentRepo(pool)
	intentRepo := postgres.NewPaymentIntentRepo(pool)
	ledgerOutbox := postgres.NewLedgerOutboxRepo(pool)
	settler := NewOrderSettlementService(OrderSettlementConfig{
		Pool:               pool,
		GatewayPaymentRepo: payRepo,
		IntentStore:        intentRepo,
		LedgerOutboxRepo:   ledgerOutbox,
		FinanceEnabled:     true,
	})

	// 1. Happy path: open due + UNKNOWN currency_missing -> verified INR settles & resolves atomically.
	t.Run("1_open_due_unknown_to_inr_resolves_cleanly", func(t *testing.T) {
		tid := makeTenant(t, propA, "P5 Open")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
		orderID := "ord_p5_open_" + suffix
		cfID := "cf_p5_open_" + suffix
		processedRefs = append(processedRefs, cfID)
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentCreated)
		rid := insertReceipt(t, propA, intent.ID, dueID, tid, orderID, cfID, 100000, "UNKNOWN", "currency_missing")
		wid := insertWebhook(t, orderID, cfID)

		outcome, err := settler.SettleGatewayOrder(WithWebhookEventID(ctx, wid), orderID, cfID, "UTR_P5_1", 100000, "INR", intent, []byte(`{"verified":true}`))
		if err != nil || outcome != OutcomeSettled {
			t.Fatalf("SettleGatewayOrder: outcome=%q err=%v, want settled/nil", outcome, err)
		}

		var status, curr string
		var resAt *time.Time
		var resBy *uuid.UUID
		var resAction, resNotes *string
		var payID *uuid.UUID
		if err := pool.QueryRow(ctx, `
			SELECT status, currency, resolved_at, resolved_by, resolution_action, resolution_notes, payment_id
			FROM unmatched_gateway_receipts WHERE id = $1`, rid).Scan(&status, &curr, &resAt, &resBy, &resAction, &resNotes, &payID); err != nil {
			t.Fatalf("read receipt: %v", err)
		}
		if status != domain.ReceiptStatusResolved || curr != "INR" || resAt == nil || resBy != nil ||
			resAction == nil || *resAction != domain.ReceiptActionSettledAfterCurrencyVerified || payID == nil {
			t.Fatalf("unexpected resolved receipt: status=%q curr=%q resAt=%v resBy=%v action=%v payID=%v",
				status, curr, resAt, resBy, resAction, payID)
		}
		var whSt string
		if err := pool.QueryRow(ctx, `SELECT processing_status FROM webhook_events WHERE id = $1`, wid).Scan(&whSt); err != nil || whSt != "processed" {
			t.Fatalf("expected webhook_events processed, got status=%q err=%v", whSt, err)
		}

		var dueStatus string
		var allocSum int64
		_ = pool.QueryRow(ctx, `SELECT status FROM dues WHERE id = $1`, dueID).Scan(&dueStatus)
		_ = pool.QueryRow(ctx, `SELECT COALESCE(SUM(amount_paise),0) FROM payment_allocations WHERE payment_id = $1`, *payID).Scan(&allocSum)
		if dueStatus != string(domain.DueStatusPaid) || allocSum != 100000 {
			t.Fatalf("due/alloc mismatch: dueStatus=%q allocSum=%d", dueStatus, allocSum)
		}

		var mirrorCnt int
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM ledger_outbox_events WHERE idempotency_key = $1`, "payment_mirror:"+payID.String()).Scan(&mirrorCnt)
		if mirrorCnt != 1 {
			t.Fatalf("expected 1 payment_mirror outbox event, got %d", mirrorCnt)
		}

		// Replay must be idempotent.
		o2, err2 := settler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_P5_1", 100000, "INR", intent, []byte(`{"verified":true}`))
		if err2 != nil || o2 != OutcomeAlreadyProcessed {
			t.Fatalf("replay: outcome=%q err=%v, want already_processed/nil", o2, err2)
		}
	})

	// 2. All-closed / superseded: keeps status='held', updates currency='INR' + failure_reason + payment_id, zero credit.
	t.Run("2_closed_due_unknown_to_inr_stays_held_links_payment", func(t *testing.T) {
		tid := makeTenant(t, propA, "P5 Closed")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPaid)
		orderID := "ord_p5_closed_" + suffix
		cfID := "cf_p5_closed_" + suffix
		processedRefs = append(processedRefs, cfID)
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentCreated)
		rid := insertReceipt(t, propA, intent.ID, dueID, tid, orderID, cfID, 100000, "UNKNOWN", "currency_missing")

		outcome, err := settler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_P5_2", 100000, "INR", intent, []byte(`{"verified":true}`))
		if err != nil || outcome != OutcomeSettled {
			t.Fatalf("SettleGatewayOrder closed due: outcome=%q err=%v, want settled/nil", outcome, err)
		}

		var status, curr, reason string
		var resAt *time.Time
		var resAction *string
		var payID *uuid.UUID
		if err := pool.QueryRow(ctx, `
			SELECT status, currency, failure_reason, resolved_at, resolution_action, payment_id
			FROM unmatched_gateway_receipts WHERE id = $1`, rid).Scan(&status, &curr, &reason, &resAt, &resAction, &payID); err != nil {
			t.Fatalf("read receipt: %v", err)
		}
		if status != domain.ReceiptStatusHeld || curr != "INR" || reason != "due_already_settled" ||
			resAt != nil || resAction != nil || payID == nil {
			t.Fatalf("unexpected held receipt: status=%q curr=%q reason=%q resAt=%v action=%v payID=%v",
				status, curr, reason, resAt, resAction, payID)
		}

		var credit int64
		var isUnapplied bool
		_ = pool.QueryRow(ctx, `SELECT credit_balance_paise FROM tenants WHERE id = $1`, tid).Scan(&credit)
		_ = pool.QueryRow(ctx, `SELECT is_unapplied FROM payments WHERE id = $1`, *payID).Scan(&isUnapplied)
		if credit != 0 || !isUnapplied {
			t.Fatalf("expected zero credit & unapplied payment: credit=%d isUnapplied=%v", credit, isUnapplied)
		}
	})

	// 3-7. Strict 5-predicate mismatches quarantine, keep receipt untouched, and mark webhook_events unmatched.
	mismatchCases := []struct {
		name        string
		receiptProp uuid.UUID
		receiptOrd  string
		receiptAmt  int64
		receiptCurr string
		receiptRsn  string
		wantWhrsn   string
	}{
		{"3_order_mismatch", propA, "ord_wrong_", 100000, "UNKNOWN", "currency_missing", "prior_receipt_order_mismatch"},
		{"4_amount_mismatch", propA, "", 90000, "UNKNOWN", "currency_missing", "prior_receipt_amount_mismatch"},
		{"5_property_mismatch", propB, "", 100000, "UNKNOWN", "currency_missing", "prior_receipt_property_mismatch"},
		{"6_currency_usd", propA, "", 100000, "USD", "currency_mismatch", "prior_receipt_currency_mismatch"},
		{"7_reason_not_currency_missing", propA, "", 100000, "UNKNOWN", "amount_mismatch", "prior_receipt_reason_not_currency_missing"},
	}
	for _, tc := range mismatchCases {
		t.Run(tc.name, func(t *testing.T) {
			tid := makeTenant(t, propA, "P5_"+tc.name)
			dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
			orderID := "ord_p5_" + tc.name + "_" + suffix
			cfID := "cf_p5_" + tc.name + "_" + suffix
			intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentCreated)
			rOrd := orderID
			if tc.receiptOrd != "" {
				rOrd = tc.receiptOrd + suffix
			}
			rid := insertReceipt(t, tc.receiptProp, intent.ID, dueID, tid, rOrd, cfID, tc.receiptAmt, tc.receiptCurr, tc.receiptRsn)
			wid := insertWebhook(t, orderID, cfID)

			settleCtx := WithWebhookEventID(ctx, wid)
			outcome, err := settler.SettleGatewayOrder(settleCtx, orderID, cfID, "UTR_MISM", 100000, "INR", intent, []byte(`{}`))
			if err != nil || outcome != OutcomeQuarantined {
				t.Fatalf("%s: outcome=%q err=%v, want quarantined/nil", tc.name, outcome, err)
			}

			var st, curr string
			var payID *uuid.UUID
			if err := pool.QueryRow(ctx, `SELECT status, currency, payment_id FROM unmatched_gateway_receipts WHERE id = $1`, rid).Scan(&st, &curr, &payID); err != nil {
				t.Fatalf("read receipt: %v", err)
			}
			if st != domain.ReceiptStatusHeld || curr != tc.receiptCurr || payID != nil {
				t.Fatalf("%s: receipt mutated unexpectedly: status=%q curr=%q payID=%v", tc.name, st, curr, payID)
			}

			var whStatus string
			var whErr *string
			if err := pool.QueryRow(ctx, `SELECT processing_status, error_message FROM webhook_events WHERE id = $1`, wid).Scan(&whStatus, &whErr); err != nil {
				t.Fatalf("read webhook_event: %v", err)
			}
			if whStatus != "unmatched" || whErr == nil || *whErr != tc.wantWhrsn {
				t.Fatalf("%s: webhook_events mismatch: status=%q err=%v, want unmatched/%q", tc.name, whStatus, whErr, tc.wantWhrsn)
			}
			var procCnt, payCnt, allocCnt int
			_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM processed_webhook_events WHERE provider = 'cashfree' AND provider_reference_id = $1`, cfID).Scan(&procCnt)
			_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE cf_payment_id = $1`, cfID).Scan(&payCnt)
			_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM payment_allocations WHERE due_id = $1`, dueID).Scan(&allocCnt)
			if procCnt != 0 || payCnt != 0 || allocCnt != 0 {
				t.Fatalf("%s: mismatch must not write settlement rows: processed=%d payments=%d allocs=%d", tc.name, procCnt, payCnt, allocCnt)
			}
		})
	}

	// 8. Concurrent duplicate INR recovery on same UNKNOWN receipt settles exactly once.
	t.Run("8_concurrent_unknown_to_inr_single_settlement", func(t *testing.T) {
		tid := makeTenant(t, propA, "P5 Conc")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
		orderID := "ord_p5_conc_" + suffix
		cfID := "cf_p5_conc_" + suffix
		processedRefs = append(processedRefs, cfID)
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentCreated)
		rid := insertReceipt(t, propA, intent.ID, dueID, tid, orderID, cfID, 100000, "UNKNOWN", "currency_missing")

		start := make(chan struct{})
		var wg sync.WaitGroup
		outcomes := make([]SettlementOutcome, 2)
		errs := make([]error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				outcomes[idx], errs[idx] = settler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_P5_C", 100000, "INR", intent, []byte(`{}`))
			}(i)
		}
		close(start)
		wg.Wait()

		settled, already := 0, 0
		for i := 0; i < 2; i++ {
			if errs[i] != nil {
				t.Fatalf("goroutine %d err: %v", i, errs[i])
			}
			switch outcomes[i] {
			case OutcomeSettled:
				settled++
			case OutcomeAlreadyProcessed:
				already++
			}
		}
		if settled != 1 || already != 1 {
			t.Fatalf("expected 1 settled + 1 already_processed, got outcomes=%v", outcomes)
		}
		var st, dueSt string
		var resAction *string
		var payCnt, mirrorCnt int
		_ = pool.QueryRow(ctx, `SELECT status, resolution_action FROM unmatched_gateway_receipts WHERE id = $1`, rid).Scan(&st, &resAction)
		_ = pool.QueryRow(ctx, `SELECT status FROM dues WHERE id = $1`, dueID).Scan(&dueSt)
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE cf_payment_id = $1`, cfID).Scan(&payCnt)
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM ledger_outbox_events WHERE property_id = $1 AND source_id IN (SELECT id FROM payments WHERE cf_payment_id = $2)`, propA, cfID).Scan(&mirrorCnt)
		if st != domain.ReceiptStatusResolved || resAction == nil || *resAction != domain.ReceiptActionSettledAfterCurrencyVerified ||
			dueSt != string(domain.DueStatusPaid) || payCnt != 1 || mirrorCnt != 1 {
			t.Fatalf("concurrent state mismatch: status=%q action=%v due=%q pays=%d mirrors=%d", st, resAction, dueSt, payCnt, mirrorCnt)
		}
	})

	// 9. DB CHECK constraint enforcement (23514) remains intact after Migration 187.
	t.Run("9_db_constraints_reject_incomplete_or_invalid_resolution", func(t *testing.T) {
		tid := makeTenant(t, propA, "P5 Cons")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
		orderID := "ord_p5_cons_" + suffix
		cfID := "cf_p5_cons_" + suffix
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentCreated)
		rid := insertReceipt(t, propA, intent.ID, dueID, tid, orderID, cfID, 100000, "UNKNOWN", "currency_missing")

		check23514 := func(name, sql string) {
			t.Helper()
			_, err := pool.Exec(ctx, sql, rid)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
				t.Fatalf("%s: expected SQLSTATE 23514, got %v", name, err)
			}
		}
		check23514("resolved_without_resolved_at", `UPDATE unmatched_gateway_receipts SET status='resolved', resolution_action='settled_after_currency_verified' WHERE id=$1`)
		check23514("resolved_without_action", `UPDATE unmatched_gateway_receipts SET status='resolved', resolved_at=NOW() WHERE id=$1`)
		check23514("refunded_without_refund_id", `UPDATE unmatched_gateway_receipts SET status='resolved', resolved_at=NOW(), resolution_action='refunded' WHERE id=$1`)
		check23514("invalid_action", `UPDATE unmatched_gateway_receipts SET status='resolved', resolved_at=NOW(), resolution_action='bogus_action' WHERE id=$1`)

		// Verify all 4 constraints are validated (convalidated = true) and direct re-execution of Migration 187 SQL is idempotent.
		for _, cname := range []string{
			"chk_unmatched_resolved_coupling",
			"chk_unmatched_action_when_resolved",
			"chk_unmatched_refund_link",
			"unmatched_gateway_receipts_resolution_action_check",
		} {
			var valid bool
			if err := pool.QueryRow(ctx, `SELECT convalidated FROM pg_constraint WHERE conrelid = 'public.unmatched_gateway_receipts'::regclass AND conname = $1`, cname).Scan(&valid); err != nil || !valid {
				t.Fatalf("constraint %s not validated: valid=%v err=%v", cname, valid, err)
			}
		}
		rawMig, err := os.ReadFile(filepath.Join("..", "..", "migrations", "187_add_currency_verified_resolution_action.sql"))
		if err != nil {
			t.Fatalf("read migration 187: %v", err)
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin migration 187 replay tx: %v", err)
		}
		if _, err := tx.Exec(ctx, string(rawMig)); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("direct SQL replay of migration 187 failed: %v", err)
		}
		_ = tx.Rollback(ctx)

		// Existing actions 'applied_as_credit' and 'written_off' remain accepted.
		for _, act := range []string{domain.ReceiptActionCredit, domain.ReceiptActionWriteOff} {
			txA, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin action check tx: %v", err)
			}
			if _, err := txA.Exec(ctx, `UPDATE unmatched_gateway_receipts SET status='resolved', resolved_at=NOW(), resolution_action=$2 WHERE id=$1`, rid, act); err != nil {
				_ = txA.Rollback(ctx)
				t.Fatalf("existing action %q rejected: %v", act, err)
			}
			_ = txA.Rollback(ctx)
		}
	})

	// 10. Worker role (TxRole: DBRoleWorker) settles UNKNOWN -> INR cleanly without 42501 (cmd/cashfree-poll path).
	t.Run("10_worker_role_unknown_to_inr_resolves_without_42501", func(t *testing.T) {
		workerSettler := NewOrderSettlementService(OrderSettlementConfig{
			Pool:               pool,
			TxRole:             postgres.DBRoleWorker,
			GatewayPaymentRepo: payRepo,
			IntentStore:        intentRepo,
			LedgerOutboxRepo:   ledgerOutbox,
			FinanceEnabled:     true,
		})
		tid := makeTenant(t, propA, "P5 Worker")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
		orderID := "ord_p5_worker_" + suffix
		cfID := "cf_p5_worker_" + suffix
		processedRefs = append(processedRefs, cfID)
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentCreated)
		rid := insertReceipt(t, propA, intent.ID, dueID, tid, orderID, cfID, 100000, "UNKNOWN", "currency_missing")

		outcome, err := workerSettler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_P5_W", 100000, "INR", intent, []byte(`{"worker":true}`))
		if err != nil || outcome != OutcomeSettled {
			t.Fatalf("worker SettleGatewayOrder: outcome=%q err=%v, want settled/nil", outcome, err)
		}
		var st, curr string
		var resAction *string
		_ = pool.QueryRow(ctx, `SELECT status, currency, resolution_action FROM unmatched_gateway_receipts WHERE id = $1`, rid).Scan(&st, &curr, &resAction)
		if st != domain.ReceiptStatusResolved || curr != "INR" || resAction == nil || *resAction != domain.ReceiptActionSettledAfterCurrencyVerified {
			t.Fatalf("worker receipt state mismatch: status=%q curr=%q action=%v", st, curr, resAction)
		}
	})

	// 11. Branch A IntentSuperseded with open due keeps due untouched and receipt held as session_superseded.
	t.Run("11_superseded_intent_open_due_stays_held_links_payment", func(t *testing.T) {
		tid := makeTenant(t, propA, "P5 Superseded")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
		orderID := "ord_p5_sup_" + suffix
		cfID := "cf_p5_sup_" + suffix
		processedRefs = append(processedRefs, cfID)
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentSuperseded)
		rid := insertReceipt(t, propA, intent.ID, dueID, tid, orderID, cfID, 100000, "UNKNOWN", "currency_missing")

		outcome, err := settler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_P5_S", 100000, "INR", intent, []byte(`{}`))
		if err != nil || outcome != OutcomeSettled {
			t.Fatalf("superseded SettleGatewayOrder: outcome=%q err=%v, want settled/nil", outcome, err)
		}
		var st, curr, rsn, dueSt string
		var payID *uuid.UUID
		_ = pool.QueryRow(ctx, `SELECT status, currency, failure_reason, payment_id FROM unmatched_gateway_receipts WHERE id = $1`, rid).Scan(&st, &curr, &rsn, &payID)
		_ = pool.QueryRow(ctx, `SELECT status FROM dues WHERE id = $1`, dueID).Scan(&dueSt)
		if st != domain.ReceiptStatusHeld || curr != "INR" || rsn != "session_superseded" || payID == nil || dueSt != string(domain.DueStatusPending) {
			t.Fatalf("superseded mismatch: status=%q curr=%q reason=%q payID=%v due=%q", st, curr, rsn, payID, dueSt)
		}
	})

	// 12. DB trigger enforces intent.property_id == due.property_id, and spoofed in-memory intent.DueID fails closed with zero writes.
	t.Run("12_due0_property_mismatch_fails_closed_zero_writes", func(t *testing.T) {
		tidA := makeTenant(t, propA, "P5 PropA Intent")
		dueA := insertDue(t, propA, tidA, 100000, domain.DueStatusPending)
		tidB := makeTenant(t, propB, "P5 PropB Due")
		dueB := insertDue(t, propB, tidB, 100000, domain.DueStatusPending)
		orderID := "ord_p5_d0mm_" + suffix
		cfID := "cf_p5_d0mm_" + suffix

		// Confirm DB trigger rejects mismatched intent.property_id vs due.property_id.
		_, trigErr := pool.Exec(ctx, `
			INSERT INTO payment_intents (id, property_id, due_id, provider, provider_order_id, amount_paise, status)
			VALUES ($1, $2, $3, 'cashfree', $4, 100000, 'created')`,
			uuid.New(), propA, dueB, orderID+"_trig",
		)
		var pgErr *pgconn.PgError
		if !errors.As(trigErr, &pgErr) || pgErr.Code != "P0001" {
			t.Fatalf("expected P0001 trigger rejection on cross-property intent/due, got %v", trigErr)
		}

		// Seed valid propA intent & UNKNOWN receipt, then pass a spoofed in-memory intent whose DueID points to dueB.
		intent := insertIntent(t, propA, dueA, orderID, 100000, domain.IntentCreated)
		rid := insertReceipt(t, propA, intent.ID, dueA, tidA, orderID, cfID, 100000, "UNKNOWN", "currency_missing")
		spoofed := *intent
		spoofed.DueID = dueB

		_, err := settler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_P5_D0", 100000, "INR", &spoofed, []byte(`{}`))
		if err == nil {
			t.Fatal("expected error when spoofed intent DueID belongs to propB")
		}
		var procCnt, payCnt int
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM processed_webhook_events WHERE provider = 'cashfree' AND provider_reference_id = $1`, cfID).Scan(&procCnt)
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE cf_payment_id = $1`, cfID).Scan(&payCnt)
		var st string
		_ = pool.QueryRow(ctx, `SELECT status FROM unmatched_gateway_receipts WHERE id = $1`, rid).Scan(&st)
		if procCnt != 0 || payCnt != 0 || st != domain.ReceiptStatusHeld {
			t.Fatalf("spoofed dueB must roll back with zero writes: proc=%d pay=%d receipt=%q", procCnt, payCnt, st)
		}
	})

	// 14. PaymentIntentQuarantineRepo populates PropertyID on item.Intent so quarantined UNKNOWN->INR recovers cleanly.
	t.Run("14_quarantine_repo_populates_intent_property_id", func(t *testing.T) {
		tid := makeTenant(t, propA, "P5 Quar")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
		orderID := "ord_p5_q_" + suffix
		cfID := "cf_p5_q_" + suffix
		processedRefs = append(processedRefs, cfID)
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentSuperseded)
		rid := insertReceipt(t, propA, intent.ID, dueID, tid, orderID, cfID, 100000, "UNKNOWN", "currency_missing")

		var qID int64
		if err := pool.QueryRow(ctx, `
			INSERT INTO payment_intent_quarantine (
				payment_intent_id, due_id, property_id, due_ids, provider_order_id,
				amount_paise, original_status, quarantine_reason, status, next_check_at
			) VALUES ($1, $2, $3, ARRAY[$2]::uuid[], $4, 100000, 'superseded', 'superseded_active_order', 'pending', NOW() - interval '1 minute')
			RETURNING id`,
			intent.ID, dueID, propA, orderID,
		).Scan(&qID); err != nil {
			t.Fatalf("insert quarantine row: %v", err)
		}
		defer func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM payment_intent_quarantine WHERE id = $1`, qID)
		}()

		qRepo := postgres.NewPaymentIntentQuarantineRepo(pool)
		items, err := qRepo.ListByProperty(ctx, propA, "", 10)
		if err != nil {
			t.Fatalf("ListByProperty: %v", err)
		}
		var found *domain.PaymentIntentQuarantine
		for i := range items {
			if items[i].ID == qID {
				found = &items[i]
				break
			}
		}
		if found == nil || found.Intent.PropertyID != propA {
			t.Fatalf("expected quarantine Intent.PropertyID=%s, got %+v", propA, found)
		}

		outcome, err := settler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_P5_Q", 100000, "INR", &found.Intent, []byte(`{}`))
		if err != nil || outcome != OutcomeSettled {
			t.Fatalf("quarantine UNKNOWN->INR settle: outcome=%q err=%v, want settled/nil", outcome, err)
		}
		var st, curr, rsn string
		var payID *uuid.UUID
		_ = pool.QueryRow(ctx, `SELECT status, currency, failure_reason, payment_id FROM unmatched_gateway_receipts WHERE id = $1`, rid).Scan(&st, &curr, &rsn, &payID)
		if st != domain.ReceiptStatusHeld || curr != "INR" || rsn != "session_superseded" || payID == nil {
			t.Fatalf("quarantine receipt mismatch: status=%q curr=%q reason=%q payID=%v", st, curr, rsn, payID)
		}
	})

	// 13. Held receipt with NULL property_id is seen inside single tx and quarantined cleanly.
	t.Run("13_null_property_held_receipt_quarantines", func(t *testing.T) {
		tid := makeTenant(t, propA, "P5 NullProp")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
		orderID := "ord_p5_np_" + suffix
		cfID := "cf_p5_np_" + suffix
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentCreated)
		rid := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO unmatched_gateway_receipts (
				id, property_id, provider, provider_order_id, provider_payment_id, cf_payment_id,
				amount_paise, currency, failure_reason, raw_payload, status
			) VALUES ($1, NULL, 'cashfree', $2, $3, $3, 100000, 'UNKNOWN', 'currency_missing', '{}'::jsonb, 'held')`,
			rid, orderID, cfID,
		); err != nil {
			t.Fatalf("insert null-property receipt: %v", err)
		}
		defer func() { _, _ = pool.Exec(ctx, `DELETE FROM unmatched_gateway_receipts WHERE id = $1`, rid) }()

		outcome, err := settler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_P5_NP", 100000, "INR", intent, []byte(`{}`))
		if err != nil || outcome != OutcomeQuarantined {
			t.Fatalf("null-property receipt: outcome=%q err=%v, want quarantined/nil", outcome, err)
		}
		var procCnt int
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM processed_webhook_events WHERE provider = 'cashfree' AND provider_reference_id = $1`, cfID).Scan(&procCnt)
		if procCnt != 0 {
			t.Fatalf("expected 0 processed_webhook_events, got %d", procCnt)
		}
	})
}
