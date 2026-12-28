package payment

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestP5Followup_IsExactSettledPaymentMatch(t *testing.T) {
	propID := uuid.New()
	otherPropID := uuid.New()

	base := existingPaymentState{
		id:              uuid.New(),
		amount:          100000,
		propertyID:      propID,
		provider:        "cashfree",
		isUnapplied:     false,
		providerOrderID: "ord_ok",
		intentStatus:    string(domain.IntentPaid),
		hasAllocations:  true,
	}

	if !isExactSettledPaymentMatch(base, "ord_ok", propID, 100000) {
		t.Fatal("expected exact allocated settled payment to match")
	}
	unappliedPaid := base
	unappliedPaid.hasAllocations = false
	unappliedPaid.isUnapplied = true
	if !isExactSettledPaymentMatch(unappliedPaid, "ord_ok", propID, 100000) {
		t.Fatal("expected exact Branch-A unapplied paid payment to match")
	}

	cases := []struct {
		name   string
		mutate func(*existingPaymentState)
		order  string
		prop   uuid.UUID
		amount int64
	}{
		{"wrong_provider", func(p *existingPaymentState) { p.provider = "upi" }, "ord_ok", propID, 100000},
		{"zero_amount", func(p *existingPaymentState) { p.amount = 0 }, "ord_ok", propID, 0},
		{"amount_mismatch", func(_ *existingPaymentState) {}, "ord_ok", propID, 99999},
		{"property_mismatch", func(_ *existingPaymentState) {}, "ord_ok", otherPropID, 100000},
		{"nil_property", func(_ *existingPaymentState) {}, "ord_ok", uuid.Nil, 100000},
		{"order_mismatch", func(_ *existingPaymentState) {}, "ord_other", propID, 100000},
		{"blank_order", func(_ *existingPaymentState) {}, "  ", propID, 100000},
		{"intent_not_paid", func(p *existingPaymentState) { p.intentStatus = string(domain.IntentCreated) }, "ord_ok", propID, 100000},
		{"not_allocated_or_unapplied", func(p *existingPaymentState) { p.hasAllocations = false; p.isUnapplied = false }, "ord_ok", propID, 100000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			tc.mutate(&p)
			if isExactSettledPaymentMatch(p, tc.order, tc.prop, tc.amount) {
				t.Fatalf("case %s unexpectedly matched as settled", tc.name)
			}
		})
	}
}

func TestP5Followup_InvalidTxRoleRejected(t *testing.T) {
	def := NewOrderSettlementService(OrderSettlementConfig{})
	if def.txRole != postgres.DBRoleMaint {
		t.Fatalf("expected empty TxRole to default to %q, got %q", postgres.DBRoleMaint, def.txRole)
	}
	svc := NewOrderSettlementService(OrderSettlementConfig{
		TxRole: "pgapp_bogus",
	})
	if err := svc.runSingleTx(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("expected invalid tx role error, got %v", err)
	}
}

