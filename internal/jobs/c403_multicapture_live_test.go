package jobs

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestC403_Live_MultipleCapturesSingleOrder_And_NonINRCurrency(t *testing.T) {
	if testing.Short() {
		testutil.FailOnSkipIfDBRequired(t, "skipping live postgres test in short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	cfg := testutil.LoadTestConfig(t, dbURL, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		testutil.FailOnSkipfIfDBRequired(t, "cannot connect to Postgres (%v)", err)
	}
	defer pool.Close()

	propID := uuid.New()
	ownerID := uuid.New()
	tenantID := uuid.New()
	due1ID := uuid.New()
	due2ID := uuid.New()
	intent1ID := uuid.New()
	intent2ID := uuid.New()
	orderMulti := "ord_c403m_" + uuid.NewString()[:8]
	orderUSD := "ord_c401u_" + uuid.NewString()[:8]
	cap1 := "cf_cap1_" + uuid.NewString()[:8]
	cap2 := "cf_cap2_" + uuid.NewString()[:8]
	cap3 := "cf_cap3_" + uuid.NewString()[:8]
	usdCap := "cf_usd_" + uuid.NewString()[:8]
	base := time.Now().UnixNano() % 100000000

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'C403 Multi Prop', '10 C403 Rd', $2, 'c403m@upi', 'C403 Owner', 'c403m@test.com', $3)
	`, propID, fmt.Sprintf("+919%09d", base), "M43"+uuid.NewString()[:5]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone, role, property_id) VALUES ($1, $2, 'owner', $3)`, ownerID, fmt.Sprintf("+919%09d", base), propID); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, status)
		VALUES ($1, $2, 'C403 Tenant', $3, 100000, 'active')
	`, tenantID, propID, fmt.Sprintf("+918%09d", base+1)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	for idx, dID := range []uuid.UUID{due1ID, due2ID} {
		pStart := fmt.Sprintf("2026-%02d-01", 9+idx)
		pEnd := fmt.Sprintf("2026-%02d-28", 9+idx)
		dDate := fmt.Sprintf("2026-%02d-05", 9+idx)
		if _, err := pool.Exec(ctx, `
			INSERT INTO dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status)
			VALUES ($1, $2, $3, $4, 'rent', 100000, 100000, $5, $6, $7, 'pending')
		`, dID, propID, tenantID, "M4"+dID.String()[:6], pStart, pEnd, dDate); err != nil {
			t.Fatalf("seed due: %v", err)
		}
	}
	for _, item := range []struct {
		id    uuid.UUID
		dueID uuid.UUID
		order string
	}{{intent1ID, due1ID, orderMulti}, {intent2ID, due2ID, orderUSD}} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO payment_intents (id, property_id, due_id, provider, provider_order_id, amount_paise, status)
			VALUES ($1, $2, $3, 'cashfree', $4, 100000, 'created')
		`, item.id, propID, item.dueID, item.order); err != nil {
			t.Fatalf("seed payment_intent %s: %v", item.order, err)
		}
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM gateway_refunds WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM unmatched_gateway_receipts WHERE provider_order_id IN ($1, $2)`, orderMulti, orderUSD)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_intents WHERE id IN ($1, $2)`, intent1ID, intent2ID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM dues WHERE id IN ($1, $2)`, due1ID, due2ID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM users WHERE id = $1`, ownerID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	payRepo := postgres.NewPaymentRepo(pool)
	intentRepo := postgres.NewPaymentIntentRepo(pool)
	settler := payment.NewOrderSettlementService(payment.OrderSettlementConfig{
		Pool:               pool,
		TxRole:             postgres.DBRoleMaint,
		GatewayPaymentRepo: payRepo,
		IntentStore:        intentRepo,
	})

	t.Run("three captures on single order and repeated polling preserve individual captures", func(t *testing.T) {
		intents := []domain.PaymentIntent{
			{ID: intent1ID, PropertyID: propID, DueID: due1ID, ProviderOrderID: orderMulti, AmountPaise: 100000, Status: domain.IntentCreated},
		}
		multiErr := &cashfree.AmbiguousMultiCaptureError{
			OrderID: orderMulti,
			Captures: []cashfree.PaymentAttempt{
				{CFPaymentID: cap1, PaymentStatus: "SUCCESS", AmountPaise: 100000, Currency: "INR"},
				{CFPaymentID: cap2, PaymentStatus: "SUCCESS", AmountPaise: 95000, Currency: "INR"},
				{CFPaymentID: cap3, PaymentStatus: "SUCCESS", AmountPaise: 100000, Currency: "INR"},
			},
		}
		job := &CashfreePollJob{
			Intents:           &batch2PollIntentRepo{intents: intents},
			Client:            &batch2PollFetcher{err: multiErr},
			OrderSettler:      settler,
			UnmatchedReceipts: payRepo,
		}

		// Poll twice to verify idempotency on repeated polling.
		for run := 0; run < 2; run++ {
			if err := job.Run(ctx); err != nil {
				t.Fatalf("CashfreePollJob.Run %d: %v", run, err)
			}
		}

		rows, err := pool.Query(ctx, `
			SELECT provider_payment_id, cf_payment_id, amount_paise, currency, failure_reason, status
			FROM unmatched_gateway_receipts
			WHERE provider_order_id = $1
			ORDER BY provider_payment_id
		`, orderMulti)
		if err != nil {
			t.Fatalf("query unmatched receipts: %v", err)
		}
		defer rows.Close()

		got := make(map[string]int64)
		for rows.Next() {
			var ppID, cfID, curr, reason, status string
			var amt int64
			if err := rows.Scan(&ppID, &cfID, &amt, &curr, &reason, &status); err != nil {
				t.Fatalf("scan: %v", err)
			}
			if ppID != cfID || curr != "INR" || reason != "duplicate_payment" || status != "held" {
				t.Fatalf("unexpected row: ppID=%q cfID=%q curr=%q reason=%q status=%q", ppID, cfID, curr, reason, status)
			}
			got[ppID] = amt
		}
		if len(got) != 3 || got[cap1] != 100000 || got[cap2] != 95000 || got[cap3] != 100000 {
			t.Fatalf("C4-03: expected 3 individual capture rows with real IDs and amounts, got %+v", got)
		}

		// Owner can look up and resolve the real captured receipt (real cf_payment_id, not fabricated).
		var receiptID uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT id FROM unmatched_gateway_receipts WHERE provider_payment_id = $1`, cap2).Scan(&receiptID); err != nil {
			t.Fatalf("lookup receipt for cap2: %v", err)
		}
		rec, err := payRepo.GetUnmatchedReceiptByID(ctx, receiptID)
		if err != nil {
			t.Fatalf("GetUnmatchedReceiptByID: %v", err)
		}
		if rec.ProviderPaymentID != cap2 || rec.AmountPaise != 95000 {
			t.Fatalf("expected real capture %q (95000), got %q (%d)", cap2, rec.ProviderPaymentID, rec.AmountPaise)
		}
		resolvedPay, err := payRepo.ResolveUnmatchedReceiptAsCredit(ctx, receiptID, ownerID, "idem_c403_"+uuid.NewString()[:8], "manual capture resolution")
		if err != nil {
			t.Fatalf("ResolveUnmatchedReceiptAsCredit: %v", err)
		}
		if resolvedPay.CFPaymentID == nil || *resolvedPay.CFPaymentID != cap2 {
			t.Fatalf("expected resolved payment cf_payment_id=%q, got %v", cap2, resolvedPay.CFPaymentID)
		}
		t.Cleanup(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cleanCancel()
			_, _ = pool.Exec(cleanCtx, `DELETE FROM payments WHERE id = $1`, resolvedPay.ID)
		})
	})

	t.Run("non-INR capture preserves real payment ID, actual amount, and foreign currency", func(t *testing.T) {
		intents := []domain.PaymentIntent{
			{ID: intent2ID, PropertyID: propID, DueID: due2ID, ProviderOrderID: orderUSD, AmountPaise: 100000, Status: domain.IntentCreated},
		}
		usdErr := &cashfree.NonINRCurrencyError{
			OrderID:     orderUSD,
			CFPaymentID: usdCap,
			AmountPaise: 77700,
			Currency:    "USD",
		}
		job := &CashfreePollJob{
			Intents:           &batch2PollIntentRepo{intents: intents},
			Client:            &batch2PollFetcher{err: usdErr},
			OrderSettler:      settler,
			UnmatchedReceipts: payRepo,
		}
		if err := job.Run(ctx); err != nil {
			t.Fatalf("CashfreePollJob.Run: %v", err)
		}

		var ppID, curr, reason string
		var amt int64
		if err := pool.QueryRow(ctx, `
			SELECT provider_payment_id, amount_paise, currency, failure_reason
			FROM unmatched_gateway_receipts
			WHERE provider_order_id = $1
		`, orderUSD).Scan(&ppID, &amt, &curr, &reason); err != nil {
			t.Fatalf("query USD unmatched receipt: %v", err)
		}
		if ppID != usdCap || amt != 77700 || curr != "USD" || reason != "currency_mismatch" {
			t.Fatalf("C4-01: expected (%q, 77700, USD, currency_mismatch), got (%q, %d, %q, %q)", usdCap, ppID, amt, curr, reason)
		}
	})

	t.Run("empty currency capture quarantines as UNKNOWN and currency_missing", func(t *testing.T) {
		emptyCap := "cf_empty_" + uuid.NewString()[:8]
		intents := []domain.PaymentIntent{
			{ID: intent2ID, PropertyID: propID, DueID: due2ID, ProviderOrderID: orderUSD, AmountPaise: 100000, Status: domain.IntentCreated},
		}
		emptyErr := &cashfree.NonINRCurrencyError{
			OrderID:     orderUSD,
			CFPaymentID: emptyCap,
			AmountPaise: 77700,
			Currency:    "",
		}
		job := &CashfreePollJob{
			Intents:      &batch2PollIntentRepo{intents: intents},
			Client:       &batch2PollFetcher{err: emptyErr},
			OrderSettler: settler,
		}
		if err := job.Run(ctx); err != nil {
			t.Fatalf("CashfreePollJob.Run: %v", err)
		}

		var ppID, curr, reason string
		var amt int64
		if err := pool.QueryRow(ctx, `
			SELECT provider_payment_id, amount_paise, currency, failure_reason
			FROM unmatched_gateway_receipts
			WHERE provider_order_id = $1 AND provider_payment_id = $2
		`, orderUSD, emptyCap).Scan(&ppID, &amt, &curr, &reason); err != nil {
			t.Fatalf("query UNKNOWN unmatched receipt: %v", err)
		}
		if ppID != emptyCap || amt != 77700 || curr != "UNKNOWN" || reason != "currency_missing" {
			t.Fatalf("expected (%q, 77700, UNKNOWN, currency_missing), got (%q, %d, %q, %q)", emptyCap, ppID, amt, curr, reason)
		}
	})
}
