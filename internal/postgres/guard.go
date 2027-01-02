package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RoleInfo captures PostgreSQL security attributes for a connected role (ADR-040).
type RoleInfo struct {
	RoleName            string
	SessionUser         string
	CanLogin            bool
	RoleInherit         bool
	IsSuperuser         bool
	BypassRLS           bool
	IsTableOwner        bool
	HasOwnRoleSet       bool
	HasOwnRoleInherit   bool
	HasAppRoleSet       bool
	HasAppRoleUsage     bool
	HasAppRoleMember    bool
	HasAdminOption      bool
	HasUnexpectedMember bool
	Hop2WorkerAppValid  bool
	Hop2MaintAppValid   bool
}

// QueryRoleInfo inspects the connection role, session_user attributes, ownership,
// SET ROLE capability (direct and indirect), passive USAGE/INHERIT status, ADMIN OPTION,
// unexpected memberships, and both ADR-040 hop-2 membership edges (pgapp_worker -> pgapp_app
// and pgapp_maint -> pgapp_app: exactly one row each with INHERIT FALSE, SET TRUE, ADMIN FALSE).
const roleInfoQuerySQL = `
		SELECT current_user,
		       session_user,
		       r.rolcanlogin,
		       r.rolinherit,
		       r.rolsuper,
		       r.rolbypassrls,
		       EXISTS (
		           SELECT 1 FROM pg_catalog.pg_tables
		            WHERE schemaname = 'public'
		              AND (tableowner = current_user OR tableowner = session_user)
		       ),
		       COALESCE((
		           SELECT COUNT(*) = 1 AND BOOL_AND(m.set_option = true AND m.inherit_option = false AND m.admin_option = false)
		             FROM pg_catalog.pg_auth_members m
		             JOIN pg_catalog.pg_roles target ON target.oid = m.roleid
		             JOIN pg_catalog.pg_roles member ON member.oid = m.member
		            WHERE member.rolname = session_user
		              AND (
		                  (session_user = 'pgapp_app_login'    AND target.rolname = 'pgapp_app') OR
		                  (session_user = 'pgapp_worker_login' AND target.rolname = 'pgapp_worker') OR
		                  (session_user = 'pgapp_maint_login'  AND target.rolname = 'pgapp_maint')
		              )
		       ), false),
		       COALESCE((
		           SELECT EXISTS (
		               SELECT 1
		                 FROM pg_catalog.pg_auth_members m
		                 JOIN pg_catalog.pg_roles target ON target.oid = m.roleid
		                 JOIN pg_catalog.pg_roles member ON member.oid = m.member
		                WHERE member.rolname = session_user
		                  AND m.inherit_option = true
		                  AND (
		                      (session_user = 'pgapp_app_login'    AND target.rolname = 'pgapp_app') OR
		                      (session_user = 'pgapp_worker_login' AND target.rolname = 'pgapp_worker') OR
		                      (session_user = 'pgapp_maint_login'  AND target.rolname = 'pgapp_maint')
		                  )
		           )
		       ), false),
		       COALESCE((SELECT pg_has_role(session_user, 'pgapp_app', 'SET') FROM pg_catalog.pg_roles WHERE rolname = 'pgapp_app'), false),
		       COALESCE((SELECT pg_has_role(session_user, 'pgapp_app', 'USAGE') FROM pg_catalog.pg_roles WHERE rolname = 'pgapp_app'), false),
		       COALESCE((SELECT pg_has_role(session_user, 'pgapp_app', 'MEMBER') FROM pg_catalog.pg_roles WHERE rolname = 'pgapp_app'), false),
		       COALESCE((
		           SELECT EXISTS (
		               SELECT 1
		                 FROM pg_catalog.pg_auth_members m
		                 JOIN pg_catalog.pg_roles member ON member.oid = m.member
		                WHERE member.rolname = session_user
		                  AND m.admin_option = true
		           )
		       ), false),
		       COALESCE((
		           SELECT EXISTS (
		               SELECT 1
		                 FROM pg_catalog.pg_auth_members m
		                 JOIN pg_catalog.pg_roles target ON target.oid = m.roleid
		                 JOIN pg_catalog.pg_roles member ON member.oid = m.member
		                WHERE member.rolname = session_user
		                  AND session_user IN ('pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login')
		                  AND NOT (
		                      (member.rolname = 'pgapp_app_login'    AND target.rolname = 'pgapp_app') OR
		                      (member.rolname = 'pgapp_worker_login' AND target.rolname = 'pgapp_worker') OR
		                      (member.rolname = 'pgapp_maint_login'  AND target.rolname = 'pgapp_maint')
		                  )
		           )
		       ), false),
		       COALESCE((
		           SELECT COUNT(*) = 1 AND BOOL_AND(m.set_option = true AND m.inherit_option = false AND m.admin_option = false)
		             FROM pg_catalog.pg_auth_members m
		             JOIN pg_catalog.pg_roles target ON target.oid = m.roleid
		             JOIN pg_catalog.pg_roles member ON member.oid = m.member
		            WHERE member.rolname = 'pgapp_worker'
		              AND target.rolname = 'pgapp_app'
		       ), false),
		       COALESCE((
		           SELECT COUNT(*) = 1 AND BOOL_AND(m.set_option = true AND m.inherit_option = false AND m.admin_option = false)
		             FROM pg_catalog.pg_auth_members m
		             JOIN pg_catalog.pg_roles target ON target.oid = m.roleid
		             JOIN pg_catalog.pg_roles member ON member.oid = m.member
		            WHERE member.rolname = 'pgapp_maint'
		              AND target.rolname = 'pgapp_app'
		       ), false)
		  FROM pg_catalog.pg_roles r
		 WHERE r.rolname = session_user`

