package postgres

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

type expectedMFAPriv struct {
	appExec   bool
	maintExec bool
}

// expectedMFAFunctions maps each mfa_* SECURITY DEFINER helper to the exact
// runtime (pgapp_app) and maintenance (pgapp_maint) EXECUTE allowlist.
// Neither pgapp_worker nor PUBLIC may execute any of these functions.
var expectedMFAFunctions = map[string]expectedMFAPriv{
	"mfa_complete_initial_owner_bootstrap": {appExec: true, maintExec: false},  // internal/postgres/mfa_repo.go:124,266
	"mfa_create_admin_bootstrap_token":     {appExec: false, maintExec: true},  // pgapp_maint CLI (migrations 168-171)
	"mfa_create_manager_bootstrap_token":   {appExec: true, maintExec: false},  // internal/postgres/mfa_repo.go:513
	"mfa_lookup_admin_by_firebase_uid":     {appExec: false, maintExec: true},  // pgapp_maint CLI (migrations 168-171)
	"mfa_lookup_bootstrap_target":          {appExec: false, maintExec: true},  // pgapp_maint CLI (migrations 168-171)
	"mfa_record_bootstrap_delivery_audit":  {appExec: false, maintExec: true},  // pgapp_maint CLI (migrations 168-171)
	"mfa_resolve_firebase_identity":        {appExec: false, maintExec: false}, // internal helper for pgapp_auth_writer functions
	"mfa_revoke_admin_bootstrap_token":     {appExec: false, maintExec: true},  // pgapp_maint CLI (migrations 168-171)
}

