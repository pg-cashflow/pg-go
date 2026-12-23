package app

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/api"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

// Compile-time check for F-01: production AuthIdentityRepo must implement MFAElevationLookup.
var _ auth.MFAElevationLookup = (*postgres.AuthIdentityRepo)(nil)

func TestInitAuthAuditOutbox(t *testing.T) {
	t.Run("missing spool path fails in staging and production", func(t *testing.T) {
		for _, env := range []string{"staging", "production", "STAGING", " Production "} {
			if _, err := initAuthAuditOutbox(env, ""); err == nil {
				t.Fatalf("expected initAuthAuditOutbox(%q, \"\") to fail", env)
			}
		}
	})

	t.Run("valid spool path reloads persisted events across restarts", func(t *testing.T) {
		spoolPath := filepath.Join(t.TempDir(), "auth-audit-spool.jsonl")
		outbox1, err := initAuthAuditOutbox("staging", spoolPath)
		if err != nil {
			t.Fatalf("initAuthAuditOutbox 1 error: %v", err)
		}
		evID := uuid.New()
		if err := outbox1.Enqueue(postgres.AuthAuditEvent{
			ID:        evID,
			EventType: "auth.login",
			Outcome:   "success",
		}); err != nil {
			t.Fatalf("Enqueue error: %v", err)
		}

		// Simulate process restart by re-initializing from the same spool path.
		outbox2, err := initAuthAuditOutbox("staging", spoolPath)
		if err != nil {
			t.Fatalf("initAuthAuditOutbox 2 error: %v", err)
		}
		if outbox2.PendingCount() != 1 {
			t.Fatalf("expected 1 reloaded pending event, got %d", outbox2.PendingCount())
		}
		var _ *api.AuthAuditDurableOutbox = outbox2
	})
}

type fakeAuditFlushStore struct {
	mu     sync.Mutex
	events []postgres.AuthAuditEvent
	err    error
}

func (f *fakeAuditFlushStore) Record(_ context.Context, ev postgres.AuthAuditEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.events = append(f.events, ev)
	return nil
}

func TestAuthAuditOutbox_PeriodicWorkerAndShutdownFlushLifecycle(t *testing.T) {
	t.Run("periodic worker flushes events and records worker health", func(t *testing.T) {
		spoolPath := filepath.Join(t.TempDir(), "periodic.jsonl")
		outbox, err := initAuthAuditOutbox("staging", spoolPath)
		if err != nil {
			t.Fatalf("initAuthAuditOutbox: %v", err)
		}
		if err := outbox.Enqueue(postgres.AuthAuditEvent{
			ID:        uuid.New(),
			EventType: "auth.login",
			Outcome:   "success",
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}

		store := &fakeAuditFlushStore{}
		health := newWorkerHealthRegistry()
		workerDone := make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())

		startAuthAuditOutboxWorker(ctx, outbox, store, health, slogDefault(), 10*time.Millisecond, workerDone)

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if outbox.PendingCount() == 0 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		cancel()
		<-workerDone

		if outbox.PendingCount() != 0 {
			t.Fatalf("expected periodic worker to flush all events, remaining=%d", outbox.PendingCount())
		}
		snap := health.Snapshot()
		if st, ok := snap["auth_audit_outbox"]; !ok || !st.Healthy {
			t.Fatalf("expected healthy auth_audit_outbox worker status, got %+v", snap)
		}
	})

	t.Run("shutdown flush waits for worker exit and flushes remaining events", func(t *testing.T) {
		spoolPath := filepath.Join(t.TempDir(), "shutdown.jsonl")
		outbox, err := initAuthAuditOutbox("staging", spoolPath)
		if err != nil {
			t.Fatalf("initAuthAuditOutbox: %v", err)
		}
		if err := outbox.Enqueue(postgres.AuthAuditEvent{
			ID:        uuid.New(),
			EventType: "auth.logout",
			Outcome:   "success",
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}

		store := &fakeAuditFlushStore{}
		workerDone := make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())

		// Use a long ticker so periodic tick does not fire before shutdown.
		startAuthAuditOutboxWorker(ctx, outbox, store, newWorkerHealthRegistry(), slogDefault(), time.Hour, workerDone)

		cancel()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutdownCancel()
		if err := waitAndFlushAuthAuditOutbox(shutdownCtx, true, workerDone, outbox, store, slogDefault()); err != nil {
			t.Fatalf("waitAndFlushAuthAuditOutbox error: %v", err)
		}
		if outbox.PendingCount() != 0 {
			t.Fatalf("expected shutdown flush to drain outbox, remaining=%d", outbox.PendingCount())
		}
	})

	t.Run("shutdown flush skips when worker does not stop before deadline", func(t *testing.T) {
		outbox, _ := initAuthAuditOutbox("development", "")
		_ = outbox.Enqueue(postgres.AuthAuditEvent{ID: uuid.New(), EventType: "auth.login", Outcome: "success"})
		neverClosed := make(chan struct{})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		err := waitAndFlushAuthAuditOutbox(ctx, true, neverClosed, outbox, &fakeAuditFlushStore{}, slogDefault())
		if err == nil {
			t.Fatal("expected deadline error when worker does not stop")
		}
		if outbox.PendingCount() != 1 {
			t.Fatalf("expected event to remain in outbox when flush skipped, got %d", outbox.PendingCount())
		}
	})
}

func TestAppCheckEnabled(t *testing.T) {
	cases := []struct {
		env      string
		explicit bool
		want     bool
	}{
		{"development", false, false},
		{"development", true, true},
		{"staging", false, true},
		{"STAGING", false, true},
		{"production", false, true},
		{" Production ", false, true},
	}
	for _, tc := range cases {
		if got := appCheckEnabled(tc.env, tc.explicit); got != tc.want {
			t.Fatalf("appCheckEnabled(%q, %v) = %v, want %v", tc.env, tc.explicit, got, tc.want)
		}
	}
}

func TestAuthAuditLifecycle_SingleStartAndSafeSnapshot(t *testing.T) {
	lc := newAuthAuditLifecycle()
	started, done := lc.snapshot()
	if started {
		t.Fatal("expected started=false before start")
	}
	select {
	case <-done:
	default:
		t.Fatal("expected default done channel to be closed before start")
	}

	firstDone, firstStart := lc.markStarted()
	if !firstStart || firstDone == nil {
		t.Fatal("expected first markStarted to succeed with non-nil channel")
	}
	secondDone, secondStart := lc.markStarted()
	if secondStart {
		t.Fatal("expected second markStarted to report already started")
	}
	if secondDone != firstDone {
		t.Fatal("expected second markStarted to preserve original done channel")
	}

	started, done = lc.snapshot()
	if !started || done != firstDone {
		t.Fatalf("expected snapshot started=true with firstDone, got started=%v", started)
	}
	close(firstDone)
}
