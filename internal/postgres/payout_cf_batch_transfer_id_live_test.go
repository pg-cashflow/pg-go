package postgres

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestLiveRecordBatchCFTransferIDFenced_LifecycleAndConcurrency(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live PG17 test in -short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipfIfDBRequired(t, "cannot connect to Postgres (%v), skipping live test", err)
	}
	defer pool.Close()

	if err := Migrate(ctx, pool, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	propID := uuid.New()
	ownerID := uuid.New()
	inviteCode := fmt.Sprintf("CF%06d", time.Now().UnixNano()%1000000)
	phone := fmt.Sprintf("+9198%08d", time.Now().UnixNano()%100000000)
	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'CF Transfer Test PG', '100 Test Rd', $2, 'owner@upi', 'Owner', 'cf@test.com', $3)`,
		propID, phone, inviteCode,
	); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM properties WHERE id = $1`, propID)
	}()

	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone, role, property_id) VALUES ($1, $2, 'owner', $3)`, ownerID, phone, propID); err != nil {
		t.Fatalf("insert owner: %v", err)
	}

	repo := NewPayoutRepo(pool).WithTxRole(DBRoleMaint)

	createBatch := func(tag string) *domain.PayoutBatch {
		t.Helper()
		b := &domain.PayoutBatch{
			PropertyID:       propID,
			BatchNumber:      fmt.Sprintf("CF-%s-%d", tag, time.Now().UnixNano()),
			FormatType:       "cashfree_v2",
			Status:           domain.BatchProcessing,
			TotalAmountPaise: 100000,
			ItemCount:        1,
			CreatedBy:        ownerID,
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO payout_batches (id, property_id, batch_number, format_type, status, total_amount_paise, item_count, created_by)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7)`,
			b.PropertyID, b.BatchNumber, b.FormatType, b.Status, b.TotalAmountPaise, b.ItemCount, b.CreatedBy,
		); err != nil {
			t.Fatalf("insert batch %s: %v", tag, err)
		}
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT id FROM payout_batches WHERE batch_number = $1`, b.BatchNumber).Scan(&id); err != nil {
			t.Fatalf("lookup batch %s: %v", tag, err)
		}
		got, err := repo.GetBatchByID(ctx, id)
		if err != nil {
			t.Fatalf("GetBatchByID %s: %v", tag, err)
		}
		return got
	}

	t.Run("Persist_ReadBack_Idempotent_Conflict_Empty_And_Missing", func(t *testing.T) {
		batch := createBatch("lifecycle")
		lease, acquired, err := repo.TryLockBatchDispatch(ctx, batch.ID)
		if err != nil || !acquired {
			t.Fatalf("TryLockBatchDispatch: acquired=%v err=%v", acquired, err)
		}
		defer lease.Unlock()

		// Empty/whitespace rejected.
		if err := repo.RecordBatchCFTransferIDFenced(ctx, lease, "   "); !errors.Is(err, domain.ErrInvalidCFBatchTransferID) {
			t.Fatalf("expected ErrInvalidCFBatchTransferID, got %v", err)
		}

		// First valid ID persists.
		if err := repo.RecordBatchCFTransferIDFenced(ctx, lease, "CF-123"); err != nil {
			t.Fatalf("first RecordBatchCFTransferIDFenced: %v", err)
		}

		// Read path returns persisted ID via GetBatchByID and ListBatchesByProperty.
		got, err := repo.GetBatchByID(ctx, batch.ID)
		if err != nil {
			t.Fatalf("GetBatchByID: %v", err)
		}
		if got.CFBatchTransferID == nil || *got.CFBatchTransferID != "CF-123" {
			t.Fatalf("GetBatchByID: expected CF-123, got %v", got.CFBatchTransferID)
		}
		list, err := repo.ListBatchesByProperty(ctx, propID)
		if err != nil {
			t.Fatalf("ListBatchesByProperty: %v", err)
		}
		found := false
		for _, item := range list {
			if item.ID == batch.ID {
				found = true
				if item.CFBatchTransferID == nil || *item.CFBatchTransferID != "CF-123" {
					t.Fatalf("ListBatchesByProperty: expected CF-123, got %v", item.CFBatchTransferID)
				}
			}
		}
		if !found {
			t.Fatalf("batch %s not found in ListBatchesByProperty", batch.ID)
		}

		// Same ID repeated is idempotent.
		if err := repo.RecordBatchCFTransferIDFenced(ctx, lease, "CF-123"); err != nil {
			t.Fatalf("idempotent repeat failed: %v", err)
		}

		// Conflicting ID is rejected and preserves CF-123.
		if err := repo.RecordBatchCFTransferIDFenced(ctx, lease, "CF-456"); !errors.Is(err, domain.ErrCFBatchTransferIDConflict) {
			t.Fatalf("expected ErrCFBatchTransferIDConflict, got %v", err)
		}
		afterConflict, err := repo.GetBatchByID(ctx, batch.ID)
		if err != nil || afterConflict.CFBatchTransferID == nil || *afterConflict.CFBatchTransferID != "CF-123" {
			t.Fatalf("expected CF-123 preserved after conflict, got %v (err=%v)", afterConflict.CFBatchTransferID, err)
		}

		// Missing batch returns pgx.ErrNoRows (distinct from stale lease and conflict).
		ghostID := uuid.New()
		leaseMgr := NewResourceLeaseManager(pool)
		ghostResLease, ghostAcquired, err := leaseMgr.TryAcquireLease(ctx, "payout_batch", ghostID.String(), "worker-a", 30*time.Second)
		if err != nil || !ghostAcquired {
			t.Fatalf("acquire ghost lease: acquired=%v err=%v", ghostAcquired, err)
		}
		defer func() { _ = leaseMgr.ReleaseLease(context.Background(), ghostResLease) }()
		ghostLease := &PayoutDispatchLease{
			BatchID:    ghostID,
			Generation: ghostResLease.Generation,
			Lease:      ghostResLease,
			Ctx:        ctx,
		}
		if err := repo.RecordBatchCFTransferIDFenced(ctx, ghostLease, "CF-GHOST"); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("expected pgx.ErrNoRows for missing batch, got %v", err)
		}
	})

	t.Run("Concurrent_SameID_And_ConflictingID", func(t *testing.T) {
		// Same ID concurrently.
		batchSame := createBatch("conc-same")
		leaseSame, acquiredSame, err := repo.TryLockBatchDispatch(ctx, batchSame.ID)
		if err != nil || !acquiredSame {
			t.Fatalf("acquire leaseSame: acquired=%v err=%v", acquiredSame, err)
		}
		defer leaseSame.Unlock()

		start := make(chan struct{})
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				errs[idx] = repo.RecordBatchCFTransferIDFenced(ctx, leaseSame, "CF-SAME")
			}(i)
		}
		close(start)
		wg.Wait()
		for i, e := range errs {
			if e != nil {
				t.Fatalf("concurrent same-ID goroutine %d failed: %v", i, e)
			}
		}

		// Conflicting IDs concurrently.
		batchDiff := createBatch("conc-diff")
		leaseDiff, acquiredDiff, err := repo.TryLockBatchDispatch(ctx, batchDiff.ID)
		if err != nil || !acquiredDiff {
			t.Fatalf("acquire leaseDiff: acquired=%v err=%v", acquiredDiff, err)
		}
		defer leaseDiff.Unlock()

		start2 := make(chan struct{})
		diffErrs := make([]error, 2)
		ids := []string{"CF-AAA", "CF-BBB"}
		var wg2 sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg2.Add(1)
			go func(idx int) {
				defer wg2.Done()
				<-start2
				diffErrs[idx] = repo.RecordBatchCFTransferIDFenced(ctx, leaseDiff, ids[idx])
			}(i)
		}
		close(start2)
		wg2.Wait()

		successes, conflicts := 0, 0
		for _, e := range diffErrs {
			switch {
			case e == nil:
				successes++
			case errors.Is(e, domain.ErrCFBatchTransferIDConflict):
				conflicts++
			default:
				t.Fatalf("unexpected concurrent conflict error: %v", e)
			}
		}
		if successes != 1 || conflicts != 1 {
			t.Fatalf("expected 1 success and 1 conflict, got successes=%d conflicts=%d (%v)", successes, conflicts, diffErrs)
		}
	})

	t.Run("Crisis_ReplicaA_Records_LosesLease_ReplicaB_Conflicts_And_Polls", func(t *testing.T) {
		batch := createBatch("crisis")
		leaseA, acquiredA, err := repo.TryLockBatchDispatch(ctx, batch.ID)
		if err != nil || !acquiredA {
			t.Fatalf("replica A acquire: acquired=%v err=%v", acquiredA, err)
		}
		if err := repo.RecordBatchCFTransferIDFenced(ctx, leaseA, "CF-123"); err != nil {
			t.Fatalf("replica A record CF-123: %v", err)
		}
		// Replica A loses lease; Replica B takes over with next fencing generation.
		leaseA.Unlock()
		leaseB, acquiredB, err := repo.TryLockBatchDispatch(ctx, batch.ID)
		if err != nil || !acquiredB {
			t.Fatalf("replica B acquire: acquired=%v err=%v", acquiredB, err)
		}
		defer leaseB.Unlock()

		// Stale Replica A (both cancelled local context and uncancelled split-brain context) is rejected with ErrStaleDispatchLease.
		if err := repo.RecordBatchCFTransferIDFenced(ctx, leaseA, "CF-123"); !errors.Is(err, domain.ErrStaleDispatchLease) {
			t.Fatalf("expected stale replica A (cancelled ctx) ErrStaleDispatchLease, got %v", err)
		}
		staleUncancelled := *leaseA
		staleUncancelled.Ctx = ctx
		if err := repo.RecordBatchCFTransferIDFenced(ctx, &staleUncancelled, "CF-STALE"); !errors.Is(err, domain.ErrStaleDispatchLease) {
			t.Fatalf("expected stale replica A (uncancelled split-brain ctx) ErrStaleDispatchLease, got %v", err)
		}
		// Mismatched generation on an otherwise active resource lease is rejected by payout_batches SQL fencing.
		badGenLease := *leaseB
		badGenLease.Generation = leaseB.Generation - 1
		if err := repo.RecordBatchCFTransferIDFenced(ctx, &badGenLease, "CF-BADGEN"); !errors.Is(err, domain.ErrStaleDispatchLease) {
			t.Fatalf("expected mismatched generation ErrStaleDispatchLease, got %v", err)
		}
		// Replica B attempting conflicting CF-456 is rejected with ErrCFBatchTransferIDConflict.
		if err := repo.RecordBatchCFTransferIDFenced(ctx, leaseB, "CF-456"); !errors.Is(err, domain.ErrCFBatchTransferIDConflict) {
			t.Fatalf("expected replica B ErrCFBatchTransferIDConflict, got %v", err)
		}
		// Replica B polling same ID CF-123 succeeds idempotently.
		if err := repo.RecordBatchCFTransferIDFenced(ctx, leaseB, "CF-123"); err != nil {
			t.Fatalf("expected replica B idempotent CF-123 poll to succeed, got %v", err)
		}
		finalBatch, err := repo.GetBatchByID(ctx, batch.ID)
		if err != nil || finalBatch.CFBatchTransferID == nil || *finalBatch.CFBatchTransferID != "CF-123" {
			t.Fatalf("expected CF-123 preserved, got %v (err=%v)", finalBatch.CFBatchTransferID, err)
		}
	})
}
