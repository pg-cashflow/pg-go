package app

import (
	"context"
	"crypto/rsa"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/aadhaar"
	"github.com/pg-cashflow/pg-go/internal/api"
	"github.com/pg-cashflow/pg-go/internal/attendance"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/billing"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/collector"
	"github.com/pg-cashflow/pg-go/internal/config"
	"github.com/pg-cashflow/pg-go/internal/crypto"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/events"
	"github.com/pg-cashflow/pg-go/internal/finance"
	"github.com/pg-cashflow/pg-go/internal/gamification"
	"github.com/pg-cashflow/pg-go/internal/intelligence"
	"github.com/pg-cashflow/pg-go/internal/invite"
	"github.com/pg-cashflow/pg-go/internal/jobs"
	joinsvc "github.com/pg-cashflow/pg-go/internal/join"
	kycsvc "github.com/pg-cashflow/pg-go/internal/kyc"
	"github.com/pg-cashflow/pg-go/internal/magiclink"
	"github.com/pg-cashflow/pg-go/internal/mailer"
	notificationsvc "github.com/pg-cashflow/pg-go/internal/notification"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/push"
	"github.com/pg-cashflow/pg-go/internal/referral"
	roisvc "github.com/pg-cashflow/pg-go/internal/roi"
	"github.com/pg-cashflow/pg-go/internal/search"
	"github.com/pg-cashflow/pg-go/internal/slotinvite"
	"github.com/pg-cashflow/pg-go/internal/sms"
	"github.com/pg-cashflow/pg-go/internal/tenant"
	"github.com/pg-cashflow/pg-go/internal/waitlist"
)

// Server is the wired HTTP application returned by Build.
type Server struct {
	HTTPAddr       string
	Handler        http.Handler
	RunBackground  func(context.Context)
	FlushAuthAudit func(context.Context) error
	Cleanup        func()
}

func normalizeAppEnv(appEnv string) string {
	return strings.ToLower(strings.TrimSpace(appEnv))
}

func isProductionEnv(appEnv string) bool {
	return normalizeAppEnv(appEnv) == "production"
}

func isDeployedEnv(appEnv string) bool {
	env := normalizeAppEnv(appEnv)
	return env == "production" || env == "staging"
}

func appCheckEnabled(appEnv string, explicit bool) bool {
	return isDeployedEnv(appEnv) || explicit
}

func initAuthAuditOutbox(appEnv, spoolPath string) (*api.AuthAuditDurableOutbox, error) {
	trimmed := strings.TrimSpace(spoolPath)
	if isDeployedEnv(appEnv) && trimmed == "" {
		return nil, fmt.Errorf("auth audit outbox: AUTH_AUDIT_SPOOL_PATH is required in %s", normalizeAppEnv(appEnv))
	}
	outbox, err := api.NewAuthAuditDurableOutbox(trimmed)
	if err != nil {
		return nil, fmt.Errorf("auth audit outbox init: %w", err)
	}
	return outbox, nil
}

func initPlatformOpsPool(
	ctx context.Context,
	cfg *config.Config,
	deployedEnv bool,
	appPool *pgxpool.Pool,
	maintPool *pgxpool.Pool,
	logger *slog.Logger,
	newPool func(context.Context, string) (*pgxpool.Pool, error),
	validateRole func(context.Context, *pgxpool.Pool, string) error,
) (*pgxpool.Pool, bool, error) {
	if deployedEnv {
		platURL := strings.TrimSpace(cfg.DatabasePlatformOpsURL)
		if platURL == "" {
			return nil, false, fmt.Errorf("DATABASE_PLATFORM_OPS_URL is required in %s", cfg.AppEnv)
		}
		if platURL == strings.TrimSpace(cfg.DatabaseURL) || platURL == strings.TrimSpace(cfg.DatabaseMaintURL) || platURL == strings.TrimSpace(cfg.DatabaseWorkerURL) {
			return nil, false, fmt.Errorf("DATABASE_PLATFORM_OPS_URL must differ from DATABASE_URL, DATABASE_MAINT_URL, and DATABASE_WORKER_URL in %s", cfg.AppEnv)
		}
		p, pErr := newPool(ctx, platURL)
		if pErr != nil {
			return nil, false, fmt.Errorf("platform_ops db pool: %w", pErr)
		}
		// Return (p, true, err) on validation failure so caller's deferred cleanup closes p.
		if err := validateRole(ctx, p, cfg.AppEnv); err != nil {
			return p, true, fmt.Errorf("platform_ops role validation: %w", err)
		}
		return p, true, nil
	}

	if cfg.DatabasePlatformOpsURL != "" && cfg.DatabasePlatformOpsURL != cfg.DatabaseURL {
		if cfg.DatabasePlatformOpsURL == cfg.DatabaseMaintURL {
			return maintPool, false, nil
		}
		if p, pErr := newPool(ctx, cfg.DatabasePlatformOpsURL); pErr == nil {
			return p, true, nil
		} else if logger != nil {
			logger.Warn("failed to initialize dedicated platform_ops pool, falling back to app pool", "err", pErr)
		}
	}
	return appPool, false, nil
}

func expectedDBIdentity(cfg *config.Config, poolRole, expectedUser string) *postgres.ExpectedDBIdentity {
	if cfg == nil || !cfg.DBIdentityExpectationEnabled() {
		return nil
	}
	return &postgres.ExpectedDBIdentity{
		AppEnv:       normalizeAppEnv(cfg.AppEnv),
		PoolRole:     poolRole,
		ExpectedDB:   strings.TrimSpace(cfg.PGEnvExpectedDB),
		ExpectedUser: strings.TrimSpace(expectedUser),
		RequireTLS:   cfg.EffectiveRequireTLS(),
	}
}

func initSearchPool(
	ctx context.Context,
	cfg *config.Config,
	deployedEnv bool,
	maintPool *pgxpool.Pool,
	logger *slog.Logger,
	newSearchPool func(context.Context, string, *postgres.ExpectedDBIdentity) (*pgxpool.Pool, error),
) (*pgxpool.Pool, bool, error) {
	p, err := newSearchPool(ctx, cfg.DatabaseMaintURL, expectedDBIdentity(cfg, "search", cfg.PGEnvExpectedMaintUser))
	if err != nil {
		if cfg.DBIdentityExpectationEnabled() || deployedEnv {
			return nil, false, fmt.Errorf("search db pool: %w", err)
		}
		if logger != nil {
			logger.Warn("failed to initialize dedicated search pool in local bypass mode, falling back to maint pool", "err", err)
		}
		return maintPool, false, nil
	}
	return p, p != maintPool, nil
}

type poolFactories struct {
	newMaint                func(ctx context.Context, dsn string, exp *postgres.ExpectedDBIdentity) (*pgxpool.Pool, error)
	newApp                  func(ctx context.Context, dsn string, exp *postgres.ExpectedDBIdentity) (*pgxpool.Pool, error)
	newPlatformOps          func(ctx context.Context, dsn string) (*pgxpool.Pool, error)
	newSearch               func(ctx context.Context, dsn string, exp *postgres.ExpectedDBIdentity) (*pgxpool.Pool, error)
	validateStartupRoles    func(ctx context.Context, maintPool, appPool *pgxpool.Pool, maintURL, appURL, appEnv string) error
	validatePlatformOpsRole func(ctx context.Context, pool *pgxpool.Pool, appEnv string) error
	closePool               func(role string, p *pgxpool.Pool)
}

func defaultPoolFactories() poolFactories {
	return poolFactories{
		newMaint:       postgres.NewPoolWithIdentity,
		newApp:         postgres.NewPoolWithIdentity,
		newPlatformOps: postgres.NewPool,
		newSearch:      postgres.NewSearchPoolWithIdentity,
		validateStartupRoles: postgres.ValidateStartupRoles,
		validatePlatformOpsRole: postgres.ValidatePlatformOpsRole,
		closePool: func(_ string, p *pgxpool.Pool) {
			if p != nil {
				p.Close()
			}
		},
	}
}

// Build constructs pools, services, and the Gin router for cmd/server.
func Build(ctx context.Context, cfg *config.Config) (*Server, error) {
	return buildWithPools(ctx, cfg, defaultPoolFactories())
}

