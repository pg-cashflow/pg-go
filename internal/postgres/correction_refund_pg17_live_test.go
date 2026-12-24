package postgres

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type pg17Fixture struct {
	propID    uuid.UUID
	userID    uuid.UUID
	tenantID  uuid.UUID
	dueID     uuid.UUID
	paymentID uuid.UUID
}

func setupPG17CorrectionFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, provider string, amount int64) pg17Fixture {
	t.Helper()
	if err := Migrate(ctx, pool, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	propID := uuid.New()
	userID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	paymentID := uuid.New()

	inviteCode := "PG" + uuid.New().String()[:6]
	ownerPhone := fmt.Sprintf("+9191%08d", time.Now().UnixNano()%100000000)
	tenantPhone := fmt.Sprintf("+9192%08d", (time.Now().UnixNano()+77)%100000000)
	dueCode := "PGD" + uuid.New().String()[:6]

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'PG17 Barrier Prop', 'Addr', $2, 'pg17@upi', 'PG17 Owner', $3, $4)`,
		propID, ownerPhone, fmt.Sprintf("owner-%s@pg17.test", propID.String()[:8]), inviteCode,
	); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, email, role, property_id)
		VALUES ($1, $2, $3, 'owner', $4)`,
		userID, ownerPhone, fmt.Sprintf("u-%s@pg17.test", userID.String()[:8]), propID,
	); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, 'PG17 Tenant', $3, '101', $4, 1, 'active')`,
		tenantID, propID, tenantPhone, amount,
	); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO dues (id, due_code, property_id, tenant_id, kind, amount, original_amount, status, due_date, period_start, period_end)
		VALUES ($1, $2, $3, $4, 'rent', 0, $5, 'paid', CURRENT_DATE, CURRENT_DATE, CURRENT_DATE + INTERVAL '1 month')`,
		dueID, dueCode, propID, tenantID, amount,
	); err != nil {
		t.Fatalf("seed due: %v", err)
	}

	cfPayID := "cf_pg17_" + uuid.New().String()[:10]
	var provPayAt *time.Time
	if provider == "cashfree" {
		pt := time.Now().UTC().Add(-1 * time.Hour)
		provPayAt = &pt
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payments (id, property_id, tenant_id, due_id, amount, provider, cf_payment_id, provider_payment_id, matched_by, recorded_by, matched_at, provider_payment_at, is_unapplied)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $7, 'manual', $8, NOW(), $9, false)`,
		paymentID, propID, tenantID, dueID, amount, provider, cfPayID, userID, provPayAt,
	); err != nil {
		t.Fatalf("seed payment: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_allocations (payment_id, due_id, amount_paise, created_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (payment_id, due_id) DO NOTHING`,
		paymentID, dueID, amount,
	); err != nil {
		t.Fatalf("seed payment allocation: %v", err)
	}

	return pg17Fixture{
		propID:    propID,
		userID:    userID,
		tenantID:  tenantID,
		dueID:     dueID,
		paymentID: paymentID,
	}
}

func isPGDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

