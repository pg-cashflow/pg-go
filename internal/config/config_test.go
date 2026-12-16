package config

import (
	"os"
	"strings"
	"testing"
)

func TestLoadRequiresSecrets(t *testing.T) {
	keys := []string{"DATABASE_URL", "JWT_SECRET", "OTP_HMAC_SECRET", "MAGIC_LINK_HMAC_SECRET", "KYC_IDENTITY_SECRET", "FEATURE_KYC_DIGILOCKER"}
	prev := map[string]string{}
	for _, k := range keys {
		prev[k] = os.Getenv(k)
		_ = os.Unsetenv(k)
	}
	defer func() {
		for k, v := range prev {
			if v == "" {
				_ = os.Unsetenv(k)
			} else {
				_ = os.Setenv(k, v)
			}
		}
	}()

	_ = os.Setenv("DATABASE_URL", "postgres://localhost/db")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when JWT_SECRET empty")
	}
	_ = os.Setenv("JWT_SECRET", "jwt")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when OTP_HMAC_SECRET empty")
	}
	_ = os.Setenv("OTP_HMAC_SECRET", "otp")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when MAGIC_LINK_HMAC_SECRET empty")
	}
	_ = os.Setenv("MAGIC_LINK_HMAC_SECRET", "magic")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JWTSecret != "jwt" {
		t.Fatalf("got %#v", cfg)
	}
	// Crucial: KYCIdentitySecret must NOT fall back to JWTSecret; it must stay empty so KYC degrades gracefully
	if cfg.KYCIdentitySecret != "" {
		t.Fatalf("expected empty KYCIdentitySecret when unset, got %q", cfg.KYCIdentitySecret)
	}
	if !cfg.FeatureKYCDigiLocker {
		t.Fatal("expected DigiLocker to be enabled by default")
	}

	// When set, it should be loaded faithfully
	_ = os.Setenv("KYC_IDENTITY_SECRET", "kyc-custom-secret")
	cfg2, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.KYCIdentitySecret != "kyc-custom-secret" {
		t.Fatalf("expected kyc-custom-secret, got %q", cfg2.KYCIdentitySecret)
	}
}

func TestLoadDefaultsWebhookSecretToClientSecret(t *testing.T) {
	keys := []string{"DATABASE_URL", "JWT_SECRET", "OTP_HMAC_SECRET", "MAGIC_LINK_HMAC_SECRET", "KYC_IDENTITY_SECRET", "CASHFREE_SECRET_KEY", "CASHFREE_WEBHOOK_SECRET", "CASHFREE_APP_ID", "APP_ENV"}
	prev := map[string]string{}
	for _, k := range keys {
		prev[k] = os.Getenv(k)
		_ = os.Unsetenv(k)
	}
	defer func() {
		for k, v := range prev {
			if v == "" {
				_ = os.Unsetenv(k)
			} else {
				_ = os.Setenv(k, v)
			}
		}
	}()
	_ = os.Setenv("DATABASE_URL", "postgres://localhost/db")
	_ = os.Setenv("JWT_SECRET", "jwt")
	_ = os.Setenv("OTP_HMAC_SECRET", "otp")
	_ = os.Setenv("MAGIC_LINK_HMAC_SECRET", "magic")
	_ = os.Setenv("KYC_IDENTITY_SECRET", "kyc")
	_ = os.Setenv("CASHFREE_SECRET_KEY", "sk_test")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CashfreeWebhookSecret != "sk_test" {
		t.Fatalf("webhook secret=%q", cfg.CashfreeWebhookSecret)
	}
}

func TestLoad_ProductionRequiresPayoutEncryptionSecret(t *testing.T) {
	keys := []string{"DATABASE_URL", "JWT_SECRET", "OTP_HMAC_SECRET", "MAGIC_LINK_HMAC_SECRET", "APP_ENV", "FIREBASE_PROJECT_ID", "PAYOUT_ENCRYPTION_SECRET", "PAYOUT_ENCRYPTION_KEY", "PAYOUT_CHECKSUM_SECRET", "PAYOUT_APPROVAL_SECRET", "SMTP_HOST", "TRUSTED_PROXIES"}
	prev := map[string]string{}
	for _, k := range keys {
		prev[k] = os.Getenv(k)
		_ = os.Unsetenv(k)
	}
	defer func() {
		for k, v := range prev {
			if v == "" {
				_ = os.Unsetenv(k)
			} else {
				_ = os.Setenv(k, v)
			}
		}
	}()

	_ = os.Setenv("DATABASE_URL", "postgres://localhost/db")
	_ = os.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
	_ = os.Setenv("OTP_HMAC_SECRET", "otp-secret-min-32-chars-long-abc")
	_ = os.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-secret-min-32-chars-long-abc")
	_ = os.Setenv("AUTH_AUDIT_HMAC_SECRET", "audit-hmac-secret-min-32-chars-abc")
	_ = os.Setenv("REFRESH_GRACE_KEY", "refresh-grace-key-min-32-chars-abc")
	_ = os.Setenv("APP_ENV", "production")
	_ = os.Setenv("FIREBASE_PROJECT_ID", "firebase-project-id")
	_ = os.Setenv("PAYOUT_CHECKSUM_SECRET", "checksum-secret-min-32-chars-long-abc")
	_ = os.Setenv("PAYOUT_APPROVAL_SECRET", "approval-secret-min-32-chars-long-abc")
	_ = os.Setenv("SMTP_HOST", "smtp.example.com")
	_ = os.Setenv("TRUSTED_PROXIES", "127.0.0.1")

	// In production, when PAYOUT_ENCRYPTION_SECRET is missing, Load must fail closed
	if _, err := Load(); err == nil {
		t.Fatal("expected error when PAYOUT_ENCRYPTION_SECRET is missing in production")
	}

	// When set, Load must succeed
	_ = os.Setenv("PAYOUT_ENCRYPTION_SECRET", "payout-secret-min-32-chars-long-abc")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load failed with PAYOUT_ENCRYPTION_SECRET set: %v", err)
	}
	if cfg.PayoutEncryptionSecret != "payout-secret-min-32-chars-long-abc" {
		t.Fatalf("unexpected PayoutEncryptionSecret: %s", cfg.PayoutEncryptionSecret)
	}
}

