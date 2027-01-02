package postgres

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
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

func TestREF02_CreateOrUpdateRefund_BackfillsBlankExistingReference(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 45*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	propID := uuid.New()
	tenantID := uuid.New()
	paymentID := uuid.New()
	emptyID := uuid.New()
	wsID := uuid.New()
	inviteCode := "R2B" + uuid.New().String()[:5]
	cfPayID := "cf_pay_ref02b_" + uuid.New().String()[:8]

	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer ccancel()
		_, _ = pool.Exec(cctx, `DELETE FROM gateway_refunds WHERE id = ANY($1)`, []uuid.UUID{emptyID, wsID})
		_, _ = pool.Exec(cctx, `DELETE FROM payments WHERE id = $1`, paymentID)
		_, _ = pool.Exec(cctx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cctx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'REF02 Blank Property', 'Address', '+919999900022', 'ref02b@upi', 'Owner', 'ref02b@test.com', $2)`,
		propID, inviteCode,
	); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, 'REF02 Blank Tenant', '+919999900023', '101', 500000, 5, 'active')`,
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

	payRepo := NewPaymentRepo(pool)
	for _, tc := range []struct {
		name     string
		id       uuid.UUID
		existing string
	}{
		{name: "empty string", id: emptyID, existing: ""},
		{name: "whitespace only", id: wsID, existing: "   "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfRef := "cf_ref_b_" + uuid.New().String()[:8]
			newRef := "ref_backfill_" + uuid.New().String()[:8]
			if _, err := pool.Exec(ctx, `
				INSERT INTO gateway_refunds (id, payment_id, property_id, provider, provider_refund_id, cf_refund_id, refund_reference, amount_paise, status, source, reason, created_at, updated_at)
				VALUES ($1, $2, $3, 'cashfree', $4, $4, $5, 100000, $6, 'cashfree_auto', 'blank test', NOW(), NOW())`,
				tc.id, paymentID, propID, cfRef, tc.existing, domain.RefundStatusInitiated,
			); err != nil {
				t.Fatalf("seed blank refund: %v", err)
			}

			upsert := &domain.GatewayRefund{
				ID:               tc.id,
				PaymentID:        paymentID,
				PropertyID:       propID,
				Provider:         "cashfree",
				ProviderRefundID: &cfRef,
				CFRefundID:       &cfRef,
				RefundReference:  &newRef,
				AmountPaise:      100000,
				Status:           domain.RefundStatusPending,
				Source:           "cashfree_auto",
			}
			if err := payRepo.CreateOrUpdateRefund(ctx, upsert); err != nil {
				t.Fatalf("CreateOrUpdateRefund backfill: %v", err)
			}
			got, err := payRepo.GetRefundByID(ctx, tc.id)
			if err != nil {
				t.Fatalf("GetRefundByID: %v", err)
			}
			if got.RefundReference == nil || *got.RefundReference != newRef {
				t.Fatalf("expected existing %q to be backfilled to %q, got %v", tc.existing, newRef, got.RefundReference)
			}
		})
	}
}

