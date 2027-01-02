package postgres

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestADR040_Migration202AndBootstrap_LivePG(t *testing.T) {
	if os.Getenv("REQUIRE_DB") != "1" {
		t.Skip("REQUIRE_DB!=1; skipping live ADR-040 migration 202 test")
	}
	dbURL := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if dbURL == "" {
		t.Fatal("TEST_DATABASE_URL is required when REQUIRE_DB=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect test pool: %v", err)
	}
	defer pool.Close()

	mig202Path := filepath.Join("..", "..", "migrations", "202_split_login_identities.sql")
	mig202Bytes, err := os.ReadFile(mig202Path) // #nosec G304
	if err != nil {
		t.Fatalf("read migration 202: %v", err)
	}
	mig202SQL := string(mig202Bytes)

	t.Run("runPre201FreshInstallBootstrapTx_fails_closed_without_opt_in", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()

		err = runPre201FreshInstallBootstrapTx(ctx, tx, MigrateOptions{BootstrapNoLoginPrivilegeRoles: false})
		if err == nil || !strings.Contains(err.Error(), "BootstrapNoLoginPrivilegeRoles=true") {
			t.Fatalf("expected missing opt-in error, got: %v", err)
		}
	})

	t.Run("runPre201FreshInstallBootstrapTx_fails_closed_without_fresh_install_marker", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()

		// Ensure no fresh-install marker exists inside this rolled-back tx.
		if _, err := tx.Exec(ctx, `DROP TABLE IF EXISTS public.schema_bootstrap_markers`); err != nil {
			t.Fatalf("drop marker table in tx: %v", err)
		}
		err = runPre201FreshInstallBootstrapTx(ctx, tx, MigrateOptions{BootstrapNoLoginPrivilegeRoles: true})
		if err == nil || !strings.Contains(err.Error(), "not marked as a fresh install") {
			t.Fatalf("expected missing marker refusal, got: %v", err)
		}
	})

	t.Run("migration_202_idempotent_twice_and_exact_5_edge_matrix", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()

		// First apply
		if _, err := tx.Exec(ctx, mig202SQL); err != nil {
			t.Fatalf("first migration 202 execution failed: %v", err)
		}
		// Second apply (idempotency)
		if _, err := tx.Exec(ctx, mig202SQL); err != nil {
			t.Fatalf("second migration 202 execution failed: %v", err)
		}

		// Verify all 3 wrapper attributes (dormant NOLOGIN, NOINHERIT, least privilege)
		rows, err := tx.Query(ctx, `
			SELECT r.rolname, r.rolcanlogin, r.rolinherit, r.rolsuper, r.rolcreatedb,
			       r.rolcreaterole, r.rolreplication, r.rolbypassrls,
			       EXISTS (SELECT 1 FROM pg_tables WHERE schemaname = 'public' AND tableowner = r.rolname)
			  FROM pg_catalog.pg_roles r
			 WHERE r.rolname IN ('pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login')
			 ORDER BY r.rolname`)
		if err != nil {
			t.Fatalf("query wrapper attrs: %v", err)
		}
		var count int
		for rows.Next() {
			var s ADR040RoleAttributeSnapshot
			if err := rows.Scan(&s.RoleName, &s.CanLogin, &s.Inherit, &s.Superuser, &s.CreateDB, &s.CreateRole, &s.Replication, &s.BypassRLS, &s.OwnsPublicTbl); err != nil {
				rows.Close()
				t.Fatalf("scan wrapper attrs: %v", err)
			}
			if err := ValidateADR040LoginRoleAttributes(s, false); err != nil {
				rows.Close()
				t.Fatalf("wrapper attribute check failed: %v", err)
			}
			count++
		}
		rows.Close()
		if count != 3 {
			t.Fatalf("expected 3 wrapper roles, got %d", count)
		}

		// Verify exact 5-edge membership matrix (excluding PG 16+ CREATEROLE admin row
		// owned by the non-pgapp_* migrator current_user with inherit=false, set=false, admin=true).
		mRows, err := tx.Query(ctx, `
			SELECT r.rolname, g.rolname, m.inherit_option, m.set_option, m.admin_option
			  FROM pg_catalog.pg_auth_members m
			  JOIN pg_catalog.pg_roles r ON r.oid = m.roleid
			  JOIN pg_catalog.pg_roles g ON g.oid = m.member
			 WHERE (
			        g.rolname IN ('pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login')
			        OR r.rolname IN ('pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login')
			        OR (
			            g.rolname IN ('pgapp_app', 'pgapp_worker', 'pgapp_maint')
			            AND r.rolname IN ('pgapp_app', 'pgapp_worker', 'pgapp_maint')
			        )
			    )
			   AND NOT (
			        r.rolname IN ('pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login')
			        AND g.rolname = current_user
			        AND g.rolname NOT LIKE 'pgapp\_%' ESCAPE '\'
			        AND g.rolcreaterole = TRUE
			        AND g.rolsuper = FALSE
			        AND m.admin_option = TRUE
			        AND m.inherit_option = FALSE
			        AND m.set_option = FALSE
			    )
			 ORDER BY g.rolname, r.rolname`)
		if err != nil {
			t.Fatalf("query membership matrix: %v", err)
		}
		var edges []RoleMembershipEdge
		for mRows.Next() {
			var e RoleMembershipEdge
			if err := mRows.Scan(&e.TargetRole, &e.MemberRole, &e.InheritOption, &e.SetOption, &e.AdminOption); err != nil {
				mRows.Close()
				t.Fatalf("scan membership edge: %v", err)
			}
			edges = append(edges, e)
		}
		mRows.Close()
		if err := ValidateADR040MembershipSet(edges); err != nil {
			t.Fatalf("membership matrix check failed: %v", err)
		}

		// Verify NOINHERIT (no passive privilege inheritance) and SET capability (direct & indirect).
		var workerUsage, workerAppUsage, workerSet, workerAppSet bool
		if err := tx.QueryRow(ctx, `
			SELECT pg_has_role('pgapp_worker_login', 'pgapp_worker', 'USAGE'),
			       pg_has_role('pgapp_worker_login', 'pgapp_app', 'USAGE'),
			       pg_has_role('pgapp_worker_login', 'pgapp_worker', 'SET'),
			       pg_has_role('pgapp_worker_login', 'pgapp_app', 'SET')`).Scan(
			&workerUsage, &workerAppUsage, &workerSet, &workerAppSet,
		); err != nil {
			t.Fatalf("check pg_has_role for pgapp_worker_login: %v", err)
		}
		if workerUsage || workerAppUsage {
			t.Fatalf("SECURITY VIOLATION: pgapp_worker_login passively inherits privileges (worker=%v app=%v)", workerUsage, workerAppUsage)
		}
		if !workerSet || !workerAppSet {
			t.Fatalf("pgapp_worker_login missing SET capability (worker=%v app=%v)", workerSet, workerAppSet)
		}

		// Negative path 1: drifted INHERIT on wrapper fails migration 202
		if _, err := tx.Exec(ctx, `SAVEPOINT sp_drift`); err != nil {
			t.Fatalf("savepoint: %v", err)
		}
		if _, err := tx.Exec(ctx, `ALTER ROLE pgapp_app_login INHERIT`); err != nil {
			t.Fatalf("inject inherit drift: %v", err)
		}
		if _, err := tx.Exec(ctx, mig202SQL); err == nil {
			t.Fatal("expected migration 202 to fail closed on drifted INHERIT attribute")
		}
		if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_drift`); err != nil {
			t.Fatalf("rollback savepoint: %v", err)
		}

		// Negative path 2: unexpected direct shortcut pgapp_worker_login -> pgapp_app fails migration 202
		if _, err := tx.Exec(ctx, `SAVEPOINT sp_shortcut`); err != nil {
			t.Fatalf("savepoint: %v", err)
		}
		if _, err := tx.Exec(ctx, `GRANT pgapp_app TO pgapp_worker_login WITH INHERIT FALSE, SET TRUE`); err != nil {
			t.Fatalf("inject shortcut grant: %v", err)
		}
		if _, err := tx.Exec(ctx, mig202SQL); err == nil {
			t.Fatal("expected migration 202 to fail closed on unexpected worker_login->pgapp_app shortcut")
		}
		if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_shortcut`); err != nil {
			t.Fatalf("rollback savepoint: %v", err)
		}
	})
}