// TestLiveC2DB01_MFABootstrapStateRuntimePrivileges verifies migrations 172 & 173:
//   - pgapp_app, pgapp_maint, and pgapp_worker hold zero effective DML/DDL privileges
//     (SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER) on
//     public.mfa_bootstrap_state and cannot inherit/SET ROLE to pgapp_auth_writer.
//   - Direct SELECT/INSERT/UPDATE/DELETE attempts fail with SQLSTATE 42501.
//   - pgapp_auth_writer retains SELECT, INSERT, UPDATE (and not DELETE/TRUNCATE/REFERENCES/TRIGGER).
//   - Exact 8-function mfa_* SECURITY DEFINER inventory owned by pgapp_auth_writer,
//     pinned search_path=pg_catalog, public, no PUBLIC/pgapp_app/pgapp_worker EXECUTE.
func TestLiveC2DB01_MFABootstrapStateRuntimePrivileges(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		dbURL = os.Getenv("TEST_MAINT_DATABASE_URL")
	}
	if dbURL == "" {
		dbURL = os.Getenv("TEST_DATABASE_MAINT_URL")
	}
	if dbURL == "" {
		if os.Getenv("REQUIRE_DB") == "1" {
			t.Fatal("REQUIRE_DB=1 but TEST_DATABASE_URL/TEST_MAINT_DATABASE_URL/TEST_DATABASE_MAINT_URL is not set")
		}
		t.Skip("TEST_DATABASE_URL not set")
	}
	if err := testutil.ValidateTestURL(dbURL); err != nil {
		t.Fatalf("TEST_DATABASE_URL rejected by live test safety guard: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	// 1. Assert effective privileges via has_table_privilege (including TRUNCATE/REFERENCES/TRIGGER).
	allPrivs := []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES", "TRIGGER"}
	wantByRole := map[string]map[string]bool{
		"pgapp_app":    {},
		"pgapp_maint":  {},
		"pgapp_worker": {},
		"pgapp_auth_writer": {
			"SELECT": true,
			"INSERT": true,
			"UPDATE": true,
		},
	}

	for role, wantMap := range wantByRole {
		for _, priv := range allPrivs {
			var has bool
			if err := pool.QueryRow(ctx,
				`SELECT has_table_privilege($1, 'public.mfa_bootstrap_state', $2)`,
				role, priv,
			).Scan(&has); err != nil {
				t.Fatalf("has_table_privilege(%s, %s): %v", role, priv, err)
			}
			want := wantMap[priv]
			if has != want {
				t.Errorf("role %s %s on public.mfa_bootstrap_state = %v, want %v", role, priv, has, want)
			}
		}

		if role != "pgapp_auth_writer" {
			var isMember bool
			if err := pool.QueryRow(ctx, `SELECT pg_has_role($1, 'pgapp_auth_writer', 'MEMBER')`, role).Scan(&isMember); err != nil {
				t.Fatalf("pg_has_role(%s, pgapp_auth_writer): %v", role, err)
			}
			if isMember {
				t.Errorf("SECURITY: role %s must NOT be a member of pgapp_auth_writer", role)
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

	// 3. Assert exact 8-function mfa_* SECURITY DEFINER inventory, owner, pinned search_path,
	//    and EXECUTE ACL (reject PUBLIC, pgapp_app, and pgapp_worker).
	rows, err := pool.Query(ctx, `
		SELECT p.oid, p.proname, pg_get_userbyid(p.proowner), coalesce(p.proconfig, ARRAY[]::text[])
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'public' AND p.prosecdef AND p.proname LIKE 'mfa_%'
		ORDER BY p.proname
	`)
	if err != nil {
		t.Fatalf("query mfa_* security definer functions: %v", err)
	}
	type fnInfo struct {
		oid   uint32
		name  string
		owner string
		cfg   []string
	}
	var funcs []fnInfo
	for rows.Next() {
		var f fnInfo
		if err := rows.Scan(&f.oid, &f.name, &f.owner, &f.cfg); err != nil {
			rows.Close()
			t.Fatalf("scan: %v", err)
		}
		funcs = append(funcs, f)
	}
	rows.Close()

	seen := make(map[string]bool, len(funcs))
	for _, f := range funcs {
		seen[f.name] = true
		wantPriv, isExpected := expectedMFAFunctions[f.name]
		if !isExpected {
			t.Errorf("unexpected mfa_* SECURITY DEFINER function %q in public schema", f.name)
		}
		if f.owner != "pgapp_auth_writer" {
			t.Errorf("function %s owner = %q, want pgapp_auth_writer", f.name, f.owner)
		}
		hasPinned := false
		for _, c := range f.cfg {
			if c == "search_path=pg_catalog, public" {
				hasPinned = true
			}
		}
		if !hasPinned {
			t.Errorf("function %s missing pinned search_path=pg_catalog, public (got %v)", f.name, f.cfg)
		}

		// No PUBLIC EXECUTE allowed.
		var pubExec bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_proc p, aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) a
				WHERE p.oid = $1 AND a.grantee = 0 AND a.privilege_type = 'EXECUTE'
			)
		`, f.oid).Scan(&pubExec); err != nil {
			t.Fatalf("check PUBLIC EXECUTE on %s: %v", f.name, err)
		}
		if pubExec {
			t.Errorf("SECURITY: function %s grants EXECUTE to PUBLIC", f.name)
		}

		// Enforce exact per-function EXECUTE allowlist for pgapp_app & pgapp_maint; always deny pgapp_worker.
		var appCanExec, maintCanExec, workerCanExec bool
		if err := pool.QueryRow(ctx, `SELECT has_function_privilege('pgapp_app', $1::oid, 'EXECUTE')`, f.oid).Scan(&appCanExec); err != nil {
			t.Fatalf("has_function_privilege(pgapp_app, %s): %v", f.name, err)
		}
		if appCanExec != wantPriv.appExec {
			t.Errorf("SECURITY: pgapp_app EXECUTE on %s = %v, want %v", f.name, appCanExec, wantPriv.appExec)
		}
		if err := pool.QueryRow(ctx, `SELECT has_function_privilege('pgapp_maint', $1::oid, 'EXECUTE')`, f.oid).Scan(&maintCanExec); err != nil {
			t.Fatalf("has_function_privilege(pgapp_maint, %s): %v", f.name, err)
		}
		if maintCanExec != wantPriv.maintExec {
			t.Errorf("SECURITY: pgapp_maint EXECUTE on %s = %v, want %v", f.name, maintCanExec, wantPriv.maintExec)
		}
		if err := pool.QueryRow(ctx, `SELECT has_function_privilege('pgapp_worker', $1::oid, 'EXECUTE')`, f.oid).Scan(&workerCanExec); err != nil {
			t.Fatalf("has_function_privilege(pgapp_worker, %s): %v", f.name, err)
		}
		if workerCanExec {
			t.Errorf("SECURITY: role pgapp_worker must NOT have EXECUTE on %s", f.name)
		}
	}

	for wantName := range expectedMFAFunctions {
		if !seen[wantName] {
			t.Errorf("missing expected mfa_* SECURITY DEFINER function %q", wantName)
		}
	}
	if len(funcs) != len(expectedMFAFunctions) {
		t.Errorf("mfa_* SECURITY DEFINER function count = %d, want exact %d", len(funcs), len(expectedMFAFunctions))
	}
	t.Logf("verified exact %d mfa_* SECURITY DEFINER functions (owner, search_path, no PUBLIC/pgapp_app/pgapp_worker EXECUTE)", len(funcs))
}
