package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestLiveKYCInboxRepo_C3TEST02_RetentionAndSkipLocked verifies
// PurgeProcessedInbox against a live PostgreSQL >= 17 disposable test database:
//   - Skips cleanly when TEST_DATABASE_URL is absent (via setupLiveTestPool).
//   - Rejects PostgreSQL < 17 (via testutil.ValidateLiveTestPool).
//   - Seeds all 6 inbox statuses older than 30 days plus recent/null edge cases.
//   - Verifies FOR UPDATE SKIP LOCKED skips a row locked by another transaction.
//   - Verifies exact deletion counts and surviving rows.
//
// NOTE: A skipped run is NOT a passed integration gate. Execute with
// TEST_DATABASE_URL pointing to an allowlisted PostgreSQL >= 17 test DB.
func TestLiveKYCInboxRepo_C3TEST02_RetentionAndSkipLocked(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 30*time.Second)
	if pool == nil {
		return
	}

	ctx := context.Background()
	repo := NewKYCInboxRepo(pool, NewKYCRepo(pool))
	prefix := "c3test02_" + uuid.New().String() + "_"

	aged := time.Now().UTC().Add(-45 * 24 * time.Hour)
	recent := time.Now().UTC().Add(-5 * 24 * time.Hour)

	type seedRow struct {
		name        string
		status      string
		receivedAt  time.Time
		processedAt *time.Time
		wantDeleted bool
	}
	seeds := []seedRow{
		{name: "aged_processed", status: "processed", receivedAt: aged, processedAt: &aged, wantDeleted: true},
		{name: "aged_processed_locked", status: "processed", receivedAt: aged, processedAt: &aged, wantDeleted: false},
		{name: "aged_processed_null_ts", status: "processed", receivedAt: aged, processedAt: nil, wantDeleted: false},
		{name: "recent_processed", status: "processed", receivedAt: recent, processedAt: &recent, wantDeleted: false},
		{name: "aged_duplicate", status: "duplicate", receivedAt: aged, processedAt: &aged, wantDeleted: true},
		{name: "aged_duplicate_null_ts", status: "duplicate", receivedAt: aged, processedAt: nil, wantDeleted: true},
		{name: "aged_received", status: "received", receivedAt: aged, processedAt: nil, wantDeleted: false},
		{name: "aged_processing", status: "processing", receivedAt: aged, processedAt: nil, wantDeleted: false},
		{name: "aged_failed", status: "failed", receivedAt: aged, processedAt: nil, wantDeleted: false},
		{name: "aged_dead_letter", status: "dead_letter", receivedAt: aged, processedAt: &aged, wantDeleted: false},
	}

	idsByName := make(map[string]int64, len(seeds))
	var insertedIDs []int64
	t.Cleanup(func() {
		if len(insertedIDs) > 0 {
			_, _ = pool.Exec(context.Background(), `DELETE FROM kyc_webhook_inbox WHERE id = ANY($1)`, insertedIDs)
		}
	})

	for _, s := range seeds {
		hash := fmt.Sprintf("%s%s", prefix, s.name)
		var id int64
		err := pool.QueryRow(ctx, `
			INSERT INTO kyc_webhook_inbox (
				provider, event_hash, event_timestamp, processing_status,
				received_at, processed_at, payload
			) VALUES ('cashfree', $1, $2, $3, $4, $5, '{}'::jsonb)
			RETURNING id`,
			hash, fmt.Sprintf("%d", s.receivedAt.Unix()), s.status, s.receivedAt, s.processedAt,
		).Scan(&id)
		if err != nil {
			t.Fatalf("seed %s: %v", s.name, err)
		}
		idsByName[s.name] = id
		insertedIDs = append(insertedIDs, id)
	}

	// Hold a FOR UPDATE lock on aged_processed_locked in a concurrent transaction
	// to prove FOR UPDATE SKIP LOCKED skips it without blocking or deleting.
	lockTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin lock tx: %v", err)
	}
	defer func() { _ = lockTx.Rollback(context.Background()) }()

	var lockedID int64
	if err := lockTx.QueryRow(ctx, `SELECT id FROM kyc_webhook_inbox WHERE id = $1 FOR UPDATE`, idsByName["aged_processed_locked"]).Scan(&lockedID); err != nil {
		t.Fatalf("lock aged_processed_locked: %v", err)
	}

	purgeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	deleted, err := repo.PurgeProcessedInbox(purgeCtx, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("PurgeProcessedInbox: %v", err)
	}
	// Note: database may contain pre-existing aged rows; verify our seeded rows explicitly
	// and require deleted >= expected count among our seeded rows (3).
	if deleted < 3 {
		t.Fatalf("expected at least 3 seeded rows deleted, got deleted=%d", deleted)
	}

	_ = lockTx.Rollback(ctx)

	for _, s := range seeds {
		var count int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM kyc_webhook_inbox WHERE id = $1`, idsByName[s.name]).Scan(&count); err != nil {
			t.Fatalf("check %s: %v", s.name, err)
		}
		if s.wantDeleted && count != 0 {
			t.Errorf("row %s (status=%s) should have been purged, still exists", s.name, s.status)
		}
		if !s.wantDeleted && count != 1 {
			t.Errorf("row %s (status=%s) must NOT be purged, got count=%d", s.name, s.status, count)
		}
	}
}
