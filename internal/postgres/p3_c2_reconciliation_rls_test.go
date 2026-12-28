package postgres

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestP3C2_Migration184StaticInvariants(t *testing.T) {
	migPath := filepath.Join("..", "..", "migrations", "184_payment_reconciliation_exceptions_rls_and_trigger_hardening.sql")
	raw, err := os.ReadFile(migPath)
	if err != nil {
		t.Fatalf("read migration 184: %v", err)
	}
	sql := string(raw)

	requiredSnippets := []string{
		"GRANT SELECT, INSERT ON public.payment_reconciliation_exceptions TO pgapp_app",
		"payment_reconciliation_exceptions_app_select",
		"payment_reconciliation_exceptions_app_insert",
		"FOR SELECT TO pgapp_app",
		"FOR INSERT TO pgapp_app",
		"status = 'open'",
		"resolved_by IS NULL",
		"resolved_at IS NULL",
		"resolution_note IS NULL",
		"pgapp_recon_trigger_validator",
		"NOBYPASSRLS",
		"NOLOGIN",
		"SECURITY DEFINER",
		"SET search_path = pg_catalog, public, pg_temp",
		"public.financial_corrections",
		"public.payments",
		"REVOKE ALL ON FUNCTION public.trg_validate_pay_recon_exc_correction_link() FROM PUBLIC",
		"OWNER TO pgapp_recon_trigger_validator",
	}
	for _, s := range requiredSnippets {
		if !strings.Contains(sql, s) {
			t.Errorf("migration 184 missing required invariant %q", s)
		}
	}

	forbiddenSnippets := []string{
		"GRANT SELECT ON public.financial_corrections TO pgapp_platform_ops",
		"GRANT SELECT ON financial_corrections TO pgapp_platform_ops",
		"GRANT UPDATE ON public.payment_reconciliation_exceptions TO pgapp_app",
		"GRANT DELETE ON public.payment_reconciliation_exceptions TO pgapp_app",
		"BYPASSRLS",
	}
	for _, s := range forbiddenSnippets {
		// Allow NOBYPASSRLS while forbidding standalone BYPASSRLS.
		if s == "BYPASSRLS" {
			stripped := strings.ReplaceAll(sql, "NOBYPASSRLS", "")
			if strings.Contains(stripped, "BYPASSRLS") {
				t.Errorf("migration 184 must not grant BYPASSRLS")
			}
			continue
		}
		if strings.Contains(sql, s) {
			t.Errorf("migration 184 contains forbidden grant %q", s)
		}
	}
}
