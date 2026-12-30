package payment_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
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
	if err := pRows.Err(); err != nil {
		pRows.Close()
		t.Fatalf("iterate payments: %v", err)
	}
	pRows.Close()

	// Build expected (due_kind, amount_paise) allocations per payment from persisted payment_allocations JOIN dues.
	expectedAllocs := make(map[uuid.UUID][]domain.PaymentAllocationItemPayload)
	aRows, err := pool.Query(ctx, `
		SELECT pa.payment_id, d.kind, pa.amount_paise
		FROM public.payment_allocations pa
		JOIN public.dues d ON d.id = pa.due_id
		JOIN public.payments p ON p.id = pa.payment_id
		WHERE p.property_id = $1
		ORDER BY pa.payment_id, d.kind, pa.amount_paise`, propID)
	if err != nil {
		t.Fatalf("query payment_allocations joined to dues: %v", err)
	}
	for aRows.Next() {
		var pid uuid.UUID
		var kind string
		var amt int64
		if err := aRows.Scan(&pid, &kind, &amt); err != nil {
			aRows.Close()
			t.Fatalf("scan payment_allocation: %v", err)
		}
		expectedAllocs[pid] = append(expectedAllocs[pid], domain.PaymentAllocationItemPayload{
			DueKind:     kind,
			AmountPaise: amt,
		})
	}
	if err := aRows.Err(); err != nil {
		aRows.Close()
		t.Fatalf("iterate payment_allocations: %v", err)
	}
	aRows.Close()

	sortAllocs := func(items []domain.PaymentAllocationItemPayload) {
		sort.Slice(items, func(i, j int) bool {
			if items[i].DueKind != items[j].DueKind {
				return items[i].DueKind < items[j].DueKind
			}
			return items[i].AmountPaise < items[j].AmountPaise
		})
	}

	if len(payAmts) != 2 {
		t.Fatalf("expected exactly 2 payments in #16 ledger conservation, got %d", len(payAmts))
	}
	seenSources := make(map[uuid.UUID]struct{}, 2)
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
		wantAllocs := append([]domain.PaymentAllocationItemPayload(nil), expectedAllocs[mp.PaymentID]...)
		gotAllocs := append([]domain.PaymentAllocationItemPayload(nil), mp.Allocations...)
		sortAllocs(wantAllocs)
		sortAllocs(gotAllocs)
		if len(gotAllocs) == 0 || len(gotAllocs) != len(wantAllocs) {
			eRows.Close()
			t.Fatalf("ledger_outbox allocation count mismatch for payment %s: got=%+v want=%+v", mp.PaymentID, gotAllocs, wantAllocs)
		}
		var allocSum int64
		for i := range wantAllocs {
			if gotAllocs[i].DueKind != wantAllocs[i].DueKind || gotAllocs[i].AmountPaise != wantAllocs[i].AmountPaise {
				eRows.Close()
				t.Fatalf("ledger_outbox allocation entry mismatch for payment %s at %d: got=%+v want=%+v", mp.PaymentID, i, gotAllocs[i], wantAllocs[i])
			}
			allocSum += gotAllocs[i].AmountPaise
		}
		if allocSum != mp.AmountPaise {
			eRows.Close()
			t.Fatalf("ledger_outbox allocation sum mismatch: allocSum=%d amount=%d", allocSum, mp.AmountPaise)
		}
		seenSources[srcID] = struct{}{}
		payloadSum += mp.AmountPaise
	}
	if err := eRows.Err(); err != nil {
		eRows.Close()
		t.Fatalf("iterate ledger_outbox_events: %v", err)
	}
	eRows.Close()
	if len(seenSources) != 2 {
		t.Fatalf("expected 2 distinct ledger_outbox_events source_ids (one per payment), got %d", len(seenSources))
	}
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
	var claimedIntent *domain.PaymentIntent
	var claimIsReused, claimIsInFlight bool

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
		claimedIntent, claimIsReused, claimIsInFlight, errClaim = intentRepo.ClaimInitiatingIntent(scoped, tenant1, []uuid.UUID{due1}, []int64{50000}, 50000, "cf_race_"+runSuffix, 15*time.Minute)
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
	// Any non-nil bulk error must be a recognized race outcome (stale preview or in-flight gateway intent),
	// never ErrBulkBatchAlreadyConfirmed (neither batch was previously confirmed) or an unexpected DB failure.
	isExpectedBulkContention := func(err error) bool {
		return errors.Is(err, payment.ErrBulkStalePreview) ||
			errors.Is(err, payment.ErrBulkGatewayIntentInFlight)
	}
	for name, e := range map[string]error{"batch1": errB1, "batch2": errB2} {
		if e != nil && !isExpectedBulkContention(e) {
			t.Fatalf("unexpected non-contention error in %s: %v", name, e)
		}
	}
	// Validate ClaimInitiatingIntent return values AND any non-nil error strictly.
	var due1Status, due2Status string
	if err := pool.QueryRow(ctx, `SELECT status FROM public.dues WHERE id = $1`, due1).Scan(&due1Status); err != nil {
		t.Fatalf("query due1 status: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM public.dues WHERE id = $1`, due2).Scan(&due2Status); err != nil {
		t.Fatalf("query due2 status: %v", err)
	}
	var due1PayCnt, due2PayCnt int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE due_id = $1`, due1).Scan(&due1PayCnt); err != nil {
		t.Fatalf("count due1 payments: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE due_id = $1`, due2).Scan(&due2PayCnt); err != nil {
		t.Fatalf("count due2 payments: %v", err)
	}
	var due1ActiveIntentCnt int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM public.payment_intents
		WHERE (due_id = $1 OR id IN (SELECT payment_intent_id FROM public.payment_intent_dues WHERE due_id = $1))
		  AND status IN ('initiating', 'created', 'dispatch_unknown', 'needs_review')`, due1).Scan(&due1ActiveIntentCnt); err != nil {
		t.Fatalf("count due1 active intents: %v", err)
	}
	var batch1Status, batch2Status string
	if err := pool.QueryRow(ctx, `SELECT status FROM public.bulk_mark_paid_batches WHERE batch_ref = $1`, prev1.BatchRef).Scan(&batch1Status); err != nil {
		t.Fatalf("query batch1 status: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM public.bulk_mark_paid_batches WHERE batch_ref = $1`, prev2.BatchRef).Scan(&batch2Status); err != nil {
		t.Fatalf("query batch2 status: %v", err)
	}

	if errClaim == nil {
		if claimedIntent == nil || claimIsReused || claimIsInFlight {
			t.Fatalf("ClaimInitiatingIntent returned nil error but invalid new-claim tuple: intent=%v isReused=%v isInFlight=%v", claimedIntent, claimIsReused, claimIsInFlight)
		}
		if due1Status != "pending" || due1PayCnt != 0 || due1ActiveIntentCnt != 1 || due2Status != "pending" || due2PayCnt != 0 {
			t.Fatalf("claim winner DB state invalid: due1=%q(pay=%d,activeIntents=%d) due2=%q(pay=%d)", due1Status, due1PayCnt, due1ActiveIntentCnt, due2Status, due2PayCnt)
		}
		if batch1Status == "confirmed" || batch2Status == "confirmed" {
			t.Fatalf("claim won but bulk batch is confirmed: b1=%q b2=%q", batch1Status, batch2Status)
		}
	} else {
		if claimedIntent != nil || claimIsReused || claimIsInFlight {
			t.Fatalf("unexpected failed claim result: intent=%v reused=%v inFlight=%v", claimedIntent, claimIsReused, claimIsInFlight)
		}
		// When a bulk batch won due1, ClaimInitiatingIntent MUST fail with ErrPaymentIntentDueNotPayable
		// (never an RLS, connection, or unexpected DB error).
		if !errors.Is(errClaim, postgres.ErrPaymentIntentDueNotPayable) {
			t.Fatalf("unexpected non-contention error in ClaimInitiatingIntent: %v (want errors.Is ErrPaymentIntentDueNotPayable)", errClaim)
		}
		if errB1 != nil && errB2 != nil {
			t.Fatalf("ClaimInitiatingIntent lost with ErrPaymentIntentDueNotPayable, yet neither bulk batch succeeded: b1=%v b2=%v claim=%v", errB1, errB2, errClaim)
		}
		// Atomic winning batch contains BOTH due1 (50000) and due2 (60000): verify both are paid with matching payments and allocations.
		if due1Status != "paid" || due1PayCnt != 1 || due1ActiveIntentCnt != 0 || due2Status != "paid" || due2PayCnt != 1 {
			t.Fatalf("bulk winner DB state invalid: due1=%q(pay=%d,activeIntents=%d) due2=%q(pay=%d)", due1Status, due1PayCnt, due1ActiveIntentCnt, due2Status, due2PayCnt)
		}
		for _, want := range []struct {
			dueID uuid.UUID
			amt   int64
		}{
			{due1, 50000},
			{due2, 60000},
		} {
			var payID uuid.UUID
			var payAmt, allocSum int64
			if err := pool.QueryRow(ctx, `SELECT id, amount FROM public.payments WHERE due_id = $1 AND property_id = $2`, want.dueID, propID).Scan(&payID, &payAmt); err != nil {
				t.Fatalf("fetch bulk winner payment for due %s: %v", want.dueID, err)
			}
			if payAmt != want.amt {
				t.Fatalf("bulk winner payment amount for due %s = %d, want %d", want.dueID, payAmt, want.amt)
			}
			if err := pool.QueryRow(ctx, `SELECT COALESCE(SUM(amount_paise), 0) FROM public.payment_allocations WHERE payment_id = $1 AND due_id = $2`, payID, want.dueID).Scan(&allocSum); err != nil || allocSum != want.amt {
				t.Fatalf("bulk winner allocation sum for due %s = %d (err=%v), want %d", want.dueID, allocSum, err, want.amt)
			}
		}
		if (batch1Status == "confirmed") == (batch2Status == "confirmed") {
			t.Fatalf("expected exactly one confirmed bulk batch, got b1=%q b2=%q", batch1Status, batch2Status)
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
	var whMatchedBy string
	var whPayAmt int64
	var whPayProp uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT matched_by, amount, property_id FROM public.payments WHERE due_id = $1`, dueWebhook).Scan(&whMatchedBy, &whPayAmt, &whPayProp); err != nil {
		t.Fatalf("fetch webhook payment: %v", err)
	}
	if whMatchedBy != string(domain.MatchedByCashfree) || whPayAmt != 70000 || whPayProp != propID {
		t.Fatalf("webhook payment mismatch: matched_by=%q amount=%d propID=%s", whMatchedBy, whPayAmt, whPayProp)
	}
	var whIntentStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM public.payment_intents WHERE provider_order_id = $1`, whOrderID).Scan(&whIntentStatus); err != nil {
		t.Fatalf("fetch webhook intent status: %v", err)
	}
	if whIntentStatus != string(domain.IntentPaid) {
		t.Fatalf("expected webhook intent terminal status %q, got %q", domain.IntentPaid, whIntentStatus)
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

	var preCreditBalance int64
	if err := pool.QueryRow(ctx, `SELECT credit_balance_paise FROM public.tenants WHERE id = $1`, tenant1).Scan(&preCreditBalance); err != nil {
		t.Fatalf("query pre-race tenant credit balance: %v", err)
	}

	// Deterministic production-path lock contention:
	// 1. Start ResolveUnmatchedReceiptAsCredit inside an open transaction so it acquires
	//    unmatched_gateway_receipts FOR UPDATE -> tenants FOR UPDATE (tenant1).
	// 2. Launch BulkCashService.Confirm targeting dueCredit (same tenant1).
	// 3. Observe via an independent observer connection that BulkConfirm's backend PID is
	//    waiting on wait_event_type='Lock' with pg_blocking_pids containing resolverPID on tenants.
	// 4. Commit resTx so BulkConfirm unblocks and completes.
	resTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin resolver tx: %v", err)
	}
	defer func() { _ = resTx.Rollback(ctx) }()

	var resolverPID int32
	if err := resTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&resolverPID); err != nil {
		t.Fatalf("resolver pg_backend_pid: %v", err)
	}
	creditPay, errCredit := payRepo.WithTx(resTx).ResolveUnmatchedReceiptAsCredit(ctx, receiptID, ownerID, "race-credit-"+runSuffix, "t6 deadlock suite")
	if isDeadlock(errCredit) {
		t.Fatalf("DEADLOCK (40P01) in ResolveUnmatchedReceiptAsCredit: %v", errCredit)
	}
	if errCredit != nil || creditPay == nil {
		t.Fatalf("ResolveUnmatchedReceiptAsCredit failed: pay=%v err=%v", creditPay, errCredit)
	}

	// Dedicated BulkConfirm pool tagged with application_name='t6-bulk-confirm' via pgxpool.ParseConfig
	// (bypassing NewPool's default application_name override) so pg_stat_activity unambiguously
	// identifies the BulkCashService.Confirm backend waiting on resolverPID.
	baseDSNC := testutil.RequireValidatedDB(t, 15*time.Second)
	uC, err := url.Parse(baseDSNC)
	if err != nil {
		t.Fatalf("parse baseDSNC: %v", err)
	}
	qC := uC.Query()
	qC.Set("application_name", "t6-bulk-confirm")
	uC.RawQuery = qC.Encode()
	cfgC, err := pgxpool.ParseConfig(uC.String())
	if err != nil {
		t.Fatalf("parse confirmPoolC config: %v", err)
	}
	cfgC.ConnConfig.RuntimeParams["application_name"] = "t6-bulk-confirm"
	confirmPoolC, err := pgxpool.NewWithConfig(ctx, cfgC)
	if err != nil {
		t.Fatalf("open confirmPoolC: %v", err)
	}
	t.Cleanup(confirmPoolC.Close)
	var appNameC string
	if err := confirmPoolC.QueryRow(ctx, `SELECT current_setting('application_name')`).Scan(&appNameC); err != nil || appNameC != "t6-bulk-confirm" {
		t.Fatalf("confirmPoolC application_name=%q (err=%v), want %q", appNameC, err, "t6-bulk-confirm")
	}
	bulkSvcC := payment.NewBulkCashService(payment.BulkCashConfig{
		Pool:       confirmPoolC,
		BulkRepo:   postgres.NewBulkMarkPaidRepo(confirmPoolC),
		DueRepo:    postgres.NewDueRepo(confirmPoolC),
		TenantRepo: postgres.NewTenantRepo(confirmPoolC),
		PayRepo:    postgres.NewPaymentRepo(confirmPoolC),
		EventRepo:  postgres.NewEventRepo(confirmPoolC),
		OutboxRepo: postgres.NewOutboxRepo(confirmPoolC),
		OTP:        authSvc,
	})

	bulkDone := make(chan error, 1)
	go func() {
		_, errB := bulkSvcC.Confirm(ctx, payment.BulkConfirmRequest{
			PropertyID: propID, ActorUserID: ownerID, ActorPhone: ownerPhone,
			BatchRef: prevC.BatchRef, OTP: otpC, IdempotencyKey: "race-credit-bulk-" + runSuffix,
		})
		bulkDone <- errB
	}()

	observedLockWait := false
	var observedQuery string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var blockedQuery string
		qErr := pool.QueryRow(ctx, `
			SELECT query
			FROM pg_stat_activity
			WHERE pid <> $1
			  AND application_name = 't6-bulk-confirm'
			  AND wait_event_type = 'Lock'
			  AND array_position(pg_blocking_pids(pid), $1) IS NOT NULL
			LIMIT 1`, resolverPID).Scan(&blockedQuery)
		if qErr == nil && strings.Contains(strings.ToLower(blockedQuery), "tenants") {
			observedLockWait = true
			observedQuery = blockedQuery
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !observedLockWait {
		t.Fatalf("did not observe t6-bulk-confirm waiting on resolverPID=%d lock on tenants (last query=%q)", resolverPID, observedQuery)
	}
	t.Logf("[#17(d) lock contention observed] app=t6-bulk-confirm resolver_pid=%d blocked_query=%q", resolverPID, observedQuery)

	if err := resTx.Commit(ctx); err != nil {
		t.Fatalf("commit resolver tx: %v", err)
	}
	var errBulkC error
	select {
	case errBulkC = <-bulkDone:
	case <-time.After(10 * time.Second):
		t.Fatalf("BulkConfirm did not finish within 10s after releasing resolver tx")
	}

	if isDeadlock(errBulkC) {
		t.Fatalf("DEADLOCK (40P01) in BulkConfirm during unmatched-receipt credit race: %v", errBulkC)
	}
	if errBulkC != nil {
		t.Fatalf("BulkConfirm in credit race failed: %v", errBulkC)
	}

	// Verify ALL final financial-state invariants after the race:
	// 1. dueCredit has status='paid' and exactly 1 cash payment for 40000 paise.
	var dueCreditStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM public.dues WHERE id = $1 AND property_id = $2 AND tenant_id = $3`, dueCredit, propID, tenant1).Scan(&dueCreditStatus); err != nil || dueCreditStatus != "paid" {
		t.Fatalf("dueCredit state invalid: status=%q err=%v", dueCreditStatus, err)
	}
	var cashPayID uuid.UUID
	var cashAmt int64
	var cashMatchedBy string
	var cashIsUnapplied bool
	var cashPayCnt int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE due_id = $1`, dueCredit).Scan(&cashPayCnt); err != nil || cashPayCnt != 1 {
		t.Fatalf("expected exactly 1 cash payment on dueCredit, got %d (err=%v)", cashPayCnt, err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT id, amount, matched_by, is_unapplied
		FROM public.payments
		WHERE due_id = $1 AND property_id = $2 AND tenant_id = $3`, dueCredit, propID, tenant1).Scan(&cashPayID, &cashAmt, &cashMatchedBy, &cashIsUnapplied); err != nil {
		t.Fatalf("fetch cash payment on dueCredit: %v", err)
	}
	if cashAmt != 40000 || cashMatchedBy != "cash" || cashIsUnapplied {
		t.Fatalf("cash payment mismatch: amt=%d matched_by=%q is_unapplied=%v", cashAmt, cashMatchedBy, cashIsUnapplied)
	}
	var cashAllocSum int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(SUM(amount_paise), 0) FROM public.payment_allocations WHERE payment_id = $1 AND due_id = $2`, cashPayID, dueCredit).Scan(&cashAllocSum); err != nil || cashAllocSum != 40000 {
		t.Fatalf("cash payment allocation sum = %d (err=%v), want 40000", cashAllocSum, err)
	}

	// 2. Receipt is resolved with action='credit' and references the newly created unapplied credit payment.
	var recStatus, recAction string
	var recPayID, recPropID, recTenantID uuid.UUID
	if err := pool.QueryRow(ctx, `
		SELECT status, resolution_action, payment_id, property_id, tenant_id
		FROM public.unmatched_gateway_receipts
		WHERE id = $1`, receiptID).Scan(&recStatus, &recAction, &recPayID, &recPropID, &recTenantID); err != nil {
		t.Fatalf("query resolved receipt: %v", err)
	}
	if recStatus != string(domain.ReceiptStatusResolved) || recAction != string(domain.ReceiptActionCredit) || recPayID != creditPay.ID || recPropID != propID || recTenantID != tenant1 {
		t.Fatalf("resolved receipt mismatch: status=%q action=%q payID=%s (want %s) propID=%s tenantID=%s",
			recStatus, recAction, recPayID, creditPay.ID, recPropID, recTenantID)
	}

	// 3. Unapplied credit payment has due_id IS NULL, is_unapplied = TRUE, amount = 25000, expected ownership.
	var crDueID *uuid.UUID
	var crIsUnapplied bool
	var crAmt int64
	var crPropID, crTenantID uuid.UUID
	if err := pool.QueryRow(ctx, `
		SELECT due_id, is_unapplied, amount, property_id, tenant_id
		FROM public.payments
		WHERE id = $1`, creditPay.ID).Scan(&crDueID, &crIsUnapplied, &crAmt, &crPropID, &crTenantID); err != nil {
		t.Fatalf("query unapplied credit payment: %v", err)
	}
	if crDueID != nil || !crIsUnapplied || crAmt != 25000 || crPropID != propID || crTenantID != tenant1 {
		t.Fatalf("credit payment mismatch: dueID=%v isUnapplied=%v amt=%d propID=%s tenantID=%s",
			crDueID, crIsUnapplied, crAmt, crPropID, crTenantID)
	}

	// 4. Tenant credit balance increased by exact 25000 paise.
	var postCreditBalance int64
	if err := pool.QueryRow(ctx, `SELECT credit_balance_paise FROM public.tenants WHERE id = $1 AND property_id = $2`, tenant1, propID).Scan(&postCreditBalance); err != nil {
		t.Fatalf("query post-race tenant credit balance: %v", err)
	}
	if postCreditBalance != preCreditBalance+25000 {
		t.Fatalf("tenant credit balance delta mismatch: pre=%d post=%d (want delta=25000)", preCreditBalance, postCreditBalance)
	}

	// 5. Ledger outbox contains entries for both the cash payment and unapplied credit payment.
	var outboxCnt int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM public.ledger_outbox_events
		WHERE property_id = $1 AND source_id = ANY($2::uuid[])`,
		propID, []uuid.UUID{cashPayID, creditPay.ID}).Scan(&outboxCnt); err != nil || outboxCnt != 2 {
		t.Fatalf("expected 2 ledger_outbox_events (cash + credit), got %d (err=%v)", outboxCnt, err)
	}
}
