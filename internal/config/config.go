package config

import (
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	DatabaseURL                  string
	DatabaseMaintURL             string
	DatabaseWorkerURL            string
	DatabasePlatformOpsURL       string
	PGEnvExpectedHost            string
	PGEnvExpectedDB              string
	PGEnvExpectedAppUser         string
	PGEnvExpectedMaintUser       string
	PGEnvExpectedWorkerUser      string
	PGEnvExpectedPlatformOpsUser string
	PGEnvRequireTLS              bool
	PGEnvRequireTLSSet           bool
	PGEnvLocalOnlyBypass         bool
	DBAllowLegacyDirectRoleURLs  bool
	AppEnvSet                    bool
	JWTSecret                    string
	RefreshGraceKey              string
	TOTPEncryptionKey            string
	OTPHMACSecret                string
	MagicLinkHMACSecret          string
	AuthAuditHMACSecret          string
	AuthAuditSpoolPath           string
	MagicLinkBaseURL             string
	SMTPHost                     string
	SMTPPort                     string
	SMTPUsername                 string
	SMTPPassword                 string
	SMTPFrom                     string
	VAPIDPublicKey               string
	VAPIDPrivateKey              string
	VAPIDSubject                 string
	HTTPAddr                     string
	AppEnv                       string
	CORSAllowedOrigins           []string
	FrontendURL                  string
	FirebaseProjectID            string
	FirebaseCredentials          string
	FirebaseAllowedAppIDsRaw     string
	FirebaseAllowedAppIDs        []string
	AppCheckEnabled              bool
	CashfreeAppID                string // Deprecated: alias for CashfreePGAppID
	CashfreeSecretKey            string // Deprecated: alias for CashfreePGSecretKey
	CashfreePGAppID              string
	CashfreePGSecretKey          string
	CashfreeKYCAppID             string
	CashfreeKYCSecretKey         string
	CashfreeKYCAuthMode          string // "ip" (default) | "signature"
	CashfreeKYCPublicKeyPEM      string // PEM-encoded RSA public key for KYC signature auth
	CashfreeKYCWebhookSecret     string
	CashfreeKYCWebhookSecrets    map[string]string
	CashfreeEnv                  string
	CashfreeRefundSpeed          string // "STANDARD" (default) | "INSTANT"
	CashfreeWebhookSecret        string
	CashfreePGWebhookSecrets     map[string]string
	CashfreeWebhookSecrets       map[string]string
	WebhookTimestampToleranceSec int
	OrderExpiryDuration          time.Duration
	OrderPollerBufferDuration    time.Duration
	WebhookAPIVersion            string
	AadhaarQRPublicKeyPEM        string
	KYCIdentitySecret            string
	// KYCIdentitySecrets holds versioned HMAC-SHA256 keys for identity_hash rotation
	// (version number -> secret string). Populated from KYC_IDENTITY_SECRETS env var,
	// format identical to PAYOUT_ENCRYPTION_KEYS: "1:secret-v1,2:secret-v2,...".
	// When set, the highest version is the active key; the service must verify against
	// any version still stored on a row (via hash_key_version). The legacy
	// KYCIdentitySecret (single key, version 1) is used as a fallback when this map
	// is empty, so existing deployments are unaffected.
	KYCIdentitySecrets map[int16]string
	// KYCDocCryptoKey is the hex-encoded 32-byte AES-256 key used to encrypt
	// Aadhaar document bytes (document_bytes, attested_photo_bytes) at rest.
	// Set via KYC_DOC_CRYPTO_KEY. Empty = encryption disabled (dev/CI safe).
	KYCDocCryptoKey string
	// KYCDocCryptoKeyVersion selects the active version byte tagged on newly encrypted
	// KYC documents (default: 1). Set via KYC_DOC_CRYPTO_KEY_VERSION (1..255).
	KYCDocCryptoKeyVersion byte
	// KYCDocCryptoKeys holds versioned keys for document decryption during rotation (version -> 32-byte key).
	// Format: "1:hexkey1,2:hexkey2".
	KYCDocCryptoKeys                            map[byte][]byte
	KYCVerificationValidityDays                 int
	FeatureKYCDigiLocker                        bool
	FeatureMinorOnboarding                      bool
	CashfreeKYCDigiLockerVerifyAccountPreflight bool
	RefundWindowDays                            int
	CashfreePayoutClientID                      string
	CashfreePayoutClientSecret                  string
	CashfreePayoutAPIVersion                    string
	CashfreePayoutFundsourceID                  string
	CashfreePayoutWebhookSecret                 string
	CashfreePayoutWebhookSecrets                map[string]string
	CashfreePayoutEnv                           string
	CashfreePayoutDispatchEnabled               bool
	CashfreePayoutAutoDispatchEnabled           bool
	CashfreePayoutAuthMode                      string // "signature" | "ip"
	CashfreePayoutPublicKeyPEM                  string // PEM-encoded RSA public key or X.509 certificate for 2FA signature
	CashfreePayoutBatchMaxItems                 int    // Internal safety cap for payout batch items (default 1000 sandbox, 5000 production)
	FinanceEnabled                              bool
	IntelligenceEnabled                         bool
	AdminEmail                                  string
	AdminPhone                                  string
	TrustedProxies                              []string
	// PayoutExportChecksumSecret signs the HMAC on CSV payout batch exports.
	// Must be set independently via PAYOUT_CHECKSUM_SECRET or CF_PAYOUT_EXPORT_SECRET.
	// In production this field is required; the server refuses to start without it (REQ-SEC-008).
	PayoutExportChecksumSecret string
	// PayoutApprovalActiveKID designates the active key ID used for signing immutable payout approval snapshots.
	PayoutApprovalActiveKID string
	// PayoutApprovalSecret is the HMAC-SHA256 secret dedicated to signing immutable payout approval snapshots.
	PayoutApprovalSecret string
	// PayoutApprovalKeys holds versioned approval signing keys for rotation (version -> secret).
	PayoutApprovalKeys map[string]string
	// PayoutEncryptionSecret is dedicated to encrypting sensitive beneficiary bank details.
	// In production, must be independently set and must not fall back to JWTSecret.
	PayoutEncryptionSecret string
	// PayoutEncryptionKeys holds versioned keys for rotation (version -> secret).
	PayoutEncryptionKeys map[byte]string
	// CashfreePGBaseURL optionally overrides the gateway endpoint in non-production environments.
	CashfreePGBaseURL string
	// CashfreePGNotifyURL optionally sets order_meta.notify_url on Create Order requests.
	CashfreePGNotifyURL string
	// MetricsSecret protects /metrics via X-Metrics-Token header.
	MetricsSecret string
	// WebhookSecretSource indicates the source of CashfreeWebhookSecret ("pg_secret_key" or "override").
	WebhookSecretSource string
	// SingleOwnerRefundThresholdPaise sets the account-level threshold below which a single owner can authorize refunds with step-up auth.
	SingleOwnerRefundThresholdPaise *int64
	// WhatsApp Cloud API configuration
	WhatsAppBaseURL       string
	WhatsAppPhoneNumberID string
	WhatsAppAccessToken   string
	AuthAPIReplicaCount   int
	AuthCacheMode         string // "local" | "disabled"
}

