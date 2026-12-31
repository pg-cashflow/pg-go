package config

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/pg-cashflow/pg-go/internal/cashfree"
)

// ValidateForRealDeployment enforces security invariants that must hold
// whenever real credentials are present -- regardless of APP_ENV.
//
// Rationale (ADR-2, Batch 1): checks keyed on APP_ENV == "production" create
// a class of bugs where staging/dev servers with real credentials bypass guards.
// The correct invariant is "real credentials present", not "env label says production".
func (c *Config) ValidateForRealDeployment() error {
	var errs []string

	// --- HMAC/JWT secret quality ---
	type secretCheck struct {
		name string
		val  string
	}
	secrets := []secretCheck{
		{"JWT_SECRET", c.JWTSecret},
		{"OTP_HMAC_SECRET", c.OTPHMACSecret},
		{"MAGIC_LINK_HMAC_SECRET", c.MagicLinkHMACSecret},
	}
	if strings.TrimSpace(c.KYCIdentitySecret) != "" {
		secrets = append(secrets, secretCheck{"KYC_IDENTITY_SECRET", c.KYCIdentitySecret})
	}
	if strings.TrimSpace(c.PayoutEncryptionSecret) != "" {
		secrets = append(secrets, secretCheck{"PAYOUT_ENCRYPTION_SECRET", c.PayoutEncryptionSecret})
	}
	if strings.TrimSpace(c.PayoutExportChecksumSecret) != "" {
		secrets = append(secrets, secretCheck{"PAYOUT_CHECKSUM_SECRET", c.PayoutExportChecksumSecret})
	}
	if strings.TrimSpace(c.CashfreePayoutWebhookSecret) != "" {
		secrets = append(secrets, secretCheck{"CF_PAYOUT_WEBHOOK_SECRET", c.CashfreePayoutWebhookSecret})
	}
	if strings.TrimSpace(c.MetricsSecret) != "" {
		secrets = append(secrets, secretCheck{"METRICS_SECRET", c.MetricsSecret})
	}
	for ver, sec := range c.PayoutEncryptionKeys {
		secrets = append(secrets, secretCheck{fmt.Sprintf("PAYOUT_ENCRYPTION_KEYS[%d]", ver), sec})
	}
	for ver, sec := range c.KYCIdentitySecrets {
		secrets = append(secrets, secretCheck{fmt.Sprintf("KYC_IDENTITY_SECRETS[%d]", ver), sec})
	}
	for _, s := range secrets {
		if strings.HasPrefix(s.val, "change-me") {
			errs = append(errs, fmt.Sprintf("%s must not be a placeholder value (starts with 'change-me')", s.name))
		} else if len(s.val) < 32 && s.name != "METRICS_SECRET" && s.name != "CF_PAYOUT_WEBHOOK_SECRET" {
			errs = append(errs, fmt.Sprintf("%s must be at least 32 characters (got %d)", s.name, len(s.val)))
		} else if len(s.val) < 16 && s.name == "METRICS_SECRET" {
			errs = append(errs, fmt.Sprintf("%s must be at least 16 characters (got %d)", s.name, len(s.val)))
		}
	}

	// Invariant: key separation -- distinct components must not share HMAC keys
	if c.JWTSecret != "" && c.OTPHMACSecret != "" && c.JWTSecret == c.OTPHMACSecret {
		errs = append(errs, "JWT_SECRET and OTP_HMAC_SECRET must be distinct secrets")
	}
	if c.JWTSecret != "" && c.MagicLinkHMACSecret != "" && c.JWTSecret == c.MagicLinkHMACSecret {
		errs = append(errs, "JWT_SECRET and MAGIC_LINK_HMAC_SECRET must be distinct secrets")
	}
	if c.OTPHMACSecret != "" && c.MagicLinkHMACSecret != "" && c.OTPHMACSecret == c.MagicLinkHMACSecret {
		errs = append(errs, "OTP_HMAC_SECRET and MAGIC_LINK_HMAC_SECRET must be distinct secrets")
	}

	// The account preflight API requires an explicit mobile_number or aadhaar_number.
	// The current DigiLocker initiation route intentionally does not collect either value;
	// reject this feature flag instead of shipping a guaranteed-invalid provider request.
	if c.CashfreeKYCDigiLockerVerifyAccountPreflight {
		errs = append(errs, "CASHFREE_KYC_DIGILOCKER_VERIFY_ACCOUNT_PREFLIGHT cannot be enabled until the KYC flow explicitly collects and supplies a DigiLocker account identifier")
	}

	// Invariant: Cashfree KYC credentials without an identity secret would leave the KYC
	// service unbuilt (every KYC route answers 503). Fail at startup instead.
	if (strings.TrimSpace(c.CashfreeKYCAppID) != "" || strings.TrimSpace(c.CashfreeKYCSecretKey) != "") &&
		strings.TrimSpace(c.KYCIdentitySecret) == "" && len(c.KYCIdentitySecrets) == 0 {
		errs = append(errs, "KYC_IDENTITY_SECRET (or KYC_IDENTITY_SECRETS) is required when Cashfree KYC credentials are set")
	}

	// C3-MINOR-02: Prevent enabling minor onboarding until DPDP Rule 10 verifiable
	// guardian identity and adulthood checks are implemented and approved.
	if c.FeatureMinorOnboarding {
		errs = append(errs, "FEATURE_MINOR_ONBOARDING cannot be enabled until verifiable adult guardian identity verification (DPDP Rule 10) is implemented")
	}

	// C3-WH-01 / C3-WH-03: Dedicated KYC webhook secret required when Cashfree KYC is configured
	// (no fallback to general payment gateway CashfreeWebhookSecret). Reject ambiguous
	// simultaneous configuration of single and versioned secrets.
	if strings.TrimSpace(c.CashfreeKYCWebhookSecret) != "" && len(c.CashfreeKYCWebhookSecrets) > 0 {
		errs = append(errs, "CASHFREE_KYC_WEBHOOK_SECRET and CASHFREE_KYC_WEBHOOK_SECRETS cannot both be set; choose single or versioned mode")
	}
	if len(c.CashfreeKYCWebhookSecrets) > 2 {
		errs = append(errs, fmt.Sprintf("CASHFREE_KYC_WEBHOOK_SECRETS supports at most 2 active keys during rotation (got %d)", len(c.CashfreeKYCWebhookSecrets)))
	}
	for k, v := range c.CashfreeKYCWebhookSecrets {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			errs = append(errs, "CASHFREE_KYC_WEBHOOK_SECRETS contains an empty key_id or secret")
			break
		}
	}
	if (strings.TrimSpace(c.CashfreeKYCAppID) != "" || strings.TrimSpace(c.CashfreeKYCSecretKey) != "") &&
		strings.TrimSpace(c.CashfreeKYCWebhookSecret) == "" && len(c.CashfreeKYCWebhookSecrets) == 0 {
		errs = append(errs, "CASHFREE_KYC_WEBHOOK_SECRET (or CASHFREE_KYC_WEBHOOK_SECRETS) is required when Cashfree KYC credentials are set")
	}

	// Invariant: KYC_DOC_CRYPTO_KEY is mandatory whenever KYC is enabled (DPDP Section 8(5))
	kycEnabled := strings.TrimSpace(c.KYCIdentitySecret) != "" || len(c.KYCIdentitySecrets) > 0
	if kycEnabled {
		rawDocKey := strings.TrimSpace(c.KYCDocCryptoKey)
		if rawDocKey == "" {
			errs = append(errs, "KYC_DOC_CRYPTO_KEY is required whenever KYC is enabled (must be 64 hex chars / 32 bytes)")
		} else if strings.HasPrefix(rawDocKey, "change-me") {
			errs = append(errs, "KYC_DOC_CRYPTO_KEY must not be a placeholder value (starts with 'change-me')")
		} else {
			decoded, err := hex.DecodeString(rawDocKey)
			if err != nil || len(decoded) != 32 {
				errs = append(errs, fmt.Sprintf("KYC_DOC_CRYPTO_KEY must be a valid 64-character hex string (32 bytes), got %d chars", len(rawDocKey)))
			}
		}
	}

	// Invariant: no two versioned KYC identity secrets may share the same value.
	// A copy-paste error (same secret under two version numbers) defeats rotation.
	if len(c.KYCIdentitySecrets) > 1 {
		seen := make(map[string]int16, len(c.KYCIdentitySecrets))
		for ver, sec := range c.KYCIdentitySecrets {
			if prev, dup := seen[sec]; dup {
				errs = append(errs, fmt.Sprintf(
					"KYC_IDENTITY_SECRETS[%d] and KYC_IDENTITY_SECRETS[%d] must be distinct secrets (rotation requires unique keys per version)",
					prev, ver,
				))
			} else {
				seen[sec] = ver
			}
		}
	}

	// --- Cashfree PG and KYC key pairs must be fully provided if either is set ---
	pgAppID := strings.TrimSpace(c.CashfreePGAppID)
	if pgAppID == "" {
		pgAppID = strings.TrimSpace(c.CashfreeAppID)
	}
	pgSecret := strings.TrimSpace(c.CashfreePGSecretKey)
	if pgSecret == "" {
		pgSecret = strings.TrimSpace(c.CashfreeSecretKey)
	}
	if (pgAppID != "" && pgSecret == "") || (pgAppID == "" && pgSecret != "") {
		errs = append(errs, "both CASHFREE_PG_APP_ID and CASHFREE_PG_SECRET_KEY must be provided")
	}
	kycAppID := strings.TrimSpace(c.CashfreeKYCAppID)
	kycSecret := strings.TrimSpace(c.CashfreeKYCSecretKey)
	if (kycAppID != "" && kycSecret == "") || (kycAppID == "" && kycSecret != "") {
		errs = append(errs, "both CASHFREE_KYC_APP_ID and CASHFREE_KYC_SECRET_KEY must be provided")
	}
	isProdKYC := c.AppEnv == "production" || strings.EqualFold(strings.TrimSpace(c.CashfreeEnv), "production")
	if kycAppID != "" && isProdKYC && !strings.EqualFold(strings.TrimSpace(c.CashfreeKYCAuthMode), "signature") {
		errs = append(errs, "CASHFREE_KYC_AUTH_MODE must be 'signature' in production when Cashfree KYC is enabled (IP allow-list mode is disallowed)")
	}
	if strings.EqualFold(c.CashfreeKYCAuthMode, "signature") {
		if strings.TrimSpace(c.CashfreeKYCPublicKeyPEM) == "" {
			errs = append(errs, "CASHFREE_KYC_PUBLIC_KEY is required when CASHFREE_KYC_AUTH_MODE is 'signature'")
		} else {
			if _, err := cashfree.ParseRSAPublicKeyOrCertificate([]byte(c.CashfreeKYCPublicKeyPEM)); err != nil {
				errs = append(errs, fmt.Sprintf("CASHFREE_KYC_PUBLIC_KEY must be a valid PEM-encoded RSA public key or certificate: %v", err))
			}
		}
	} else if c.CashfreeKYCAuthMode != "" && c.CashfreeKYCAuthMode != "ip" {
		errs = append(errs, fmt.Sprintf("CASHFREE_KYC_AUTH_MODE must be either 'signature' or 'ip' (got %q)", c.CashfreeKYCAuthMode))
	}

	// --- Cashfree Payout key pairs, fundsource, and webhook secret ---
	payoutClientID := strings.TrimSpace(c.CashfreePayoutClientID)
	payoutClientSecret := strings.TrimSpace(c.CashfreePayoutClientSecret)
	if (payoutClientID != "" && payoutClientSecret == "") || (payoutClientID == "" && payoutClientSecret != "") {
		errs = append(errs, "both CF_PAYOUT_CLIENT_ID and CF_PAYOUT_CLIENT_SECRET must be provided")
	}
	if payoutClientID != "" {
		if strings.TrimSpace(c.PayoutEncryptionSecret) == "" {
			errs = append(errs, "PAYOUT_ENCRYPTION_SECRET is required whenever CF_PAYOUT_CLIENT_ID is set (must not fall back to JWT_SECRET)")
		}
		if strings.TrimSpace(c.PayoutExportChecksumSecret) == "" {
			errs = append(errs, "PAYOUT_CHECKSUM_SECRET is required whenever CF_PAYOUT_CLIENT_ID is set (must not fall back to JWT_SECRET)")
		}
		if strings.TrimSpace(c.CashfreePayoutWebhookSecret) == "" {
			errs = append(errs, "CF_PAYOUT_WEBHOOK_SECRET is required whenever CF_PAYOUT_CLIENT_ID is set (any environment)")
		} else if strings.HasPrefix(c.CashfreePayoutWebhookSecret, "change-me") {
			errs = append(errs, "CF_PAYOUT_WEBHOOK_SECRET must not be a placeholder value (starts with 'change-me')")
		}
		if strings.TrimSpace(c.CashfreePayoutFundsourceID) == "" {
			errs = append(errs, "CF_PAYOUT_FUNDSOURCE_ID is required whenever CF_PAYOUT_CLIENT_ID is set (Cashfree Transfers V2 requires debit fund source)")
		}
		authMode := strings.ToLower(strings.TrimSpace(c.CashfreePayoutAuthMode))
		isProdPayout := c.AppEnv == "production" || strings.EqualFold(strings.TrimSpace(c.CashfreePayoutEnv), "production")
		if isProdPayout && authMode != "signature" {
			errs = append(errs, "CF_PAYOUT_AUTH_MODE must be 'signature' in production when Cashfree Payouts is enabled (IP allow-list mode is disallowed)")
		}
		if authMode == "" {
			errs = append(errs, "CF_PAYOUT_AUTH_MODE is required whenever CF_PAYOUT_CLIENT_ID is set (must be 'signature' or 'ip')")
		} else if authMode != "signature" && authMode != "ip" {
			errs = append(errs, fmt.Sprintf("CF_PAYOUT_AUTH_MODE must be either 'signature' or 'ip' (got %q)", c.CashfreePayoutAuthMode))
		} else if authMode == "signature" {
			if strings.TrimSpace(c.CashfreePayoutPublicKeyPEM) == "" {
				errs = append(errs, "CF_PAYOUT_PUBLIC_KEY is required when CF_PAYOUT_AUTH_MODE is 'signature'")
			} else {
				if _, err := cashfree.ParseRSAPublicKeyOrCertificate([]byte(c.CashfreePayoutPublicKeyPEM)); err != nil {
					errs = append(errs, fmt.Sprintf("CF_PAYOUT_PUBLIC_KEY must be a valid PEM-encoded RSA public key or certificate: %v", err))
				}
			}
		}
	}

	// PG app id and secret pairing is checked above.
	// Load() copies CASHFREE_PG_SECRET_KEY into CashfreeWebhookSecret when no override is set.
	// Do not require a separate webhook secret here (ADR-031).
	cashfreeEnabled := pgAppID != "" || pgSecret != "" || payoutClientID != ""

	if c.AppEnv == "production" {
		if strings.TrimSpace(c.MetricsSecret) == "" {
			errs = append(errs, "METRICS_SECRET is required in production")
		}
	}
	if (c.AppEnv == "production" || c.AppEnv == "staging") && strings.EqualFold(strings.TrimSpace(os.Getenv("METRICS_ALLOW_OPEN")), "true") {
		errs = append(errs, fmt.Sprintf("METRICS_ALLOW_OPEN=true is forbidden in %s", c.AppEnv))
	}

	// --- Frontend / Public App URL validation (Finding 5, C2-AUTH-04) ---
	isDeployedEnv := c.AppEnv == "production" || c.AppEnv == "staging"
	frontendURL := strings.TrimSpace(c.FrontendURL)
	if isDeployedEnv {
		if frontendURL == "" {
			errs = append(errs, fmt.Sprintf("PUBLIC_APP_URL (or FRONTEND_URL) is required in %s", c.AppEnv))
		} else {
			u, err := url.Parse(frontendURL)
			if err != nil || u.Scheme != "https" || u.Host == "" {
				errs = append(errs, fmt.Sprintf("PUBLIC_APP_URL (or FRONTEND_URL) must be a valid absolute HTTPS URL in %s (got %q)", c.AppEnv, c.FrontendURL))
			} else if u.User != nil || u.Fragment != "" || strings.Contains(frontendURL, "#") {
				errs = append(errs, fmt.Sprintf("PUBLIC_APP_URL (or FRONTEND_URL) must not contain credentials or a fragment in %s (got %q)", c.AppEnv, c.FrontendURL))
			}
		}
		// In production and staging, split-origin deployment and wildcard CORS are prohibited because
		// SameSite=Strict cookies and state-changing same-origin checks require a single HTTPS origin.
		nonEmptyOrigins := 0
		for _, origin := range c.CORSAllowedOrigins {
			trimmed := strings.TrimSpace(origin)
			if trimmed == "" {
				continue
			}
			nonEmptyOrigins++
			if trimmed == "*" {
				errs = append(errs, fmt.Sprintf("CORS_ALLOWED_ORIGINS must not contain wildcard '*' in %s", c.AppEnv))
			} else if trimmed != frontendURL {
				errs = append(errs, fmt.Sprintf("CORS_ALLOWED_ORIGINS is restricted in %s: origin %q does not match PUBLIC_APP_URL %q (single-origin deployment required)", c.AppEnv, trimmed, frontendURL))
			}
		}
		if nonEmptyOrigins != 1 {
			errs = append(errs, fmt.Sprintf("CORS_ALLOWED_ORIGINS must contain exactly one approved origin in %s (got %d)", c.AppEnv, nonEmptyOrigins))
		}
		if c.AppEnv == "staging" && len(c.TrustedProxies) == 0 {
			errs = append(errs, "TRUSTED_PROXIES must be explicitly configured in staging")
		}
	} else if frontendURL != "" {
		u, err := url.Parse(frontendURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Sprintf("PUBLIC_APP_URL (or FRONTEND_URL) must be a valid absolute HTTP or HTTPS URL (got %q)", c.FrontendURL))
		}
	}

	// --- Admin email required for critical operator alerts (outbox dead-letters, financial desynchronization) ---
	if (c.AppEnv == "production" || cashfreeEnabled) && strings.TrimSpace(c.AdminEmail) == "" {
		errs = append(errs, "ADMIN_EMAIL (or SMTP_FROM) is required for critical operator alerts when in production or when payment gateways are configured")
	}

	// --- AUTO_MIGRATE safety ---
	if (os.Getenv("AUTO_MIGRATE") == "1" || os.Getenv("AUTO_MIGRATE") == "true") && c.AppEnv == "production" {
		errs = append(errs, "AUTO_MIGRATE=1 is disallowed in production (APP_ENV=production); use cmd/migrate instead")
	}

	// In deployed environments (staging, production), platform-ops queries must use a dedicated login URL.
	if isDeployedEnv {
		platURL := strings.TrimSpace(c.DatabasePlatformOpsURL)
		if platURL == "" {
			errs = append(errs, fmt.Sprintf("DATABASE_PLATFORM_OPS_URL is required in %s", c.AppEnv))
		} else {
			if platURL == strings.TrimSpace(c.DatabaseURL) {
				errs = append(errs, fmt.Sprintf("DATABASE_PLATFORM_OPS_URL must differ from DATABASE_URL in %s", c.AppEnv))
			}
			if platURL == strings.TrimSpace(c.DatabaseMaintURL) {
				errs = append(errs, fmt.Sprintf("DATABASE_PLATFORM_OPS_URL must differ from DATABASE_MAINT_URL in %s", c.AppEnv))
			}
			if platURL == strings.TrimSpace(c.DatabaseWorkerURL) {
				errs = append(errs, fmt.Sprintf("DATABASE_PLATFORM_OPS_URL must differ from DATABASE_WORKER_URL in %s", c.AppEnv))
			}
		}
	}

	// In production, background jobs require dedicated DATABASE_WORKER_URL (ADR-030).
	if c.AppEnv == "production" {
		if strings.TrimSpace(c.DatabaseWorkerURL) == "" {
			errs = append(errs, "DATABASE_WORKER_URL is required in production")
		} else {
			if c.DatabaseWorkerURL == c.DatabaseURL {
				errs = append(errs, "DATABASE_WORKER_URL must differ from DATABASE_URL in production")
			}
			if c.DatabaseWorkerURL == c.DatabaseMaintURL {
				errs = append(errs, "DATABASE_WORKER_URL must differ from DATABASE_MAINT_URL in production")
			}
		}
	}

	cashfreePGConfigured := strings.TrimSpace(c.CashfreePGAppID) != "" || strings.TrimSpace(c.CashfreeAppID) != "" ||
		strings.TrimSpace(c.CashfreePGSecretKey) != "" || strings.TrimSpace(c.CashfreeSecretKey) != ""
	if cashfreePGConfigured && !c.FinanceEnabled {
		errs = append(errs, "FINANCE_ENABLED=false cannot be combined with Cashfree PG credentials (refund dispatch and ledger workers would not start)")
	}

	// --- Auth replica & cache mode guard (AUTH-02, C2-AUTH-03) ---
	if c.AuthAPIReplicaCount < 0 {
		errs = append(errs, "AUTH_API_REPLICA_COUNT must be a positive integer")
	} else if isDeployedEnv && c.AuthAPIReplicaCount == 0 {
		errs = append(errs, fmt.Sprintf("AUTH_API_REPLICA_COUNT is required in %s (set to 1 for single-VPS deployment)", c.AppEnv))
	}
	cacheMode := strings.ToLower(strings.TrimSpace(c.AuthCacheMode))
	if cacheMode != "" && cacheMode != "local" && cacheMode != "disabled" {
		errs = append(errs, fmt.Sprintf("AUTH_CACHE_MODE must be 'local' or 'disabled' (got %q)", c.AuthCacheMode))
	} else if isDeployedEnv && cacheMode == "" {
		errs = append(errs, fmt.Sprintf("AUTH_CACHE_MODE is required in %s ('local' for single replica, 'disabled' for multiple replicas)", c.AppEnv))
	}
	if c.AuthAPIReplicaCount > 1 && cacheMode == "local" {
		errs = append(errs, fmt.Sprintf("AUTH_CACHE_MODE=local is disallowed when AUTH_API_REPLICA_COUNT=%d (>1); set AUTH_CACHE_MODE=disabled or run 1 API replica", c.AuthAPIReplicaCount))
	}
	totpKey := strings.TrimSpace(c.TOTPEncryptionKey)
	if isDeployedEnv && totpKey == "" {
		errs = append(errs, fmt.Sprintf("TOTP_ENCRYPTION_KEY is required in %s (must be distinct from REFRESH_GRACE_KEY and other secrets)", c.AppEnv))
	} else if totpKey != "" {
		if len(totpKey) < 32 {
			errs = append(errs, fmt.Sprintf("TOTP_ENCRYPTION_KEY must be at least 32 characters (got %d)", len(totpKey)))
		}
		if strings.HasPrefix(totpKey, "change-me") {
			errs = append(errs, "TOTP_ENCRYPTION_KEY must not use a placeholder value")
		}
		for _, other := range []struct{ name, val string }{
			{"JWT_SECRET", c.JWTSecret},
			{"REFRESH_GRACE_KEY", c.RefreshGraceKey},
			{"OTP_HMAC_SECRET", c.OTPHMACSecret},
			{"MAGIC_LINK_HMAC_SECRET", c.MagicLinkHMACSecret},
			{"AUTH_AUDIT_HMAC_SECRET", c.AuthAuditHMACSecret},
		} {
			if other.val != "" && totpKey == other.val {
				errs = append(errs, fmt.Sprintf("TOTP_ENCRYPTION_KEY must differ from %s", other.name))
			}
		}
	}
	if isDeployedEnv {
		if strings.TrimSpace(c.FirebaseProjectID) == "" {
			errs = append(errs, fmt.Sprintf("FIREBASE_PROJECT_ID is required in %s (for Firebase Auth and App Check verification)", c.AppEnv))
		}
		if strings.EqualFold(strings.TrimSpace(os.Getenv("APP_CHECK_ENABLED")), "false") {
			errs = append(errs, fmt.Sprintf("APP_CHECK_ENABLED=false is disallowed in %s", c.AppEnv))
		}
		if errMsg := validateAllowedAppIDs(c.FirebaseAllowedAppIDsRaw, c.FirebaseAllowedAppIDs, c.AppEnv); errMsg != "" {
			errs = append(errs, errMsg)
		}
		if errMsg := validateAuthAuditSpoolPath(c.AuthAuditSpoolPath, c.AppEnv); errMsg != "" {
			errs = append(errs, errMsg)
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("startup validation failed:\n  - %s", strings.Join(errs, "\n  - "))
	}

	// --- Non-fatal operational warnings (logged by caller) ---
	// L3: sandbox mode with live keys
	// These are returned via WarnStrings() for the caller to log.
	return nil
}