func TestLoad_ProductionRequiresSMTPHost(t *testing.T) {
	keys := []string{
		"DATABASE_URL", "JWT_SECRET", "OTP_HMAC_SECRET", "MAGIC_LINK_HMAC_SECRET",
		"APP_ENV", "FIREBASE_PROJECT_ID", "PAYOUT_ENCRYPTION_SECRET", "PAYOUT_CHECKSUM_SECRET",
		"PAYOUT_APPROVAL_SECRET", "SMTP_HOST", "TRUSTED_PROXIES",
	}
	prev := map[string]string{}
	for _, k := range keys {
		prev[k] = os.Getenv(k)
		_ = os.Unsetenv(k)
	}
	defer func() {
		for k, v := range prev {
			if v == "" {
				_ = os.Unsetenv(k)
			} else {
				_ = os.Setenv(k, v)
			}
		}
	}()

	_ = os.Setenv("DATABASE_URL", "postgres://localhost/db")
	_ = os.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
	_ = os.Setenv("OTP_HMAC_SECRET", "otp-secret-min-32-chars-long-abc")
	_ = os.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-secret-min-32-chars-long-abc")
	_ = os.Setenv("AUTH_AUDIT_HMAC_SECRET", "audit-hmac-secret-min-32-chars-abc")
	_ = os.Setenv("REFRESH_GRACE_KEY", "refresh-grace-key-min-32-chars-abc")
	_ = os.Setenv("APP_ENV", "production")
	_ = os.Setenv("FIREBASE_PROJECT_ID", "firebase-project-id")
	_ = os.Setenv("PAYOUT_CHECKSUM_SECRET", "checksum-secret-min-32-chars-long-abc")
	_ = os.Setenv("PAYOUT_APPROVAL_SECRET", "approval-secret-min-32-chars-long-abc")
	_ = os.Setenv("PAYOUT_ENCRYPTION_SECRET", "payout-secret-min-32-chars-long-abc")
	_ = os.Setenv("TRUSTED_PROXIES", "127.0.0.1")

	// Missing SMTP_HOST in production must fail closed
	if _, err := Load(); err == nil {
		t.Fatal("expected error when SMTP_HOST is missing in production")
	}

	// Set SMTP_HOST, Load must succeed
	_ = os.Setenv("SMTP_HOST", "smtp.example.com")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load failed with SMTP_HOST set in production: %v", err)
	}
	if cfg.SMTPHost != "smtp.example.com" {
		t.Fatalf("unexpected SMTPHost: %s", cfg.SMTPHost)
	}
}

func TestLoad_CashfreePGBaseURL(t *testing.T) {
	keys := []string{
		"DATABASE_URL", "JWT_SECRET", "OTP_HMAC_SECRET", "MAGIC_LINK_HMAC_SECRET",
		"APP_ENV", "FIREBASE_PROJECT_ID", "PAYOUT_ENCRYPTION_SECRET", "CASHFREE_PG_BASE_URL",
	}
	prev := map[string]string{}
	for _, k := range keys {
		prev[k] = os.Getenv(k)
		_ = os.Unsetenv(k)
	}
	defer func() {
		for k, v := range prev {
			if v == "" {
				_ = os.Unsetenv(k)
			} else {
				_ = os.Setenv(k, v)
			}
		}
	}()

	_ = os.Setenv("DATABASE_URL", "postgres://localhost/db")
	_ = os.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
	_ = os.Setenv("OTP_HMAC_SECRET", "otp-secret-min-32-chars-long-abc")
	_ = os.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-secret-min-32-chars-long-abc")
	_ = os.Setenv("AUTH_AUDIT_HMAC_SECRET", "audit-hmac-secret-min-32-chars-abc")
	_ = os.Setenv("REFRESH_GRACE_KEY", "refresh-grace-key-min-32-chars-abc")
	_ = os.Setenv("APP_ENV", "development")

	// Case 1: Unset default returns empty string and succeeds
	_ = os.Unsetenv("CASHFREE_PG_BASE_URL")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load failed with unset base URL: %v", err)
	}
	if cfg.CashfreePGBaseURL != "" {
		t.Fatalf("expected empty CashfreePGBaseURL, got %q", cfg.CashfreePGBaseURL)
	}

	// Case 2: Production refusal
	_ = os.Setenv("APP_ENV", "production")
	_ = os.Setenv("FIREBASE_PROJECT_ID", "firebase-project-id")
	_ = os.Setenv("PAYOUT_ENCRYPTION_SECRET", "payout-secret-min-32-chars-long-abc")
	_ = os.Setenv("CASHFREE_PG_BASE_URL", "http://localhost:8081")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when CASHFREE_PG_BASE_URL is set in production")
	}

	// Reset to development
	_ = os.Setenv("APP_ENV", "development")

	// Case 3: Bad scheme (https instead of http)
	_ = os.Setenv("CASHFREE_PG_BASE_URL", "https://localhost:8081")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when CASHFREE_PG_BASE_URL scheme is not http")
	}

	// Case 4: Remote host refusal
	_ = os.Setenv("CASHFREE_PG_BASE_URL", "http://api.cashfree.com/pg")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when CASHFREE_PG_BASE_URL targets remote host")
	}

	// Case 5: Private network non-loopback IP refusal
	_ = os.Setenv("CASHFREE_PG_BASE_URL", "http://192.168.1.100:8081")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when CASHFREE_PG_BASE_URL targets private non-loopback IP")
	}

	// Case 6: Valid loopback host: localhost
	_ = os.Setenv("CASHFREE_PG_BASE_URL", "http://localhost:8081")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load failed for http://localhost:8081: %v", err)
	}
	if cfg.CashfreePGBaseURL != "http://localhost:8081" {
		t.Fatalf("expected http://localhost:8081, got %q", cfg.CashfreePGBaseURL)
	}

	// Case 7: Valid loopback host: 127.0.0.1
	_ = os.Setenv("CASHFREE_PG_BASE_URL", "http://127.0.0.1:8081")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load failed for http://127.0.0.1:8081: %v", err)
	}
	if cfg.CashfreePGBaseURL != "http://127.0.0.1:8081" {
		t.Fatalf("expected http://127.0.0.1:8081, got %q", cfg.CashfreePGBaseURL)
	}
}