func Load() (*Config, error) {
	rawAppEnv, appEnvSet := os.LookupEnv("APP_ENV")
	rawAppEnv = strings.ToLower(strings.TrimSpace(rawAppEnv))
	appEnv := rawAppEnv
	if appEnv == "" {
		appEnvSet = false
		appEnv = "development"
	}
	cfg := &Config{
		AdminEmail:                        envFirst("ADMIN_EMAIL", "ALERT_EMAIL", "SMTP_FROM"),
		AdminPhone:                        envFirst("ADMIN_PHONE", "ALERT_PHONE"),
		DatabaseURL:                       os.Getenv("DATABASE_URL"),
		DatabaseMaintURL:                  resolveScopedDBURL(appEnv, "DATABASE_MAINT_URL", "DATABASE_URL"),
		DatabaseWorkerURL:                 resolveScopedDBURL(appEnv, "DATABASE_WORKER_URL", "DATABASE_MAINT_URL", "DATABASE_URL"),
		DatabasePlatformOpsURL:            resolvePlatformOpsURL(appEnv),
		PGEnvExpectedHost:                 strings.TrimSpace(os.Getenv("PG_ENV_EXPECTED_HOST")),
		PGEnvExpectedDB:                   strings.TrimSpace(os.Getenv("PG_ENV_EXPECTED_DB")),
		PGEnvExpectedAppUser:              envFirst("PG_ENV_EXPECTED_APP_USER", "PG_ENV_EXPECTED_USER"),
		PGEnvExpectedMaintUser:            strings.TrimSpace(os.Getenv("PG_ENV_EXPECTED_MAINT_USER")),
		PGEnvExpectedWorkerUser:           strings.TrimSpace(os.Getenv("PG_ENV_EXPECTED_WORKER_USER")),
		PGEnvExpectedPlatformOpsUser:      strings.TrimSpace(os.Getenv("PG_ENV_EXPECTED_PLATFORM_OPS_USER")),
		PGEnvRequireTLS:                   envBoolDefaultFalse("PG_ENV_REQUIRE_TLS"),
		PGEnvRequireTLSSet:                strings.TrimSpace(os.Getenv("PG_ENV_REQUIRE_TLS")) != "",
		PGEnvLocalOnlyBypass:              envBoolDefaultFalse("PG_ENV_LOCAL_ONLY_BYPASS"),
		DBAllowLegacyDirectRoleURLs:       envBoolDefaultFalse("DB_ALLOW_LEGACY_DIRECT_ROLE_URLS"),
		AppEnvSet:                         appEnvSet,
		JWTSecret:                         os.Getenv("JWT_SECRET"),
		RefreshGraceKey:                   os.Getenv("REFRESH_GRACE_KEY"),
		TOTPEncryptionKey:                 os.Getenv("TOTP_ENCRYPTION_KEY"),
		OTPHMACSecret:                     os.Getenv("OTP_HMAC_SECRET"),
		MagicLinkHMACSecret:               os.Getenv("MAGIC_LINK_HMAC_SECRET"),
		AuthAuditHMACSecret:               os.Getenv("AUTH_AUDIT_HMAC_SECRET"),
		AuthAuditSpoolPath:                os.Getenv("AUTH_AUDIT_SPOOL_PATH"),
		MagicLinkBaseURL:                  os.Getenv("MAGIC_LINK_BASE_URL"),
		SMTPHost:                          os.Getenv("SMTP_HOST"),
		SMTPPort:                          envOr("SMTP_PORT", "587"),
		SMTPUsername:                      os.Getenv("SMTP_USERNAME"),
		SMTPPassword:                      os.Getenv("SMTP_PASSWORD"),
		SMTPFrom:                          os.Getenv("SMTP_FROM"),
		VAPIDPublicKey:                    os.Getenv("VAPID_PUBLIC_KEY"),
		VAPIDPrivateKey:                   os.Getenv("VAPID_PRIVATE_KEY"),
		VAPIDSubject:                      os.Getenv("VAPID_SUBJECT"),
		HTTPAddr:                          resolveHTTPAddr(),
		AppEnv:                            appEnv,
		CORSAllowedOrigins:                splitOrigins(os.Getenv("CORS_ALLOWED_ORIGINS")),
		TrustedProxies:                    splitOrigins(os.Getenv("TRUSTED_PROXIES")),
		FrontendURL:                       envFirst("PUBLIC_APP_URL", "FRONTEND_URL"),
		FirebaseProjectID:                 os.Getenv("FIREBASE_PROJECT_ID"),
		FirebaseCredentials:               envFirst("FIREBASE_CREDENTIALS_FILE", "GOOGLE_APPLICATION_CREDENTIALS"),
		FirebaseAllowedAppIDsRaw:          os.Getenv("FIREBASE_ALLOWED_APP_IDS"),
		FirebaseAllowedAppIDs:             splitOrigins(os.Getenv("FIREBASE_ALLOWED_APP_IDS")),
		AppCheckEnabled:                   envBoolDefaultFalse("APP_CHECK_ENABLED"),
		CashfreePGAppID:                   envFirst("CASHFREE_PG_APP_ID", "CASHFREE_APP_ID"),
		CashfreePGSecretKey:               envFirst("CASHFREE_PG_SECRET_KEY", "CASHFREE_SECRET_KEY"),
		CashfreeKYCAppID:                  os.Getenv("CASHFREE_KYC_APP_ID"),
		CashfreeKYCSecretKey:              os.Getenv("CASHFREE_KYC_SECRET_KEY"),
		CashfreeKYCAuthMode:               strings.ToLower(strings.TrimSpace(envOr("CASHFREE_KYC_AUTH_MODE", "ip"))),
		CashfreeKYCPublicKeyPEM:           loadKYCPublicKeyPEM(),
		CashfreeKYCWebhookSecret:          envFirst("CASHFREE_KYC_WEBHOOK_SECRET", "CF_KYC_WEBHOOK_SECRET"),
		CashfreeEnv:                       envOr("CASHFREE_ENV", "sandbox"),
		CashfreeRefundSpeed:               envOr("CASHFREE_REFUND_SPEED", "STANDARD"),
		CashfreeWebhookSecret:             envFirst("CASHFREE_PG_WEBHOOK_SECRET", "CASHFREE_WEBHOOK_SECRET"),
		CashfreePayoutClientID:            os.Getenv("CF_PAYOUT_CLIENT_ID"),
		CashfreePayoutClientSecret:        os.Getenv("CF_PAYOUT_CLIENT_SECRET"),
		CashfreePayoutAPIVersion:          envOr("CF_PAYOUT_API_VERSION", "2024-01-01"),
		CashfreePayoutFundsourceID:        os.Getenv("CF_PAYOUT_FUNDSOURCE_ID"),
		CashfreePayoutWebhookSecret:       os.Getenv("CF_PAYOUT_WEBHOOK_SECRET"),
		CashfreePayoutEnv:                 envOr("CF_PAYOUT_ENV", "sandbox"),
		CashfreePayoutDispatchEnabled:     envBoolDefaultFalse("CF_PAYOUT_DISPATCH_ENABLED") || envBoolDefaultFalse("CF_PAYOUT_AUTO_DISPATCH_ENABLED"),
		CashfreePayoutAutoDispatchEnabled: envBoolDefaultFalse("CF_PAYOUT_AUTO_DISPATCH_ENABLED"),
		CashfreePayoutAuthMode:            strings.ToLower(strings.TrimSpace(os.Getenv("CF_PAYOUT_AUTH_MODE"))),
		CashfreePayoutPublicKeyPEM:        loadPayoutPublicKeyPEM(),
		WebhookTimestampToleranceSec:      envIntOr("WEBHOOK_TIMESTAMP_TOLERANCE_SEC", 300),
		OrderExpiryDuration:               envDurationOr("ORDER_EXPIRY_DURATION", 30*time.Minute),
		OrderPollerBufferDuration:         envDurationOr("ORDER_POLLER_BUFFER_DURATION", 2*time.Hour),
		WebhookAPIVersion:                 envOr("CASHFREE_API_VERSION", "2026-01-01"),
		AadhaarQRPublicKeyPEM:             os.Getenv("AADHAAR_QR_PUBLIC_KEY_PEM"),
		KYCIdentitySecret:                 os.Getenv("KYC_IDENTITY_SECRET"),
		KYCDocCryptoKey:                   strings.TrimSpace(os.Getenv("KYC_DOC_CRYPTO_KEY")),
		KYCVerificationValidityDays:       envIntOr("KYC_VERIFICATION_VALIDITY_DAYS", 0),
		FeatureKYCDigiLocker:              envBoolDefaultTrue("FEATURE_KYC_DIGILOCKER"),
		FeatureMinorOnboarding:            envBoolDefaultFalse("FEATURE_MINOR_ONBOARDING"),
		CashfreeKYCDigiLockerVerifyAccountPreflight: envBoolDefaultFalse("CASHFREE_KYC_DIGILOCKER_VERIFY_ACCOUNT_PREFLIGHT"),
		RefundWindowDays:           envIntOr("REFUND_WINDOW_DAYS", 120),
		FinanceEnabled:             envBoolDefaultTrue("FINANCE_ENABLED"),
		IntelligenceEnabled:        envBoolDefaultTrue("INTELLIGENCE_ENABLED"),
		PayoutExportChecksumSecret: envFirst("PAYOUT_CHECKSUM_SECRET", "CF_PAYOUT_EXPORT_SECRET"),
		PayoutApprovalActiveKID:    envFirst("PAYOUT_APPROVAL_ACTIVE_KID", "CF_PAYOUT_APPROVAL_ACTIVE_KID"),
		PayoutApprovalSecret:       envFirst("PAYOUT_APPROVAL_SECRET", "CF_PAYOUT_APPROVAL_SECRET"),
		PayoutEncryptionSecret:     envFirst("PAYOUT_ENCRYPTION_SECRET", "PAYOUT_ENCRYPTION_KEY"),
		CashfreePGBaseURL:          strings.TrimSpace(os.Getenv("CASHFREE_PG_BASE_URL")),
		CashfreePGNotifyURL:        strings.TrimSpace(os.Getenv("CASHFREE_PG_NOTIFY_URL")),
		MetricsSecret:              strings.TrimSpace(os.Getenv("METRICS_SECRET")),
		WhatsAppBaseURL:            strings.TrimSpace(os.Getenv("WHATSAPP_BASE_URL")),
		WhatsAppPhoneNumberID:      strings.TrimSpace(os.Getenv("WHATSAPP_PHONE_NUMBER_ID")),
		WhatsAppAccessToken:        strings.TrimSpace(os.Getenv("WHATSAPP_ACCESS_TOKEN")),
		AuthAPIReplicaCount:        loadAuthAPIReplicaCount(),
		AuthCacheMode:              loadAuthCacheMode(),
	}
	if keysStr := os.Getenv("PAYOUT_ENCRYPTION_KEYS"); keysStr != "" {
		parsed, err := parseVersionedKeysStrict(keysStr)
		if err != nil {
			return nil, fmt.Errorf("PAYOUT_ENCRYPTION_KEYS: %w", err)
		}
		cfg.PayoutEncryptionKeys = parsed
	}
	if keysStr := os.Getenv("PAYOUT_APPROVAL_KEYS"); keysStr != "" {
		parsed, err := parseVersionedApprovalKeysStrict(keysStr)
		if err != nil {
			return nil, fmt.Errorf("PAYOUT_APPROVAL_KEYS: %w", err)
		}
		cfg.PayoutApprovalKeys = parsed
	}
	if kycSecStr := strings.TrimSpace(os.Getenv("CASHFREE_KYC_WEBHOOK_SECRETS")); kycSecStr != "" {
		if strings.TrimSpace(cfg.CashfreeKYCWebhookSecret) != "" {
			return nil, fmt.Errorf("CASHFREE_KYC_WEBHOOK_SECRET and CASHFREE_KYC_WEBHOOK_SECRETS cannot both be set; choose single or versioned mode")
		}
		parsed, err := parseKYCWebhookSecretsStrict(kycSecStr, 2)
		if err != nil {
			return nil, fmt.Errorf("CASHFREE_KYC_WEBHOOK_SECRETS: %w", err)
		}
		cfg.CashfreeKYCWebhookSecrets = parsed
	}
	if cfg.PayoutApprovalActiveKID == "" {
		cfg.PayoutApprovalActiveKID = "v1"
	}
	if cfg.PayoutApprovalKeys == nil {
		cfg.PayoutApprovalKeys = make(map[string]string)
	}
	if sec := strings.TrimSpace(cfg.PayoutApprovalSecret); sec != "" {
		if existing, ok := cfg.PayoutApprovalKeys["v1"]; ok && existing != sec {
			return nil, fmt.Errorf("conflicting payout approval configuration: PAYOUT_APPROVAL_SECRET does not match PAYOUT_APPROVAL_KEYS[v1]")
		}
		if _, ok := cfg.PayoutApprovalKeys["v1"]; !ok {
			cfg.PayoutApprovalKeys["v1"] = sec
		}
	}
	if secretsStr := os.Getenv("CF_PAYOUT_WEBHOOK_SECRETS"); secretsStr != "" {
		parsed, err := parseVersionedApprovalKeysStrict(secretsStr)
		if err != nil {
			return nil, fmt.Errorf("CF_PAYOUT_WEBHOOK_SECRETS: %w", err)
		}
		cfg.CashfreePayoutWebhookSecrets = parsed
	}
	if secretsStr := envFirst("CASHFREE_PG_WEBHOOK_SECRETS", "CASHFREE_WEBHOOK_SECRETS"); secretsStr != "" {
		parsed, err := parseVersionedApprovalKeysStrict(secretsStr)
		if err != nil {
			return nil, fmt.Errorf("CASHFREE_PG_WEBHOOK_SECRETS: %w", err)
		}
		cfg.CashfreePGWebhookSecrets = parsed
		cfg.CashfreeWebhookSecrets = cfg.CashfreePGWebhookSecrets
	}
	if keysStr := os.Getenv("KYC_IDENTITY_SECRETS"); keysStr != "" {
		parsed, err := parseVersionedSecrets16(keysStr)
		if err != nil {
			return nil, fmt.Errorf("KYC_IDENTITY_SECRETS: %w", err)
		}
		cfg.KYCIdentitySecrets = parsed
	}
	cfg.KYCDocCryptoKeyVersion = 1
	if verStr := strings.TrimSpace(os.Getenv("KYC_DOC_CRYPTO_KEY_VERSION")); verStr != "" {
		v, err := strconv.Atoi(verStr)
		if err != nil || v < 1 || v > 255 {
			return nil, fmt.Errorf("KYC_DOC_CRYPTO_KEY_VERSION must be an integer between 1 and 255, got %q", verStr)
		}
		cfg.KYCDocCryptoKeyVersion = byte(v)
	}
	if keysStr := os.Getenv("KYC_DOC_CRYPTO_KEYS"); keysStr != "" {
		parsed, err := parseVersionedHexKeys(keysStr)
		if err != nil {
			return nil, fmt.Errorf("KYC_DOC_CRYPTO_KEYS: %w", err)
		}
		cfg.KYCDocCryptoKeys = parsed
	}
	cfg.CashfreeAppID = cfg.CashfreePGAppID
	cfg.CashfreeSecretKey = cfg.CashfreePGSecretKey
	if rawMax := strings.TrimSpace(os.Getenv("CF_PAYOUT_BATCH_MAX_ITEMS")); rawMax != "" {
		n, err := strconv.Atoi(rawMax)
		if err != nil || n < 1 || n > 10000 {
			return nil, fmt.Errorf("CF_PAYOUT_BATCH_MAX_ITEMS must be an integer between 1 and 10000, got %q", rawMax)
		}
		cfg.CashfreePayoutBatchMaxItems = n
	} else if strings.EqualFold(cfg.CashfreePayoutEnv, "production") {
		cfg.CashfreePayoutBatchMaxItems = 5000
	} else {
		cfg.CashfreePayoutBatchMaxItems = 1000
	}
	if cfg.CashfreeWebhookSecret != "" {
		cfg.WebhookSecretSource = "override"
	} else if cfg.CashfreePGSecretKey != "" {
		cfg.CashfreeWebhookSecret = cfg.CashfreePGSecretKey
		cfg.WebhookSecretSource = "pg_secret_key"
	}
	if threshStr := strings.TrimSpace(os.Getenv("REFUND_SINGLE_OWNER_THRESHOLD_PAISE")); threshStr != "" {
		if val, err := strconv.ParseInt(threshStr, 10, 64); err == nil && val >= 0 {
			cfg.SingleOwnerRefundThresholdPaise = &val
		}
	}
	if cfg.DatabaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}
	if cfg.JWTSecret == "" {
		return nil, fmt.Errorf("JWT_SECRET is required")
	}
	if cfg.OTPHMACSecret == "" {
		return nil, fmt.Errorf("OTP_HMAC_SECRET is required")
	}
	if cfg.MagicLinkHMACSecret == "" {
		return nil, fmt.Errorf("MAGIC_LINK_HMAC_SECRET is required")
	}
	if cfg.AppEnv == "production" {
		if cfg.FirebaseProjectID == "" {
			return nil, fmt.Errorf("FIREBASE_PROJECT_ID is required in production")
		}
		if strings.TrimSpace(cfg.PayoutEncryptionSecret) == "" {
			return nil, fmt.Errorf("PAYOUT_ENCRYPTION_SECRET is required in production (must not reuse JWT_SECRET)")
		}
		// REQ-SEC-008: checksum secret must be independently keyed -- never fall through to JWTSecret.
		if strings.TrimSpace(cfg.PayoutExportChecksumSecret) == "" {
			return nil, fmt.Errorf("PAYOUT_CHECKSUM_SECRET is required in production (set PAYOUT_CHECKSUM_SECRET or CF_PAYOUT_EXPORT_SECRET)")
		}
		// Step-up OTP (payout_approval) is email-only by architectural contract
		// (docs/specs/auth-frontend-backend-contract.md §1.2). Without SMTP,
		// auth.Service silently falls back to mailer.NoopMailer, which reports
		// success while sending nothing. Fail at boot, not at an owner's
		// payout-approval request.
		if strings.TrimSpace(cfg.SMTPHost) == "" {
			return nil, fmt.Errorf("SMTP_HOST is required in production for payout step-up OTP delivery")
		}
		// TRUSTED_PROXIES must be set in production. cloudflared connects from
		// 127.0.0.1; without a trusted-proxy list c.ClientIP() returns 127.0.0.1
		// for every request, collapsing all users into one IP rate-limit bucket
		// and recording 127.0.0.1 in every audit and consent log.
		if len(cfg.TrustedProxies) == 0 {
			return nil, fmt.Errorf("TRUSTED_PROXIES must be set in production (set to the cloudflared/load-balancer IP or CIDR, e.g. '127.0.0.1')")
		}
	}
	requireAuditHMAC := cfg.AppEnv == "production" || cfg.AppEnv == "staging"
	if requireAuditHMAC {
		if len(cfg.JWTSecret) < 32 {
			return nil, fmt.Errorf("JWT_SECRET must be at least 32 bytes in %s", cfg.AppEnv)
		}
		graceKey := strings.TrimSpace(cfg.RefreshGraceKey)
		if len(graceKey) < 32 {
			return nil, fmt.Errorf("REFRESH_GRACE_KEY is required in %s and must be at least 32 bytes", cfg.AppEnv)
		}
		if cfg.RefreshGraceKey == cfg.JWTSecret {
			return nil, fmt.Errorf("REFRESH_GRACE_KEY must be independent and must not reuse JWT_SECRET")
		}
		auditSec := strings.TrimSpace(cfg.AuthAuditHMACSecret)
		if len(auditSec) < 32 {
			return nil, fmt.Errorf("AUTH_AUDIT_HMAC_SECRET is required in %s and must be at least 32 bytes", cfg.AppEnv)
		}
		lowerAudit := strings.ToLower(auditSec)
		for _, placeholder := range []string{"changeme", "placeholder", "replace-me", "dev-secret", "test-secret"} {
			if strings.Contains(lowerAudit, placeholder) {
				return nil, fmt.Errorf("AUTH_AUDIT_HMAC_SECRET must not be a placeholder value in %s", cfg.AppEnv)
			}
		}
		if auditSec == cfg.JWTSecret || auditSec == cfg.OTPHMACSecret || auditSec == cfg.MagicLinkHMACSecret {
			return nil, fmt.Errorf("AUTH_AUDIT_HMAC_SECRET must be independent and must not reuse JWT_SECRET, OTP_HMAC_SECRET, or MAGIC_LINK_HMAC_SECRET")
		}
	} else if cfg.RefreshGraceKey != "" {
		if cfg.RefreshGraceKey == cfg.JWTSecret {
			return nil, fmt.Errorf("REFRESH_GRACE_KEY must be independent and must not reuse JWT_SECRET")
		}
		if len(strings.TrimSpace(cfg.RefreshGraceKey)) < 32 {
			return nil, fmt.Errorf("REFRESH_GRACE_KEY must be at least 32 bytes when configured")
		}
	}
	requireApprovalKeys := cfg.AppEnv == "production" ||
		(cfg.AppEnv == "staging" && (cfg.CashfreePayoutDispatchEnabled || cfg.CashfreePayoutAutoDispatchEnabled))
	if requireApprovalKeys && len(cfg.PayoutApprovalKeys) == 0 {
		return nil, fmt.Errorf("PAYOUT_APPROVAL_SECRET or PAYOUT_APPROVAL_KEYS is required in %s when payout dispatch is enabled (must not reuse JWT_SECRET)", cfg.AppEnv)
	}
	if len(cfg.PayoutApprovalKeys) > 0 {
		activeSec, ok := cfg.PayoutApprovalKeys[cfg.PayoutApprovalActiveKID]
		if !ok || strings.TrimSpace(activeSec) == "" {
			return nil, fmt.Errorf("PAYOUT_APPROVAL_ACTIVE_KID %q not found in PAYOUT_APPROVAL_KEYS", cfg.PayoutApprovalActiveKID)
		}
		for kid, sec := range cfg.PayoutApprovalKeys {
			if len(sec) < 32 {
				return nil, fmt.Errorf("payout approval key %q must be at least 32 bytes (got %d)", kid, len(sec))
			}
		}
	}
	for _, proxy := range cfg.TrustedProxies {
		trimmed := strings.TrimSpace(proxy)
		if trimmed == "" {
			continue
		}
		if net.ParseIP(trimmed) == nil {
			if _, _, err := net.ParseCIDR(trimmed); err != nil {
				return nil, fmt.Errorf("invalid TRUSTED_PROXIES entry %q: must be a valid IP address or CIDR block", proxy)
			}
		}
	}
	cfAppID := strings.TrimSpace(cfg.CashfreePGAppID)
	if cfAppID == "" {
		cfAppID = strings.TrimSpace(cfg.CashfreeAppID)
	}
	cfSecret := strings.TrimSpace(cfg.CashfreePGSecretKey)
	if cfSecret == "" {
		cfSecret = strings.TrimSpace(cfg.CashfreeSecretKey)
	}
	if (cfAppID != "" || cfSecret != "") && strings.TrimSpace(cfg.CashfreeWebhookSecret) == "" {
		return nil, fmt.Errorf("CASHFREE_PG_SECRET_KEY is required whenever Cashfree PG is enabled (any environment)")
	}
	if cfg.AppEnv == "production" && (cfAppID != "" || cfSecret != "") {
		if err := validateProductionFrontendURL(cfg.FrontendURL); err != nil {
			return nil, err
		}
	}
	if cfg.WebhookTimestampToleranceSec <= 0 {
		return nil, fmt.Errorf("WEBHOOK_TIMESTAMP_TOLERANCE_SEC must be greater than 0 (got %d)", cfg.WebhookTimestampToleranceSec)
	}
	if cfg.RefundWindowDays < 1 || cfg.RefundWindowDays > 120 {
		return nil, fmt.Errorf("REFUND_WINDOW_DAYS must be between 1 and 120 (got %d)", cfg.RefundWindowDays)
	}
	if cfg.CashfreePGBaseURL != "" {
		if strings.EqualFold(strings.TrimSpace(cfg.AppEnv), "production") ||
			strings.EqualFold(strings.TrimSpace(cfg.CashfreeEnv), "production") {
			return nil, fmt.Errorf("CASHFREE_PG_BASE_URL override is prohibited in production")
		}
		parsed, err := url.Parse(cfg.CashfreePGBaseURL)
		if err != nil {
			return nil, fmt.Errorf("invalid CASHFREE_PG_BASE_URL: %w", err)
		}
		if parsed.Scheme != "http" {
			return nil, fmt.Errorf("CASHFREE_PG_BASE_URL scheme must be http (got %q)", parsed.Scheme)
		}
		hostname := parsed.Hostname()
		if hostname == "" {
			return nil, fmt.Errorf("CASHFREE_PG_BASE_URL must specify a host")
		}
		if !isLoopbackHost(hostname) {
			return nil, fmt.Errorf("CASHFREE_PG_BASE_URL must target a loopback host (got %q)", hostname)
		}
	}
	return cfg, nil
}