func buildWithPools(ctx context.Context, cfg *config.Config, pf poolFactories) (*Server, error) {
	if gin.Mode() == gin.TestMode && !testing.Testing() {
		return nil, fmt.Errorf("startup refused: gin.TestMode is prohibited outside test binaries")
	}
	logger := slog.Default()
	closePool := pf.closePool
	if closePool == nil {
		closePool = func(_ string, p *pgxpool.Pool) {
			if p != nil {
				p.Close()
			}
		}
	}

	var closers []func()
	registerPool := func(role string, p *pgxpool.Pool) {
		if p == nil {
			return
		}
		closers = append(closers, func() {
			closePool(role, p)
		})
	}
	var closeOnce sync.Once
	closePools := func() {
		closeOnce.Do(func() {
			for i := len(closers) - 1; i >= 0; i-- {
				closers[i]()
			}
		})
	}
	succeeded := false
	defer func() {
		if !succeeded {
			closePools()
		}
	}()

	authAuditOutbox, err := initAuthAuditOutbox(cfg.AppEnv, cfg.AuthAuditSpoolPath)
	if err != nil {
		return nil, err
	}
	authAuditReadiness := auth.NewAuditReadinessTracker()
	authAuditOutbox.SetReadiness(authAuditReadiness)

	maintPool, err := pf.newMaint(ctx, cfg.DatabaseMaintURL, expectedDBIdentity(cfg, "maint", cfg.PGEnvExpectedMaintUser))
	if err != nil {
		return nil, fmt.Errorf("maint db: %w", err)
	}
	registerPool("maint", maintPool)

	var appPool *pgxpool.Pool
	appPoolSameAsMaint := cfg.DatabaseURL == cfg.DatabaseMaintURL
	if appPoolSameAsMaint {
		appPool = maintPool
	} else {
		p, err := pf.newApp(ctx, cfg.DatabaseURL, expectedDBIdentity(cfg, "app", cfg.PGEnvExpectedAppUser))
		if err != nil {
			return nil, fmt.Errorf("app db: %w", err)
		}
		appPool = p
		registerPool("app", appPool)
	}

	var searchPool *pgxpool.Pool
	var searchPoolOwned bool
	var platformOpsPool *pgxpool.Pool
	var platformOpsPoolOwned bool

	deployedEnv := isDeployedEnv(cfg.AppEnv)
	prodEnv := isProductionEnv(cfg.AppEnv)
	requireAppCheck := appCheckEnabled(cfg.AppEnv, cfg.AppCheckEnabled)

	if err := pf.validateStartupRoles(ctx, maintPool, appPool, cfg.DatabaseMaintURL, cfg.DatabaseURL, cfg.AppEnv); err != nil {
		return nil, fmt.Errorf("startup refused: %w", err)
	}

	if os.Getenv("AUTO_MIGRATE") == "1" || os.Getenv("AUTO_MIGRATE") == "true" {
		dir := os.Getenv("MIGRATIONS_DIR")
		if dir == "" {
			dir = "migrations"
			if _, err := os.Stat(dir); err != nil {
				dir = filepath.Join("..", "..", "migrations")
			}
		}
		if err := postgres.Migrate(ctx, maintPool, dir); err != nil {
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}

	scopedDB := postgres.NewScopedDB(appPool)

	propertyRepo := postgres.NewPropertyRepo(maintPool).WithTxRole(postgres.DBRoleMaint)
	tenantRepo := postgres.NewTenantRepo(scopedDB)
	dueRepo := postgres.NewDueRepo(scopedDB)
	paymentRepo := postgres.NewPaymentRepo(scopedDB)
	eventRepo := postgres.NewEventRepo(scopedDB)
	userRepo := postgres.NewUserRepo(scopedDB)
	authIdentityRepo := postgres.NewAuthIdentityRepo(scopedDB, maintPool)
	if err := auth.ValidateAuthDependencies(authIdentityRepo); err != nil {
		return nil, err
	}
	otpRepo := postgres.NewOTPRepo(maintPool)
	tokenRepo := postgres.NewTokenRepo(maintPool)
	pushRepo := postgres.NewPushRepo(maintPool)
	importRepo := postgres.NewImportRepo(scopedDB)
	joinRepo := postgres.NewJoinRepo(maintPool)
	reportRepo := postgres.NewPaymentReportRepo(scopedDB)
	intentRepo := postgres.NewPaymentIntentRepo(scopedDB)
	intentLifecycle := payment.NewIntentLifecycle(intentRepo)
	preferencesRepo := postgres.NewPreferencesRepo(scopedDB)
	calendarTokenRepo := postgres.NewCalendarTokenRepo(scopedDB)

	maintTenantRepo := postgres.NewTenantRepo(maintPool)
	maintDueRepo := postgres.NewDueRepo(maintPool)
	maintPaymentRepo := postgres.NewPaymentRepo(maintPool).WithTxRole(postgres.DBRoleMaint)
	maintReportRepo := postgres.NewPaymentReportRepo(maintPool)
	maintBulkMarkPaidRepo := postgres.NewBulkMarkPaidRepo(maintPool)

	if cfg.AadhaarQRPublicKeyPEM != "" {
		if err := aadhaar.SetSecureQRPublicKeyPEM(cfg.AadhaarQRPublicKeyPEM); err != nil {
			return nil, fmt.Errorf("aadhaar public key: %w", err)
		}
	}

	gamificationRepo := postgres.NewGamificationRepo(maintPool)

	innerPub := events.NewPostgresPublisher(eventRepo)
	dispatchPub := events.NewDispatchPublisher(innerPub)
	pub := dispatchPub

	channels := OpenChannels(cfg)
	mail := channels.Mail
	gateway := channels.Gateway

	refreshRepo := postgres.NewRefreshTokenRepo(maintPool)
	auth.SetPositiveAuthCachesDisabled(strings.EqualFold(cfg.AuthCacheMode, "disabled") || cfg.AuthAPIReplicaCount > 1)
	authSvc := auth.NewService(otpRepo, authIdentityRepo, tenantRepo, propertyRepo, gateway, cfg.OTPHMACSecret, cfg.JWTSecret)
	authSvc.SetAtomicAudit(auth.NewDefaultAtomicAuthAudit(authAuditOutbox, authAuditReadiness, api.NewAtomicAuditTelemetry()))
	authSvc.SetMailer(mail)
	authSvc.SetRefreshTokenRepo(refreshRepo)
	if err := authSvc.ValidateAtomicAuditDependencies(); err != nil {
		return nil, fmt.Errorf("auth atomic audit: %w", err)
	}
	authSvc.SetRefreshGraceKey(cfg.RefreshGraceKey)
	authSvc.SetRequireRefreshGraceKey(deployedEnv)
	authSvc.SetAuditHMACKey(cfg.AuthAuditHMACSecret)
	authSvc.SetPhoneLimiter(api.NewFirebasePhoneLimiter(maintPool, cfg.OTPHMACSecret))
	mfaRepo := postgres.NewMFARepo(appPool)
	authSvc.SetMFARepo(mfaRepo, cfg.TOTPEncryptionKey)
	if cfg.RefreshGraceKey != "" && cfg.RefreshGraceKey != cfg.TOTPEncryptionKey {
		authSvc.SetMFALegacyEncryptionKey(cfg.RefreshGraceKey)
	}
	var appCheckVerifier auth.AppCheckVerifier
	if cfg.FirebaseProjectID != "" {
		if cfg.FirebaseCredentials != "" {
			if _, err := os.Stat(cfg.FirebaseCredentials); err != nil {
				logger.Error("firebase credentials file missing", "path", cfg.FirebaseCredentials, "err", err)
			}
		}
		fbVerifier, err := auth.NewFirebaseVerifier(ctx, cfg.FirebaseProjectID, cfg.FirebaseCredentials)
		if err != nil {
			if deployedEnv {
				return nil, fmt.Errorf("firebase: %w", err)
			}
			logger.Error("firebase auth disabled", "err", err, "credentials", cfg.FirebaseCredentials)
		} else {
			fbVerifier.SetAllowedAppIDs(cfg.FirebaseAllowedAppIDs, deployedEnv)
			authSvc.SetFirebaseVerifier(fbVerifier)
			if requireAppCheck {
				appCheckVerifier = fbVerifier
				logger.Info("firebase phone auth and app check enabled", "project", cfg.FirebaseProjectID)
			} else {
				logger.Info("firebase phone auth enabled (app check disabled in dev)", "project", cfg.FirebaseProjectID)
			}
		}
	}
	billingSvc := billing.NewServiceWithPool(appPool, dueRepo, tenantRepo, eventRepo)
	paySvc := payment.NewServiceWithPool(appPool, dueRepo, paymentRepo, tenantRepo, eventRepo, payment.NewSQLSummaryRepository(scopedDB))
	depositSettlementRepo := postgres.NewDepositSettlementRepo(appPool)
	paySvc.SetDepositSettler(depositSettlementRepo)
	tenantSvc := tenant.NewServiceWithPool(appPool, tenantRepo, dueRepo, eventRepo, pushRepo)
	magicSvc := magiclink.NewService(tokenRepo, maintDueRepo, propertyRepo, maintTenantRepo, cfg.MagicLinkHMACSecret)
	pushSvc := push.NewService(push.RepoAdapter{Inner: pushRepo}, push.Config{
		VAPIDPublicKey:  cfg.VAPIDPublicKey,
		VAPIDPrivateKey: cfg.VAPIDPrivateKey,
		Subject:         cfg.VAPIDSubject,
	}, logger)

	slotInviteRepo := postgres.NewSlotInviteRepo(maintPool)
	onboardingSettingsRepo := postgres.NewOnboardingSettingsRepo(maintPool)
	inviteResolver := invite.NewResolver(slotInviteRepo)
	authSvc.SetInviteResolver(inviteResolver)
	slotInviteSvc := slotinvite.NewService(maintPool, slotInviteRepo, onboardingSettingsRepo)

	joinIdempotencyRepo := postgres.NewJoinIdempotencyRepo(maintPool)
	joinSvc := joinsvc.NewServiceWithPool(appPool, propertyRepo, joinRepo, userRepo, tenantSvc, eventRepo, inviteResolver, slotInviteRepo, onboardingSettingsRepo)
	joinSvc.SetRefreshTokenRepo(refreshRepo)

	referralRepo := postgres.NewReferralRepo(maintPool)
	referralSvc := referral.NewService(referralRepo)
	joinSvc.SetReferralBinder(referralSvc)
	billingSvc.SetFirstRentReferralHooks(referralSvc.ApplyFirstRentDiscount, referralSvc.RecordFirstRentAdjustment)
	referralConsumer := referral.NewEventConsumer(referralSvc, logger)
	dispatchPub.Subscribe(referralConsumer.ProcessEventAsync)

	waitlistRepo := postgres.NewWaitlistRepo(maintPool)
	waitlistSvc := waitlist.NewService(maintPool, waitlistRepo, slotInviteRepo, onboardingSettingsRepo)
	waitlistConsumer := waitlist.NewEventConsumer(waitlistSvc, maintTenantRepo, logger)
	dispatchPub.Subscribe(waitlistConsumer.ProcessEventAsync)

	var cfOrders collector.CashfreeOrders
	var cfClient *cashfree.Client
	cfCfg := cashfree.Config{
		AppID:              cfg.CashfreeAppID,
		SecretKey:          cfg.CashfreeSecretKey,
		Env:                cfg.CashfreeEnv,
		APIVersion:         cfg.WebhookAPIVersion,
		NotifyURL:          cfg.CashfreePGNotifyURL,
		KYCClientID:        cfg.CashfreeKYCAppID,
		KYCSecretKey:       cfg.CashfreeKYCSecretKey,
		DefaultRefundSpeed: cfg.CashfreeRefundSpeed,
	}
	if strings.TrimSpace(cfg.FrontendURL) != "" {
		cfCfg.ReturnURL = strings.TrimRight(strings.TrimSpace(cfg.FrontendURL), "/") + "/payment/return?order_id={order_id}"
	} else if prodEnv && cfCfg.Enabled() {
		return nil, fmt.Errorf("PUBLIC_APP_URL is required in production when Cashfree PG is enabled")
	} else {
		baseURL := "http://localhost:8080"
		if addr := strings.TrimSpace(cfg.HTTPAddr); addr != "" {
			if strings.HasPrefix(addr, ":") {
				baseURL = "http://localhost" + addr
			} else if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
				baseURL = strings.TrimRight(addr, "/")
			} else {
				baseURL = "http://" + addr
			}
		}
		cfCfg.ReturnURL = baseURL + "/payment/return?order_id={order_id}"
	}
	if cfCfg.Enabled() {
		cfClient = cashfree.NewClient(cfCfg)
		if cfg.CashfreePGBaseURL != "" {
			cfClient.WithBaseURL(cfg.CashfreePGBaseURL)
			logger.Warn("cashfree pg base url overridden", "url", cfg.CashfreePGBaseURL)
		}
		cfOrders = cfClient
		logger.Info("cashfree orders enabled", "env", cfg.CashfreeEnv)
	}
	collectorSvc := collector.New(intentRepo, cfOrders)

	var kycSvc api.KYCService
	var kycConcreteSvc *kycsvc.Service
	var maintKYCSvc kycsvc.KYCCallbackProcessor
	var maintConcreteKYCSvc *kycsvc.Service
	var kycRepo *postgres.KYCRepo
	var cfKYCAdapter kycsvc.CashfreeKYCClient
	if cfg.KYCIdentitySecret != "" || len(cfg.KYCIdentitySecrets) > 0 {
		// Decode AES-256-GCM key for Aadhaar document-bytes encryption.
		// KYC_DOC_CRYPTO_KEY must be exactly 64 hex chars (= 32 bytes).
		//
		// Security invariants (enforced at startup here and in KYCRepo.encryptBytes / decryptBytes):
		//   - Absent key (empty string): FATAL whenever KYC is enabled -- refuse to start rather
		//     than silently storing Aadhaar documents unencrypted.
		//   - Present but malformed key: FATAL -- both startup and KYCRepo hard-error on any
		//     encrypt/decrypt call rather than silently falling through to plaintext.
		var kycDocKey []byte
		if hex64 := cfg.KYCDocCryptoKey; hex64 != "" {
			decoded, decErr := hex.DecodeString(hex64)
			if decErr != nil || len(decoded) != 32 {
				// A present-but-malformed key must never silently fall through to plaintext.
				return nil, fmt.Errorf("kyc: KYC_DOC_CRYPTO_KEY is set but invalid (must be 64 hex chars / 32 bytes); "+
					"refusing to start to avoid silently storing Aadhaar documents unencrypted: %v", decErr)
			}
			kycDocKey = decoded
			logger.Info("kyc: document-bytes encryption enabled")
		} else {
			return nil, fmt.Errorf("kyc: KYC_DOC_CRYPTO_KEY is mandatory whenever KYC is enabled (DPDP Section 8(5) requirement)")
		}
		appKYCRepo := postgres.NewKYCRepo(appPool, scopedDB, kycDocKey)
		maintKYCRepo := postgres.NewKYCRepo(maintPool, maintPool, kycDocKey).WithTxRole(postgres.DBRoleMaint)
		validityDays := cfg.KYCVerificationValidityDays
		appKYCRepo.SetVerificationValidityDays(validityDays)
		maintKYCRepo.SetVerificationValidityDays(validityDays)
		if len(kycDocKey) == 32 {
			activeDocVersion := cfg.KYCDocCryptoKeyVersion
			if activeDocVersion == 0 {
				activeDocVersion = crypto.CurrentKeyVersion
			}
			kycKeyRing, err := crypto.NewKeyRing(activeDocVersion, kycDocKey)
			if err != nil {
				return nil, fmt.Errorf("kyc: failed to initialize key ring: %w", err)
			}
			for v, k := range cfg.KYCDocCryptoKeys {
				if v != activeDocVersion {
					if addErr := kycKeyRing.AddKey(v, k); addErr != nil {
						return nil, fmt.Errorf("kyc: failed adding historical doc key (version %d) to keyring: %w", v, addErr)
					}
				}
			}
			appKYCRepo.SetKeyRing(kycKeyRing)
			maintKYCRepo.SetKeyRing(kycKeyRing)
		}
		var kycPubKey *rsa.PublicKey
		if strings.EqualFold(cfg.CashfreeKYCAuthMode, "signature") && cfg.CashfreeKYCPublicKeyPEM != "" {
			parsedKey, err := cashfree.ParseRSAPublicKeyOrCertificate([]byte(cfg.CashfreeKYCPublicKeyPEM))
			if err != nil {
				return nil, fmt.Errorf("kyc: failed to parse CASHFREE_KYC_PUBLIC_KEY: %w", err)
			}
			kycPubKey = parsedKey
		}

		if cfg.CashfreeKYCAppID != "" && cfg.CashfreeKYCSecretKey != "" {
			cfKYCClient := cashfree.NewClient(cashfree.Config{
				AppID:        cfg.CashfreeKYCAppID,
				SecretKey:    cfg.CashfreeKYCSecretKey,
				KYCClientID:  cfg.CashfreeKYCAppID,
				KYCSecretKey: cfg.CashfreeKYCSecretKey,
				Env:          cfg.CashfreeEnv,
				KYCAuthMode:  cfg.CashfreeKYCAuthMode,
				KYCPublicKey: kycPubKey,
			})
			cfKYCAdapter = kycsvc.NewCashfreeAdapter(cfKYCClient)
			logger.Info("kyc service enabled with dedicated Cashfree KYC credentials")
		} else {
			logger.Warn("kyc service enabled in document-only mode (dedicated Cashfree Secure ID credentials not configured; manual review fallback active)")
		}
		activeIdentitySecret := cfg.KYCIdentitySecret
		activeHashVersion := int16(1)
		if len(cfg.KYCIdentitySecrets) > 0 {
			var maxVer int16
			for v, s := range cfg.KYCIdentitySecrets {
				if v > maxVer {
					maxVer = v
					activeIdentitySecret = s
					activeHashVersion = v
				}
			}
			appKYCRepo.SetIdentitySecrets(cfg.KYCIdentitySecrets)
			maintKYCRepo.SetIdentitySecrets(cfg.KYCIdentitySecrets)
		} else if cfg.KYCIdentitySecret != "" {
			appKYCRepo.SetIdentitySecrets(map[int16]string{1: cfg.KYCIdentitySecret})
			maintKYCRepo.SetIdentitySecrets(map[int16]string{1: cfg.KYCIdentitySecret})
		}
		kycRepo = maintKYCRepo
		kycConcreteSvc = kycsvc.NewService(appKYCRepo, cfKYCAdapter, kycsvc.Config{
			IdentitySecret:                   activeIdentitySecret,
			IdentitySecrets:                  cfg.KYCIdentitySecrets,
			HashKeyVersion:                   activeHashVersion,
			VerificationValidityDays:         validityDays,
			DigiLockerVerifyAccountPreflight: cfg.CashfreeKYCDigiLockerVerifyAccountPreflight,
		})
		kycSvc = kycConcreteSvc
		maintConcreteKYCSvc = kycsvc.NewService(maintKYCRepo, cfKYCAdapter, kycsvc.Config{
			IdentitySecret:                   activeIdentitySecret,
			IdentitySecrets:                  cfg.KYCIdentitySecrets,
			HashKeyVersion:                   activeHashVersion,
			VerificationValidityDays:         validityDays,
			DigiLockerVerifyAccountPreflight: cfg.CashfreeKYCDigiLockerVerifyAccountPreflight,
		})
		maintKYCSvc = maintConcreteKYCSvc
	} else {
		logger.Info("kyc service dormant (KYC_IDENTITY_SECRET not set)")
	}

	gamificationSvc := gamification.NewService(gamificationRepo, tenantRepo, dueRepo, dispatchPub, gamification.NewBlobStore())
	gamificationConsumer := gamification.NewEventConsumer(gamificationSvc)
	dispatchPub.Subscribe(gamificationConsumer.ProcessEventAsync)

	recoverHeldHook := func(hookCtx context.Context, propID, tenantID uuid.UUID) {
		if rErr := gamificationSvc.RetryHeldHazardRewardsForTenant(hookCtx, propID, tenantID); rErr != nil {
			logger.Warn("held hazard reward recovery after kyc verification failed", "property_id", propID, "tenant_id", tenantID, "err", rErr)
		}
	}
	if kycConcreteSvc != nil {
		kycConcreteSvc.SetOnVerificationCompleted(recoverHeldHook)
	}
	if maintConcreteKYCSvc != nil {
		maintConcreteKYCSvc.SetOnVerificationCompleted(recoverHeldHook)
	}

	financeRepo := postgres.NewFinanceRepo(appPool, scopedDB).WithMaintPool(maintPool)
	financeSvc := finance.NewService(financeRepo, pub)
	roiSvc := roisvc.NewService(financeSvc)
	intelSvc := intelligence.NewService(financeRepo)
	if cfg.FinanceEnabled {
		paySvc.SetSettlementHook(func(ctx context.Context, p *domain.Payment, due *domain.Due) {
			if err := financeSvc.MirrorPayment(ctx, p, due); err != nil {
				logger.Error("LEDGER GAP: settlement hook MirrorPayment failed", "payment_id", p.ID, "due_id", due.ID, "err", err)
			}
		})
		billingSvc.SetProrateHook(func(ctx context.Context, due *domain.Due, original, prorated int64) {
			if err := financeSvc.MirrorProration(ctx, due, original, prorated); err != nil {
				logger.Error("LEDGER GAP: MirrorProration failed", "due_id", due.ID, "err", err)
			}
		})
		billingSvc.SetApplyCreditHook(func(ctx context.Context, propertyID, dueID uuid.UUID, amountPaise int64, dueKind domain.DueKind, at time.Time) {
			if err := financeSvc.MirrorApplyCredit(ctx, propertyID, dueID, amountPaise, dueKind, at); err != nil {
				logger.Error("LEDGER GAP: MirrorApplyCredit failed", "due_id", dueID, "err", err)
			}
		})
		gamificationSvc.SetFinanceHooks(
			func(ctx context.Context, tenant *domain.Tenant, entry *domain.PointsLedgerEntry, pointValuePaise int64) {
				id := uuid.NewSHA1(uuid.NameSpaceOID, fmt.Appendf(nil, "pts:%d", entry.ID))
				amt := int64(entry.Delta) * pointValuePaise
				if err := financeSvc.MirrorPointsIssued(ctx, tenant.PropertyID, tenant.ID, id, entry.Delta, amt); err != nil {
					logger.Error("LEDGER GAP: MirrorPointsIssued failed", "tenant_id", tenant.ID, "err", err)
				}
			},
			func(ctx context.Context, tenant *domain.Tenant, red *domain.Redemption, amountPaise int64) {
				if err := financeSvc.MirrorRewardRedeem(ctx, tenant.PropertyID, tenant.ID, red.ID, red.PointsSpent, amountPaise); err != nil {
					logger.Error("LEDGER GAP: MirrorRewardRedeem failed", "redemption_id", red.ID, "err", err)
				}
			},
		)
	}

	platformOpsPool, platformOpsPoolOwned, err = initPlatformOpsPool(
		ctx,
		cfg,
		deployedEnv,
		appPool,
		maintPool,
		logger,
		func(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
			return postgres.NewPoolWithIdentity(ctx, dsn, expectedDBIdentity(cfg, "platform_ops", cfg.PGEnvExpectedPlatformOpsUser))
		},
		pf.validatePlatformOpsRole,
	)
	if platformOpsPoolOwned {
		registerPool("platform_ops", platformOpsPool)
	}
	if err != nil {
		return nil, err
	}

	outboxRepo := postgres.NewOutboxRepo(maintPool)
	appBulkMarkPaidRepo := postgres.NewBulkMarkPaidRepo(appPool)
	bulkCashSvc := payment.NewBulkCashService(payment.BulkCashConfig{
		Pool:       appPool,
		BulkRepo:   appBulkMarkPaidRepo,
		DueRepo:    dueRepo,
		TenantRepo: tenantRepo,
		PayRepo:    paymentRepo,
		EventRepo:  eventRepo,
		OutboxRepo: outboxRepo,
		OTP:        authSvc,
	})
	if cfg.FinanceEnabled {
		bulkCashSvc.SetSettlementHook(func(ctx context.Context, p *domain.Payment, due *domain.Due) {
			if err := financeSvc.MirrorPayment(ctx, p, due); err != nil {
				logger.Error("LEDGER GAP: bulk settlement hook MirrorPayment failed", "payment_id", p.ID, "due_id", due.ID, "err", err)
			}
		})
	}
	notifRepo := postgres.NewNotificationRepo(maintPool)
	notifSvc := notificationsvc.NewService(notifRepo)
	resolver := notificationsvc.NewResolver(userRepo.WithPlatformOpsPool(platformOpsPool))
	dispatcher := notificationsvc.NewDispatcher(
		maintPool,
		&notificationsvc.CompositeRepo{OutboxRepo: outboxRepo, NotifRepo: notifRepo},
		resolver,
		notificationsvc.DefaultConfig(),
		logger,
	)
	dispatcher.SetWhatsAppSender(channels.WhatsApp, userRepo)
	var waPoller *notificationsvc.WhatsAppPoller
	if channels.WhatsApp != nil {
		waPoller = notificationsvc.NewWhatsAppPoller(
			notifRepo,
			channels.WhatsApp,
			userRepo,
			notificationsvc.DefaultWhatsAppPollerConfig(),
			logger,
		)
	}

	searchPool, searchPoolOwned, err = initSearchPool(
		ctx,
		cfg,
		deployedEnv,
		maintPool,
		logger,
		pf.newSearch,
	)
	if searchPoolOwned {
		registerPool("search", searchPool)
	}
	if err != nil {
		return nil, err
	}
	searchRepo := postgres.NewSearchRepo(searchPool)
	searchSvc := &search.Service{Repo: searchRepo, Cache: search.NewCache(5*time.Second, 2000)}

	payoutRepo := postgres.NewPayoutRepo(appPool, scopedDB, financeSvc).WithPlatformOpsPool(platformOpsPool)
	attendanceRepo := postgres.NewAttendanceRepo(scopedDB)
	attendanceSvc := attendance.NewService(appPool, attendanceRepo, payoutRepo)
	bankTxnRepo := postgres.NewBankTransactionRepo(scopedDB).WithPool(appPool)
	bankAccountRepo := postgres.NewBankAccountRepo(scopedDB)
	settlementRepo := postgres.NewSettlementRepo(maintPool)
	maintIntentRepo := postgres.NewPaymentIntentRepo(maintPool).WithTxRole(postgres.DBRoleMaint)
	settlementReconciler := finance.NewSettlementReconciler(settlementRepo, maintIntentRepo, maintDueRepo, maintPaymentRepo, financeSvc)
	if cfClient != nil {
		settlementReconciler.OrderFetcher = cfClient
	}
	settlementBalancerRepo := postgres.NewSettlementBalancerRepo(maintPool)
	settlementBalancer := finance.NewSettlementBalancer(settlementBalancerRepo)
	ledgerOutboxRepo := postgres.NewLedgerOutboxRepo(maintPool)
	quarantineRepo := postgres.NewPaymentIntentQuarantineRepo(maintPool)
	orderSettler := payment.NewOrderSettlementService(payment.OrderSettlementConfig{
		Pool:               maintPool,
		GatewayPaymentRepo: maintPaymentRepo,
		IntentStore:        postgres.NewPaymentIntentRepo(maintPool).WithTxRole(postgres.DBRoleMaint),
		LedgerOutboxRepo:   ledgerOutboxRepo,
		FinanceEnabled:     cfg.FinanceEnabled,
		Payments:           paySvc,
	})

	payoutSecret := cfg.PayoutEncryptionSecret
	if payoutSecret == "" {
		if prodEnv || cfg.CashfreePayoutClientID != "" {
			return nil, errors.New("PAYOUT_ENCRYPTION_SECRET is required when in production or when CF_PAYOUT_CLIENT_ID is set (must not fall back to JWT_SECRET)")
		}
		payoutSecret = cfg.PayoutExportChecksumSecret
		if payoutSecret == "" {
			payoutSecret = cfg.JWTSecret
		}
	}
	payoutEncryptionKey := crypto.DeriveKey(payoutSecret)
	payoutKeyRing, err := crypto.NewKeyRing(crypto.CurrentKeyVersion, payoutEncryptionKey)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize payout key ring: %w", err)
	}
	for ver, sec := range cfg.PayoutEncryptionKeys {
		if err := payoutKeyRing.AddKey(ver, crypto.DeriveKey(sec)); err != nil {
			return nil, fmt.Errorf("failed to add versioned payout key %d: %w", ver, err)
		}
	}

	rawApprovalKeys := make(map[string][]byte, len(cfg.PayoutApprovalKeys))
	for kid, sec := range cfg.PayoutApprovalKeys {
		rawApprovalKeys[kid] = []byte(sec)
	}
	var approvalKeyRing *crypto.ApprovalKeyRing
	if len(rawApprovalKeys) > 0 {
		var err error
		approvalKeyRing, err = crypto.NewApprovalKeyRing(cfg.PayoutApprovalActiveKID, rawApprovalKeys)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize payout approval key ring: %w", err)
		}
	} else if prodEnv || (normalizeAppEnv(cfg.AppEnv) == "staging" && (cfg.CashfreePayoutDispatchEnabled || cfg.CashfreePayoutAutoDispatchEnabled)) {
		return nil, errors.New("payout approval key ring is required in production and when payout dispatch is enabled in staging")
	}

	var payoutDispatcher *finance.PayoutDispatcher
	if cfg.CashfreePayoutDispatchEnabled && cfg.CashfreePayoutClientID != "" && cfg.CashfreePayoutClientSecret != "" {
		var pubKey *rsa.PublicKey
		if strings.EqualFold(cfg.CashfreePayoutAuthMode, "signature") && cfg.CashfreePayoutPublicKeyPEM != "" {
			var err error
			pubKey, err = cashfree.ParseRSAPublicKeyOrCertificate([]byte(cfg.CashfreePayoutPublicKeyPEM))
			if err != nil {
				return nil, fmt.Errorf("bootstrap payout public key: %w", err)
			}
		}
		payoutClient := cashfree.NewPayoutClient(cashfree.PayoutConfig{
			ClientID:      cfg.CashfreePayoutClientID,
			ClientSecret:  cfg.CashfreePayoutClientSecret,
			APIVersion:    cfg.CashfreePayoutAPIVersion,
			Env:           cfg.CashfreePayoutEnv,
			AuthMode:      cfg.CashfreePayoutAuthMode,
			PublicKey:     pubKey,
			BatchMaxItems: cfg.CashfreePayoutBatchMaxItems,
		})
		var dispErr error
		payoutDispatcher, dispErr = finance.NewPayoutDispatcher(payoutRepo, payoutClient, cfg.CashfreePayoutFundsourceID, []byte(payoutSecret), payoutEncryptionKey)
		if dispErr != nil {
			return nil, fmt.Errorf("bootstrap payout dispatcher: %w", dispErr)
		}
		payoutDispatcher.SetKeyRing(payoutKeyRing)
		payoutDispatcher.SetApprovalKeyRing(approvalKeyRing)
		logger.Info("cashfree automated payouts dispatcher enabled", "env", cfg.CashfreePayoutEnv, "auto_dispatch", cfg.CashfreePayoutAutoDispatchEnabled)
	} else if cfg.CashfreePayoutDispatchEnabled || cfg.CashfreePayoutAutoDispatchEnabled {
		logger.Warn("CF_PAYOUT_DISPATCH_ENABLED or CF_PAYOUT_AUTO_DISPATCH_ENABLED is true but Cashfree Payout credentials are not configured")
	}

	var cfCashfreeClient api.CashfreeClient
	var cfBankVerifier api.BankAccountVerifier
	if cfClient != nil {
		cfCashfreeClient = cfClient
		cfBankVerifier = cfClient
	}

	if userRepo == nil {
		return nil, errors.New("bootstrap: user repository must not be nil")
	}
	if tenantRepo == nil {
		return nil, errors.New("bootstrap: tenant repository must not be nil")
	}

	refundApprovalRepo := postgres.NewRefundApprovalRepo(appPool)
	platformRefundRepo := postgres.NewPlatformRefundRepo(platformOpsPool)
	platformRefundRecoverySvc := finance.NewPlatformRefundRecoveryService(
		platformRefundRepo,
		cfCashfreeClient,
		postgres.NewRefundOperationLock(maintPool),
	)
	workerHealth := newWorkerHealthRegistry()

	authAuditRepo := postgres.NewAuthAuditRepo(appPool)
	authAuditHMACKey := strings.TrimSpace(cfg.AuthAuditHMACSecret)

	// Startup recovery: attempt to replay any spooled auth audit events before serving traffic.
	if authAuditOutbox.PendingCount() > 0 {
		recovered, flushErr := authAuditOutbox.Flush(ctx, authAuditRepo)
		if flushErr != nil {
			logger.Warn("auth audit outbox startup flush incomplete; retaining pending events on disk",
				"recovered", recovered,
				"pending", authAuditOutbox.PendingCount(),
				"err", flushErr,
			)
		} else if recovered > 0 {
			logger.Info("auth audit outbox startup flush complete", "recovered", recovered)
		}
	}

	router := api.NewRouter(api.Deps{
		JWTSecret:                       cfg.JWTSecret,
		Auth:                            authSvc,
		MagicLink:                       magicSvc,
		Push:                            pushSvc,
		Tenants:                         tenantSvc,
		Billing:                         billingSvc,
		Payments:                        paySvc,
		BulkCash:                        bulkCashSvc,
		Gamification:                    gamificationSvc,
		GamificationStore:               gamificationRepo,
		UserStore:                       userRepo,
		PreferencesStore:                preferencesRepo,
		PropertyStore:                   propertyRepo,
		TenantStore:                     tenantRepo,
		DueStore:                        dueRepo,
		PaymentStore:                    paymentRepo,
		EventStore:                      eventRepo,
		ImportStore:                     importRepo,
		Joins:                           joinSvc,
		InviteResolver:                  inviteResolver,
		SlotInvites:                     slotInviteSvc,
		Referrals:                       referralSvc,
		Waitlist:                        waitlistSvc,
		OnboardingSettings:              onboardingSettingsRepo,
		JoinIdempotency:                 joinIdempotencyRepo,
		ReportStore:                     reportRepo,
		IntentStore:                     intentRepo,
		WebhookIntentLookup:             postgres.NewPaymentIntentRepo(maintPool).WithTxRole(postgres.DBRoleMaint),
		WebhookDueLookup:                maintDueRepo,
		IntentLifecycle:                 intentLifecycle,
		OrderSettler:                    orderSettler,
		FeatureKYCDigiLocker:            cfg.FeatureKYCDigiLocker,
		FeatureMinorOnboarding:          cfg.FeatureMinorOnboarding,
		PaymentLookup:                   maintPaymentRepo,
		GatewayPaymentRepo:              maintPaymentRepo,
		WebhookIdempotency:              postgres.NewWebhookIdempotencyRepo(maintPool),
		PaymentIntentQuarantine:         quarantineRepo,
		WebhookToleranceSec:             cfg.WebhookTimestampToleranceSec,
		WebhookAPIVersion:               cfg.WebhookAPIVersion,
		RefundWindowDays:                cfg.RefundWindowDays,
		RefundApprovalRepo:              refundApprovalRepo,
		PlatformRefundRecovery:          platformRefundRecoverySvc,
		SingleOwnerRefundThresholdPaise: cfg.SingleOwnerRefundThresholdPaise,
		Pool:                            maintPool,
		AppPool:                         appPool,
		Collector:                       collectorSvc,
		KYCSvc:                          kycSvc,
		CashfreeKYCWebhookSecret:        cfg.CashfreeKYCWebhookSecret,
		CashfreeKYCWebhookSecrets:       cfg.CashfreeKYCWebhookSecrets,
		CashfreeSecret:                  cfg.CashfreeWebhookSecret,
		CashfreeSecrets:                 cfg.CashfreeWebhookSecrets,
		CashfreeEnv:                     cfg.CashfreeEnv,
		CashfreeClient:                  cfCashfreeClient,
		BankVerifier:                    cfBankVerifier,
		AuthTenantRepo:                  tenantRepo,
		AuthUserRepo:                    authIdentityRepo,
		AuthAudit:                       authAuditRepo,
		AuthAuditOutbox:                 authAuditOutbox,
		AuthAuditReadiness:              authAuditReadiness,
		AuthAuditHMAC:                   authAuditHMACKey,
		AppCheckVerifier:                appCheckVerifier,
		AppCheckRequired:                requireAppCheck,
		OutboxEvents:                    outboxRepo,
		NotificationSvc:                 notifSvc,
		Events:                          pub,
		MagicLinkBaseURL:                cfg.MagicLinkBaseURL,
		VAPIDPublicKey:                  cfg.VAPIDPublicKey,
		CORSAllowedOrigins:              cfg.CORSAllowedOrigins,
		TrustedProxies:                  cfg.TrustedProxies,
		FrontendURL:                     cfg.FrontendURL,
		AppEnv:                          cfg.AppEnv,
		SearchSvc:                       searchSvc,
		Finance:                         financeSvc,
		ROI:                             roiSvc,
		Intelligence:                    intelSvc,
		FinanceEnabled:                  cfg.FinanceEnabled,
		IntelligenceEnabled:             cfg.IntelligenceEnabled,
		PayoutRepo:                      payoutRepo,
		PayoutDispatcher:                payoutDispatcher,
		PayoutChecksumSecret:            cfg.PayoutExportChecksumSecret,
		PayoutApprovalKeyRing:           approvalKeyRing,
		PayoutEncryptionKey:             payoutEncryptionKey,
		PayoutKeyRing:                   payoutKeyRing,
		CashfreePayoutWebhookSecret:     cfg.CashfreePayoutWebhookSecret,
		CashfreePayoutWebhookSecrets:    cfg.CashfreePayoutWebhookSecrets,
		AttendanceRepo:                  attendanceRepo,
		AttendanceSvc:                   attendanceSvc,
		BankTxnRepo:                     bankTxnRepo,
		BankAccountRepo:                 bankAccountRepo,
		SettlementRepo:                  settlementRepo,
		SettlementReconciler:            settlementReconciler,
		SettlementBalancerRepo:          settlementBalancerRepo,
		SettlementBalancer:              settlementBalancer,
		LedgerOutboxRepo:                ledgerOutboxRepo,
		MetricsSecret:                   cfg.MetricsSecret,
		WorkerHealth:                    workerHealth,
		CapabilityStore:                 postgres.NewCapabilityRepo(maintPool),
		CalendarTokenStore:              calendarTokenRepo,
	})

	var maintPayoutDispatcher *finance.PayoutDispatcher
	if payoutDispatcher != nil {
		maintPayoutRepo := postgres.NewPayoutRepo(maintPool, financeSvc).WithTxRole(postgres.DBRoleMaint)
		maintPayoutDispatcher = payoutDispatcher.WithRepo(maintPayoutRepo)
	}

	auditLifecycle := newAuthAuditLifecycle()

	bg := backgroundConfig{
		logger:               logger,
		maintPool:            maintPool,
		outboxRepo:           outboxRepo,
		refreshRepo:           refreshRepo,
		maintReportRepo:       maintReportRepo,
		maintBulkMarkPaidRepo: maintBulkMarkPaidRepo,
		dispatcher:           dispatcher,
		waPoller:             waPoller,
		financeEnabled:       cfg.FinanceEnabled,
		ledgerOutbox:         ledgerOutboxRepo,
		quarantineRepo:       quarantineRepo,
		orderSettler:         orderSettler,
		financeSvc:           financeSvc,
		payoutDispatch:       maintPayoutDispatcher,
		mail:                 mail,
		adminEmail:           cfg.AdminEmail,
		adminPhone:           cfg.AdminPhone,
		smsGateway:           gateway,
		cfClient:             cfClient,
		paymentRepo:          maintPaymentRepo,
		referralSvc:          referralSvc,
		kycRepo:              kycRepo,
		kycSvc:               maintKYCSvc,
		gamificationSvc:      gamificationSvc,
		cfKYCAdapter:         cfKYCAdapter,
		featureKYCDigiLocker: cfg.FeatureKYCDigiLocker,
		workerHealth:         workerHealth,
		authAuditOutbox:      authAuditOutbox,
		authAuditRepo:        authAuditRepo,
	}

	flushAuthAudit := func(flushCtx context.Context) error {
		started, done := auditLifecycle.snapshot()
		return waitAndFlushAuthAuditOutbox(flushCtx, started, done, authAuditOutbox, authAuditRepo, logger)
	}

	succeeded = true
	return &Server{
		HTTPAddr: cfg.HTTPAddr,
		Handler:  router,
		RunBackground: func(runCtx context.Context) {
			done, startedNow := auditLifecycle.markStarted()
			if !startedNow {
				logger.Warn("RunBackground called more than once; ignoring duplicate start")
				return
			}
			bg.authAuditWorkerDone = done
			runBackgroundWorkers(runCtx, bg)
		},
		FlushAuthAudit: flushAuthAudit,
		Cleanup:        closePools,
	}, nil
}