func TestLoad_CashfreePGBaseURL_ProductionGuard(t *testing.T) {
	keys := []string{
		"DATABASE_URL", "JWT_SECRET", "OTP_HMAC_SECRET", "MAGIC_LINK_HMAC_SECRET",
		"APP_ENV", "CASHFREE_ENV", "FIREBASE_PROJECT_ID", "PAYOUT_ENCRYPTION_SECRET",
		"PAYOUT_APPROVAL_SECRET", "CASHFREE_PG_BASE_URL", "SMTP_HOST", "TRUSTED_PROXIES",
	}
	prev := map[string]string{}
	for _, k := range keys {
		prev[k] = os.Getenv(k)
		_ = os.Unsetenv(k)
	}
	defer func() {
		for k, v := range prev {
			if v == "" {
				_ = os.Unsetenv(k)
			} else {
				_ = os.Setenv(k, v)
			}
		}
	}()

	baseSetup := func() {
		_ = os.Setenv("DATABASE_URL", "postgres://localhost/db")
		_ = os.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
		_ = os.Setenv("OTP_HMAC_SECRET", "otp-secret-min-32-chars-long-abc")
		_ = os.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-secret-min-32-chars-long-abc")
		_ = os.Setenv("AUTH_AUDIT_HMAC_SECRET", "audit-hmac-secret-min-32-chars-abc")
	_ = os.Setenv("REFRESH_GRACE_KEY", "refresh-grace-key-min-32-chars-abc")
		_ = os.Setenv("FIREBASE_PROJECT_ID", "firebase-project-id")
		_ = os.Setenv("PAYOUT_ENCRYPTION_SECRET", "payout-secret-min-32-chars-long-abc")
		_ = os.Setenv("PAYOUT_CHECKSUM_SECRET", "checksum-secret-min-32-chars-long-abc")
		_ = os.Setenv("PAYOUT_APPROVAL_SECRET", "approval-secret-min-32-chars-long-abc")
		_ = os.Setenv("SMTP_HOST", "smtp.example.com")
		_ = os.Setenv("TRUSTED_PROXIES", "127.0.0.1")
		_ = os.Setenv("CASHFREE_PG_BASE_URL", "http://127.0.0.1:8081")
	}

	tests := []struct {
		name        string
		appEnv      string
		cashfreeEnv string
		expectErr   bool
	}{
		{
			name:        "app_env_production_cf_sandbox",
			appEnv:      "production",
			cashfreeEnv: "sandbox",
			expectErr:   true,
		},
		{
			name:        "app_env_production_cf_unset",
			appEnv:      "production",
			cashfreeEnv: "",
			expectErr:   true,
		},
		{
			name:        "app_env_development_cf_production",
			appEnv:      "development",
			cashfreeEnv: "production",
			expectErr:   true,
		},
		{
			name:        "app_env_unset_cf_production_case_insensitive",
			appEnv:      "",
			cashfreeEnv: "PRODUCTION",
			expectErr:   true,
		},
		{
			name:        "app_env_development_cf_sandbox_allowed",
			appEnv:      "development",
			cashfreeEnv: "sandbox",
			expectErr:   false,
		},
		{
			name:        "app_env_test_cf_unset_allowed",
			appEnv:      "test",
			cashfreeEnv: "",
			expectErr:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			baseSetup()
			if tc.appEnv != "" {
				_ = os.Setenv("APP_ENV", tc.appEnv)
			} else {
				_ = os.Unsetenv("APP_ENV")
			}
			if tc.cashfreeEnv != "" {
				_ = os.Setenv("CASHFREE_ENV", tc.cashfreeEnv)
			} else {
				_ = os.Unsetenv("CASHFREE_ENV")
			}

			cfg, err := Load()
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error when overriding base URL in production (appEnv=%q, cashfreeEnv=%q)", tc.appEnv, tc.cashfreeEnv)
				}
				if !strings.Contains(err.Error(), "CASHFREE_PG_BASE_URL override is prohibited in production") {
					t.Fatalf("expected production prohibited error, got: %v", err)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error for non-production override: %v", err)
				}
				if cfg.CashfreePGBaseURL != "http://127.0.0.1:8081" {
					t.Fatalf("expected CashfreePGBaseURL to be set, got %q", cfg.CashfreePGBaseURL)
				}
			}
		})
	}
}

func TestLoadRejectsNonPositiveWebhookTimestampTolerance(t *testing.T) {
	keys := []string{
		"DATABASE_URL", "JWT_SECRET", "OTP_HMAC_SECRET", "MAGIC_LINK_HMAC_SECRET",
		"FIREBASE_PROJECT_ID", "PAYOUT_ENCRYPTION_SECRET", "WEBHOOK_TIMESTAMP_TOLERANCE_SEC",
	}
	prev := map[string]string{}
	for _, k := range keys {
		prev[k] = os.Getenv(k)
	}
	defer func() {
		for k, v := range prev {
			if v == "" {
				_ = os.Unsetenv(k)
			} else {
				_ = os.Setenv(k, v)
			}
		}
	}()

	_ = os.Setenv("DATABASE_URL", "postgres://localhost/db")
	_ = os.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
	_ = os.Setenv("OTP_HMAC_SECRET", "otp-secret-min-32-chars-long-abc")
	_ = os.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-secret-min-32-chars-long-abc")
	_ = os.Setenv("AUTH_AUDIT_HMAC_SECRET", "audit-hmac-secret-min-32-chars-abc")
	_ = os.Setenv("REFRESH_GRACE_KEY", "refresh-grace-key-min-32-chars-abc")
	_ = os.Setenv("FIREBASE_PROJECT_ID", "firebase-project-id")
	_ = os.Setenv("PAYOUT_ENCRYPTION_SECRET", "payout-secret-min-32-chars-long-abc")

	for _, invalid := range []string{"0", "-1", "-300"} {
		_ = os.Setenv("WEBHOOK_TIMESTAMP_TOLERANCE_SEC", invalid)
		if _, err := Load(); err == nil {
			t.Fatalf("expected error when WEBHOOK_TIMESTAMP_TOLERANCE_SEC=%s, got nil", invalid)
		}
	}

	_ = os.Setenv("WEBHOOK_TIMESTAMP_TOLERANCE_SEC", "300")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error for tolerance 300: %v", err)
	}
	if cfg.WebhookTimestampToleranceSec != 300 {
		t.Fatalf("expected tolerance 300, got %d", cfg.WebhookTimestampToleranceSec)
	}
}

