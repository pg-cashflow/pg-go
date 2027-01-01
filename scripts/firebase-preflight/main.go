// Command firebase-preflight performs a read-only deployment gate check against
// Google Identity Platform projects.getConfig (GET only; never mutates config).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"golang.org/x/oauth2/google"
)

const identityToolkitScope = "https://www.googleapis.com/auth/identitytoolkit"

var gcpProjectIDRe = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

// ProjectConfig models the relevant subset of Identity Platform v2 projects.getConfig.
type ProjectConfig struct {
	AuthorizedDomains []string `json:"authorizedDomains"`
	SignIn            struct {
		PhoneNumber struct {
			Enabled          bool              `json:"enabled"`
			TestPhoneNumbers map[string]string `json:"testPhoneNumbers"`
		} `json:"phoneNumber"`
	} `json:"signIn"`
	SMSRegionConfig struct {
		AllowByDefault *struct {
			DisallowedRegions []string `json:"disallowedRegions"`
		} `json:"allowByDefault"`
		AllowlistOnly *struct {
			AllowedRegions []string `json:"allowedRegions"`
		} `json:"allowlistOnly"`
	} `json:"smsRegionConfig"`
	RecaptchaConfig struct {
		PhoneEnforcementState string `json:"phoneEnforcementState"`
		UseAccountDefender    bool   `json:"useAccountDefender"`
	} `json:"recaptchaConfig"`
}

// Policy defines the expected Firebase security posture for a deployment environment.
type Policy struct {
	Env                string
	ApprovedDomains    []string
	ApprovedSMSRegions []string
}

// ValidateProjectConfig checks a fetched Identity Platform ProjectConfig against policy.
func ValidateProjectConfig(cfg ProjectConfig, policy Policy) []string {
	var errs []string
	env := strings.ToLower(strings.TrimSpace(policy.Env))
	if env != "production" && env != "staging" {
		return []string{fmt.Sprintf("invalid -env %q: must be 'production' or 'staging'", policy.Env)}
	}
	isDeployed := true

	// 1. Phone sign-in must be enabled, and testPhoneNumbers must be empty in production/staging.
	if !cfg.SignIn.PhoneNumber.Enabled {
		errs = append(errs, "signIn.phoneNumber.enabled must be true")
	}
	if isDeployed && len(cfg.SignIn.PhoneNumber.TestPhoneNumbers) > 0 {
		errs = append(errs, fmt.Sprintf("signIn.phoneNumber.testPhoneNumbers must be empty in %s (found %d)", policy.Env, len(cfg.SignIn.PhoneNumber.TestPhoneNumbers)))
	}

	// 2. Authorized domains: approved domains are mandatory; only approved domains allowed, never localhost/127.0.0.1.
	approvedSet := make(map[string]bool, len(policy.ApprovedDomains))
	for _, d := range policy.ApprovedDomains {
		if t := strings.ToLower(strings.TrimSpace(d)); t != "" {
			approvedSet[t] = true
		}
	}
	if len(approvedSet) == 0 {
		errs = append(errs, "approved-domains must not be empty")
	}
	if len(cfg.AuthorizedDomains) == 0 {
		errs = append(errs, "authorizedDomains must not be empty")
	}
	for _, dom := range cfg.AuthorizedDomains {
		d := strings.ToLower(strings.TrimSpace(dom))
		if isDeployed && (d == "localhost" || d == "127.0.0.1" || strings.HasSuffix(d, ".localhost")) {
			errs = append(errs, fmt.Sprintf("authorizedDomains must not contain %q in %s", dom, policy.Env))
		}
		if len(approvedSet) > 0 && !approvedSet[d] {
			errs = append(errs, fmt.Sprintf("authorizedDomains contains unapproved domain %q", dom))
		}
	}

	// 3. SMS region policy: must use allowlistOnly (never allowByDefault/unrestricted).
	if cfg.SMSRegionConfig.AllowlistOnly == nil || len(cfg.SMSRegionConfig.AllowlistOnly.AllowedRegions) == 0 {
		errs = append(errs, "smsRegionConfig.allowlistOnly.allowedRegions must be configured with an explicit allowlist")
	} else if len(policy.ApprovedSMSRegions) > 0 {
		allowedRegionSet := make(map[string]bool, len(policy.ApprovedSMSRegions))
		for _, r := range policy.ApprovedSMSRegions {
			if t := strings.ToUpper(strings.TrimSpace(r)); t != "" {
				allowedRegionSet[t] = true
			}
		}
		for _, r := range cfg.SMSRegionConfig.AllowlistOnly.AllowedRegions {
			if !allowedRegionSet[strings.ToUpper(strings.TrimSpace(r))] {
				errs = append(errs, fmt.Sprintf("smsRegionConfig.allowlistOnly contains unapproved region %q", r))
			}
		}
	}

	// 4. reCAPTCHA SMS protection enforcement: always require ENFORCE in deployed environments (no override).
	state := strings.ToUpper(strings.TrimSpace(cfg.RecaptchaConfig.PhoneEnforcementState))
	if state != "ENFORCE" {
		errs = append(errs, fmt.Sprintf("recaptchaConfig.phoneEnforcementState must be ENFORCE in %s (got %q)", env, cfg.RecaptchaConfig.PhoneEnforcementState))
	}

	return errs
}

