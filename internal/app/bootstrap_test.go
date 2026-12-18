package app

import (
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/api"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

// Compile-time check for F-01: production AuthIdentityRepo must implement MFAElevationLookup.
var _ auth.MFAElevationLookup = (*postgres.AuthIdentityRepo)(nil)

func TestInitAuthAuditOutbox(t *testing.T) {
	t.Run("missing spool path fails in staging and production", func(t *testing.T) {
		for _, env := range []string{"staging", "production"} {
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