type authAuditLifecycle struct {
	mu      sync.Mutex
	started bool
	done    chan struct{}
}

func newAuthAuditLifecycle() *authAuditLifecycle {
	done := make(chan struct{})
	close(done)
	return &authAuditLifecycle{done: done}
}

func (l *authAuditLifecycle) markStarted() (chan struct{}, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.started {
		return l.done, false
	}
	l.started = true
	l.done = make(chan struct{})
	return l.done, true
}

func (l *authAuditLifecycle) snapshot() (bool, <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.started, l.done
}

type backgroundConfig struct {
	logger               *slog.Logger
	maintPool            *pgxpool.Pool
	outboxRepo           *postgres.OutboxRepo
	refreshRepo           *postgres.RefreshTokenRepo
	maintReportRepo       *postgres.PaymentReportRepo
	maintBulkMarkPaidRepo *postgres.BulkMarkPaidRepo
	dispatcher           *notificationsvc.Dispatcher
	waPoller             *notificationsvc.WhatsAppPoller
	financeEnabled       bool
	ledgerOutbox         *postgres.LedgerOutboxRepo
	quarantineRepo       *postgres.PaymentIntentQuarantineRepo
	orderSettler         payment.OrderGatewaySettler
	financeSvc           *finance.Service
	payoutDispatch       *finance.PayoutDispatcher
	mail                 mailer.Mailer
	adminEmail           string
	adminPhone           string
	smsGateway           sms.SMSGateway
	cfClient             *cashfree.Client
	paymentRepo          *postgres.PaymentRepo
	referralSvc          *referral.Service
	kycRepo              *postgres.KYCRepo
	kycSvc               kycsvc.KYCCallbackProcessor
	gamificationSvc      *gamification.Service
	cfKYCAdapter         kycsvc.CashfreeKYCClient
	featureKYCDigiLocker bool
	workerHealth         *workerHealthRegistry
	authAuditOutbox            *api.AuthAuditDurableOutbox
	authAuditRepo              *postgres.AuthAuditRepo
	authAuditWorkerDone        chan struct{}
	dailyCleanupAfterLeaseHook func() // optional test-only synchronization hook after acquiring daily_cleanup lease
}

