package api

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/attendance"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/collector"
	"github.com/pg-cashflow/pg-go/internal/crypto"
	"github.com/pg-cashflow/pg-go/internal/events"
	"github.com/pg-cashflow/pg-go/internal/finance"
	"github.com/pg-cashflow/pg-go/internal/gamification"
	"github.com/pg-cashflow/pg-go/internal/intelligence"
	"github.com/pg-cashflow/pg-go/internal/localization"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/roi"
	"github.com/pg-cashflow/pg-go/internal/search"
	legacypwa "github.com/pg-cashflow/pg-go/web"

	spaweb "github.com/pg-cashflow/pg-go/internal/web"
)

// Deps aggregates services and stores for HTTP handlers.
type Deps struct {
	JWTSecret          string
	CalendarFeedSecret string

	Auth      AuthService
	MagicLink MagicLinkService
	Push      PushService
	Tenants   TenantService
	Billing   BillingService
	Payments  PaymentService
	BulkCash  BulkCashService

	PropertyStore    PropertyStore
	TenantStore      TenantStore
	DueStore         DueStore
	PaymentStore     PaymentStore
	EventStore       EventStore
	ImportStore      ImportStore
	UserStore        UserStore
	PreferencesStore PreferencesStore

	Joins                  JoinService
	InviteResolver         InviteResolver
	SlotInvites            SlotInviteService
	Referrals              ReferralAdmissionService
	Waitlist               WaitlistAdmissionService
	OnboardingSettings     OnboardingSettingsStore
	JoinIdempotency        JoinIdempotencyStore
	ReportStore            ReportStore
	IntentStore            IntentStore
	WebhookIntentLookup    WebhookIntentLookup
	WebhookDueLookup       WebhookDueLookup
	IntentLifecycle        IntentLifecycle
	FeatureKYCDigiLocker   bool
	FeatureMinorOnboarding bool
	PaymentLookup          PaymentLookup
	Collector              *collector.Service
	CashfreeSecret         string
	CashfreeSecrets        map[string]string
	CashfreeEnv            string
	CashfreeClient         CashfreeClient
	BankVerifier           BankAccountVerifier

	GatewayPaymentRepo              GatewayPaymentRepo
	WebhookIdempotency              WebhookIdempotencyStore
	OrderSettler                    payment.OrderGatewaySettler
	UnmatchedReceipts               UnmatchedReceiptStore
	PaymentIntentQuarantine         PaymentIntentQuarantineStore
	WebhookToleranceSec             int
	WebhookAPIVersion               string
	Pool                            *pgxpool.Pool
	AppPool                         *pgxpool.Pool
	DBPinger                        func(context.Context) error
	DBCluster                       *postgres.DBCluster
	RefundTxRunner                  RefundTxRunner
	RefundApprovalRepo              RefundApprovalStore
	SingleOwnerRefundThresholdPaise *int64
	RefundWindowDays                int
	CalendarTokenStore              CalendarTokenStore

	Gamification      *gamification.Service
	GamificationStore gamification.Store

	AuthTenantRepo     auth.TenantRepository   // for RequireTenant live check
	AuthUserRepo       auth.SessionStore       // for token_version session checks + revoke
	AuthAudit          AuthAuditStore          // durable append-only auth_audit_events ledger
	AuthAuditOutbox    *AuthAuditDurableOutbox // mandatory in production/staging; optional in dev/test
	AuthAuditReadiness auth.AuthAuditReadiness // shared per-replica audit readiness state
	AuthAuditHMAC      string                  // keyed HMAC secret for IP/identity fingerprints
	AppCheckVerifier   auth.AppCheckVerifier   // Firebase Admin SDK App Check verifier
	AppCheckRequired   bool                    // true in production/staging (fail-closed)

	OutboxEvents    OutboxStore         // notification outbox (best-effort from handlers)
	NotificationSvc NotificationService // in-app notification read-side

	Events             events.Publisher
	MagicLinkBaseURL   string
	VAPIDPublicKey     string
	CORSAllowedOrigins []string
	TrustedProxies     []string
	FrontendURL        string
	AppEnv             string

	SearchSvc *search.Service

	Finance             *finance.Service
	ROI                 *roi.Service
	Intelligence        *intelligence.Service
	FinanceEnabled      bool
	IntelligenceEnabled bool

	PayoutRepo                   *postgres.PayoutRepo
	PayoutBatchRepo              PayoutBatchStore
	PayoutPlatformRepo           PayoutPlatformStore
	PayoutWebhookRepo            PayoutWebhookStore
	PayoutChecksumSecret         string
	PayoutApprovalKeyRing        *crypto.ApprovalKeyRing
	PayoutEncryptionKey          []byte
	PayoutKeyRing                *crypto.KeyRing
	CashfreePayoutWebhookSecret  string
	CashfreePayoutWebhookSecrets map[string]string
	PayoutDispatcher             *finance.PayoutDispatcher
	LedgerOutboxRepo             *postgres.LedgerOutboxRepo

	AttendanceRepo *postgres.AttendanceRepo
	AttendanceSvc  *attendance.Service

	SettlementRepo       *postgres.SettlementRepo
	SettlementReconciler SettlementReconcilerService

	SettlementBalancerRepo SettlementBalancerStore
	SettlementBalancer     *finance.SettlementBalancer

	BankTxnRepo BankTransactionStore
	// CapabilityStore enforces ADR-032 grants on /manager routes.
	// Fails closed with HTTP 503 for manager callers when nil.
	CapabilityStore ManagerCapabilityStore
	BankAccountRepo BankAccountStore

	KYCSvc                    KYCService // nil-safe: KYC routes 503 gracefully if unset
	KYCUploadConcurrencyLimit int        // bounds aggregate in-flight document uploads (default: 8)
	CashfreeKYCWebhookSecret  string
	CashfreeKYCWebhookSecrets map[string]string

	RefundLocker           postgres.RefundOperationLocker
	PlatformRefundRecovery PlatformRefundRecoveryService

	// MetricsSecret is the static token accepted in the X-Metrics-Token header.
	// REQ-SEC-003: owner JWTs do not authorize /metrics.
	// REQ-SEC-003: /metrics requires either this token or a valid owner/manager JWT.
	// Must be set to a high-entropy random value in production.
	MetricsSecret string
	WorkerHealth  WorkerHealthReporter
}

