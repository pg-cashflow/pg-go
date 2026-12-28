package jobs

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestC402_Live_CashfreePollPersistsUnmatchedReceiptOnAmountMismatch(t *testing.T) {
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
	tenantID := uuid.New()
	dueID := uuid.New()
	intentID := uuid.New()
	orderID := "ord_c402_" + uuid.NewString()[:8]
	cfPaymentID := "cf_c402_" + uuid.NewString()[:8]
	base := time.Now().UnixNano() % 100000000

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'C402 Prop', '10 C402 Rd', $2, 'c402@upi', 'C402 Owner', 'c402@test.com', $3)
	`, propID, fmt.Sprintf("+919%09d", base), "C42"+uuid.NewString()[:5]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, status)
		VALUES ($1, $2, 'C402 Tenant', $3, 100000, 'active')
	`, tenantID, propID, fmt.Sprintf("+918%09d", base+1)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status)
		VALUES ($1, $2, $3, $4, 'rent', 100000, 100000, '2026-12-01', '2026-12-31', '2026-12-05', 'pending')
	`, dueID, propID, tenantID, "C4"+dueID.String()[:6]); err != nil {
		t.Fatalf("seed due: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_intents (id, property_id, due_id, provider, provider_order_id, amount_paise, status)
		VALUES ($1, $2, $3, 'cashfree', $4, 100000, 'created')
	`, intentID, propID, dueID, orderID); err != nil {
		t.Fatalf("seed payment_intent: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM unmatched_gateway_receipts WHERE provider_order_id = $1`, orderID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_intents WHERE id = $1`, intentID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM dues WHERE id = $1`, dueID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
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
	intent := domain.PaymentIntent{
		ID:              intentID,
		PropertyID:      propID,
		DueID:           dueID,
		ProviderOrderID: orderID,
		AmountPaise:     100000,
		Status:          domain.IntentCreated,
	}

	job := &CashfreePollJob{
		Intents: &batch2PollIntentRepo{intents: []domain.PaymentIntent{intent}},
		Client: &batch2PollFetcher{
			cfID:   cfPaymentID,
			amount: 50000, // Mismatch: 50000 != 100000
			ok:     true,
		},
		OrderSettler:      settler,
		UnmatchedReceipts: payRepo,
	}

	if err := job.Run(ctx); err != nil {
		t.Fatalf("CashfreePollJob.Run: %v", err)
	}

	var count int
	var reason string
	var gotAmount int64
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*), COALESCE(MAX(failure_reason), ''), COALESCE(MAX(amount_paise), 0)
		FROM unmatched_gateway_receipts
		WHERE provider_order_id = $1 AND provider_payment_id = $2
	`, orderID, cfPaymentID).Scan(&count, &reason, &gotAmount); err != nil {
		t.Fatalf("query unmatched_gateway_receipts: %v", err)
	}
	if count != 1 || reason != "amount_mismatch" || gotAmount != 50000 {
		t.Fatalf("C4-02: expected 1 persisted unmatched receipt (reason=amount_mismatch, amount=50000), got count=%d reason=%q amount=%d", count, reason, gotAmount)
	}
}
