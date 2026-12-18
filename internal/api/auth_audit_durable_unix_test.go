//go:build !windows

package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

func TestAuthAuditDurableOutbox_HardensExistingPermissionsUnix(t *testing.T) {
	t.Run("hardens 0755 dir and 0644 file while preserving events", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "spool-dir")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatalf("chmod dir: %v", err)
		}
		spoolPath := filepath.Join(dir, "audit.jsonl")
		evLine := `{"id":"` + uuid.NewString() + `","event_type":"auth.login","outcome":"success"}` + "\n"
		if err := os.WriteFile(spoolPath, []byte(evLine), 0o644); err != nil {
			t.Fatalf("write file: %v", err)
		}
		if err := os.Chmod(spoolPath, 0o644); err != nil {
			t.Fatalf("chmod file: %v", err)
		}

		outbox, err := NewAuthAuditDurableOutbox(spoolPath)
		if err != nil {
			t.Fatalf("NewAuthAuditDurableOutbox error: %v", err)
		}
		if outbox.PendingCount() != 1 {
			t.Fatalf("expected 1 preserved event, got %d", outbox.PendingCount())
		}
		dirInfo, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat dir: %v", err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("expected dir mode 0700, got %04o", dirInfo.Mode().Perm())
		}
		fileInfo, err := os.Stat(spoolPath)
		if err != nil {
			t.Fatalf("stat file: %v", err)
		}
		if fileInfo.Mode().Perm() != 0o600 {
			t.Fatalf("expected file mode 0600, got %04o", fileInfo.Mode().Perm())
		}
	})

	t.Run("accepts already hardened 0700 dir and 0600 file", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "secure-dir")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		spoolPath := filepath.Join(dir, "audit.jsonl")
		if err := os.WriteFile(spoolPath, nil, 0o600); err != nil {
			t.Fatalf("write file: %v", err)
		}
		outbox, err := NewAuthAuditDurableOutbox(spoolPath)
		if err != nil {
			t.Fatalf("expected hardened paths to succeed, got: %v", err)
		}
		_ = outbox.Enqueue(postgres.AuthAuditEvent{ID: uuid.New(), EventType: "auth.logout", Outcome: "success"})
	})
}
