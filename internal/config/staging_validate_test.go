package config

import (
	"strings"
	"testing"
)

func validStagingConfig() *Config {
	return &Config{
		AppEnv:                 "staging",
		DatabaseURL:            "postgres://pgapp_app:pass@localhost:5432/pg_test?sslmode=disable",
		DatabaseMaintURL:       "postgres://pgapp_maint:pass@localhost:5432/pg_test?sslmode=disable",
		DatabaseWorkerURL:      "postgres://pgapp_worker:pass@localhost:5432/pg_test?sslmode=disable",
		DatabasePlatformOpsURL: "postgres://pgapp_platform_ops_login:pass@localhost:5432/pg_test?sslmode=disable",
		JWTSecret:             strings.Repeat("a", 32),
		OTPHMACSecret:         strings.Repeat("b", 32),
		MagicLinkHMACSecret:   strings.Repeat("c", 32),
		RefreshGraceKey:       strings.Repeat("d", 32),
		TOTPEncryptionKey:     strings.Repeat("e", 32),
		FrontendURL:           "https://staging.example.com",
		CORSAllowedOrigins:    []string{"https://staging.example.com"},
		FirebaseProjectID:     "pg-cashflow-staging",
		FirebaseAllowedAppIDs: []string{"1:346938352769:web:8c827d9c4c38b523845980"},
		TrustedProxies:        []string{"127.0.0.1/32"},
		AuthAPIReplicaCount:   2,
		AuthCacheMode:         "disabled",
		AuthAuditSpoolPath:    "/var/lib/pg-go/auth-audit-spool.jsonl",
	}
}

func TestValidate_StagingHardening(t *testing.T) {
	t.Run("valid staging multi-replica config passes", func(t *testing.T) {
		if err := validStagingConfig().ValidateForRealDeployment(); err != nil {
			t.Fatalf("expected valid staging config to pass, got: %v", err)
		}
	})

	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{
			name:   "missing PUBLIC_APP_URL",
			mutate: func(c *Config) { c.FrontendURL = "" },
			want:   "PUBLIC_APP_URL (or FRONTEND_URL) is required in staging",
		},
		{
			name: "http PUBLIC_APP_URL rejected",
			mutate: func(c *Config) {
				c.FrontendURL = "http://staging.example.com"
				c.CORSAllowedOrigins = []string{"http://staging.example.com"}
			},
			want: "must be a valid absolute HTTPS URL in staging",
		},
		{
			name:   "wildcard CORS rejected",
			mutate: func(c *Config) { c.CORSAllowedOrigins = []string{"*"} },
			want:   "must not contain wildcard '*'",
		},
		{
			name:   "split-origin CORS rejected",
			mutate: func(c *Config) { c.CORSAllowedOrigins = []string{"https://other.example.com"} },
			want:   "CORS_ALLOWED_ORIGINS is restricted in staging",
		},
		{
			name:   "empty CORS_ALLOWED_ORIGINS rejected",
			mutate: func(c *Config) { c.CORSAllowedOrigins = nil },
			want:   "CORS_ALLOWED_ORIGINS must contain exactly one approved origin in staging (got 0)",
		},
		{
			name:   "blank CORS_ALLOWED_ORIGINS rejected",
			mutate: func(c *Config) { c.CORSAllowedOrigins = []string{"   "} },
			want:   "CORS_ALLOWED_ORIGINS must contain exactly one approved origin in staging (got 0)",
		},
		{
			name: "duplicate CORS_ALLOWED_ORIGINS rejected",
			mutate: func(c *Config) {
				c.CORSAllowedOrigins = []string{"https://staging.example.com", "https://staging.example.com"}
			},
			want: "CORS_ALLOWED_ORIGINS must contain exactly one approved origin in staging (got 2)",
		},
		{
			name:   "missing AUTH_API_REPLICA_COUNT rejected",
			mutate: func(c *Config) { c.AuthAPIReplicaCount = 0 },
			want:   "AUTH_API_REPLICA_COUNT is required in staging",
		},
		{
			name:   "missing AUTH_CACHE_MODE rejected",
			mutate: func(c *Config) { c.AuthCacheMode = "" },
			want:   "AUTH_CACHE_MODE is required in staging",
		},
		{
			name:   "multi-replica with local cache rejected",
			mutate: func(c *Config) { c.AuthAPIReplicaCount = 2; c.AuthCacheMode = "local" },
			want:   "AUTH_CACHE_MODE=local is disallowed when AUTH_API_REPLICA_COUNT=2",
		},
		{
			name:   "missing TRUSTED_PROXIES rejected",
			mutate: func(c *Config) { c.TrustedProxies = nil },
			want:   "TRUSTED_PROXIES must be explicitly configured in staging",
		},
		{
			name:   "missing FIREBASE_PROJECT_ID rejected",
			mutate: func(c *Config) { c.FirebaseProjectID = "" },
			want:   "FIREBASE_PROJECT_ID is required in staging",
		},
		{
			name:   "missing FIREBASE_ALLOWED_APP_IDS rejected",
			mutate: func(c *Config) { c.FirebaseAllowedAppIDs = nil; c.FirebaseAllowedAppIDsRaw = "" },
			want:   "FIREBASE_ALLOWED_APP_IDS is required in staging",
		},
		{
			name:   "empty FIREBASE_ALLOWED_APP_IDS entry rejected",
			mutate: func(c *Config) { c.FirebaseAllowedAppIDsRaw = "1:1:web:a,,1:1:web:b" },
			want:   "must not contain empty entries",
		},
		{
			name:   "duplicate FIREBASE_ALLOWED_APP_IDS rejected",
			mutate: func(c *Config) { c.FirebaseAllowedAppIDs = []string{"1:1:web:a", "1:1:web:a"} },
			want:   "must not contain duplicate App ID",
		},
		{
			name:   "missing AUTH_AUDIT_SPOOL_PATH rejected",
			mutate: func(c *Config) { c.AuthAuditSpoolPath = "" },
			want:   "AUTH_AUDIT_SPOOL_PATH is required in staging",
		},
		{
			name:   "relative AUTH_AUDIT_SPOOL_PATH rejected",
			mutate: func(c *Config) { c.AuthAuditSpoolPath = "var/lib/pg-go/spool.jsonl" },
			want:   "AUTH_AUDIT_SPOOL_PATH must be an absolute path in staging",
		},
		{
			name:   "ephemeral /tmp AUTH_AUDIT_SPOOL_PATH rejected",
			mutate: func(c *Config) { c.AuthAuditSpoolPath = "/tmp/auth-audit-spool.jsonl" },
			want:   "AUTH_AUDIT_SPOOL_PATH must use persistent storage in staging",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validStagingConfig()
			tc.mutate(cfg)
			err := cfg.ValidateForRealDeployment()
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got: %v", tc.want, err)
			}
		})
	}
}

