package postgres

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestShellEligibilityInventory_CoversAllUserForeignKeys parses every SQL migration
// and verifies that every table referencing users(id) is explicitly classified as either:
//   - blocking (enforced in lockAndVerifyShellSourceUserTx inside event_repo.go), or
//   - non-blocking (historical audit log, UI preferences, or session tokens revoked on merge).
//
// Any new migration adding a users(id) foreign key fails this test until classified.
func TestShellEligibilityInventory_CoversAllUserForeignKeys(t *testing.T) {
	migrationsDir := filepath.Join("..", "..", "migrations")
	entries, err := os.ReadDir(migrationsDir)
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}

	tableRe := regexp.MustCompile(`(?i)^\s*(?:CREATE\s+TABLE(?:\s+IF\s+NOT\s+EXISTS)?|ALTER\s+TABLE(?:\s+IF\s+EXISTS)?)\s+(?:public\.)?([a-zA-Z0-9_]+)`)
	fkRe := regexp.MustCompile(`(?i)REFERENCES\s+(?:public\.)?users\b`)

	discovered := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(migrationsDir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		currentTable := ""
		for _, line := range strings.Split(string(raw), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "--") {
				continue
			}
			if m := tableRe.FindStringSubmatch(line); len(m) == 2 {
				currentTable = strings.ToLower(m[1])
			}
			if fkRe.MatchString(line) && currentTable != "" {
				discovered[currentTable] = true
			}
		}
	}

	// Blocking tables enforced in lockAndVerifyShellSourceUserTx.
	blockingTables := map[string]bool{
		"user_identities":                      true,
		"property_owners":                      true,
		"manager_capabilities":                 true,
		"join_requests":                        true,
		"join_idempotency":                     true,
		"room_waitlist_entries":                true,
		"slot_invites":                         true,
		"capital_transactions":                 true,
		"payout_records":                       true,
		"manager_reimbursements":               true,
		"manager_advances":                     true,
		"payments":                             true,
		"payment_reports":                      true,
		"expenses":                             true,
		"expense_payments":                     true,
		"payout_batches":                       true,
		"payout_payees":                        true,
		"payout_approval_snapshots":            true,
		"approval_requests":                    true,
		"refund_approval_requests":             true,
		"gateway_refunds":                      true,
		"gateway_settlements":                  true,
		"bank_transactions":                    true,
		"unmatched_gateway_receipts":           true,
		"financial_corrections":                true,
		"kyc_verification":                     true,
		"tenant_departures":                    true,
		"inspections":                          true,
		"inspection_items":                     true,
		"vendor_inspections":                   true,
		"violations":                           true,
		"hazards":                              true,
		"meter_readings":                       true,
		"attendance_records":                   true,
		"wage_calculations":                    true,
		"platform_payout_reconciliation_cases": true,
		"platform_payout_batch_approval_cases": true,
		"payment_reconciliation_exceptions":    true,
		"payment_commands":                     true,
		"user_mfa_totp":                        true,
		"user_mfa_recovery_codes":              true,
		"session_mfa_elevations":               true,
		"user_mfa_bootstrap_tokens":            true,
		"mfa_bootstrap_state":                  true,
		"bulk_mark_paid_batches":               true,
	}

	// Explicitly non-blocking tables (historical audit logs, preferences, or revoked on merge).
	nonBlockingTables := map[string]bool{
		"user_identity_audit_events":        true, // historical identity audit
		"slot_invite_audit":                 true, // historical invite audit
		"security_events_outbox":            true, // historical security audit
		"platform_refund_recovery_audit":    true, // historical platform audit
		"payout_reconciliation_case_events": true, // historical reconciliation audit
		"import_logs":                       true, // historical import log
		"points_ledger":                     true, // historical points log
		"meal_prep_actuals":                 true, // historical meal prep log
		"user_preferences":                  true, // UI preferences only
		"refresh_tokens":                    true, // revoked atomically during merge
	}

	var unclassified []string
	for tbl := range discovered {
		if !blockingTables[tbl] && !nonBlockingTables[tbl] {
			unclassified = append(unclassified, tbl)
		}
	}
	if len(unclassified) > 0 {
		sort.Strings(unclassified)
		t.Fatalf("F-08A: unclassified user-referencing tables in migrations (classify as blocking or non-blocking): %v", unclassified)
	}

	eventRepoSrc, err := os.ReadFile("event_repo.go")
	if err != nil {
		t.Fatalf("read event_repo.go: %v", err)
	}
	src := string(eventRepoSrc)
	for tbl := range blockingTables {
		if !strings.Contains(src, tbl) {
			t.Fatalf("F-08A: blocking table %q is not checked in event_repo.go lockAndVerifyShellSourceUserTx", tbl)
		}
	}
}
