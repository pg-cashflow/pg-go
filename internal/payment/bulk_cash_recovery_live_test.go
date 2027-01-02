package payment_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/finance"
	"github.com/pg-cashflow/pg-go/internal/notification"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

type spyRecoverySMS struct {
	mu      sync.Mutex
	lastOTP string
}

func (s *spyRecoverySMS) Send(_ context.Context, _ string, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := 0; i+6 <= len(message); i++ {
		ok := true
		for j := 0; j < 6; j++ {
			if message[i+j] < '0' || message[i+j] > '9' {
				ok = false
				break
			}
		}
		if ok {
			s.lastOTP = message[i : i+6]
			break
		}
	}
	return nil
}

func (s *spyRecoverySMS) latestOTP() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastOTP
}

type spyLedgerMirrorer struct {
	targetPropertyID   uuid.UUID
	paymentMirrorCalls atomic.Int32
}

func (m *spyLedgerMirrorer) MirrorDepartureSettlement(context.Context, uuid.UUID, uuid.UUID, int64, int64, int64, int64, int64, int64, time.Time) error {
	return nil
}

func (m *spyLedgerMirrorer) MirrorPaymentAllocations(_ context.Context, propertyID uuid.UUID, _ *domain.Payment, _ []finance.PaymentAllocationItem, _ int64) error {
	if m.targetPropertyID == uuid.Nil || propertyID == m.targetPropertyID {
		m.paymentMirrorCalls.Add(1)
	}
	return nil
}

func (m *spyLedgerMirrorer) MirrorUnappliedPayment(context.Context, uuid.UUID, uuid.UUID, int64, time.Time) error {
	return nil
}

func (m *spyLedgerMirrorer) MirrorDepositSettlement(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, int64, int64, int64, string, time.Time) error {
	return nil
}

func (m *spyLedgerMirrorer) MirrorRefund(context.Context, uuid.UUID, uuid.UUID, int64, bool, domain.DueKind, time.Time) error {
	return nil
}

func (m *spyLedgerMirrorer) MirrorRefundAllocations(context.Context, uuid.UUID, uuid.UUID, []finance.RefundAllocationItem, time.Time) error {
	return nil
}

func (m *spyLedgerMirrorer) MirrorRewardRedeem(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, int, int64) error {
	return nil
}

func (m *spyLedgerMirrorer) MirrorPaymentCorrection(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, int64, time.Time) error {
	return nil
}

func (m *spyLedgerMirrorer) MirrorPayoutReversed(context.Context, uuid.UUID, uuid.UUID, int64, time.Time) error {
	return nil
}

func (m *spyLedgerMirrorer) MirrorPayoutSettled(context.Context, uuid.UUID, uuid.UUID, int64, time.Time) error {
	return nil
}

func (m *spyLedgerMirrorer) MirrorCashRefundDisbursed(context.Context, uuid.UUID, uuid.UUID, int64, time.Time) error {
	return nil
}

