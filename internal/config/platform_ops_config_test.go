package config

import (
	"strings"
	"testing"
)

func TestResolvePlatformOpsURL(t *testing.T) {
	t.Run("staging does not fall back to DATABASE_URL", func(t *testing.T) {
		t.Setenv("DATABASE_URL", "postgres://pgapp_app:pass@host/neondb")
		t.Setenv("DATABASE_PLATFORM_OPS_URL", "")
		if got := resolvePlatformOpsURL("staging"); got != "" {
			t.Fatalf("expected empty URL in staging, got %q", got)
		}
	})

	t.Run("production does not fall back to DATABASE_URL", func(t *testing.T) {
		t.Setenv("DATABASE_URL", "postgres://pgapp_app:pass@host/neondb")
		t.Setenv("DATABASE_PLATFORM_OPS_URL", "")
		if got := resolvePlatformOpsURL("production"); got != "" {
			t.Fatalf("expected empty URL in production, got %q", got)
		}
	})

	t.Run("development falls back to DATABASE_URL", func(t *testing.T) {
		t.Setenv("DATABASE_URL", "postgres://pgapp_app:pass@host/neondb")
		t.Setenv("DATABASE_PLATFORM_OPS_URL", "")
		if got := resolvePlatformOpsURL("development"); got != "postgres://pgapp_app:pass@host/neondb" {
			t.Fatalf("expected fallback in development, got %q", got)
		}
	})

	t.Run("explicit DATABASE_PLATFORM_OPS_URL returned in production", func(t *testing.T) {
		t.Setenv("DATABASE_URL", "postgres://pgapp_app:pass@host/neondb")
		t.Setenv("DATABASE_PLATFORM_OPS_URL", "postgres://pgapp_platform_ops_login:pass@host/neondb")
		if got := resolvePlatformOpsURL("production"); got != "postgres://pgapp_platform_ops_login:pass@host/neondb" {
			t.Fatalf("got %q", got)
		}
	})
}

func TestValidatePlatformOpsURLConstraints(t *testing.T) {
	for _, env := range []string{"staging", "production"} {
		t.Run(env+" missing DATABASE_PLATFORM_OPS_URL fails", func(t *testing.T) {
			cfg := validProdConfigForTest()
			cfg.AppEnv = env
			cfg.DatabasePlatformOpsURL = ""
			err := cfg.ValidateForRealDeployment()
			if err == nil || !strings.Contains(err.Error(), "DATABASE_PLATFORM_OPS_URL is required in "+env) {
				t.Fatalf("expected missing DATABASE_PLATFORM_OPS_URL error for %s, got %v", env, err)
			}
		})

		t.Run(env+" collision with DATABASE_URL fails", func(t *testing.T) {
			cfg := validProdConfigForTest()
			cfg.AppEnv = env
			cfg.DatabasePlatformOpsURL = cfg.DatabaseURL
			err := cfg.ValidateForRealDeployment()
			if err == nil || !strings.Contains(err.Error(), "DATABASE_PLATFORM_OPS_URL must differ from DATABASE_URL in "+env) {
				t.Fatalf("expected DATABASE_URL collision error for %s, got %v", env, err)
			}
		})

		t.Run(env+" collision with DATABASE_MAINT_URL fails", func(t *testing.T) {
			cfg := validProdConfigForTest()
			cfg.AppEnv = env
			cfg.DatabasePlatformOpsURL = cfg.DatabaseMaintURL
			err := cfg.ValidateForRealDeployment()
			if err == nil || !strings.Contains(err.Error(), "DATABASE_PLATFORM_OPS_URL must differ from DATABASE_MAINT_URL in "+env) {
				t.Fatalf("expected DATABASE_MAINT_URL collision error for %s, got %v", env, err)
			}
		})

		t.Run(env+" collision with DATABASE_WORKER_URL fails", func(t *testing.T) {
			cfg := validProdConfigForTest()
			cfg.AppEnv = env
			cfg.DatabasePlatformOpsURL = cfg.DatabaseWorkerURL
			err := cfg.ValidateForRealDeployment()
			if err == nil || !strings.Contains(err.Error(), "DATABASE_PLATFORM_OPS_URL must differ from DATABASE_WORKER_URL in "+env) {
				t.Fatalf("expected DATABASE_WORKER_URL collision error for %s, got %v", env, err)
			}
		})
	}
}

func validProdConfigForTest() *Config {
	return &Config{
		AppEnv:                 "production",
		DatabaseURL:            "postgres://pgapp_app:apppass@host/neondb?sslmode=require",
		DatabaseMaintURL:       "postgres://pgapp_maint:maintpass@host/neondb?sslmode=require",
		DatabaseWorkerURL:      "postgres://pgapp_worker:workerpass@host/neondb?sslmode=require",
		DatabasePlatformOpsURL: "postgres://pgapp_platform_ops_login:platpass@host/neondb?sslmode=require",
		JWTSecret:              strings.Repeat("a", 32),
		OTPHMACSecret:          strings.Repeat("b", 32),
		MagicLinkHMACSecret:    strings.Repeat("c", 32),
		TOTPEncryptionKey:      strings.Repeat("d", 32),
		RefreshGraceKey:        strings.Repeat("e", 32),
		AuthAuditHMACSecret:    strings.Repeat("f", 32),
		AuthAuditSpoolPath:     "/var/data/auth-audit/spool.jsonl",
		AuthAPIReplicaCount:    1,
		AuthCacheMode:          "local",
		FirebaseProjectID:      "pg-cashflow-staging",
		FirebaseAllowedAppIDs:  []string{"1:123:web:abc"},
		FirebaseAllowedAppIDsRaw: "1:123:web:abc",
		FrontendURL:            "https://app.example.com",
		CORSAllowedOrigins:     []string{"https://app.example.com"},
		TrustedProxies:         []string{"10.0.0.0/8"},
		MetricsSecret:          strings.Repeat("m", 32),
		AdminEmail:             "ops@example.com",
		FinanceEnabled:         true,
	}
}
