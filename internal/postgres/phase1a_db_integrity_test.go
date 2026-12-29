package postgres

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestPhase1A_F_P1_01_NoParameterizedSetLocalInPostgres ensures PostgreSQL utility statements
// never use $1 bind parameters (which fail at runtime with SQLSTATE 42601) and that
// FinanceRepo.ReopenTieOut uses set_config('app.actor', $1, true) and fails closed without maintPool.
func TestPhase1A_F_P1_01_NoParameterizedSetLocalInPostgres(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read internal/postgres dir: %v", err)
	}
	badSetLocal := regexp.MustCompile(`(?i)SET\s+LOCAL\s+[a-z0-9_.]+\s*=\s*\$\d+`)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		raw, err := os.ReadFile(e.Name())
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		if loc := badSetLocal.FindString(string(raw)); loc != "" {
			t.Errorf("%s contains invalid parameterized SET LOCAL utility statement %q (use SELECT set_config(..., $1, true))", e.Name(), loc)
		}
	}

	rawFinance, err := os.ReadFile("finance_repo.go")
	if err != nil {
		t.Fatalf("read finance_repo.go: %v", err)
	}
	sf := string(rawFinance)
	if !strings.Contains(sf, "set_config('app.actor', $1, true)") {
		t.Errorf("finance_repo.go ReopenTieOut must use SELECT set_config('app.actor', $1, true)")
	}
	if !strings.Contains(sf, "withinConfiguredTx(ctx, r.maintPool, DBRoleMaint") {
		t.Errorf("finance_repo.go ReopenTieOut must execute on r.maintPool with DBRoleMaint (never fall back to appPool)")
	}

	// Fail-closed check: ReopenTieOut without maintPool must return error immediately.
	repo := NewFinanceRepo(nil)
	if err := repo.ReopenTieOut(context.Background(), uuid.New(), "2026-09", "owner:test", "audit reason"); err == nil || !strings.Contains(err.Error(), "maintPool") {
		t.Fatalf("expected ReopenTieOut without maintPool to fail closed with maintPool error, got %v", err)
	}
}

