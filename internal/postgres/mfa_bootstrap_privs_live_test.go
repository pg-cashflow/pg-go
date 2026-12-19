package postgres

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestLiveC2DB01_MFABootstrapStateRuntimePrivileges verifies migration 172:
//   - pgapp_app, pgapp_maint, and pgapp_worker hold zero effective DML privileges
//     on public.mfa_bootstrap_state and cannot inherit/SET ROLE to pgapp_auth_writer.
//   - Direct SELECT/INSERT/UPDATE/DELETE attempts fail with SQLSTATE 42501.
//   - pgapp_auth_writer retains SELECT, INSERT, UPDATE (and not DELETE).
//   - All mfa_* SECURITY DEFINER helpers stay owned by pgapp_auth_writer with pinned search_path.
func TestLiveC2DB01_MFABootstrapStateRuntimePrivileges(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		dbURL = os.Getenv("TEST_MAINT_DATABASE_URL")
	}
	if dbURL == "" {
		if os.Getenv("REQUIRE_DB") == "1" {
			t.Fatal("REQUIRE_DB=1 but TEST_MAINT_DATABASE_URL/TEST_DATABASE_URL is not set")
		}
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	// 1. Assert effective privileges via has_table_privilege.
	type privRow struct {
		role                                  string
		canSel, canIns, canUpd, canDel        bool
		wantSel, wantIns, wantUpd, wantDel    bool
		checkNoAuthWriterMember               bool
	}
	cases := []privRow{
		{role: "pgapp_app", wantSel: false, wantIns: false, wantUpd: false, wantDel: false, checkNoAuthWriterMember: true},
		{role: "pgapp_maint", wantSel: false, wantIns: false, wantUpd: false, wantDel: false, checkNoAuthWriterMember: true},
		{role: "pgapp_worker", wantSel: false, wantIns: false, wantUpd: false, wantDel: false, checkNoAuthWriterMember: true},
		{role: "pgapp_auth_writer", wantSel: true, wantIns: true, wantUpd: true, wantDel: false, checkNoAuthWriterMember: false},
	}

	for _, tc := range cases {
		err := pool.QueryRow(ctx, `
			SELECT
				has_table_privilege($1, 'public.mfa_bootstrap_state', 'SELECT'),
				has_table_privilege($1, 'public.mfa_bootstrap_state', 'INSERT'),
				has_table_privilege($1, 'public.mfa_bootstrap_state', 'UPDATE'),
				has_table_privilege($1, 'public.mfa_bootstrap_state', 'DELETE')
		`, tc.role).Scan(&tc.canSel, &tc.canIns, &tc.canUpd, &tc.canDel)
		if err != nil {
			t.Fatalf("has_table_privilege(%s): %v", tc.role, err)
		}
		if tc.canSel != tc.wantSel || tc.canIns != tc.wantIns || tc.canUpd != tc.wantUpd || tc.canDel != tc.wantDel {
			t.Errorf("role %s effective privs on public.mfa_bootstrap_state = (S:%v I:%v U:%v D:%v), want (S:%v I:%v U:%v D:%v)",
				tc.role, tc.canSel, tc.canIns, tc.canUpd, tc.canDel, tc.wantSel, tc.wantIns, tc.wantUpd, tc.wantDel)
		}

		if tc.checkNoAuthWriterMember {
			var isMember bool
			if err := pool.QueryRow(ctx, `SELECT pg_has_role($1, 'pgapp_auth_writer', 'MEMBER')`, tc.role).Scan(&isMember); err != nil {
				t.Fatalf("pg_has_role(%s, pgapp_auth_writer): %v", tc.role, err)
			}
			if isMember {
				t.Errorf("SECURITY: role %s must NOT be a member of pgapp_auth_writer", tc.role)
			}
		}
	}

	// 2. Assert runtime roles get SQLSTATE 42501 on direct DML against public.mfa_bootstrap_state.
	for _, role := range []string{"pgapp_app", "pgapp_maint", "pgapp_worker"} {
		for _, stmt := range []struct {
			op  string
			sql string
		}{
			{"SELECT", `SELECT count(*) FROM public.mfa_bootstrap_state`},
			{"INSERT", `INSERT INTO public.mfa_bootstrap_state (id) VALUES (1) ON CONFLICT DO NOTHING`},
			{"UPDATE", `UPDATE public.mfa_bootstrap_state SET issuer_firebase_uid = 'x' WHERE id = 1`},
			{"DELETE", `DELETE FROM public.mfa_bootstrap_state WHERE id = 1`},
		} {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin tx: %v", err)
			}
			if _, err := tx.Exec(ctx, `SET LOCAL ROLE `+role); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatalf("SET LOCAL ROLE %s: %v", role, err)
			}
			_, execErr := tx.Exec(ctx, stmt.sql)
			_ = tx.Rollback(ctx)
			var pgErr *pgconn.PgError
			if !errors.As(execErr, &pgErr) || pgErr.Code != "42501" {
				t.Errorf("role %s %s on mfa_bootstrap_state: expected SQLSTATE 42501, got %v", role, stmt.op, execErr)
			}
		}
	}

	// 3. Assert mfa_* SECURITY DEFINER functions remain owned by pgapp_auth_writer with pinned search_path.
	rows, err := pool.Query(ctx, `
		SELECT p.proname, pg_get_userbyid(p.proowner), coalesce(p.proconfig, ARRAY[]::text[])
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'public' AND p.prosecdef AND p.proname LIKE 'mfa_%'
		ORDER BY p.proname
	`)
	if err != nil {
		t.Fatalf("query mfa_* security definer functions: %v", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var name, owner string
		var cfg []string
		if err := rows.Scan(&name, &owner, &cfg); err != nil {
			t.Fatalf("scan: %v", err)
		}
		count++
		if owner != "pgapp_auth_writer" {
			t.Errorf("function %s owner = %q, want pgapp_auth_writer", name, owner)
		}
		hasPinned := false
		for _, c := range cfg {
			if c == "search_path=pg_catalog, public" {
				hasPinned = true
			}
		}
		if !hasPinned {
			t.Errorf("function %s missing pinned search_path=pg_catalog, public (got %v)", name, cfg)
		}
	}
	if count == 0 {
		t.Fatal("expected at least one mfa_* SECURITY DEFINER function")
	}
	t.Logf("verified %d mfa_* SECURITY DEFINER functions owned by pgapp_auth_writer with pinned search_path", count)
}
