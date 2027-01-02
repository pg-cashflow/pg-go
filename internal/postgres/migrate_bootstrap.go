package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// migration201Version is the exact filename of the immutable migration that asserts
	// pgapp_app, pgapp_worker, and pgapp_maint are NOLOGIN.
	migration201Version = "201_harden_journal_and_outbox_rls_privileges.sql"

	// freshInstallBootstrapMarker records that this database began migrating from an empty
	// schema_migrations table under ADR-040. Existing upgrades never receive this marker.
	freshInstallBootstrapMarker = "adr040_fresh_install_v1"

	// DBRoleAppLogin is the dedicated LOGIN identity for pgapp_app (ADR-040).
	DBRoleAppLogin = "pgapp_app_login"
	// DBRoleWorkerLogin is the dedicated LOGIN identity for pgapp_worker (ADR-040).
	DBRoleWorkerLogin = "pgapp_worker_login"
	// DBRoleMaintLogin is the dedicated LOGIN identity for pgapp_maint (ADR-040).
	DBRoleMaintLogin = "pgapp_maint_login"
)

// MigrateOptions controls explicit, non-default behaviors of MigrateWithOptions.
// Ordinary application startup calls Migrate(), which passes the zero value.
type MigrateOptions struct {
	// BootstrapNoLoginPrivilegeRoles opts a fresh-install migration run into the atomic
	// pre-201 bootstrap that creates/verifies dormant *_login wrappers and exact 5-edge
	// memberships before setting pgapp_app, pgapp_worker, and pgapp_maint to NOLOGIN.
	//
	// Must only be enabled via explicit operator/CLI intent (--bootstrap-nologin-privilege-roles),
	// never via ambient environment variables. Rejected unless the durable fresh-install marker
	// is present in schema_bootstrap_markers.
	BootstrapNoLoginPrivilegeRoles bool
}

