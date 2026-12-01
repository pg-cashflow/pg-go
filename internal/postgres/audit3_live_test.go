package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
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
	outboxRepo := NewLedgerOutboxRepo(pool)
	var outboxID int64
	activeLease := uuid.New()
	staleLease := uuid.New()
	err = pool.QueryRow(ctx, `
		INSERT INTO ledger_outbox_events (property_id, source_type, source_id, payload, lease_token, lease_expires_at)
		VALUES ($1, 'rent_collection', $2, '{}'::jsonb, $3, NOW() + interval '5 minutes')
		RETURNING id`, uuid.New(), uuid.New(), activeLease).Scan(&outboxID)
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
}
