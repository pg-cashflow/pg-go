package config

import (
	"strings"
	"testing"
)

func TestParseKYCWebhookSecretsStrict(t *testing.T) {
	t.Run("one valid secret", func(t *testing.T) {
		got, err := parseKYCWebhookSecretsStrict("k1:secret_value_one", 2)
		if err != nil || len(got) != 1 || got["k1"] != "secret_value_one" {
			t.Fatalf("unexpected result: %v, err=%v", got, err)
		}
	})

	t.Run("two valid secrets overlap", func(t *testing.T) {
		got, err := parseKYCWebhookSecretsStrict("k1:secret_old_123456, k2:secret_new_123456", 2)
		if err != nil || len(got) != 2 || got["k1"] != "secret_old_123456" || got["k2"] != "secret_new_123456" {
			t.Fatalf("unexpected result: %v, err=%v", got, err)
		}
	})

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"too many keys", "k1:s1,k2:s2,k3:s3"},
		{"duplicate key", "k1:s1,k1:s2"},
		{"empty key id", ":secret_value"},
		{"empty secret", "k1:"},
		{"missing colon", "k1secret"},
		{"empty segment", "k1:s1,,k2:s2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseKYCWebhookSecretsStrict(tc.raw, 2); err == nil {
				t.Fatalf("expected error for %q", tc.raw)
			} else if strings.Contains(err.Error(), "secret_value") || strings.Contains(err.Error(), "s1") {
				t.Fatalf("error message must not leak secret material: %v", err)
			}
		})
	}
}

func TestValidate_RejectsAmbiguousKYCWebhookSecretsAndMinorFlag(t *testing.T) {
	cfg := Config{
		AppEnv:                    "development",
		CashfreeKYCWebhookSecret:  "single-secret-123456",
		CashfreeKYCWebhookSecrets: map[string]string{"k1": "versioned-secret-123456"},
		FeatureMinorOnboarding:    true,
	}
	err := cfg.ValidateForRealDeployment()
	if err == nil {
		t.Fatal("expected validation error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "cannot both be set") {
		t.Fatalf("expected ambiguous secret error, got: %s", msg)
	}
	if !strings.Contains(msg, "FEATURE_MINOR_ONBOARDING") {
		t.Fatalf("expected FEATURE_MINOR_ONBOARDING rejection, got: %s", msg)
	}
}
