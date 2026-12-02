package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestAudit3_Live_OutboxLeaseAndEODQuarantine(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live database test in short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect to Postgres: %v", err))
	}
	defer pool.Close()

	// 1. Outbox FinalizeFailure with stale leaseToken returns ErrOutboxLeaseLost.
	ownerID := uuid.New()
	propID := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO users (id, phone, role, token_version) VALUES ($1, $2, 'owner', 1)`,
		ownerID, "+919933"+uuid.New().String()[:6])
	if err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'EOD Test PG', '123 Test St', '+919900000001', 'test@upi', 'EOD Owner', 'eod@test.com', $2)`,
		propID, uuid.NewString()[:8])
	if err != nil {
		t.Fatalf("seed property: %v", err)
	}

	outboxRepo := NewLedgerOutboxRepo(pool)
	var outboxID int64
	activeLease := uuid.New()
	staleLease := uuid.New()
	err = pool.QueryRow(ctx, `
		INSERT INTO ledger_outbox_events (property_id, event_type, source_id, payload, idempotency_key, lease_token, lease_expires_at)
		VALUES ($1, 'payment_mirror', $2, '{}'::jsonb, $3, $4, NOW() + interval '5 minutes')
		RETURNING id`, propID, uuid.New(), "audit3:"+uuid.NewString(), activeLease).Scan(&outboxID)
	if err != nil {
		t.Fatalf("seed ledger_outbox_events: %v", err)
	}
	nextRetry := time.Now().UTC().Add(time.Minute)
	if err := outboxRepo.FinalizeFailure(ctx, outboxID, staleLease, 1, "boom", &nextRetry, false); !errors.Is(err, ErrOutboxLeaseLost) {
		t.Fatalf("expected ErrOutboxLeaseLost on stale lease, got %v", err)
	}
	if err := outboxRepo.FinalizeFailure(ctx, outboxID, activeLease, 1, "boom", &nextRetry, false); err != nil {
		t.Fatalf("expected active lease FinalizeFailure to succeed, got %v", err)
	}

	// 2. EOD quarantine excludes debits, internal transfers, and reversals.
	reconDate := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	for _, row := range []struct {
		txnID      string
		rowType    string
		amount     int64
		internal   bool
		reversal   bool
	}{
		{"eod-credit-ok", "credit", 50000, false, false},
		{"eod-debit", "debit", 12000, false, false},
		{"eod-internal", "credit", 25000, true, false},
		{"eod-reversal", "credit", 8000, false, true},
	} {
		_, err = pool.Exec(ctx, `
			INSERT INTO bank_transactions (id, property_id, txn_id, dedup_hash, txn_date, row_type, amount_paise, status, is_internal_transfer, is_reversal)
			VALUES ($1, $2, $3, $4, '2026-11-15', $5, $6, 'unmatched', $7, $8)`,
			uuid.New(), propID, row.txnID, uuid.NewString(), row.rowType, row.amount, row.internal, row.reversal)
		if err != nil {
			t.Fatalf("seed bank_transaction %s: %v", row.txnID, err)
		}
	}
	balRepo := NewSettlementBalancerRepo(pool)
	bal, err := balRepo.ComputeDayAggregates(ctx, propID, reconDate)
	if err != nil {
		t.Fatalf("ComputeDayAggregates: %v", err)
	}
	if bal.UnappliedQuarantinePaise != 50000 {
		t.Fatalf("expected UnappliedQuarantinePaise=50000 (eligible credit only), got %d", bal.UnappliedQuarantinePaise)
	}
}

func TestAudit3_Live_PeriodCloseConcurrency(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live database test in short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect to Postgres: %v", err))
	}
	defer pool.Close()

	ownerID := uuid.New()
	propID := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO users (id, phone, role, token_version) VALUES ($1, $2, 'owner', 1)`,
		ownerID, "+919944"+uuid.New().String()[:6])
	if err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'Close Concurrency PG', '123 Test St', '+919900000002', 'test@upi', 'Close Owner', 'close@test.com', $2)`,
		propID, uuid.NewString()[:8])
	if err != nil {
		t.Fatalf("seed property: %v", err)
	}

	finRepo := NewFinanceRepo(pool)
	period := "2026-10"
	occurredAt := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	now := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	sourceID := uuid.New()

	lines := []domain.JournalLine{
		{
			ID:          uuid.New(),
			PropertyID:  propID,
			SourceType:  "rent_collection",
			SourceID:    sourceID,
			LineKind:    "bank_dr",
			AccountCode: domain.AcctBank,
			DebitPaise:  10000,
			OccurredAt:  occurredAt,
		},
		{
			ID:          uuid.New(),
			PropertyID:  propID,
			SourceType:  "rent_collection",
			SourceID:    sourceID,
			LineKind:    "rent_cr",
			AccountCode: domain.AcctRentRevenue,
			CreditPaise: 10000,
			OccurredAt:  occurredAt,
		},
	}
	tieOut := &domain.PeriodTieOut{
		ID:               uuid.New(),
		PropertyID:       propID,
		PeriodMonth:      period,
		ReconTotalPaise:  0,
		LedgerTotalPaise: 0,
		DifferencePaise:  0,
		Status:           "closed",
		ClosedAt:         &now,
	}

	var wg sync.WaitGroup
	var insertErr, closeErr error
	start := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		insertErr = finRepo.InsertJournal(ctx, lines)
	}()
	go func() {
		defer wg.Done()
		<-start
		closeErr = finRepo.SaveTieOut(ctx, tieOut)
	}()
	close(start)
	wg.Wait()

	// Invariant C-4: both cannot succeed together. Either:
	// - insert won first -> closeErr must fail (ledger total changed concurrently), OR
	// - close won first -> insertErr must fail (period is closed).
	if insertErr == nil && closeErr == nil {
		t.Fatalf("C-4 violation: concurrent journal insert and period close both succeeded")
	}
}