func parseVersionedKeysStrict(s string) (map[byte]string, error) {
	out := make(map[byte]string)
	for i, raw := range strings.Split(s, ",") {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			return nil, fmt.Errorf("entry %d is empty", i+1)
		}
		parts := strings.SplitN(entry, ":", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("entry %d must be version:secret", i+1)
		}
		verStr := strings.TrimSpace(parts[0])
		secret := parts[1]
		ver, err := strconv.Atoi(verStr)
		if err != nil || ver < 0 || ver > 255 {
			return nil, fmt.Errorf("entry %d has invalid version %q (expected 0-255)", i+1, verStr)
		}
		if strings.TrimSpace(secret) == "" {
			return nil, fmt.Errorf("entry %d has empty secret", i+1)
		}
		if _, dup := out[byte(ver)]; dup {
			return nil, fmt.Errorf("duplicate key version %d", ver)
		}
		out[byte(ver)] = secret
	}
	return out, nil
}

func parseVersionedKeys(s string) map[byte]string {
	out, err := parseVersionedKeysStrict(s)
	if err != nil {
		return map[byte]string{}
	}
	return out
}

// parseVersionedSecrets16 parses a comma-separated "version:secret" string into a
// map[int16]string. The key type is int16 to match the hash_key_version column in
// kyc_verification and the hashKeyVersion parameters throughout the KYC repo and
// service layers. Valid version range: 1-32767 (int16 max; version 0 is reserved).
// Returns an error on malformed entries, out-of-range versions, or duplicate versions.
func parseVersionedSecrets16(s string) (map[int16]string, error) {
	out := make(map[int16]string)
	if strings.TrimSpace(s) == "" {
		return out, nil
	}
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		parts := strings.SplitN(p, ":", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("malformed entry %q: expected 'version:secret'", p)
		}
		ver, err := strconv.ParseInt(parts[0], 10, 16)
		if err != nil || ver < 1 || ver > 32767 {
			return nil, fmt.Errorf("invalid version %q in %q: must be between 1 and 32767", parts[0], p)
		}
		ver16 := int16(ver)
		if _, exists := out[ver16]; exists {
			return nil, fmt.Errorf("duplicate secret version %d", ver)
		}
		out[ver16] = parts[1]
	}
	return out, nil
}

