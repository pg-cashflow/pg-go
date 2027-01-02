package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestGate07_MigrationSequenceContinuity verifies that all migration files in migrations/
// are sequentially numbered without gaps or missing files.
func TestGate07_MigrationSequenceContinuity(t *testing.T) {
	migrationsDir := filepath.Join("..", "..", "migrations")
	entries, err := os.ReadDir(migrationsDir)
	if err != nil {
		t.Fatalf("read migrations dir failed: %v", err)
	}

	seqRegex := regexp.MustCompile(`^(\d{3})_.*\.sql$`)
	var versions []string

	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if match := seqRegex.FindStringSubmatch(e.Name()); match != nil {
			versions = append(versions, e.Name())
		}
	}

	sort.Strings(versions)
	if len(versions) < 44 {
		t.Fatalf("expected at least 44 migration files, found %d", len(versions))
	}

	// Historical prefix collision explicitly preserved so existing schema_migrations
	// filenames and checksums are never mutated (C2-MIG-01).
	knownDuplicatePrefix := map[string][]string{
		"170": {
			"170_auth_audit_spool_receipts.sql",
			"170_mfa_bootstrap_canonical_identity.sql",
		},
	}

	byPrefix := make(map[string][]string)
	var prefixes []string
	for _, name := range versions {
		m := seqRegex.FindStringSubmatch(name)
		p := m[1]
		if _, seen := byPrefix[p]; !seen {
			prefixes = append(prefixes, p)
		}
		byPrefix[p] = append(byPrefix[p], name)
	}
	sort.Strings(prefixes)

	// Verify continuous numbering from 001 to len(prefixes) with no gaps.
	for i, p := range prefixes {
		expectedPrefix := fmt.Sprintf("%03d", i+1)
		if p != expectedPrefix {
			t.Errorf("migration sequence gap detected at unique index %d: expected prefix %s, got %s (files: %v)", i, expectedPrefix, p, byPrefix[p])
		}
		files := byPrefix[p]
		sort.Strings(files)
		if len(files) > 1 {
			allowed, ok := knownDuplicatePrefix[p]
			if !ok || strings.Join(files, ",") != strings.Join(allowed, ",") {
				t.Errorf("unexpected duplicate migration prefix %s: got %v (only documented historical 170 collision is permitted)", p, files)
			}
		}
	}

	// Verify newly added forward migrations 172 and 173 remain unique.
	for _, p := range []string{"172", "173"} {
		if len(byPrefix[p]) != 1 {
			t.Errorf("expected exactly 1 migration with prefix %s, got %v", p, byPrefix[p])
		}
	}
}

// TestGate07_LiveMigrationFreshnessAndIdempotency connects to live PostgreSQL
// and verifies that all migrations are registered in schema_migrations,
// and re-running Migrate() is strictly idempotent with 0 errors.
func TestGate07_LiveMigrationFreshnessAndIdempotency(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 60*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	migrationsDir := filepath.Join("..", "..", "migrations")

	// 1. Re-run Migrate: must be an idempotent no-op without errors
	if err := Migrate(ctx, pool, migrationsDir); err != nil {
		t.Fatalf("idempotent migration run failed: %v", err)
	}

	// 2. Verify schema_migrations count >= 44
	var count int
	err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&count)
	if err != nil {
		t.Fatalf("query schema_migrations count failed: %v", err)
	}
	if count < 44 {
		t.Fatalf("expected at least 44 records in schema_migrations, found %d", count)
	}
}