// TestPhase1A_MigrationsHardenPeriodLockJournalBalanceAndWebhookRLS verifies forward-only
// migrations > 190 close F-P1-02, F-P1-03, F-P1-04, Check A, and Check B with transaction-local lock_timeout.
func TestPhase1A_MigrationsHardenPeriodLockJournalBalanceAndWebhookRLS(t *testing.T) {
	migDir := filepath.Join("..", "..", "migrations")

	// F-P1-02, F-P1-03, Check A: Migration 191
	m191Path := filepath.Join(migDir, "191_harden_money_period_lock_and_journal_balance.sql")
	raw191, err := os.ReadFile(m191Path)
	if err != nil {
		t.Fatalf("expected migration %s to exist: %v", m191Path, err)
	}
	s191 := string(raw191)
	if !strings.Contains(strings.ToLower(s191), "set local lock_timeout") {
		t.Errorf("migration 191 must use SET LOCAL lock_timeout")
	}
	// Check A: Role enforcement, explicit SECURITY INVOKER, fixed search_path, and pg_catalog.pg_roles across all 6 functions
	if strings.Contains(strings.ToUpper(s191), "SECURITY DEFINER") {
		t.Errorf("migration 191 must NOT declare SECURITY DEFINER on ledger trigger/helper functions")
	}
	if strings.Count(s191, "SECURITY INVOKER") < 6 {
		t.Errorf("migration 191 must explicitly declare SECURITY INVOKER on all 6 functions, got %d", strings.Count(s191, "SECURITY INVOKER"))
	}
	if strings.Count(s191, "SET search_path = pg_catalog, public, pg_temp") < 6 {
		t.Errorf("migration 191 must explicitly set fixed search_path on all 6 functions, got %d", strings.Count(s191, "SET search_path = pg_catalog, public, pg_temp"))
	}
	for _, want := range []string{
		"CREATE OR REPLACE FUNCTION public.pg_ledger_caller_is_maint() RETURNS BOOLEAN",
		"current_user = 'pgapp_maint'",
		"FROM pg_catalog.pg_roles",
		"AND public.pg_ledger_caller_is_maint()",
		"CREATE OR REPLACE FUNCTION public.trg_money_period_lock_and_serialize()",
		"CREATE OR REPLACE FUNCTION public.trg_journal_period_lock()",
		"CREATE OR REPLACE FUNCTION public.trg_tieout_closed_frozen()",
		"CREATE OR REPLACE FUNCTION public.trg_journal_append_only()",
	} {
		if !strings.Contains(s191, want) {
			t.Errorf("migration 191 missing required Check A role-enforcement clause: %q", want)
		}
	}
	// F-P1-02 checks
	for _, want := range []string{
		"TG_OP IN ('UPDATE', 'DELETE')",
		"public.ledger_log_override",
		"BEFORE INSERT OR UPDATE OR DELETE ON public.payments",
		"BEFORE INSERT OR UPDATE OR DELETE ON public.gateway_refunds",
		"BEFORE INSERT OR UPDATE OR DELETE ON public.refund_allocations",
		"BEFORE INSERT OR UPDATE OR DELETE ON public.financial_corrections",
	} {
		if !strings.Contains(s191, want) {
			t.Errorf("migration 191 missing required F-P1-02 clause: %q", want)
		}
	}
	// F-P1-03 checks (must branch on TG_OP = 'DELETE', never mix NEW.* and OLD.* in COALESCE)
	mixedCoalesce := regexp.MustCompile(`COALESCE\([^)]*\bNEW\.[^)]*\bOLD\.|COALESCE\([^)]*\bOLD\.[^)]*\bNEW\.`)
	if mixedCoalesce.MatchString(s191) {
		t.Errorf("migration 191 must not mix NEW.* and OLD.* inside COALESCE in PL/pgSQL trigger (raises SQLSTATE 55000)")
	}
	for _, want := range []string{
		"trg_journal_balanced",
		"IF TG_OP = 'DELETE' THEN",
		"v_prop     := OLD.property_id;",
		"v_prop     := NEW.property_id;",
		"AFTER INSERT OR DELETE ON public.financial_journal_entries",
		"DEFERRABLE INITIALLY DEFERRED",
	} {
		if !strings.Contains(s191, want) {
			t.Errorf("migration 191 missing required F-P1-03 clause: %q", want)
		}
	}

	// F-P1-04 & Check B: Migration 192
	m192Path := filepath.Join(migDir, "192_webhook_idempotency_claims_rls.sql")
	raw192, err := os.ReadFile(m192Path)
	if err != nil {
		t.Fatalf("expected migration %s to exist: %v", m192Path, err)
	}
	s192 := string(raw192)
	if !strings.Contains(strings.ToLower(s192), "set local lock_timeout") {
		t.Errorf("migration 192 must use SET LOCAL lock_timeout")
	}
	if strings.Contains(s192, "FOR ALL") {
		t.Errorf("migration 192 must use narrowed FOR SELECT/INSERT/UPDATE policies (no FOR ALL covering DELETE)")
	}
	for _, want := range []string{
		"REVOKE ALL PRIVILEGES ON TABLE public.webhook_idempotency_claims",
		"pgapp_app",
		"pgapp_worker",
		"pgapp_platform_ops",
		"GRANT SELECT, INSERT, UPDATE ON TABLE public.webhook_idempotency_claims",
		"TO pgapp_maint",
		"ENABLE ROW LEVEL SECURITY",
		"FORCE ROW LEVEL SECURITY",
		"CREATE POLICY webhook_idempotency_claims_maint_select",
		"CREATE POLICY webhook_idempotency_claims_maint_insert",
		"CREATE POLICY webhook_idempotency_claims_maint_update",
	} {
		if !strings.Contains(s192, want) {
			t.Errorf("migration 192 missing required F-P1-04 / Check B clause: %q", want)
		}
	}
}
