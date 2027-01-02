package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

// TestREF01_ListStaleNonTerminalRefunds_ExcludesMissingRefundReference verifies that
// ListStaleNonTerminalRefunds only selects refunds that possess a non-empty merchant
// refund_reference required for Cashfree status polling, avoiding endless 2-minute
// re-selection of unpollable rows while keeping them intact in gateway_refunds.
func TestREF01_ListStaleNonTerminalRefunds_ExcludesMissingRefundReference(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 45*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	propID := uuid.New()
	tenantID := uuid.New()
	paymentID := uuid.New()
	nullRefID := uuid.New()
	blankRefID := uuid.New()
	validRefID := uuid.New()
	inviteCode := "R1" + uuid.New().String()[:6]
	cfPayID := "cf_pay_ref01_" + uuid.New().String()[:8]
	validRef := "ref_ref01_valid_" + uuid.New().String()[:8]
	cfRefNull := "cf_ref_ref01_null_" + uuid.New().String()[:8]
	cfRefBlank := "cf_ref_ref01_blank_" + uuid.New().String()[:8]
	cfRefValid := "cf_ref_ref01_valid_" + uuid.New().String()[:8]

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM gateway_refunds WHERE id = ANY($1)`, []uuid.UUID{nullRefID, blankRefID, validRefID})
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM payments WHERE id = $1`, paymentID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'REF01 Test Property', 'Address', '+919999900011', 'ref01@upi', 'Owner', 'ref01@test.com', $2)`,
		propID, inviteCode,
	); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, 'REF01 Tenant', '+919999900012', '101', 500000, 5, 'active')`,
		tenantID, propID,
	); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payments (id, tenant_id, property_id, amount, matched_by, provider, provider_payment_id, cf_payment_id, is_unapplied, created_at)
		VALUES ($1, $2, $3, 500000, 'cashfree', 'cashfree', $4, $4, TRUE, NOW())`,
		paymentID, tenantID, propID, cfPayID,
	); err != nil {
		t.Fatalf("insert payment: %v", err)
	}

	staleAt := time.Now().UTC().Add(-2 * time.Hour)
	for _, tc := range []struct {
		id     uuid.UUID
		cfRef  string
		refRef *string
	}{
		{id: nullRefID, cfRef: cfRefNull, refRef: nil},
		{id: blankRefID, cfRef: cfRefBlank, refRef: strPtr("   ")},
		{id: validRefID, cfRef: cfRefValid, refRef: &validRef},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO gateway_refunds (id, payment_id, property_id, provider, provider_refund_id, cf_refund_id, refund_reference, amount_paise, status, source, reason, created_at, updated_at)
			VALUES ($1, $2, $3, 'cashfree', $4, $4, $5, 100000, $6, 'cashfree_auto', 'ref01 test', $7, $7)`,
			tc.id, paymentID, propID, tc.cfRef, tc.refRef, domain.RefundStatusNeedsReview, staleAt,
		); err != nil {
			t.Fatalf("insert refund %s: %v", tc.id, err)
		}
	}

	scopedCtx := requestscope.WithPropertyID(ctx, propID)
	payRepo := NewPaymentRepo(pool)
	got, err := payRepo.ListStaleNonTerminalRefunds(scopedCtx, time.Now().UTC().Add(-10*time.Minute))
	if err != nil {
		t.Fatalf("ListStaleNonTerminalRefunds: %v", err)
	}

	var foundNull, foundBlank, foundValid bool
	for _, rf := range got {
		switch rf.ID {
		case nullRefID:
			foundNull = true
		case blankRefID:
			foundBlank = true
		case validRefID:
			foundValid = true
		}
	}
	if foundNull {
		t.Fatalf("expected NULL refund_reference row %s to be excluded from poll selection", nullRefID)
	}
	if foundBlank {
		t.Fatalf("expected blank refund_reference row %s to be excluded from poll selection", blankRefID)
	}
	if !foundValid {
		t.Fatalf("expected valid refund_reference row %s to be included in poll selection", validRefID)
	}
}
