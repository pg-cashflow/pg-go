package payment

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestM4_LivePG_MultiDueGatewaySettlement(t *testing.T) {
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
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

	propID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'M4 Verify PG', '4 Test Rd', '+919999900004', 'm4@upi', 'M4 Owner', 'm4@test.com', $2)`,
		propID, "M4"+propID.String()[:6],
	); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM ledger_outbox_events WHERE property_id = $1`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM payment_allocations WHERE due_id IN (SELECT id FROM dues WHERE property_id = $1)`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM payment_intent_dues WHERE payment_intent_id IN (SELECT id FROM payment_intents WHERE property_id = $1)`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM unmatched_gateway_receipts WHERE property_id = $1`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM payments WHERE property_id = $1`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM payment_intents WHERE property_id = $1`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM dues WHERE property_id = $1`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM tenants WHERE property_id = $1`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM properties WHERE id = $1`, propID)
	}()

	makeTenant := func(t *testing.T, label string) uuid.UUID {
		t.Helper()
		tid := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status, credit_balance_paise)
			VALUES ($1, $2, $3, $4, 1000000, 1, 'active', 0)`,
			tid, propID, label, fmt.Sprintf("+91%010d", (time.Now().UnixNano()+int64(tid[0])*37+int64(tid[1])*13)%10000000000),
		); err != nil {
			t.Fatalf("insert tenant %s: %v", label, err)
		}
		return tid
	}

	pStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	pEnd := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	insertDue := func(t *testing.T, tid uuid.UUID, kind string, origAmt, curAmt int64, status string, dueDate time.Time) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO dues (id, due_code, tenant_id, property_id, kind, amount, original_amount, period_start, period_end, due_date, status)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			id, id.String()[:8], tid, propID, kind, curAmt, origAmt, pStart, pEnd, dueDate, status,
		); err != nil {
			t.Fatalf("insert due %s: %v", kind, err)
		}
		return id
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

	insertIntent := func(t *testing.T, orderID string, primaryDueID *uuid.UUID, totalPaise int64, items []domain.PaymentIntentDue) *domain.PaymentIntent {
		t.Helper()
		intentID := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO payment_intents (id, due_id, property_id, provider, provider_order_id, amount_paise, status)
			VALUES ($1, $2, $3, 'cashfree', $4, $5, 'created')`,
			intentID, primaryDueID, propID, orderID, totalPaise,
		); err != nil {
			t.Fatalf("insert intent %s: %v", orderID, err)
		}
		for _, it := range items {
			if _, err := pool.Exec(ctx, `
				INSERT INTO payment_intent_dues (payment_intent_id, due_id, amount_paise)
				VALUES ($1, $2, $3)`, intentID, it.DueID, it.AmountPaise); err != nil {
				t.Fatalf("insert intent_due: %v", err)
			}
		}
		var dID uuid.UUID
		if primaryDueID != nil {
			dID = *primaryDueID
		}
		return &domain.PaymentIntent{
			ID:              intentID,
			DueID:           dID,
			PropertyID:      propID,
			ProviderOrderID: orderID,
			AmountPaise:     totalPaise,
			Status:          domain.IntentCreated,
		}
	}

	// Scenario 1 (core M-4 bug): Multi-due intent [Due1 (already paid!), Due2 (pending 500000)], total 1500000.
	// Must set payments.due_id = NULL, insert ZERO allocation on Due1, insert 500000 on Due2,
	// credit 1000000 to tenant credit_balance_paise, and enqueue balanced payment_mirror (500000 + 1000000 == 1500000).
	t.Run("multi-due with skipped closed first due does not auto-allocate to Due1", func(t *testing.T) {
		tenantID := makeTenant(t, "M4 Skip")
		due1 := insertDue(t, tenantID, "rent", 1000000, 0, "paid", pStart)
		due2 := insertDue(t, tenantID, "deposit", 500000, 500000, "pending", pStart.AddDate(0, 0, 1))
		orderID := "ord_m4_skip_" + uuid.NewString()[:8]
		cfPayID := "cf_m4_skip_" + uuid.NewString()[:8]
		intent := insertIntent(t, orderID, nil, 1500000, []domain.PaymentIntentDue{
			{DueID: due1, AmountPaise: 1000000},
			{DueID: due2, AmountPaise: 500000},
		})

		outcome, err := settler.SettleGatewayOrder(ctx, orderID, cfPayID, "UTR_M4_1", 1500000, "INR", intent, []byte(`{}`))
		if err != nil {
			t.Fatalf("SettleGatewayOrder: %v", err)
		}
		if outcome != OutcomeSettled {
			t.Fatalf("outcome=%q, want settled", outcome)
		}

		var payID uuid.UUID
		var payDueID *uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT id, due_id FROM payments WHERE cf_payment_id = $1`, cfPayID).Scan(&payID, &payDueID); err != nil {
			t.Fatalf("fetch payment: %v", err)
		}
		if payDueID != nil {
			t.Fatalf("multi-due payment must have due_id = NULL, got %s", *payDueID)
		}

		// Verify allocations: ONLY due2 = 500000; ZERO allocation on due1!
		rows, err := pool.Query(ctx, `SELECT due_id, amount_paise FROM payment_allocations WHERE payment_id = $1`, payID)
		if err != nil {
			t.Fatalf("query allocations: %v", err)
		}
		defer rows.Close()
		allocs := map[uuid.UUID]int64{}
		var allocSum int64
		for rows.Next() {
			var did uuid.UUID
			var amt int64
			if err := rows.Scan(&did, &amt); err != nil {
				t.Fatalf("scan alloc: %v", err)
			}
			allocs[did] = amt
			allocSum += amt
		}
		if _, bad := allocs[due1]; bad {
			t.Fatalf("PHANTOM ALLOCATION on closed due1: %d paise (all=%v)", allocs[due1], allocs)
		}
		if len(allocs) != 1 || allocs[due2] != 500000 {
			t.Fatalf("expected only due2=500000, got %v", allocs)
		}

		var creditBal int64
		if err := pool.QueryRow(ctx, `SELECT credit_balance_paise FROM tenants WHERE id = $1`, tenantID).Scan(&creditBal); err != nil {
			t.Fatalf("read credit: %v", err)
		}
		if creditBal != 1000000 {
			t.Fatalf("credit_balance_paise=%d, want 1000000", creditBal)
		}
		if allocSum+creditBal != 1500000 {
			t.Fatalf("conservation violated: allocSum(%d) + credit(%d) != 1500000", allocSum, creditBal)
		}

		// Verify ledger outbox payload balances: sum(allocations) + unappliedPaise == amountPaise.
		var raw []byte
		if err := pool.QueryRow(ctx, `SELECT payload FROM ledger_outbox_events WHERE idempotency_key = $1`, fmt.Sprintf("payment_mirror:%s", payID)).Scan(&raw); err != nil {
			t.Fatalf("fetch payment_mirror: %v", err)
		}
		var mp domain.PaymentMirrorPayload
		if err := json.Unmarshal(raw, &mp); err != nil {
			t.Fatalf("unmarshal mirror: %v", err)
		}
		var mirrorAllocSum int64
		for _, a := range mp.Allocations {
			mirrorAllocSum += a.AmountPaise
		}
		if mirrorAllocSum != 500000 || mp.UnappliedPaise != 1000000 || mirrorAllocSum+mp.UnappliedPaise != mp.AmountPaise {
			t.Fatalf("mirror payload not conserved: %+v", mp)
		}
	})

	// Scenario 2: Multi-due normal open dues (both pending, exact match).
	t.Run("multi-due both open allocates exact amounts with due_id NULL", func(t *testing.T) {
		tenantID := makeTenant(t, "M4 Open")
		dueA := insertDue(t, tenantID, "rent", 400000, 400000, "pending", pStart)
		dueB := insertDue(t, tenantID, "deposit", 200000, 200000, "pending", pStart.AddDate(0, 0, 1))
		orderID := "ord_m4_open_" + uuid.NewString()[:8]
		cfPayID := "cf_m4_open_" + uuid.NewString()[:8]
		intent := insertIntent(t, orderID, nil, 600000, []domain.PaymentIntentDue{
			{DueID: dueA, AmountPaise: 400000},
			{DueID: dueB, AmountPaise: 200000},
		})
		if _, err := settler.SettleGatewayOrder(ctx, orderID, cfPayID, "UTR_M4_2", 600000, "INR", intent, []byte(`{}`)); err != nil {
			t.Fatalf("SettleGatewayOrder: %v", err)
		}
		var payID uuid.UUID
		var payDueID *uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT id, due_id FROM payments WHERE cf_payment_id = $1`, cfPayID).Scan(&payID, &payDueID); err != nil {
			t.Fatalf("fetch payment: %v", err)
		}
		if payDueID != nil {
			t.Fatalf("multi-due payment must have due_id = NULL, got %s", *payDueID)
		}
		var sum int64
		var cnt int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(amount_paise), 0) FROM payment_allocations WHERE payment_id = $1`, payID).Scan(&cnt, &sum); err != nil {
			t.Fatalf("sum allocs: %v", err)
		}
		if cnt != 2 || sum != 600000 {
			t.Fatalf("expected 2 allocations summing to 600000, got cnt=%d sum=%d", cnt, sum)
		}

		// Verify downstream readers with due_id IS NULL:
		// 1. SQLSummaryRepository.QueryReconciliation counts only the 400000 rent allocation (not 0 and not 600000).
		sumRepo := &SQLSummaryRepository{DB: pool}
		rec, err := sumRepo.QueryReconciliation(ctx, propID, time.Now().UTC().Add(-1*time.Hour), time.Now().UTC().Add(1*time.Hour))
		if err != nil {
			t.Fatalf("QueryReconciliation: %v", err)
		}
		if rec.RentCollected != 400000 || rec.CollectedByChannel["cashfree"] != 400000 {
			t.Fatalf("QueryReconciliation multi-due mismatch: rent=%d cashfree=%d (want 400000 / 400000)", rec.RentCollected, rec.CollectedByChannel["cashfree"])
		}
		// 2. SettlementBalancerRepo.ComputeDayAggregates includes multi-due due_id=NULL payments in GatewayInTransitPaise.
		balRepo := postgres.NewSettlementBalancerRepo(pool)
		dayBal, err := balRepo.ComputeDayAggregates(ctx, propID, time.Now().UTC())
		if err != nil {
			t.Fatalf("ComputeDayAggregates: %v", err)
		}
		// Scenario 1 (1500000) + Scenario 2 (600000) = 2100000 in transit for this property.
		if dayBal.GatewayInTransitPaise != 2100000 {
			t.Fatalf("ComputeDayAggregates GatewayInTransitPaise=%d, want 2100000", dayBal.GatewayInTransitPaise)
		}
	})

	// Scenario 3: Single-due preserves existing DueID = snapshot[0].DueID behavior.
	t.Run("single-due preserves due_id = snapshot[0].DueID", func(t *testing.T) {
		tenantID := makeTenant(t, "M4 Single")
		dueS := insertDue(t, tenantID, "rent", 300000, 300000, "pending", pStart)
		orderID := "ord_m4_single_" + uuid.NewString()[:8]
		cfPayID := "cf_m4_single_" + uuid.NewString()[:8]
		intent := insertIntent(t, orderID, &dueS, 300000, []domain.PaymentIntentDue{
			{DueID: dueS, AmountPaise: 300000},
		})
		if _, err := settler.SettleGatewayOrder(ctx, orderID, cfPayID, "UTR_M4_3", 300000, "INR", intent, []byte(`{}`)); err != nil {
			t.Fatalf("SettleGatewayOrder: %v", err)
		}
		var payDueID *uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT due_id FROM payments WHERE cf_payment_id = $1`, cfPayID).Scan(&payDueID); err != nil {
			t.Fatalf("fetch payment: %v", err)
		}
		if payDueID == nil || *payDueID != dueS {
			t.Fatalf("single-due payment must preserve due_id=%s, got %v", dueS, payDueID)
		}
	})

	// Scenario 4: Zero-amount pending due skipped cleanly without violating CHECK (amount_paise > 0).
	t.Run("multi-due skips zero-amount pending due and credits remainder", func(t *testing.T) {
		tenantID := makeTenant(t, "M4 Zero")
		dueZero := insertDue(t, tenantID, "rent", 500000, 0, "pending", pStart)
		dueOpen := insertDue(t, tenantID, "deposit", 200000, 200000, "pending", pStart.AddDate(0, 0, 1))
		orderID := "ord_m4_zero_" + uuid.NewString()[:8]
		cfPayID := "cf_m4_zero_" + uuid.NewString()[:8]
		intent := insertIntent(t, orderID, nil, 700000, []domain.PaymentIntentDue{
			{DueID: dueZero, AmountPaise: 500000},
			{DueID: dueOpen, AmountPaise: 200000},
		})
		if _, err := settler.SettleGatewayOrder(ctx, orderID, cfPayID, "UTR_M4_4", 700000, "INR", intent, []byte(`{}`)); err != nil {
			t.Fatalf("SettleGatewayOrder: %v", err)
		}
		var payID uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT id FROM payments WHERE cf_payment_id = $1`, cfPayID).Scan(&payID); err != nil {
			t.Fatalf("fetch payment: %v", err)
		}
		var cnt int
		var sum int64
		if err := pool.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(amount_paise), 0) FROM payment_allocations WHERE payment_id = $1`, payID).Scan(&cnt, &sum); err != nil {
			t.Fatalf("sum allocs: %v", err)
		}
		if cnt != 1 || sum != 200000 {
			t.Fatalf("expected 1 allocation of 200000 (zero-amount due skipped), got cnt=%d sum=%d", cnt, sum)
		}
		var creditBal int64
		if err := pool.QueryRow(ctx, `SELECT credit_balance_paise FROM tenants WHERE id = $1`, tenantID).Scan(&creditBal); err != nil {
			t.Fatalf("read credit: %v", err)
		}
		if creditBal != 500000 {
			t.Fatalf("credit_balance_paise=%d, want 500000", creditBal)
		}
	})
}