func TestLoad_WebhookSecretResolution(t *testing.T) {
	cases := []struct {
		name          string
		pgAppID       string
		pgSecretKey   string
		webhookSecret string
		wantErrSub    string
		wantSecret    string
		wantSource    string
	}{
		{
			name:          "override set -> used",
			pgAppID:       "app_1",
			pgSecretKey:   "sec_key_1",
			webhookSecret: "custom_override_secret",
			wantSecret:    "custom_override_secret",
			wantSource:    "override",
		},
		{
			name:          "override empty, PG secret set -> PG secret used",
			pgAppID:       "app_1",
			pgSecretKey:   "sec_key_1",
			webhookSecret: "",
			wantSecret:    "sec_key_1",
			wantSource:    "pg_secret_key",
		},
		{
			name:          "PG app id set, PG secret empty -> error naming CASHFREE_PG_SECRET_KEY",
			pgAppID:       "app_1",
			pgSecretKey:   "",
			webhookSecret: "",
			wantErrSub:    "CASHFREE_PG_SECRET_KEY is required",
		},
		{
			name:          "No PG keys -> no error, no warning",
			pgAppID:       "",
			pgSecretKey:   "",
			webhookSecret: "",
			wantSecret:    "",
			wantSource:    "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keys := []string{
				"DATABASE_URL", "JWT_SECRET", "OTP_HMAC_SECRET", "MAGIC_LINK_HMAC_SECRET",
				"CASHFREE_PG_APP_ID", "CASHFREE_APP_ID",
				"CASHFREE_PG_SECRET_KEY", "CASHFREE_SECRET_KEY",
				"CASHFREE_PG_WEBHOOK_SECRET", "CASHFREE_WEBHOOK_SECRET",
			}
			prev := map[string]string{}
			for _, k := range keys {
				prev[k] = os.Getenv(k)
				_ = os.Unsetenv(k)
			}
			defer func() {
				for k, v := range prev {
					if v != "" {
						_ = os.Setenv(k, v)
					} else {
						_ = os.Unsetenv(k)
					}
				}
			}()

			_ = os.Setenv("DATABASE_URL", "postgres://localhost/db")
			_ = os.Setenv("JWT_SECRET", "jwt-secret-over-32-characters-minimum")
			_ = os.Setenv("OTP_HMAC_SECRET", "otp-secret-over-32-characters-minimum")
			_ = os.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-link-over-32-characters-minimum")

			if tc.pgAppID != "" {
				_ = os.Setenv("CASHFREE_PG_APP_ID", tc.pgAppID)
			}
			if tc.pgSecretKey != "" {
				_ = os.Setenv("CASHFREE_PG_SECRET_KEY", tc.pgSecretKey)
			}
			if tc.webhookSecret != "" {
				_ = os.Setenv("CASHFREE_PG_WEBHOOK_SECRET", tc.webhookSecret)
			}

			cfg, err := Load()
			if tc.wantErrSub != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.wantErrSub)
				}
				if !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("expected error containing %q, got: %v", tc.wantErrSub, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.CashfreeWebhookSecret != tc.wantSecret {
				t.Fatalf("expected CashfreeWebhookSecret %q, got %q", tc.wantSecret, cfg.CashfreeWebhookSecret)
			}
			if cfg.WebhookSecretSource != tc.wantSource {
				t.Fatalf("expected WebhookSecretSource %q, got %q", tc.wantSource, cfg.WebhookSecretSource)
			}
		})
	}
}

func TestLoad_PublicAppURL(t *testing.T) {
	keys := []string{
		"DATABASE_URL", "JWT_SECRET", "OTP_HMAC_SECRET", "MAGIC_LINK_HMAC_SECRET",
		"PUBLIC_APP_URL", "FRONTEND_URL",
	}
	prev := map[string]string{}
	for _, k := range keys {
		prev[k] = os.Getenv(k)
		_ = os.Unsetenv(k)
	}
	defer func() {
		for k, v := range prev {
			if v == "" {
				_ = os.Unsetenv(k)
			} else {
				_ = os.Setenv(k, v)
			}
		}
	}()

	_ = os.Setenv("DATABASE_URL", "postgres://localhost/db")
	_ = os.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
	_ = os.Setenv("OTP_HMAC_SECRET", "otp-secret-min-32-chars-long-abc")
	_ = os.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-secret-min-32-chars-long-abc")
	_ = os.Setenv("AUTH_AUDIT_HMAC_SECRET", "audit-hmac-secret-min-32-chars-abc")
	_ = os.Setenv("REFRESH_GRACE_KEY", "refresh-grace-key-min-32-chars-abc")

	// 1. FRONTEND_URL alone
	_ = os.Setenv("FRONTEND_URL", "https://frontend.example.com")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.FrontendURL != "https://frontend.example.com" {
		t.Fatalf("expected FrontendURL to be %q, got %q", "https://frontend.example.com", cfg.FrontendURL)
	}

	// 2. PUBLIC_APP_URL takes precedence over FRONTEND_URL
	_ = os.Setenv("PUBLIC_APP_URL", "https://public.example.com")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.FrontendURL != "https://public.example.com" {
		t.Fatalf("expected FrontendURL to prioritize PUBLIC_APP_URL %q, got %q", "https://public.example.com", cfg.FrontendURL)
	}
}

// ---------------------------------------------------------------------------
// parseVersionedSecrets16 unit tests
// ---------------------------------------------------------------------------

func TestParseVersionedSecrets16(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    map[int16]string
		wantErr bool
	}{
		{
			name:  "empty string produces empty map",
			input: "",
			want:  map[int16]string{},
		},
		{
			name:  "single valid entry",
			input: "1:secret-v1-long-enough-for-hmac",
			want:  map[int16]string{1: "secret-v1-long-enough-for-hmac"},
		},
		{
			name:  "two valid entries",
			input: "1:secret-v1-hmac-key,2:secret-v2-hmac-key",
			want: map[int16]string{
				1: "secret-v1-hmac-key",
				2: "secret-v2-hmac-key",
			},
		},
		{
			name:    "whitespace around the outer pair is trimmed; interior whitespace in version field causes error",
			input:   "  1 : secret-v1 , 2 : secret-v2 ",
			wantErr: true,
		},
		{
			name:    "version 0 is rejected (reserved)",
			input:   "0:secret-v0,1:secret-v1",
			wantErr: true,
		},
		{
			name:    "negative version is rejected",
			input:   "-1:secret-v-neg,1:secret-v1",
			wantErr: true,
		},
		{
			name:    "version above int16 max (32767) is rejected",
			input:   "32768:secret-too-big,1:secret-v1",
			wantErr: true,
		},
		{
			name:  "version at int16 max boundary (32767) is accepted",
			input: "32767:secret-at-max",
			want:  map[int16]string{32767: "secret-at-max"},
		},
		{
			name:    "malformed pair (no colon) returns error",
			input:   "1secret-v1,2:secret-v2",
			wantErr: true,
		},
		{
			name:    "non-numeric version returns error",
			input:   "abc:secret-v-abc,1:secret-v1",
			wantErr: true,
		},
		{
			name:    "duplicate version returns error",
			input:   "1:secret-v1,1:duplicate-v1",
			wantErr: true,
		},
		{
			name:  "empty value is accepted (validation catches it, not parser)",
			input: "1:",
			want:  map[int16]string{1: ""},
		},
		{
			name:  "colon in secret value is preserved (SplitN 2)",
			input: "1:secret:with:colons",
			want:  map[int16]string{1: "secret:with:colons"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseVersionedSecrets16(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for input %q, got nil", tc.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("len mismatch: got %d entries %v, want %d entries %v", len(got), got, len(tc.want), tc.want)
			}
			for ver, wantSec := range tc.want {
				if gotSec, ok := got[ver]; !ok {
					t.Errorf("missing version %d in result", ver)
				} else if gotSec != wantSec {
					t.Errorf("version %d: got %q, want %q", ver, gotSec, wantSec)
				}
			}
		})
	}
}

