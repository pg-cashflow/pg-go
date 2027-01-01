package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

// TestREF02_CreateOrUpdateRefund_BackfillsAndPreservesRefundReference verifies that:
//  1. A conflict upsert onto an existing row with refund_reference IS NULL persists the
//     newly supplied non-empty merchant refund_reference.
//  2. A subsequent conflict upsert with a different non-empty refund_reference does NOT
//     overwrite the already-persisted identity.
//  3. A subsequent conflict upsert with nil/blank refund_reference does NOT clear it.
func TestREF02_CreateOrUpdateRefund_BackfillsAndPreservesRefundReference(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 45*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	propID := uuid.New()
	tenantID := uuid.New()
	paymentID := uuid.New()
	refundID := uuid.New()
	inviteCode := "R2" + uuid.New().String()[:6]
	cfPayID := "cf_pay_ref02_" + uuid.New().String()[:8]
	cfRefID := "cf_ref_ref02_" + uuid.New().String()[:8]
	firstRef := "ref_ref02_first_" + uuid.New().String()[:8]
	conflictingRef := "ref_ref02_conflict_" + uuid.New().String()[:8]

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM gateway_refunds WHERE id = $1`, refundID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM payments WHERE id = $1`, paymentID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'REF02 Test Property', 'Address', '+919999900002', 'ref02@upi', 'Owner', 'ref02@test.com', $2)`,
		propID, inviteCode,
	); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, 'REF02 Tenant', '+919999900003', '101', 500000, 5, 'active')`,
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

	scopedCtx := requestscope.WithPropertyID(ctx, propID)
	payRepo := NewPaymentRepo(pool)

	// 1. Seed existing refund row with NULL refund_reference (e.g. initial auto-refund).
	initial := &domain.GatewayRefund{
		ID:               refundID,
		PaymentID:        paymentID,
		PropertyID:       propID,
		Provider:         "cashfree",
		ProviderRefundID: &cfRefID,
		CFRefundID:       &cfRefID,
		RefundReference:  nil,
		AmountPaise:      100000,
		Status:           domain.RefundStatusInitiated,
		Source:           "cashfree_auto",
		CreatedAt:        time.Now().UTC(),
	}
	if err := payRepo.CreateOrUpdateRefund(scopedCtx, initial); err != nil {
		t.Fatalf("initial CreateOrUpdateRefund: %v", err)
	}

	// 2. Later webhook supplies valid merchant refund_reference on same refund ID.
	backfill := &domain.GatewayRefund{
		ID:               refundID,
		PaymentID:        paymentID,
		PropertyID:       propID,
		Provider:         "cashfree",
		ProviderRefundID: &cfRefID,
		CFRefundID:       &cfRefID,
		RefundReference:  &firstRef,
		AmountPaise:      100000,
		Status:           domain.RefundStatusPending,
		Source:           "cashfree_auto",
	}
	if err := payRepo.CreateOrUpdateRefund(scopedCtx, backfill); err != nil {
		t.Fatalf("backfill CreateOrUpdateRefund: %v", err)
	}

	got, err := payRepo.GetRefundByID(scopedCtx, refundID)
	if err != nil {
		t.Fatalf("GetRefundByID after backfill: %v", err)
	}
	if got.RefundReference == nil || *got.RefundReference != firstRef {
		t.Fatalf("expected refund_reference=%q after NULL->non-NULL upsert, got %v", firstRef, got.RefundReference)
	}

	// 3. Conflicting non-empty refund_reference must NOT overwrite existing identity.
	conflict := &domain.GatewayRefund{
		ID:               refundID,
		PaymentID:        paymentID,
		PropertyID:       propID,
		Provider:         "cashfree",
		ProviderRefundID: &cfRefID,
		CFRefundID:       &cfRefID,
		RefundReference:  &conflictingRef,
		AmountPaise:      100000,
		Status:           domain.RefundStatusPending,
		Source:           "cashfree_auto",
	}
	if err := payRepo.CreateOrUpdateRefund(scopedCtx, conflict); err != nil {
		t.Fatalf("conflict CreateOrUpdateRefund: %v", err)
	}

	got, err = payRepo.GetRefundByID(scopedCtx, refundID)
	if err != nil {
		t.Fatalf("GetRefundByID after conflict: %v", err)
	}
	if got.RefundReference == nil || *got.RefundReference != firstRef {
		t.Fatalf("expected original refund_reference=%q to be preserved on conflict, got %v", firstRef, got.RefundReference)
	}

	// 4. Nil/blank refund_reference must NOT clear existing identity.
	blank := "   "
	clearAttempt := &domain.GatewayRefund{
		ID:               refundID,
		PaymentID:        paymentID,
		PropertyID:       propID,
		Provider:         "cashfree",
		ProviderRefundID: &cfRefID,
		CFRefundID:       &cfRefID,
		RefundReference:  &blank,
		AmountPaise:      100000,
		Status:           domain.RefundStatusPending,
		Source:           "cashfree_auto",
	}
	if err := payRepo.CreateOrUpdateRefund(scopedCtx, clearAttempt); err != nil {
		t.Fatalf("clearAttempt CreateOrUpdateRefund: %v", err)
	}

	got, err = payRepo.GetRefundByID(scopedCtx, refundID)
	if err != nil {
		t.Fatalf("GetRefundByID after blank attempt: %v", err)
	}
	if got.RefundReference == nil || *got.RefundReference != firstRef {
		t.Fatalf("expected original refund_reference=%q to be preserved on blank upsert, got %v", firstRef, got.RefundReference)
	}
}