// runCorrectionTxPG17 executes the canonical Level 1 -> Level 2 -> Level 3 -> Level 4 -> Level 5
// financial correction flow in PostgreSQL.
func runCorrectionTxPG17(ctx context.Context, pool *pgxpool.Pool, f pg17Fixture, correctedAmount int64) error {
	return WithinMaintTx(ctx, pool, "pg17_test_correction", func(tx pgx.Tx) error {
		txPay := NewPaymentRepo(tx)
		txDue := NewDueRepo(tx)

		var dummy uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT id FROM tenants WHERE id = $1 FOR UPDATE`, f.tenantID).Scan(&dummy); err != nil {
			return err
		}
		dueIDs, err := txPay.ListDuesForPayment(ctx, f.paymentID)
		if err != nil {
			return err
		}
		if len(dueIDs) > 0 {
			if _, err := txDue.GetDuesByIDsForUpdate(ctx, dueIDs); err != nil {
				return err
			}
		}
		orig, err := txPay.GetByIDForUpdate(ctx, f.paymentID)
		if err != nil {
			return err
		}
		if _, err := txPay.ListAllocationsByPaymentForUpdate(ctx, orig.ID); err != nil {
			return err
		}
		if err := txPay.LockRefundsByPayment(ctx, orig.ID); err != nil {
			return err
		}

		if orig.Amount <= 0 || orig.Provider == "correction" {
			return errors.New("payment ineligible for correction")
		}
		hasCorr, err := txPay.HasCorrectionParticipation(ctx, orig.ID)
		if err != nil {
			return err
		}
		if hasCorr {
			return errors.New("payment already involved in financial correction")
		}
		refunded, reserved, err := txPay.GetPaymentRefundAggregates(ctx, orig.ID)
		if err != nil {
			return err
		}
		if refunded > 0 || reserved > 0 {
			return errors.New("payment has existing or reserved refund")
		}

		now := time.Now().UTC()
		rev := &domain.Payment{
			PropertyID: &f.propID,
			DueID:      f.dueID,
			TenantID:   f.tenantID,
			Amount:     -orig.Amount,
			MatchedBy:  domain.MatchedByManual,
			Provider:   "correction",
			RecordedBy: &f.userID,
			MatchedAt:  now,
		}
		if err := txPay.Create(ctx, rev); err != nil {
			return err
		}
		corrPay := &domain.Payment{
			PropertyID: &f.propID,
			DueID:      f.dueID,
			TenantID:   f.tenantID,
			Amount:     correctedAmount,
			MatchedBy:  domain.MatchedByManual,
			Provider:   "manual",
			RecordedBy: &f.userID,
			MatchedAt:  now,
		}
		if err := txPay.Create(ctx, corrPay); err != nil {
			return err
		}

		rem := orig.Amount - correctedAmount
		if rem < 0 {
			rem = 0
		}
		status := domain.DueStatusPaid
		if rem > 0 {
			status = domain.DueStatusPartial
		}
		if _, err := tx.Exec(ctx, `UPDATE dues SET amount = $2, status = $3, updated_at = NOW() WHERE id = $1`, f.dueID, rem, status); err != nil {
			return err
		}

		return txPay.RecordCorrection(ctx, &domain.FinancialCorrection{
			PropertyID:         f.propID,
			OriginalPaymentID:  orig.ID,
			ReversalPaymentID:  &rev.ID,
			CorrectedPaymentID: &corrPay.ID,
			Reason:             "PG17 barrier test correction",
			CorrectedBy:        f.userID,
			OccurredAt:         now,
		})
	})
}

// runRefundPrepTxPG17 executes the canonical Level 1 -> Level 2 -> Level 3 -> Level 4 -> Level 5
// refund reservation flow against PostgreSQL.
func runRefundPrepTxPG17(ctx context.Context, pool *pgxpool.Pool, f pg17Fixture, refundAmount int64) error {
	return WithinMaintTx(ctx, pool, "pg17_test_refund_prep", func(tx pgx.Tx) error {
		txPay := NewPaymentRepo(tx)

		var dummy uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT id FROM tenants WHERE id = $1 FOR UPDATE`, f.tenantID).Scan(&dummy); err != nil {
			return err
		}
		dueIDs, err := txPay.ListDuesForPayment(ctx, f.paymentID)
		if err != nil {
			return err
		}
		if len(dueIDs) > 0 {
			if _, err := tx.Exec(ctx, `SELECT id FROM dues WHERE id = ANY($1) ORDER BY due_date ASC, id ASC FOR UPDATE`, dueIDs); err != nil {
				return err
			}
		}
		p, err := txPay.GetByIDForUpdate(ctx, f.paymentID)
		if err != nil {
			return err
		}
		if _, err := txPay.ListAllocationsByPaymentForUpdate(ctx, p.ID); err != nil {
			return err
		}
		if err := txPay.LockRefundsByPayment(ctx, p.ID); err != nil {
			return err
		}

		hasCorr, err := txPay.HasCorrectionParticipation(ctx, p.ID)
		if err != nil {
			return err
		}
		if hasCorr {
			return errors.New("409 conflict: payment involved in financial correction")
		}
		if p.Amount <= 0 {
			return errors.New("400 bad request: non-positive payment")
		}
		refunded, err := txPay.GetPaymentRefundedPaise(ctx, p.ID)
		if err != nil {
			return err
		}
		if refundAmount > p.Amount-refunded {
			return errors.New("exceeds refundable balance")
		}

		rfRef := "rf_pg17_" + uuid.New().String()[:8]
		idem := "idem_pg17_" + uuid.NewString()
		rf := &domain.GatewayRefund{
			ID:              uuid.New(),
			PaymentID:       p.ID,
			PropertyID:      f.propID,
			Provider:        "cashfree",
			RefundReference: &rfRef,
			IdempotencyKey:  &idem,
			AmountPaise:     refundAmount,
			Status:          domain.RefundStatusInitiated,
			Source:          "owner",
			InitiatedBy:     &f.userID,
			Reason:          "PG17 refund barrier",
		}
		if err := txPay.CreateOrUpdateRefund(ctx, rf); err != nil {
			return err
		}
		return txPay.CreateRefundAllocation(ctx, &domain.RefundAllocation{
			RefundID:    rf.ID,
			DueID:       &f.dueID,
			AmountPaise: refundAmount,
		})
	})
}

