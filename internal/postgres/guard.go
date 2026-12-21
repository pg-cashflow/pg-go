package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RoleInfo captures PostgreSQL security attributes for a connected role.
type RoleInfo struct {
	RoleName         string
	SessionUser      string
	IsSuperuser      bool
	BypassRLS        bool
	IsTableOwner     bool
	HasAppRoleMember bool
}

// QueryRoleInfo inspects the connection role, session user, superuser status, bypassrls status,
// whether the role owns any tables in the public schema, and whether session_user has membership in pgapp_app.
func QueryRoleInfo(ctx context.Context, pool *pgxpool.Pool) (RoleInfo, error) {
	var info RoleInfo
	query := `
		SELECT r.rolname, session_user, r.rolsuper, r.rolbypassrls,
		       EXISTS (SELECT 1 FROM pg_tables WHERE schemaname = 'public' AND tableowner = current_user),
		       COALESCE((SELECT pg_has_role(session_user, 'pgapp_app', 'MEMBER') FROM pg_roles WHERE rolname = 'pgapp_app'), false)
		FROM pg_roles r
		WHERE r.rolname = current_user`
	err := pool.QueryRow(ctx, query).Scan(
		&info.RoleName,
		&info.SessionUser,
		&info.IsSuperuser,
		&info.BypassRLS,
		&info.IsTableOwner,
		&info.HasAppRoleMember,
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
// satisfy the strict pgapp_maint boundary required by cmd/mfa-bootstrap.
func ValidateMaintBootstrapRoleInfo(info RoleInfo, hasUnauthorizedRoleMember bool) error {
	if info.SessionUser != "pgapp_maint" {
		return fmt.Errorf("mfa-bootstrap requires session_user 'pgapp_maint', got %q", info.SessionUser)
	}
	if info.RoleName != "pgapp_maint" {
		return fmt.Errorf("mfa-bootstrap requires current_user 'pgapp_maint', got %q", info.RoleName)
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
	if hasUnauthorizedRoleMember {
		return errors.New("mfa-bootstrap role must not have SET ROLE membership in privileged, superuser, or BYPASSRLS roles")
	}
	return nil
}

// ValidateMaintBootstrapRole verifies against PostgreSQL that the pool is connected as pgapp_maint
// without superuser, BYPASSRLS, table ownership, or unauthorized privileged role memberships.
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

// ValidateRolesConfig validates inspected roles against security requirements.
func ValidateRolesConfig(maintInfo, appInfo RoleInfo, maintURL, appURL, appEnv string) error {
	if appEnv == "production" || appEnv == "staging" {
		if maintURL == appURL {
			return fmt.Errorf("DATABASE_URL and DATABASE_MAINT_URL must differ in %s", appEnv)
		}

		// Maintenance pool checks
		if maintInfo.RoleName != "pgapp_maint" {
			return fmt.Errorf("maintPool connected as '%s'; %s maintenance pool requires 'pgapp_maint'", maintInfo.RoleName, appEnv)
		}
		if !maintInfo.HasAppRoleMember {
			return errors.New("maintPool role must have membership in 'pgapp_app' (pg_has_role(session_user, 'pgapp_app', 'MEMBER')) for scoped transactions")
		}
		if maintInfo.IsSuperuser {
			return errors.New("maintPool role has superuser privileges")
		}
		if maintInfo.BypassRLS {
			return errors.New("maintPool role has BYPASSRLS privilege")
		}
		if maintInfo.IsTableOwner {
			return errors.New("maintPool role owns tables in public schema; table owner sees zero rows under forced RLS")
		}

		// Application pool checks
		if appInfo.RoleName != "pgapp_app" {
			return fmt.Errorf("appPool connected as '%s'; %s app pool requires 'pgapp_app'", appInfo.RoleName, appEnv)
		}
		if !appInfo.HasAppRoleMember {
			return errors.New("appPool role must have membership in 'pgapp_app' (pg_has_role(session_user, 'pgapp_app', 'MEMBER'))")
		}
		if appInfo.IsSuperuser {
			return errors.New("appPool role has superuser privileges")
		}
		if appInfo.BypassRLS {
			return errors.New("appPool role has BYPASSRLS privilege")
		}
		if appInfo.IsTableOwner {
			return errors.New("appPool role owns tables in public schema; table owner sees zero rows under forced RLS")
		}

		return nil
	}

	// Non-production checks
	if maintInfo.RoleName == "pgapp_app" {
		return errors.New("maintPool connected as restricted role 'pgapp_app'; maintenance operations require unscoped role")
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

// ValidateWorkerRoleConfig validates inspected worker role against security requirements.
func ValidateWorkerRoleConfig(workerInfo RoleInfo, appEnv string) error {
	if appEnv == "production" {
		if workerInfo.RoleName != "pgapp_worker" {
			return fmt.Errorf("workerPool connected as '%s'; production worker pool requires 'pgapp_worker'", workerInfo.RoleName)
		}
		if workerInfo.IsSuperuser {
			return errors.New("workerPool role has superuser privileges")
		}
		if workerInfo.BypassRLS {
			return errors.New("workerPool role has BYPASSRLS privilege")
		}
		if workerInfo.IsTableOwner {
			return errors.New("workerPool role owns tables in public schema; table owner sees zero rows under forced RLS")
		}
		return nil
	}

	// Non-production checks
	if workerInfo.RoleName == "pgapp_app" {
		return errors.New("workerPool connected as restricted role 'pgapp_app'; worker operations require unscoped role")
	}

	return nil
}