// pre201BootstrapSQL creates dormant *_login wrapper identities (if absent), enforces the
// exact ADR-040 5-edge membership matrix (INHERIT FALSE, SET TRUE, ADMIN FALSE) without
// mutating existing wrapper LOGIN flags or passwords, and transitions pgapp_app/worker/maint
// to NOLOGIN immediately prior to executing unchanged migration 201 inside the same tx.
const pre201BootstrapSQL = `
DO $$
DECLARE
    v_wrapper TEXT;
    v_priv    TEXT;
    v_edge    RECORD;
    v_bad     TEXT;
    v_cnt     INT;
    v_canlogin BOOLEAN;
    v_inherit  BOOLEAN;
    v_super    BOOLEAN;
    v_createdb BOOLEAN;
    v_createrole BOOLEAN;
    v_repl     BOOLEAN;
    v_bypass   BOOLEAN;
BEGIN
    -- 1. Verify all 3 target privilege roles already exist (created by 057/069).
    FOREACH v_priv IN ARRAY ARRAY['pgapp_app', 'pgapp_worker', 'pgapp_maint'] LOOP
        IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = v_priv) THEN
            RAISE EXCEPTION 'pre-201 bootstrap aborted: privilege role % does not exist', v_priv;
        END IF;
    END LOOP;

    -- 2. Create or verify the 3 dormant login wrapper identities (no passwords in SQL).
    FOREACH v_wrapper IN ARRAY ARRAY['pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login'] LOOP
        IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = v_wrapper) THEN
            EXECUTE format(
                'CREATE ROLE %I WITH NOLOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS',
                v_wrapper
            );
        END IF;

        SELECT rolcanlogin, rolinherit, rolsuper, rolcreatedb, rolcreaterole, rolreplication, rolbypassrls
          INTO v_canlogin, v_inherit, v_super, v_createdb, v_createrole, v_repl, v_bypass
          FROM pg_catalog.pg_roles
         WHERE rolname = v_wrapper;

        IF v_canlogin IS DISTINCT FROM FALSE
           OR v_inherit IS DISTINCT FROM FALSE
           OR v_super IS DISTINCT FROM FALSE
           OR v_createdb IS DISTINCT FROM FALSE
           OR v_createrole IS DISTINCT FROM FALSE
           OR v_repl IS DISTINCT FROM FALSE
           OR v_bypass IS DISTINCT FROM FALSE THEN
            RAISE EXCEPTION
                'pre-201 bootstrap aborted: wrapper % has unexpected attributes (login=%, inherit=%, super=%, createdb=%, createrole=%, repl=%, bypassrls=%)',
                v_wrapper, v_canlogin, v_inherit, v_super, v_createdb, v_createrole, v_repl, v_bypass;
        END IF;

        IF EXISTS (
            SELECT 1 FROM pg_catalog.pg_tables
             WHERE schemaname = 'public' AND tableowner = v_wrapper
        ) THEN
            RAISE EXCEPTION 'pre-201 bootstrap aborted: wrapper % must not own tables in public schema', v_wrapper;
        END IF;
    END LOOP;

    -- 3. Grant the 5 exact membership edges only if absent (never silently repair drift).
    FOR v_edge IN
        SELECT * FROM (VALUES
            ('pgapp_app',    'pgapp_app_login'),
            ('pgapp_worker', 'pgapp_worker_login'),
            ('pgapp_maint',  'pgapp_maint_login'),
            ('pgapp_app',    'pgapp_worker'),
            ('pgapp_app',    'pgapp_maint')
        ) AS t(target_role, member_role)
    LOOP
        IF NOT EXISTS (
            SELECT 1
              FROM pg_catalog.pg_auth_members m
              JOIN pg_catalog.pg_roles r ON r.oid = m.roleid
              JOIN pg_catalog.pg_roles g ON g.oid = m.member
             WHERE r.rolname = v_edge.target_role
               AND g.rolname = v_edge.member_role
        ) THEN
            EXECUTE format(
                'GRANT %I TO %I WITH INHERIT FALSE, SET TRUE',
                v_edge.target_role, v_edge.member_role
            );
        END IF;
    END LOOP;

    -- 4. Verify all 5 exact membership edges: exactly 1 grant row AND compliant options
    --    (closes PG 16+ multi-grantor duplicate-row bypass where a second grantor adds drift).
    FOR v_edge IN
        SELECT * FROM (VALUES
            ('pgapp_app',    'pgapp_app_login'),
            ('pgapp_worker', 'pgapp_worker_login'),
            ('pgapp_maint',  'pgapp_maint_login'),
            ('pgapp_app',    'pgapp_worker'),
            ('pgapp_app',    'pgapp_maint')
        ) AS t(target_role, member_role)
    LOOP
        SELECT COUNT(*)
          INTO v_cnt
          FROM pg_catalog.pg_auth_members m
          JOIN pg_catalog.pg_roles r ON r.oid = m.roleid
          JOIN pg_catalog.pg_roles g ON g.oid = m.member
         WHERE r.rolname = v_edge.target_role
           AND g.rolname = v_edge.member_role;

        IF v_cnt <> 1 THEN
            RAISE EXCEPTION
                'pre-201 bootstrap aborted: membership % -> % has % grant row(s) (expected exactly 1)',
                v_edge.member_role, v_edge.target_role, v_cnt;
        END IF;

        SELECT COUNT(*)
          INTO v_cnt
          FROM pg_catalog.pg_auth_members m
          JOIN pg_catalog.pg_roles r ON r.oid = m.roleid
          JOIN pg_catalog.pg_roles g ON g.oid = m.member
         WHERE r.rolname = v_edge.target_role
           AND g.rolname = v_edge.member_role
           AND m.inherit_option = FALSE
           AND m.set_option = TRUE
           AND m.admin_option = FALSE;

        IF v_cnt <> 1 THEN
            RAISE EXCEPTION
                'pre-201 bootstrap aborted: membership % -> % missing or drifted (expected inherit=false, set=true, admin=false)',
                v_edge.member_role, v_edge.target_role;
        END IF;
    END LOOP;

    -- 5. Reject any unexpected outbound OR inbound membership involving the 3 login wrappers.
    --    Allow only PostgreSQL 16+'s automatic CREATEROLE admin row (current_user -> wrapper
    --    with admin_option=true, inherit_option=false, set_option=false) when current_user is
    --    not itself a pgapp_* runtime/privilege role.
    SELECT string_agg(g.rolname || '->' || r.rolname, ', ' ORDER BY g.rolname, r.rolname)
      INTO v_bad
      FROM pg_catalog.pg_auth_members m
      JOIN pg_catalog.pg_roles r ON r.oid = m.roleid
      JOIN pg_catalog.pg_roles g ON g.oid = m.member
     WHERE (
           g.rolname IN ('pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login')
           OR r.rolname IN ('pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login')
       )
       AND NOT (
           (g.rolname = 'pgapp_app_login'    AND r.rolname = 'pgapp_app') OR
           (g.rolname = 'pgapp_worker_login' AND r.rolname = 'pgapp_worker') OR
           (g.rolname = 'pgapp_maint_login'  AND r.rolname = 'pgapp_maint') OR
           (
               r.rolname IN ('pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login')
               AND g.rolname = current_user
               AND g.rolname NOT LIKE 'pgapp\_%' ESCAPE '\'
               AND g.rolcreaterole = TRUE
               AND g.rolsuper = FALSE
               AND m.admin_option = TRUE
               AND m.inherit_option = FALSE
               AND m.set_option = FALSE
           )
       );

    IF v_bad IS NOT NULL THEN
        RAISE EXCEPTION 'pre-201 bootstrap aborted: unexpected wrapper memberships: %', v_bad;
    END IF;

    -- 6. Reject any forbidden cross-role membership between privilege roles.
    SELECT string_agg(g.rolname || '->' || r.rolname, ', ' ORDER BY g.rolname, r.rolname)
      INTO v_bad
      FROM pg_catalog.pg_auth_members m
      JOIN pg_catalog.pg_roles r ON r.oid = m.roleid
      JOIN pg_catalog.pg_roles g ON g.oid = m.member
     WHERE g.rolname IN ('pgapp_app', 'pgapp_worker', 'pgapp_maint')
       AND r.rolname IN ('pgapp_app', 'pgapp_worker', 'pgapp_maint')
       AND NOT (
           (g.rolname = 'pgapp_worker' AND r.rolname = 'pgapp_app') OR
           (g.rolname = 'pgapp_maint'  AND r.rolname = 'pgapp_app')
       );

    IF v_bad IS NOT NULL THEN
        RAISE EXCEPTION 'pre-201 bootstrap aborted: unexpected privilege-role memberships: %', v_bad;
    END IF;

    -- 7. Defensively revoke runtime access to schema_bootstrap_markers if present.
    IF to_regclass('public.schema_bootstrap_markers') IS NOT NULL THEN
        REVOKE ALL ON TABLE public.schema_bootstrap_markers FROM PUBLIC;
        REVOKE ALL ON TABLE public.schema_bootstrap_markers FROM pgapp_app, pgapp_worker, pgapp_maint;
    END IF;

    -- 8. Transition privilege roles to NOLOGIN (idempotent no-op if already NOLOGIN).
    ALTER ROLE pgapp_app    NOLOGIN;
    ALTER ROLE pgapp_worker NOLOGIN;
    ALTER ROLE pgapp_maint  NOLOGIN;
END $$;
`