// TestBulkCashService_PostCommitCrashDispatcherRecoveryAndReplicaReplay_LivePG
// exercises the exact HA crash-recovery scenario on disposable PostgreSQL 17.4:
// 1. Replica A commits the bulk payment and terminates before fireSettle runs.
// 2. Replica B receives a retry with the same Idempotency-Key -> replays stored result, 0 duplicate payments.
// 3. Real finance.LedgerOutboxWorker restarts and processes pending ledger_outbox_events;
//    a second ProcessBatch pass processes 0 additional events (zero duplicate mirroring).
// 4. Real notification.Dispatcher restarts and dispatches pending outbox_events into notifications;
//    a second restarted dispatcher pass creates 0 duplicate notifications.
func TestBulkCashService_PostCommitCrashDispatcherRecoveryAndReplicaReplay_LivePG(t *testing.T) {
	dsn := testutil.RequireValidatedDB(t, 5*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	if err := postgres.Migrate(ctx, pool, "../../migrations"); err != nil {
		pool.Close()
		t.Fatalf("migrate: %v", err)
	}

	// Verify migrated pgapp_app and pgapp_maint roles exist with least-privilege attributes and are settable (strictly read-only; never grant privileges or memberships here).
	for _, roleName := range []string{"pgapp_app", "pgapp_maint"} {
		var rolSuper, rolBypassRLS, canSet bool
		if err := pool.QueryRow(ctx, `
			SELECT rolsuper, rolbypassrls, pg_has_role(current_user, $1, 'SET')
			FROM pg_roles WHERE rolname = $1
		`, roleName).Scan(&rolSuper, &rolBypassRLS, &canSet); err != nil {
			pool.Close()
			t.Fatalf("required migrated role %s missing or unreadable (run migrations first): %v", roleName, err)
		}
		if rolSuper || rolBypassRLS {
			pool.Close()
			t.Fatalf("role %s must be NOSUPERUSER NOBYPASSRLS (rolsuper=%v, rolbypassrls=%v)", roleName, rolSuper, rolBypassRLS)
		}
		if !canSet {
			pool.Close()
			t.Fatalf("current_user cannot SET ROLE %s; check test connection privileges", roleName)
		}
	}

	propID := uuid.New()
	ownerID := uuid.New()
	t1 := uuid.New()
	t2 := uuid.New()
	d1 := uuid.New()
	d2 := uuid.New()
	seq := 10000000 + int(time.Now().UnixNano()%80000000)
	ownerPhone := fmt.Sprintf("+9171%08d", seq)
	t1Phone := fmt.Sprintf("+9172%08d", seq)
	t2Phone := fmt.Sprintf("+9173%08d", seq)

	// Safeguarded transactional cleanup scoped strictly to propID; pool closes after cleanup.
	t.Cleanup(func() {
		defer pool.Close()
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanCancel()

		tx, err := pool.Begin(cleanCtx)
		if err != nil {
			t.Errorf("cleanup begin tx: %v", err)
			return
		}
		defer func() { _ = tx.Rollback(cleanCtx) }()

		var dbName, trigBefore string
		if err := tx.QueryRow(cleanCtx, `
			SELECT current_database(), t.tgenabled::text
			FROM pg_trigger t
			JOIN pg_class c ON c.oid = t.tgrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = 'bulk_mark_paid_batches' AND t.tgname = 'trg_bulk_mark_paid_batches_lifecycle'
		`).Scan(&dbName, &trigBefore); err != nil {
			t.Errorf("cleanup inspect db/trigger: %v", err)
			return
		}
		if dbName != "pg_test" && dbName != "pg_cashflow_test" {
			t.Errorf("cleanup refused on non-test database %q", dbName)
			return
		}
		if trigBefore != "O" {
			t.Errorf("expected lifecycle trigger enabled ('O') before cleanup, got %q", trigBefore)
			return
		}

		if _, err := tx.Exec(cleanCtx, `ALTER TABLE public.bulk_mark_paid_batches DISABLE TRIGGER trg_bulk_mark_paid_batches_lifecycle`); err != nil {
			t.Errorf("cleanup disable lifecycle trigger: %v", err)
			return
		}
		for _, stmt := range []string{
			`DELETE FROM public.notifications WHERE property_id = $1`,
			`DELETE FROM public.otp_requests WHERE batch_id IN (SELECT id FROM public.bulk_mark_paid_batches WHERE property_id = $1)`,
			`DELETE FROM public.ledger_outbox_events WHERE property_id = $1`,
			`DELETE FROM public.outbox_events WHERE property_id = $1`,
			`DELETE FROM public.events WHERE property_id = $1`,
			`DELETE FROM public.payment_allocations WHERE payment_id IN (SELECT id FROM public.payments WHERE property_id = $1)`,
			`DELETE FROM public.payments WHERE property_id = $1`,
			`DELETE FROM public.bulk_mark_paid_batches WHERE property_id = $1`,
			`DELETE FROM public.dues WHERE property_id = $1`,
			`DELETE FROM public.tenants WHERE property_id = $1`,
			`DELETE FROM public.users WHERE property_id = $1`,
			`DELETE FROM public.properties WHERE id = $1`,
		} {
			if _, err := tx.Exec(cleanCtx, stmt, propID); err != nil {
				t.Errorf("cleanup exec %q: %v", stmt, err)
				return
			}
		}
		if _, err := tx.Exec(cleanCtx, `ALTER TABLE public.bulk_mark_paid_batches ENABLE TRIGGER trg_bulk_mark_paid_batches_lifecycle`); err != nil {
			t.Errorf("cleanup enable lifecycle trigger: %v", err)
			return
		}
		if err := tx.Commit(cleanCtx); err != nil {
			t.Errorf("cleanup commit: %v", err)
			return
		}
		var trigAfter string
		if err := pool.QueryRow(cleanCtx, `
			SELECT t.tgenabled::text
			FROM pg_trigger t
			JOIN pg_class c ON c.oid = t.tgrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = 'bulk_mark_paid_batches' AND t.tgname = 'trg_bulk_mark_paid_batches_lifecycle'
		`).Scan(&trigAfter); err != nil || trigAfter != "O" {
			t.Errorf("post-commit lifecycle trigger state = %q (err=%v), want 'O'", trigAfter, err)
		}
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO public.properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'T4 Recovery Prop', 'Addr', $2, 'rec@upi', 'Rec Owner', 'rec@test.com', $3)
	`, propID, ownerPhone, "RC"+propID.String()[:6]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO public.users (id, phone, role, property_id) VALUES ($1, $2, 'owner', $3)`, ownerID, ownerPhone, propID); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	for idx, pair := range []struct {
		tid   uuid.UUID
		phone string
		did   uuid.UUID
		amt   int64
	}{
		{t1, t1Phone, d1, 1500000},
		{t2, t2Phone, d2, 1200000},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO public.tenants (id, property_id, name, phone, rent_amount, status) VALUES ($1, $2, $3, $4, $5, 'active')`, pair.tid, propID, fmt.Sprintf("Rec-Tenant-%d", idx), pair.phone, pair.amt); err != nil {
			t.Fatalf("seed tenant %d: %v", idx, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status)
			VALUES ($1, $2, $3, $4, 'rent', $5, $5, '2026-12-01', '2026-12-31', '2026-12-05', 'pending')
		`, pair.did, propID, pair.tid, fmt.Sprintf("R%d%s", idx, pair.did.String()[:6]), pair.amt); err != nil {
			t.Fatalf("seed due %d: %v", idx, err)
		}
	}

	smsSpy := &spyRecoverySMS{}
	otpRepo := postgres.NewOTPRepo(pool)
	userRepo := postgres.NewUserRepo(pool)
	propRepo := postgres.NewPropertyRepo(pool)
	authSvc := auth.NewService(otpRepo, userRepo, nil, propRepo, smsSpy, "test-jwt-secret-32-bytes-minimum!!", "test-otp-secret-32-bytes-minimum!!")

	newReplica := func() *payment.BulkCashService {
		return payment.NewBulkCashService(payment.BulkCashConfig{
			Pool:       pool,
			BulkRepo:   postgres.NewBulkMarkPaidRepo(pool),
			DueRepo:    postgres.NewDueRepo(pool),
			TenantRepo: postgres.NewTenantRepo(pool),
			PayRepo:    postgres.NewPaymentRepo(pool),
			EventRepo:  postgres.NewEventRepo(pool),
			OutboxRepo: postgres.NewOutboxRepo(pool),
			OTP:        authSvc,
		})
	}

	// 1. Replica A commits the bulk payment and simulates crash before fireSettle (onSettle == nil)
	replicaA := newReplica()
	prev, err := replicaA.Preview(ctx, payment.BulkPreviewRequest{
		PropertyID:  propID,
		ActorUserID: ownerID,
		DueIDs:      []string{d1.String(), d2.String()},
	})
	if err != nil {
		t.Fatalf("Replica A Preview: %v", err)
	}
	if _, err := replicaA.StepUp(ctx, payment.BulkStepUpRequest{
		PropertyID:  propID,
		ActorUserID: ownerID,
		ActorPhone:  ownerPhone,
		BatchRef:    prev.BatchRef,
		PayloadHash: prev.PayloadHash,
	}); err != nil {
		t.Fatalf("Replica A StepUp: %v", err)
	}
	otpCode := smsSpy.latestOTP()
	idemKey := "idem_rec_" + uuid.NewString()[:8]

	committed, err := replicaA.Confirm(ctx, payment.BulkConfirmRequest{
		PropertyID:     propID,
		ActorUserID:    ownerID,
		ActorPhone:     ownerPhone,
		BatchRef:       prev.BatchRef,
		OTP:            otpCode,
		Note:           "crash before callback",
		IdempotencyKey: idemKey,
	})
	if err != nil {
		t.Fatalf("Replica A Confirm: %v", err)
	}
	if committed.SettledCount != 2 || committed.TotalSettledPaise != 2700000 {
		t.Fatalf("unexpected Replica A Confirm result: %+v", committed)
	}

	// 2. Replica B receives retry with same Idempotency-Key -> replays stored response, 0 duplicate payments
	replicaB := newReplica()
	replayed, err := replicaB.Confirm(ctx, payment.BulkConfirmRequest{
		PropertyID:     propID,
		ActorUserID:    ownerID,
		ActorPhone:     ownerPhone,
		BatchRef:       prev.BatchRef,
		OTP:            "000000", // OTP already consumed; replay must succeed pre-OTP
		Note:           "crash before callback",
		IdempotencyKey: idemKey,
	})
	if err != nil {
		t.Fatalf("Replica B replay Confirm: %v", err)
	}
	if replayed.SettledCount != committed.SettledCount || replayed.TotalSettledPaise != committed.TotalSettledPaise || replayed.BatchRef != committed.BatchRef {
		t.Fatalf("Replica B replay mismatch: got %+v want %+v", replayed, committed)
	}
	var payCnt int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE property_id = $1`, propID).Scan(&payCnt); err != nil || payCnt != 2 {
		t.Fatalf("expected exactly 2 payments after Replica B replay, got %d (err=%v)", payCnt, err)
	}

	// 3. Durable LedgerOutboxWorker recovery + idempotent repeat dispatch (scoped to propID)
	mirrorer := &spyLedgerMirrorer{targetPropertyID: propID}
	ledgerWorker := finance.NewLedgerOutboxWorker(pool, postgres.NewLedgerOutboxRepo(pool), mirrorer)
	rows, err := pool.Query(ctx, `
		SELECT id FROM public.ledger_outbox_events
		WHERE property_id = $1 AND processed_at IS NULL AND failed_at IS NULL
		ORDER BY id ASC`, propID)
	if err != nil {
		t.Fatalf("query target ledger_outbox_events: %v", err)
	}
	var targetIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatalf("scan ledger_outbox_events id: %v", err)
		}
		targetIDs = append(targetIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate ledger_outbox_events ids: %v", err)
	}
	rows.Close()
	if len(targetIDs) != 2 {
		t.Fatalf("expected exactly 2 pending ledger_outbox_events for property %s, got %d", propID, len(targetIDs))
	}
	for _, id := range targetIDs {
		if err := ledgerWorker.ProcessSingleEvent(ctx, id); err != nil {
			t.Fatalf("LedgerOutboxWorker.ProcessSingleEvent(%d): %v", id, err)
		}
	}
	if mirrorer.paymentMirrorCalls.Load() != 2 {
		t.Fatalf("expected 2 ledger outbox events mirrored on recovery pass 1 for property %s, mirrorCalls=%d", propID, mirrorer.paymentMirrorCalls.Load())
	}
	var remainingLedger int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.ledger_outbox_events WHERE property_id = $1 AND processed_at IS NULL AND failed_at IS NULL`, propID).Scan(&remainingLedger); err != nil || remainingLedger != 0 {
		t.Fatalf("expected 0 unprocessed ledger_outbox_events after pass 1, got %d (err=%v)", remainingLedger, err)
	}

	// Repeated dispatch pass on target property MUST NOT duplicate mirroring
	var replayPending int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.ledger_outbox_events WHERE property_id = $1 AND processed_at IS NULL AND failed_at IS NULL`, propID).Scan(&replayPending); err != nil || replayPending != 0 {
		t.Fatalf("expected 0 pending ledger_outbox_events on replay pass 2, got %d (err=%v)", replayPending, err)
	}
	for _, id := range targetIDs {
		_ = ledgerWorker.ProcessSingleEvent(ctx, id)
	}
	if mirrorer.paymentMirrorCalls.Load() != 2 {
		t.Fatalf("repeated LedgerOutboxWorker pass duplicated work: mirrorCalls=%d", mirrorer.paymentMirrorCalls.Load())
	}

	// 4. Durable notification.Dispatcher recovery + restarted repeat pass (0 duplicates)
	silentLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dispCfg := notification.DispatcherConfig{
		BatchSize:    50,
		PollInterval: 10 * time.Millisecond,
		IdleInterval: 20 * time.Millisecond,
		MaxRetries:   3,
	}
	compositeRepo := &notification.CompositeRepo{
		OutboxRepo: postgres.NewOutboxRepo(pool),
		NotifRepo:  postgres.NewNotificationRepo(pool),
	}
	resolver := notification.NewResolver(userRepo)

	dispCtx1, cancelDisp1 := context.WithCancel(ctx)
	disp1 := notification.NewDispatcher(pool, compositeRepo, resolver, dispCfg, silentLogger)
	disp1Done := make(chan struct{})
	go func() {
		defer close(disp1Done)
		disp1.Run(dispCtx1)
	}()

	// Wait up to 3s for both bulk_due_paid outbox_events to be dispatched
	deadline := time.Now().Add(3 * time.Second)
	var dispatchedNotif int
	for time.Now().Before(deadline) {
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.outbox_events WHERE property_id = $1 AND dispatched_at IS NOT NULL AND dedup_key LIKE 'bulk_due_paid:%'`, propID).Scan(&dispatchedNotif)
		if dispatchedNotif == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancelDisp1()
	<-disp1Done
	if dispatchedNotif != 2 {
		t.Fatalf("expected 2 bulk_due_paid outbox_events dispatched by notification.Dispatcher, got %d", dispatchedNotif)
	}

	var notifCountAfterPass1 int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.notifications WHERE property_id = $1 AND type = 'due_paid'`, propID).Scan(&notifCountAfterPass1); err != nil || notifCountAfterPass1 != 2 {
		t.Fatalf("expected 2 due_paid notifications after dispatcher recovery, got %d (err=%v)", notifCountAfterPass1, err)
	}

	// Restart a fresh notification.Dispatcher and confirm repeated run creates 0 duplicate notifications
	dispCtx2, cancelDisp2 := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancelDisp2()
	disp2 := notification.NewDispatcher(pool, compositeRepo, resolver, dispCfg, silentLogger)
	disp2.Run(dispCtx2)

	var notifCountAfterPass2 int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.notifications WHERE property_id = $1 AND type = 'due_paid'`, propID).Scan(&notifCountAfterPass2); err != nil || notifCountAfterPass2 != notifCountAfterPass1 {
		t.Fatalf("restarted notification.Dispatcher duplicated notifications: pass1=%d pass2=%d (err=%v)", notifCountAfterPass1, notifCountAfterPass2, err)
	}
}
