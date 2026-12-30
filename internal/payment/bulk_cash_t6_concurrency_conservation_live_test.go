package payment_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/events"
	"github.com/pg-cashflow/pg-go/internal/finance"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func openT6PaymentPool(t *testing.T) *pgxpool.Pool {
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

func cleanupT6PaymentFixtures(t *testing.T, pool *pgxpool.Pool, propIDs []uuid.UUID, userIDs []uuid.UUID) {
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

	if _, err := tx.Exec(ctx, `SET LOCAL app.ledger_maintenance = 'on'`); err != nil {
		t.Fatalf("cleanup ledger_maintenance: %v", err)
	}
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
		{`DELETE FROM public.financial_journal_entries WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.payment_intent_quarantine WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.payment_intent_dues WHERE payment_intent_id IN (SELECT id FROM public.payment_intents WHERE property_id = ANY($1::uuid[]))`, []any{propArr}},
		{`DELETE FROM public.payment_intents WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.unmatched_gateway_receipts WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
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

// TestBulkMarkPaid_SeparatedDoubleEntryLedgerConservation_LivePG covers Matrix #16:
// (a) Commit-time: SUM(payment_allocations.amount_paise) == SUM(payments.amount) and
//     every ledger_outbox_events row matches its payment.
// (b) Post-worker: real finance.LedgerOutboxWorker + finance.Service mirrors into
//     financial_journal_entries with SUM(debit_paise) == SUM(credit_paise) (0 drift)
//     and zero duplicate journal rows on repeat ProcessBatch.
func TestBulkMarkPaid_SeparatedDoubleEntryLedgerConservation_LivePG(t *testing.T) {
	pool := openT6PaymentPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	runSuffix := strings.ReplaceAll(uuid.New().String()[:8], "-", "")
	propID := uuid.New()
	ownerID := uuid.New()
	tenantID := uuid.New()
	due1 := uuid.New()
	due2 := uuid.New()
	n := time.Now().UnixNano() % 1000000
	ownerPhone := fmt.Sprintf("+9163%08d", n%100000000)
	tenantPhone := fmt.Sprintf("+9164%08d", (n+1)%100000000)

	t.Cleanup(func() {
		cleanupT6PaymentFixtures(t, pool, []uuid.UUID{propID}, []uuid.UUID{ownerID})
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO public.properties (id, name, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, $2, $3, 'ledg@upi', 'LedgOwner', $4, $5)`,
		propID, "LedgProp "+runSuffix, ownerPhone, "l_"+runSuffix+"@example.com", "L1"+runSuffix[:6]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO public.users (id, phone, role, property_id) VALUES ($1, $2, 'owner', $3)`, ownerID, ownerPhone, propID); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, 'LedgTenant', $3, '201', 80000, 5, 'active')`,
		tenantID, propID, tenantPhone); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	for i, d := range []struct {
		id  uuid.UUID
		amt int64
	}{
		{due1, 45000},
		{due2, 55000},
	} {
		pStart := time.Date(2026, time.Month(i+1), 1, 0, 0, 0, 0, time.UTC)
		pEnd := pStart.AddDate(0, 1, -1)
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
			VALUES ($1, $2, $3, 'rent', $4, $4, 'pending', $5, $6, $5, $7)`,
			d.id, propID, tenantID, d.amt, pStart, pEnd, fmt.Sprintf("L%d%s", i, runSuffix[:6])); err != nil {
			t.Fatalf("seed due %d: %v", i, err)
		}
	}

	sms := &spyRecoverySMS{}
	authSvc := auth.NewService(
		postgres.NewOTPRepo(pool),
		postgres.NewUserRepo(pool),
		postgres.NewTenantRepo(pool),
		postgres.NewPropertyRepo(pool),
		sms,
		"t6_ledg_jwt",
		"t6_ledg_otp",
	)
	bulkSvc := payment.NewBulkCashService(payment.BulkCashConfig{
		Pool:       pool,
		BulkRepo:   postgres.NewBulkMarkPaidRepo(pool),
		DueRepo:    postgres.NewDueRepo(pool),
		TenantRepo: postgres.NewTenantRepo(pool),
		PayRepo:    postgres.NewPaymentRepo(pool),
		EventRepo:  postgres.NewEventRepo(pool),
		OutboxRepo: postgres.NewOutboxRepo(pool),
		OTP:        authSvc,
	})

	prev, err := bulkSvc.Preview(ctx, payment.BulkPreviewRequest{
		PropertyID:  propID,
		ActorUserID: ownerID,
		DueIDs:      []string{due1.String(), due2.String()},
	})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if _, err := bulkSvc.StepUp(ctx, payment.BulkStepUpRequest{
		PropertyID:  propID,
		ActorUserID: ownerID,
		ActorPhone:  ownerPhone,
		BatchRef:    prev.BatchRef,
		PayloadHash: prev.PayloadHash,
	}); err != nil {
		t.Fatalf("StepUp: %v", err)
	}
	if _, err := bulkSvc.Confirm(ctx, payment.BulkConfirmRequest{
		PropertyID:     propID,
		ActorUserID:    ownerID,
		ActorPhone:     ownerPhone,
		BatchRef:       prev.BatchRef,
		OTP:            sms.latestOTP(),
		Note:           "ledger conservation test",
		IdempotencyKey: "t6-ledg-" + runSuffix,
	}); err != nil {
		t.Fatalf("Confirm: %v", err)
	}

	// (a) Commit-time conservation: SUM(allocations) == SUM(payments) == 100000, 2 outbox events,
	// and every ledger_outbox_events payload matches its payment ID, amount, and allocation.
	var sumPay, sumAlloc int64
	var outboxCnt int
	if err := pool.QueryRow(ctx, `SELECT COALESCE(SUM(amount), 0) FROM public.payments WHERE property_id = $1`, propID).Scan(&sumPay); err != nil {
		t.Fatalf("sum payments: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COALESCE(SUM(amount_paise), 0) FROM public.payment_allocations WHERE payment_id IN (SELECT id FROM public.payments WHERE property_id = $1)`, propID).Scan(&sumAlloc); err != nil {
		t.Fatalf("sum allocations: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.ledger_outbox_events WHERE property_id = $1`, propID).Scan(&outboxCnt); err != nil {
		t.Fatalf("count ledger_outbox_events: %v", err)
	}
	if sumPay != 100000 || sumAlloc != 100000 || outboxCnt != 2 {
		t.Fatalf("commit-time invariant failed: sumPay=%d sumAlloc=%d outboxCnt=%d", sumPay, sumAlloc, outboxCnt)
	}

	payAmts := make(map[uuid.UUID]int64)
	pRows, err := pool.Query(ctx, `SELECT id, amount FROM public.payments WHERE property_id = $1`, propID)
	if err != nil {
		t.Fatalf("query payments: %v", err)
	}
	for pRows.Next() {
		var pid uuid.UUID
		var amt int64
		if err := pRows.Scan(&pid, &amt); err != nil {
			pRows.Close()
			t.Fatalf("scan payment: %v", err)
		}
		payAmts[pid] = amt
	}
	pRows.Close()

	eRows, err := pool.Query(ctx, `SELECT source_id, payload FROM public.ledger_outbox_events WHERE property_id = $1`, propID)
	if err != nil {
		t.Fatalf("query ledger_outbox_events: %v", err)
	}
	var payloadSum int64
	for eRows.Next() {
		var srcID uuid.UUID
		var raw []byte
		if err := eRows.Scan(&srcID, &raw); err != nil {
			eRows.Close()
			t.Fatalf("scan ledger_outbox_events: %v", err)
		}
		var mp domain.PaymentMirrorPayload
		if err := json.Unmarshal(raw, &mp); err != nil {
			eRows.Close()
			t.Fatalf("unmarshal PaymentMirrorPayload: %v", err)
		}
		wantAmt, ok := payAmts[mp.PaymentID]
		if !ok || mp.PropertyID != propID || mp.PaymentID != srcID || mp.AmountPaise != wantAmt || mp.MatchedBy != domain.MatchedByCash {
			eRows.Close()
			t.Fatalf("ledger_outbox payload mismatch: payload=%+v wantAmt=%d srcID=%s", mp, wantAmt, srcID)
		}
		var allocSum int64
		for _, a := range mp.Allocations {
			allocSum += a.AmountPaise
		}
		if allocSum != mp.AmountPaise {
			eRows.Close()
			t.Fatalf("ledger_outbox allocation sum mismatch: allocSum=%d amount=%d", allocSum, mp.AmountPaise)
		}
		payloadSum += mp.AmountPaise
	}
	eRows.Close()
	if payloadSum != 100000 {
		t.Fatalf("ledger_outbox total payload sum = %d, want 100000", payloadSum)
	}

	// (b) Post-worker double-entry conservation via real finance.Service + finance.LedgerOutboxWorker
	scopedDB := postgres.NewScopedDB(pool)
	financeRepo := postgres.NewFinanceRepo(pool, scopedDB)
	financeSvc := finance.NewService(financeRepo, events.NewPostgresPublisher(postgres.NewEventRepo(pool)))
	ledgerOutboxRepo := postgres.NewLedgerOutboxRepo(pool)
	worker := finance.NewLedgerOutboxWorker(pool, ledgerOutboxRepo, financeSvc, nil)

	if _, err := worker.ProcessBatch(ctx, 200); err != nil {
		t.Fatalf("LedgerOutboxWorker.ProcessBatch #1: %v", err)
	}

	var debits, credits, diff int64
	var journalCount1 int
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(debit_paise), 0), COALESCE(SUM(credit_paise), 0),
		       COALESCE(SUM(debit_paise) - SUM(credit_paise), 0), COUNT(*)
		FROM public.financial_journal_entries
		WHERE property_id = $1`, propID).Scan(&debits, &credits, &diff, &journalCount1); err != nil {
		t.Fatalf("query journal entries: %v", err)
	}
	if diff != 0 || debits != 100000 || credits != 100000 || journalCount1 == 0 {
		t.Fatalf("double-entry conservation failed: debits=%d credits=%d diff=%d count=%d", debits, credits, diff, journalCount1)
	}

	// Repeat ProcessBatch must be idempotent (0 duplicate journal entries)
	if _, err := worker.ProcessBatch(ctx, 20); err != nil {
		t.Fatalf("LedgerOutboxWorker.ProcessBatch #2: %v", err)
	}
	var journalCount2 int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.financial_journal_entries WHERE property_id = $1`, propID).Scan(&journalCount2); err != nil {
		t.Fatalf("recount journal entries: %v", err)
	}
	if journalCount2 != journalCount1 {
		t.Fatalf("duplicate journal rows created on repeat ProcessBatch: before=%d after=%d", journalCount1, journalCount2)
	}
}

