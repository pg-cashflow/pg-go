package config

import (
	"strings"
	"testing"
)

func TestValidateDBEnvironmentIdentity(t *testing.T) {
	baseStaging := func() *Config {
		return &Config{
			AppEnv:                       "staging",
			DatabaseURL:                  "postgres://pgapp_app:secret@ep-stage-pooler.ap-southeast-1.aws.neon.tech/pg_staging?sslmode=verify-full",
			DatabaseMaintURL:             "postgres://pgapp_maint:secret@ep-stage.ap-southeast-1.aws.neon.tech/pg_staging?sslmode=verify-full",
			DatabaseWorkerURL:            "postgres://pgapp_worker:secret@ep-stage-pooler.ap-southeast-1.aws.neon.tech/pg_staging?sslmode=verify-full",
			DatabasePlatformOpsURL:       "postgres://pgapp_platform_ops_login:secret@ep-stage.ap-southeast-1.aws.neon.tech/pg_staging?sslmode=verify-full",
			PGEnvExpectedHost:            "ep-stage-pooler.ap-southeast-1.aws.neon.tech,ep-stage.ap-southeast-1.aws.neon.tech",
			PGEnvExpectedDB:              "pg_staging",
			PGEnvExpectedAppUser:         "pgapp_app",
			PGEnvExpectedMaintUser:       "pgapp_maint",
			PGEnvExpectedWorkerUser:      "pgapp_worker",
			PGEnvExpectedPlatformOpsUser: "pgapp_platform_ops_login",
			PGEnvRequireTLS:              true,
			PGEnvRequireTLSSet:           true,
		}
	}

	t.Run("valid staging config passes with sanitized identities", func(t *testing.T) {
		infos, err := baseStaging().ValidateDBEnvironmentIdentity()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(infos) != 4 {
			t.Fatalf("expected 4 sanitized identities, got %d", len(infos))
		}
	})

	t.Run("rejects wrong host without leaking secret", func(t *testing.T) {
		cfg := baseStaging()
		cfg.DatabaseURL = "postgres://pgapp_app:super_secret_pw@ep-prod-pooler.ap-southeast-1.aws.neon.tech/pg_staging?sslmode=verify-full"
		_, err := cfg.ValidateDBEnvironmentIdentity()
		if err == nil {
			t.Fatal("expected error for wrong host")
		}
		if strings.Contains(err.Error(), "super_secret_pw") {
			t.Fatalf("error leaked password: %v", err)
		}
		if !strings.Contains(err.Error(), "PG_ENV_EXPECTED_HOST") {
			t.Fatalf("expected host allowlist error, got: %v", err)
		}
	})

	t.Run("rejects missing privileged maint URL in staging", func(t *testing.T) {
		cfg := baseStaging()
		cfg.DatabaseMaintURL = ""
		_, err := cfg.ValidateDBEnvironmentIdentity()
		if err == nil || !strings.Contains(err.Error(), "DATABASE_MAINT_URL is required") {
			t.Fatalf("expected missing maint URL error, got: %v", err)
		}
	})

	t.Run("rejects non-verify-full sslmode in production", func(t *testing.T) {
		cfg := baseStaging()
		cfg.AppEnv = "production"
		cfg.DatabaseWorkerURL = "postgres://pgapp_worker:secret@ep-stage-pooler.ap-southeast-1.aws.neon.tech/pg_staging?sslmode=require"
		_, err := cfg.ValidateDBEnvironmentIdentity()
		if err == nil || !strings.Contains(err.Error(), "verify-full") {
			t.Fatalf("expected verify-full error, got: %v", err)
		}
	})

	t.Run("rejects role mismatch", func(t *testing.T) {
		cfg := baseStaging()
		cfg.DatabaseMaintURL = "postgres://pgapp_app:secret@ep-stage.ap-southeast-1.aws.neon.tech/pg_staging?sslmode=verify-full"
		_, err := cfg.ValidateDBEnvironmentIdentity()
		if err == nil || !strings.Contains(err.Error(), "does not match expected") {
			t.Fatalf("expected role mismatch error, got: %v", err)
		}
	})

	t.Run("rejects PG_ENV_REQUIRE_TLS=false in staging", func(t *testing.T) {
		cfg := baseStaging()
		cfg.PGEnvRequireTLS = false
		cfg.PGEnvRequireTLSSet = true
		_, err := cfg.ValidateDBEnvironmentIdentity()
		if err == nil || !strings.Contains(err.Error(), "PG_ENV_REQUIRE_TLS") {
			t.Fatalf("expected TLS required error, got: %v", err)
		}
	})
}

func TestResolveScopedDBURL_NoFallbackInDeployedEnv(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://app:pw@localhost/db")
	t.Setenv("DATABASE_MAINT_URL", "")
	if got := resolveScopedDBURL("staging", "DATABASE_MAINT_URL", "DATABASE_URL"); got != "" {
		t.Fatalf("expected empty maint URL in staging (no fallback), got %q", got)
	}
	if got := resolveScopedDBURL("production", "DATABASE_WORKER_URL", "DATABASE_MAINT_URL", "DATABASE_URL"); got != "" {
		t.Fatalf("expected empty worker URL in production (no fallback), got %q", got)
	}
	if got := resolveScopedDBURL("development", "DATABASE_MAINT_URL", "DATABASE_URL"); got == "" {
		t.Fatal("expected fallback allowed in development")
	}
}