// ensureBootstrapMarkerTable records freshInstallBootstrapMarker inside the advisory-locked
// transaction strictly when schema_migrations is empty, revoking all privileges from PUBLIC
// and runtime roles. Existing databases (migCount > 0) never create or modify the table.
func ensureBootstrapMarkerTable(ctx context.Context, conn *pgxpool.Conn, lockID int64) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin bootstrap marker tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockID); err != nil {
		return fmt.Errorf("acquire advisory lock for bootstrap marker: %w", err)
	}
	var migCount int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&migCount); err != nil {
		return fmt.Errorf("count schema_migrations for bootstrap marker: %w", err)
	}
	if migCount > 0 {
		return tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS public.schema_bootstrap_markers (
			marker TEXT PRIMARY KEY,
			recorded_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`); err != nil {
		return fmt.Errorf("ensure schema_bootstrap_markers: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		DO $$
		DECLARE v_role TEXT;
		BEGIN
			REVOKE ALL ON TABLE public.schema_bootstrap_markers FROM PUBLIC;
			FOREACH v_role IN ARRAY ARRAY['pgapp_app', 'pgapp_worker', 'pgapp_maint'] LOOP
				IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = v_role) THEN
					EXECUTE format('REVOKE ALL ON TABLE public.schema_bootstrap_markers FROM %I', v_role);
				END IF;
			END LOOP;
		END $$`); err != nil {
		return fmt.Errorf("revoke schema_bootstrap_markers privileges: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.schema_bootstrap_markers (marker)
		VALUES ($1)
		ON CONFLICT (marker) DO NOTHING`, freshInstallBootstrapMarker); err != nil {
		return fmt.Errorf("record fresh-install bootstrap marker: %w", err)
	}
	return tx.Commit(ctx)
}

// runPre201FreshInstallBootstrapTx enforces ADR-040 preconditions and executes pre201BootstrapSQL
// atomically inside the migration 201 transaction.
func runPre201FreshInstallBootstrapTx(ctx context.Context, tx pgx.Tx, opts MigrateOptions) error {
	if !opts.BootstrapNoLoginPrivilegeRoles {
		return errors.New("migration 201 is pending: pre-201 role bootstrap requires explicit MigrateOptions.BootstrapNoLoginPrivilegeRoles=true (CLI flag --bootstrap-nologin-privilege-roles); see docs/adr/040-split-login-and-privilege-roles.md")
	}

	var tableExists bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('public.schema_bootstrap_markers') IS NOT NULL`).Scan(&tableExists); err != nil {
		return fmt.Errorf("check schema_bootstrap_markers existence: %w", err)
	}
	if !tableExists {
		return errors.New("pre-201 bootstrap refused: target database is not marked as a fresh install (schema_bootstrap_markers absent); use the ADR-040 existing-database adoption procedure instead of --bootstrap-nologin-privilege-roles")
	}

	var hasMarker bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM public.schema_bootstrap_markers WHERE marker = $1
		)`, freshInstallBootstrapMarker).Scan(&hasMarker); err != nil {
		return fmt.Errorf("verify fresh-install bootstrap marker: %w", err)
	}
	if !hasMarker {
		return errors.New("pre-201 bootstrap refused: target database is not marked as a fresh install (existing upgrade detected); use the ADR-040 existing-database adoption procedure instead of --bootstrap-nologin-privilege-roles")
	}

	var isSuper, isCreateRole bool
	var curUser string
	if err := tx.QueryRow(ctx, `
		SELECT current_user, rolsuper, rolcreaterole
		  FROM pg_catalog.pg_roles
		 WHERE rolname = current_user`).Scan(&curUser, &isSuper, &isCreateRole); err != nil {
		return fmt.Errorf("inspect migrator role privileges: %w", err)
	}
	if !isSuper && !isCreateRole {
		return fmt.Errorf("pre-201 bootstrap refused: migrator role %q lacks SUPERUSER or CREATEROLE privilege", curUser)
	}

	if _, err := tx.Exec(ctx, pre201BootstrapSQL); err != nil {
		return fmt.Errorf("pre-201 bootstrap SQL failed: %w", err)
	}
	return nil
}
