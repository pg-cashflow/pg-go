package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/config"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

func TestInitSearchPool_FailClosed(t *testing.T) {
	injectedErr := errors.New("search pool identity mismatch")
	failingFactory := func(context.Context, string, *postgres.ExpectedDBIdentity) (*pgxpool.Pool, error) {
		return nil, injectedErr
	}

	t.Run("staging fails closed without falling back to maintPool", func(t *testing.T) {
		cfg := &config.Config{
			AppEnv:                 "staging",
			DatabaseMaintURL:       "postgres://pgapp_maint:pw@localhost/pg_staging?sslmode=verify-full",
			PGEnvExpectedDB:        "pg_staging",
			PGEnvExpectedMaintUser: "pgapp_maint",
		}
		var maint pgxpool.Pool
		p, owned, err := initSearchPool(context.Background(), cfg, true, &maint, nil, failingFactory)
		if err == nil {
			t.Fatal("expected error in staging when searchPool fails")
		}
		if !errors.Is(err, injectedErr) || !strings.Contains(err.Error(), "search db pool:") {
			t.Fatalf("unexpected error: %v", err)
		}
		if p != nil || owned {
			t.Fatalf("expected nil pool and owned=false on failure, got p=%v owned=%v", p, owned)
		}
	})

	t.Run("managed development fails closed without falling back to maintPool", func(t *testing.T) {
		cfg := &config.Config{
			AppEnv:                 "development",
			AppEnvSet:              true,
			DatabaseMaintURL:       "postgres://pgapp_maint:pw@localhost/pg_dev?sslmode=verify-full",
			PGEnvExpectedHost:      "localhost",
			PGEnvExpectedDB:        "pg_dev",
			PGEnvExpectedMaintUser: "pgapp_maint",
		}
		var maint pgxpool.Pool
		p, owned, err := initSearchPool(context.Background(), cfg, false, &maint, nil, failingFactory)
		if err == nil {
			t.Fatal("expected error in managed development when searchPool fails")
		}
		if p != nil || owned {
			t.Fatalf("expected nil pool and owned=false on failure, got p=%v owned=%v", p, owned)
		}
	})

	t.Run("local-only bypass allows fallback to maintPool", func(t *testing.T) {
		cfg := &config.Config{
			AppEnv:               "development",
			AppEnvSet:            true,
			PGEnvLocalOnlyBypass: true,
			DatabaseMaintURL:     "postgres://postgres:pw@127.0.0.1:5432/pg_test?sslmode=disable",
		}
		var maint pgxpool.Pool
		p, owned, err := initSearchPool(context.Background(), cfg, false, &maint, nil, failingFactory)
		if err != nil {
			t.Fatalf("expected fallback in local bypass mode, got: %v", err)
		}
		if p != &maint || owned {
			t.Fatalf("expected unowned maintPool fallback, got p=%v owned=%v", p, owned)
		}
	})
}

func TestBuildWithPools_ClosesEarlierOwnedPoolsOnce(t *testing.T) {
	baseCfg := func() *config.Config {
		return &config.Config{
			AppEnv:                 "development",
			AppEnvSet:              true,
			DatabaseMaintURL:       "postgres://pgapp_maint:pw@localhost/pg_dev",
			DatabaseURL:            "postgres://pgapp_app:pw@localhost/pg_dev",
			DatabasePlatformOpsURL: "postgres://pgapp_ops:pw@localhost/pg_dev",
			PGEnvExpectedHost:      "localhost",
			PGEnvExpectedDB:        "pg_dev",
			PGEnvExpectedAppUser:   "pgapp_app",
			PGEnvExpectedMaintUser: "pgapp_maint",
		}
	}

	t.Run("maint succeeds and app fails closes maint once", func(t *testing.T) {
		var closed []string
		maint := new(pgxpool.Pool)
		_, err := buildWithPools(context.Background(), baseCfg(), poolFactories{
			newMaint: func(context.Context, string, *postgres.ExpectedDBIdentity) (*pgxpool.Pool, error) {
				return maint, nil
			},
			newApp: func(context.Context, string, *postgres.ExpectedDBIdentity) (*pgxpool.Pool, error) {
				return nil, errors.New("app connect failed")
			},
			closePool: func(role string, _ *pgxpool.Pool) {
				closed = append(closed, role)
			},
		})
		if err == nil || !strings.Contains(err.Error(), "app db:") {
			t.Fatalf("expected app db error, got: %v", err)
		}
		if got := strings.Join(closed, ","); got != "maint" {
			t.Fatalf("closed = %q, want %q", got, "maint")
		}
	})

	t.Run("maint and app succeed and ValidateStartupRoles fails closes app then maint once", func(t *testing.T) {
		var closed []string
		maint := new(pgxpool.Pool)
		app := new(pgxpool.Pool)
		_, err := buildWithPools(context.Background(), baseCfg(), poolFactories{
			newMaint: func(context.Context, string, *postgres.ExpectedDBIdentity) (*pgxpool.Pool, error) {
				return maint, nil
			},
			newApp: func(context.Context, string, *postgres.ExpectedDBIdentity) (*pgxpool.Pool, error) {
				return app, nil
			},
			validateStartupRoles: func(context.Context, *pgxpool.Pool, *pgxpool.Pool, string, string, string) error {
				return errors.New("role mismatch")
			},
			closePool: func(role string, _ *pgxpool.Pool) {
				closed = append(closed, role)
			},
		})
		if err == nil || !strings.Contains(err.Error(), "startup refused:") {
			t.Fatalf("expected startup refused error, got: %v", err)
		}
		if got := strings.Join(closed, ","); got != "app,maint" {
			t.Fatalf("closed = %q, want %q", got, "app,maint")
		}
	})

	t.Run("aliased app and maint pool closed only once on startup failure", func(t *testing.T) {
		var closed []string
		shared := new(pgxpool.Pool)
		cfg := baseCfg()
		cfg.DatabaseURL = cfg.DatabaseMaintURL
		_, err := buildWithPools(context.Background(), cfg, poolFactories{
			newMaint: func(context.Context, string, *postgres.ExpectedDBIdentity) (*pgxpool.Pool, error) {
				return shared, nil
			},
			validateStartupRoles: func(context.Context, *pgxpool.Pool, *pgxpool.Pool, string, string, string) error {
				return errors.New("role mismatch")
			},
			closePool: func(role string, _ *pgxpool.Pool) {
				closed = append(closed, role)
			},
		})
		if err == nil {
			t.Fatal("expected error")
		}
		if got := strings.Join(closed, ","); got != "maint" {
			t.Fatalf("closed = %q, want single %q close", got, "maint")
		}
	})
}
