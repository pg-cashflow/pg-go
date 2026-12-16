package jobs

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type stubLeaseManager struct {
	mu           sync.Mutex
	heldOwner    string
	gen          int64
	renewFn      func(ctx context.Context, lease *postgres.ResourceLease) (bool, error)
	releaseCount atomic.Int32
}

func (m *stubLeaseManager) TryAcquireLease(_ context.Context, resourceType, resourceID, owner string, _ time.Duration) (*postgres.ResourceLease, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.heldOwner != "" && m.heldOwner != owner {
		return nil, false, nil
	}
	m.heldOwner = owner
	m.gen++
	return &postgres.ResourceLease{
		ResourceType: resourceType,
		ResourceID:   resourceID,
		LeaseOwner:   owner,
		Generation:   m.gen,
	}, true, nil
}

func (m *stubLeaseManager) RenewLease(ctx context.Context, lease *postgres.ResourceLease, _ time.Duration) (bool, error) {
	if m.renewFn != nil {
		return m.renewFn(ctx, lease)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.heldOwner == lease.LeaseOwner && m.gen == lease.Generation, nil
}

func (m *stubLeaseManager) ReleaseLease(_ context.Context, lease *postgres.ResourceLease) error {
	m.releaseCount.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.heldOwner == lease.LeaseOwner && m.gen == lease.Generation {
		m.heldOwner = ""
	}
	return nil
}

func TestAcquireJobLockFenced_NormalLifecycleAndRelease(t *testing.T) {
	mgr := &stubLeaseManager{}
	jobCtx, release, acquired, err := acquireJobLockFencedWithManager(context.Background(), mgr, "test_job", 200*time.Millisecond, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !acquired {
		t.Fatal("expected lock to be acquired")
	}
	if jobCtx.Err() != nil {
		t.Fatalf("expected active jobCtx, got %v", jobCtx.Err())
	}

	if err := release(context.Background()); err != nil {
		t.Fatalf("release failed: %v", err)
	}
	// Idempotent release
	if err := release(context.Background()); err != nil {
		t.Fatalf("second release failed: %v", err)
	}
	if got := mgr.releaseCount.Load(); got != 1 {
		t.Fatalf("expected ReleaseLease once, got %d", got)
	}
	if jobCtx.Err() == nil {
		t.Fatal("expected jobCtx to be canceled after release")
	}
}

func TestAcquireJobLockFenced_LeaseLossCancelsJobContext(t *testing.T) {
	renewErr := errors.New("db connection lost")
	var attempts atomic.Int32
	mgr := &stubLeaseManager{
		renewFn: func(_ context.Context, _ *postgres.ResourceLease) (bool, error) {
			if attempts.Add(1) >= 2 {
				return false, renewErr
			}
			return true, nil
		},
	}

	jobCtx, release, acquired, err := acquireJobLockFencedWithManager(context.Background(), mgr, "fenced_job", 200*time.Millisecond, 10*time.Millisecond)
	if err != nil || !acquired {
		t.Fatalf("acquire failed: acquired=%v err=%v", acquired, err)
	}
	defer func() { _ = release(context.Background()) }()

	select {
	case <-jobCtx.Done():
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for jobCtx cancellation on lease renewal failure")
	}
}

func TestAcquireJobLockFenced_CompetingWorkerAndOwnershipTakeover(t *testing.T) {
	mgr := &stubLeaseManager{heldOwner: "other-host:999"}
	_, _, acquired, err := acquireJobLockFencedWithManager(context.Background(), mgr, "competing_job", 200*time.Millisecond, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if acquired {
		t.Fatal("expected competing worker not to acquire already-held lease")
	}

	// Now acquire cleanly, then simulate another worker stealing/taking over the lease;
	// renewal returns false and must cancel the first worker's jobCtx.
	mgr2 := &stubLeaseManager{}
	jobCtx, release, acquired, err := acquireJobLockFencedWithManager(context.Background(), mgr2, "takeover_job", 200*time.Millisecond, 10*time.Millisecond)
	if err != nil || !acquired {
		t.Fatalf("acquire failed: acquired=%v err=%v", acquired, err)
	}
	defer func() { _ = release(context.Background()) }()

	mgr2.mu.Lock()
	mgr2.heldOwner = "new-winner:123"
	mgr2.gen++
	mgr2.mu.Unlock()

	select {
	case <-jobCtx.Done():
	case <-time.After(1 * time.Second):
		t.Fatal("expected jobCtx cancellation when another worker took over the lease")
	}
}
