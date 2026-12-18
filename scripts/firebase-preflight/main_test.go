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

	t.Run("rejects AUDIT reCAPTCHA enforcement", func(t *testing.T) {
		c := valid()
		c.RecaptchaConfig.PhoneEnforcementState = "AUDIT"
		errs := ValidateProjectConfig(c, policy)
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, ";"), "must be ENFORCE") {
			t.Fatalf("expected ENFORCE error for AUDIT, got: %v", errs)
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

	t.Run("rejects missing approved domains", func(t *testing.T) {
		p := policy
		p.ApprovedDomains = nil
		errs := ValidateProjectConfig(valid(), p)
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, ";"), "approved-domains must not be empty") {
			t.Fatalf("expected approved-domains error, got: %v", errs)
		}
	})

	t.Run("rejects unapproved domain", func(t *testing.T) {
		c := valid()
		c.AuthorizedDomains = append(c.AuthorizedDomains, "evil.example.com")
		errs := ValidateProjectConfig(c, policy)
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, ";"), "unapproved domain") {
			t.Fatalf("expected unapproved domain error, got: %v", errs)
		}
	})

	t.Run("rejects invalid env", func(t *testing.T) {
		p := policy
		p.Env = "dev"
		errs := ValidateProjectConfig(valid(), p)
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, ";"), "invalid -env") {
			t.Fatalf("expected invalid env error, got: %v", errs)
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