func slogDefault() *slog.Logger {
	return slog.Default()
}

func waitAndFlushAuthAuditOutbox(
	flushCtx context.Context,
	bgStarted bool,
	workerDone <-chan struct{},
	outbox *api.AuthAuditDurableOutbox,
	store api.AuthAuditStore,
	logger *slog.Logger,
) error {
	if bgStarted {
		select {
		case <-workerDone:
		case <-flushCtx.Done():
			if logger != nil {
				logger.Warn("auth audit outbox periodic worker did not stop before shutdown deadline; skipping final flush to avoid concurrent flush")
			}
			return flushCtx.Err()
		}
	}
	if outbox == nil || store == nil {
		return nil
	}
	_, err := outbox.Flush(flushCtx, store)
	return err
}

func startAuthAuditOutboxWorker(
	ctx context.Context,
	outbox *api.AuthAuditDurableOutbox,
	store api.AuthAuditStore,
	health *workerHealthRegistry,
	logger *slog.Logger,
	interval time.Duration,
	workerDone chan struct{},
) {
	if outbox == nil || store == nil {
		if workerDone != nil {
			close(workerDone)
		}
		return
	}
	go func() {
		if workerDone != nil {
			defer close(workerDone)
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if outbox.PendingCount() == 0 {
					health.Record("auth_audit_outbox", nil)
					continue
				}
				flushCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				_, err := outbox.Flush(flushCtx, store)
				cancel()
				health.Record("auth_audit_outbox", err)
				if err != nil && logger != nil {
					logger.Error("security.auth.audit_outbox_flush_failed",
						"pending", outbox.PendingCount(),
						"err", err,
					)
				}
			}
		}
	}()
}