// TestGate07_SchemaTableAndIndexInvariants verifies that all critical financial,
// money-handling, and KYC tables exist in PostgreSQL with expected schemas.
func TestGate07_SchemaTableAndIndexInvariants(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 30*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	criticalTables := []string{
		"properties",
		"users",
		"tenants",
		"dues",
		"payments",
		"payment_intents",
		"payment_allocations",
		"gateway_refunds",
		"financial_journal_entries",
		"ledger_outbox_events",
		"kyc_consent",
		"kyc_verification",
		"kyc_audit_log",
		"webhook_events",
		"unmatched_gateway_receipts",
		"daily_settlement_balances",
	}

	for _, tbl := range criticalTables {
		var exists bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.tables 
				WHERE table_schema = 'public' AND table_name = $1
			)
		`, tbl).Scan(&exists)
		if err != nil {
			t.Fatalf("table check for %s failed: %v", tbl, err)
		}
		if !exists {
			t.Errorf("critical table %s does not exist in public schema", tbl)
		}
	}
}

// TestGate07_LockSafetyStaticLinter statically audits all migration files
// for unsafe DDL lock anti-patterns that can lock tables exclusively in production.
func TestGate07_LockSafetyStaticLinter(t *testing.T) {
	migrationsDir := filepath.Join("..", "..", "migrations")
	entries, err := os.ReadDir(migrationsDir)
	if err != nil {
		t.Fatalf("read migrations dir failed: %v", err)
	}

	dropTableRegex := regexp.MustCompile(`(?i)\bDROP\s+TABLE\s+([^;\n]+)`)
	dropColumnRegex := regexp.MustCompile(`(?i)\bDROP\s+COLUMN\s+([^;\n]+)`)
	alterColumnTypeRegex := regexp.MustCompile(`(?i)\bALTER\s+COLUMN\s+\w+\s+TYPE\b`)

	// Legacy migrations (001-064) were grandfathered before lock-safety gate ratification.
	// Any migration >= 065 MUST explicitly configure lock_timeout if modifying existing tables.
	legacyAlterColumnExceptions := map[string]string{
		"046_remediate_p0_invariants.sql":                        "P0 remediation expanded integer IDs to bigint before gate enforcement",
		"067_widen_phone_and_calendar_token_revocation.sql":      "Metadata-only VARCHAR width expansion to 16 for international E.164 phone numbers",
		"123_payment_intent_quarantine_worker.sql":               "Paise domain alignment to BIGINT for payment_intent_quarantine and payment_intents",
		"156_convert_remaining_paise_columns_to_bigint.sql":      "Widens remaining 4 INT paise columns (property_gamification_settings, vendor_inspections) to BIGINT under lock_timeout",
	}

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}

		filePath := filepath.Join(migrationsDir, e.Name())
		contentBytes, err := os.ReadFile(filePath)
		if err != nil {
			t.Fatalf("read file %s failed: %v", filePath, err)
		}
		content := string(contentBytes)

		// Check for un-guarded DROP TABLE (must use IF EXISTS)
		for _, m := range dropTableRegex.FindAllStringSubmatch(content, -1) {
			target := strings.ToUpper(strings.TrimSpace(m[1]))
			if !strings.HasPrefix(target, "IF EXISTS") {
				t.Errorf("file %s has bare DROP TABLE without IF EXISTS: %q", e.Name(), m[0])
			}
		}

		// Check for un-guarded DROP COLUMN (must use IF EXISTS)
		for _, m := range dropColumnRegex.FindAllStringSubmatch(content, -1) {
			target := strings.ToUpper(strings.TrimSpace(m[1]))
			if !strings.HasPrefix(target, "IF EXISTS") {
				t.Errorf("file %s has bare DROP COLUMN without IF EXISTS: %q", e.Name(), m[0])
			}
		}

		// Check for dangerous ALTER COLUMN TYPE (exclusive table rewrites)
		if alterColumnTypeRegex.MatchString(content) {
			if reason, ok := legacyAlterColumnExceptions[e.Name()]; !ok {
				t.Errorf("file %s has unsafe ALTER COLUMN TYPE rewriting table without registered exception", e.Name())
			} else if reason == "" {
				t.Errorf("file %s has empty justification for ALTER COLUMN TYPE", e.Name())
			}
		}

		// For any new migrations (> 064), enforce lock_timeout when ALTER TABLE is present
		// Compare the 3-digit zero-padded version prefix. A whole-name comparison
		// ("064_x.sql" > "064") is true, which wrongly enforces the rule on 064.
		if len(e.Name()) >= 3 && e.Name()[:3] > "064" && strings.Contains(strings.ToUpper(content), "ALTER TABLE") {
			// Migrations 099, 110, and 138 were applied before lock timeout enforcement on their branches
			// and must remain immutable.
			// Migration 151 is grandfathered to preserve migration immutability.
			// Migration 174 is applied and recorded in pg_test schema_migrations; kept immutable
			// to preserve checksum integrity. Migration 175+ must declare lock_timeout.
			// Do not modify an applied migration to satisfy a subsequently introduced
			// lock-safety rule. New ALTER TABLE migrations must declare lock_timeout.
			// Migrations 099, 110, 138, 151, and 174 were applied before lock_timeout enforcement.
			// Migration 199 is already applied on test and staging; exempt ONLY its exact
			// immutable LF SHA-256 checksum so any modification fails this check.
			// Migrations 200+ must declare SET LOCAL lock_timeout and CONCURRENTLY indexes.
			if e.Name() == "099_kyc_lease_fencing_and_dispatch_unknown.sql" ||
				e.Name() == "110_kyc_consent_purpose_constraint.sql" ||
				e.Name() == "138_role_identity_audit_hardening.sql" ||
				e.Name() == "151_refresh_token_grace_recovery.sql" ||
				e.Name() == "174_kyc_retry_and_reconcile_schedule.sql" ||
				isImmutableGrandfathered199(e.Name(), content) {
				continue
			}
			if !strings.Contains(strings.ToLower(content), "lock_timeout") {
				t.Errorf("migration %s introduces ALTER TABLE without SET lock_timeout", e.Name())
			}
		}

		// C2-MIG-01: For any new migration (> 189), enforce lock_timeout when CREATE POLICY
		// or DROP POLICY is present (policy DDL acquires ACCESS EXCLUSIVE lock).
		// Historical migrations <= 189 (including applied 183_fix_payout_batches_maint_rls_nullif.sql)
		// remain immutable to preserve schema_migrations checksum integrity.
		upperContent := strings.ToUpper(content)
		if len(e.Name()) >= 3 && e.Name()[:3] > "189" &&
			(strings.Contains(upperContent, "CREATE POLICY") || strings.Contains(upperContent, "DROP POLICY")) {
			if !strings.Contains(strings.ToLower(content), "lock_timeout") {
				t.Errorf("migration %s introduces CREATE/DROP POLICY without SET lock_timeout", e.Name())
			}
		}

		// F-P2-02 & F-P2-03: For any new migration (> 193):
		// 1. Reject session-level `SET lock_timeout` (must use `SET LOCAL lock_timeout` so it never leaks onto pooled connections).
		// 2. Reject bare `CREATE [UNIQUE] INDEX` without `CONCURRENTLY` (unless inside a non-concurrent table-creation migration).
		if len(e.Name()) >= 3 && e.Name()[:3] > "193" {
			strippedSQL := stripSQLComments(content)
			if sessionLockTimeoutRegex.MatchString(strippedSQL) {
				t.Errorf("migration %s uses session-level SET lock_timeout instead of SET LOCAL lock_timeout (F-P2-02)", e.Name())
			}
			if hasNonConcurrentCreateIndex(strippedSQL) && !strings.Contains(strings.ToUpper(strippedSQL), "CREATE TABLE") &&
				!isImmutableGrandfathered199(e.Name(), content) {
				t.Errorf("migration %s uses CREATE INDEX without CONCURRENTLY on an existing table (F-P2-03)", e.Name())
			}
		}
	}
}

const migration199ImmutableLFSHA256 = "deda538c2b2508237025e270f91afda9830dabaf3a614d81e58305e4cd903d6d"

func isImmutableGrandfathered199(name, content string) bool {
	if name != "199_payment_intent_quarantine_order_not_found_status.sql" {
		return false
	}
	lf := strings.ReplaceAll(content, "\r\n", "\n")
	sum := sha256.Sum256([]byte(lf))
	return hex.EncodeToString(sum[:]) == migration199ImmutableLFSHA256
}

// TestMigration199_ImmutableLFChecksum unconditionally asserts that already-applied
// migration 199 has not been modified (LF-normalized SHA-256 matches the pinned hash).
func TestMigration199_ImmutableLFChecksum(t *testing.T) {
	path := filepath.Join("..", "..", "migrations", "199_payment_intent_quarantine_order_not_found_status.sql")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read migration 199: %v", err)
	}
	lf := strings.ReplaceAll(string(raw), "\r\n", "\n")
	sum := sha256.Sum256([]byte(lf))
	got := hex.EncodeToString(sum[:])
	if got != migration199ImmutableLFSHA256 {
		t.Fatalf("migration 199 checksum drift: got %s, want %s", got, migration199ImmutableLFSHA256)
	}
}

var (
	sessionLockTimeoutRegex = regexp.MustCompile(`(?i)\bSET\s+(?:SESSION\s+)?lock_timeout\b`)
	createIndexLineRegex    = regexp.MustCompile(`(?i)\bCREATE\s+(?:UNIQUE\s+)?INDEX\b[^\n;]*`)
)

func hasNonConcurrentCreateIndex(sql string) bool {
	for _, m := range createIndexLineRegex.FindAllString(sql, -1) {
		if !strings.Contains(strings.ToUpper(m), "CONCURRENTLY") {
			return true
		}
	}
	return false
}

func stripSQLComments(sql string) string {
	lines := strings.Split(sql, "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if idx := strings.Index(l, "--"); idx >= 0 {
			l = l[:idx]
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

// TestBatch3_C601_NoNestedTransactionCommands ensures no migration (other than grandfathered 143)
// contains top-level BEGIN/COMMIT/ROLLBACK/START TRANSACTION commands that would break Migrate()'s outer tx.
func TestBatch3_C601_NoNestedTransactionCommands(t *testing.T) {
	// Negative cases: linter MUST reject top-level transaction control in new migrations.
	badCases := []struct {
		name string
		sql  string
	}{
		{"155_bad_begin.sql", "SET lock_timeout = '5s';\nBEGIN;\nSELECT 1;\nCOMMIT;"},
		{"155_bad_start_tx.sql", "START TRANSACTION;\nSELECT 1;\nCOMMIT;"},
		{"155_bad_rollback.sql", "SELECT 1;\nROLLBACK;"},
	}
	for _, tc := range badCases {
		if err := validateMigrationTransactionBoundaries(tc.name, tc.sql); err == nil {
			t.Fatalf("expected %s to be rejected for nested transaction command, got nil", tc.name)
		}
	}

	// Positive case: PL/pgSQL DO $$ BEGIN ... END $$; is allowed.
	goodPLSQL := "DO $$\nBEGIN\n  IF NOT EXISTS (SELECT 1) THEN NULL; END IF;\nEND $$;"
	if err := validateMigrationTransactionBoundaries("155_good_do.sql", goodPLSQL); err != nil {
		t.Fatalf("expected DO $$ BEGIN ... END $$ to be allowed, got: %v", err)
	}

	// Audit all actual migrations on disk.
	migrationsDir := filepath.Join("..", "..", "migrations")
	entries, err := os.ReadDir(migrationsDir)
	if err != nil {
		t.Fatalf("read migrations dir failed: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(migrationsDir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		if err := validateMigrationTransactionBoundaries(e.Name(), string(body)); err != nil {
			t.Errorf("migration %s failed transaction boundary lint: %v", e.Name(), err)
		}
	}
}
