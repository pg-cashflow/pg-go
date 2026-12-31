package auth

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewFirebaseVerifierFailsClosedOnBadCredentials(t *testing.T) {
	t.Run("missing file fails closed", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist.json")
		if _, err := NewFirebaseVerifier(context.Background(), "pg-cashflow-test", missing); err == nil {
			t.Fatal("expected error for missing credentials file")
		}
	})

	t.Run("invalid JSON fails closed without leaking contents", func(t *testing.T) {
		badFile := filepath.Join(t.TempDir(), "bad-sa.json")
		secretMarker := "SUPER_SECRET_PRIVATE_KEY_MARKER"
		if err := os.WriteFile(badFile, []byte(`{"not":"valid","private_key":"`+secretMarker+`"`), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := NewFirebaseVerifier(context.Background(), "pg-cashflow-test", badFile)
		if err == nil {
			t.Fatal("expected error for invalid credentials JSON")
		}
		if strings.Contains(err.Error(), secretMarker) {
			t.Fatalf("error leaked credential contents: %v", err)
		}
	})
}