// ValidateWarnings returns non-fatal startup warnings (config smells that are
// not errors but indicate potential misconfiguration).
func (c *Config) ValidateWarnings() []string {
	var warns []string

	cashfreeEnabled := strings.TrimSpace(c.CashfreeAppID) != "" || strings.TrimSpace(c.CashfreeSecretKey) != ""

	// L3: sandbox mode with Cashfree keys active
	if cashfreeEnabled && !strings.EqualFold(c.CashfreeEnv, "production") {
		warns = append(warns, "Cashfree is in sandbox mode (CASHFREE_ENV != production) - payments are not real")
	}

	// OCR and hosted verification methods require Cashfree credentials; Secure QR is local
	if strings.TrimSpace(c.KYCIdentitySecret) != "" && !cashfreeEnabled {
		warns = append(warns, "KYC identity processing is configured but Cashfree credentials are missing - document OCR and hosted verification methods will be unavailable")
	}

	// Admin email unset warning in non-production
	if strings.TrimSpace(c.AdminEmail) == "" {
		warns = append(warns, "ADMIN_EMAIL is not configured -- outbox dead-letter alerts and operator failure notices will only be logged locally")
	}

	// Non-production worker URL fallback warning (ADR-030)
	if c.AppEnv != "production" && strings.TrimSpace(os.Getenv("DATABASE_WORKER_URL")) == "" && c.DatabaseWorkerURL != "" && c.DatabaseWorkerURL == c.DatabaseMaintURL {
		warns = append(warns, "DATABASE_WORKER_URL not set; falling back to DATABASE_MAINT_URL in non-production")
	}

	if c.AppEnv != "production" && strings.TrimSpace(os.Getenv("DATABASE_PLATFORM_OPS_URL")) == "" && c.DatabasePlatformOpsURL != "" && c.DatabasePlatformOpsURL == c.DatabaseURL {
		warns = append(warns, "DATABASE_PLATFORM_OPS_URL not set; platform ops queries will share DATABASE_URL pool via SET LOCAL ROLE pgapp_platform_ops")
	}

	return warns
}