func TestParseVersionedHexKeys(t *testing.T) {
	validHex1 := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	validHex2 := "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"

	cases := []struct {
		name    string
		input   string
		wantLen int
		wantErr bool
	}{
		{
			name:    "empty string produces empty map",
			input:   "",
			wantLen: 0,
		},
		{
			name:    "single valid entry",
			input:   "1:" + validHex1,
			wantLen: 1,
		},
		{
			name:    "two valid entries",
			input:   "1:" + validHex1 + ",2:" + validHex2,
			wantLen: 2,
		},
		{
			name:    "malformed entry without colon returns error",
			input:   "1" + validHex1,
			wantErr: true,
		},
		{
			name:    "version 0 returns error",
			input:   "0:" + validHex1,
			wantErr: true,
		},
		{
			name:    "version 256 returns error",
			input:   "256:" + validHex1,
			wantErr: true,
		},
		{
			name:    "duplicate version returns error",
			input:   "1:" + validHex1 + ",1:" + validHex2,
			wantErr: true,
		},
		{
			name:    "invalid hex returns error",
			input:   "1:not-a-hex-string-at-all!!",
			wantErr: true,
		},
		{
			name:    "short hex returns error (less than 32 bytes)",
			input:   "1:0123456789abcdef",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseVersionedHexKeys(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for input %q, got nil", tc.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != tc.wantLen {
				t.Fatalf("len mismatch: got %d, want %d", len(got), tc.wantLen)
			}
		})
	}
}

func TestLoad_KYCIdentitySecrets_Wiring(t *testing.T) {
	keys := []string{
		"DATABASE_URL", "JWT_SECRET", "OTP_HMAC_SECRET", "MAGIC_LINK_HMAC_SECRET",
		"KYC_IDENTITY_SECRET", "KYC_IDENTITY_SECRETS",
	}
	prev := map[string]string{}
	for _, k := range keys {
		prev[k] = os.Getenv(k)
		_ = os.Unsetenv(k)
	}
	defer func() {
		for k, v := range prev {
			if v == "" {
				_ = os.Unsetenv(k)
			} else {
				_ = os.Setenv(k, v)
			}
		}
	}()

	_ = os.Setenv("DATABASE_URL", "postgres://localhost/db")
	_ = os.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
	_ = os.Setenv("OTP_HMAC_SECRET", "otp-secret-min-32-chars-long-abc")
	_ = os.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-secret-min-32-chars-long-abc")
	_ = os.Setenv("AUTH_AUDIT_HMAC_SECRET", "audit-hmac-secret-min-32-chars-abc")
	_ = os.Setenv("REFRESH_GRACE_KEY", "refresh-grace-key-min-32-chars-abc")

	// Case 1: KYC_IDENTITY_SECRETS unset → field is nil, not an empty map
	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.KYCIdentitySecrets != nil {
		t.Fatalf("expected nil KYCIdentitySecrets when env var unset, got %v", cfg.KYCIdentitySecrets)
	}

	// Case 2: single versioned secret is parsed into the map
	_ = os.Setenv("KYC_IDENTITY_SECRETS", "1:secret-v1-min-32-chars-long-abc-ok")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.KYCIdentitySecrets) != 1 {
		t.Fatalf("expected 1 entry, got %d: %v", len(cfg.KYCIdentitySecrets), cfg.KYCIdentitySecrets)
	}
	if cfg.KYCIdentitySecrets[1] != "secret-v1-min-32-chars-long-abc-ok" {
		t.Fatalf("version 1 secret mismatch: %q", cfg.KYCIdentitySecrets[1])
	}

	// Case 3: two versioned secrets
	_ = os.Setenv("KYC_IDENTITY_SECRETS", "1:secret-v1-min-32-chars-long-abc-ok,2:secret-v2-min-32-chars-long-abc-ok")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.KYCIdentitySecrets) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(cfg.KYCIdentitySecrets))
	}

	// Case 4: KYCIdentitySecret (singular legacy) and KYCIdentitySecrets coexist independently
	_ = os.Setenv("KYC_IDENTITY_SECRET", "legacy-single-secret-min-32-chars-ok")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.KYCIdentitySecret != "legacy-single-secret-min-32-chars-ok" {
		t.Fatalf("KYCIdentitySecret not loaded: %q", cfg.KYCIdentitySecret)
	}
	if len(cfg.KYCIdentitySecrets) != 2 {
		t.Fatalf("KYCIdentitySecrets not independently loaded: %v", cfg.KYCIdentitySecrets)
	}
}