// TestBulkMarkPaid_LivePG_DeadlockAndWebhookRaceSuite covers Matrix #8, #9, and #17:
// Concurrent goroutines race overlapping BulkCashService.Confirm batches (opposite tenant order),
// ClaimInitiatingIntent, and Cashfree OrderSettlementService.SettleGatewayOrder against the same
// property/tenants/dues. Asserts zero SQLSTATE 40P01 deadlocks and zero double settlement.
func TestBulkMarkPaid_LivePG_DeadlockAndWebhookRaceSuite(t *testing.T) {
	pool := openT6PaymentPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	runSuffix := strings.ReplaceAll(uuid.New().String()[:8], "-", "")
	propID := uuid.New()
	ownerID := uuid.New()
	tenant1 := uuid.New()
	tenant2 := uuid.New()
	due1 := uuid.New()
	due2 := uuid.New()
	dueWebhook := uuid.New()
	n := time.Now().UnixNano() % 1000000
	ownerPhone := fmt.Sprintf("+9165%08d", n%100000000)
	tPhone1 := fmt.Sprintf("+9166%08d", (n+1)%100000000)
	tPhone2 := fmt.Sprintf("+9167%08d", (n+2)%100000000)

	t.Cleanup(func() {
		cleanupT6PaymentFixtures(t, pool, []uuid.UUID{propID}, []uuid.UUID{ownerID})
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO public.properties (id, name, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, $2, $3, 'race@upi', 'RaceOwner', $4, $5)`,
		propID, "RaceProp "+runSuffix, ownerPhone, "r_"+runSuffix+"@example.com", "R1"+runSuffix[:6]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO public.users (id, phone, role, property_id) VALUES ($1, $2, 'owner', $3)`, ownerID, ownerPhone, propID); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	for idx, tn := range []struct {
		id    uuid.UUID
		phone string
	}{
		{tenant1, tPhone1},
		{tenant2, tPhone2},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
			VALUES ($1, $2, $3, $4, $5, 50000, 5, 'active')`,
			tn.id, propID, fmt.Sprintf("RaceTenant-%d", idx), tn.phone, fmt.Sprintf("30%d", idx)); err != nil {
			t.Fatalf("seed tenant: %v", err)
		}
	}
	for idx, d := range []struct {
		id     uuid.UUID
		tenant uuid.UUID
		month  int
		amt    int64
	}{
		{due1, tenant1, 1, 50000},
		{due2, tenant2, 1, 60000},
		{dueWebhook, tenant1, 2, 70000},
	} {
		pStart := time.Date(2026, time.Month(d.month), 1, 0, 0, 0, 0, time.UTC)
		pEnd := pStart.AddDate(0, 1, -1)
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
			VALUES ($1, $2, $3, 'rent', $4, $4, 'pending', $5, $6, $5, $7)`,
			d.id, propID, d.tenant, d.amt, pStart, pEnd, fmt.Sprintf("W%d%s", idx, runSuffix[:6])); err != nil {
			t.Fatalf("seed due: %v", err)
		}
	}

	sms := &spyRecoverySMS{}
	userRepo := postgres.NewUserRepo(pool)
	tenantRepo := postgres.NewTenantRepo(pool)
	propRepo := postgres.NewPropertyRepo(pool)
	otpRepo := postgres.NewOTPRepo(pool)
	dueRepo := postgres.NewDueRepo(pool)
	payRepo := postgres.NewPaymentRepo(pool)
	eventRepo := postgres.NewEventRepo(pool)
	outboxRepo := postgres.NewOutboxRepo(pool)
	bulkRepo := postgres.NewBulkMarkPaidRepo(pool)
	intentRepo := postgres.NewPaymentIntentRepo(pool)
	scopedDB := postgres.NewScopedDB(pool)
	paySvc := payment.NewServiceWithPool(pool, dueRepo, payRepo, tenantRepo, eventRepo, payment.NewSQLSummaryRepository(scopedDB))
	orderSettler := payment.NewOrderSettlementService(payment.OrderSettlementConfig{
		Pool:               pool,
		GatewayPaymentRepo: payRepo,
		IntentStore:        intentRepo,
		LedgerOutboxRepo:   postgres.NewLedgerOutboxRepo(pool),
		FinanceEnabled:     false,
		Payments:           paySvc,
	})
	authSvc := auth.NewService(otpRepo, userRepo, tenantRepo, propRepo, sms, "t6_race_jwt", "t6_race_otp")
	bulkSvc := payment.NewBulkCashService(payment.BulkCashConfig{
		Pool:       pool,
		BulkRepo:   bulkRepo,
		DueRepo:    dueRepo,
		TenantRepo: tenantRepo,
		PayRepo:    payRepo,
		EventRepo:  eventRepo,
		OutboxRepo: outboxRepo,
		OTP:        authSvc,
	})

	// Part A: Multi-tenant overlapping batches (opposite caller due order) + ClaimInitiatingIntent race (#8, #17)
	prev1, err := bulkSvc.Preview(ctx, payment.BulkPreviewRequest{
		PropertyID:  propID,
		ActorUserID: ownerID,
		DueIDs:      []string{due1.String(), due2.String()},
	})
	if err != nil {
		t.Fatalf("Preview 1: %v", err)
	}
	prev2, err := bulkSvc.Preview(ctx, payment.BulkPreviewRequest{
		PropertyID:  propID,
		ActorUserID: ownerID,
		DueIDs:      []string{due2.String(), due1.String()}, // reversed caller order
	})
	if err != nil {
		t.Fatalf("Preview 2: %v", err)
	}

	// Issue distinct OTPs for prev1 and prev2 (using separate phone/service bypass or sequential step-up)
	if _, err := bulkSvc.StepUp(ctx, payment.BulkStepUpRequest{
		PropertyID: propID, ActorUserID: ownerID, ActorPhone: ownerPhone,
		BatchRef: prev1.BatchRef, PayloadHash: prev1.PayloadHash,
	}); err != nil {
		t.Fatalf("StepUp 1: %v", err)
	}
	otp1 := sms.latestOTP()

	// Reset OTP cooldown in DB so second StepUp on same owner succeeds immediately in test
	if _, err := pool.Exec(ctx, `UPDATE public.otp_requests SET created_at = NOW() - INTERVAL '2 minutes' WHERE phone = $1`, ownerPhone); err != nil {
		t.Fatalf("reset otp cooldown: %v", err)
	}
	if _, err := bulkSvc.StepUp(ctx, payment.BulkStepUpRequest{
		PropertyID: propID, ActorUserID: ownerID, ActorPhone: ownerPhone,
		BatchRef: prev2.BatchRef, PayloadHash: prev2.PayloadHash,
	}); err != nil {
		t.Fatalf("StepUp 2: %v", err)
	}
	otp2 := sms.latestOTP()

	isDeadlock := func(err error) bool {
		var pgErr *pgconn.PgError
		return errors.As(err, &pgErr) && pgErr.Code == "40P01"
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	var errB1, errB2, errClaim error

	wg.Add(3)
	go func() {
		defer wg.Done()
		<-start
		_, errB1 = bulkSvc.Confirm(ctx, payment.BulkConfirmRequest{
			PropertyID: propID, ActorUserID: ownerID, ActorPhone: ownerPhone,
			BatchRef: prev1.BatchRef, OTP: otp1, IdempotencyKey: "race-b1-" + runSuffix,
		})
	}()
	go func() {
		defer wg.Done()
		<-start
		_, errB2 = bulkSvc.Confirm(ctx, payment.BulkConfirmRequest{
			PropertyID: propID, ActorUserID: ownerID, ActorPhone: ownerPhone,
			BatchRef: prev2.BatchRef, OTP: otp2, IdempotencyKey: "race-b2-" + runSuffix,
		})
	}()
	go func() {
		defer wg.Done()
		<-start
		scoped := requestscope.WithPropertyID(ctx, propID)
		_, _, _, errClaim = intentRepo.ClaimInitiatingIntent(scoped, tenant1, []uuid.UUID{due1}, []int64{50000}, 50000, "cf_race_"+runSuffix, 15*time.Minute)
	}()
	close(start)
	wg.Wait()

	for name, e := range map[string]error{"batch1": errB1, "batch2": errB2, "claim": errClaim} {
		if isDeadlock(e) {
			t.Fatalf("DEADLOCK (40P01) in %s: %v", name, e)
		}
	}
	// At most ONE batch may succeed (never both!)
	if errB1 == nil && errB2 == nil {
		t.Fatalf("both overlapping bulk batches succeeded — double settlement violation")
	}
	// Matrix #8 mutual exclusion: ClaimInitiatingIntent and a bulk batch may NOT both win due1.
	if errClaim == nil && (errB1 == nil || errB2 == nil) {
		t.Fatalf("mutual exclusion violated: ClaimInitiatingIntent AND bulk batch both succeeded on due1 (claim=%v b1=%v b2=%v)", errClaim, errB1, errB2)
	}
	// Any non-nil bulk error must be a recognized contention/fencing error, never an unexpected DB failure.
	isExpectedBulkContention := func(err error) bool {
		return errors.Is(err, payment.ErrBulkStalePreview) ||
			errors.Is(err, payment.ErrBulkGatewayIntentInFlight) ||
			errors.Is(err, payment.ErrBulkBatchAlreadyConfirmed)
	}
	for name, e := range map[string]error{"batch1": errB1, "batch2": errB2} {
		if e != nil && !isExpectedBulkContention(e) {
			t.Fatalf("unexpected non-contention error in %s: %v", name, e)
		}
	}
	// Verify zero duplicate payments on due1 or due2
	for _, did := range []uuid.UUID{due1, due2} {
		var pCnt int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE due_id = $1`, did).Scan(&pCnt); err != nil {
			t.Fatalf("count payments for due %s: %v", did, err)
		}
		if pCnt > 1 {
			t.Fatalf("double settlement on due %s: %d payments", did, pCnt)
		}
	}

	// Part B: Matrix #9 — Cashfree SettleGatewayOrder vs BulkCashService.Confirm race on dueWebhook
	prevW, err := bulkSvc.Preview(ctx, payment.BulkPreviewRequest{
		PropertyID:  propID,
		ActorUserID: ownerID,
		DueIDs:      []string{dueWebhook.String()},
	})
	if err != nil {
		t.Fatalf("Preview webhook due: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE public.otp_requests SET created_at = NOW() - INTERVAL '2 minutes' WHERE phone = $1`, ownerPhone); err != nil {
		t.Fatalf("reset otp cooldown 2: %v", err)
	}
	if _, err := bulkSvc.StepUp(ctx, payment.BulkStepUpRequest{
		PropertyID: propID, ActorUserID: ownerID, ActorPhone: ownerPhone,
		BatchRef: prevW.BatchRef, PayloadHash: prevW.PayloadHash,
	}); err != nil {
		t.Fatalf("StepUp webhook due: %v", err)
	}
	otpW := sms.latestOTP()

	// Seed a Cashfree intent that is already 'created' on dueWebhook (simulating gateway checkout
	// started after Preview, racing webhook settlement vs Bulk Confirm)
	whIntentID := uuid.New()
	whOrderID := "cf_wh_race_" + runSuffix
	whExp := time.Now().UTC().Add(15 * time.Minute)
	if err := intentRepo.Create(ctx, &domain.PaymentIntent{
		ID:              whIntentID,
		DueID:           dueWebhook,
		Provider:        "cashfree",
		ProviderOrderID: whOrderID,
		AmountPaise:     70000,
		Status:          domain.IntentCreated,
		ExpiresAt:       &whExp,
	}); err != nil {
		t.Fatalf("seed webhook intent: %v", err)
	}

	whStart := make(chan struct{})
	var whWg sync.WaitGroup
	var errBulkW, errWh error
	whWg.Add(2)
	go func() {
		defer whWg.Done()
		<-whStart
		_, errBulkW = bulkSvc.Confirm(ctx, payment.BulkConfirmRequest{
			PropertyID: propID, ActorUserID: ownerID, ActorPhone: ownerPhone,
			BatchRef: prevW.BatchRef, OTP: otpW, IdempotencyKey: "race-wh-bulk-" + runSuffix,
		})
	}()
	go func() {
		defer whWg.Done()
		<-whStart
		_, errWh = orderSettler.SettleGatewayOrder(ctx, whOrderID, "cf_pay_"+runSuffix, "utr_"+runSuffix, 70000, "INR", nil, []byte(`{"order_id":"`+whOrderID+`"}`))
	}()
	close(whStart)
	whWg.Wait()

	if isDeadlock(errBulkW) || isDeadlock(errWh) {
		t.Fatalf("DEADLOCK (40P01) in webhook race: bulk=%v webhook=%v", errBulkW, errWh)
	}
	// Bulk Confirm MUST be fenced by active/paid Cashfree intent (409) and webhook settles cleanly once.
	if !errors.Is(errBulkW, payment.ErrBulkGatewayIntentInFlight) && !errors.Is(errBulkW, payment.ErrBulkStalePreview) {
		t.Fatalf("expected Bulk Confirm to be fenced by gateway intent or stale preview, got %v", errBulkW)
	}
	if errWh != nil {
		t.Fatalf("SettleGatewayOrder failed: %v", errWh)
	}
	var whPayCnt int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE due_id = $1`, dueWebhook).Scan(&whPayCnt); err != nil {
		t.Fatalf("count webhook due payments: %v", err)
	}
	if whPayCnt != 1 {
		t.Fatalf("expected exactly 1 settling payment on dueWebhook (zero double settlement), got %d", whPayCnt)
	}

	// Part C: Matrix #17(d) — ResolveUnmatchedReceiptAsCredit racing concurrent BulkCashService.Confirm
	// on the same property & tenant (zero SQLSTATE 40P01 deadlocks, ownership conserved).
	dueCredit := uuid.New()
	pStartC := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	pEndC := pStartC.AddDate(0, 1, -1)
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
		VALUES ($1, $2, $3, 'rent', 40000, 40000, 'pending', $4, $5, $4, $6)`,
		dueCredit, propID, tenant1, pStartC, pEndC, "CR"+runSuffix[:6]); err != nil {
		t.Fatalf("seed credit-race due: %v", err)
	}
	receiptID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.unmatched_gateway_receipts (
			id, property_id, due_id, tenant_id, provider, provider_order_id, provider_payment_id, cf_payment_id,
			amount_paise, currency, failure_reason, raw_payload, status
		) VALUES ($1, $2, $3, $4, 'cashfree', $5, $6, $6, 25000, 'INR', 'due_already_settled', '{}'::jsonb, 'held')`,
		receiptID, propID, dueCredit, tenant1, "ord_t6c_"+runSuffix, "cf_t6c_"+runSuffix); err != nil {
		t.Fatalf("seed unmatched receipt: %v", err)
	}
	prevC, err := bulkSvc.Preview(ctx, payment.BulkPreviewRequest{
		PropertyID:  propID,
		ActorUserID: ownerID,
		DueIDs:      []string{dueCredit.String()},
	})
	if err != nil {
		t.Fatalf("Preview credit-race due: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE public.otp_requests SET created_at = NOW() - INTERVAL '2 hours' WHERE phone = $1`, ownerPhone); err != nil {
		t.Fatalf("reset otp cooldown 3: %v", err)
	}
	if _, err := bulkSvc.StepUp(ctx, payment.BulkStepUpRequest{
		PropertyID: propID, ActorUserID: ownerID, ActorPhone: ownerPhone,
		BatchRef: prevC.BatchRef, PayloadHash: prevC.PayloadHash,
	}); err != nil {
		t.Fatalf("StepUp credit-race due: %v", err)
	}
	otpC := sms.latestOTP()

	cStart := make(chan struct{})
	var cWg sync.WaitGroup
	var errBulkC, errCredit error
	cWg.Add(2)
	go func() {
		defer cWg.Done()
		<-cStart
		_, errBulkC = bulkSvc.Confirm(ctx, payment.BulkConfirmRequest{
			PropertyID: propID, ActorUserID: ownerID, ActorPhone: ownerPhone,
			BatchRef: prevC.BatchRef, OTP: otpC, IdempotencyKey: "race-credit-bulk-" + runSuffix,
		})
	}()
	go func() {
		defer cWg.Done()
		<-cStart
		_, errCredit = payRepo.ResolveUnmatchedReceiptAsCredit(ctx, receiptID, ownerID, "race-credit-"+runSuffix, "t6 deadlock suite")
	}()
	close(cStart)
	cWg.Wait()

	if isDeadlock(errBulkC) || isDeadlock(errCredit) {
		t.Fatalf("DEADLOCK (40P01) in unmatched-receipt credit race: bulk=%v credit=%v", errBulkC, errCredit)
	}
	if errBulkC != nil {
		t.Fatalf("BulkConfirm in credit race failed: %v", errBulkC)
	}
	if errCredit != nil {
		t.Fatalf("ResolveUnmatchedReceiptAsCredit in credit race failed: %v", errCredit)
	}
}
