package payment

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestQuarantineUnmatchedCapture_LivePG(t *testing.T) {
	if testing.Short() {
		testutil.FailOnSkipIfDBRequired(t, "skipping live postgres test in short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	cfg := testutil.LoadTestConfig(t, dbURL, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		testutil.FailOnSkipfIfDBRequired(t, "cannot connect to Postgres (%v)", err)
	}
	defer pool.Close()

	var pgVersion string
	if err := pool.QueryRow(ctx, `SHOW server_version`).Scan(&pgVersion); err != nil {
		t.Fatalf("SHOW server_version: %v", err)
	}
	t.Logf("live test target PostgreSQL version: %s", pgVersion)

	propID, tenantID, userID := uuid.New(), uuid.New(), uuid.New()
	due1ID, intent1ID := uuid.New(), uuid.New()
	due2ID, intent2ID, pay2ID := uuid.New(), uuid.New(), uuid.New()
	order1 := "ord_quc_1_" + uuid.NewString()[:8]
	order2 := "ord_quc_2_" + uuid.NewString()[:8]
	cf1 := "cf_quc_1_" + uuid.NewString()[:8]
	cf2 := "cf_quc_2_" + uuid.NewString()[:8]
	base := time.Now().UnixNano() % 100000000

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM unmatched_gateway_receipts WHERE provider_order_id IN ($1, $2)`, order1, order2)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_allocations WHERE payment_id = $1`, pay2ID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payments WHERE id = $1`, pay2ID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_intents WHERE id IN ($1, $2)`, intent1ID, intent2ID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM dues WHERE id IN ($1, $2)`, due1ID, due2ID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'QUC Prop', '12 QUC Rd', $2, 'quc@upi', 'QUC Owner', 'quc@test.com', $3)
	`, propID, fmt.Sprintf("+919%09d", base), "QC"+uuid.NewString()[:5]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, property_id)
		VALUES ($1, $2, 'owner', $3)
	`, userID, fmt.Sprintf("+917%09d", base), propID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, status)
		VALUES ($1, $2, 'QUC Tenant', $3, 100000, 'active')
	`, tenantID, propID, fmt.Sprintf("+918%09d", base)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	for _, d := range []struct {
		id    uuid.UUID
		code  string
		start string
		end   string
		due   string
	}{
		{due1ID, "Q1" + due1ID.String()[:6], "2026-12-01", "2026-12-31", "2026-12-05"},
		{due2ID, "Q2" + due2ID.String()[:6], "2026-11-01", "2026-11-30", "2026-11-05"},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status)
			VALUES ($1, $2, $3, $4, 'rent', 100000, 100000, $5, $6, $7, 'pending')
		`, d.id, propID, tenantID, d.code, d.start, d.end, d.due); err != nil {
			t.Fatalf("seed due %s: %v", d.code, err)
		}
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_intents (id, property_id, due_id, provider, provider_order_id, amount_paise, status)
		VALUES ($1, $2, $3, 'cashfree', $4, 100000, 'created')
	`, intent1ID, propID, due1ID, order1); err != nil {
		t.Fatalf("seed intent1: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_intents (id, property_id, due_id, provider, provider_order_id, amount_paise, status, cf_payment_id)
		VALUES ($1, $2, $3, 'cashfree', $4, 100000, 'paid', $5)
	`, intent2ID, propID, due2ID, order2, cf2); err != nil {
		t.Fatalf("seed intent2 (already paid): %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payments (id, property_id, tenant_id, due_id, amount, provider, cf_payment_id, provider_payment_id, matched_by, recorded_by, matched_at, provider_payment_at, is_unapplied)
		VALUES ($1, $2, $3, $4, 100000, 'cashfree', $5, $5, 'manual', $6, NOW(), NOW(), false)
	`, pay2ID, propID, tenantID, due2ID, cf2, userID); err != nil {
		t.Fatalf("seed exact settled payment2: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_allocations (payment_id, due_id, amount_paise)
		VALUES ($1, $2, 100000)
		ON CONFLICT (payment_id, due_id) DO NOTHING
	`, pay2ID, due2ID); err != nil {
		t.Fatalf("seed payment_allocation for payment2: %v", err)
	}
	var hasAlloc bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_allocations WHERE payment_id = $1 AND due_id = $2 AND amount_paise = 100000)`, pay2ID, due2ID).Scan(&hasAlloc); err != nil || !hasAlloc {
		t.Fatalf("expected payment_allocations row for exact settled payment2 (hasAlloc=%v err=%v)", hasAlloc, err)
	}

	payRepo := postgres.NewPaymentRepo(pool)
	intentRepo := postgres.NewPaymentIntentRepo(pool)
	svc := NewOrderSettlementService(OrderSettlementConfig{
		Pool:               pool,
		TxRole:             postgres.DBRoleMaint,
		GatewayPaymentRepo: payRepo,
		IntentStore:        intentRepo,
	})

	t.Run("no_settled_payment_quarantines_as_duplicate_payment", func(t *testing.T) {
		intent := &domain.PaymentIntent{ID: intent1ID, PropertyID: propID, DueID: due1ID, ProviderOrderID: order1, AmountPaise: 100000, Status: domain.IntentCreated}
		outcome, err := svc.QuarantineUnmatchedCapture(ctx, order1, cf1, 100000, "INR", intent, nil)
		if err != nil {
			t.Fatalf("QuarantineUnmatchedCapture: %v", err)
		}
		if outcome != OutcomeQuarantined {
			t.Fatalf("got outcome=%q, want %q", outcome, OutcomeQuarantined)
		}
		var reason, status string
		if err := pool.QueryRow(ctx, `
			SELECT failure_reason, status FROM unmatched_gateway_receipts
			WHERE provider = 'cashfree' AND provider_payment_id = $1
		`, cf1).Scan(&reason, &status); err != nil {
			t.Fatalf("query receipt1: %v", err)
		}
		if reason != "duplicate_payment" || status != "held" {
			t.Fatalf("got (%q, %q), want (duplicate_payment, held)", reason, status)
		}
	})

	t.Run("exact_settled_payment_still_quarantines_not_suppressed", func(t *testing.T) {
		intent := &domain.PaymentIntent{ID: intent2ID, PropertyID: propID, DueID: due2ID, ProviderOrderID: order2, AmountPaise: 100000, Status: domain.IntentPaid}
		outcome, err := svc.QuarantineUnmatchedCapture(ctx, order2, cf2, 100000, "INR", intent, nil)
		if err != nil {
			t.Fatalf("QuarantineUnmatchedCapture: %v", err)
		}
		if outcome != OutcomeQuarantined {
			t.Fatalf("expected OutcomeQuarantined (suppressIfExactSettled=false), got %q", outcome)
		}
		var reason, status string
		if err := pool.QueryRow(ctx, `
			SELECT failure_reason, status FROM unmatched_gateway_receipts
			WHERE provider = 'cashfree' AND provider_payment_id = $1
		`, cf2).Scan(&reason, &status); err != nil {
			t.Fatalf("query receipt2: %v", err)
		}
		if reason != "duplicate_payment" || status != "held" {
			t.Fatalf("got (%q, %q), want (duplicate_payment, held)", reason, status)
		}
	})
}
