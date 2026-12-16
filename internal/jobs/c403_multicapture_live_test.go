package jobs

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestC403_Live_CashfreePollPersistsManualReviewOnMultipleCaptures(t *testing.T) {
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
	due1ID := uuid.New()
	due2ID := uuid.New()
	intent1ID := uuid.New()
	intent2ID := uuid.New()
	order1 := "ord_c403a_" + uuid.NewString()[:8]
	order2 := "ord_c403b_" + uuid.NewString()[:8]
	base := time.Now().UnixNano() % 100000000

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'C403 Prop', '10 C403 Rd', $2, 'c403@upi', 'C403 Owner', 'c403@test.com', $3)
	`, propID, fmt.Sprintf("+919%09d", base), "C43"+uuid.NewString()[:5]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, status)
		VALUES ($1, $2, 'C403 Tenant', $3, 100000, 'active')
	`, tenantID, propID, fmt.Sprintf("+918%09d", base+1)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	for idx, dID := range []uuid.UUID{due1ID, due2ID} {
		pStart := fmt.Sprintf("2026-%02d-01", 11+idx)
		pEnd := fmt.Sprintf("2026-%02d-28", 11+idx)
		dDate := fmt.Sprintf("2026-%02d-05", 11+idx)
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
	}{{intent1ID, due1ID, order1}, {intent2ID, due2ID, order2}} {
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
		_, _ = pool.Exec(cleanCtx, `DELETE FROM unmatched_gateway_receipts WHERE provider_order_id IN ($1, $2)`, order1, order2)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_intents WHERE id IN ($1, $2)`, intent1ID, intent2ID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM dues WHERE id IN ($1, $2)`, due1ID, due2ID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	payRepo := postgres.NewPaymentRepo(pool)
	intents := []domain.PaymentIntent{
		{ID: intent1ID, PropertyID: propID, DueID: due1ID, ProviderOrderID: order1, AmountPaise: 100000, Status: domain.IntentCreated},
		{ID: intent2ID, PropertyID: propID, DueID: due2ID, ProviderOrderID: order2, AmountPaise: 100000, Status: domain.IntentCreated},
	}

	job := &CashfreePollJob{
		Intents:           &batch2PollIntentRepo{intents: intents},
		Client:            &batch2PollFetcher{err: cashfree.ErrAmbiguousMultiCapture},
		OrderSettler:      &batch2PollSettler{},
		UnmatchedReceipts: payRepo,
	}

	if err := job.Run(ctx); err != nil {
		t.Fatalf("CashfreePollJob.Run: %v", err)
	}

	var count int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM unmatched_gateway_receipts
		WHERE provider_order_id IN ($1, $2) AND failure_reason = 'duplicate_payment' AND status = 'held'
	`, order1, order2).Scan(&count); err != nil {
		t.Fatalf("query unmatched_gateway_receipts: %v", err)
	}
	if count != 2 {
		t.Fatalf("C4-03: expected 2 persisted held manual-review rows for multiple captures, got %d", count)
	}
}
