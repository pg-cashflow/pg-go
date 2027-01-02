package config

import (
	"strings"
	"testing"
)

func TestValidateDBEnvironmentIdentity(t *testing.T) {
	baseStaging := func() *Config {
		return &Config{
			AppEnv:                       "staging",
			AppEnvSet:                    true,
			DatabaseURL:                  "postgres://pgapp_app_login:secret@ep-stage-pooler.ap-southeast-1.aws.neon.tech/pg_staging?sslmode=verify-full",
			DatabaseMaintURL:             "postgres://pgapp_maint_login:secret@ep-stage.ap-southeast-1.aws.neon.tech/pg_staging?sslmode=verify-full",
			DatabaseWorkerURL:            "postgres://pgapp_worker_login:secret@ep-stage-pooler.ap-southeast-1.aws.neon.tech/pg_staging?sslmode=verify-full",
			DatabasePlatformOpsURL:       "postgres://pgapp_platform_ops_login:secret@ep-stage.ap-southeast-1.aws.neon.tech/pg_staging?sslmode=verify-full",
			PGEnvExpectedHost:            "ep-stage-pooler.ap-southeast-1.aws.neon.tech,ep-stage.ap-southeast-1.aws.neon.tech",
			PGEnvExpectedDB:              "pg_staging",
			PGEnvExpectedAppUser:         "pgapp_app_login",
			PGEnvExpectedMaintUser:       "pgapp_maint_login",
			PGEnvExpectedWorkerUser:      "pgapp_worker_login",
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

	t.Run("rejects unset APP_ENV instead of defaulting to development", func(t *testing.T) {
		cfg := baseStaging()
		cfg.AppEnv = "development"
		cfg.AppEnvSet = false
		_, err := cfg.ValidateDBEnvironmentIdentity()
		if err == nil || !strings.Contains(err.Error(), "APP_ENV must be explicitly set") {
			t.Fatalf("expected explicit APP_ENV error, got: %v", err)
		}
	})

	t.Run("managed development requires PG_ENV_EXPECTED_* without bypass", func(t *testing.T) {
		cfg := &Config{
			AppEnv:           "development",
			AppEnvSet:        true,
			DatabaseURL:      "postgres://pgapp_app:pw@ep-dev.ap-southeast-1.aws.neon.tech/pg_dev?sslmode=verify-full",
			DatabaseMaintURL: "postgres://pgapp_maint:pw@ep-dev.ap-southeast-1.aws.neon.tech/pg_dev?sslmode=verify-full",
		}
		_, err := cfg.ValidateDBEnvironmentIdentity()
		if err == nil || !strings.Contains(err.Error(), "PG_ENV_EXPECTED_HOST") {
			t.Fatalf("expected required host error in managed development, got: %v", err)
		}
	})

	t.Run("unused DATABASE_WORKER_URL is not required while workers share maintPool", func(t *testing.T) {
		cfg := &Config{
			AppEnv:                 "staging",
			AppEnvSet:              true,
			DatabaseURL:            "postgres://pgapp_app_login:secret@ep-stage-pooler.ap-southeast-1.aws.neon.tech/pg_staging?sslmode=verify-full",
			DatabaseMaintURL:       "postgres://pgapp_maint_login:secret@ep-stage.ap-southeast-1.aws.neon.tech/pg_staging?sslmode=verify-full",
			PGEnvExpectedHost:      "ep-stage-pooler.ap-southeast-1.aws.neon.tech,ep-stage.ap-southeast-1.aws.neon.tech",
			PGEnvExpectedDB:        "pg_staging",
			PGEnvExpectedAppUser:   "pgapp_app_login",
			PGEnvExpectedMaintUser: "pgapp_maint_login",
			PGEnvRequireTLS:        true,
			PGEnvRequireTLSSet:     true,
		}
		infos, err := cfg.ValidateDBEnvironmentIdentity()
		if err != nil {
			t.Fatalf("expected staging without unused worker URL to pass, got: %v", err)
		}
		if len(infos) != 2 {
			t.Fatalf("expected 2 sanitized identities (app, maint), got %d", len(infos))
		}
	})

	t.Run("setting DATABASE_WORKER_URL requires PG_ENV_EXPECTED_WORKER_USER", func(t *testing.T) {
		cfg := baseStaging()
		cfg.PGEnvExpectedWorkerUser = ""
		_, err := cfg.ValidateDBEnvironmentIdentity()
		if err == nil || !strings.Contains(err.Error(), "PG_ENV_EXPECTED_WORKER_USER") {
			t.Fatalf("expected missing worker user error when DATABASE_WORKER_URL is set, got: %v", err)
		}
	})

	t.Run("local-only bypass allowed for unmanaged development loopback only", func(t *testing.T) {
		t.Setenv("RENDER", "")
		t.Setenv("RENDER_SERVICE_ID", "")
		t.Setenv("RENDER_INSTANCE_ID", "")
		t.Setenv("CI", "")
		t.Setenv("GITHUB_ACTIONS", "")
		cfg := &Config{
			AppEnv:               "development",
			AppEnvSet:            true,
			PGEnvLocalOnlyBypass: true,
			DatabaseURL:          "postgres://postgres:pw@127.0.0.1:5432/pg_test?sslmode=disable",
			DatabaseMaintURL:     "postgres://postgres:pw@localhost:5432/pg_test?sslmode=disable",
			DatabaseWorkerURL:    "postgres://postgres:pw@localhost:5432/pg_test?sslmode=disable",
		}
		if _, err := cfg.ValidateDBEnvironmentIdentity(); err != nil {
			t.Fatalf("expected loopback local bypass to succeed, got: %v", err)
		}
	})

	t.Run("local-only bypass rejected on non-loopback host", func(t *testing.T) {
		t.Setenv("CI", "")
		t.Setenv("RENDER", "")
		t.Setenv("GITHUB_ACTIONS", "")
		cfg := &Config{
			AppEnv:               "development",
			AppEnvSet:            true,
			PGEnvLocalOnlyBypass: true,
			DatabaseURL:          "postgres://pgapp_app:pw@ep-prod.ap-southeast-1.aws.neon.tech/pg_prod?sslmode=verify-full",
		}
		_, err := cfg.ValidateDBEnvironmentIdentity()
		if err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Fatalf("expected loopback rejection, got: %v", err)
		}
	})

	t.Run("local-only bypass rejected in managed runtime (RENDER)", func(t *testing.T) {
		t.Setenv("RENDER", "true")
		cfg := &Config{
			AppEnv:               "development",
			AppEnvSet:            true,
			PGEnvLocalOnlyBypass: true,
			DatabaseURL:          "postgres://postgres:pw@127.0.0.1:5432/pg_test?sslmode=disable",
		}
		_, err := cfg.ValidateDBEnvironmentIdentity()
		if err == nil || !strings.Contains(err.Error(), "prohibited in CI or managed runtimes") {
			t.Fatalf("expected managed runtime bypass rejection, got: %v", err)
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
		cfg.DatabaseWorkerURL = "postgres://pgapp_worker_login:secret@ep-stage-pooler.ap-southeast-1.aws.neon.tech/pg_staging?sslmode=require"
		_, err := cfg.ValidateDBEnvironmentIdentity()
		if err == nil || !strings.Contains(err.Error(), "verify-full") {
			t.Fatalf("expected verify-full error, got: %v", err)
		}
	})

	t.Run("rejects DB_ALLOW_LEGACY_DIRECT_ROLE_URLS in production", func(t *testing.T) {
		cfg := baseStaging()
		cfg.AppEnv = "production"
		cfg.DBAllowLegacyDirectRoleURLs = true
		_, err := cfg.ValidateDBEnvironmentIdentity()
		if err == nil || !strings.Contains(err.Error(), "DB_ALLOW_LEGACY_DIRECT_ROLE_URLS") {
			t.Fatalf("expected legacy flag rejection in production, got: %v", err)
		}
	})

	t.Run("rejects legacy direct privilege role in staging", func(t *testing.T) {
		cfg := baseStaging()
		cfg.DatabaseURL = "postgres://pgapp_app:secret@ep-stage-pooler.ap-southeast-1.aws.neon.tech/pg_staging?sslmode=verify-full"
		cfg.PGEnvExpectedAppUser = "pgapp_app"
		_, err := cfg.ValidateDBEnvironmentIdentity()
		if err == nil || !strings.Contains(err.Error(), "legacy direct privilege role") {
			t.Fatalf("expected legacy direct role rejection in staging, got: %v", err)
		}
	})

	t.Run("allows legacy direct privilege role in unmanaged dev only with explicit flag", func(t *testing.T) {
		t.Setenv("RENDER", "")
		t.Setenv("RENDER_SERVICE_ID", "")
		t.Setenv("RENDER_INSTANCE_ID", "")
		t.Setenv("CI", "")
		t.Setenv("GITHUB_ACTIONS", "")
		cfg := &Config{
			AppEnv:                      "development",
			AppEnvSet:                   true,
			DBAllowLegacyDirectRoleURLs: false,
			DatabaseURL:                 "postgres://pgapp_app:secret@ep-dev.ap-southeast-1.aws.neon.tech/pg_dev?sslmode=verify-full",
			DatabaseMaintURL:            "postgres://pgapp_maint:secret@ep-dev.ap-southeast-1.aws.neon.tech/pg_dev?sslmode=verify-full",
			PGEnvExpectedHost:           "ep-dev.ap-southeast-1.aws.neon.tech",
			PGEnvExpectedDB:             "pg_dev",
			PGEnvExpectedAppUser:        "pgapp_app",
			PGEnvExpectedMaintUser:      "pgapp_maint",
		}
		if _, err := cfg.ValidateDBEnvironmentIdentity(); err == nil {
			t.Fatal("expected legacy direct role in dev without flag to fail")
		}
		cfg.DBAllowLegacyDirectRoleURLs = true
		if _, err := cfg.ValidateDBEnvironmentIdentity(); err != nil {
			t.Fatalf("expected legacy direct role in unmanaged dev with explicit flag to pass, got: %v", err)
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
