package config

import (
	"strings"
	"testing"
)

// AUTH-A1: TOTP_ENCRYPTION_KEY must be required and distinct from other secrets in staging and production.
func TestValidate_TOTPEncryptionKeySeparation_AUTHA1(t *testing.T) {
	t.Run("staging rejects missing TOTP_ENCRYPTION_KEY", func(t *testing.T) {
		cfg := validStagingConfig()
		cfg.TOTPEncryptionKey = ""
		err := cfg.ValidateForRealDeployment()
		if err == nil || !strings.Contains(err.Error(), "TOTP_ENCRYPTION_KEY is required in staging") {
			t.Fatalf("expected missing TOTP_ENCRYPTION_KEY error, got: %v", err)
		}
	})

	t.Run("staging rejects TOTP_ENCRYPTION_KEY equal to REFRESH_GRACE_KEY", func(t *testing.T) {
		cfg := validStagingConfig()
		cfg.TOTPEncryptionKey = cfg.RefreshGraceKey
		err := cfg.ValidateForRealDeployment()
		if err == nil || !strings.Contains(err.Error(), "TOTP_ENCRYPTION_KEY must differ from REFRESH_GRACE_KEY") {
			t.Fatalf("expected key-separation error, got: %v", err)
		}
	})

	t.Run("staging rejects short TOTP_ENCRYPTION_KEY", func(t *testing.T) {
		cfg := validStagingConfig()
		cfg.TOTPEncryptionKey = "too-short"
		err := cfg.ValidateForRealDeployment()
		if err == nil || !strings.Contains(err.Error(), "TOTP_ENCRYPTION_KEY must be at least 32 characters") {
			t.Fatalf("expected min-length error, got: %v", err)
		}
	})

	t.Run("staging rejects placeholder TOTP_ENCRYPTION_KEY", func(t *testing.T) {
		cfg := validStagingConfig()
		cfg.TOTPEncryptionKey = "change-me-" + strings.Repeat("x", 32)
		err := cfg.ValidateForRealDeployment()
		if err == nil || !strings.Contains(err.Error(), "TOTP_ENCRYPTION_KEY must not use a placeholder") {
			t.Fatalf("expected placeholder error, got: %v", err)
		}
	})

	t.Run("valid distinct TOTP_ENCRYPTION_KEY passes", func(t *testing.T) {
		cfg := validStagingConfig()
		if err := cfg.ValidateForRealDeployment(); err != nil {
			t.Fatalf("expected valid staging config to pass, got: %v", err)
		}
	})
}

// WWO-07: PAYOUT_ENCRYPTION_KEYS strict parsing must reject malformed, empty, or duplicate entries.
func TestParseVersionedKeysStrict_WWO07(t *testing.T) {
	t.Run("valid versioned keys succeed", func(t *testing.T) {
		got, err := parseVersionedKeysStrict("1:secret-one, 2:secret-two")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got[1] != "secret-one" || got[2] != "secret-two" {
			t.Fatalf("unexpected parsed map: %#v", got)
		}
	})

	badCases := []struct {
		name string
		in   string
		want string
	}{
		{"empty entry", "1:ok,,2:ok", "is empty"},
		{"missing colon", "1secret", "version:secret"},
		{"out of range version", "300:secret", "invalid version"},
		{"empty secret", "1:   ", "empty secret"},
		{"duplicate version", "1:a,1:b", "duplicate key version"},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseVersionedKeysStrict(tc.in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("input %q: expected error containing %q, got: %v", tc.in, tc.want, err)
			}
		})
	}
}