func validateAllowedAppIDs(raw string, parsed []string, appEnv string) string {
	if strings.TrimSpace(raw) != "" {
		parts := strings.Split(raw, ",")
		seen := make(map[string]bool, len(parts))
		for _, p := range parts {
			t := strings.TrimSpace(p)
			if t == "" {
				return fmt.Sprintf("FIREBASE_ALLOWED_APP_IDS must not contain empty entries in %s", appEnv)
			}
			if seen[t] {
				return fmt.Sprintf("FIREBASE_ALLOWED_APP_IDS must not contain duplicate App ID %q in %s", t, appEnv)
			}
			seen[t] = true
		}
		return ""
	}
	if len(parsed) == 0 {
		return fmt.Sprintf("FIREBASE_ALLOWED_APP_IDS is required in %s", appEnv)
	}
	seen := make(map[string]bool, len(parsed))
	for _, p := range parsed {
		t := strings.TrimSpace(p)
		if t == "" {
			return fmt.Sprintf("FIREBASE_ALLOWED_APP_IDS must not contain empty entries in %s", appEnv)
		}
		if seen[t] {
			return fmt.Sprintf("FIREBASE_ALLOWED_APP_IDS must not contain duplicate App ID %q in %s", t, appEnv)
		}
		seen[t] = true
	}
	return ""
}