func QueryRoleInfo(ctx context.Context, pool *pgxpool.Pool) (RoleInfo, error) {
	var info RoleInfo
	err := pool.QueryRow(ctx, roleInfoQuerySQL).Scan(
		&info.RoleName,
		&info.SessionUser,
		&info.CanLogin,
		&info.RoleInherit,
		&info.IsSuperuser,
		&info.BypassRLS,
		&info.IsTableOwner,
		&info.HasOwnRoleSet,
		&info.HasOwnRoleInherit,
		&info.HasAppRoleSet,
		&info.HasAppRoleUsage,
		&info.HasAppRoleMember,
		&info.HasAdminOption,
		&info.HasUnexpectedMember,
		&info.Hop2WorkerAppValid,
		&info.Hop2MaintAppValid,
	)
	if err != nil {
		return RoleInfo{}, fmt.Errorf("inspect connection role: %w", err)
	}
	return info, nil
}

// ValidateStartupRoles enforces security boundaries for dual connection pools.
// In production:
// 1. DATABASE_URL and DATABASE_MAINT_URL must differ.
// 2. maintPool role must be 'pgapp_maint', NOSUPERUSER, NOBYPASSRLS, and not table owner.
// 3. appPool role must be 'pgapp_app', NOSUPERUSER, NOBYPASSRLS, and not table owner.
// In non-production:
// maintPool role cannot be 'pgapp_app' (to avoid 0-row silently failing background tasks).
func ValidateStartupRoles(ctx context.Context, maintPool, appPool *pgxpool.Pool, maintURL, appURL, appEnv string) error {
	maintInfo, err := QueryRoleInfo(ctx, maintPool)
	if err != nil {
		return fmt.Errorf("check maint db role: %w", err)
	}

	appInfo := maintInfo
	if maintPool != appPool {
		appInfo, err = QueryRoleInfo(ctx, appPool)
		if err != nil {
			return fmt.Errorf("check app db role: %w", err)
		}
	}

	return ValidateRolesConfig(maintInfo, appInfo, maintURL, appURL, appEnv)
}

