package config

import (
	"testing"
)

func TestLoad_KYCDocCryptoKeyVersion(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/pgtest?sslmode=disable")
	t.Setenv("JWT_SECRET", "test-jwt-secret-at-least-32-chars-long-0000")
	t.Setenv("OTP_HMAC_SECRET", "test-otp-hmac-secret-at-least-32-chars-0000")
	t.Setenv("MAGIC_LINK_HMAC_SECRET", "test-magic-link-secret-at-least-32-chars-00")
	t.Setenv("APP_ENV", "development")

	t.Run("defaults to version 1", func(t *testing.T) {
		t.Setenv("KYC_DOC_CRYPTO_KEY_VERSION", "")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		if cfg.KYCDocCryptoKeyVersion != 1 {
			t.Fatalf("expected default KYCDocCryptoKeyVersion=1, got %d", cfg.KYCDocCryptoKeyVersion)
		}
	})

	t.Run("accepts valid rotated version 2", func(t *testing.T) {
		t.Setenv("KYC_DOC_CRYPTO_KEY_VERSION", "2")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		if cfg.KYCDocCryptoKeyVersion != 2 {
			t.Fatalf("expected KYCDocCryptoKeyVersion=2, got %d", cfg.KYCDocCryptoKeyVersion)
		}
	})

	for _, bad := range []string{"0", "-1", "256", "abc"} {
		t.Run("rejects invalid version "+bad, func(t *testing.T) {
			t.Setenv("KYC_DOC_CRYPTO_KEY_VERSION", bad)
			if _, err := Load(); err == nil {
				t.Fatalf("expected error for KYC_DOC_CRYPTO_KEY_VERSION=%q", bad)
			}
		})
	}
}