func parseVersionedHexKeys(s string) (map[byte][]byte, error) {
	out := make(map[byte][]byte)
	if strings.TrimSpace(s) == "" {
		return out, nil
	}
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		parts := strings.SplitN(p, ":", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("malformed entry %q: expected 'version:hexkey'", p)
		}
		ver, err := strconv.Atoi(parts[0])
		if err != nil || ver < 1 || ver > 255 {
			return nil, fmt.Errorf("invalid version %q in %q: must be between 1 and 255", parts[0], p)
		}
		keyByte := byte(ver)
		if _, exists := out[keyByte]; exists {
			return nil, fmt.Errorf("duplicate key version %d", ver)
		}
		hexStr := strings.TrimSpace(parts[1])
		decoded, decErr := hex.DecodeString(hexStr)
		if decErr != nil {
			return nil, fmt.Errorf("invalid hex in %q: %w", p, decErr)
		}
		if len(decoded) != 32 {
			return nil, fmt.Errorf("invalid key length in %q: got %d bytes, want 32", p, len(decoded))
		}
		out[keyByte] = decoded
	}
	return out, nil
}

func parseVersionedApprovalKeysStrict(s string) (map[string]string, error) {
	out := make(map[string]string)
	for _, p := range strings.Split(s, ",") {
		entry := strings.TrimSpace(p)
		if entry == "" {
			return nil, fmt.Errorf("malformed versioned key entry: empty segment")
		}
		parts := strings.SplitN(entry, ":", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("malformed versioned key entry %q (expected key_id:secret)", entry)
		}
		k := strings.TrimSpace(parts[0])
		v := strings.TrimSpace(parts[1])
		if k == "" || v == "" {
			return nil, fmt.Errorf("malformed versioned key entry %q (empty key_id or secret)", entry)
		}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("duplicate key_id %q in versioned keys", k)
		}
		out[k] = v
	}
	return out, nil
}

