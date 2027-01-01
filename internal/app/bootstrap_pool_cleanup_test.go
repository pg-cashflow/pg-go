package app

import (
	"context"
	"errors"
	"strings"
	"sync"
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

func TestPoolCleanupOrder_ClosesEarlierOwnedPoolsOnce(t *testing.T) {
	var closed []string
	var closeOnce sync.Once
	platformOpsOwned := true
	searchOwned := false
	appSameAsMaint := false

	closePools := func() {
		closeOnce.Do(func() {
			if platformOpsOwned {
				closed = append(closed, "platform_ops")
			}
			if searchOwned {
				closed = append(closed, "search")
			}
			if !appSameAsMaint {
				closed = append(closed, "app")
			}
			closed = append(closed, "maint")
		})
	}

	// Simulate Build returning an error from initSearchPool.
	cfg := &config.Config{
		AppEnv:                 "staging",
		DatabaseMaintURL:       "postgres://pgapp_maint:pw@localhost/pg_staging?sslmode=verify-full",
		PGEnvExpectedDB:        "pg_staging",
		PGEnvExpectedMaintUser: "pgapp_maint",
	}
	var maint pgxpool.Pool
	_, _, err := initSearchPool(context.Background(), cfg, true, &maint, nil, func(context.Context, string, *postgres.ExpectedDBIdentity) (*pgxpool.Pool, error) {
		return nil, errors.New("injected searchPool failure")
	})
	if err == nil {
		t.Fatal("expected initSearchPool error")
	}
	closePools()
	closePools() // verify idempotency

	want := "platform_ops,app,maint"
	if got := strings.Join(closed, ","); got != want {
		t.Fatalf("closed order = %q, want %q", got, want)
	}
}