func NewRouter(d Deps) *gin.Engine {
	if d.AppEnv == "production" || d.AppEnv == "staging" {
		if d.Pool == nil {
			panic("api: database pool is required in production/staging")
		}
		if d.AuthAudit == nil {
			panic("api: AuthAudit is required in production/staging")
		}
		if d.AuthAuditOutbox == nil {
			panic("api: AuthAuditOutbox is required in production/staging")
		}
		if d.AuthAuditReadiness == nil {
			panic("api: AuthAuditReadiness is required in production/staging")
		}
		if strings.TrimSpace(d.AuthAuditHMAC) == "" {
			panic("api: AuthAuditHMAC is required in production/staging")
		}
	}

	r := gin.New()
	if len(d.TrustedProxies) > 0 {
		if err := r.SetTrustedProxies(d.TrustedProxies); err != nil {
			panic(fmt.Sprintf("api: invalid trusted proxies configuration: %v", err))
		}
	} else {
		_ = r.SetTrustedProxies(nil)
	}

	r.Use(
		RequestIDMiddleware(),
		gin.Recovery(),
		CloudflareRealIP(d.TrustedProxies), // must be before any rate-limit or audit that reads c.ClientIP()
		gin.LoggerWithConfig(gin.LoggerConfig{
			Formatter: redactingLogFormatter,
		}),
		SecurityHeaders(d.AppEnv),
		MaxBodyBytes(10<<20),
		localization.Middleware(),
	)
	if len(d.CORSAllowedOrigins) > 0 {
		r.Use(cors.New(cors.Config{
			AllowOrigins:     d.CORSAllowedOrigins,
			AllowMethods:     []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
			AllowHeaders:     []string{"Authorization", "Content-Type", "Idempotency-Key", "X-Idempotency-Key", "Accept-Language", "X-Request-ID", "X-Correlation-ID", "X-Property-ID", AppCheckHeader},
			AllowCredentials: true,
			MaxAge:           12 * time.Hour,
		}))
	}

	if legacyAppShellEnabled(d) {
		r.Use(legacypwa.Handler())
	}

	if d.UnmatchedReceipts == nil && d.GatewayPaymentRepo != nil {
		if u, ok := d.GatewayPaymentRepo.(UnmatchedReceiptStore); ok {
			d.UnmatchedReceipts = u
		}
	}

	if d.IntentLifecycle == nil && d.IntentStore != nil {
		if store, ok := d.IntentStore.(payment.IntentLifecycleStore); ok {
			d.IntentLifecycle = payment.NewIntentLifecycle(store)
		}
	}

	if d.OrderSettler == nil {
		d.OrderSettler = payment.NewOrderSettlementService(payment.OrderSettlementConfig{
			Pool:               d.Pool,
			GatewayPaymentRepo: d.GatewayPaymentRepo,
			IntentStore:        d.IntentStore,
			LedgerOutboxRepo:   d.LedgerOutboxRepo,
			FinanceEnabled:     d.FinanceEnabled || d.Finance != nil,
			Payments:           d.Payments,
		})
	}

	h := &Handlers{Deps: d}
	health := healthHandler(d)
	registerPublicRoutes(r, d, h, health)
	registerAPIRoutes(r, d, h, health)

	r.NoRoute(spaweb.Handler())

	return r
}

// Handlers holds Deps for thin HTTP adapters.
type Handlers struct {
	Deps
	uploadSem     chan struct{}
	uploadSemOnce sync.Once
}

func (h *Handlers) getUploadSem() chan struct{} {
	h.uploadSemOnce.Do(func() {
		capacity := h.KYCUploadConcurrencyLimit
		if capacity <= 0 {
			capacity = 8
		}
		h.uploadSem = make(chan struct{}, capacity)
	})
	return h.uploadSem
}