// PG1: Concurrent CorrectPayment vs prepareRefundTx on same orig.ID -> serialize on
// tenant -> due -> payment; exactly one commits, the other rejects cleanly; zero deadlocks (40P01).
func TestPG1_ConcurrentCorrectionVsRefundReservation(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 60*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	f := setupPG17CorrectionFixture(t, ctx, pool, "cashfree", 100000)

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	var corrErr, refErr error

	go func() {
		defer wg.Done()
		<-start
		corrErr = runCorrectionTxPG17(ctx, pool, f, 90000)
	}()
	go func() {
		defer wg.Done()
		<-start
		refErr = runRefundPrepTxPG17(ctx, pool, f, 50000)
	}()
	close(start)
	wg.Wait()

	if isPGDeadlock(corrErr) || isPGDeadlock(refErr) {
		t.Fatalf("unexpected PG deadlock (40P01): corrErr=%v refErr=%v", corrErr, refErr)
	}
	if (corrErr == nil) == (refErr == nil) {
		t.Fatalf("expected exactly one winner, got corrErr=%v refErr=%v", corrErr, refErr)
	}

	var corrCount, refCount int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM financial_corrections WHERE original_payment_id = $1`, f.paymentID).Scan(&corrCount)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM gateway_refunds WHERE payment_id = $1`, f.paymentID).Scan(&refCount)
	if corrCount+refCount != 1 {
		t.Fatalf("expected mutually exclusive commit (corr=%d, ref=%d)", corrCount, refCount)
	}
}

