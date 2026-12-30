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
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

func waitForPGBlock(ctx context.Context, pool *pgxpool.Pool, blockedPID, blockerPID int32, timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var blocked bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_stat_activity
				WHERE pid = $1
				  AND wait_event_type = 'Lock'
				  AND array_position(pg_blocking_pids(pid), $2) IS NOT NULL
			)`, blockedPID, blockerPID).Scan(&blocked)
		if err != nil {
			return false, err
		}
		if blocked {
			return true, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false, nil
}

// TestLivePostgres_Capability_2PL_MutationPrecedesRevocation verifies that when a manager mutation
// acquires Level 1 (users FOR SHARE) and Level 2 (manager_capabilities FOR SHARE) first,
// a concurrent owner revocation transaction deterministically blocks on PostgreSQL lock wait
// until the mutation commits cleanly, after which revocation commits and disables the capability.
func TestLivePostgres_Capability_2PL_MutationPrecedesRevocation(t *testing.T) {
	pool, cfg := setupLiveTestPool(t, 30*time.Second)
	if pool == nil || cfg == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := Migrate(ctx, pool, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}

	propID := uuid.New()
	managerID := uuid.New()
	ownerID := uuid.New()
	inviteCode := fmt.Sprintf("C2PL%s", uuid.New().String()[:7])

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM manager_capabilities WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM users WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	// 1. Seed Property
	_, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code, payment_mode)
		VALUES ($1, '2PL Test PG', '123 Lock St', '+919999988888', 'owner@upi', 'Owner', 'c2pl@test.com', $2, 'manual')
		ON CONFLICT (id) DO NOTHING`, propID, inviteCode)
	if err != nil {
		t.Fatalf("insert property: %v", err)
	}

	// 2. Seed Users
	n := time.Now().UnixNano()
	mPhone := fmt.Sprintf("+9191%08d", n%100000000)
	oPhone := fmt.Sprintf("+9192%08d", (n+1)%100000000)
	_, err = pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, property_id)
		VALUES ($1, $2, 'manager', $3), ($4, $5, 'owner', $3)`,
		managerID, mPhone, propID, ownerID, oPhone)
	if err != nil {
		t.Fatalf("insert users: %v", err)
	}

	// Explicit role-aware RLS scopes (required by 157_auth_rls_and_session_invalidation.sql).
	managerCtx := requestscope.WithRole(
		requestscope.WithUserID(requestscope.WithPropertyID(ctx, propID), managerID),
		"manager",
	)
	ownerCtx := requestscope.WithRole(
		requestscope.WithUserID(requestscope.WithPropertyID(ctx, propID), ownerID),
		"owner",
	)

	repo := NewCapabilityRepo(pool)

	// 3. Grant capability to manager
	if err := repo.Grant(ctx, propID, managerID, "expenses.post", ownerID); err != nil {
		t.Fatalf("grant capability: %v", err)
	}

	tx1Locked := make(chan struct{})
	tx1PIDCh := make(chan int32, 1)
	tx2Started := make(chan int32, 1)
	releaseTx1 := make(chan struct{})
	tx1Committed := make(chan time.Time, 1)
	tx2Committed := make(chan time.Time, 1)

	var tx1Err, tx2Err error
	var wg sync.WaitGroup
	wg.Add(2)

	// Goroutine 1: Manager mutation transaction (Tx 1)
	go func() {
		defer wg.Done()
		var lockedClosed bool
		closeLocked := func() {
			if !lockedClosed {
				lockedClosed = true
				close(tx1Locked)
			}
		}
		defer closeLocked()
		tx1Err = WithinTx(managerCtx, pool, func(tx pgx.Tx) error {
			var pid int32
			if err := tx.QueryRow(managerCtx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				return fmt.Errorf("tx1 pg_backend_pid: %w", err)
			}
			// Level 1 (users FOR SHARE) -> Level 2 (manager_capabilities FOR SHARE)
			if err := AssertCapabilityTx(managerCtx, tx, propID, managerID, "manager", "expenses.post"); err != nil {
				return fmt.Errorf("assert capability: %w", err)
			}
			tx1PIDCh <- pid
			closeLocked()

			select {
			case <-releaseTx1:
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		})
		if tx1Err == nil {
			tx1Committed <- time.Now()
		}
		close(tx1Committed)
	}()

	// Goroutine 2: Owner revocation transaction (Tx 2)
	go func() {
		defer wg.Done()
		defer close(tx2Started)

		select {
		case <-tx1Locked:
		case <-ctx.Done():
			tx2Err = ctx.Err()
			return
		}
		if tx1Err != nil {
			return
		}

		tx2Err = WithinTx(ownerCtx, pool, func(tx pgx.Tx) error {
			var pid int32
			if err := tx.QueryRow(ownerCtx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				return fmt.Errorf("tx2 pg_backend_pid: %w", err)
			}
			tx2Started <- pid
			return repo.RevokeTx(ownerCtx, tx, propID, managerID, "expenses.post")
		})
		if tx2Err == nil {
			tx2Committed <- time.Now()
		}
		close(tx2Committed)
	}()

	// Wait for Tx 1 PID (if Tx 1 fails early, unblock immediately rather than deadlocking).
	var tx1PID, tx2PID int32
	select {
	case <-tx1Locked:
		select {
		case tx1PID = <-tx1PIDCh:
		default:
		}
	case <-ctx.Done():
		close(releaseTx1)
		t.Fatalf("timed out waiting for Tx 1 to acquire capability locks: %v", ctx.Err())
	}
	if tx1PID != 0 {
		select {
		case pid, ok := <-tx2Started:
			if ok {
				tx2PID = pid
			}
		case <-ctx.Done():
			close(releaseTx1)
			t.Fatalf("timed out waiting for Tx 2 to start: %v", ctx.Err())
		}
		if tx2PID != 0 {
			blocked, obsErr := waitForPGBlock(ctx, pool, tx2PID, tx1PID, 5*time.Second)
			close(releaseTx1)
			if obsErr != nil {
				t.Fatalf("observe Tx 2 blocked by Tx 1: %v", obsErr)
			}
			if !blocked {
				t.Fatalf("expected Tx 2 (pid=%d) to wait on Tx 1 (pid=%d) lock", tx2PID, tx1PID)
			}
		} else {
			close(releaseTx1)
		}
	} else {
		close(releaseTx1)
	}

	wg.Wait()

	if tx1Err != nil {
		t.Fatalf("Tx 1 (mutation) failed unexpectedly: %v", tx1Err)
	}
	if tx2Err != nil {
		t.Fatalf("Tx 2 (revocation) failed unexpectedly: %v", tx2Err)
	}

	t1, ok1 := <-tx1Committed
	t2, ok2 := <-tx2Committed
	if !ok1 || !ok2 {
		t.Fatalf("expected both transactions to record commit timestamps (ok1=%v ok2=%v)", ok1, ok2)
	}
	if t2.Before(t1) {
		t.Fatalf("expected revocation commit (%v) after mutation commit (%v)", t2, t1)
	}

	// Verify capability is now revoked in durable state
	active, err := repo.HasActive(ownerCtx, propID, managerID, "expenses.post")
	if err != nil {
		t.Fatalf("check active capability: %v", err)
	}
	if active {
		t.Fatalf("expected capability to be revoked after Tx 2 commit")
	}
}

// TestLivePostgres_Capability_2PL_ConcurrentRevocation_BlocksAndDenies verifies that when an owner
// revocation acquires Level 1 (users FOR UPDATE) first, a concurrent manager mutation
// deterministically blocks on Level 1 (users FOR SHARE), unblocks after revocation commit,
// sees revoked status, and fails closed with ErrCapabilityDenied.
func TestLivePostgres_Capability_2PL_ConcurrentRevocation_BlocksAndDenies(t *testing.T) {
	pool, cfg := setupLiveTestPool(t, 30*time.Second)
	if pool == nil || cfg == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := Migrate(ctx, pool, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}

	propID := uuid.New()
	managerID := uuid.New()
	ownerID := uuid.New()
	inviteCode := fmt.Sprintf("CBLK%s", uuid.New().String()[:7])

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM manager_capabilities WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM users WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	// 1. Seed Property
	_, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code, payment_mode)
		VALUES ($1, '2PL Block Test PG', '456 Block Ave', '+919999988889', 'owner@upi', 'Owner', 'cblk@test.com', $2, 'manual')
		ON CONFLICT (id) DO NOTHING`, propID, inviteCode)
	if err != nil {
		t.Fatalf("insert property: %v", err)
	}

	// 2. Seed Users
	n := time.Now().UnixNano()
	mPhone := fmt.Sprintf("+9193%08d", n%100000000)
	oPhone := fmt.Sprintf("+9194%08d", (n+2)%100000000)
	_, err = pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, property_id)
		VALUES ($1, $2, 'manager', $3), ($4, $5, 'owner', $3)`,
		managerID, mPhone, propID, ownerID, oPhone)
	if err != nil {
		t.Fatalf("insert users: %v", err)
	}

	managerCtx := requestscope.WithRole(
		requestscope.WithUserID(requestscope.WithPropertyID(ctx, propID), managerID),
		"manager",
	)
	ownerCtx := requestscope.WithRole(
		requestscope.WithUserID(requestscope.WithPropertyID(ctx, propID), ownerID),
		"owner",
	)

	repo := NewCapabilityRepo(pool)

	// 3. Grant capability to manager
	if err := repo.Grant(ctx, propID, managerID, "expenses.post", ownerID); err != nil {
		t.Fatalf("grant capability: %v", err)
	}

	tx2Locked := make(chan struct{})
	tx2PIDCh := make(chan int32, 1)
	tx1Started := make(chan int32, 1)
	releaseTx2 := make(chan struct{})

	var tx1Err, tx2Err error
	var wg sync.WaitGroup
	wg.Add(2)

	// Goroutine 2: Owner revocation transaction (Tx 2) acquiring Level 1 FOR UPDATE first
	go func() {
		defer wg.Done()
		var lockedClosed bool
		closeLocked := func() {
			if !lockedClosed {
				lockedClosed = true
				close(tx2Locked)
			}
		}
		defer closeLocked()
		tx2Err = WithinTx(ownerCtx, pool, func(tx pgx.Tx) error {
			var pid int32
			if err := tx.QueryRow(ownerCtx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				return fmt.Errorf("tx2 pg_backend_pid: %w", err)
			}
			if err := repo.RevokeTx(ownerCtx, tx, propID, managerID, "expenses.post"); err != nil {
				return err
			}
			tx2PIDCh <- pid
			closeLocked()

			select {
			case <-releaseTx2:
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		})
	}()

	// Goroutine 1: Manager mutation transaction (Tx 1) attempting Level 1 FOR SHARE
	go func() {
		defer wg.Done()
		defer close(tx1Started)

		select {
		case <-tx2Locked:
		case <-ctx.Done():
			tx1Err = ctx.Err()
			return
		}
		if tx2Err != nil {
			return
		}

		tx1Err = WithinTx(managerCtx, pool, func(tx pgx.Tx) error {
			var pid int32
			if err := tx.QueryRow(managerCtx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				return fmt.Errorf("tx1 pg_backend_pid: %w", err)
			}
			tx1Started <- pid
			return AssertCapabilityTx(managerCtx, tx, propID, managerID, "manager", "expenses.post")
		})
	}()

	var tx2PID, tx1PID int32
	select {
	case <-tx2Locked:
		select {
		case tx2PID = <-tx2PIDCh:
		default:
		}
	case <-ctx.Done():
		close(releaseTx2)
		t.Fatalf("timed out waiting for Tx 2 to acquire revocation lock: %v", ctx.Err())
	}
	if tx2PID != 0 {
		select {
		case pid, ok := <-tx1Started:
			if ok {
				tx1PID = pid
			}
		case <-ctx.Done():
			close(releaseTx2)
			t.Fatalf("timed out waiting for Tx 1 to start: %v", ctx.Err())
		}
		if tx1PID != 0 {
			blocked, obsErr := waitForPGBlock(ctx, pool, tx1PID, tx2PID, 5*time.Second)
			close(releaseTx2)
			if obsErr != nil {
				t.Fatalf("observe Tx 1 blocked by Tx 2: %v", obsErr)
			}
			if !blocked {
				t.Fatalf("expected Tx 1 (pid=%d) to wait on Tx 2 (pid=%d) lock", tx1PID, tx2PID)
			}
		} else {
			close(releaseTx2)
		}
	} else {
		close(releaseTx2)
	}

	wg.Wait()

	if tx2Err != nil {
		t.Fatalf("Tx 2 (revocation) failed: %v", tx2Err)
	}
	if !errors.Is(tx1Err, ErrCapabilityDenied) {
		t.Fatalf("expected Tx 1 to fail with ErrCapabilityDenied, got: %v", tx1Err)
	}
	active, err := repo.HasActive(ownerCtx, propID, managerID, "expenses.post")
	if err != nil {
		t.Fatalf("check active capability: %v", err)
	}
	if active {
		t.Fatalf("expected capability to remain revoked after Tx 2 commit")
	}
}