func fetchProjectConfig(ctx context.Context, projectID, accessToken string) (ProjectConfig, error) {
	var out ProjectConfig
	if accessToken == "" {
		ts, err := google.DefaultTokenSource(ctx, identityToolkitScope)
		if err != nil {
			return out, fmt.Errorf("obtain google adc token: %w", err)
		}
		tok, err := ts.Token()
		if err != nil {
			return out, fmt.Errorf("fetch google adc token: %w", err)
		}
		accessToken = tok.AccessToken
	}

	if !gcpProjectIDRe.MatchString(projectID) {
		return out, fmt.Errorf("invalid GCP project ID %q", projectID)
	}
	endpoint := fmt.Sprintf("https://identitytoolkit.googleapis.com/admin/v2/projects/%s/config", projectID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil) // #nosec G704 -- fixed Google Identity Toolkit host with regex-validated project ID
	if err != nil {
		return out, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req) // #nosec G704 -- fixed Google Identity Toolkit host with regex-validated project ID
	if err != nil {
		return out, fmt.Errorf("getConfig request: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("getConfig HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("decode getConfig response: %w", err)
	}
	return out, nil
}

func main() {
	projectID := flag.String("project", os.Getenv("FIREBASE_PROJECT_ID"), "Firebase / GCP project ID")
	env := flag.String("env", "production", "Target deployment environment (production or staging)")
	domains := flag.String("approved-domains", "", "Comma-separated list of approved authorizedDomains")
	regions := flag.String("approved-sms-regions", "IN", "Comma-separated list of approved ISO-3166-1 alpha-2 SMS regions")
	flag.Parse()

	if strings.TrimSpace(*projectID) == "" {
		fmt.Fprintln(os.Stderr, "firebase-preflight: -project or FIREBASE_PROJECT_ID is required")
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cfg, err := fetchProjectConfig(ctx, strings.TrimSpace(*projectID), strings.TrimSpace(os.Getenv("FIREBASE_PREFLIGHT_ACCESS_TOKEN")))
	if err != nil {
		fmt.Fprintf(os.Stderr, "firebase-preflight: fetch failed: %v\n", err)
		os.Exit(1)
	}

	policy := Policy{
		Env:                *env,
		ApprovedDomains:    strings.Split(*domains, ","),
		ApprovedSMSRegions: strings.Split(*regions, ","),
	}
	if errs := ValidateProjectConfig(cfg, policy); len(errs) > 0 {
		fmt.Fprintln(os.Stderr, "firebase-preflight FAILED:")
		for _, e := range errs {
			fmt.Fprintf(os.Stderr, "  - %s\n", e)
		}
		os.Exit(1)
	}
	fmt.Println("firebase-preflight: PASS")
}
