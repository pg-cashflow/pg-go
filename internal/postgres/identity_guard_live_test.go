package postgres

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestIdentityGuard_LivePG(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping live PostgreSQL identity guard test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Discover the ephemeral test DB's actual identity first.
	adminPool, err := NewPool(ctx, dsn)
	if err != nil {
		t.Fatalf("connect admin pool: %v", err)
	}
	defer adminPool.Close()

	actual, err := QueryDBIdentity(ctx, adminPool)
	if err != nil {
		t.Fatalf("query actual db identity: %v", err)
	}

	t.Run("correct database and role accepted", func(t *testing.T) {
		exp := ExpectedDBIdentity{
			AppEnv:       "test",
			PoolRole:     "app",
			ExpectedDB:   actual.DatabaseName,
			ExpectedUser: actual.CurrentUser,
			RequireTLS:   false,
		}
		p, err := NewPoolWithIdentity(ctx, dsn, &exp)
		if err != nil {
			t.Fatalf("expected valid identity to succeed, got: %v", err)
		}
		p.Close()
	})

	t.Run("wrong database rejected on initial Ping", func(t *testing.T) {
		exp := ExpectedDBIdentity{
			AppEnv:       "staging",
			PoolRole:     "app",
			ExpectedDB:   actual.DatabaseName + "_wrong_db",
			ExpectedUser: actual.CurrentUser,
			RequireTLS:   false,
		}
		p, err := NewPoolWithIdentity(ctx, dsn, &exp)
		if err == nil {
			p.Close()
			t.Fatal("expected wrong database name to be rejected")
		}
		if !strings.Contains(err.Error(), "database identity mismatch") {
			t.Fatalf("expected identity mismatch error, got: %v", err)
		}
	})

	t.Run("wrong role rejected on initial Ping", func(t *testing.T) {
		exp := ExpectedDBIdentity{
			AppEnv:       "staging",
			PoolRole:     "maint",
			ExpectedDB:   actual.DatabaseName,
			ExpectedUser: "nonexistent_wrong_role",
			RequireTLS:   false,
		}
		p, err := NewPoolWithIdentity(ctx, dsn, &exp)
		if err == nil {
			p.Close()
			t.Fatal("expected wrong role to be rejected")
		}
		if !strings.Contains(err.Error(), "database identity mismatch") {
			t.Fatalf("expected identity mismatch error, got: %v", err)
		}
	})

	t.Run("TLS required fails closed when connected without TLS", func(t *testing.T) {
		if actual.SSLActive {
			t.Skip("ephemeral test DB has SSL active; non-TLS rejection covered by unit test")
		}
		exp := ExpectedDBIdentity{
			AppEnv:       "production",
			PoolRole:     "app",
			ExpectedDB:   actual.DatabaseName,
			ExpectedUser: actual.CurrentUser,
			RequireTLS:   true,
		}
		p, err := NewPoolWithIdentity(ctx, dsn, &exp)
		if err == nil {
			p.Close()
			t.Fatal("expected missing TLS to be rejected")
		}
		if !strings.Contains(err.Error(), "TLS session is required") {
			t.Fatalf("expected TLS rejection error, got: %v", err)
		}
	})

	t.Run("reconnection invokes AfterConnect again and rejects mismatch", func(t *testing.T) {
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatalf("parse config: %v", err)
		}
		cfg.MaxConns = 1
		cfg.MinConns = 0

		var hookRuns atomic.Int32
		var prevRuns atomic.Int32
		var failNext atomic.Bool

		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			prevRuns.Add(1)
			return nil
		}
		AttachIdentityGuardWithQuerier(cfg, ExpectedDBIdentity{
			AppEnv:       "staging",
			PoolRole:     "app",
			ExpectedDB:   actual.DatabaseName,
			ExpectedUser: actual.CurrentUser,
			RequireTLS:   false,
		}, func(ctx context.Context, conn *pgx.Conn) (ActualDBIdentity, error) {
			hookRuns.Add(1)
			if failNext.Load() {
				return ActualDBIdentity{
					DatabaseName: "wrong_after_reconnect",
					CurrentUser:  actual.CurrentUser,
					SSLActive:    actual.SSLActive,
				}, nil
			}
			return QueryDBIdentity(ctx, conn)
		})

		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("new pool: %v", err)
		}
		defer pool.Close()

		var pid1 int32
		if err := pool.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid1); err != nil {
			t.Fatalf("first query: %v", err)
		}
		if hookRuns.Load() < 1 || prevRuns.Load() < 1 {
			t.Fatalf("expected hooks to run on initial connect, got hookRuns=%d prevRuns=%d", hookRuns.Load(), prevRuns.Load())
		}

		// Force termination of the physical backend so the pool must reconnect.
		if _, err := adminPool.Exec(ctx, "SELECT pg_terminate_backend($1)", pid1); err != nil {
			t.Fatalf("terminate backend: %v", err)
		}

		var pid2 int32
		if err := pool.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid2); err != nil {
			t.Fatalf("second query after reconnect: %v", err)
		}
		if pid2 == pid1 {
			t.Fatalf("expected a new backend PID after termination, still got %d", pid2)
		}
		if hookRuns.Load() < 2 || prevRuns.Load() < 2 {
			t.Fatalf("expected hooks to run again on reconnect, got hookRuns=%d prevRuns=%d", hookRuns.Load(), prevRuns.Load())
		}

		// Now flip to mismatch and terminate again: reconnected connection must be rejected.
		failNext.Store(true)
		if _, err := adminPool.Exec(ctx, "SELECT pg_terminate_backend($1)", pid2); err != nil {
			t.Fatalf("terminate second backend: %v", err)
		}
		var pid3 int32
		err = pool.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid3)
		if err == nil {
			t.Fatalf("expected reconnected connection with mismatched identity to be rejected, got pid=%d", pid3)
		}
		if !strings.Contains(err.Error(), "database identity mismatch") {
			t.Fatalf("expected database identity mismatch on reconnect, got: %v", err)
		}
	})

	t.Run("search pool enforces identity guard fail-closed", func(t *testing.T) {
		exp := ExpectedDBIdentity{
			AppEnv:       "staging",
			PoolRole:     "search",
			ExpectedDB:   actual.DatabaseName + "_wrong_search_db",
			ExpectedUser: actual.CurrentUser,
			RequireTLS:   false,
		}
		p, err := NewSearchPoolWithIdentity(ctx, dsn, &exp)
		if err == nil {
			p.Close()
			t.Fatal("expected search pool identity mismatch to fail closed")
		}
		if !strings.Contains(err.Error(), "database identity mismatch") {
			t.Fatalf("expected identity mismatch error for search pool, got: %v", err)
		}
	})
}