func TestP5Followup_LivePG_QuarantineLockAndRLS(t *testing.T) {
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
		t.Fatalf("apply migrations (incl. 188): %v", err)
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
		{propA, "P5F PG A", "P5FA" + suffix[:4], "p5fa-" + suffix + "@test.com"},
		{propB, "P5F PG B", "P5FB" + suffix[:4], "p5fb-" + suffix + "@test.com"},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
			VALUES ($1, $2, '5F Test Rd', '+919999900055', 'p5f@upi', 'P5F Owner', $3, $4)`,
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
		return &domain.PaymentIntent{ID: id, PropertyID: pid, DueID: dueID, ProviderOrderID: orderID, AmountPaise: amt, Status: status}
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

	payRepo := postgres.NewPaymentRepo(pool)
	intentRepo := postgres.NewPaymentIntentRepo(pool)
	ledgerOutbox := postgres.NewLedgerOutboxRepo(pool)
	settler := NewOrderSettlementService(OrderSettlementConfig{
		Pool:               pool,
		TxRole:             postgres.DBRoleMaint,
		GatewayPaymentRepo: payRepo,
		IntentStore:        intentRepo,
		LedgerOutboxRepo:   ledgerOutbox,
		FinanceEnabled:     true,
	})
	workerSettler := NewOrderSettlementService(OrderSettlementConfig{
		Pool:               pool,
		TxRole:             postgres.DBRoleWorker,
		GatewayPaymentRepo: payRepo,
		IntentStore:        intentRepo,
		LedgerOutboxRepo:   ledgerOutbox,
		FinanceEnabled:     true,
	})

	// 1. Late UNKNOWN after matching settled INR payment -> OutcomeAlreadyProcessed, zero orphan receipt.
	t.Run("1_late_unknown_after_inr_settled_returns_already_processed", func(t *testing.T) {
		tid := makeTenant(t, propA, "P5F LateUnk")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
		orderID := "ord_p5f_1_" + suffix
		cfID := "cf_p5f_1_" + suffix
		processedRefs = append(processedRefs, cfID)
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentCreated)

		o1, err := settler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_P5F_1", 100000, "INR", intent, []byte(`{}`))
		if err != nil || o1 != OutcomeSettled {
			t.Fatalf("initial INR settle: outcome=%q err=%v", o1, err)
		}
		wid := insertWebhook(t, orderID, cfID)
		o2, err := workerSettler.SettleGatewayOrder(WithWebhookEventID(ctx, wid), orderID, cfID, "UTR_P5F_1", 100000, "", intent, []byte(`{}`))
		if err != nil || o2 != OutcomeAlreadyProcessed {
			t.Fatalf("late UNKNOWN after INR settle: outcome=%q err=%v, want already_processed/nil", o2, err)
		}
		var ugrCnt, payCnt int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM unmatched_gateway_receipts WHERE provider_payment_id = $1`, cfID).Scan(&ugrCnt); err != nil {
			t.Fatalf("count ugr: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE cf_payment_id = $1`, cfID).Scan(&payCnt); err != nil {
			t.Fatalf("count payments: %v", err)
		}
		var whSt string
		if err := pool.QueryRow(ctx, `SELECT processing_status FROM webhook_events WHERE id = $1`, wid).Scan(&whSt); err != nil {
			t.Fatalf("read webhook: %v", err)
		}
		if ugrCnt != 0 || payCnt != 1 || whSt != "processed" {
			t.Fatalf("late UNKNOWN state mismatch: ugr=%d pays=%d webhook=%q", ugrCnt, payCnt, whSt)
		}
	})

	// 2. Conflicting USD / mismatched amount / mismatched property / mismatched order after settled INR -> OutcomeQuarantined.
	t.Run("2_conflicts_after_inr_settled_stay_quarantined", func(t *testing.T) {
		cases := []struct {
			name   string
			curr   string
			amount int64
			prop   uuid.UUID
			diffOr bool
			wantC  string
		}{
			{"usd_conflict", "USD", 100000, propA, false, "USD"},
			{"unknown_amount_mismatch", "", 90000, propA, false, "UNKNOWN"},
			{"unknown_property_mismatch", "", 100000, propB, false, "UNKNOWN"},
			{"unknown_order_mismatch", "", 100000, propA, true, "UNKNOWN"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tidA := makeTenant(t, propA, "P5F_"+tc.name)
				dueA := insertDue(t, propA, tidA, 100000, domain.DueStatusPending)
				orderA := "ord_p5f_" + tc.name + "_" + suffix
				cfID := "cf_p5f_" + tc.name + "_" + suffix
				processedRefs = append(processedRefs, cfID)
				intentA := insertIntent(t, propA, dueA, orderA, 100000, domain.IntentCreated)
				if o, err := settler.SettleGatewayOrder(ctx, orderA, cfID, "UTR_"+tc.name, 100000, "INR", intentA, []byte(`{}`)); err != nil || o != OutcomeSettled {
					t.Fatalf("seed INR settle: outcome=%q err=%v", o, err)
				}

				targetIntent := intentA
				targetOrder := orderA
				if tc.prop == propB {
					tidB := makeTenant(t, propB, "P5F_B_"+tc.name)
					dueB := insertDue(t, propB, tidB, 100000, domain.DueStatusPending)
					targetOrder = "ord_p5f_b_" + tc.name + "_" + suffix
					targetIntent = insertIntent(t, propB, dueB, targetOrder, 100000, domain.IntentCreated)
				} else if tc.diffOr {
					tidA2 := makeTenant(t, propA, "P5F_A2_"+tc.name)
					dueA2 := insertDue(t, propA, tidA2, 100000, domain.DueStatusPending)
					targetOrder = "ord_p5f_o2_" + tc.name + "_" + suffix
					targetIntent = insertIntent(t, propA, dueA2, targetOrder, 100000, domain.IntentCreated)
				}

				wid := insertWebhook(t, targetOrder, cfID)
				o2, err := settler.SettleGatewayOrder(WithWebhookEventID(ctx, wid), targetOrder, cfID, "UTR_CONF", tc.amount, tc.curr, targetIntent, []byte(`{}`))
				if err != nil || o2 != OutcomeQuarantined {
					t.Fatalf("%s: outcome=%q err=%v, want quarantined/nil", tc.name, o2, err)
				}
				var gotCurr string
				var gotAmt int64
				if err := pool.QueryRow(ctx, `SELECT currency, amount_paise FROM unmatched_gateway_receipts WHERE provider_payment_id = $1`, cfID).Scan(&gotCurr, &gotAmt); err != nil {
					t.Fatalf("%s: expected unmatched receipt, got err=%v", tc.name, err)
				}
				if gotCurr != tc.wantC || gotAmt != tc.amount {
					t.Fatalf("%s: receipt mismatch got (%q,%d) want (%q,%d)", tc.name, gotCurr, gotAmt, tc.wantC, tc.amount)
				}
				var whSt string
				if err := pool.QueryRow(ctx, `SELECT processing_status FROM webhook_events WHERE id = $1`, wid).Scan(&whSt); err != nil {
					t.Fatalf("%s: read webhook_event: %v", tc.name, err)
				}
				if whSt != "unmatched" {
					t.Fatalf("%s: expected webhook unmatched, got %q", tc.name, whSt)
				}
			})
		}
	})

	// 3. amount_mismatch via DBRoleWorker with NO WithPropertyID in ctx and missing intent.PropertyID resolves cleanly without 42501.
	t.Run("3_amount_mismatch_worker_and_missing_property_id", func(t *testing.T) {
		tid := makeTenant(t, propA, "P5F AmtMis")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
		orderID := "ord_p5f_am_" + suffix
		cfID := "cf_p5f_am_" + suffix
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentCreated)
		missingProp := *intent
		missingProp.PropertyID = uuid.Nil

		wid := insertWebhook(t, orderID, cfID)
		o, err := workerSettler.SettleGatewayOrder(WithWebhookEventID(ctx, wid), orderID, cfID, "UTR_AM", 90000, "INR", &missingProp, []byte(`{}`))
		if err != nil || o != OutcomeQuarantined {
			t.Fatalf("amount_mismatch worker/missing-prop: outcome=%q err=%v, want quarantined/nil", o, err)
		}
		var gotProp uuid.UUID
		var gotRsn string
		if err := pool.QueryRow(ctx, `SELECT property_id, failure_reason FROM unmatched_gateway_receipts WHERE provider_payment_id = $1`, cfID).Scan(&gotProp, &gotRsn); err != nil {
			t.Fatalf("read amount_mismatch receipt: %v", err)
		}
		if gotProp != propA || gotRsn != "amount_mismatch" {
			t.Fatalf("unexpected receipt: prop=%s rsn=%q", gotProp, gotRsn)
		}

		var whSt string
		var whErr *string
		if err := pool.QueryRow(ctx, `SELECT processing_status, error_message FROM webhook_events WHERE id = $1`, wid).Scan(&whSt, &whErr); err != nil {
			t.Fatalf("read amount_mismatch webhook: %v", err)
		}
		if whSt != "unmatched" || whErr == nil || *whErr != "amount_mismatch" {
			t.Fatalf("expected webhook unmatched/amount_mismatch, got status=%q err=%v", whSt, whErr)
		}

		// Unresolvable property ID must fail closed with zero receipt inserted.
		badIntent := &domain.PaymentIntent{ID: uuid.New(), PropertyID: uuid.Nil, ProviderOrderID: "ord_missing_" + suffix, AmountPaise: 100000}
		if _, err := workerSettler.SettleGatewayOrder(ctx, badIntent.ProviderOrderID, "cf_bad_"+suffix, "UTR_BAD", 90000, "INR", badIntent, []byte(`{}`)); err == nil {
			t.Fatal("expected fail-closed error for unresolvable property ID")
		}
		var badCnt int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM unmatched_gateway_receipts WHERE provider_payment_id = $1`, "cf_bad_"+suffix).Scan(&badCnt); err != nil {
			t.Fatalf("count bad receipts: %v", err)
		}
		if badCnt != 0 {
			t.Fatalf("expected 0 receipts on unresolvable property, got %d", badCnt)
		}

		// Blank orderID with missing intent.PropertyID must fail closed with zero receipts inserted.
		blankOrdIntent := &domain.PaymentIntent{ID: intent.ID, PropertyID: uuid.Nil, ProviderOrderID: "", AmountPaise: 100000}
		if _, err := workerSettler.SettleGatewayOrder(ctx, "  ", "cf_blankord_"+suffix, "UTR_BO", 90000, "INR", blankOrdIntent, []byte(`{}`)); err == nil {
			t.Fatal("expected fail-closed error for blank orderID with missing property_id")
		}
		var blankCnt int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM unmatched_gateway_receipts WHERE provider_payment_id = $1`, "cf_blankord_"+suffix).Scan(&blankCnt); err != nil {
			t.Fatalf("count blank order receipts: %v", err)
		}
		if blankCnt != 0 {
			t.Fatalf("expected 0 receipts on blank orderID, got %d", blankCnt)
		}
	})

	// 4. amount_mismatch with exact settled payment returns OutcomeAlreadyProcessed; unsettled payment does not suppress UNKNOWN.
	t.Run("4_amount_mismatch_exact_settled_and_unsettled_guard", func(t *testing.T) {
		tid := makeTenant(t, propA, "P5F AMExact")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
		orderID := "ord_p5f_ame_" + suffix
		cfID := "cf_p5f_ame_" + suffix
		processedRefs = append(processedRefs, cfID)
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentCreated)
		if o, err := settler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_AME", 100000, "INR", intent, []byte(`{}`)); err != nil || o != OutcomeSettled {
			t.Fatalf("seed INR settle: outcome=%q err=%v", o, err)
		}
		// Simulate drifted intent.AmountPaise while incoming payment matches settled payment exactly.
		drifted := *intent
		drifted.AmountPaise = 120000
		widAM := insertWebhook(t, orderID, cfID)
		o, err := workerSettler.SettleGatewayOrder(WithWebhookEventID(ctx, widAM), orderID, cfID, "UTR_AME", 100000, "INR", &drifted, []byte(`{}`))
		if err != nil || o != OutcomeAlreadyProcessed {
			t.Fatalf("amount_mismatch exact settled duplicate: outcome=%q err=%v, want already_processed/nil", o, err)
		}
		var ugrCnt int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM unmatched_gateway_receipts WHERE provider_payment_id = $1`, cfID).Scan(&ugrCnt); err != nil {
			t.Fatalf("count ugr: %v", err)
		}
		if ugrCnt != 0 {
			t.Fatalf("expected 0 orphan receipts for exact settled duplicate, got %d", ugrCnt)
		}
		var whStAM string
		if err := pool.QueryRow(ctx, `SELECT processing_status FROM webhook_events WHERE id = $1`, widAM).Scan(&whStAM); err != nil || whStAM != "processed" {
			t.Fatalf("expected exact duplicate amount_mismatch webhook processed, got status=%q err=%v", whStAM, err)
		}

		// Unsettled payment row (intent still 'created', no allocations, is_unapplied=false) must NOT suppress UNKNOWN.
		tidU := makeTenant(t, propA, "P5F Unsettled")
		dueU := insertDue(t, propA, tidU, 100000, domain.DueStatusPending)
		orderU := "ord_p5f_uns_" + suffix
		cfU := "cf_p5f_uns_" + suffix
		intentU := insertIntent(t, propA, dueU, orderU, 100000, domain.IntentCreated)
		if _, err := pool.Exec(ctx, `
			INSERT INTO payments (id, property_id, tenant_id, amount, matched_by, provider, cf_payment_id, provider_payment_id, is_unapplied, matched_at)
			VALUES ($1, $2, $3, 100000, 'cashfree', 'cashfree', $4, $4, false, NOW())`,
			uuid.New(), propA, tidU, cfU,
		); err != nil {
			t.Fatalf("seed unsettled payment: %v", err)
		}
		oU, errU := settler.SettleGatewayOrder(ctx, orderU, cfU, "UTR_UNS", 100000, "", intentU, []byte(`{}`))
		if errU != nil || oU != OutcomeQuarantined {
			t.Fatalf("unsettled payment must not suppress UNKNOWN: outcome=%q err=%v, want quarantined/nil", oU, errU)
		}
	})

	// 5. Concurrent UNKNOWN, INR, and amount_mismatch serialize cleanly on cf_unmatched:<cfPaymentID>.
	t.Run("5_concurrent_unknown_inr_amount_mismatch", func(t *testing.T) {
		tid := makeTenant(t, propA, "P5F Conc")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
		orderID := "ord_p5f_c_" + suffix
		cfID := "cf_p5f_c_" + suffix
		processedRefs = append(processedRefs, cfID)
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentCreated)

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		var errINR, errUnk, errAM error
		go func() {
			defer wg.Done()
			<-start
			_, errINR = settler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_C", 100000, "INR", intent, []byte(`{}`))
		}()
		go func() {
			defer wg.Done()
			<-start
			_, errUnk = workerSettler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_C", 100000, "", intent, []byte(`{}`))
		}()
		go func() {
			defer wg.Done()
			<-start
			_, errAM = workerSettler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_C", 90000, "INR", intent, []byte(`{}`))
		}()
		close(start)
		wg.Wait()

		if errINR != nil || errUnk != nil || errAM != nil {
			t.Fatalf("unexpected concurrent errors: inr=%v unk=%v am=%v", errINR, errUnk, errAM)
		}
		var payCnt int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE cf_payment_id = $1`, cfID).Scan(&payCnt); err != nil {
			t.Fatalf("count payments: %v", err)
		}
		if payCnt > 1 {
			t.Fatalf("expected at most 1 payment under lock, got %d", payCnt)
		}
		// If INR settled, there must be NO orphaned held UNKNOWN receipt for the exact same order & amount.
		if payCnt == 1 {
			var orphanCnt int
			if err := pool.QueryRow(ctx, `
				SELECT COUNT(*) FROM unmatched_gateway_receipts
				WHERE provider_payment_id = $1 AND status = 'held' AND currency = 'UNKNOWN' AND amount_paise = 100000`, cfID).Scan(&orphanCnt); err != nil {
				t.Fatalf("count orphan ugr: %v", err)
			}
			if orphanCnt != 0 {
				t.Fatalf("orphaned held UNKNOWN receipt remained after INR settled: count=%d", orphanCnt)
			}
		} else {
			var heldCnt int
			if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM unmatched_gateway_receipts WHERE provider_payment_id = $1 AND status = 'held'`, cfID).Scan(&heldCnt); err != nil {
				t.Fatalf("count held ugr when payCnt=0: %v", err)
			}
			if heldCnt != 1 {
				t.Fatalf("when payCnt=0, expected 1 held conflict receipt, got %d", heldCnt)
			}
		}
	})

	// 6. Interleaved UNKNOWN -> conflicting USD -> INR must NOT auto-settle over the USD conflict.
	t.Run("6_unknown_then_usd_conflict_blocks_later_inr", func(t *testing.T) {
		tid := makeTenant(t, propA, "P5F UnkUsdInr")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
		orderID := "ord_p5f_uui_" + suffix
		cfID := "cf_p5f_uui_" + suffix
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentCreated)

		if o, err := workerSettler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_UUI", 100000, "", intent, []byte(`{}`)); err != nil || o != OutcomeQuarantined {
			t.Fatalf("step 1 UNKNOWN: outcome=%q err=%v", o, err)
		}
		if o, err := workerSettler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_UUI", 100000, "USD", intent, []byte(`{}`)); err != nil || o != OutcomeQuarantined {
			t.Fatalf("step 2 USD: outcome=%q err=%v", o, err)
		}
		o3, err3 := settler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_UUI", 100000, "INR", intent, []byte(`{}`))
		if err3 != nil || o3 != OutcomeQuarantined {
			t.Fatalf("step 3 INR must remain quarantined after USD conflict: outcome=%q err=%v", o3, err3)
		}
		var curr, rsn, st string
		if err := pool.QueryRow(ctx, `SELECT status, currency, failure_reason FROM unmatched_gateway_receipts WHERE provider_payment_id = $1`, cfID).Scan(&st, &curr, &rsn); err != nil {
			t.Fatalf("read escalated receipt: %v", err)
		}
		if st != domain.ReceiptStatusHeld || curr != "USD" || rsn != "currency_mismatch" {
			t.Fatalf("expected held/USD/currency_mismatch, got %s/%s/%s", st, curr, rsn)
		}
		var payCnt int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE cf_payment_id = $1`, cfID).Scan(&payCnt); err != nil || payCnt != 0 {
			t.Fatalf("expected 0 payments after USD conflict, got %d (err=%v)", payCnt, err)
		}
	})

	// 7. Interleaved UNKNOWN -> amount_mismatch -> INR must NOT auto-settle over the amount mismatch.
	t.Run("7_unknown_then_amount_mismatch_blocks_later_inr", func(t *testing.T) {
		tid := makeTenant(t, propA, "P5F UnkAmInr")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
		orderID := "ord_p5f_uai_" + suffix
		cfID := "cf_p5f_uai_" + suffix
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentCreated)

		if o, err := workerSettler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_UAI", 100000, "", intent, []byte(`{}`)); err != nil || o != OutcomeQuarantined {
			t.Fatalf("step 1 UNKNOWN: outcome=%q err=%v", o, err)
		}
		if o, err := workerSettler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_UAI", 90000, "INR", intent, []byte(`{}`)); err != nil || o != OutcomeQuarantined {
			t.Fatalf("step 2 amount_mismatch: outcome=%q err=%v", o, err)
		}
		o3, err3 := settler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_UAI", 100000, "INR", intent, []byte(`{}`))
		if err3 != nil || o3 != OutcomeQuarantined {
			t.Fatalf("step 3 INR must remain quarantined after amount_mismatch: outcome=%q err=%v", o3, err3)
		}
		var st, rsn string
		if err := pool.QueryRow(ctx, `SELECT status, failure_reason FROM unmatched_gateway_receipts WHERE provider_payment_id = $1`, cfID).Scan(&st, &rsn); err != nil || st != domain.ReceiptStatusHeld || rsn != "amount_mismatch" {
			t.Fatalf("expected held/amount_mismatch, got %s/%q (err=%v)", st, rsn, err)
		}
		var payCnt int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE cf_payment_id = $1`, cfID).Scan(&payCnt); err != nil || payCnt != 0 {
			t.Fatalf("expected 0 payments after amount_mismatch conflict, got %d (err=%v)", payCnt, err)
		}
	})

	// 8. Deterministic advisory-lock serialization oracle: runQuarantineTx blocks while cf_unmatched:<cfID> is held.
	t.Run("8_advisory_lock_blocks_quarantine_until_inr_commits", func(t *testing.T) {
		tid := makeTenant(t, propA, "P5F Lock")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
		orderID := "ord_p5f_lk_" + suffix
		cfID := "cf_p5f_lk_" + suffix
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentCreated)

		lockTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin lockTx: %v", err)
		}
		defer func() { _ = lockTx.Rollback(ctx) }()
		if _, err := lockTx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "cf_unmatched:"+cfID); err != nil {
			t.Fatalf("acquire test advisory lock: %v", err)
		}

		done := make(chan struct{})
		var qOut SettlementOutcome
		var qErr error
		go func() {
			defer close(done)
			qOut, qErr = workerSettler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_LK", 100000, "", intent, []byte(`{}`))
		}()

		select {
		case <-done:
			t.Fatal("runQuarantineTx did not block on cf_unmatched advisory lock")
		case <-time.After(350 * time.Millisecond):
		}
		if err := lockTx.Rollback(ctx); err != nil {
			t.Fatalf("rollback lockTx: %v", err)
		}
		<-done
		if qErr != nil || qOut != OutcomeQuarantined {
			t.Fatalf("after lock release: outcome=%q err=%v, want quarantined/nil", qOut, qErr)
		}
	})

	// 10. Same-property UNKNOWN -> UNKNOWN with mismatched amount escalates failure_reason and blocks later INR.
	t.Run("10_unknown_then_unknown_amount_mismatch_blocks_later_inr", func(t *testing.T) {
		tid := makeTenant(t, propA, "P5F UnkUnkAmt")
		dueID := insertDue(t, propA, tid, 100000, domain.DueStatusPending)
		orderID := "ord_p5f_uua_" + suffix
		cfID := "cf_p5f_uua_" + suffix
		intent := insertIntent(t, propA, dueID, orderID, 100000, domain.IntentCreated)

		if o, err := workerSettler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_UUA", 100000, "", intent, []byte(`{}`)); err != nil || o != OutcomeQuarantined {
			t.Fatalf("step 1 UNKNOWN: outcome=%q err=%v", o, err)
		}
		if o, err := workerSettler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_UUA", 90000, "", intent, []byte(`{}`)); err != nil || o != OutcomeQuarantined {
			t.Fatalf("step 2 UNKNOWN(90000): outcome=%q err=%v", o, err)
		}
		o3, err3 := settler.SettleGatewayOrder(ctx, orderID, cfID, "UTR_UUA", 100000, "INR", intent, []byte(`{}`))
		if err3 != nil || o3 != OutcomeQuarantined {
			t.Fatalf("step 3 INR must stay quarantined after UNKNOWN amount conflict: outcome=%q err=%v", o3, err3)
		}
		var st, rsn string
		if err := pool.QueryRow(ctx, `SELECT status, failure_reason FROM unmatched_gateway_receipts WHERE provider_payment_id = $1`, cfID).Scan(&st, &rsn); err != nil || st != domain.ReceiptStatusHeld || rsn != "amount_mismatch" {
			t.Fatalf("expected held/amount_mismatch, got %s/%q (err=%v)", st, rsn, err)
		}
		var payCnt int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE cf_payment_id = $1`, cfID).Scan(&payCnt); err != nil || payCnt != 0 {
			t.Fatalf("expected 0 payments, got %d (err=%v)", payCnt, err)
		}
	})

	// 11. Cross-property conflict: UNKNOWN(propA) -> USD(propB) escalates propA without leaking propB data and blocks later INR(propA).
	t.Run("11_cross_property_conflict_over_unknown_blocks_later_inr", func(t *testing.T) {
		tidA := makeTenant(t, propA, "P5F XP A")
		dueA := insertDue(t, propA, tidA, 100000, domain.DueStatusPending)
		tidB := makeTenant(t, propB, "P5F XP B")
		dueB := insertDue(t, propB, tidB, 100000, domain.DueStatusPending)
		orderA := "ord_p5f_xpa_" + suffix
		orderB := "ord_p5f_xpb_" + suffix
		cfID := "cf_p5f_xp_" + suffix
		intentA := insertIntent(t, propA, dueA, orderA, 100000, domain.IntentCreated)
		intentB := insertIntent(t, propB, dueB, orderB, 100000, domain.IntentCreated)

		if o, err := workerSettler.SettleGatewayOrder(ctx, orderA, cfID, "UTR_XP", 100000, "", intentA, []byte(`{}`)); err != nil || o != OutcomeQuarantined {
			t.Fatalf("step 1 UNKNOWN(propA): outcome=%q err=%v", o, err)
		}
		if o, err := workerSettler.SettleGatewayOrder(ctx, orderB, cfID, "UTR_XP", 100000, "USD", intentB, []byte(`{}`)); err != nil || o != OutcomeQuarantined {
			t.Fatalf("step 2 USD(propB): outcome=%q err=%v", o, err)
		}
		o3, err3 := settler.SettleGatewayOrder(ctx, orderA, cfID, "UTR_XP", 100000, "INR", intentA, []byte(`{}`))
		if err3 != nil || o3 != OutcomeQuarantined {
			t.Fatalf("step 3 INR(propA) must stay quarantined after cross-property conflict: outcome=%q err=%v", o3, err3)
		}
		var st, rsn, notes string
		var gotProp uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT property_id, status, failure_reason, COALESCE(resolution_notes, '') FROM unmatched_gateway_receipts WHERE provider_payment_id = $1`, cfID).Scan(&gotProp, &st, &rsn, &notes); err != nil {
			t.Fatalf("read escalated propA receipt: %v", err)
		}
		if gotProp != propA || st != domain.ReceiptStatusHeld || rsn != "duplicate_payment" {
			t.Fatalf("expected propA/held/duplicate_payment, got %s/%s/%s", gotProp, st, rsn)
		}
		if strings.Contains(notes, orderB) || strings.Contains(notes, propB.String()) {
			t.Fatalf("cross-property escalation leaked propB data in notes: %q", notes)
		}
		var payCnt int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE cf_payment_id = $1`, cfID).Scan(&payCnt); err != nil || payCnt != 0 {
			t.Fatalf("expected 0 payments after cross-property conflict, got %d (err=%v)", payCnt, err)
		}
	})

	// 9. Verify Migration 188 preserves payments_app isolation and allows unscoped pgapp_maint reads.
	t.Run("9_migration188_payments_rls_preserved", func(t *testing.T) {
		var cnt int
		if err := postgres.WithinMaintTx(ctx, pool, "p5f.verify_payments_maint", func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE property_id = $1`, propA).Scan(&cnt)
		}); err != nil {
			t.Fatalf("unscoped pgapp_maint SELECT on payments failed: %v", err)
		}
		var appPolicyExists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_policies
				WHERE schemaname = 'public' AND tablename = 'payments' AND policyname = 'payments_app'
			)`).Scan(&appPolicyExists); err != nil || !appPolicyExists {
			t.Fatalf("payments_app policy missing after Migration 188: exists=%v err=%v", appPolicyExists, err)
		}
	})
}