func parseKYCWebhookSecretsStrict(s string, maxKeys int) (map[string]string, error) {
	out := make(map[string]string)
	for idx, p := range strings.Split(s, ",") {
		entry := strings.TrimSpace(p)
		if entry == "" {
			return nil, fmt.Errorf("malformed entry at position %d: empty segment", idx+1)
		}
		parts := strings.SplitN(entry, ":", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("malformed entry at position %d (expected key_id:secret)", idx+1)
		}
		k := strings.TrimSpace(parts[0])
		v := strings.TrimSpace(parts[1])
		if k == "" || v == "" {
			return nil, fmt.Errorf("malformed entry at position %d (empty key_id or secret)", idx+1)
		}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("duplicate key_id %q in versioned kyc webhook secrets", k)
		}
		out[k] = v
		if maxKeys > 0 && len(out) > maxKeys {
			return nil, fmt.Errorf("too many active kyc webhook secrets (max %d)", maxKeys)
		}
	}
	return out, nil
}

func envBoolDefaultTrue(k string) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(k)))
	if v == "" {
		return true
	}
	return v != "0" && v != "false" && v != "no"
}

func envBoolDefaultFalse(k string) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(k)))
	if v == "" {
		return false
	}
	return v == "1" || v == "true" || v == "yes"
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func splitOrigins(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	for _, o := range strings.Split(raw, ",") {
		o = strings.TrimSpace(o)
		if o != "" {
			out = append(out, o)
		}
	}
	return out
}