// runDailyCleanup executes one fenced daily_cleanup pass. Extracted from
// runBackgroundWorkers so tests exercise the exact production orchestration
// (fenced lease, cancellation guards, and maintenance cleanup order).
func runDailyCleanup(ctx context.Context, bg backgroundConfig) bool {
	logger := bg.logger
	if logger == nil {
		logger = slogDefault()
	}
	if ctx.Err() != nil {
		return false
	}
	jobCtx, release, acquired, err := jobs.AcquireJobLockFenced(ctx, bg.maintPool, "daily_cleanup")
	if err != nil {
		logger.Error("daily cleanup lock failed", "err", err)
		return false
	}
	if !acquired {
		logger.Debug("daily cleanup lock held by another instance, skipping")
		return false
	}
	defer func() {
		relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer relCancel()
		_ = release(relCtx)
	}()

	if bg.dailyCleanupAfterLeaseHook != nil {
		bg.dailyCleanupAfterLeaseHook()
	}

	if bg.outboxRepo != nil && jobCtx.Err() == nil {
		n, err := bg.outboxRepo.CleanupEvents(jobCtx, 30*24*time.Hour, 90*24*time.Hour)
		if err != nil {
			logger.Error("outbox cleanup failed", "err", err)
		} else {
			logger.Info("outbox cleanup complete", "deleted", n)
		}
	}
	if bg.refreshRepo != nil && jobCtx.Err() == nil {
		if pn, err := bg.refreshRepo.PurgeExpiredTokens(jobCtx, 24*time.Hour); err != nil {
			logger.Error("refresh token purge failed", "err", err)
		} else if pn > 0 {
			logger.Info("refresh token purge complete", "deleted", pn)
		}
	}
	if bg.maintReportRepo != nil && jobCtx.Err() == nil {
		if in, err := bg.maintReportRepo.PurgeExpiredImages(jobCtx, 30*24*time.Hour); err != nil {
			logger.Error("report image purge failed", "err", err)
		} else if in > 0 {
			logger.Info("report image purge complete", "deleted", in)
		}
	}
	if bg.maintBulkMarkPaidRepo != nil && jobCtx.Err() == nil {
		expN, delN, err := bg.maintBulkMarkPaidRepo.ExpireAndCleanup(jobCtx)
		if err != nil {
			logger.Error("bulk mark-paid batch cleanup failed", "err", err)
		} else if expN > 0 || delN > 0 {
			logger.Info("bulk mark-paid batch cleanup complete", "expired", expN, "deleted", delN)
		}
	}
	if bg.kycRepo != nil && jobCtx.Err() == nil {
		now := time.Now().UTC()
		if expLapsed, err := bg.kycRepo.ExpireLapsedVerifications(jobCtx, now); err != nil {
			logger.Error("kyc lapsed verification purge failed", "err", err)
		} else if expLapsed > 0 {
			logger.Info("kyc lapsed verification purge complete", "expired", expLapsed)
		}
		if expPending, err := bg.kycRepo.ExpireStalePendingVerifications(jobCtx, now.Add(-24*time.Hour)); err != nil {
			logger.Error("kyc stale pending verification purge failed", "err", err)
		} else if expPending > 0 {
			logger.Info("kyc stale pending verification purge complete", "expired", expPending)
		}
		if expReviews, err := bg.kycRepo.ExpireStaleManualReviews(jobCtx, now.Add(-48*time.Hour)); err != nil {
			logger.Error("kyc stale manual review purge failed", "err", err)
		} else if expReviews > 0 {
			logger.Info("kyc stale manual review purge complete", "expired", expReviews)
		}
	}
	return true
}

