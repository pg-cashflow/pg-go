package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/config"
)

func TestInitPlatformOpsPool_DeployedFailClosed(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	appPool := &pgxpool.Pool{}
	maintPool := &pgxpool.Pool{}
	dedicatedPool := &pgxpool.Pool{}

	baseCfg := func(env string) *config.Config {
		return &config.Config{
			AppEnv:                 env,
			DatabaseURL:            "postgres://pgapp_app:pass@host/db",
			DatabaseMaintURL:       "postgres://pgapp_maint:pass@host/db",
			DatabaseWorkerURL:      "postgres://pgapp_worker:pass@host/db",
			DatabasePlatformOpsURL: "postgres://pgapp_platform_ops_login:pass@host/db",
		}
	}

	for _, env := range []string{"staging", "production"} {
		t.Run(env+"/missing_url", func(t *testing.T) {
			cfg := baseCfg(env)
			cfg.DatabasePlatformOpsURL = "   "
			p, owned, err := initPlatformOpsPool(ctx, cfg, true, appPool, maintPool, logger,
				func(context.Context, string) (*pgxpool.Pool, error) {
					t.Fatal("newPool must not be called when URL is missing")
					return nil, nil
				},
				func(context.Context, *pgxpool.Pool, string) error {
					t.Fatal("validateRole must not be called when URL is missing")
					return nil
				},
			)
			if err == nil || !strings.Contains(err.Error(), "DATABASE_PLATFORM_OPS_URL is required") {
				t.Fatalf("expected missing URL error, got: %v", err)
			}
			if p != nil || owned {
				t.Fatalf("expected nil pool and owned=false, got p=%v owned=%v", p, owned)
			}
		})

		for _, tc := range []struct {
			name string
			url  string
		}{
			{"collides_app", "postgres://pgapp_app:pass@host/db"},
			{"collides_maint", "postgres://pgapp_maint:pass@host/db"},
			{"collides_worker", "postgres://pgapp_worker:pass@host/db"},
		} {
			t.Run(env+"/"+tc.name, func(t *testing.T) {
				cfg := baseCfg(env)
				cfg.DatabasePlatformOpsURL = tc.url
				p, owned, err := initPlatformOpsPool(ctx, cfg, true, appPool, maintPool, logger,
					func(context.Context, string) (*pgxpool.Pool, error) {
						t.Fatal("newPool must not be called on URL collision")
						return nil, nil
					},
					func(context.Context, *pgxpool.Pool, string) error {
						t.Fatal("validateRole must not be called on URL collision")
						return nil
					},
				)
				if err == nil || !strings.Contains(err.Error(), "must differ") {
					t.Fatalf("expected collision error, got: %v", err)
				}
				if p != nil || owned {
					t.Fatalf("expected nil pool and owned=false, got p=%v owned=%v", p, owned)
				}
			})
		}

		t.Run(env+"/pool_init_error_no_fallback", func(t *testing.T) {
			cfg := baseCfg(env)
			wantErr := errors.New("dial tcp refused")
			p, owned, err := initPlatformOpsPool(ctx, cfg, true, appPool, maintPool, logger,
				func(context.Context, string) (*pgxpool.Pool, error) {
					return nil, wantErr
				},
				func(context.Context, *pgxpool.Pool, string) error {
					t.Fatal("validateRole must not be called when pool init fails")
					return nil
				},
			)
			if err == nil || !errors.Is(err, wantErr) {
				t.Fatalf("expected wrapped %v, got: %v", wantErr, err)
			}
			if p != nil || owned {
				t.Fatalf("expected nil pool and owned=false, got p=%v owned=%v", p, owned)
			}
		})

		t.Run(env+"/role_validation_failure_returns_owned_pool_for_cleanup", func(t *testing.T) {
			cfg := baseCfg(env)
			wantErr := errors.New("wrong session_user")
			p, owned, err := initPlatformOpsPool(ctx, cfg, true, appPool, maintPool, logger,
				func(context.Context, string) (*pgxpool.Pool, error) {
					return dedicatedPool, nil
				},
				func(_ context.Context, got *pgxpool.Pool, gotEnv string) error {
					if got != dedicatedPool {
						t.Fatalf("validateRole received unexpected pool")
					}
					if gotEnv != env {
						t.Fatalf("validateRole env = %q, want %q", gotEnv, env)
					}
					return wantErr
				},
			)
			if err == nil || !errors.Is(err, wantErr) {
				t.Fatalf("expected wrapped %v, got: %v", wantErr, err)
			}
			// Caller's deferred closePools() relies on owned=true && p!=nil to close the pool.
			if p != dedicatedPool || !owned {
				t.Fatalf("expected dedicated pool with owned=true for cleanup, got p=%p owned=%v", p, owned)
			}
		})

		t.Run(env+"/success", func(t *testing.T) {
			cfg := baseCfg(env)
			p, owned, err := initPlatformOpsPool(ctx, cfg, true, appPool, maintPool, logger,
				func(context.Context, string) (*pgxpool.Pool, error) {
					return dedicatedPool, nil
				},
				func(context.Context, *pgxpool.Pool, string) error {
					return nil
				},
			)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if p != dedicatedPool || !owned {
				t.Fatalf("expected dedicated pool with owned=true, got p=%p owned=%v", p, owned)
			}
		})
	}
}

func TestInitPlatformOpsPool_DevelopmentFallback(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	appPool := &pgxpool.Pool{}
	maintPool := &pgxpool.Pool{}

	t.Run("empty_url_uses_app_pool", func(t *testing.T) {
		cfg := &config.Config{
			AppEnv:      "development",
			DatabaseURL: "postgres://pgapp_app:pass@host/db",
		}
		p, owned, err := initPlatformOpsPool(ctx, cfg, false, appPool, maintPool, logger,
			func(context.Context, string) (*pgxpool.Pool, error) {
				t.Fatal("newPool must not be called when URL is empty")
				return nil, nil
			},
			func(context.Context, *pgxpool.Pool, string) error {
				return nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if p != appPool || owned {
			t.Fatalf("expected appPool with owned=false, got p=%p owned=%v", p, owned)
		}
	})

	t.Run("pool_init_error_falls_back_to_app_pool", func(t *testing.T) {
		cfg := &config.Config{
			AppEnv:                 "development",
			DatabaseURL:            "postgres://pgapp_app:pass@host/db",
			DatabaseMaintURL:       "postgres://pgapp_maint:pass@host/db",
			DatabasePlatformOpsURL: "postgres://pgapp_platform_ops_login:pass@host/db",
		}
		p, owned, err := initPlatformOpsPool(ctx, cfg, false, appPool, maintPool, logger,
			func(context.Context, string) (*pgxpool.Pool, error) {
				return nil, errors.New("unreachable")
			},
			func(context.Context, *pgxpool.Pool, string) error {
				return nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if p != appPool || owned {
			t.Fatalf("expected appPool with owned=false, got p=%p owned=%v", p, owned)
		}
	})
}