// PG2: Concurrent double CorrectPayment on same orig.ID -> one commits; second fails cleanly
// via tx check or uq_financial_corrections_original; zero deadlocks.
func TestPG2_ConcurrentDoubleCorrection(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 60*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	f := setupPG17CorrectionFixture(t, ctx, pool, "manual", 100000)

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	errs := make([]error, 2)

	for i := 0; i < 2; i++ {
		idx := i
		go func() {
			defer wg.Done()
			<-start
			errs[idx] = runCorrectionTxPG17(ctx, pool, f, 80000)
		}()
	}
	close(start)
	wg.Wait()

	if isPGDeadlock(errs[0]) || isPGDeadlock(errs[1]) {
		t.Fatalf("unexpected PG deadlock (40P01): errs=%v", errs)
	}
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("expected exactly one correction commit, got errs=%v", errs)
	}

	var corrCount int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM financial_corrections WHERE original_payment_id = $1`, f.paymentID).Scan(&corrCount)
	if corrCount != 1 {
		t.Fatalf("expected 1 financial_corrections row, got %d", corrCount)
	}
}

// PG3: External refund webhook (succeeded) racing CorrectPayment on same orig.ID (both winners).
func TestPG3_ExternalRefundWebhookRacingCorrection(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 60*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	repo := NewPaymentRepo(pool).WithTxRole(DBRoleMaint)

	t.Run("correction commits first -> reconciliation writes open exception + 1 alert, skips due/ledger", func(t *testing.T) {
		f := setupPG17CorrectionFixture(t, ctx, pool, "cashfree", 100000)
		rfRef := "rf_pg3a_" + uuid.New().String()[:8]
		ref := &domain.GatewayRefund{
			ID:              uuid.New(),
			PaymentID:       f.paymentID,
			PropertyID:      f.propID,
			Provider:        "cashfree",
			RefundReference: &rfRef,
			AmountPaise:     100000,
			Status:          domain.RefundStatusPending,
			Source:          "system",
			Reason:          "PG3a",
		}
		if err := repo.CreateOrUpdateRefund(ctx, ref); err != nil {
			t.Fatalf("seed refund: %v", err)
		}

		if err := runCorrectionTxPG17(ctx, pool, f, 90000); err != nil {
			t.Fatalf("correction failed: %v", err)
		}
		if err := repo.ReconcileRefundTransition(ctx, ref, domain.RefundStatusSucceeded); err != nil {
			t.Fatalf("ReconcileRefundTransition failed: %v", err)
		}

		var excCount, alertCount, ledgerRefundCount int
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM payment_reconciliation_exceptions WHERE refund_id = $1 AND status = 'open'`, ref.ID).Scan(&excCount)
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM outbox_events WHERE property_id = $1 AND event_type = $2`, f.propID, string(domain.EvtReconcilingAlert)).Scan(&alertCount)
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM ledger_outbox_events WHERE source_id = $1 AND event_type = $2`, ref.ID, string(domain.LedgerOutboxRefund)).Scan(&ledgerRefundCount)
		if excCount != 1 || alertCount != 1 || ledgerRefundCount != 0 {
			t.Fatalf("expected exc=1 alert=1 ledgerRefund=0, got exc=%d alert=%d ledger=%d", excCount, alertCount, ledgerRefundCount)
		}

		var dueAmt int64
		var dueStatus string
		_ = pool.QueryRow(ctx, `SELECT amount, status FROM dues WHERE id = $1`, f.dueID).Scan(&dueAmt, &dueStatus)
		if dueAmt != 10000 || dueStatus != "partial" {
			t.Fatalf("expected due untouched by late refund (amount=10000, status=partial), got amount=%d status=%s", dueAmt, dueStatus)
		}
	})

	t.Run("reconciliation commits first -> correction rejects", func(t *testing.T) {
		f := setupPG17CorrectionFixture(t, ctx, pool, "cashfree", 100000)
		rfRef := "rf_pg3b_" + uuid.New().String()[:8]
		ref := &domain.GatewayRefund{
			ID:              uuid.New(),
			PaymentID:       f.paymentID,
			PropertyID:      f.propID,
			Provider:        "cashfree",
			RefundReference: &rfRef,
			AmountPaise:     100000,
			Status:          domain.RefundStatusPending,
			Source:          "system",
			Reason:          "PG3b",
		}
		if err := repo.CreateOrUpdateRefund(ctx, ref); err != nil {
			t.Fatalf("seed refund: %v", err)
		}
		if err := repo.ReconcileRefundTransition(ctx, ref, domain.RefundStatusSucceeded); err != nil {
			t.Fatalf("ReconcileRefundTransition failed: %v", err)
		}
		if err := runCorrectionTxPG17(ctx, pool, f, 90000); err == nil {
			t.Fatal("expected correction to reject after succeeded refund reconciliation")
		}
		var corrCount int
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM financial_corrections WHERE original_payment_id = $1`, f.paymentID).Scan(&corrCount)
		if corrCount != 0 {
			t.Fatalf("expected 0 financial_corrections rows, got %d", corrCount)
		}
	})
}

// PG4: Failure injected when inserting payment_reconciliation_exceptions rolls back entire
// ReconcileRefundTransition tx atomically; periodic reconciliation sweep recovers exception + alert.
func TestPG4_ExceptionInsertRollbackAndSweepRecovery(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 60*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	f := setupPG17CorrectionFixture(t, ctx, pool, "cashfree", 100000)
	if err := runCorrectionTxPG17(ctx, pool, f, 90000); err != nil {
		t.Fatalf("seed correction: %v", err)
	}

	repo := NewPaymentRepo(pool).WithTxRole(DBRoleMaint)
	rfRef := "rf_pg4_" + uuid.New().String()[:8]
	ref := &domain.GatewayRefund{
		ID:              uuid.New(),
		PaymentID:       f.paymentID,
		PropertyID:      f.propID,
		Provider:        "cashfree",
		RefundReference: &rfRef,
		AmountPaise:     100000,
		Status:          domain.RefundStatusPending,
		Source:          "system",
		Reason:          "PG4 fault injection",
	}
	if err := repo.CreateOrUpdateRefund(ctx, ref); err != nil {
		t.Fatalf("seed refund: %v", err)
	}

	// Inject a scoped BEFORE INSERT failure on payment_reconciliation_exceptions for this refund_id.
	fnName := fmt.Sprintf("pg4_fail_exc_%s", uuid.New().String()[:8])
	trgName := fmt.Sprintf("trg_pg4_fail_exc_%s", uuid.New().String()[:8])
	_, err := pool.Exec(ctx, fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION %s() RETURNS TRIGGER AS $$
		BEGIN
			IF NEW.refund_id = '%s'::uuid THEN
				RAISE EXCEPTION 'injected PG4 exception insert fault';
			END IF;
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;
		CREATE TRIGGER %s BEFORE INSERT ON payment_reconciliation_exceptions
		FOR EACH ROW EXECUTE FUNCTION %s();`, fnName, ref.ID.String(), trgName, fnName))
	if err != nil {
		t.Fatalf("install fault trigger: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON payment_reconciliation_exceptions; DROP FUNCTION IF EXISTS %s();`, trgName, fnName))
	})

	if err := repo.ReconcileRefundTransition(ctx, ref, domain.RefundStatusSucceeded); err == nil {
		t.Fatal("expected ReconcileRefundTransition to fail under injected exception insert fault")
	}

	// Verify atomic rollback: refund remains 'pending', 0 exceptions, 0 alerts.
	stored, err := repo.GetRefundByID(ctx, ref.ID)
	if err != nil || stored.Status != domain.RefundStatusPending {
		t.Fatalf("expected refund status rolled back to pending, got %q (err=%v)", stored.Status, err)
	}
	var excCount, alertCount int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM payment_reconciliation_exceptions WHERE refund_id = $1`, ref.ID).Scan(&excCount)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM outbox_events WHERE property_id = $1 AND event_type = $2`, f.propID, string(domain.EvtReconcilingAlert)).Scan(&alertCount)
	if excCount != 0 || alertCount != 0 {
		t.Fatalf("expected 0 exceptions and 0 alerts after rollback, got exc=%d alert=%d", excCount, alertCount)
	}

	// Remove fault trigger and simulate uncaptured succeeded refund -> sweep recovers exception + alert.
	if _, err := pool.Exec(ctx, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON payment_reconciliation_exceptions; DROP FUNCTION IF EXISTS %s();`, trgName, fnName)); err != nil {
		t.Fatalf("drop fault trigger: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE gateway_refunds SET status = 'succeeded', updated_at = NOW() WHERE id = $1`, ref.ID); err != nil {
		t.Fatalf("force succeeded refund for sweep recovery test: %v", err)
	}

	created, err := repo.ReconcileUncapturedRefundCorrectionExceptions(ctx, 50)
	if err != nil || created < 1 {
		t.Fatalf("expected sweep to recover >= 1 exception, got created=%d err=%v", created, err)
	}
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM payment_reconciliation_exceptions WHERE refund_id = $1 AND status = 'open'`, ref.ID).Scan(&excCount)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM outbox_events WHERE property_id = $1 AND event_type = $2`, f.propID, string(domain.EvtReconcilingAlert)).Scan(&alertCount)
	if excCount != 1 || alertCount != 1 {
		t.Fatalf("expected sweep recovery exc=1 alert=1, got exc=%d alert=%d", excCount, alertCount)
	}
}