// AUTH-A3: staging must NOT silently default AUTH_API_REPLICA_COUNT to 1 or AUTH_CACHE_MODE to "local".
func TestAuthReplicaAndCacheLoaders_StagingSentinels(t *testing.T) {
	t.Run("staging unset returns sentinel values", func(t *testing.T) {
		t.Setenv("APP_ENV", "staging")
		t.Setenv("AUTH_API_REPLICA_COUNT", "")
		t.Setenv("AUTH_CACHE_MODE", "")

		if got := loadAuthAPIReplicaCount(); got != 0 {
			t.Fatalf("expected replica count sentinel 0 in staging, got %d", got)
		}
		if got := loadAuthCacheMode(); got != "" {
			t.Fatalf("expected cache mode sentinel \"\" in staging, got %q", got)
		}
	})

	t.Run("production unset returns sentinel values", func(t *testing.T) {
		t.Setenv("APP_ENV", "production")
		t.Setenv("AUTH_API_REPLICA_COUNT", "")
		t.Setenv("AUTH_CACHE_MODE", "")

		if got := loadAuthAPIReplicaCount(); got != 0 {
			t.Fatalf("expected replica count sentinel 0 in production, got %d", got)
		}
		if got := loadAuthCacheMode(); got != "" {
			t.Fatalf("expected cache mode sentinel \"\" in production, got %q", got)
		}
	})

	t.Run("development unset retains local defaults", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")
		t.Setenv("AUTH_API_REPLICA_COUNT", "")
		t.Setenv("AUTH_CACHE_MODE", "")

		if got := loadAuthAPIReplicaCount(); got != 1 {
			t.Fatalf("expected replica count default 1 in development, got %d", got)
		}
		if got := loadAuthCacheMode(); got != "local" {
			t.Fatalf("expected cache mode default \"local\" in development, got %q", got)
		}
	})
}
