package main

import (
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
		name string
		args []string
	}{
		{name: "rejects_down_1", args: []string{"down", "1"}},
		{name: "rejects_up", args: []string{"up"}},
		{name: "rejects_rollback", args: []string{"rollback"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateMigrateArgs(tc.args)
			if err == nil {
				t.Fatalf("expected error for args %v, got nil", tc.args)
			}
			msg := err.Error()
			if !strings.Contains(msg, "unsupported positional arguments") || !strings.Contains(msg, "forward-only") {
				t.Fatalf("unexpected error message for %v: %q", tc.args, msg)
			}
		})
	}
}