// PG5: Concurrent refund (prepareRefundTx) and correction (CorrectPayment) targeting a
// corrected replacement payment (corrected_payment_id) -> both blocked under INV-A.
func TestPG5_ConcurrentOpsOnCorrectedReplacementPayment(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 60*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	f := setupPG17CorrectionFixture(t, ctx, pool, "cashfree", 100000)
	if err := runCorrectionTxPG17(ctx, pool, f, 90000); err != nil {
		t.Fatalf("seed correction: %v", err)
	}

	var correctedPayID uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT corrected_payment_id FROM financial_corrections WHERE original_payment_id = $1`, f.paymentID).Scan(&correctedPayID); err != nil {
		t.Fatalf("fetch corrected_payment_id: %v", err)
	}

	targetFixture := f
	targetFixture.paymentID = correctedPayID

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	var corrErr, refErr error

	go func() {
		defer wg.Done()
		<-start
		corrErr = runCorrectionTxPG17(ctx, pool, targetFixture, 85000)
	}()
	go func() {
		defer wg.Done()
		<-start
		refErr = runRefundPrepTxPG17(ctx, pool, targetFixture, 50000)
	}()
	close(start)
	wg.Wait()

	if isPGDeadlock(corrErr) || isPGDeadlock(refErr) {
		t.Fatalf("unexpected PG deadlock (40P01): corrErr=%v refErr=%v", corrErr, refErr)
	}
	if corrErr == nil || refErr == nil {
		t.Fatalf("expected both correction and refund on corrected_payment_id to be blocked, got corrErr=%v refErr=%v", corrErr, refErr)
	}

	var totalCorrs, totalRefunds int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM financial_corrections WHERE original_payment_id = $1`, correctedPayID).Scan(&totalCorrs)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM gateway_refunds WHERE payment_id = $1`, correctedPayID).Scan(&totalRefunds)
	if totalCorrs != 0 || totalRefunds != 0 {
		t.Fatalf("expected zero conflicting mutations on corrected_payment_id, got corrs=%d refunds=%d", totalCorrs, totalRefunds)
	}
}

// PG6: Late succeeded webhook followed by repeated ReconcileRefundTransition after exception
// already exists -> 1 succeeded refund, 1 exception, 1 alert, zero duplicate ledger_outbox_events.
func TestPG6_RepeatedLateSuccessReconciliationIdempotent(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 60*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	f := setupPG17CorrectionFixture(t, ctx, pool, "cashfree", 100000)
	if err := runCorrectionTxPG17(ctx, pool, f, 90000); err != nil {
		t.Fatalf("seed correction: %v", err)
	}

	repo := NewPaymentRepo(pool).WithTxRole(DBRoleMaint)
	rfRef := "rf_pg6_" + uuid.New().String()[:8]
	ref := &domain.GatewayRefund{
		ID:              uuid.New(),
		PaymentID:       f.paymentID,
		PropertyID:      f.propID,
		Provider:        "cashfree",
		RefundReference: &rfRef,
		AmountPaise:     100000,
		Status:          domain.RefundStatusPending,
		Source:          "system",
		Reason:          "PG6 repeat",
	}
	if err := repo.CreateOrUpdateRefund(ctx, ref); err != nil {
		t.Fatalf("seed refund: %v", err)
	}

	if err := repo.ReconcileRefundTransition(ctx, ref, domain.RefundStatusSucceeded); err != nil {
		t.Fatalf("first reconcile failed: %v", err)
	}

	// Repeat concurrently after exception already exists.
	var errCount atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			cp := *ref
			if err := repo.ReconcileRefundTransition(ctx, &cp, domain.RefundStatusSucceeded); err != nil {
				errCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if errCount.Load() != 0 {
		t.Fatalf("expected all repeated reconciliations to succeed idempotently, got %d errors", errCount.Load())
	}

	var refCount, excCount, alertCount, ledgerRefundCount int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM gateway_refunds WHERE id = $1 AND status = 'succeeded'`, ref.ID).Scan(&refCount)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM payment_reconciliation_exceptions WHERE refund_id = $1`, ref.ID).Scan(&excCount)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM outbox_events WHERE property_id = $1 AND event_type = $2`, f.propID, string(domain.EvtReconcilingAlert)).Scan(&alertCount)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM ledger_outbox_events WHERE source_id = $1 AND event_type = $2`, ref.ID, string(domain.LedgerOutboxRefund)).Scan(&ledgerRefundCount)
	if refCount != 1 || excCount != 1 || alertCount != 1 || ledgerRefundCount != 0 {
		t.Fatalf("PG6 invariant failed: ref=%d exc=%d alert=%d ledgerRefund=%d", refCount, excCount, alertCount, ledgerRefundCount)
	}
}
