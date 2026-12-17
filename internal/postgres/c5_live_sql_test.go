package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestRescheduleCommandTx_LiveSQL(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 45*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	var pgVersion, dbName, dbUser string
	if err := pool.QueryRow(ctx, `SELECT version(), current_database(), current_user`).Scan(&pgVersion, &dbName, &dbUser); err != nil {
		t.Fatalf("query postgres metadata: %v", err)
	}
	t.Logf("live postgres metadata: db=%s user=%s version=%s", dbName, dbUser, pgVersion)

	propID := uuid.New()
	inviteCode := fmt.Sprintf("C5%s", uuid.New().String()[:6])
	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'C5 Command Prop', 'Addr', '+919999988881', 'c5cmd@upi', 'Owner', 'c5cmd@test.com', $2)`,
		propID, inviteCode,
	); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM properties WHERE id = $1`, propID) }()

	repo := NewPaymentCommandRepo(pool)

	insertCmd := func(t *testing.T, initialAttempts int) *domain.PaymentCommand {
		t.Helper()
		refundID := uuid.New()
		payload, _ := json.Marshal(domain.RefundDispatchPayload{
			PropertyID: propID,
			RefundID:   refundID,
		})
		cmd := &domain.PaymentCommand{
			CommandType:    domain.PaymentCommandRefundDispatch,
			PropertyID:     propID,
			SourceID:       refundID,
			Payload:        payload,
			IdempotencyKey: "c5_resched_" + refundID.String(),
			MaxAttempts:    5,
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin insert tx: %v", err)
		}
		defer tx.Rollback(ctx)
		if err := repo.InsertPaymentCommandTx(ctx, tx, cmd); err != nil {
			t.Fatalf("insert payment command: %v", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE payment_commands SET attempt_count = $2 WHERE id = $1`, cmd.ID, initialAttempts); err != nil {
			t.Fatalf("seed attempt_count: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit insert tx: %v", err)
		}
		return cmd
	}

	t.Run("valid claim and fencing token restores attempt_count and reschedules", func(t *testing.T) {
		seeded := insertCmd(t, 4)

		claimTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin claim tx: %v", err)
		}
		defer claimTx.Rollback(ctx)
		claimed, err := repo.LockAndClaimCommandTx(ctx, claimTx, seeded.ID, 2*time.Minute)
		if err != nil {
			t.Fatalf("claim command: %v", err)
		}
		if claimed == nil {
			t.Fatal("expected non-nil claimed command")
		}
		if claimed.AttemptCount != 5 {
			t.Fatalf("expected claim-time attempt_count=5, got %d", claimed.AttemptCount)
		}
		if err := claimTx.Commit(ctx); err != nil {
			t.Fatalf("commit claim tx: %v", err)
		}

		before := time.Now().UTC()
		reschedTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin reschedule tx: %v", err)
		}
		defer reschedTx.Rollback(ctx)
		if err := repo.RescheduleCommandTx(ctx, reschedTx, claimed, 30*time.Second); err != nil {
			t.Fatalf("RescheduleCommandTx failed: %v", err)
		}
		if err := reschedTx.Commit(ctx); err != nil {
			t.Fatalf("commit reschedule tx: %v", err)
		}

		var (
			dbStatus       string
			dbAttempts     int
			dbFenceToken   int64
			dbLockedUntil  *time.Time
			dbNextRetryAt  time.Time
		)
		if err := pool.QueryRow(ctx, `
			SELECT status, attempt_count, fence_token, locked_until, next_retry_at
			FROM payment_commands WHERE id = $1`, seeded.ID,
		).Scan(&dbStatus, &dbAttempts, &dbFenceToken, &dbLockedUntil, &dbNextRetryAt); err != nil {
			t.Fatalf("query rescheduled command: %v", err)
		}
		if domain.PaymentCommandStatus(dbStatus) != domain.PaymentCommandStatusPending {
			t.Fatalf("expected status %q, got %q", domain.PaymentCommandStatusPending, dbStatus)
		}
		if dbAttempts != 4 {
			t.Fatalf("expected attempt_count restored to 4, got %d", dbAttempts)
		}
		if dbFenceToken != claimed.FenceToken {
			t.Fatalf("expected fence_token %d unchanged, got %d", claimed.FenceToken, dbFenceToken)
		}
		if dbLockedUntil != nil {
			t.Fatalf("expected locked_until NULL, got %v", dbLockedUntil)
		}
		if !dbNextRetryAt.After(before) {
			t.Fatalf("expected future next_retry_at after %v, got %v", before, dbNextRetryAt)
		}
	})

	t.Run("stale fencing token from expired instance A is rejected without mutating instance B claim", func(t *testing.T) {
		seeded := insertCmd(t, 3)

		// Instance A claims command (attempt_count=4, fence_token=1)
		txA, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin txA: %v", err)
		}
		defer txA.Rollback(ctx)
		cmdA, err := repo.LockAndClaimCommandTx(ctx, txA, seeded.ID, 2*time.Minute)
		if err != nil || cmdA == nil {
			t.Fatalf("claim A failed: cmd=%v err=%v", cmdA, err)
		}
		if err := txA.Commit(ctx); err != nil {
			t.Fatalf("commit txA: %v", err)
		}

		// Simulate lease expiry so Instance B can claim
		if _, err := pool.Exec(ctx, `UPDATE payment_commands SET locked_until = now() - interval '10 seconds' WHERE id = $1`, seeded.ID); err != nil {
			t.Fatalf("expire lease: %v", err)
		}

		// Instance B claims command (attempt_count=5, fence_token=2)
		txB, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin txB: %v", err)
		}
		defer txB.Rollback(ctx)
		cmdB, err := repo.LockAndClaimCommandTx(ctx, txB, seeded.ID, 2*time.Minute)
		if err != nil || cmdB == nil {
			t.Fatalf("claim B failed: cmd=%v err=%v", cmdB, err)
		}
		if err := txB.Commit(ctx); err != nil {
			t.Fatalf("commit txB: %v", err)
		}

		// Stale Instance A attempts RescheduleCommandTx with cmdA (fence_token=1)
		staleTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin staleTx: %v", err)
		}
		defer staleTx.Rollback(ctx)
		err = repo.RescheduleCommandTx(ctx, staleTx, cmdA, 30*time.Second)
		if !errors.Is(err, domain.ErrPaymentCommandLeaseLost) {
			t.Fatalf("expected ErrPaymentCommandLeaseLost for stale fence token, got %v", err)
		}

		// Verify Instance B's row state was not mutated
		var (
			dbStatus     string
			dbAttempts   int
			dbFenceToken int64
			dbLocked     *time.Time
		)
		if err := pool.QueryRow(ctx, `
			SELECT status, attempt_count, fence_token, locked_until
			FROM payment_commands WHERE id = $1`, seeded.ID,
		).Scan(&dbStatus, &dbAttempts, &dbFenceToken, &dbLocked); err != nil {
			t.Fatalf("query command after stale reschedule: %v", err)
		}
		if domain.PaymentCommandStatus(dbStatus) != domain.PaymentCommandStatusProcessing || dbAttempts != cmdB.AttemptCount || dbFenceToken != cmdB.FenceToken || dbLocked == nil {
			t.Fatalf("stale reschedule mutated Instance B state: status=%s attempts=%d fence=%d locked=%v",
				dbStatus, dbAttempts, dbFenceToken, dbLocked)
		}
	})

	t.Run("expired lease with matching fence token is rejected without mutation", func(t *testing.T) {
		seeded := insertCmd(t, 2)

		claimTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin claimTx: %v", err)
		}
		defer claimTx.Rollback(ctx)
		claimed, err := repo.LockAndClaimCommandTx(ctx, claimTx, seeded.ID, 2*time.Minute)
		if err != nil || claimed == nil {
			t.Fatalf("claim failed: cmd=%v err=%v", claimed, err)
		}
		if err := claimTx.Commit(ctx); err != nil {
			t.Fatalf("commit claimTx: %v", err)
		}

		if _, err := pool.Exec(ctx, `UPDATE payment_commands SET locked_until = now() - interval '1 second' WHERE id = $1`, seeded.ID); err != nil {
			t.Fatalf("expire lease: %v", err)
		}

		reschedTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin reschedTx: %v", err)
		}
		defer reschedTx.Rollback(ctx)
		err = repo.RescheduleCommandTx(ctx, reschedTx, claimed, 30*time.Second)
		if !errors.Is(err, domain.ErrPaymentCommandLeaseLost) {
			t.Fatalf("expected ErrPaymentCommandLeaseLost for expired lease, got %v", err)
		}

		var dbStatus string
		var dbAttempts int
		if err := pool.QueryRow(ctx, `SELECT status, attempt_count FROM payment_commands WHERE id = $1`, seeded.ID).Scan(&dbStatus, &dbAttempts); err != nil {
			t.Fatalf("query command: %v", err)
		}
		if domain.PaymentCommandStatus(dbStatus) != domain.PaymentCommandStatusProcessing || dbAttempts != 3 {
			t.Fatalf("expected unmutated processing/3 after expired lease rejection, got %s/%d", dbStatus, dbAttempts)
		}
	})
}

func TestMarkRefundNeedsReviewIfInitiated_LiveSQL(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 45*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	var pgVersion, dbName, dbUser string
	if err := pool.QueryRow(ctx, `SELECT version(), current_database(), current_user`).Scan(&pgVersion, &dbName, &dbUser); err != nil {
		t.Fatalf("query postgres metadata: %v", err)
	}
	t.Logf("live postgres metadata: db=%s user=%s version=%s", dbName, dbUser, pgVersion)

	propID := uuid.New()
	inviteCode := fmt.Sprintf("R5%s", uuid.New().String()[:6])
	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'C5 Refund Prop', 'Addr', '+919999988882', 'c5ref@upi', 'Owner', 'c5ref@test.com', $2)`,
		propID, inviteCode,
	); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM properties WHERE id = $1`, propID) }()

	tenantID := uuid.New()
	tenantPhone := fmt.Sprintf("+91%010d", (time.Now().UnixNano()+77)%10000000000)
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, 'C5 Tenant', $3, '101', 10000, 1, 'active')`,
		tenantID, propID, tenantPhone,
	); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID) }()

	dueID := uuid.New()
	dueCode := "C5D" + uuid.New().String()[:5]
	if _, err := pool.Exec(ctx, `
		INSERT INTO dues (id, due_code, property_id, tenant_id, amount, original_amount, status, due_date, kind, period_start, period_end)
		VALUES ($1, $2, $3, $4, 10000, 10000, 'paid', CURRENT_DATE, 'rent', CURRENT_DATE, CURRENT_DATE + INTERVAL '1 month')`,
		dueID, dueCode, propID, tenantID,
	); err != nil {
		t.Fatalf("insert due: %v", err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM dues WHERE id = $1`, dueID) }()

	paymentID := uuid.New()
	cfPayID := "cf_c5_pay_" + uuid.New().String()[:8]
	if _, err := pool.Exec(ctx, `
		INSERT INTO payments (id, property_id, tenant_id, due_id, amount, provider, cf_payment_id, provider_payment_id, matched_by, is_unapplied, created_at)
		VALUES ($1, $2, $3, $4, 10000, 'cashfree', $5, $5, 'manual', false, NOW())`,
		paymentID, propID, tenantID, dueID, cfPayID,
	); err != nil {
		t.Fatalf("insert payment: %v", err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM payments WHERE id = $1`, paymentID) }()

	repo := NewPaymentRepo(pool)

	seedRefund := func(t *testing.T, status string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		ref := "rf_c5_" + uuid.New().String()[:10]
		if err := repo.CreateOrUpdateRefund(ctx, &domain.GatewayRefund{
			ID:              id,
			PaymentID:       paymentID,
			PropertyID:      propID,
			Provider:        "cashfree",
			RefundReference: &ref,
			AmountPaise:     2000,
			Status:          status,
			Source:          "owner",
			RawPayload:      []byte(`{"order_id":"order_c5_live"}`),
		}); err != nil {
			t.Fatalf("seed refund (%s): %v", status, err)
		}
		return id
	}

	readStatus := func(t *testing.T, id uuid.UUID) string {
		t.Helper()
		var st string
		if err := pool.QueryRow(ctx, `SELECT status FROM gateway_refunds WHERE id = $1`, id).Scan(&st); err != nil {
			t.Fatalf("read refund status: %v", err)
		}
		return st
	}

	t.Run("initiated transitions to needs_review and returns true", func(t *testing.T) {
		id := seedRefund(t, domain.RefundStatusInitiated)
		updated, err := repo.MarkRefundNeedsReviewIfInitiated(ctx, id)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !updated {
			t.Fatal("expected true for initiated refund")
		}
		if got := readStatus(t, id); got != domain.RefundStatusNeedsReview {
			t.Fatalf("expected %q, got %q", domain.RefundStatusNeedsReview, got)
		}
	})

	for _, st := range []string{domain.RefundStatusPending, domain.RefundStatusOnHold, domain.RefundStatusSucceeded} {
		st := st
		t.Run("non-initiated "+st+" returns false and stays "+st, func(t *testing.T) {
			id := seedRefund(t, st)
			updated, err := repo.MarkRefundNeedsReviewIfInitiated(ctx, id)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if updated {
				t.Fatalf("expected false for %s refund", st)
			}
			if got := readStatus(t, id); got != st {
				t.Fatalf("expected %q, got %q", st, got)
			}
		})
	}

	t.Run("nonexistent refund ID returns false without error", func(t *testing.T) {
		updated, err := repo.MarkRefundNeedsReviewIfInitiated(ctx, uuid.New())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if updated {
			t.Fatal("expected false for nonexistent refund ID")
		}
	})

	t.Run("database error propagates", func(t *testing.T) {
		canceledCtx, cancelFn := context.WithCancel(ctx)
		cancelFn()
		updated, err := repo.MarkRefundNeedsReviewIfInitiated(canceledCtx, uuid.New())
		if err == nil {
			t.Fatal("expected database error to propagate on cancelled context")
		}
		if updated {
			t.Fatal("expected false when database returns error")
		}
	})

	t.Run("concurrent webhook commit wins over stale poller needs_review", func(t *testing.T) {
		id := seedRefund(t, domain.RefundStatusInitiated)

		// Webhook transaction locks and updates the refund to pending without committing yet.
		webhookTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin webhookTx: %v", err)
		}
		defer webhookTx.Rollback(ctx)

		cfRefID := "cf_wh_live_" + uuid.New().String()[:8]
		if err := repo.WithTx(webhookTx).ReconcileRefundTransition(ctx, &domain.GatewayRefund{
			ID:         id,
			PaymentID:  paymentID,
			PropertyID: propID,
			CFRefundID: &cfRefID,
			Status:     domain.RefundStatusInitiated,
		}, domain.RefundStatusPending); err != nil {
			t.Fatalf("webhook ReconcileRefundTransition: %v", err)
		}

		// Launch stale poller in a separate goroutine; wait via pg_stat_activity + pg_blocking_pids
		// until PostgreSQL confirms the UPDATE is actively blocked on webhookTx's backend PID
		// before committing webhookTx.
		var webhookPID int32
		if err := webhookTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&webhookPID); err != nil {
			t.Fatalf("query webhook backend pid: %v", err)
		}

		type pollRes struct {
			updated bool
			err     error
		}
		pollerDone := make(chan pollRes, 1)
		go func() {
			upd, pErr := repo.MarkRefundNeedsReviewIfInitiated(ctx, id)
			pollerDone <- pollRes{updated: upd, err: pErr}
		}()

		deadline := time.Now().Add(5 * time.Second)
		blockedObserved := false
		for time.Now().Before(deadline) {
			var blockedCount int
			err := pool.QueryRow(ctx, `
				SELECT count(*)
				FROM pg_stat_activity
				WHERE datname = current_database()
				  AND pid <> pg_backend_pid()
				  AND state = 'active'
				  AND query LIKE '%UPDATE gateway_refunds%'
				  AND $1 = ANY(pg_blocking_pids(pid))`, webhookPID).Scan(&blockedCount)
			if err != nil {
				t.Fatalf("query pg_stat_activity for blocked poller: %v", err)
			}
			if blockedCount > 0 {
				blockedObserved = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !blockedObserved {
			t.Fatalf("expected poller UPDATE gateway_refunds to block on webhook backend pid %d before commit", webhookPID)
		}

		if err := webhookTx.Commit(ctx); err != nil {
			t.Fatalf("commit webhookTx: %v", err)
		}

		res := <-pollerDone
		if res.err != nil {
			t.Fatalf("stale poller MarkRefundNeedsReviewIfInitiated error: %v", res.err)
		}
		if res.updated {
			t.Fatal("expected stale poller conditional update to return false after concurrent webhook commit")
		}
		if got := readStatus(t, id); got != domain.RefundStatusPending {
			t.Fatalf("expected persisted status to remain %q, got %q", domain.RefundStatusPending, got)
		}
	})
}
