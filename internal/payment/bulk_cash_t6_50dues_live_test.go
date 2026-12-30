package payment

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func openT6LocalPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pool, err := postgres.NewPool(ctx, dsn)
	if err != nil {
		t.Fatalf("postgres.NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := postgres.Migrate(ctx, pool, "../../migrations"); err != nil {
		t.Fatalf("postgres.Migrate: %v", err)
	}
	return pool
}

func cleanupT6LocalFixtures(t *testing.T, pool *pgxpool.Pool, propIDs []uuid.UUID, userIDs []uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var dbName string
	if err := pool.QueryRow(ctx, `SELECT current_database()`).Scan(&dbName); err != nil {
		t.Fatalf("cleanup current_database: %v", err)
	}
	if dbName != "pg_test" && dbName != "pg_cashflow_test" {
		t.Fatalf("refusing cleanup on unexpected database %q", dbName)
	}
	var enabled string
	if err := pool.QueryRow(ctx, `SELECT tgenabled::text FROM pg_trigger WHERE tgname = 'trg_bulk_mark_paid_batches_lifecycle'`).Scan(&enabled); err != nil || enabled != "O" {
		t.Fatalf("pre-cleanup trigger state invalid: enabled=%q err=%v", enabled, err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("cleanup begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `ALTER TABLE public.bulk_mark_paid_batches DISABLE TRIGGER trg_bulk_mark_paid_batches_lifecycle`); err != nil {
		t.Fatalf("cleanup disable trigger: %v", err)
	}

	propArr := make([]string, len(propIDs))
	for i, id := range propIDs {
		propArr[i] = id.String()
	}
	userArr := make([]string, len(userIDs))
	for i, id := range userIDs {
		userArr[i] = id.String()
	}

	stmts := []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM public.notifications WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.otp_requests WHERE batch_id IN (SELECT id FROM public.bulk_mark_paid_batches WHERE property_id = ANY($1::uuid[]))`, []any{propArr}},
		{`DELETE FROM public.ledger_outbox_events WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.outbox_events WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.events WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.payment_allocations WHERE payment_id IN (SELECT id FROM public.payments WHERE property_id = ANY($1::uuid[]))`, []any{propArr}},
		{`DELETE FROM public.payments WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.bulk_mark_paid_batches WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.dues WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.tenants WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.users WHERE id = ANY($1::uuid[])`, []any{userArr}},
		{`DELETE FROM public.properties WHERE id = ANY($1::uuid[])`, []any{propArr}},
	}
	for _, s := range stmts {
		if _, err := tx.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("cleanup exec (%s): %v", s.sql, err)
		}
	}
	if _, err := tx.Exec(ctx, `ALTER TABLE public.bulk_mark_paid_batches ENABLE TRIGGER trg_bulk_mark_paid_batches_lifecycle`); err != nil {
		t.Fatalf("cleanup enable trigger: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("cleanup commit: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT tgenabled::text FROM pg_trigger WHERE tgname = 'trg_bulk_mark_paid_batches_lifecycle'`).Scan(&enabled); err != nil || enabled != "O" {
		t.Fatalf("post-cleanup trigger state invalid: enabled=%q err=%v", enabled, err)
	}
}

// TestBulkCashService_50Dues_FailureOn50thRollbackThenAtomicSuccess_LivePG
// covers Verification Matrix #1 (50 dues -> atomic single-tx success) and
// #12 (failure on payment 50 -> zero partial financial writes, OTP remains unused).
func TestBulkCashService_50Dues_FailureOn50thRollbackThenAtomicSuccess_LivePG(t *testing.T) {
	pool := openT6LocalPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	runSuffix := strings.ReplaceAll(uuid.New().String()[:8], "-", "")
	propID := uuid.New()
	ownerID := uuid.New()
	n := time.Now().UnixNano() % 1000000
	ownerPhone := fmt.Sprintf("+9161%08d", n%100000000)

	t.Cleanup(func() {
		cleanupT6LocalFixtures(t, pool, []uuid.UUID{propID}, []uuid.UUID{ownerID})
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO public.properties (id, name, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, $2, $3, 'owner50@upi', 'Owner50', $4, $5)`,
		propID, "Bulk50 "+runSuffix, ownerPhone, "o50_"+runSuffix+"@example.com", "B5"+runSuffix[:6]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.users (id, phone, role, property_id)
		VALUES ($1, $2, 'owner', $3)`,
		ownerID, ownerPhone, propID); err != nil {
		t.Fatalf("seed owner: %v", err)
	}

	// Seed 5 tenants x 10 rent dues each = 50 dues across multiple tenants.
	dueIDs := make([]string, 0, MaxBulkMarkPaidDues)
	var expectedTotal int64
	for ti := 0; ti < 5; ti++ {
		tenantID := uuid.New()
		tPhone := fmt.Sprintf("+9162%02d%06d", ti, (n+int64(ti)+1)%1000000)
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
			VALUES ($1, $2, $3, $4, $5, 100000, 5, 'active')`,
			tenantID, propID, fmt.Sprintf("Tenant-%d", ti), tPhone, fmt.Sprintf("R%d", ti+1)); err != nil {
			t.Fatalf("seed tenant %d: %v", ti, err)
		}
		for di := 0; di < 10; di++ {
			dueID := uuid.New()
			amt := int64(10000 + (ti*10+di)*100)
			expectedTotal += amt
			pStart := time.Date(2025, time.Month(di+1), 1, 0, 0, 0, 0, time.UTC)
			pEnd := pStart.AddDate(0, 1, -1)
			code := fmt.Sprintf("D%d%d%s", ti, di, runSuffix[:5])
			if _, err := pool.Exec(ctx, `
				INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
				VALUES ($1, $2, $3, 'rent', $4, $4, 'pending', $5, $6, $5, $7)`,
				dueID, propID, tenantID, amt, pStart, pEnd, code); err != nil {
				t.Fatalf("seed due %d/%d: %v", ti, di, err)
			}
			dueIDs = append(dueIDs, dueID.String())
		}
	}

	sms := &captureBulkSMS{}
	authSvc := auth.NewService(
		postgres.NewOTPRepo(pool),
		postgres.NewUserRepo(pool),
		postgres.NewTenantRepo(pool),
		postgres.NewPropertyRepo(pool),
		sms,
		"t6_50dues_jwt_secret",
		"t6_50dues_otp_secret",
	)
	svc := NewBulkCashService(BulkCashConfig{
		Pool:       pool,
		BulkRepo:   postgres.NewBulkMarkPaidRepo(pool),
		DueRepo:    postgres.NewDueRepo(pool),
		TenantRepo: postgres.NewTenantRepo(pool),
		PayRepo:    postgres.NewPaymentRepo(pool),
		EventRepo:  postgres.NewEventRepo(pool),
		OutboxRepo: postgres.NewOutboxRepo(pool),
		OTP:        authSvc,
	})

	// 1. Preview 50 dues
	prev, err := svc.Preview(ctx, BulkPreviewRequest{
		PropertyID:  propID,
		ActorUserID: ownerID,
		DueIDs:      dueIDs,
	})
	if err != nil {
		t.Fatalf("Preview(50 dues): %v", err)
	}
	if prev.EligibleCount != 50 || prev.ExpectedTotalPaise != expectedTotal {
		t.Fatalf("unexpected preview: eligible=%d total=%d want 50/%d", prev.EligibleCount, prev.ExpectedTotalPaise, expectedTotal)
	}

	// 2. Step-Up OTP
	if _, err := svc.StepUp(ctx, BulkStepUpRequest{
		PropertyID:  propID,
		ActorUserID: ownerID,
		ActorPhone:  ownerPhone,
		BatchRef:    prev.BatchRef,
		PayloadHash: prev.PayloadHash,
	}); err != nil {
		t.Fatalf("StepUp: %v", err)
	}
	otpCode := sms.latestOTP()
	if otpCode == "" {
		t.Fatalf("expected captured OTP")
	}

	// 3. Matrix #12: Inject failure right after all 50 payments are inserted inside Confirm tx
	injectedErr := errors.New("injected failure on payment 50")
	svc.beforeMarkConfirmedHook = func(tx pgx.Tx) error {
		var inTxPayments int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE property_id = $1 AND batch_ref = $2`, propID, prev.BatchRef).Scan(&inTxPayments); err != nil {
			return err
		}
		if inTxPayments != 50 {
			return fmt.Errorf("expected 50 in-tx payments before injected failure, got %d", inTxPayments)
		}
		return injectedErr
	}

	_, err = svc.Confirm(ctx, BulkConfirmRequest{
		PropertyID:     propID,
		ActorUserID:    ownerID,
		ActorPhone:     ownerPhone,
		BatchRef:       prev.BatchRef,
		OTP:            otpCode,
		Note:           "50-due rollback check",
		IdempotencyKey: "t6-50dues-idem-" + runSuffix,
	})
	if !errors.Is(err, injectedErr) {
		t.Fatalf("expected injected error, got %v", err)
	}

	// Verify ZERO partial financial writes and OTP still unused
	assertCount := func(query string, want int, label string) {
		t.Helper()
		var got int
		if err := pool.QueryRow(ctx, query, propID).Scan(&got); err != nil {
			t.Fatalf("count %s: %v", label, err)
		}
		if got != want {
			t.Fatalf("%s: got %d, want %d", label, got, want)
		}
	}
	assertCount(`SELECT COUNT(*) FROM public.payments WHERE property_id = $1`, 0, "payments after rollback")
	assertCount(`SELECT COUNT(*) FROM public.payment_allocations WHERE payment_id IN (SELECT id FROM public.payments WHERE property_id = $1)`, 0, "allocations after rollback")
	assertCount(`SELECT COUNT(*) FROM public.ledger_outbox_events WHERE property_id = $1`, 0, "ledger_outbox_events after rollback")
	assertCount(`SELECT COUNT(*) FROM public.events WHERE property_id = $1`, 0, "events after rollback")
	assertCount(`SELECT COUNT(*) FROM public.outbox_events WHERE property_id = $1`, 0, "outbox_events after rollback")
	assertCount(`SELECT COUNT(*) FROM public.dues WHERE property_id = $1 AND status = 'pending'`, 50, "pending dues after rollback")

	var batchStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM public.bulk_mark_paid_batches WHERE batch_ref = $1`, prev.BatchRef).Scan(&batchStatus); err != nil || batchStatus != "previewed" {
		t.Fatalf("batch status after rollback = %q (err=%v), want previewed", batchStatus, err)
	}
	var otpUsed bool
	if err := pool.QueryRow(ctx, `
		SELECT o.used FROM public.otp_requests o
		JOIN public.bulk_mark_paid_batches b ON b.id = o.batch_id
		WHERE b.batch_ref = $1`, prev.BatchRef).Scan(&otpUsed); err != nil || otpUsed {
		t.Fatalf("otp used after rollback = %v (err=%v), want false", otpUsed, err)
	}

	// 4. Matrix #1: Clear hook and retry with the exact same OTP -> 50 dues succeed atomically
	svc.beforeMarkConfirmedHook = nil
	res, err := svc.Confirm(ctx, BulkConfirmRequest{
		PropertyID:     propID,
		ActorUserID:    ownerID,
		ActorPhone:     ownerPhone,
		BatchRef:       prev.BatchRef,
		OTP:            otpCode,
		Note:           "50-due commit",
		IdempotencyKey: "t6-50dues-idem-" + runSuffix,
	})
	if err != nil {
		t.Fatalf("Confirm(50 dues): %v", err)
	}
	if res.SettledCount != 50 || res.TotalSettledPaise != expectedTotal || len(res.PaymentIDs) != 50 {
		t.Fatalf("unexpected 50-due confirm result: %+v", res)
	}

	var batchPayCnt int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE property_id = $1 AND batch_ref = $2`, propID, prev.BatchRef).Scan(&batchPayCnt); err != nil || batchPayCnt != 50 {
		t.Fatalf("payments with batch_ref=%s after commit: got %d (err=%v), want 50", prev.BatchRef, batchPayCnt, err)
	}
	assertCount(`SELECT COUNT(*) FROM public.payment_allocations WHERE payment_id IN (SELECT id FROM public.payments WHERE property_id = $1)`, 50, "allocations after commit")
	assertCount(`SELECT COUNT(*) FROM public.ledger_outbox_events WHERE property_id = $1`, 50, "ledger_outbox_events after commit")
	assertCount(`SELECT COUNT(*) FROM public.events WHERE property_id = $1`, 100, "events after commit (50 EvtCashPaymentRecorded + 50 EvtDuePaid*)")
	assertCount(`SELECT COUNT(*) FROM public.outbox_events WHERE property_id = $1`, 50, "outbox_events after commit")
	assertCount(`SELECT COUNT(*) FROM public.dues WHERE property_id = $1 AND status = 'paid'`, 50, "paid dues after commit")

	if err := pool.QueryRow(ctx, `SELECT status FROM public.bulk_mark_paid_batches WHERE batch_ref = $1`, prev.BatchRef).Scan(&batchStatus); err != nil || batchStatus != "confirmed" {
		t.Fatalf("batch status after commit = %q (err=%v), want confirmed", batchStatus, err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT o.used FROM public.otp_requests o
		JOIN public.bulk_mark_paid_batches b ON b.id = o.batch_id
		WHERE b.batch_ref = $1`, prev.BatchRef).Scan(&otpUsed); err != nil || !otpUsed {
		t.Fatalf("otp used after commit = %v (err=%v), want true", otpUsed, err)
	}

	var sumPay, sumAlloc int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(SUM(amount), 0) FROM public.payments WHERE property_id = $1`, propID).Scan(&sumPay); err != nil {
		t.Fatalf("sum payments: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COALESCE(SUM(amount_paise), 0) FROM public.payment_allocations WHERE payment_id IN (SELECT id FROM public.payments WHERE property_id = $1)`, propID).Scan(&sumAlloc); err != nil {
		t.Fatalf("sum allocations: %v", err)
	}
	if sumPay != expectedTotal || sumAlloc != sumPay {
		t.Fatalf("commit-time conservation mismatch: payments=%d allocations=%d expected=%d", sumPay, sumAlloc, expectedTotal)
	}
}
