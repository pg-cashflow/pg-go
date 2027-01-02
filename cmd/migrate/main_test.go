package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Fail-closed, -help, and invalid-flag checks are canonical in
// internal/jobs TestGate12_BinariesMissingEnvFailFast and TestGate12_HelpFlagAndInvalidFlag.
func TestCLIContractDelegatedToGate12(t *testing.T) {
	if testing.Short() {
		t.Skip("Gate12 covers this binary")
	}
}

func TestValidateMigrateArgs(t *testing.T) {
	t.Run("accepts_no_positional_args", func(t *testing.T) {
		if err := validateMigrateArgs(nil); err != nil {
			t.Fatalf("expected nil error for no args, got %v", err)
		}
		if err := validateMigrateArgs([]string{}); err != nil {
			t.Fatalf("expected nil error for empty args, got %v", err)
		}
	})

	cases := []struct {
		name      string
		args      []string
		wantCount string
	}{
		{name: "rejects_down_1", args: []string{"down", "1"}, wantCount: "2 unsupported positional argument(s)"},
		{name: "rejects_up", args: []string{"up"}, wantCount: "1 unsupported positional argument(s)"},
		{name: "rejects_secret_url_without_echoing", args: []string{"postgres://secret_user:secret_pass@127.0.0.1:5432/pg_db"}, wantCount: "1 unsupported positional argument(s)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateMigrateArgs(tc.args)
			if err == nil {
				t.Fatalf("expected error for args, got nil")
			}
			msg := err.Error()
			if !strings.Contains(msg, "forward-only") || !strings.Contains(msg, tc.wantCount) {
				t.Fatalf("unexpected error message: %q", msg)
			}
			if strings.Contains(msg, "secret_user") || strings.Contains(msg, "secret_pass") {
				t.Fatalf("error message leaked credential material: %q", msg)
			}
		})
	}
}

func TestMigrateCLI_RejectsPositionalArgsBeforeSideEffects(t *testing.T) {
	binName := "migrate-test"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(t.TempDir(), binName)
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to build cmd/migrate: %v\n%s", err, string(out))
	}

	// Run from a temp dir containing a malformed .env to confirm validation exits
	// before godotenv.Load() or database initialization.
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, ".env"), []byte("NOT=VALID\nINVALID LINE WITHOUT EQUALS\n"), 0o600); err != nil {
		t.Fatalf("failed to write sentinel .env: %v", err)
	}

	cases := []struct {
		name      string
		args      []string
		wantCount string
	}{
		{name: "down_1", args: []string{"down", "1"}, wantCount: "2 unsupported positional argument(s)"},
		{name: "redacts_positional_dsn", args: []string{"postgres://secret_user:secret_pass@127.0.0.1:1/pg_db"}, wantCount: "1 unsupported positional argument(s)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(binPath, tc.args...)
			cmd.Dir = workDir
			cmd.Env = []string{}
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("expected nonzero exit for %s, got nil (output=%s)", tc.name, string(out))
			}
			msg := string(out)
			if !strings.Contains(msg, "forward-only") || !strings.Contains(msg, tc.wantCount) {
				t.Fatalf("unexpected CLI output: %q", msg)
			}
			if strings.Contains(msg, "warning: error loading .env") || strings.Contains(msg, "database URL is required") {
				t.Fatalf("CLI reached .env/DB initialization before rejecting positional args: %q", msg)
			}
			if strings.Contains(msg, "secret_user") || strings.Contains(msg, "secret_pass") {
				t.Fatalf("CLI output leaked credential material: %q", msg)
			}
		})
	}
}
