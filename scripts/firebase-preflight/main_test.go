package main

import (
	"strings"
	"testing"
)

func TestValidateProjectConfig(t *testing.T) {
	policy := Policy{
		Env:                "production",
		ApprovedDomains:    []string{"app.example.com", "pg-prod.firebaseapp.com"},
		ApprovedSMSRegions: []string{"IN"},
		RequireRecaptcha:   true,
	}

	valid := func() ProjectConfig {
		var c ProjectConfig
		c.AuthorizedDomains = []string{"app.example.com", "pg-prod.firebaseapp.com"}
		c.SignIn.PhoneNumber.Enabled = true
		c.SMSRegionConfig.AllowlistOnly = &struct {
			AllowedRegions []string `json:"allowedRegions"`
		}{AllowedRegions: []string{"IN"}}
		c.RecaptchaConfig.PhoneEnforcementState = "ENFORCE"
		return c
	}

	if errs := ValidateProjectConfig(valid(), policy); len(errs) != 0 {
		t.Fatalf("expected valid config to pass, got: %v", errs)
	}

	t.Run("rejects localhost in production", func(t *testing.T) {
		c := valid()
		c.AuthorizedDomains = append(c.AuthorizedDomains, "localhost")
		errs := ValidateProjectConfig(c, policy)
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, ";"), "localhost") {
			t.Fatalf("expected localhost error, got: %v", errs)
		}
	})

	t.Run("rejects unrestricted SMS regions", func(t *testing.T) {
		c := valid()
		c.SMSRegionConfig.AllowlistOnly = nil
		errs := ValidateProjectConfig(c, policy)
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, ";"), "allowlistOnly") {
			t.Fatalf("expected allowlistOnly error, got: %v", errs)
		}
	})

	t.Run("rejects disabled reCAPTCHA enforcement", func(t *testing.T) {
		c := valid()
		c.RecaptchaConfig.PhoneEnforcementState = "OFF"
		errs := ValidateProjectConfig(c, policy)
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, ";"), "phoneEnforcementState") {
			t.Fatalf("expected recaptcha error, got: %v", errs)
		}
	})

	t.Run("rejects test phone numbers in production", func(t *testing.T) {
		c := valid()
		c.SignIn.PhoneNumber.TestPhoneNumbers = map[string]string{"+919999999999": "123456"}
		errs := ValidateProjectConfig(c, policy)
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, ";"), "testPhoneNumbers") {
			t.Fatalf("expected testPhoneNumbers error, got: %v", errs)
		}
	})
}
