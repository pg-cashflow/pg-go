package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ExpectedDBIdentity specifies the post-connect PostgreSQL identity required for a pool.
type ExpectedDBIdentity struct {
	AppEnv       string
	PoolRole     string
	ExpectedDB   string
	ExpectedUser string
	RequireTLS   bool
}

// ActualDBIdentity captures live session identity reported by PostgreSQL itself.
type ActualDBIdentity struct {
	DatabaseName     string
	SessionUser      string
	CurrentUser      string
	ServerVersionNum int
	BackendPID       int32
	SSLActive        bool
	SSLVersion       string
}

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// QueryDBIdentity inspects the live database name, authenticated role, server version,
// backend PID, and TLS status for the current session (Level B check).
func QueryDBIdentity(ctx context.Context, q rowQuerier) (ActualDBIdentity, error) {
	var id ActualDBIdentity
	const query = `
		SELECT
			current_database(),
			session_user,
			current_user,
			current_setting('server_version_num')::integer,
			pg_backend_pid(),
			COALESCE((SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()), false),
			COALESCE((SELECT version FROM pg_stat_ssl WHERE pid = pg_backend_pid()), '')
	`
	if err := q.QueryRow(ctx, query).Scan(
		&id.DatabaseName,
		&id.SessionUser,
		&id.CurrentUser,
		&id.ServerVersionNum,
		&id.BackendPID,
		&id.SSLActive,
		&id.SSLVersion,
	); err != nil {
		return ActualDBIdentity{}, fmt.Errorf("query db identity: %w", err)
	}
	return id, nil
}

// ValidateActualDBIdentity fails closed when the live session's database name,
// role, or TLS state does not match the expected environment contract.
func ValidateActualDBIdentity(expected ExpectedDBIdentity, actual ActualDBIdentity) error {
	expDB := strings.TrimSpace(expected.ExpectedDB)
	if expDB != "" && actual.DatabaseName != expDB {
		return fmt.Errorf(
			"db identity mismatch [env=%s pool=%s]: database %q != expected %q",
			expected.AppEnv, expected.PoolRole, actual.DatabaseName, expDB,
		)
	}
	expUser := strings.TrimSpace(expected.ExpectedUser)
	if expUser != "" && actual.SessionUser != "" && actual.SessionUser != expUser {
		return fmt.Errorf(
			"db identity mismatch [env=%s pool=%s]: session_user %q != expected %q",
			expected.AppEnv, expected.PoolRole, actual.SessionUser, expUser,
		)
	}
	if expUser != "" && actual.CurrentUser != expUser {
		return fmt.Errorf(
			"db identity mismatch [env=%s pool=%s]: current_user %q != expected %q",
			expected.AppEnv, expected.PoolRole, actual.CurrentUser, expUser,
		)
	}
	if expected.RequireTLS && !actual.SSLActive {
		return fmt.Errorf(
			"db identity mismatch [env=%s pool=%s]: TLS session is required but pg_stat_ssl.ssl=false",
			expected.AppEnv, expected.PoolRole,
		)
	}
	return nil
}

// AttachIdentityGuard composes Level B live database identity verification with any
// existing pgxpool.Config.AfterConnect hook without overwriting it.
func AttachIdentityGuard(cfg *pgxpool.Config, expected *ExpectedDBIdentity) {
	if cfg == nil || expected == nil {
		return
	}
	AttachIdentityGuardWithQuerier(cfg, *expected, func(ctx context.Context, conn *pgx.Conn) (ActualDBIdentity, error) {
		return QueryDBIdentity(ctx, conn)
	})
}

// AttachIdentityGuardWithQuerier is the testable core of AttachIdentityGuard.
// It runs any prior AfterConnect hook first, then executes the identity query and validator.
func AttachIdentityGuardWithQuerier(
	cfg *pgxpool.Config,
	expected ExpectedDBIdentity,
	queryFn func(ctx context.Context, conn *pgx.Conn) (ActualDBIdentity, error),
) {
	if cfg == nil {
		return
	}
	prev := cfg.AfterConnect
	exp := expected
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if prev != nil {
			if err := prev(ctx, conn); err != nil {
				return fmt.Errorf("existing connection initialization: %w", err)
			}
		}
		actual, err := queryFn(ctx, conn)
		if err != nil {
			return fmt.Errorf("query database identity: %w", err)
		}
		if err := ValidateActualDBIdentity(exp, actual); err != nil {
			return fmt.Errorf("database identity mismatch: %w", err)
		}
		return nil
	}
}

// SanitizedDBIdentityAttrs returns safe structured log fields with no credentials or full DSN.
func SanitizedDBIdentityAttrs(expected ExpectedDBIdentity, actual ActualDBIdentity, host string) []any {
	return []any{
		"app_env", expected.AppEnv,
		"pool_role", expected.PoolRole,
		"db_host", host,
		"db_name", actual.DatabaseName,
		"db_user", actual.CurrentUser,
		"pg_version_num", actual.ServerVersionNum,
		"ssl_active", actual.SSLActive,
		"ssl_version", actual.SSLVersion,
	}
}
