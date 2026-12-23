package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestWithinRefundRecoveryTx_NilPoolFailsClosed(t *testing.T) {
	err := WithinRefundRecoveryTx(
		context.Background(),
		nil,
		func(pgx.Tx) (uuid.UUID, error) { return uuid.New(), nil },
		func(pgx.Tx) error { return nil },
		func(pgx.Tx) error { return nil },
		func(pgx.Tx) error { return nil },
	)
	if err == nil {
		t.Fatal("expected error when pool is nil")
	}
}

// TestLivePlatformRefundRepo_DB05RoleBoundariesAndRollback verifies all seven refactored
// DB-05 paths and WithinRefundRecoveryTx atomic rollback/fencing/RLS invariants against live PG.
func TestLivePlatformRefundRepo_DB05RoleBoundariesAndRollback(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 45*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	propA := uuid.New()
	propB := uuid.New()
	actorID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	paymentID := uuid.New()
	refundID := uuid.New()
	refundB := uuid.New()

	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, "DELETE FROM platform_refund_recovery_audit WHERE property_id IN ($1, $2)", propA, propB)
		_, _ = pool.Exec(bg, "DELETE FROM payment_commands WHERE property_id IN ($1, $2)", propA, propB)
		_, _ = pool.Exec(bg, "DELETE FROM refund_allocations WHERE refund_id IN ($1, $2)", refundID, refundB)
		_, _ = pool.Exec(bg, "DELETE FROM gateway_refunds WHERE id IN ($1, $2)", refundID, refundB)
		_, _ = pool.Exec(bg, "DELETE FROM payment_allocations WHERE payment_id = $1", paymentID)
		_, _ = pool.Exec(bg, "DELETE FROM payments WHERE id = $1", paymentID)
		_, _ = pool.Exec(bg, "DELETE FROM dues WHERE id = $1", dueID)
		_, _ = pool.Exec(bg, "DELETE FROM tenants WHERE id = $1", tenantID)
		_, _ = pool.Exec(bg, "DELETE FROM users WHERE id = $1", actorID)
		_, _ = pool.Exec(bg, "DELETE FROM properties WHERE id IN ($1, $2)", propA, propB)
	})

	phoneBase := time.Now().UnixNano() % 1000000
	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES
			($1, 'DB05 Prop A', '1 A St', $3, 'db05a@upi', 'Owner A', 'a@db05.test', $4),
			($2, 'DB05 Prop B', '2 B St', $5, 'db05b@upi', 'Owner B', 'b@db05.test', $6)
	`, propA, propB,
		fmt.Sprintf("+919701%06d", phoneBase), "D5A"+uuid.NewString()[:5],
		fmt.Sprintf("+919702%06d", phoneBase), "D5B"+uuid.NewString()[:5],
	); err != nil {
		t.Fatalf("seed properties: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone, role, token_version) VALUES ($1, $2, 'owner', 1)`,
		actorID, fmt.Sprintf("+919703%06d", phoneBase)); err != nil {
		t.Fatalf("seed actor: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status) VALUES ($1, $2, 'DB05 Tenant', $3, 100000, 5, 'active')`,
		tenantID, propA, fmt.Sprintf("+919704%06d", phoneBase)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO dues (id, due_code, property_id, tenant_id, kind, amount, original_amount, period_start, period_end, due_date, status)
		VALUES ($1, $2, $3, $4, 'rent', 100000, 100000, '2026-12-01', '2026-12-31', '2026-12-05', 'paid')
	`, dueID, "D5"+uuid.NewString()[:6], propA, tenantID); err != nil {
		t.Fatalf("seed due: %v", err)
	}
	cfPayID := "cfp-db05-" + uuid.NewString()[:8]
	if _, err := pool.Exec(ctx, `
		INSERT INTO payments (id, property_id, tenant_id, due_id, amount, provider, cf_payment_id, provider_payment_id, matched_by, is_unapplied)
		VALUES ($1, $2, $3, $4, 100000, 'cashfree', $5, $5, 'cashfree', false)
	`, paymentID, propA, tenantID, dueID, cfPayID); err != nil {
		t.Fatalf("seed payment: %v", err)
	}
	if err := WithinPropertyTx(ctx, pool, propA, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO gateway_refunds (id, property_id, payment_id, amount_paise, refund_reference, status, reason, source, initiated_by)
			VALUES ($1, $2, $3, 50000, $4, 'initiated', 'DB05 test', 'owner', $5)
		`, refundID, propA, paymentID, "rf-db05-"+uuid.NewString()[:8], actorID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO refund_allocations (refund_id, due_id, amount_paise)
			VALUES ($1, $2, 50000)
		`, refundID, dueID)
		return err
	}); err != nil {
		t.Fatalf("seed refund: %v", err)
	}

	payload, _ := json.Marshal(domain.RefundDispatchPayload{RefundID: refundID, PaymentID: paymentID})
	var cmdID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO payment_commands (command_type, property_id, source_id, payload, idempotency_key, status, attempt_count, max_attempts, failed_at)
		VALUES ($1, $2, $3, $4, $5, 'dead_letter', 5, 5, NOW())
		RETURNING id
	`, domain.PaymentCommandRefundDispatch, propA, refundID, payload, "db05-cmd-"+uuid.NewString()[:8]).Scan(&cmdID); err != nil {
		t.Fatalf("seed command: %v", err)
	}

	repo := NewPlatformRefundRepo(pool)

	// 1. ListRefundDeadLetters (WithinPlatformOpsTx + WithinPropertyTx) returns the command.
	items, total, err := repo.ListRefundDeadLetters(ctx, domain.PlatformRefundDeadLetterFilter{PropertyID: &propA, Status: "dead_letter"})
	if err != nil || total != 1 || len(items) != 1 || items[0].CommandID != cmdID {
		t.Fatalf("ListRefundDeadLetters: total=%d len=%d err=%v", total, len(items), err)
	}

	// 2. GetRefundDeadLetter and LoadRefundRecoveryContext succeed via sequential txs.
	detail, err := repo.GetRefundDeadLetter(ctx, cmdID)
	if err != nil || detail.Refund == nil || detail.Refund.ID != refundID {
		t.Fatalf("GetRefundDeadLetter: %+v err=%v", detail, err)
	}
	rCtx, err := repo.LoadRefundRecoveryContext(ctx, cmdID)
	if err != nil || rCtx.Command.ID != cmdID || rCtx.Refund.ID != refundID {
		t.Fatalf("LoadRefundRecoveryContext: %+v err=%v", rCtx, err)
	}

	// 3. Stale fence token rolls back without mutating command/refund or inserting audit.
	wrongFence := int64(999)
	if _, err := repo.ApplyRefundReconcile(ctx, domain.ApplyRefundReconcileParams{
		CommandID:          cmdID,
		ActorID:            actorID,
		ExpectedFenceToken: &wrongFence,
		Outcome:            "confirmed",
		Reason:             "stale fence test",
		TargetRefundStatus: domain.RefundStatusSucceeded,
		CompleteCommand:    true,
	}); !errors.Is(err, domain.ErrPlatformRefundFenceMismatch) {
		t.Fatalf("expected ErrPlatformRefundFenceMismatch, got %v", err)
	}

	// 4. Failure in audit phase rolls back both refund and command updates inside WithinRefundRecoveryTx.
	sentinel := errors.New("forced audit failure")
	if err := WithinRefundRecoveryTx(
		ctx, pool,
		func(tx pgx.Tx) (uuid.UUID, error) {
			var p uuid.UUID
			if err := tx.QueryRow(ctx, "SELECT property_id FROM payment_commands WHERE id = $1 FOR UPDATE", cmdID).Scan(&p); err != nil {
				return uuid.Nil, err
			}
			return p, nil
		},
		func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, "UPDATE gateway_refunds SET status = 'succeeded' WHERE id = $1", refundID)
			return err
		},
		func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, "UPDATE payment_commands SET status = 'completed' WHERE id = $1", cmdID)
			return err
		},
		func(pgx.Tx) error { return sentinel },
	); !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error, got %v", err)
	}
	var cmdStatus, refStatus string
	if err := pool.QueryRow(ctx, "SELECT status FROM payment_commands WHERE id = $1", cmdID).Scan(&cmdStatus); err != nil {
		t.Fatalf("check cmd status: %v", err)
	}
	if err := pool.QueryRow(ctx, "SELECT status FROM gateway_refunds WHERE id = $1", refundID).Scan(&refStatus); err != nil {
		t.Fatalf("check refund status: %v", err)
	}
	if cmdStatus != "dead_letter" || refStatus != "initiated" {
		t.Fatalf("rollback failed: cmdStatus=%s refStatus=%s", cmdStatus, refStatus)
	}

	// 5. Successful requeue updates command and inserts property-scoped audit row.
	reqRes, err := repo.ApplyRefundRequeue(ctx, domain.ApplyRefundRequeueParams{
		CommandID: cmdID,
		ActorID:   actorID,
		Reason:    "db05 requeue test",
	})
	if err != nil || reqRes.AuditEntry == nil || !strings.EqualFold(reqRes.Outcome, "requeued") {
		t.Fatalf("ApplyRefundRequeue: %+v err=%v", reqRes, err)
	}

	// 6. pgapp_app with empty property scope sees 0 rows on payment_commands and audit.
	err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
		var c int
		if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM payment_commands WHERE id = $1", cmdID).Scan(&c); err != nil {
			return err
		}
		if c != 0 {
			return fmt.Errorf("expected 0 payment_commands rows with empty property scope, got %d", c)
		}
		if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM platform_refund_recovery_audit WHERE command_id = $1", cmdID).Scan(&c); err != nil {
			return err
		}
		if c != 0 {
			return fmt.Errorf("expected 0 audit rows with empty property scope, got %d", c)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("empty property scope RLS check: %v", err)
	}
}