// ValidateMaintBootstrapRoleInfo checks that a RoleInfo and privileged-membership flag
// satisfy the strict ADR-040 pgapp_maint_login boundary required by cmd/mfa-bootstrap.
// Legacy direct login as pgapp_maint is unconditionally rejected (no fallback).
func ValidateMaintBootstrapRoleInfo(info RoleInfo, hasUnauthorizedRoleMember bool) error {
	if info.SessionUser != DBRoleMaintLogin {
		return fmt.Errorf("mfa-bootstrap requires session_user '%s', got %q", DBRoleMaintLogin, info.SessionUser)
	}
	if info.RoleName != DBRoleMaintLogin {
		return fmt.Errorf("mfa-bootstrap requires startup current_user '%s', got %q", DBRoleMaintLogin, info.RoleName)
	}
	if !info.CanLogin {
		return fmt.Errorf("mfa-bootstrap role '%s' must have LOGIN attribute", DBRoleMaintLogin)
	}
	if info.RoleInherit {
		return fmt.Errorf("mfa-bootstrap role '%s' must be NOINHERIT", DBRoleMaintLogin)
	}
	if info.IsSuperuser {
		return errors.New("mfa-bootstrap role must not be superuser")
	}
	if info.BypassRLS {
		return errors.New("mfa-bootstrap role must not have BYPASSRLS")
	}
	if info.IsTableOwner {
		return errors.New("mfa-bootstrap role must not own tables in public schema")
	}
	if info.HasOwnRoleInherit {
		return fmt.Errorf("mfa-bootstrap role '%s' must not passively inherit 'pgapp_maint' (inherit_option must be false)", DBRoleMaintLogin)
	}
	if !info.HasOwnRoleSet {
		return fmt.Errorf("mfa-bootstrap role '%s' must have SET membership in 'pgapp_maint' (INHERIT FALSE, SET TRUE, ADMIN FALSE)", DBRoleMaintLogin)
	}
	if info.HasAppRoleUsage {
		return fmt.Errorf("mfa-bootstrap role '%s' must not passively inherit 'pgapp_app' privileges (USAGE must be false)", DBRoleMaintLogin)
	}
	if info.HasAdminOption {
		return fmt.Errorf("mfa-bootstrap role '%s' must not hold ADMIN OPTION on any membership", DBRoleMaintLogin)
	}
	if info.HasUnexpectedMember {
		return fmt.Errorf("mfa-bootstrap role '%s' has unexpected role membership(s)", DBRoleMaintLogin)
	}
	if !info.Hop2MaintAppValid {
		return errors.New("mfa-bootstrap hop-2 membership pgapp_maint -> pgapp_app invalid (expected exactly 1 row with INHERIT FALSE, SET TRUE, ADMIN FALSE)")
	}
	if !info.Hop2WorkerAppValid {
		return errors.New("mfa-bootstrap hop-2 membership pgapp_worker -> pgapp_app invalid (expected exactly 1 row with INHERIT FALSE, SET TRUE, ADMIN FALSE)")
	}
	if hasUnauthorizedRoleMember {
		return errors.New("mfa-bootstrap role must not have SET ROLE membership in privileged, superuser, or BYPASSRLS roles")
	}
	return nil
}