func TestLoad_AppEnvNormalization(t *testing.T) {
	origEnv := os.Getenv("APP_ENV")
	defer func() {
		if origEnv != "" {
			_ = os.Setenv("APP_ENV", origEnv)
		} else {
			_ = os.Unsetenv("APP_ENV")
		}
	}()

	_ = os.Setenv("DATABASE_URL", "postgres://localhost/db")
	_ = os.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
	_ = os.Setenv("OTP_HMAC_SECRET", "otp-secret-min-32-chars-long-abc")
	_ = os.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-secret-min-32-chars-long-abc")
	_ = os.Setenv("AUTH_AUDIT_HMAC_SECRET", "audit-hmac-secret-min-32-chars-abc")
	_ = os.Setenv("REFRESH_GRACE_KEY", "refresh-grace-key-min-32-chars-abc")

	// Test 1: Mixed case and whitespace for development
	_ = os.Setenv("APP_ENV", "  DeVeLoPmEnT  ")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.AppEnv != "development" {
		t.Fatalf("expected AppEnv to be normalized to 'development', got %q", cfg.AppEnv)
	}

	// Test 2: Mixed case and whitespace for staging
	_ = os.Setenv("APP_ENV", "  StAgInG ")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.AppEnv != "staging" {
		t.Fatalf("expected AppEnv to be normalized to 'staging', got %q", cfg.AppEnv)
	}

	// Test 3: Mixed case production enforces production validation
	_ = os.Setenv("APP_ENV", "  PrOdUcTiOn  ")
	_, err = Load()
	if err == nil || !strings.Contains(err.Error(), "FIREBASE_PROJECT_ID is required in production") {
		t.Fatalf("expected production validation error for normalized AppEnv, got %v", err)
	}
}

func TestLoad_RefundWindowDays(t *testing.T) {
	origWindow := os.Getenv("REFUND_WINDOW_DAYS")
	defer func() {
		if origWindow != "" {
			_ = os.Setenv("REFUND_WINDOW_DAYS", origWindow)
		} else {
			_ = os.Unsetenv("REFUND_WINDOW_DAYS")
		}
	}()

	_ = os.Setenv("DATABASE_URL", "postgres://localhost/db")
	_ = os.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
	_ = os.Setenv("OTP_HMAC_SECRET", "otp-secret-min-32-chars-long-abc")
	_ = os.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-secret-min-32-chars-long-abc")
	_ = os.Setenv("AUTH_AUDIT_HMAC_SECRET", "audit-hmac-secret-min-32-chars-abc")
	_ = os.Setenv("REFRESH_GRACE_KEY", "refresh-grace-key-min-32-chars-abc")

	// 1. Default should be 120
	_ = os.Unsetenv("REFUND_WINDOW_DAYS")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error loading default refund window: %v", err)
	}
	if cfg.RefundWindowDays != 120 {
		t.Fatalf("expected default RefundWindowDays to be 120, got %d", cfg.RefundWindowDays)
	}

	// 2. Custom valid value (e.g. 60)
	_ = os.Setenv("REFUND_WINDOW_DAYS", "60")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("unexpected error loading valid refund window: %v", err)
	}
	if cfg.RefundWindowDays != 60 {
		t.Fatalf("expected RefundWindowDays 60, got %d", cfg.RefundWindowDays)
	}

	// 3. Invalid value > 120 (e.g. 180) must fail
	_ = os.Setenv("REFUND_WINDOW_DAYS", "180")
	_, err = Load()
	if err == nil || !strings.Contains(err.Error(), "REFUND_WINDOW_DAYS must be between 1 and 120") {
		t.Fatalf("expected validation error for REFUND_WINDOW_DAYS > 120, got %v", err)
	}

	// 4. Invalid value <= 0 must fail
	_ = os.Setenv("REFUND_WINDOW_DAYS", "0")
	_, err = Load()
	if err == nil || !strings.Contains(err.Error(), "REFUND_WINDOW_DAYS must be between 1 and 120") {
		t.Fatalf("expected validation error for REFUND_WINDOW_DAYS <= 0, got %v", err)
	}
}

func TestWebhookAPIVersion_DefaultIs2026_01_01(t *testing.T) {
	_ = os.Setenv("DATABASE_URL", "postgres://localhost/db")
	_ = os.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
	_ = os.Setenv("OTP_HMAC_SECRET", "otp-secret-min-32-chars-long-abc")
	_ = os.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-secret-min-32-chars-long-abc")
	_ = os.Setenv("AUTH_AUDIT_HMAC_SECRET", "audit-hmac-secret-min-32-chars-abc")
	_ = os.Setenv("REFRESH_GRACE_KEY", "refresh-grace-key-min-32-chars-abc")
	_ = os.Unsetenv("CASHFREE_API_VERSION")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error loading config: %v", err)
	}
	if cfg.WebhookAPIVersion != "2026-01-01" {
		t.Fatalf("expected default WebhookAPIVersion to be 2026-01-01, got %q", cfg.WebhookAPIVersion)
	}
}

func TestLoad_StrictVersionedApprovalKeysAndStagingDispatch(t *testing.T) {
	restoreEnv := func(k string, old string, had bool) {
		if had {
			_ = os.Setenv(k, old)
		} else {
			_ = os.Unsetenv(k)
		}
	}
	envKeys := []string{
		"APP_ENV", "DATABASE_URL", "JWT_SECRET", "OTP_HMAC_SECRET", "MAGIC_LINK_HMAC_SECRET",
		"PAYOUT_APPROVAL_KEYS", "PAYOUT_APPROVAL_SECRET", "PAYOUT_APPROVAL_ACTIVE_KID",
		"CF_PAYOUT_DISPATCH_ENABLED", "CF_PAYOUT_AUTO_DISPATCH_ENABLED",
	}
	saved := make(map[string]struct {
		v  string
		ok bool
	})
	for _, k := range envKeys {
		v, ok := os.LookupEnv(k)
		saved[k] = struct {
			v  string
			ok bool
		}{v, ok}
		_ = os.Unsetenv(k)
	}
	defer func() {
		for k, s := range saved {
			restoreEnv(k, s.v, s.ok)
		}
	}()

	_ = os.Setenv("DATABASE_URL", "postgres://localhost/db")
	_ = os.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
	_ = os.Setenv("OTP_HMAC_SECRET", "otp-secret-min-32-chars-long-abc")
	_ = os.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-secret-min-32-chars-long-abc")
	_ = os.Setenv("AUTH_AUDIT_HMAC_SECRET", "audit-hmac-secret-min-32-chars-abc")
	_ = os.Setenv("REFRESH_GRACE_KEY", "refresh-grace-key-min-32-chars-abc")

	// 1. Malformed PAYOUT_APPROVAL_KEYS (missing colon) must fail
	_ = os.Setenv("PAYOUT_APPROVAL_KEYS", "v1_without_colon")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for malformed PAYOUT_APPROVAL_KEYS")
	}

	// 2. Duplicate KID in PAYOUT_APPROVAL_KEYS must fail
	_ = os.Setenv("PAYOUT_APPROVAL_KEYS", "v1:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa,v1:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for duplicate KID in PAYOUT_APPROVAL_KEYS")
	}

	// 3. Staging with dispatch enabled requires payout approval keys
	_ = os.Unsetenv("PAYOUT_APPROVAL_KEYS")
	_ = os.Setenv("APP_ENV", "staging")
	_ = os.Setenv("CF_PAYOUT_DISPATCH_ENABLED", "true")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when staging has CF_PAYOUT_DISPATCH_ENABLED=true without approval keys")
	}

	// 4. Staging with dispatch enabled and valid key succeeds
	_ = os.Setenv("PAYOUT_APPROVAL_KEYS", "v1:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if _, err := Load(); err != nil {
		t.Fatalf("expected staging with valid approval keys to succeed, got: %v", err)
	}
}