func validateAuthAuditSpoolPath(raw, appEnv string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return fmt.Sprintf("AUTH_AUDIT_SPOOL_PATH is required in %s (must be an absolute path on persistent storage)", appEnv)
	}
	cleaned := filepath.Clean(p)
	slashPath := filepath.ToSlash(cleaned)
	isAbs := filepath.IsAbs(cleaned) || strings.HasPrefix(slashPath, "/")
	if !isAbs {
		return fmt.Sprintf("AUTH_AUDIT_SPOOL_PATH must be an absolute path in %s (got %q)", appEnv, p)
	}
	ephemeralRoots := []string{"/tmp", "/var/tmp", "/dev/shm"}
	if tmpDir := strings.TrimSpace(os.TempDir()); tmpDir != "" {
		ephemeralRoots = append(ephemeralRoots, filepath.Clean(tmpDir))
	}
	for _, root := range ephemeralRoots {
		rootSlash := strings.TrimRight(filepath.ToSlash(filepath.Clean(root)), "/")
		if rootSlash == "" {
			continue
		}
		if strings.EqualFold(slashPath, rootSlash) || strings.HasPrefix(strings.ToLower(slashPath), strings.ToLower(rootSlash)+"/") {
			return fmt.Sprintf("AUTH_AUDIT_SPOOL_PATH must use persistent storage in %s and must not be under temporary/ephemeral directory %q", appEnv, root)
		}
	}
	return ""
}