// ValidateMaintBootstrapRole verifies against PostgreSQL that the pool is connected as
// pgapp_maint_login (ADR-040) without superuser, BYPASSRLS, table ownership, passive
// inheritance, ADMIN OPTION, or unauthorized privileged role memberships.
func ValidateMaintBootstrapRole(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("nil database pool")
	}
	info, err := QueryRoleInfo(ctx, pool)
	if err != nil {
		return err
	}
	var hasUnauthorized bool
	err = pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_roles r
			WHERE r.rolname <> current_user
			  AND (
				r.rolsuper
				OR r.rolbypassrls
				OR r.rolname IN ('pgapp_auth_writer', 'pgapp_platform_ops', 'neondb_owner')
			  )
			  AND pg_has_role(session_user, r.oid, 'MEMBER')
		)
	`).Scan(&hasUnauthorized)
	if err != nil {
		return fmt.Errorf("inspect privileged role memberships: %w", err)
	}
	return ValidateMaintBootstrapRoleInfo(info, hasUnauthorized)
}

// validateSplitLoginPool enforces ADR-040 startup identity invariants for a deployed pool.
func validateSplitLoginPool(poolLabel string, info RoleInfo, wantLogin, appEnv string) error {
	if info.SessionUser != wantLogin {
		return fmt.Errorf("%s requires session_user '%s' in %s, got '%s'", poolLabel, wantLogin, appEnv, info.SessionUser)
	}
	if info.RoleName != wantLogin {
		return fmt.Errorf("%s connected as '%s'; %s %s requires startup current_user '%s'", poolLabel, info.RoleName, appEnv, poolLabel, wantLogin)
	}
	if !info.CanLogin {
		return fmt.Errorf("%s role '%s' must have LOGIN attribute", poolLabel, wantLogin)
	}
	if info.RoleInherit {
		return fmt.Errorf("%s role '%s' must be NOINHERIT", poolLabel, wantLogin)
	}
	if info.IsSuperuser {
		return fmt.Errorf("%s role has superuser privileges", poolLabel)
	}
	if info.BypassRLS {
		return fmt.Errorf("%s role has BYPASSRLS privilege", poolLabel)
	}
	if info.IsTableOwner {
		return fmt.Errorf("%s role owns tables in public schema; table owner sees zero rows under forced RLS", poolLabel)
	}
	if !info.HasOwnRoleSet {
		return fmt.Errorf("%s role '%s' must have SET membership in its paired privilege role", poolLabel, wantLogin)
	}
	if info.HasOwnRoleInherit {
		return fmt.Errorf("%s role '%s' must not passively inherit paired privilege role (inherit_option must be false)", poolLabel, wantLogin)
	}
	if info.HasAppRoleUsage {
		return fmt.Errorf("%s role '%s' must not passively inherit 'pgapp_app' privileges (USAGE must be false)", poolLabel, wantLogin)
	}
	if !info.HasAppRoleMember || !info.HasAppRoleSet {
		return fmt.Errorf("%s role must have SET membership in 'pgapp_app' for scoped transactions", poolLabel)
	}
	if info.HasAdminOption {
		return fmt.Errorf("%s role '%s' must not hold ADMIN OPTION on any membership", poolLabel, wantLogin)
	}
	if info.HasUnexpectedMember {
		return fmt.Errorf("%s role '%s' has unexpected role membership(s)", poolLabel, wantLogin)
	}
	if wantLogin == DBRoleWorkerLogin && !info.Hop2WorkerAppValid {
		return fmt.Errorf("%s hop-2 membership pgapp_worker -> pgapp_app invalid (expected exactly 1 row with INHERIT FALSE, SET TRUE, ADMIN FALSE)", poolLabel)
	}
	if wantLogin == DBRoleMaintLogin && !info.Hop2MaintAppValid {
		return fmt.Errorf("%s hop-2 membership pgapp_maint -> pgapp_app invalid (expected exactly 1 row with INHERIT FALSE, SET TRUE, ADMIN FALSE)", poolLabel)
	}
	if !info.Hop2WorkerAppValid || !info.Hop2MaintAppValid {
		return fmt.Errorf("%s detected invalid ADR-040 hop-2 membership graph (worker->app=%v, maint->app=%v)", poolLabel, info.Hop2WorkerAppValid, info.Hop2MaintAppValid)
	}
	return nil
}

// ValidateRolesConfig validates inspected roles against ADR-040 security requirements.
func ValidateRolesConfig(maintInfo, appInfo RoleInfo, maintURL, appURL, appEnv string) error {
	if appEnv == "production" || appEnv == "staging" {
		if maintURL == appURL {
			return fmt.Errorf("DATABASE_URL and DATABASE_MAINT_URL must differ in %s", appEnv)
		}
		if err := validateSplitLoginPool("maintPool", maintInfo, DBRoleMaintLogin, appEnv); err != nil {
			return err
		}
		if err := validateSplitLoginPool("appPool", appInfo, DBRoleAppLogin, appEnv); err != nil {
			return err
		}
		return nil
	}

	// Non-production checks
	if maintInfo.RoleName == DBRoleApp || maintInfo.RoleName == DBRoleAppLogin {
		return errors.New("maintPool connected as restricted app role; maintenance operations require unscoped role")
	}

	return nil
}

// ValidateWorkerRole enforces security boundaries for background worker connection pools (ADR-030).
// In production:
// - workerPool role must be 'pgapp_worker', NOSUPERUSER, NOBYPASSRLS, and not table owner.
// In non-production:
// - workerPool role cannot be 'pgapp_app' (to avoid 0-row silently failing background tasks under forced RLS).
func ValidateWorkerRole(ctx context.Context, pool *pgxpool.Pool, appEnv string) error {
	info, err := QueryRoleInfo(ctx, pool)
	if err != nil {
		return fmt.Errorf("check worker db role: %w", err)
	}
	return ValidateWorkerRoleConfig(info, appEnv)
}

// PlatformOpsRoleInfo captures PostgreSQL security attributes for the dedicated
// platform-ops login pool (pgapp_platform_ops_login).
type PlatformOpsRoleInfo struct {
	SessionUser          string
	CurrentUser          string
	RoleInherit          bool
	IsSuperuser          bool
	BypassRLS            bool
	IsTableOwner         bool
	HasPlatformOpsSet    bool
	HasAppRoleMembership bool
}

// ValidatePlatformOpsRoleInfo enforces strict least-privilege invariants for the
// dedicated platform-ops connection pool in staging and production.
func ValidatePlatformOpsRoleInfo(info PlatformOpsRoleInfo, appEnv string) error {
	if appEnv != "production" && appEnv != "staging" {
		return nil
	}
	if info.SessionUser != "pgapp_platform_ops_login" {
		return fmt.Errorf("platformOpsPool requires session_user 'pgapp_platform_ops_login', got %q", info.SessionUser)
	}
	if info.CurrentUser != "pgapp_platform_ops_login" {
		return fmt.Errorf("platformOpsPool requires current_user 'pgapp_platform_ops_login', got %q", info.CurrentUser)
	}
	if info.RoleInherit {
		return errors.New("platformOpsPool role must be NOINHERIT")
	}
	if info.IsSuperuser {
		return errors.New("platformOpsPool role must not be superuser")
	}
	if info.BypassRLS {
		return errors.New("platformOpsPool role must not have BYPASSRLS")
	}
	if info.IsTableOwner {
		return errors.New("platformOpsPool role must not own tables in public schema")
	}
	if !info.HasPlatformOpsSet {
		return errors.New("platformOpsPool role must have SET membership in 'pgapp_platform_ops'")
	}
	if info.HasAppRoleMembership {
		return errors.New("platformOpsPool role must not have membership in 'pgapp_app'")
	}
	return nil
}

// ValidatePlatformOpsRole inspects the connected platform-ops pool against PostgreSQL
// and enforces strict pgapp_platform_ops_login boundaries in staging and production.
func ValidatePlatformOpsRole(ctx context.Context, pool *pgxpool.Pool, appEnv string) error {
	if appEnv != "production" && appEnv != "staging" {
		return nil
	}
	if pool == nil {
		return errors.New("platformOpsPool is required in deployed environments")
	}
	var info PlatformOpsRoleInfo
	query := `
		SELECT session_user,
		       current_user,
		       r.rolinherit,
		       r.rolsuper,
		       r.rolbypassrls,
		       EXISTS (SELECT 1 FROM pg_tables WHERE schemaname = 'public' AND tableowner = current_user),
		       COALESCE((
		           SELECT EXISTS (
		               SELECT 1
		               FROM pg_auth_members m
		               JOIN pg_roles granted ON granted.oid = m.roleid
		               JOIN pg_roles member ON member.oid = m.member
		               WHERE granted.rolname = 'pgapp_platform_ops'
		                 AND member.rolname = session_user
		                 AND m.set_option = true
		           )
		       ), false),
		       COALESCE((SELECT pg_has_role(session_user, 'pgapp_app', 'MEMBER') FROM pg_roles WHERE rolname = 'pgapp_app'), false)
		FROM pg_roles r
		WHERE r.rolname = current_user`
	if err := pool.QueryRow(ctx, query).Scan(
		&info.SessionUser,
		&info.CurrentUser,
		&info.RoleInherit,
		&info.IsSuperuser,
		&info.BypassRLS,
		&info.IsTableOwner,
		&info.HasPlatformOpsSet,
		&info.HasAppRoleMembership,
	); err != nil {
		return fmt.Errorf("check platform_ops db role: %w", err)
	}
	return ValidatePlatformOpsRoleInfo(info, appEnv)
}

// ValidateWorkerRoleConfig validates inspected worker role against ADR-040 security requirements.
func ValidateWorkerRoleConfig(workerInfo RoleInfo, appEnv string) error {
	if appEnv == "production" || appEnv == "staging" {
		return validateSplitLoginPool("workerPool", workerInfo, DBRoleWorkerLogin, appEnv)
	}

	// Non-production checks
	if workerInfo.RoleName == DBRoleApp || workerInfo.RoleName == DBRoleAppLogin {
		return errors.New("workerPool connected as restricted app role; worker operations require unscoped role")
	}

	return nil
}