func TestLoad_ProductionRequiresHTTPSFrontendURLWhenPGEnabled(t *testing.T) {
	keys := []string{
		"DATABASE_URL", "JWT_SECRET", "OTP_HMAC_SECRET", "MAGIC_LINK_HMAC_SECRET",
		"APP_ENV", "FIREBASE_PROJECT_ID", "PAYOUT_ENCRYPTION_SECRET", "PAYOUT_CHECKSUM_SECRET",
		"PAYOUT_APPROVAL_SECRET", "SMTP_HOST", "TRUSTED_PROXIES",
		"CASHFREE_PG_APP_ID", "CASHFREE_PG_SECRET_KEY", "PUBLIC_APP_URL", "FRONTEND_URL",
	}
	prev := make(map[string]struct {
		v  string
		ok bool
	}, len(keys))
	for _, k := range keys {
		v, ok := os.LookupEnv(k)
		prev[k] = struct {
			v  string
			ok bool
		}{v: v, ok: ok}
		_ = os.Unsetenv(k)
	}
	defer func() {
		for k, s := range prev {
			if s.ok {
				_ = os.Setenv(k, s.v)
			} else {
				_ = os.Unsetenv(k)
			}
		}
	}()

	_ = os.Setenv("DATABASE_URL", "postgres://localhost/db")
	_ = os.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
	_ = os.Setenv("OTP_HMAC_SECRET", "otp-secret-min-32-chars-long-abc")
	_ = os.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-secret-min-32-chars-long-abc")
	_ = os.Setenv("AUTH_AUDIT_HMAC_SECRET", "audit-hmac-secret-min-32-chars-abc")
	_ = os.Setenv("REFRESH_GRACE_KEY", "refresh-grace-key-min-32-chars-abc")
	_ = os.Setenv("APP_ENV", "production")
	_ = os.Setenv("FIREBASE_PROJECT_ID", "firebase-project-id")
	_ = os.Setenv("PAYOUT_ENCRYPTION_SECRET", "payout-enc-secret-32-chars-long!!")
	_ = os.Setenv("PAYOUT_CHECKSUM_SECRET", "checksum-secret-min-32-chars-long-abc")
	_ = os.Setenv("PAYOUT_APPROVAL_SECRET", "approval-secret-min-32-chars-long-abc")
	_ = os.Setenv("SMTP_HOST", "smtp.example.com")
	_ = os.Setenv("TRUSTED_PROXIES", "127.0.0.1")
	_ = os.Setenv("CASHFREE_PG_APP_ID", "cf_app_prod")
	_ = os.Setenv("CASHFREE_PG_SECRET_KEY", "cf_sec_prod")

	badURLs := []string{
		"",
		"http://app.example.com",
		"https://localhost:3000",
		"https://127.0.0.1",
		"https://user:pass@app.example.com",
		"https://app.example.com/#frag",
	}
	for _, bad := range badURLs {
		if bad == "" {
			_ = os.Unsetenv("PUBLIC_APP_URL")
		} else {
			_ = os.Setenv("PUBLIC_APP_URL", bad)
		}
		if _, err := Load(); err == nil {
			t.Fatalf("expected error for PUBLIC_APP_URL=%q in production with PG enabled", bad)
		}
	}

	_ = os.Setenv("PUBLIC_APP_URL", "https://app.example.com")
	if _, err := Load(); err != nil {
		t.Fatalf("expected valid https PUBLIC_APP_URL to succeed, got: %v", err)
	}
}

func TestLoad_ProductionRequiresIndependentAuthAuditHMACSecret(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/db")
	t.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
	t.Setenv("OTP_HMAC_SECRET", "otp-secret-min-32-chars-long-abc")
	t.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-secret-min-32-chars-long-abc")
	t.Setenv("APP_ENV", "production")
	t.Setenv("FIREBASE_PROJECT_ID", "proj-1")
	t.Setenv("PAYOUT_ENCRYPTION_SECRET", "enc-secret-min-32-chars-long-abc")
	t.Setenv("PAYOUT_CHECKSUM_SECRET", "chk-secret-min-32-chars-long-abc")
	t.Setenv("PAYOUT_APPROVAL_SECRET", "app-secret-min-32-chars-long-abc")
	t.Setenv("REFRESH_GRACE_KEY", "refresh-grace-key-min-32-chars-abc")
	t.Setenv("SMTP_HOST", "smtp.example.com")
	t.Setenv("TRUSTED_PROXIES", "127.0.0.1")

	// Missing AUTH_AUDIT_HMAC_SECRET must fail.
	t.Setenv("AUTH_AUDIT_HMAC_SECRET", "")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when AUTH_AUDIT_HMAC_SECRET is empty in production")
	}

	// Reusing JWT_SECRET must fail.
	t.Setenv("AUTH_AUDIT_HMAC_SECRET", "jwt-secret-min-32-chars-long-abc")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when AUTH_AUDIT_HMAC_SECRET reuses JWT_SECRET")
	}

	// Independent >=32-byte secret succeeds.
	t.Setenv("AUTH_AUDIT_HMAC_SECRET", "independent-audit-hmac-secret-32c")
	if _, err := Load(); err != nil {
		t.Fatalf("expected independent AUTH_AUDIT_HMAC_SECRET to succeed, got: %v", err)
	}
}