func runBackgroundWorkers(ctx context.Context, bg backgroundConfig) {
	startAuthAuditOutboxWorker(ctx, bg.authAuditOutbox, bg.authAuditRepo, bg.workerHealth, bg.logger, 30*time.Second, bg.authAuditWorkerDone)
	go bg.dispatcher.Run(ctx)
	if bg.waPoller != nil {
		go bg.waPoller.Run(ctx)
	}
	auth.StartCacheSweeper(ctx, 5*time.Minute)

	go func() {
		runDaily := func() {
			_ = runDailyCleanup(ctx, bg)
		}

		// Run immediately on boot to guarantee cleanup on frequently restarting hosts
		runDaily()

		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runDaily()
			}
		}
	}()

	if bg.kycRepo != nil && bg.maintPool != nil {
		kycAlerter := &kycDeadLetterEmailAlerter{mail: bg.mail, adminEmail: bg.adminEmail}
		kycInboxRepo := postgres.NewKYCInboxRepo(bg.maintPool, bg.kycRepo).WithTxRole(postgres.DBRoleMaint)
		kycInboxWorker := kycsvc.NewKYCInboxWorker(bg.maintPool, kycInboxRepo, bg.kycSvc, kycAlerter)
		kycInboxWorker.SetFeatureKYCDigiLocker(bg.featureKYCDigiLocker)
		go kycInboxWorker.Start(ctx, 5*time.Second)
		bg.logger.Info("kyc: webhook inbox background worker started", "interval", "5s")

		if bg.kycSvc != nil {
			kycReconciler := kycsvc.NewKYCReconciler(bg.kycRepo, bg.cfKYCAdapter, bg.kycSvc)
			go func() { // #nosec G118 -- bounded 5s lock-release uses context.WithoutCancel(ctx) so release completes during shutdown
				ticker := time.NewTicker(60 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
						jobCtx, release, acquired, err := jobs.AcquireJobLockFenced(ctx, bg.maintPool, "kyc_reconciler")
						if err != nil {
							bg.logger.Error("kyc reconciler lock failed", "err", err)
							continue
						}
						if !acquired {
							continue
						}
						n, rErr := kycReconciler.ReconcileBatch(jobCtx, 50)
						relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
						_ = release(relCtx)
						relCancel()
						if rErr != nil && !errors.Is(rErr, context.Canceled) {
							bg.logger.Error("kyc reconciler finished with errors", "reconciled", n, "err", rErr)
						} else if n > 0 {
							bg.logger.Info("kyc reconciler reconciled verifications", "count", n)
						}
					}
				}
			}()
			bg.logger.Info("kyc: request_unknown reconciler background worker started", "interval", "60s")
		}
	}

	if bg.gamificationSvc != nil {
		go func() { // #nosec G118 -- bounded 5s lock-release uses context.WithoutCancel(ctx) so release completes during shutdown
			ticker := time.NewTicker(60 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					jobCtx, release, acquired, err := jobs.AcquireJobLockFenced(ctx, bg.maintPool, "held_hazard_reward_recovery")
					if err != nil || !acquired {
						continue
					}
					n, rErr := bg.gamificationSvc.RecoverHeldHazardRewardsBatch(jobCtx, 100)
					relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					_ = release(relCtx)
					relCancel()
					if rErr != nil && !errors.Is(rErr, context.Canceled) {
						bg.logger.Warn("held hazard reward recovery sweep error", "recovered", n, "err", rErr)
					} else if n > 0 {
						bg.logger.Info("held hazard reward recovery sweep completed", "recovered", n)
					}
				}
			}
		}()
	}

	// Cashfree order quarantine is a payment-integrity control, not a ledger
	// feature. Run it even when optional finance mirroring is disabled.
	if bg.cfClient != nil && bg.quarantineRepo != nil && bg.orderSettler != nil && bg.maintPool != nil {
		worker := &jobs.PaymentIntentQuarantineJob{
			Store:   bg.quarantineRepo,
			Gateway: bg.cfClient,
			Settler: bg.orderSettler,
			Log:     bg.logger,
		}
		runQuarantine := func() {
			runCtx, cancel := context.WithTimeout(ctx, 6*time.Minute)
			defer cancel()

			jobCtx, release, acquired, err := jobs.AcquireJobLockFenced(runCtx, bg.maintPool, jobs.PaymentIntentQuarantineLockName)
			if err != nil {
				bg.logger.Error("payment intent quarantine lock failed", "err", err)
				bg.workerHealth.Record("payment_intent_quarantine", err)
				return
			}
			if !acquired {
				return
			}
			// The distributed lease lasts 10 minutes. A five-order batch and a
			// 6-minute run deadline bound worst-case Cashfree HTTP time below
			// the lease without renewal.
			defer func() {
				releaseCtx, releaseCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer releaseCancel()
				if releaseErr := release(releaseCtx); releaseErr != nil {
					bg.logger.Warn("payment intent quarantine lease release failed", "err", releaseErr)
				}
			}()
			runErr := worker.Run(jobCtx, 5)
			bg.workerHealth.Record("payment_intent_quarantine", runErr)
			if runErr != nil && !errors.Is(runErr, context.Canceled) {
				bg.logger.Error("payment intent quarantine worker completed with errors", "err", runErr)
			}
		}
		go func() {
			runQuarantine()
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					runQuarantine()
				}
			}
		}()
		bg.logger.Info("cashfree payment intent quarantine worker started", "interval", "30s")
	}

	if !bg.financeEnabled {
		return
	}

	deadLetterAlerter := finance.NewEmailDeadLetterNotifier(bg.mail, bg.adminEmail)
	if bg.adminPhone != "" && bg.smsGateway != nil {
		deadLetterAlerter.WithSMSBackstop(bg.smsGateway, bg.adminPhone)
	}
	ledgerWorker := finance.NewLedgerOutboxWorker(bg.maintPool, bg.ledgerOutbox, bg.financeSvc, deadLetterAlerter)
	if bg.payoutDispatch != nil {
		ledgerWorker.SetPayoutDispatcher(bg.payoutDispatch)
		bg.payoutDispatch.SetAlerter(deadLetterAlerter)
	}
	if bg.cfClient != nil && bg.paymentRepo != nil {
		refundLocker := postgres.NewRefundOperationLock(bg.maintPool)
		refundDispatcher := finance.NewRefundGatewayDispatcher(bg.paymentRepo, bg.cfClient, refundLocker)
		paymentCmdRepo := postgres.NewPaymentCommandRepo(bg.maintPool)
		paymentCmdWorker := finance.NewPaymentCommandWorker(bg.maintPool, paymentCmdRepo, refundDispatcher, deadLetterAlerter)
		go paymentCmdWorker.Start(ctx, 5*time.Second)
	}

	if bg.payoutDispatch != nil {
		payoutLister := postgres.NewPayoutRepo(bg.maintPool, bg.financeSvc).WithTxRole(postgres.DBRoleMaint)
		bg.logger.Info("payout status poller started", "interval", "5m", "stale_after", "10m")
		go func() { // #nosec G118 -- bounded 5s lock-release uses context.WithoutCancel(ctx) so release completes during shutdown
			ticker := time.NewTicker(5 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					jobCtx, release, acquired, err := jobs.AcquireJobLockFenced(ctx, bg.maintPool, "payout_status_poller")
					if err != nil {
						bg.logger.Error("payout poller lock failed", "err", err)
						continue
					}
					if !acquired {
						continue
					}
					n, err := bg.payoutDispatch.PollStaleBatches(jobCtx, payoutLister, 10*time.Minute, 50)
					relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					_ = release(relCtx)
					relCancel()
					if err != nil && !errors.Is(err, context.Canceled) {
						bg.logger.Error("payout poller finished with errors", "polled", n, "err", err)
					} else if n > 0 {
						bg.logger.Info("payout poller reconciled batches", "count", n)
					}
				}
			}
		}()
	}

	if bg.cfClient != nil && bg.paymentRepo != nil {
		bg.logger.Info("cashfree refund poller started", "interval", "2m", "stale_after", "2m")
		go func() { // #nosec G118 -- bounded 5s lock-release uses context.WithoutCancel(ctx) so release completes during shutdown
			ticker := time.NewTicker(2 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					jobCtx, release, acquired, err := jobs.AcquireJobLockFenced(ctx, bg.maintPool, jobs.CashfreePollLockName)
					if err != nil {
						bg.logger.Error("cashfree refund poller lock failed", "err", err)
						continue
					}
					if !acquired {
						continue
					}
					job := &jobs.CashfreePollJob{
						Refunds:          bg.paymentRepo,
						RefundClient:     bg.cfClient,
						RefundLocker:     postgres.NewRefundOperationLock(bg.maintPool),
						MissingRefAlerts: postgres.NewOperationalAlertRepo(bg.maintPool),
						Referrals:        bg.referralSvc,
						RefundAlerter:    deadLetterAlerter,
						RefundCommands:   postgres.NewPaymentCommandRepo(bg.maintPool),
						Log:              bg.logger,
					}
					if err := job.RunRefundsOnly(jobCtx); err != nil && !errors.Is(err, context.Canceled) {
						bg.logger.Error("cashfree refund poller finished with error", "err", err)
					}
					relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					_ = release(relCtx)
					relCancel()
				}
			}
		}()
	}

	if bg.paymentRepo != nil && bg.maintPool != nil {
		bg.logger.Info("refund-correction exception sweep started", "interval", "2m")
		go func() { // #nosec G118 -- bounded 5s lock-release uses context.WithoutCancel(ctx) so release completes during shutdown
			ticker := time.NewTicker(2 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					jobCtx, release, acquired, err := jobs.AcquireJobLockFenced(ctx, bg.maintPool, "refund_correction_exception_sweep")
					if err != nil {
						bg.logger.Error("refund-correction exception sweep lock failed", "err", err)
						continue
					}
					if !acquired {
						continue
					}
					n, sweepErr := bg.paymentRepo.ReconcileUncapturedRefundCorrectionExceptions(jobCtx, 50)
					relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					_ = release(relCtx)
					relCancel()
					if sweepErr != nil && !errors.Is(sweepErr, context.Canceled) {
						bg.logger.Error("refund-correction exception sweep failed", "err", sweepErr)
					} else if n > 0 {
						bg.logger.Error("CRITICAL: refund-correction exception sweep captured unrecorded exceptions", "count", n)
					}
				}
			}
		}()
	}

	bg.logger.Info("ledger outbox worker started", "poll_interval", "30s", "batch_size", 50)

	go func() { // #nosec G118 -- bounded 5s lock-release uses context.WithoutCancel(ctx) so release completes during shutdown
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				jobCtx, release, acquired, err := jobs.AcquireJobLockFenced(ctx, bg.maintPool, "ledger_outbox_worker")
				if err != nil {
					bg.logger.Error("ledger outbox worker lock failed", "err", err)
					continue
				}
				if !acquired {
					continue
				}
				processed, err := ledgerWorker.ProcessBatch(jobCtx, 50)
				relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				_ = release(relCtx)
				relCancel()
				if err != nil && !errors.Is(err, context.Canceled) {
					bg.logger.Error("ledger outbox worker batch failed", "err", err)
				} else if processed > 0 {
					bg.logger.Info("ledger outbox worker processed events", "count", processed)
				}
			}
		}
	}()
}