func MustInt(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

func envFirst(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func envIntOr(k string, def int) int {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envDurationOr(k string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validateProductionFrontendURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("PUBLIC_APP_URL (or FRONTEND_URL) is required in production when Cashfree PG is enabled")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("invalid PUBLIC_APP_URL: %w", err)
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return fmt.Errorf("PUBLIC_APP_URL must use https in production (got %q)", parsed.Scheme)
	}
	if parsed.User != nil {
		return fmt.Errorf("PUBLIC_APP_URL must not contain embedded credentials")
	}
	if parsed.Fragment != "" {
		return fmt.Errorf("PUBLIC_APP_URL must not contain a URL fragment")
	}
	host := strings.TrimSpace(parsed.Hostname())
	if host == "" {
		return fmt.Errorf("PUBLIC_APP_URL must include a valid host")
	}
	if isLoopbackHost(host) || host == "0.0.0.0" {
		return fmt.Errorf("PUBLIC_APP_URL must not point to localhost or loopback in production (got %q)", host)
	}
	return nil
}

// readKeyPEMFile reads an administrator-configured secret key file path from env vars.
// filepath.Clean does not defend against traversal on untrusted input; these paths come
// strictly from operator-controlled deployment configuration (e.g. Render Secret Files).
func readKeyPEMFile(path string) (string, bool) {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) || strings.ContainsRune(path, 0) {
		return "", false
	}
	data, err := os.ReadFile(clean) // #nosec G304,G703 -- operator-controlled deployment env var pointing to absolute secret key file
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(data)), true
}