func TestLoad_PayoutBatchMaxItems(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/db")
	t.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
	t.Setenv("OTP_HMAC_SECRET", "otp-secret-min-32-chars-long-abc")
	t.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-secret-min-32-chars-long-abc")
	t.Setenv("AUTH_AUDIT_HMAC_SECRET", "independent-audit-hmac-secret-32c")
	t.Setenv("FIREBASE_PROJECT_ID", "proj-1")
	t.Setenv("PAYOUT_ENCRYPTION_SECRET", "enc-secret-min-32-chars-long-abc")
	t.Setenv("PAYOUT_CHECKSUM_SECRET", "chk-secret-min-32-chars-long-abc")
	t.Setenv("PAYOUT_APPROVAL_SECRET", "app-secret-min-32-chars-long-abc")
	t.Setenv("REFRESH_GRACE_KEY", "refresh-grace-key-min-32-chars-abc")
	t.Setenv("SMTP_HOST", "smtp.example.com")
	t.Setenv("TRUSTED_PROXIES", "127.0.0.1")

	t.Run("sandbox defaults to 1000", func(t *testing.T) {
		t.Setenv("CF_PAYOUT_ENV", "sandbox")
		t.Setenv("CF_PAYOUT_BATCH_MAX_ITEMS", "")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.CashfreePayoutBatchMaxItems != 1000 {
			t.Fatalf("expected 1000, got %d", cfg.CashfreePayoutBatchMaxItems)
		}
	})

	t.Run("production defaults to 5000", func(t *testing.T) {
		t.Setenv("CF_PAYOUT_ENV", "production")
		t.Setenv("CF_PAYOUT_BATCH_MAX_ITEMS", "")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.CashfreePayoutBatchMaxItems != 5000 {
			t.Fatalf("expected 5000, got %d", cfg.CashfreePayoutBatchMaxItems)
		}
	})

	t.Run("explicit override succeeds", func(t *testing.T) {
		t.Setenv("CF_PAYOUT_ENV", "sandbox")
		t.Setenv("CF_PAYOUT_BATCH_MAX_ITEMS", "250")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.CashfreePayoutBatchMaxItems != 250 {
			t.Fatalf("expected 250, got %d", cfg.CashfreePayoutBatchMaxItems)
		}
	})

	for _, bad := range []string{"0", "-5", "abc", "10001"} {
		t.Run("rejects_invalid_"+bad, func(t *testing.T) {
			t.Setenv("CF_PAYOUT_BATCH_MAX_ITEMS", bad)
			if _, err := Load(); err == nil {
				t.Fatalf("expected error for CF_PAYOUT_BATCH_MAX_ITEMS=%q", bad)
			}
		})
	}
}

func TestLoad_JWTSecretMinLengthAndRefreshGraceKey(t *testing.T) {
	setupBase := func(t *testing.T, env string) {
		t.Helper()
		t.Setenv("APP_ENV", env)
		t.Setenv("DATABASE_URL", "postgres://localhost/db")
		t.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
		t.Setenv("REFRESH_GRACE_KEY", "refresh-grace-key-min-32-chars-abc")
		t.Setenv("OTP_HMAC_SECRET", "otp-secret-min-32-chars-long-abc")
		t.Setenv("MAGIC_LINK_HMAC_SECRET", "magic-secret-min-32-chars-long-abc")
		t.Setenv("AUTH_AUDIT_HMAC_SECRET", "independent-audit-hmac-secret-32c")
		t.Setenv("FIREBASE_PROJECT_ID", "proj-1")
		t.Setenv("PAYOUT_ENCRYPTION_SECRET", "enc-secret-min-32-chars-long-abc")
		t.Setenv("PAYOUT_CHECKSUM_SECRET", "chk-secret-min-32-chars-long-abc")
		t.Setenv("PAYOUT_APPROVAL_SECRET", "app-secret-min-32-chars-long-abc")
		t.Setenv("SMTP_HOST", "smtp.example.com")
		t.Setenv("TRUSTED_PROXIES", "127.0.0.1")
	}

	for _, env := range []string{"production", "staging"} {
		t.Run(env+"_rejects_short_jwt_secret", func(t *testing.T) {
			setupBase(t, env)
			t.Setenv("JWT_SECRET", "too-short-secret")
			if _, err := Load(); err == nil {
				t.Fatalf("expected error for short JWT_SECRET in %s", env)
			}
		})
		t.Run(env+"_rejects_missing_refresh_grace_key", func(t *testing.T) {
			setupBase(t, env)
			t.Setenv("REFRESH_GRACE_KEY", "")
			if _, err := Load(); err == nil {
				t.Fatalf("expected error for missing REFRESH_GRACE_KEY in %s", env)
			}
		})
		t.Run(env+"_rejects_short_refresh_grace_key", func(t *testing.T) {
			setupBase(t, env)
			t.Setenv("REFRESH_GRACE_KEY", "short-grace-key")
			if _, err := Load(); err == nil {
				t.Fatalf("expected error for short REFRESH_GRACE_KEY in %s", env)
			}
		})
		t.Run(env+"_rejects_refresh_grace_key_reusing_jwt_secret", func(t *testing.T) {
			setupBase(t, env)
			t.Setenv("REFRESH_GRACE_KEY", "jwt-secret-min-32-chars-long-abc")
			if _, err := Load(); err == nil {
				t.Fatalf("expected error when REFRESH_GRACE_KEY == JWT_SECRET in %s", env)
			}
		})
		t.Run(env+"_accepts_independent_32_byte_secrets", func(t *testing.T) {
			setupBase(t, env)
			if _, err := Load(); err != nil {
				t.Fatalf("expected valid secrets to succeed in %s, got: %v", env, err)
			}
		})
	}

	t.Run("development_allows_short_jwt_and_empty_grace_key", func(t *testing.T) {
		setupBase(t, "development")
		t.Setenv("JWT_SECRET", "dev-short")
		t.Setenv("REFRESH_GRACE_KEY", "")
		if _, err := Load(); err != nil {
			t.Fatalf("expected dev compatibility, got: %v", err)
		}
	})

	t.Run("development_rejects_identical_refresh_grace_key", func(t *testing.T) {
		setupBase(t, "development")
		t.Setenv("JWT_SECRET", "jwt-secret-min-32-chars-long-abc")
		t.Setenv("REFRESH_GRACE_KEY", "jwt-secret-min-32-chars-long-abc")
		if _, err := Load(); err == nil {
			t.Fatal("expected error when REFRESH_GRACE_KEY == JWT_SECRET in development")
		}
	})

	t.Run("development_rejects_short_explicit_refresh_grace_key", func(t *testing.T) {
		setupBase(t, "development")
		t.Setenv("REFRESH_GRACE_KEY", "too-short")
		if _, err := Load(); err == nil {
			t.Fatal("expected error when explicit REFRESH_GRACE_KEY is < 32 bytes in development")
		}
	})
}
