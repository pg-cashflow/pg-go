package payment

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

type captureBulkSMS struct {
	mu       sync.Mutex
	messages []string
	lastOTP  string
}

func (c *captureBulkSMS) Send(_ context.Context, _ string, message string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.messages = append(c.messages, message)
	// Extract 6-digit OTP from message
	for i := 0; i+6 <= len(message); i++ {
		allDigits := true
		for j := 0; j < 6; j++ {
			if message[i+j] < '0' || message[i+j] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			c.lastOTP = message[i : i+6]
			break
		}
	}
	return nil
}

func (c *captureBulkSMS) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.messages)
}

func (c *captureBulkSMS) latestOTP() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastOTP
}

func setupT4LiveEnv(t *testing.T) (context.Context, *pgxpool.Pool, *BulkCashService, *captureBulkSMS, func(tag string) (uuid.UUID, uuid.UUID, string, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID)) {
	t.Helper()
	dsn := testutil.RequireValidatedDB(t, 5*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	if err := postgres.Migrate(ctx, pool, "../../migrations"); err != nil {
		pool.Close()
		t.Fatalf("migrate: %v", err)
	}

	// Verify migrated pgapp_app role exists with least-privilege attributes and is settable (strictly read-only; never grant privileges or memberships here).
	var rolSuper, rolBypassRLS, canSet bool
	if err := pool.QueryRow(ctx, `
		SELECT rolsuper, rolbypassrls, pg_has_role(current_user, 'pgapp_app', 'SET')
		FROM pg_roles WHERE rolname = 'pgapp_app'
	`).Scan(&rolSuper, &rolBypassRLS, &canSet); err != nil {
		pool.Close()
		t.Fatalf("required migrated role pgapp_app missing or unreadable (run migrations first): %v", err)
	}
	if rolSuper || rolBypassRLS {
		pool.Close()
		t.Fatalf("role pgapp_app must be NOSUPERUSER NOBYPASSRLS (rolsuper=%v, rolbypassrls=%v)", rolSuper, rolBypassRLS)
	}
	if !canSet {
		pool.Close()
		t.Fatalf("current_user cannot SET ROLE pgapp_app; check test connection privileges")
	}

	var createdProps []uuid.UUID
	var propsMu sync.Mutex

	t.Cleanup(func() {
		defer pool.Close()
		propsMu.Lock()
		ids := append([]uuid.UUID(nil), createdProps...)
		propsMu.Unlock()
		if len(ids) == 0 {
			return
		}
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
			`DELETE FROM public.otp_requests WHERE batch_id IN (SELECT id FROM public.bulk_mark_paid_batches WHERE property_id = ANY($1::uuid[]))`,
			`DELETE FROM public.payment_intent_quarantine WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.payment_intent_dues WHERE payment_intent_id IN (SELECT id FROM public.payment_intents WHERE property_id = ANY($1::uuid[]))`,
			`DELETE FROM public.payment_intents WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.ledger_outbox_events WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.outbox_events WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.events WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.payment_allocations WHERE payment_id IN (SELECT id FROM public.payments WHERE property_id = ANY($1::uuid[]))`,
			`DELETE FROM public.payments WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.bulk_mark_paid_batches WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.dues WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.tenants WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.users WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.properties WHERE id = ANY($1::uuid[])`,
		} {
			if _, err := tx.Exec(cleanCtx, stmt, ids); err != nil {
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

	smsSpy := &captureBulkSMS{}
	otpRepo := postgres.NewOTPRepo(pool)
	userRepo := postgres.NewUserRepo(pool)
	propRepo := postgres.NewPropertyRepo(pool)
	authSvc := auth.NewService(otpRepo, userRepo, nil, propRepo, smsSpy, "test-jwt-secret-32-bytes-minimum!!", "test-otp-secret-32-bytes-minimum!!")

	newSvc := func() *BulkCashService {
		return NewBulkCashService(BulkCashConfig{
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

	var seq atomic.Int64
	seq.Store(time.Now().UnixNano() % 1000000)

	seedProp := func(tag string) (uuid.UUID, uuid.UUID, string, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) {
		n := seq.Add(1)
		propID := uuid.New()
		ownerID := uuid.New()
		t1 := uuid.New()
		t2 := uuid.New()
		d1 := uuid.New()
		d2 := uuid.New()
		ownerPhone := fmt.Sprintf("+9161%08d", n)
		t1Phone := fmt.Sprintf("+9162%08d", n)
		t2Phone := fmt.Sprintf("+9163%08d", n)

		propsMu.Lock()
		createdProps = append(createdProps, propID)
		propsMu.Unlock()

		if _, err := pool.Exec(ctx, `
			INSERT INTO public.properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
			VALUES ($1, $2, 'Addr', $3, 't4@upi', 'T4 Owner', 't4@test.com', $4)
		`, propID, "T4-"+tag, ownerPhone, "T4"+propID.String()[:6]); err != nil {
			t.Fatalf("seed prop: %v", err)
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
			if _, err := pool.Exec(ctx, `INSERT INTO public.tenants (id, property_id, name, phone, rent_amount, status) VALUES ($1, $2, $3, $4, $5, 'active')`, pair.tid, propID, fmt.Sprintf("T4-Tenant-%d", idx), pair.phone, pair.amt); err != nil {
				t.Fatalf("seed tenant %d: %v", idx, err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO public.dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status)
				VALUES ($1, $2, $3, $4, 'rent', $5, $5, '2026-12-01', '2026-12-31', '2026-12-05', 'pending')
			`, pair.did, propID, pair.tid, fmt.Sprintf("T4%d%s", idx, pair.did.String()[:5]), pair.amt); err != nil {
				t.Fatalf("seed due %d: %v", idx, err)
			}
		}
		return propID, ownerID, ownerPhone, t1, t2, d1, d2
	}

	return ctx, pool, newSvc(), smsSpy, seedProp
}

func TestBulkCashService_PreviewStepUpConfirmAndIdempotency_LivePG(t *testing.T) {
	ctx, pool, svc, smsSpy, seedProp := setupT4LiveEnv(t)

	t.Run("preview_cross_property_and_missing_dues_return_generic_ErrBulkInvalidDueSelection", func(t *testing.T) {
		propA, ownerA, _, _, _, dueA1, _ := seedProp("prevA")
		_, _, _, _, _, dueB1, _ := seedProp("prevB")

		smsBefore := smsSpy.count()
		// Cross-property due mixed with valid due -> generic ErrBulkInvalidDueSelection, 0 batch rows, 0 OTPs
		_, err := svc.Preview(ctx, BulkPreviewRequest{
			PropertyID:  propA,
			ActorUserID: ownerA,
			DueIDs:      []string{dueA1.String(), dueB1.String()},
		})
		if !errors.Is(err, ErrBulkInvalidDueSelection) {
			t.Fatalf("cross-property want ErrBulkInvalidDueSelection, got %v", err)
		}
		// Missing due -> indistinguishable ErrBulkInvalidDueSelection
		_, err = svc.Preview(ctx, BulkPreviewRequest{
			PropertyID:  propA,
			ActorUserID: ownerA,
			DueIDs:      []string{dueA1.String(), uuid.NewString()},
		})
		if !errors.Is(err, ErrBulkInvalidDueSelection) {
			t.Fatalf("missing due want ErrBulkInvalidDueSelection, got %v", err)
		}
		if smsSpy.count() != smsBefore {
			t.Fatalf("Preview must not send OTPs; delta=%d", smsSpy.count()-smsBefore)
		}
		var batchCount int
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.bulk_mark_paid_batches WHERE property_id = $1`, propA).Scan(&batchCount)
		if batchCount != 0 {
			t.Fatalf("expected 0 batches created on rejected preview, got %d", batchCount)
		}
	})

	t.Run("happy_path_atomic_commit_outbox_idempotency_replay_conflict_and_post_commit_crash", func(t *testing.T) {
		propID, ownerID, ownerPhone, _, _, d1, d2 := seedProp("happy")

		var fireSettleCalls atomic.Int32
		svc.SetSettlementHook(func(_ context.Context, _ *domain.Payment, _ *domain.Due) {
			fireSettleCalls.Add(1)
		})

		smsBefore := smsSpy.count()
		prev, err := svc.Preview(ctx, BulkPreviewRequest{
			PropertyID:  propID,
			ActorUserID: ownerID,
			DueIDs:      []string{d1.String(), d2.String()},
		})
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		if smsSpy.count() != smsBefore {
			t.Fatalf("Preview sent OTP unexpectedly")
		}
		if prev.EligibleCount != 2 || prev.ExpectedTotalPaise != 2700000 || prev.BatchRef == "" || prev.PayloadHash == "" {
			t.Fatalf("unexpected Preview result: %+v", prev)
		}

		// StepUp with wrong payload_hash must fail with ErrBulkStalePreview
		if _, err := svc.StepUp(ctx, BulkStepUpRequest{
			PropertyID:  propID,
			ActorUserID: ownerID,
			ActorPhone:  ownerPhone,
			BatchRef:    prev.BatchRef,
			PayloadHash: "wrong-hash",
		}); !errors.Is(err, ErrBulkStalePreview) {
			t.Fatalf("StepUp wrong payload_hash want ErrBulkStalePreview, got %v", err)
		}

		// Valid StepUp sends OTP bound to batch.ID without consuming it
		stepRes, err := svc.StepUp(ctx, BulkStepUpRequest{
			PropertyID:  propID,
			ActorUserID: ownerID,
			ActorPhone:  ownerPhone,
			BatchRef:    prev.BatchRef,
			PayloadHash: prev.PayloadHash,
		})
		if err != nil {
			t.Fatalf("StepUp: %v", err)
		}
		if stepRes.Channel == "" {
			t.Fatalf("expected non-empty StepUp channel")
		}
		otpCode := smsSpy.latestOTP()
		if len(otpCode) != 6 {
			t.Fatalf("expected 6-digit OTP captured, got %q", otpCode)
		}

		// Confirm atomically commits dues, payments, allocations, ledger_outbox_events, events, outbox_events, batch, and OTP
		idemKey := "idem_t4_happy_" + uuid.NewString()[:8]
		conf, err := svc.Confirm(ctx, BulkConfirmRequest{
			PropertyID:     propID,
			ActorUserID:    ownerID,
			ActorPhone:     ownerPhone,
			BatchRef:       prev.BatchRef,
			OTP:            otpCode,
			Note:           "collected in person",
			IdempotencyKey: idemKey,
		})
		if err != nil {
			t.Fatalf("Confirm: %v", err)
		}
		if conf.SettledCount != 2 || conf.TotalSettledPaise != 2700000 || len(conf.PaymentIDs) != 2 {
			t.Fatalf("unexpected Confirm result: %+v", conf)
		}
		if fireSettleCalls.Load() != 2 {
			t.Fatalf("expected 2 post-commit fireSettle calls, got %d", fireSettleCalls.Load())
		}

		// Assert atomic DB persistence across all financial & event tables
		var payCnt, allocCnt, ledgerOutboxCnt, evtCnt, outboxCnt int
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE property_id = $1 AND batch_ref = $2`, propID, prev.BatchRef).Scan(&payCnt)
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payment_allocations WHERE due_id IN ($1, $2)`, d1, d2).Scan(&allocCnt)
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.ledger_outbox_events WHERE property_id = $1`, propID).Scan(&ledgerOutboxCnt)
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.events WHERE property_id = $1`, propID).Scan(&evtCnt)
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.outbox_events WHERE property_id = $1 AND dedup_key LIKE 'bulk_due_paid:%'`, propID).Scan(&outboxCnt)
		if payCnt != 2 || allocCnt != 2 || ledgerOutboxCnt != 2 || evtCnt < 4 || outboxCnt != 2 {
			t.Fatalf("atomic DB side effects mismatch: pay=%d alloc=%d ledger_outbox=%d events=%d outbox=%d", payCnt, allocCnt, ledgerOutboxCnt, evtCnt, outboxCnt)
		}

		// Same key + same fingerprint (even with bogus OTP since OTP is already consumed!) -> pre-OTP replay returns original result
		replay, err := svc.Confirm(ctx, BulkConfirmRequest{
			PropertyID:     propID,
			ActorUserID:    ownerID,
			ActorPhone:     ownerPhone,
			BatchRef:       prev.BatchRef,
			OTP:            "000000",
			Note:           "collected in person",
			IdempotencyKey: idemKey,
		})
		if err != nil {
			t.Fatalf("same-key replay failed: %v", err)
		}
		if replay.SettledCount != conf.SettledCount || replay.TotalSettledPaise != conf.TotalSettledPaise || replay.BatchRef != conf.BatchRef {
			t.Fatalf("replay mismatch: got %+v want %+v", replay, conf)
		}

		// Same key + changed fingerprint (changed note) -> ErrBulkIdempotencyConflict (409)
		if _, err := svc.Confirm(ctx, BulkConfirmRequest{
			PropertyID:     propID,
			ActorUserID:    ownerID,
			ActorPhone:     ownerPhone,
			BatchRef:       prev.BatchRef,
			OTP:            otpCode,
			Note:           "tampered note",
			IdempotencyKey: idemKey,
		}); !errors.Is(err, ErrBulkIdempotencyConflict) {
			t.Fatalf("changed fingerprint want ErrBulkIdempotencyConflict, got %v", err)
		}

		// Different key targeting already-confirmed batch -> ErrBulkBatchAlreadyConfirmed (409)
		if _, err := svc.Confirm(ctx, BulkConfirmRequest{
			PropertyID:     propID,
			ActorUserID:    ownerID,
			ActorPhone:     ownerPhone,
			BatchRef:       prev.BatchRef,
			OTP:            otpCode,
			Note:           "collected in person",
			IdempotencyKey: "idem_different_key_" + uuid.NewString()[:8],
		}); !errors.Is(err, ErrBulkBatchAlreadyConfirmed) {
			t.Fatalf("different key on confirmed batch want ErrBulkBatchAlreadyConfirmed, got %v", err)
		}
	})

	t.Run("rollback_preserves_unused_otp_and_zero_partial_writes", func(t *testing.T) {
		propID, ownerID, ownerPhone, _, _, d1, d2 := seedProp("rollback")

		prev, err := svc.Preview(ctx, BulkPreviewRequest{
			PropertyID:  propID,
			ActorUserID: ownerID,
			DueIDs:      []string{d1.String(), d2.String()},
		})
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		if _, err := svc.StepUp(ctx, BulkStepUpRequest{
			PropertyID:  propID,
			ActorUserID: ownerID,
			ActorPhone:  ownerPhone,
			BatchRef:    prev.BatchRef,
			PayloadHash: prev.PayloadHash,
		}); err != nil {
			t.Fatalf("StepUp: %v", err)
		}
		otpCode := smsSpy.latestOTP()

		// Inject failure right before MarkConfirmed (after OTP MarkUsed & payment writes)
		injectErr := errors.New("injected confirm failure before commit")
		svc.beforeMarkConfirmedHook = func(_ pgx.Tx) error { return injectErr }
		_, err = svc.Confirm(ctx, BulkConfirmRequest{
			PropertyID:     propID,
			ActorUserID:    ownerID,
			ActorPhone:     ownerPhone,
			BatchRef:       prev.BatchRef,
			OTP:            otpCode,
			IdempotencyKey: "idem_rb_" + uuid.NewString()[:8],
		})
		svc.beforeMarkConfirmedHook = nil
		if !errors.Is(err, injectErr) {
			t.Fatalf("expected injected error, got %v", err)
		}

		// Verify 0 payments written and OTP remains used = FALSE
		var payCnt int
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE property_id = $1`, propID).Scan(&payCnt)
		if payCnt != 0 {
			t.Fatalf("expected 0 payments after rollback, got %d", payCnt)
		}
		var otpUsed bool
		_ = pool.QueryRow(ctx, `SELECT used FROM public.otp_requests WHERE batch_id = (SELECT id FROM public.bulk_mark_paid_batches WHERE batch_ref = $1) ORDER BY created_at DESC LIMIT 1`, prev.BatchRef).Scan(&otpUsed)
		if otpUsed {
			t.Fatalf("expected otp_requests.used = FALSE after Confirm rollback")
		}

		// Subsequent Confirm with the SAME OTP must now succeed!
		if _, err := svc.Confirm(ctx, BulkConfirmRequest{
			PropertyID:     propID,
			ActorUserID:    ownerID,
			ActorPhone:     ownerPhone,
			BatchRef:       prev.BatchRef,
			OTP:            otpCode,
			IdempotencyKey: "idem_rb_retry_" + uuid.NewString()[:8],
		}); err != nil {
			t.Fatalf("retry Confirm with preserved OTP failed: %v", err)
		}
	})

	t.Run("otp_bound_to_complete_snapshot_owner_property_batch_and_payload_hash", func(t *testing.T) {
		propA, ownerA, ownerAPhone, _, _, d1, d2 := seedProp("otpBindA")
		propB, _, _, _, _, _, _ := seedProp("otpBindB")
		otherOwnerID := uuid.New()

		// Preview Batch 1 (d1) and issue OTP bound to batch1.ID / payload_hash_1
		prev1, err := svc.Preview(ctx, BulkPreviewRequest{
			PropertyID:  propA,
			ActorUserID: ownerA,
			DueIDs:      []string{d1.String()},
		})
		if err != nil {
			t.Fatalf("Preview batch1: %v", err)
		}
		if _, err := svc.StepUp(ctx, BulkStepUpRequest{
			PropertyID:  propA,
			ActorUserID: ownerA,
			ActorPhone:  ownerAPhone,
			BatchRef:    prev1.BatchRef,
			PayloadHash: prev1.PayloadHash,
		}); err != nil {
			t.Fatalf("StepUp batch1: %v", err)
		}
		otp1 := smsSpy.latestOTP()

		// Preview Batch 2 (d2, distinct snapshot & payload_hash)
		prev2, err := svc.Preview(ctx, BulkPreviewRequest{
			PropertyID:  propA,
			ActorUserID: ownerA,
			DueIDs:      []string{d2.String()},
		})
		if err != nil {
			t.Fatalf("Preview batch2: %v", err)
		}
		if prev1.PayloadHash == prev2.PayloadHash {
			t.Fatalf("expected distinct payload_hash for distinct snapshots")
		}

		// 1. Cross-snapshot: OTP issued for batch1 MUST NOT authorize batch2
		if _, err := svc.Confirm(ctx, BulkConfirmRequest{
			PropertyID:     propA,
			ActorUserID:    ownerA,
			ActorPhone:     ownerAPhone,
			BatchRef:       prev2.BatchRef,
			OTP:            otp1,
			IdempotencyKey: "idem_xsnap_" + uuid.NewString()[:8],
		}); !errors.Is(err, auth.ErrInvalidOTP) {
			t.Fatalf("cross-snapshot OTP want auth.ErrInvalidOTP, got %v", err)
		}

		// 2. Cross-owner: OTP issued for ownerA MUST NOT authorize otherOwnerID
		if _, err := svc.Confirm(ctx, BulkConfirmRequest{
			PropertyID:     propA,
			ActorUserID:    otherOwnerID,
			ActorPhone:     ownerAPhone,
			BatchRef:       prev1.BatchRef,
			OTP:            otp1,
			IdempotencyKey: "idem_xowner_" + uuid.NewString()[:8],
		}); !errors.Is(err, ErrBulkBatchForbidden) {
			t.Fatalf("cross-owner Confirm want ErrBulkBatchForbidden, got %v", err)
		}

		// 3. Cross-property: batch1 MUST NOT be confirmable under propB
		if _, err := svc.Confirm(ctx, BulkConfirmRequest{
			PropertyID:     propB,
			ActorUserID:    ownerA,
			ActorPhone:     ownerAPhone,
			BatchRef:       prev1.BatchRef,
			OTP:            otp1,
			IdempotencyKey: "idem_xprop_" + uuid.NewString()[:8],
		}); !errors.Is(err, ErrBulkBatchNotFound) {
			t.Fatalf("cross-property Confirm want ErrBulkBatchNotFound, got %v", err)
		}

		// Confirm 0 payments written across all 3 rejected attempts
		var payCnt int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE property_id = $1`, propA).Scan(&payCnt); err != nil || payCnt != 0 {
			t.Fatalf("expected 0 payments after rejected cross-snapshot/owner/property attempts, got %d (err=%v)", payCnt, err)
		}

		// 4. Legitimate Confirm for exact (propA, ownerA, batch1, otp1) succeeds
		if _, err := svc.Confirm(ctx, BulkConfirmRequest{
			PropertyID:     propA,
			ActorUserID:    ownerA,
			ActorPhone:     ownerAPhone,
			BatchRef:       prev1.BatchRef,
			OTP:            otp1,
			IdempotencyKey: "idem_legit_" + uuid.NewString()[:8],
		}); err != nil {
			t.Fatalf("legitimate Confirm for batch1 failed: %v", err)
		}
	})

	t.Run("partial_due_balance_drift_rejected_with_ErrBulkStalePreview", func(t *testing.T) {
		propID, ownerID, ownerPhone, _, _, d1, d2 := seedProp("drift")
		prev, err := svc.Preview(ctx, BulkPreviewRequest{
			PropertyID:  propID,
			ActorUserID: ownerID,
			DueIDs:      []string{d1.String(), d2.String()},
		})
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		if _, err := svc.StepUp(ctx, BulkStepUpRequest{
			PropertyID:  propID,
			ActorUserID: ownerID,
			ActorPhone:  ownerPhone,
			BatchRef:    prev.BatchRef,
			PayloadHash: prev.PayloadHash,
		}); err != nil {
			t.Fatalf("StepUp: %v", err)
		}
		otpCode := smsSpy.latestOTP()

		// Simulate another payment partially settling d1 before Confirm
		if _, err := pool.Exec(ctx, `UPDATE public.dues SET amount = 1000000, status = 'partial' WHERE id = $1`, d1); err != nil {
			t.Fatalf("mutate due to partial: %v", err)
		}
		if _, err := svc.Confirm(ctx, BulkConfirmRequest{
			PropertyID:     propID,
			ActorUserID:    ownerID,
			ActorPhone:     ownerPhone,
			BatchRef:       prev.BatchRef,
			OTP:            otpCode,
			IdempotencyKey: "idem_drift_" + uuid.NewString()[:8],
		}); !errors.Is(err, ErrBulkStalePreview) {
			t.Fatalf("partial drift want ErrBulkStalePreview, got %v", err)
		}
	})

	t.Run("post_commit_crash_before_fireSettle_durable_outbox_recovery", func(t *testing.T) {
		propID, ownerID, ownerPhone, _, _, d1, d2 := seedProp("crash")

		// Simulate process crash immediately after COMMIT by leaving onSettle == nil.
		crashSvc := NewBulkCashService(BulkCashConfig{
			Pool:       pool,
			BulkRepo:   postgres.NewBulkMarkPaidRepo(pool),
			DueRepo:    postgres.NewDueRepo(pool),
			TenantRepo: postgres.NewTenantRepo(pool),
			PayRepo:    postgres.NewPaymentRepo(pool),
			EventRepo:  postgres.NewEventRepo(pool),
			OutboxRepo: postgres.NewOutboxRepo(pool),
			OTP:        svc.otp,
		})

		prev, err := crashSvc.Preview(ctx, BulkPreviewRequest{
			PropertyID:  propID,
			ActorUserID: ownerID,
			DueIDs:      []string{d1.String(), d2.String()},
		})
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		if _, err := crashSvc.StepUp(ctx, BulkStepUpRequest{
			PropertyID:  propID,
			ActorUserID: ownerID,
			ActorPhone:  ownerPhone,
			BatchRef:    prev.BatchRef,
			PayloadHash: prev.PayloadHash,
		}); err != nil {
			t.Fatalf("StepUp: %v", err)
		}
		otpCode := smsSpy.latestOTP()

		conf, err := crashSvc.Confirm(ctx, BulkConfirmRequest{
			PropertyID:     propID,
			ActorUserID:    ownerID,
			ActorPhone:     ownerPhone,
			BatchRef:       prev.BatchRef,
			OTP:            otpCode,
			IdempotencyKey: "idem_crash_" + uuid.NewString()[:8],
		})
		if err != nil {
			t.Fatalf("Confirm: %v", err)
		}
		if conf.SettledCount != 2 {
			t.Fatalf("expected 2 settled dues, got %d", conf.SettledCount)
		}

		// Even though fireSettle never ran (process crash before callback),
		// both durable outbox tables hold unprocessed rows ready for worker/dispatcher recovery.
		var pendingLedger, pendingNotif int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.ledger_outbox_events WHERE property_id = $1 AND processed_at IS NULL AND failed_at IS NULL`, propID).Scan(&pendingLedger); err != nil {
			t.Fatalf("query pending ledger_outbox_events: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.outbox_events WHERE property_id = $1 AND dispatched_at IS NULL AND dedup_key LIKE 'bulk_due_paid:%'`, propID).Scan(&pendingNotif); err != nil {
			t.Fatalf("query pending outbox_events: %v", err)
		}
		if pendingLedger != 2 || pendingNotif != 2 {
			t.Fatalf("expected 2 unprocessed ledger_outbox_events and 2 undispatched outbox_events after crash, got %d/%d", pendingLedger, pendingNotif)
		}
	})

	t.Run("ha_concurrent_same_key_replicas_and_cashfree_race_zero_deadlocks", func(t *testing.T) {
		propID, ownerID, ownerPhone, t1, _, d1, d2 := seedProp("ha")
		prev, err := svc.Preview(ctx, BulkPreviewRequest{
			PropertyID:  propID,
			ActorUserID: ownerID,
			DueIDs:      []string{d1.String(), d2.String()},
		})
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		if _, err := svc.StepUp(ctx, BulkStepUpRequest{
			PropertyID:  propID,
			ActorUserID: ownerID,
			ActorPhone:  ownerPhone,
			BatchRef:    prev.BatchRef,
			PayloadHash: prev.PayloadHash,
		}); err != nil {
			t.Fatalf("StepUp: %v", err)
		}
		otpCode := smsSpy.latestOTP()
		idemKey := "idem_ha_" + uuid.NewString()[:8]

		// Two independent BulkCashService instances (Replica A & Replica B, no shared mutex)
		// race on the same Confirm request while a concurrent Cashfree ClaimInitiatingIntent races on d1.
		replicaB := NewBulkCashService(BulkCashConfig{
			Pool:       pool,
			BulkRepo:   postgres.NewBulkMarkPaidRepo(pool),
			DueRepo:    postgres.NewDueRepo(pool),
			TenantRepo: postgres.NewTenantRepo(pool),
			PayRepo:    postgres.NewPaymentRepo(pool),
			EventRepo:  postgres.NewEventRepo(pool),
			OutboxRepo: postgres.NewOutboxRepo(pool),
			OTP:        svc.otp,
		})
		intentRepo := postgres.NewPaymentIntentRepo(pool)

		var wg sync.WaitGroup
		start := make(chan struct{})
		confirmErrs := make([]error, 2)
		confirmRes := make([]*BulkConfirmResult, 2)

		for i, instance := range []*BulkCashService{svc, replicaB} {
			idx := i
			inst := instance
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				res, cErr := inst.Confirm(ctx, BulkConfirmRequest{
					PropertyID:     propID,
					ActorUserID:    ownerID,
					ActorPhone:     ownerPhone,
					BatchRef:       prev.BatchRef,
					OTP:            otpCode,
					Note:           "ha confirm",
					IdempotencyKey: idemKey,
				})
				confirmRes[idx] = res
				confirmErrs[idx] = cErr
			}()
		}

		var intentErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			scoped := requestscope.WithPropertyID(ctx, propID)
			_, _, _, intentErr = intentRepo.ClaimInitiatingIntent(scoped, t1, []uuid.UUID{d1}, []int64{1500000}, 1500000, "ord_ha_"+uuid.NewString()[:6], time.Minute)
		}()

		close(start)
		wg.Wait()

		// Zero deadlocks; either both Confirms succeeded (1 commit + 1 idempotent replay)
		// OR Cashfree won d1 first and both Confirms returned ErrBulkGatewayIntentInFlight.
		var payCnt int
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE property_id = $1 AND batch_ref = $2`, propID, prev.BatchRef).Scan(&payCnt)
		if confirmErrs[0] == nil && confirmErrs[1] == nil {
			if payCnt != 2 {
				t.Fatalf("expected exactly 2 payments (1 batch execution) when Confirm won, got %d", payCnt)
			}
			if confirmRes[0].TotalSettledPaise != confirmRes[1].TotalSettledPaise || confirmRes[0].SettledCount != confirmRes[1].SettledCount {
				t.Fatalf("Replica A and B returned divergent results: %+v vs %+v", confirmRes[0], confirmRes[1])
			}
		} else {
			if payCnt != 0 {
				t.Fatalf("expected 0 payments when Cashfree intent won first, got %d", payCnt)
			}
			for i, ce := range confirmErrs {
				if !errors.Is(ce, ErrBulkGatewayIntentInFlight) {
					t.Fatalf("Confirm[%d] unexpected error (expected nil or ErrBulkGatewayIntentInFlight): %v (intentErr=%v)", i, ce, intentErr)
				}
			}
		}
	})
}