func TestREF02_CreateOrUpdateRefund_CollisionAndConcurrency(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 45*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	propID := uuid.New()
	tenantID := uuid.New()
	paymentID := uuid.New()
	ownerRefID := uuid.New()
	nullRefID := uuid.New()
	raceRefID := uuid.New()
	inviteCode := "R2C" + uuid.New().String()[:5]
	cfPayID := "cf_pay_ref02c_" + uuid.New().String()[:8]
	takenRef := "ref_taken_" + uuid.New().String()[:8]
	raceA := "ref_race_a_" + uuid.New().String()[:8]
	raceB := "ref_race_b_" + uuid.New().String()[:8]

	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer ccancel()
		_, _ = pool.Exec(cctx, `DELETE FROM gateway_refunds WHERE id = ANY($1)`, []uuid.UUID{ownerRefID, nullRefID, raceRefID})
		_, _ = pool.Exec(cctx, `DELETE FROM payments WHERE id = $1`, paymentID)
		_, _ = pool.Exec(cctx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cctx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'REF02 Race Property', 'Address', '+919999900024', 'ref02c@upi', 'Owner', 'ref02c@test.com', $2)`,
		propID, inviteCode,
	); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, 'REF02 Race Tenant', '+919999900025', '101', 500000, 5, 'active')`,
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

	payRepo := NewPaymentRepo(pool)

	t.Run("unique collision on uq_refunds_reference returns SQLSTATE 23505", func(t *testing.T) {
		cfOwner := "cf_ref_own_" + uuid.New().String()[:8]
		cfNull := "cf_ref_nul_" + uuid.New().String()[:8]
		if err := payRepo.CreateOrUpdateRefund(ctx, &domain.GatewayRefund{
			ID: ownerRefID, PaymentID: paymentID, PropertyID: propID, Provider: "cashfree",
			ProviderRefundID: &cfOwner, CFRefundID: &cfOwner, RefundReference: &takenRef,
			AmountPaise: 50000, Status: domain.RefundStatusInitiated, Source: "system",
		}); err != nil {
			t.Fatalf("seed owner refund: %v", err)
		}
		if err := payRepo.CreateOrUpdateRefund(ctx, &domain.GatewayRefund{
			ID: nullRefID, PaymentID: paymentID, PropertyID: propID, Provider: "cashfree",
			ProviderRefundID: &cfNull, CFRefundID: &cfNull, RefundReference: nil,
			AmountPaise: 50000, Status: domain.RefundStatusInitiated, Source: "cashfree_auto",
		}); err != nil {
			t.Fatalf("seed null refund: %v", err)
		}
		err := payRepo.CreateOrUpdateRefund(ctx, &domain.GatewayRefund{
			ID: nullRefID, PaymentID: paymentID, PropertyID: propID, Provider: "cashfree",
			ProviderRefundID: &cfNull, CFRefundID: &cfNull, RefundReference: &takenRef,
			AmountPaise: 50000, Status: domain.RefundStatusPending, Source: "cashfree_auto",
		})
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "uq_refunds_reference" {
			t.Fatalf("expected SQLSTATE 23505 on uq_refunds_reference, got: %v", err)
		}
	})

	t.Run("concurrent NULL backfill preserves single winning identity", func(t *testing.T) {
		cfRace := "cf_ref_race_" + uuid.New().String()[:8]
		if err := payRepo.CreateOrUpdateRefund(ctx, &domain.GatewayRefund{
			ID: raceRefID, PaymentID: paymentID, PropertyID: propID, Provider: "cashfree",
			ProviderRefundID: &cfRace, CFRefundID: &cfRace, RefundReference: nil,
			AmountPaise: 50000, Status: domain.RefundStatusInitiated, Source: "cashfree_auto",
		}); err != nil {
			t.Fatalf("seed race refund: %v", err)
		}

		start := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		for _, candidate := range []string{raceA, raceB} {
			cand := candidate
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs <- payRepo.CreateOrUpdateRefund(ctx, &domain.GatewayRefund{
					ID: raceRefID, PaymentID: paymentID, PropertyID: propID, Provider: "cashfree",
					ProviderRefundID: &cfRace, CFRefundID: &cfRace, RefundReference: &cand,
					AmountPaise: 50000, Status: domain.RefundStatusPending, Source: "cashfree_auto",
				})
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("unexpected concurrent upsert error: %v", err)
			}
		}

		got, err := payRepo.GetRefundByID(ctx, raceRefID)
		if err != nil {
			t.Fatalf("GetRefundByID after race: %v", err)
		}
		if got.RefundReference == nil || (*got.RefundReference != raceA && *got.RefundReference != raceB) {
			t.Fatalf("expected winning identity to be %q or %q, got %v", raceA, raceB, got.RefundReference)
		}
		winner := *got.RefundReference
		loser := raceB
		if winner == raceB {
			loser = raceA
		}
		// Replaying the loser must not overwrite the winner.
		if err := payRepo.CreateOrUpdateRefund(ctx, &domain.GatewayRefund{
			ID: raceRefID, PaymentID: paymentID, PropertyID: propID, Provider: "cashfree",
			ProviderRefundID: &cfRace, CFRefundID: &cfRace, RefundReference: &loser,
			AmountPaise: 50000, Status: domain.RefundStatusPending, Source: "cashfree_auto",
		}); err != nil {
			t.Fatalf("loser replay: %v", err)
		}
		gotAfter, err := payRepo.GetRefundByID(ctx, raceRefID)
		if err != nil {
			t.Fatalf("GetRefundByID after loser replay: %v", err)
		}
		if gotAfter.RefundReference == nil || *gotAfter.RefundReference != winner {
			t.Fatalf("expected winner %q preserved after loser replay, got %v", winner, gotAfter.RefundReference)
		}
	})
}
