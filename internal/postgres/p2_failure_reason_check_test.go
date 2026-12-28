package postgres

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestP2_Migration186StaticInvariants(t *testing.T) {
	migPath := filepath.Join("..", "..", "migrations", "186_expand_unmatched_receipt_failure_reasons.sql")
	raw, err := os.ReadFile(migPath)
	if err != nil {
		t.Fatalf("read migration 186: %v", err)
	}
	sql := string(raw)

	required := []string{
		"SET LOCAL lock_timeout = '5s';",
		"unmatched_gateway_receipts_failure_reason_check",
		"'amount_mismatch'",
		"'unknown_order'",
		"'due_already_settled'",
		"'session_superseded'",
		"'duplicate_payment'",
		"'payment_not_found'",
		"'currency_mismatch'",
		"'currency_missing'",
		"'missing_required_identity_fields'",
		"'refund_payment_mismatch'",
		"'refund_amount_mismatch'",
	}
	for _, s := range required {
		if !strings.Contains(sql, s) {
			t.Errorf("migration 186 missing required token %q", s)
		}
	}
}
