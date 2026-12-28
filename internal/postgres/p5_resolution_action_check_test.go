package postgres

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestP5_Migration187StaticInvariants(t *testing.T) {
	migPath := filepath.Join("..", "..", "migrations", "187_add_currency_verified_resolution_action.sql")
	raw, err := os.ReadFile(migPath)
	if err != nil {
		t.Fatalf("read migration 187: %v", err)
	}
	sql := string(raw)

	required := []string{
		"SET LOCAL lock_timeout = '5s';",
		"unmatched_gateway_receipts_resolution_action_check",
		"'applied_as_credit'",
		"'refunded'",
		"'written_off'",
		"'settled_after_currency_verified'",
	}
	for _, s := range required {
		if !strings.Contains(sql, s) {
			t.Errorf("migration 187 missing required token %q", s)
		}
	}
}
