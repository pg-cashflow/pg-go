package postgres

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestP4_LivePG_ReconcileRefundTransition_ReceiptRecovery(t *testing.T) {
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect to Postgres (%v)", err))
	}
	defer pool.Close()

	var dbName, dbUser, pgVersion string
	if err := pool.QueryRow(ctx, `SELECT current_database(), current_user, version()`).Scan(&dbName, &dbUser, &pgVersion); err != nil {
		t.Fatalf("query target metadata: %v", err)
	}
	t.Logf("Target verified: db=%s user=%s version=%s", dbName, dbUser, pgVersion)
	if dbName != "pg_test" {
		t.Fatalf("unexpected database %q; expected pg_test", dbName)
	}

	propID := uuid.New()
	ownerID := uuid.New()
	tenantID := uuid.New()
	suffix := uuid.New().String()[:8]
	now := time.Now().UTC().Truncate(time.Second)

	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, token_version)
		VALUES ($1, $2, 'owner', 1)`,
		ownerID, fmt.Sprintf("+91987%07d", time.Now().UnixNano()%10000000),
	); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'P4 PG', '1 P4 Rd', '+919999900077', 'p4@upi', 'P4 Owner', $2, $3)`,
		propID, fmt.Sprintf("p4-%s@test.com", suffix), fmt.Sprintf("P4%s", suffix[:6]),
	); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_reconciliation_exceptions WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM financial_corrections WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM ledger_outbox_events WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM unmatched_gateway_receipts WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM refund_allocations WHERE refund_id IN (SELECT id FROM gateway_refunds WHERE property_id = $1)`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM gateway_refunds WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payments WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM users WHERE id = $1`, ownerID)
	}()

	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status)
		VALUES ($1, $2, 'P4 Tenant', $3, 100000, 1, 'active')`,
		tenantID, propID, fmt.Sprintf("+91988%07d", time.Now().UnixNano()%10000000),
	); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}

	ctxProp := requestscope.WithPropertyID(ctx, propID)
	repo := NewPaymentRepo(NewScopedDB(pool)) // pgapp_app

	// Helper to seed an unapplied payment + linked gateway_refund + resolving unmatched receipt.
	seedResolving := func(tag, refundStatus string) (payID, rfID, receiptID uuid.UUID, ref *domain.GatewayRefund) {
		t.Helper()
		payID = uuid.New()
		rfID = uuid.New()
		receiptID = uuid.New()
		cfPayID := fmt.Sprintf("cf_p4_%s_%s", tag, suffix)
		rfRef := fmt.Sprintf("rf_p4_%s_%s", tag, suffix)
		idemKey := fmt.Sprintf("idem_p4_%s_%s", tag, suffix)

		if _, err := pool.Exec(ctx, `
			INSERT INTO payments (id, property_id, tenant_id, amount, matched_by, provider, cf_payment_id, provider_payment_id, is_unapplied, matched_at)
			VALUES ($1, $2, $3, 50000, 'cashfree', 'cashfree', $4, $4, true, $5)`,
			payID, propID, tenantID, cfPayID, now,
		); err != nil {
			t.Fatalf("seed payment(%s): %v", tag, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO gateway_refunds (id, property_id, payment_id, provider, refund_reference, idempotency_key, amount_paise, status, source, initiated_by, reason)
			VALUES ($1, $2, $3, 'cashfree', $4, $5, 50000, $6, 'owner', $7, 'P4 test refund')`,
			rfID, propID, payID, rfRef, idemKey, refundStatus, ownerID,
		); err != nil {
			t.Fatalf("seed refund(%s): %v", tag, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO unmatched_gateway_receipts (
				id, property_id, tenant_id, payment_id, provider, provider_order_id, provider_payment_id, cf_payment_id,
				amount_paise, currency, failure_reason, raw_payload, status, resolution_refund_id, resolution_idempotency_key
			) VALUES ($1, $2, $3, $4, 'cashfree', $5, $6, $6, 50000, 'INR', 'due_already_settled', '{}'::jsonb, 'resolving', $7, $8)`,
			receiptID, propID, tenantID, payID, "ord_p4_"+tag+"_"+suffix, cfPayID, rfID, idemKey,
		); err != nil {
			t.Fatalf("seed receipt(%s): %v", tag, err)
		}
		ref = &domain.GatewayRefund{
			ID:              rfID,
			PaymentID:       payID,
			PropertyID:      propID,
			Provider:        "cashfree",
			RefundReference: &rfRef,
			IdempotencyKey:  &idemKey,
			AmountPaise:     50000,
			Status:          refundStatus,
			Source:          "owner",
			InitiatedBy:     &ownerID,
			Reason:          "P4 test refund",
		}
		return payID, rfID, receiptID, ref
	}

	readReceipt := func(receiptID uuid.UUID) (status string, resRefundID *uuid.UUID, resIdem *string, payID *uuid.UUID) {
		t.Helper()
		if err := pool.QueryRow(ctx, `
			SELECT status, resolution_refund_id, resolution_idempotency_key, payment_id
			FROM unmatched_gateway_receipts WHERE id = $1`, receiptID,
		).Scan(&status, &resRefundID, &resIdem, &payID); err != nil {
			t.Fatalf("read receipt %s: %v", receiptID, err)
		}
		return status, resRefundID, resIdem, payID
	}

	// 1. Failed refund resets receipt resolving -> held, clears refund link & idem key, preserves payment_id.
	t.Run("1_failed_refund_resets_to_held_and_replay_is_idempotent", func(t *testing.T) {
		payID, _, receiptID, ref := seedResolving("fail", domain.RefundStatusPending)
		if err := repo.ReconcileRefundTransition(ctxProp, ref, domain.RefundStatusFailed); err != nil {
			t.Fatalf("ReconcileRefundTransition(failed): %v", err)
		}
		st, resRF, resIdem, gotPay := readReceipt(receiptID)
		if st != domain.ReceiptStatusHeld || resRF != nil || resIdem != nil || gotPay == nil || *gotPay != payID {
			t.Fatalf("after failed: status=%s resRF=%v resIdem=%v payID=%v, want held/nil/nil/%s", st, resRF, resIdem, gotPay, payID)
		}
		// 10. Idempotent replay of failed transition remains a clean no-op.
		cp := *ref
		if err := repo.ReconcileRefundTransition(ctxProp, &cp, domain.RefundStatusFailed); err != nil {
			t.Fatalf("replay ReconcileRefundTransition(failed): %v", err)
		}
		st2, resRF2, resIdem2, _ := readReceipt(receiptID)
		if st2 != domain.ReceiptStatusHeld || resRF2 != nil || resIdem2 != nil {
			t.Fatalf("after replay: status=%s resRF=%v resIdem=%v", st2, resRF2, resIdem2)
		}
	})

	// 2. Cancelled refund resets receipt resolving -> held.
	t.Run("2_cancelled_refund_resets_to_held", func(t *testing.T) {
		payID, _, receiptID, ref := seedResolving("cancel", domain.RefundStatusPending)
		if err := repo.ReconcileRefundTransition(ctxProp, ref, domain.RefundStatusCancelled); err != nil {
			t.Fatalf("ReconcileRefundTransition(cancelled): %v", err)
		}
		st, resRF, resIdem, gotPay := readReceipt(receiptID)
		if st != domain.ReceiptStatusHeld || resRF != nil || resIdem != nil || gotPay == nil || *gotPay != payID {
			t.Fatalf("after cancelled: status=%s resRF=%v resIdem=%v payID=%v", st, resRF, resIdem, gotPay)
		}
	})

	// 3. Initiated / pending / needs_review / on_hold refunds do NOT release receipt.
	t.Run("3_non_terminal_refunds_keep_resolving", func(t *testing.T) {
		for _, target := range []string{domain.RefundStatusInitiated, domain.RefundStatusPending, domain.RefundStatusNeedsReview, domain.RefundStatusOnHold} {
			_, rfID, receiptID, ref := seedResolving("nt_"+target, domain.RefundStatusInitiated)
			if err := repo.ReconcileRefundTransition(ctxProp, ref, target); err != nil {
				t.Fatalf("ReconcileRefundTransition(%s): %v", target, err)
			}
			st, resRF, resIdem, _ := readReceipt(receiptID)
			if st != domain.ReceiptStatusResolving || resRF == nil || *resRF != rfID || resIdem == nil {
				t.Fatalf("target=%s unexpectedly released receipt: status=%s resRF=%v resIdem=%v", target, st, resRF, resIdem)
			}
		}
	})

	// 4 & 5. Succeeded refund resolves receipt and already-resolved receipt NEVER reopens on failed/cancelled.
	t.Run("4_5_succeeded_resolves_and_never_reopens", func(t *testing.T) {
		_, rfID, receiptID, ref := seedResolving("succ", domain.RefundStatusPending)
		if err := repo.ReconcileRefundTransition(ctxProp, ref, domain.RefundStatusSucceeded); err != nil {
			t.Fatalf("ReconcileRefundTransition(succeeded): %v", err)
		}
		st, resRF, _, _ := readReceipt(receiptID)
		if st != domain.ReceiptStatusResolved || resRF == nil || *resRF != rfID {
			t.Fatalf("after succeeded: status=%s resRF=%v, want resolved/%s", st, resRF, rfID)
		}
		// Late failed/cancelled attempt must NOT reopen the resolved receipt.
		cp := *ref
		if err := repo.ReconcileRefundTransition(ctxProp, &cp, domain.RefundStatusFailed); err != nil {
			t.Fatalf("late failed after succeeded: %v", err)
		}
		st2, resRF2, _, _ := readReceipt(receiptID)
		if st2 != domain.ReceiptStatusResolved || resRF2 == nil || *resRF2 != rfID {
			t.Fatalf("resolved receipt was reopened: status=%s resRF=%v", st2, resRF2)
		}
	})

	// 6. Wrong refund ID cannot release a receipt linked to a different refund.
	t.Run("6_wrong_refund_id_cannot_release_receipt", func(t *testing.T) {
		payID, rfID, receiptID, _ := seedResolving("wrong", domain.RefundStatusPending)
		otherRF := uuid.New()
		otherRefStr := "rf_p4_other_" + suffix
		otherIdem := "idem_p4_other_" + suffix
		if _, err := pool.Exec(ctx, `
			INSERT INTO gateway_refunds (id, property_id, payment_id, provider, refund_reference, idempotency_key, amount_paise, status, source, initiated_by, reason)
			VALUES ($1, $2, $3, 'cashfree', $4, $5, 10000, 'pending', 'owner', $6, 'other refund')`,
			otherRF, propID, payID, otherRefStr, otherIdem, ownerID,
		); err != nil {
			t.Fatalf("seed other refund: %v", err)
		}
		other := &domain.GatewayRefund{
			ID: otherRF, PaymentID: payID, PropertyID: propID, Provider: "cashfree",
			RefundReference: &otherRefStr, IdempotencyKey: &otherIdem, AmountPaise: 10000,
			Status: domain.RefundStatusPending, Source: "owner", InitiatedBy: &ownerID, Reason: "other refund",
		}
		if err := repo.ReconcileRefundTransition(ctxProp, other, domain.RefundStatusFailed); err != nil {
			t.Fatalf("ReconcileRefundTransition(other failed): %v", err)
		}
		st, resRF, _, _ := readReceipt(receiptID)
		if st != domain.ReceiptStatusResolving || resRF == nil || *resRF != rfID {
			t.Fatalf("wrong refund released receipt: status=%s resRF=%v, want resolving/%s", st, resRF, rfID)
		}
	})

	// 9. Concurrent succeeded vs failed reconciliation cannot reopen a resolved receipt (3 iterations, fail-closed).
	t.Run("9_concurrent_succeeded_and_failed_never_reopens_resolved", func(t *testing.T) {
		for iter := 0; iter < 3; iter++ {
			_, rfID, receiptID, ref := seedResolving(fmt.Sprintf("conc_%d", iter), domain.RefundStatusPending)
			start := make(chan struct{})
			var wg sync.WaitGroup
			var errSucc, errFail error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				cp := *ref
				errSucc = repo.ReconcileRefundTransition(ctxProp, &cp, domain.RefundStatusSucceeded)
			}()
			go func() {
				defer wg.Done()
				<-start
				cp := *ref
				errFail = repo.ReconcileRefundTransition(ctxProp, &cp, domain.RefundStatusFailed)
			}()
			close(start)
			wg.Wait()
			if errSucc != nil && errFail != nil {
				t.Fatalf("iter %d: both concurrent reconciliations failed: succ=%v fail=%v", iter, errSucc, errFail)
			}

			var finalRFStatus string
			if err := pool.QueryRow(ctx, `SELECT status FROM gateway_refunds WHERE id = $1`, rfID).Scan(&finalRFStatus); err != nil {
				t.Fatalf("iter %d: read final refund status: %v", iter, err)
			}
			st, resRF, _, _ := readReceipt(receiptID)
			switch finalRFStatus {
			case domain.RefundStatusSucceeded:
				if st != domain.ReceiptStatusResolved || resRF == nil || *resRF != rfID {
					t.Fatalf("iter %d: refund succeeded concurrently but receipt not resolved: status=%s resRF=%v", iter, st, resRF)
				}
			case domain.RefundStatusFailed:
				if st != domain.ReceiptStatusHeld || resRF != nil {
					t.Fatalf("iter %d: refund failed concurrently but receipt not held: status=%s resRF=%v", iter, st, resRF)
				}
			default:
				t.Fatalf("iter %d: unexpected non-terminal final refund status=%s (errSucc=%v errFail=%v)", iter, finalRFStatus, errSucc, errFail)
			}
		}
	})

	// 11. Partial refund succeeding on a held receipt's payment MUST NOT resolve the full receipt.
	t.Run("11_partial_refund_on_held_receipt_never_resolves", func(t *testing.T) {
		payID, _, receiptID, ref := seedResolving("partial", domain.RefundStatusPending)
		if err := repo.ReconcileRefundTransition(ctxProp, ref, domain.RefundStatusFailed); err != nil {
			t.Fatalf("reset to held via failed: %v", err)
		}
		partialRF := uuid.New()
		partialRef := "rf_p4_part_" + suffix
		partialIdem := "idem_p4_part_" + suffix
		if _, err := pool.Exec(ctx, `
			INSERT INTO gateway_refunds (id, property_id, payment_id, provider, refund_reference, idempotency_key, amount_paise, status, source, initiated_by, reason)
			VALUES ($1, $2, $3, 'cashfree', $4, $5, 100, 'pending', 'owner', $6, 'partial refund')`,
			partialRF, propID, payID, partialRef, partialIdem, ownerID,
		); err != nil {
			t.Fatalf("seed partial refund: %v", err)
		}
		pRef := &domain.GatewayRefund{
			ID: partialRF, PaymentID: payID, PropertyID: propID, Provider: "cashfree",
			RefundReference: &partialRef, IdempotencyKey: &partialIdem, AmountPaise: 100,
			Status: domain.RefundStatusPending, Source: "owner", InitiatedBy: &ownerID, Reason: "partial refund",
		}
		if err := repo.ReconcileRefundTransition(ctxProp, pRef, domain.RefundStatusSucceeded); err != nil {
			t.Fatalf("reconcile partial succeeded: %v", err)
		}
		st, resRF, _, _ := readReceipt(receiptID)
		if st != domain.ReceiptStatusHeld || resRF != nil {
			t.Fatalf("partial refund (100/50000) resolved full receipt: status=%s resRF=%v, want held/nil", st, resRF)
		}
	})

	// 12. Late rf1 failed->succeeded while rf2 is resolving, then rf2 fails -> resolves receipt to rf1 (never wedges in held).
	t.Run("12_late_rf1_succeeded_then_rf2_fails_resolves_to_rf1", func(t *testing.T) {
		payID, rf1ID, receiptID, rf1 := seedResolving("late_rf1", domain.RefundStatusPending)
		if err := repo.ReconcileRefundTransition(ctxProp, rf1, domain.RefundStatusFailed); err != nil {
			t.Fatalf("rf1 failed: %v", err)
		}
		// Start retry rf2 linked to receipt in resolving state.
		rf2ID := uuid.New()
		rf2Ref := "rf_p4_rf2_" + suffix
		rf2Idem := "idem_p4_rf2_" + suffix
		if _, err := pool.Exec(ctx, `
			INSERT INTO gateway_refunds (id, property_id, payment_id, provider, refund_reference, idempotency_key, amount_paise, status, source, initiated_by, reason)
			VALUES ($1, $2, $3, 'cashfree', $4, $5, 50000, 'initiated', 'owner', $6, 'retry rf2')`,
			rf2ID, propID, payID, rf2Ref, rf2Idem, ownerID,
		); err != nil {
			t.Fatalf("seed rf2: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			UPDATE unmatched_gateway_receipts
			SET status = 'resolving', resolution_refund_id = $1, resolution_idempotency_key = $2, updated_at = NOW()
			WHERE id = $3`, rf2ID, rf2Idem, receiptID); err != nil {
			t.Fatalf("link rf2: %v", err)
		}
		// Late gateway confirmation upgrades rf1 from failed -> succeeded while rf2 is resolving.
		rf1Late := *rf1
		if err := repo.ReconcileRefundTransition(ctxProp, &rf1Late, domain.RefundStatusSucceeded); err != nil {
			t.Fatalf("rf1 late succeeded: %v", err)
		}
		// Now rf2 fails; receipt MUST resolve to rf1 instead of wedging in held.
		rf2 := &domain.GatewayRefund{
			ID: rf2ID, PaymentID: payID, PropertyID: propID, Provider: "cashfree",
			RefundReference: &rf2Ref, IdempotencyKey: &rf2Idem, AmountPaise: 50000,
			Status: domain.RefundStatusInitiated, Source: "owner", InitiatedBy: &ownerID, Reason: "retry rf2",
		}
		if err := repo.ReconcileRefundTransition(ctxProp, rf2, domain.RefundStatusFailed); err != nil {
			t.Fatalf("rf2 failed: %v", err)
		}
		st, resRF, _, _ := readReceipt(receiptID)
		if st != domain.ReceiptStatusResolved || resRF == nil || *resRF != rf1ID {
			t.Fatalf("after late rf1 succeeded + rf2 failed: status=%s resRF=%v, want resolved/%s", st, resRF, rf1ID)
		}
	})

	// 13. Financial-correction branch failed/cancelled also resets receipt resolving -> held.
	t.Run("13_financial_correction_branch_failed_resets_to_held", func(t *testing.T) {
		payID, _, receiptID, ref := seedResolving("fincorr", domain.RefundStatusPending)
		revPayID := uuid.New()
		corrPayID := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO payments (id, property_id, tenant_id, amount, matched_by, provider, is_unapplied, matched_at)
			VALUES ($1, $2, $3, -50000, 'manual', 'correction', true, NOW()),
			       ($4, $2, $3, 50000, 'manual', 'correction', true, NOW())`,
			revPayID, propID, tenantID, corrPayID,
		); err != nil {
			t.Fatalf("seed correction payments: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO financial_corrections (id, property_id, original_payment_id, reversal_payment_id, corrected_payment_id, reason, corrected_by)
			VALUES ($1, $2, $3, $4, $5, 'p4 test correction', $6)`,
			uuid.New(), propID, payID, revPayID, corrPayID, ownerID,
		); err != nil {
			t.Fatalf("seed financial_correction: %v", err)
		}
		if err := repo.ReconcileRefundTransition(ctxProp, ref, domain.RefundStatusFailed); err != nil {
			t.Fatalf("ReconcileRefundTransition(failed in correction branch): %v", err)
		}
		st, resRF, resIdem, gotPay := readReceipt(receiptID)
		if st != domain.ReceiptStatusHeld || resRF != nil || resIdem != nil || gotPay == nil || *gotPay != payID {
			t.Fatalf("correction branch failed: status=%s resRF=%v resIdem=%v payID=%v", st, resRF, resIdem, gotPay)
		}
	})
}