type kycDeadLetterEmailAlerter struct {
	mail       mailer.Mailer
	adminEmail string
}

func (a *kycDeadLetterEmailAlerter) NotifyKYCDeadLetter(ctx context.Context, item *kycsvc.KYCInboxItem, failureErr string) error {
	if a == nil || a.mail == nil || a.adminEmail == "" {
		return nil
	}
	subject := fmt.Sprintf("🚨 CRITICAL: KYC Webhook Event #%d Dead-Lettered", item.ID)
	body := fmt.Sprintf(
		"<h2>🚨 CRITICAL: KYC Webhook Processing Failed</h2>"+
			"<p>A KYC webhook event exceeded maximum retries (<b>%d attempts</b>).</p>"+
			"<table>"+
			"<tr><td><b>Inbox ID:</b></td><td>%d</td></tr>"+
			"<tr><td><b>Provider:</b></td><td>%s</td></tr>"+
			"<tr><td><b>Failure:</b></td><td>%s</td></tr>"+
			"</table>",
		item.Attempts, item.ID, item.Provider, failureErr,
	)
	return a.mail.Send(ctx, a.adminEmail, subject, body)
}

type workerHealthRegistry struct {
	mu      sync.RWMutex
	workers map[string]api.WorkerStatus
}

func newWorkerHealthRegistry() *workerHealthRegistry {
	return &workerHealthRegistry{
		workers: make(map[string]api.WorkerStatus),
	}
}

func (r *workerHealthRegistry) Record(name string, err error) {
	if r == nil {
		return
	}
	now := time.Now().UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	prev := r.workers[name]
	st := api.WorkerStatus{
		Healthy:       err == nil || errors.Is(err, context.Canceled),
		LastRunAt:     &now,
		LastSuccessAt: prev.LastSuccessAt,
	}
	if st.Healthy {
		st.LastSuccessAt = &now
	} else {
		st.LastError = err.Error()
	}
	r.workers[name] = st
}

func (r *workerHealthRegistry) Snapshot() map[string]api.WorkerStatus {
	if r == nil {
		return map[string]api.WorkerStatus{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]api.WorkerStatus, len(r.workers))
	for k, v := range r.workers {
		out[k] = v
	}
	return out
}