func loadPayoutPublicKeyPEM() string {
	if raw := strings.TrimSpace(os.Getenv("CF_PAYOUT_PUBLIC_KEY")); raw != "" {
		return raw
	}
	if path := strings.TrimSpace(os.Getenv("CF_PAYOUT_PUBLIC_KEY_PATH")); path != "" {
		if pem, ok := readKeyPEMFile(path); ok {
			return pem
		}
	}
	return ""
}

func loadKYCPublicKeyPEM() string {
	if raw := strings.TrimSpace(os.Getenv("CASHFREE_KYC_PUBLIC_KEY")); raw != "" {
		return raw
	}
	if path := strings.TrimSpace(os.Getenv("CASHFREE_KYC_PUBLIC_KEY_PATH")); path != "" {
		if pem, ok := readKeyPEMFile(path); ok {
			return pem
		}
	}
	return ""
}

func resolvePlatformOpsURL(appEnv string) string {
	if appEnv == "production" || appEnv == "staging" {
		return strings.TrimSpace(os.Getenv("DATABASE_PLATFORM_OPS_URL"))
	}
	return envFirst("DATABASE_PLATFORM_OPS_URL", "DATABASE_URL")
}

func resolveHTTPAddr() string {
	if addr := strings.TrimSpace(os.Getenv("HTTP_ADDR")); addr != "" {
		return addr
	}
	if port := strings.TrimSpace(os.Getenv("PORT")); port != "" {
		return "0.0.0.0:" + strings.TrimPrefix(port, ":")
	}
	return ":8080"
}

func loadAuthAPIReplicaCount() int {
	raw := strings.TrimSpace(os.Getenv("AUTH_API_REPLICA_COUNT"))
	if raw == "" {
		appEnv := strings.ToLower(strings.TrimSpace(envOr("APP_ENV", "development")))
		if appEnv == "production" || appEnv == "staging" {
			return 0
		}
		return 1
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return -1
	}
	return n
}

func loadAuthCacheMode() string {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("AUTH_CACHE_MODE")))
	if raw == "" {
		appEnv := strings.ToLower(strings.TrimSpace(envOr("APP_ENV", "development")))
		if appEnv == "production" || appEnv == "staging" {
			return ""
		}
		return "local"
	}
	return raw
}
