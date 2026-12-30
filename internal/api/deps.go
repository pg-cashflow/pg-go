package api

import (
	"context"
	"io"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/aadhaar"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/csv"
	"github.com/pg-cashflow/pg-go/internal/domain"
	joinsvc "github.com/pg-cashflow/pg-go/internal/join"
	"github.com/pg-cashflow/pg-go/internal/magiclink"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/slotinvite"
	"github.com/pg-cashflow/pg-go/internal/waitlist"
)

// KYCService orchestrates Aadhaar identity verification (ADR-004).
// Implemented by *kyc.Service; defined here so the api package owns the interface
// (standard Go dependency-inversion pattern — consumer defines the interface).
type KYCService interface {
	RecordConsent(ctx context.Context, tenantID uuid.UUID, purpose, consentVersion, consentText, ip, userAgent, actor string) (*domain.KYCConsent, error)
	VerifySecureQR(ctx context.Context, tenantID uuid.UUID, rawQR, actor string) (*domain.KYCVerification, error)
	VerifyDocument(ctx context.Context, tenantID uuid.UUID, fileReader io.Reader, filename, contentType, documentType, actor string) (*domain.KYCVerification, error)
	VerifyAadhaarDocument(ctx context.Context, tenantID uuid.UUID, fileReader io.Reader, filename, contentType, actor string) (*domain.KYCVerification, error)
	GetAttestedPhoto(ctx context.Context, tenantID uuid.UUID) ([]byte, error)
	GetKYCDocument(ctx context.Context, id, propertyID uuid.UUID) ([]byte, string, error)
	RecordEvidenceAccess(ctx context.Context, tenantID, verificationID uuid.UUID, actor, accessType string) error
	RevokeConsent(ctx context.Context, tenantID uuid.UUID, actor string) error
	GetStatus(ctx context.Context, tenantID uuid.UUID) (*domain.KYCVerification, *domain.KYCConsent, error)
	GetOwnerView(ctx context.Context, tenantID uuid.UUID) (*domain.KYCVerification, []domain.KYCAuditLog, error)
	GetVerificationByVendorRefID(ctx context.Context, vendorRefID string) (*domain.KYCVerification, error)
	ClearDuplicateFlag(ctx context.Context, verificationID uuid.UUID, actor, reason string) error
	CanTenantPay(ctx context.Context, tenantID uuid.UUID) (bool, error)
	ListPendingReviews(ctx context.Context, propertyID uuid.UUID) ([]domain.KYCVerification, error)
	ApproveManualReview(ctx context.Context, verificationID, propertyID, reviewerID uuid.UUID, actor string) (*domain.KYCVerification, error)
	RejectManualReview(ctx context.Context, verificationID, propertyID, reviewerID uuid.UUID, reason, actor string) (*domain.KYCVerification, error)
	RecordGuardianConsent(ctx context.Context, tenantID uuid.UUID, guardianName, guardianPhone, relation, refID string, actor string) (*domain.Tenant, error)
	InitiateDigiLockerVerification(ctx context.Context, tenantID uuid.UUID, redirectURL, userFlow, actor string) (*domain.KYCVerification, string, error)
	PollDigiLockerStatus(ctx context.Context, tenantID uuid.UUID, actor string) (*domain.KYCVerification, error)
	ProcessDigiLockerCallback(ctx context.Context, verificationIDStr, cfRefID, eventType, status, actor string) (*domain.KYCVerification, error)
}

// AuthService handles Firebase ID-token exchange (and legacy OTP helpers kept for rollback).
type AuthService interface {
	RequestOTP(ctx context.Context, phone string) error
	RequestOTPWithPurpose(ctx context.Context, phone, purpose string) error
	RequestStepUpOTP(ctx context.Context, phone, purpose string, batchID *uuid.UUID) error
	RequestStepUpOTPWithChannel(ctx context.Context, phone, purpose string, batchID *uuid.UUID) (channel string, destination string, err error)
	VerifyStepUpOTP(ctx context.Context, phone, otp string) error
	VerifyStepUpOTPSpecific(ctx context.Context, phone, otp, purpose string, batchID *uuid.UUID) error
	VerifyFirebaseAndIssueToken(ctx context.Context, idToken, inviteCode string) (token string, user *domain.User, err error)
	VerifyFirebaseStepUp(ctx context.Context, idToken string, maxAge time.Duration) (auth.FirebaseIdentity, error)
	IssueSession(ctx context.Context, user *domain.User) (accessToken string, plaintextRefreshToken string, err error)
	IssueSessionWithClient(ctx context.Context, user *domain.User, userAgent, ipAddress string) (accessToken string, plaintextRefreshToken string, err error)
	RotateRefreshToken(ctx context.Context, plaintextToken string) (newAccessToken string, newPlaintextRefreshToken string, user *domain.User, err error)
	RotateRefreshTokenWithClient(ctx context.Context, plaintextToken, userAgent, ipAddress string) (newAccessToken string, newPlaintextRefreshToken string, user *domain.User, err error)
	RevokeSession(ctx context.Context, plaintextToken string) error
	RevokeUserSessions(ctx context.Context, userID uuid.UUID) error
	ListSessions(ctx context.Context, userID uuid.UUID, currentFamilyID *uuid.UUID, currentRefreshToken string) ([]domain.ActiveSession, error)
	RevokeDeviceSession(ctx context.Context, userID, familyID uuid.UUID) error
	RevokeOtherSessions(ctx context.Context, userID uuid.UUID, currentFamilyID *uuid.UUID, currentRefreshToken string) error
}

// AuthLogoutDetailService is an optional extension of AuthService that returns
// the resolved user and session family on logout for durable audit attribution.
type AuthLogoutDetailService interface {
	RevokeSessionWithDetails(ctx context.Context, plaintextToken string) (*auth.RevokedSession, error)
}

// MFAService is an optional extension of AuthService providing TOTP enrollment and verification.
type MFAService interface {
	GetMFAStatus(ctx context.Context, userID uuid.UUID, role domain.Role, familyID *uuid.UUID) (auth.MFAStatus, error)
	BeginTOTPEnrollment(ctx context.Context, user *domain.User, accountLabel, bootstrapToken string) (secret, otpauthURI string, err error)
	ConfirmTOTPEnrollment(ctx context.Context, user *domain.User, familyID *uuid.UUID, code string) (recoveryCodes []string, accessToken string, err error)
	VerifyTOTPAndElevate(ctx context.Context, user *domain.User, familyID *uuid.UUID, code string) (accessToken string, err error)
	VerifyRecoveryCodeAndElevate(ctx context.Context, user *domain.User, familyID *uuid.UUID, recoveryCode string) (accessToken string, err error)
	IssueManagerBootstrapToken(ctx context.Context, ownerID, ownerPropID uuid.UUID, manager *domain.User) (string, time.Time, error)
}

// AuthAuditStore persists append-only authentication security events.
type AuthAuditStore interface {
	Record(ctx context.Context, ev postgres.AuthAuditEvent) error
}

// MagicLinkService resolves and creates payment tokens.
type MagicLinkService interface {
	CreatePaymentToken(ctx context.Context, dueID uuid.UUID) (string, error)
	ResolveToken(ctx context.Context, raw string) (*magiclink.DueView, error)
}

// PushService manages web-push subscriptions.
type PushService interface {
	Subscribe(ctx context.Context, tenantID uuid.UUID, endpoint, p256dh, auth string) error
}

// TenantService owns tenant lifecycle mutations.
type TenantService interface {
	CreateTenant(ctx context.Context, in domain.NewTenantInput, depositPaise int64) (*domain.Tenant, error)
	UpdateTenant(ctx context.Context, t *domain.Tenant) error
	Vacate(ctx context.Context, tenantID uuid.UUID) error
	LogNotice(ctx context.Context, tenantID uuid.UUID, at time.Time) error
	AttachPhone(ctx context.Context, tenantID uuid.UUID, phone string) error
}

// BillingService adjusts dues.
type BillingService interface {
	WaiveDue(ctx context.Context, dueID uuid.UUID) (*domain.Due, error)
	Prorate(ctx context.Context, tenantID uuid.UUID, vacateDate time.Time) (*domain.Due, error)
}

// PaymentService matches payments and cash/deposit settlement.
type PaymentService interface {
	MatchPayment(ctx context.Context, propertyID uuid.UUID, txnID string, amountPaise int64, date time.Time, note string) (*domain.Payment, error)
	SuggestMatch(ctx context.Context, propertyID uuid.UUID, amountPaise int64, txnDate time.Time, note string) (*payment.MatchResult, error)
	ManualMatch(ctx context.Context, dueID uuid.UUID, amountPaise int64, txnID string, recordedBy uuid.UUID) (*domain.Payment, error)
	MarkCashPaid(ctx context.Context, dueID uuid.UUID, amountPaise int64, recordedBy uuid.UUID, note string) (*domain.Payment, error)
	BuildSummary(ctx context.Context, propertyID uuid.UUID, period string) (*payment.ReconciliationSummary, error)
	GatewaySettle(ctx context.Context, dueID uuid.UUID, amountPaise int64, txnID string, dedupKey ...string) (*domain.Payment, error)
	VerifyPayment(ctx context.Context, in payment.VerifyPaymentInput) (*domain.Payment, error)
	CorrectPayment(ctx context.Context, in payment.CorrectPaymentInput) (*domain.FinancialCorrection, error)
}

// BulkCashService executes the hardened Preview -> StepUp -> Confirm workflow (ADR-038).
type BulkCashService interface {
	Preview(ctx context.Context, req payment.BulkPreviewRequest) (*payment.BulkPreviewResult, error)
	StepUp(ctx context.Context, req payment.BulkStepUpRequest) (*payment.BulkStepUpResult, error)
	Confirm(ctx context.Context, req payment.BulkConfirmRequest) (*payment.BulkConfirmResult, error)
}

// PropertyStore reads properties and verifies owner membership.
type PropertyStore interface {
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Property, error)
	List(ctx context.Context) ([]domain.Property, error)
	GetByOwnerPhone(ctx context.Context, phone string) (*domain.Property, error)
	GetByInviteCode(ctx context.Context, code string) (*domain.Property, error)
	Create(ctx context.Context, p *domain.Property) error
	IsOwner(ctx context.Context, propertyID, userID uuid.UUID) (bool, error)
}

// TenantStore reads tenants.
type TenantStore interface {
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Tenant, error)
	ListByProperty(ctx context.Context, propertyID uuid.UUID) ([]domain.Tenant, error)
	Update(ctx context.Context, t *domain.Tenant) error
	GetIDPhoto(ctx context.Context, id uuid.UUID) ([]byte, error)
}

// DueStore reads dues.
type DueStore interface {
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Due, error)
	List(ctx context.Context, f postgres.DueListFilter) ([]domain.Due, error)
	ListByTenant(ctx context.Context, tenantID uuid.UUID) ([]domain.Due, error)
}

// PaymentStore reads payments.
type PaymentStore interface {
	ListByProperty(ctx context.Context, propertyID uuid.UUID, matchedBy *domain.MatchedBy) ([]domain.Payment, error)
	ListByTenant(ctx context.Context, tenantID uuid.UUID) ([]domain.Payment, error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Payment, error)
}

// EventStore reads audit events.
type EventStore interface {
	List(ctx context.Context, f postgres.EventFilter) ([]domain.Event, error)
}

// ImportStore records CSV imports.
type ImportStore interface {
	Create(ctx context.Context, l *postgres.ImportLog) error
}

// OutboxStore writes notification outbox events from handler code that does
// not have an open transaction (best-effort, same as Events.Publish pattern).
type OutboxStore interface {
	InsertEvent(ctx context.Context, evt *domain.OutboxEvent) error
}

// UserStore manages users.
type UserStore interface {
	Create(ctx context.Context, u *domain.User) error
	GetByPhone(ctx context.Context, phone string) (*domain.User, error)
	GetByPropertyAndRole(ctx context.Context, propertyID uuid.UUID, role domain.Role) ([]domain.User, error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.User, error)
	SetPropertyID(ctx context.Context, userID, propertyID uuid.UUID) error
}

// PreferencesStore manages user preferences.
type PreferencesStore interface {
	GetByUserID(ctx context.Context, userID uuid.UUID) (*domain.UserPreferences, error)
	Upsert(ctx context.Context, userID uuid.UUID, locale *string, theme *string) (*domain.UserPreferences, error)
}

// AadhaarDecoder is optional override for tests.
type AadhaarDecoder func(raw string) (aadhaar.AadhaarData, bool, error)

// CSVParser is optional override for tests.
type CSVParser func(r io.Reader) ([]csv.Row, error)

type JoinService interface {
	LookupInvite(ctx context.Context, code string) (*domain.Property, error)
	EnsurePending(ctx context.Context, user *domain.User, propertyID uuid.UUID, slotInviteID *uuid.UUID) (*domain.JoinRequest, error)
	SetProfile(ctx context.Context, userID uuid.UUID, name string, aadhaarLast4 *string) (*domain.JoinRequest, error)
	CompleteOnboarding(ctx context.Context, userID uuid.UUID, in joinsvc.ProfileInput) (*domain.JoinRequest, *domain.Tenant, error)
	Me(ctx context.Context, userID uuid.UUID) (*domain.JoinRequest, error)
	List(ctx context.Context, propertyID uuid.UUID, status *domain.JoinStatus) ([]domain.JoinRequest, error)
	Activate(ctx context.Context, propertyID, joinID uuid.UUID, in joinsvc.ActivateInput) (*domain.Tenant, error)
	Reject(ctx context.Context, propertyID, joinID uuid.UUID) error
	BindSlotInvite(ctx context.Context, userID uuid.UUID, slotInviteID uuid.UUID) error
	BuildOnboardingState(ctx context.Context, user *domain.User, kycVerified bool, kycGatePassed bool) (*joinsvc.OnboardingState, error)
}

// WaitlistAdmissionService manages room waitlists and bound slot offers (P1).
type WaitlistAdmissionService interface {
	Join(ctx context.Context, propertyID, roomID, userID uuid.UUID, phone string) (*domain.RoomWaitlistEntry, error)
	List(ctx context.Context, propertyID, roomID uuid.UUID) ([]domain.RoomWaitlistEntry, error)
	OfferNext(ctx context.Context, propertyID, roomID uuid.UUID, actorID uuid.UUID) (*waitlist.OfferResult, error)
	AcceptOffer(ctx context.Context, userID uuid.UUID, phone, inviteCode string, updateJoin func(ctx context.Context, slotInviteID uuid.UUID) error) (*domain.SlotInvite, error)
}

// OnboardingSettingsStore reads and updates property onboarding settings.
type OnboardingSettingsStore interface {
	Get(ctx context.Context, propertyID uuid.UUID) (*domain.PropertyOnboardingSettings, error)
	Update(ctx context.Context, propertyID uuid.UUID, patch postgres.OnboardingSettingsPatch) (*domain.PropertyOnboardingSettings, error)
}

// JoinIdempotencyStore stores POST /join replay responses.
type JoinIdempotencyStore interface {
	Get(ctx context.Context, userID uuid.UUID, key string) ([]byte, error)
	Put(ctx context.Context, userID uuid.UUID, key string, body []byte) error
}

type ReportStore interface {
	Create(ctx context.Context, p *domain.PaymentReport) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.PaymentReport, error)
	GetByIDForUpdate(ctx context.Context, id uuid.UUID) (*domain.PaymentReport, error)
	GetByUPITxnID(ctx context.Context, txnID string) (*domain.PaymentReport, error)
	ListByProperty(ctx context.Context, propertyID uuid.UUID, status *domain.PaymentReportStatus) ([]domain.PaymentReport, error)
	UpdateReview(ctx context.Context, p *domain.PaymentReport) error
	HasImageWithHash(ctx context.Context, propertyID uuid.UUID, hash string) (bool, error)
}

type IntentStore interface {
	GetByOrderID(ctx context.Context, orderID string) (*domain.PaymentIntent, error)
	GetByCFPaymentID(ctx context.Context, cfID string) (*domain.PaymentIntent, error)
	MarkPaid(ctx context.Context, id uuid.UUID, cfPaymentID string) error
	GetDuesSnapshot(ctx context.Context, intentID uuid.UUID) ([]domain.PaymentIntentDue, error)
	LatestOpenForDue(ctx context.Context, dueID uuid.UUID) (*domain.PaymentIntent, error)
}

// WebhookIntentLookup resolves payment intents by provider order ID for
// unauthenticated webhook callbacks that arrive without a property context.
type WebhookIntentLookup interface {
	GetByOrderID(ctx context.Context, orderID string) (*domain.PaymentIntent, error)
}

// WebhookDueLookup resolves dues by ID for unauthenticated webhook callbacks
// that arrive without a property context.
type WebhookDueLookup interface {
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Due, error)
}

// IntentLifecycle manages payment intent status transitions, retries, and verification lookups.
type IntentLifecycle interface {
	RecordAttemptFailed(ctx context.Context, orderID, cfPaymentID string) error
	MarkSettled(ctx context.Context, intentID uuid.UUID, cfPaymentID string) error
	ReusableSessionForDue(ctx context.Context, dueID uuid.UUID, minRemaining time.Duration) (*domain.PaymentIntent, error)
	IntentToVerify(ctx context.Context, orderID string) (*domain.PaymentIntent, error)
	IntentToVerifyForDue(ctx context.Context, dueID uuid.UUID) (*domain.PaymentIntent, error)
}

type PaymentLookup interface {
	GetByUPITxnID(ctx context.Context, txnID string) (*domain.Payment, error)
}

// InviteResolver maps invite codes to properties and optional slot invites.
type InviteResolver interface {
	Resolve(ctx context.Context, code string) (*domain.InviteResolution, error)
}

// ReferralAdmissionService manages first-rent referral bind and settlement (P1).
type ReferralAdmissionService interface {
	CreateForTenant(ctx context.Context, propertyID, referrerTenantID uuid.UUID, phone, name string, dest domain.ReferralRewardDestination) (*domain.ReferralAdmission, error)
	CreateOffline(ctx context.Context, propertyID uuid.UUID, joinerPhone, joinerName, externalPhone, externalName string, dest domain.ReferralRewardDestination) (*domain.ReferralAdmission, error)
	ListByProperty(ctx context.Context, propertyID uuid.UUID) ([]domain.ReferralAdmission, error)
	ListByReferrerTenant(ctx context.Context, tenantID uuid.UUID) ([]domain.ReferralAdmission, error)
	ReverseFirstRentPayment(ctx context.Context, dueID, paymentID uuid.UUID) error
}

// SlotInviteService manages per-room admission invites (P0-B).
type SlotInviteService interface {
	Create(ctx context.Context, in slotinvite.CreateInput) (*domain.SlotInvite, error)
	List(ctx context.Context, propertyID uuid.UUID, status *domain.SlotInviteStatus) ([]domain.SlotInvite, error)
	Revoke(ctx context.Context, propertyID, inviteID, actor uuid.UUID) (*domain.SlotInvite, error)
}

// ManagerCapabilityStore reads and writes ADR-032 grants. Nil checker fails closed (503) for managers.
type ManagerCapabilityStore interface {
	HasActive(ctx context.Context, propertyID, userID uuid.UUID, capability string) (bool, error)
	ListActive(ctx context.Context, propertyID, userID uuid.UUID) ([]string, error)
	Grant(ctx context.Context, propertyID, userID uuid.UUID, capability string, grantedBy uuid.UUID) error
	Revoke(ctx context.Context, propertyID, userID uuid.UUID, capability string) error
	RevokeAll(ctx context.Context, propertyID, userID uuid.UUID) error
}

type GatewayPaymentRepo interface {
	Create(ctx context.Context, p *domain.Payment) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Payment, error)
	GetByUPITxnID(ctx context.Context, txnID string) (*domain.Payment, error)
	GetByCFPaymentID(ctx context.Context, cfID string) (*domain.Payment, error)
	RecordProcessedEvent(ctx context.Context, provider, eventType, providerRefID, eventStatus string) (bool, error)
	DeleteProcessedEvent(ctx context.Context, provider, eventType, providerRefID string) error
	HasProcessedEvent(ctx context.Context, provider, eventType, providerRefID, eventStatus string) (bool, error)
	CreateAllocation(ctx context.Context, paymentID, dueID uuid.UUID, amountPaise int64) error
	ListAllocationsByPayment(ctx context.Context, paymentID uuid.UUID) ([]domain.PaymentAllocation, error)
	CreateWebhookEvent(ctx context.Context, evt *domain.WebhookEvent) error
	UpdateWebhookEventStatus(ctx context.Context, id uuid.UUID, status string, errMsg *string) error
	RecordUnmatchedReceipt(ctx context.Context, orderID, cfPaymentID string, intentID *uuid.UUID, amountPaise int64, failureReason string, payload []byte) error
	GetRefundByID(ctx context.Context, id uuid.UUID) (*domain.GatewayRefund, error)
	GetRefundByCFRefundID(ctx context.Context, cfRefundID string) (*domain.GatewayRefund, error)
	GetRefundByReference(ctx context.Context, ref string) (*domain.GatewayRefund, error)
	GetRefundByPaymentAndIdempotency(ctx context.Context, paymentID uuid.UUID, idempotencyKey string) (*domain.GatewayRefund, error)
	GetPaymentRefundedPaise(ctx context.Context, paymentID uuid.UUID) (int64, error)
	ListRefundsByPayment(ctx context.Context, paymentID uuid.UUID) ([]domain.GatewayRefund, error)
	CreateOrUpdateRefund(ctx context.Context, ref *domain.GatewayRefund) error
	CreateRefundAllocation(ctx context.Context, alloc *domain.RefundAllocation) error
	GetDueNetPaidPaise(ctx context.Context, dueID uuid.UUID) (int64, error)
	GetDueUnreservedPaidPaise(ctx context.Context, dueID uuid.UUID) (int64, error)
	GetPaymentDueRefundedPaise(ctx context.Context, paymentID, dueID, excludeRefundID uuid.UUID) (int64, error)
	ListStaleNonTerminalRefunds(ctx context.Context, olderThan time.Time) ([]domain.GatewayRefund, error)
}

// WebhookIdempotencyStore coordinates atomic lease-backed webhook idempotency claims.
type WebhookIdempotencyStore interface {
	Claim(ctx context.Context, provider, idempotencyKey, payloadHash string, leaseDuration time.Duration) (postgres.WebhookClaimResult, error)
	Complete(ctx context.Context, provider, idempotencyKey string, fenceToken uuid.UUID, responseStatus int) error
	ReleaseFailed(ctx context.Context, provider, idempotencyKey string, fenceToken uuid.UUID, errMsg string) error
}

// UnmatchedReceiptStore manages unmatched and unapplied gateway receipts requiring owner resolution.
type UnmatchedReceiptStore interface {
	GetUnmatchedReceiptByID(ctx context.Context, id uuid.UUID) (*domain.UnmatchedGatewayReceipt, error)
	GetUnmatchedReceiptByPaymentID(ctx context.Context, paymentID uuid.UUID) (*domain.UnmatchedGatewayReceipt, error)
	GetUnmatchedReceiptByProviderPaymentID(ctx context.Context, provider, providerPaymentID string) (*domain.UnmatchedGatewayReceipt, error)
	ListUnmatchedReceipts(ctx context.Context, propertyID uuid.UUID, status string) ([]domain.UnmatchedGatewayReceipt, error)
	ListUnmatchedReceiptsByTenant(ctx context.Context, tenantID uuid.UUID) ([]domain.UnmatchedGatewayReceipt, error)
	ResolveUnmatchedReceiptAsCredit(ctx context.Context, receiptID uuid.UUID, resolvedBy uuid.UUID, idempotencyKey string, notes string) (*domain.Payment, error)
	MarkUnmatchedReceiptResolving(ctx context.Context, receiptID uuid.UUID, idempotencyKey string, notes string) error
	LinkUnmatchedReceiptRefund(ctx context.Context, receiptID uuid.UUID, refundID uuid.UUID) error
	LinkUnmatchedReceiptPayment(ctx context.Context, receiptID uuid.UUID, paymentID uuid.UUID) error
	MarkUnmatchedReceiptHeldNotified(ctx context.Context, receiptID uuid.UUID) error
	MarkUnmatchedReceiptResolutionNotified(ctx context.Context, receiptID uuid.UUID) error
}

type CashfreeClient interface {
	CreateRefund(ctx context.Context, orderID, refundID string, amountPaise int64, reason, idempotencyKey string) (*cashfree.RefundDetails, error)
	FetchRefundStatus(ctx context.Context, orderID, refundID string) (*cashfree.RefundDetails, error)
	FetchSuccessfulPayment(ctx context.Context, orderID string) (cfPaymentID, bankRef string, amountPaise int64, ok bool, err error)
	CancelRefund(ctx context.Context, orderID, refundID, remarks string) (*cashfree.RefundDetails, error)
	IsSandbox() bool
}

// BankAccountVerifier provides synchronous penny-drop bank account verification.
type BankAccountVerifier interface {
	VerifyBankAccountSync(ctx context.Context, req cashfree.BankAccountVerificationRequest) (*cashfree.BankAccountVerificationResult, error)
}

// RefundApprovalStore manages maker-checker requests and atomic approvals for refunds.
type RefundApprovalStore interface {
	CreateRequest(ctx context.Context, req *domain.RefundApprovalRequest) error
	GetRequestByID(ctx context.Context, id uuid.UUID) (*domain.RefundApprovalRequest, error)
	GetRequestByPaymentAndIdempotency(ctx context.Context, paymentID uuid.UUID, idempotencyKey string) (*domain.RefundApprovalRequest, error)
	ListRequestsByPayment(ctx context.Context, paymentID uuid.UUID) ([]domain.RefundApprovalRequest, error)
	ListRequestsByProperty(ctx context.Context, propertyID uuid.UUID, status string) ([]domain.RefundApprovalRequest, error)
	UpdateRequest(ctx context.Context, req *domain.RefundApprovalRequest) error
	RecordApprovalAtomic(ctx context.Context, requestID uuid.UUID, decision domain.RefundApprovalDecision, requiredApprovals int, onApproved func(tx pgx.Tx, req *domain.RefundApprovalRequest) error) (*domain.RefundApprovalRequest, error)
	RejectRequestAtomic(ctx context.Context, requestID uuid.UUID, rejecterID uuid.UUID, reason string) (*domain.RefundApprovalRequest, error)
}

// KYCSvc is set to a *kyc.Service in production. Optional — if nil the KYC
// routes respond 503 with a clear message so the rest of the app keeps running.
// (Field declaration only; the interface is defined above.)

type BankTransactionStore interface {
	InsertTransaction(ctx context.Context, tx pgx.Tx, txn *domain.BankTransaction) (bool, error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.BankTransaction, error)
	GetByPropertyAndID(ctx context.Context, propertyID, id uuid.UUID) (*domain.BankTransaction, error)
	ListByProperty(ctx context.Context, propertyID uuid.UUID, filter domain.BankTransactionFilter) ([]*domain.BankTransaction, int, error)
	UpdateStatus(ctx context.Context, tx pgx.Tx, id uuid.UUID, status domain.BankTransactionStatus, matchedDueID *uuid.UUID, matchedBy *uuid.UUID, matchedAt *time.Time, journalEntryID *uuid.UUID) error
	Reclassify(ctx context.Context, tx pgx.Tx, id uuid.UUID, classification string, journalEntryID *uuid.UUID) error
}

// BankTransactionAtomicExecutor performs single-transaction FOR UPDATE bank statement
// mutations together with ledger journal writes (F-P1-18).
type BankTransactionAtomicExecutor interface {
	ClassifyAtomic(ctx context.Context, propertyID, txnID uuid.UUID, classification string, lines []domain.JournalLine) (*domain.BankTransaction, bool, error)
	RefundAtomic(ctx context.Context, propertyID, txnID, actorID uuid.UUID, at time.Time, lines []domain.JournalLine) (*domain.BankTransaction, bool, error)
	ConfirmMatchAtomic(ctx context.Context, propertyID, txnID, dueID, actorID uuid.UUID, at time.Time, lines []domain.JournalLine, settleFn func(ctx context.Context, tx pgx.Tx, txn *domain.BankTransaction) (*domain.Payment, error)) (*domain.BankTransaction, *domain.Payment, bool, error)
}

type BankAccountStore interface {
	Create(ctx context.Context, acct *domain.BankAccount) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.BankAccount, error)
	ListByProperty(ctx context.Context, propertyID uuid.UUID) ([]*domain.BankAccount, error)
	Deactivate(ctx context.Context, id uuid.UUID) error
}

type SettlementBalancerStore interface {
	UpsertDailyBalance(ctx context.Context, bal *domain.DailySettlementBalance) error
	GetDailyBalance(ctx context.Context, propertyID uuid.UUID, reconDate time.Time) (*domain.DailySettlementBalance, error)
	ListDailyBalances(ctx context.Context, propertyID uuid.UUID, limit, offset int) ([]*domain.DailySettlementBalance, error)
	ComputeDayAggregates(ctx context.Context, propertyID uuid.UUID, reconDate time.Time) (*domain.DailySettlementBalance, error)
}

type SettlementReconcilerService interface {
	ReconcileWebhookSettlement(ctx context.Context, rec *cashfree.SettlementWebhookRecord) (*domain.GatewaySettlement, error)
}

type CalendarTokenStore interface {
	InsertToken(ctx context.Context, propertyID uuid.UUID, tokenHash string, expiresAt time.Time) error
	GetActiveToken(ctx context.Context, propertyID uuid.UUID) (exists bool, expiresAt time.Time, err error)
	GetTokenRevocation(ctx context.Context, propertyID uuid.UUID, tokenHash string) (revoked bool, exists bool, err error)
	RevokeTokens(ctx context.Context, propertyID uuid.UUID) (int64, error)
}

// PayoutBatchStore defines batch reading operations needed by payout handlers.
type PayoutBatchStore interface {
	GetBatchByID(ctx context.Context, id uuid.UUID) (*domain.PayoutBatch, error)
}

// PayoutWebhookStore defines the store interface required by the Cashfree payout webhook handler.
type PayoutWebhookStore interface {
	GetPayoutItemByID(ctx context.Context, id uuid.UUID) (*domain.PayoutItem, error)
	GetBatchByID(ctx context.Context, id uuid.UUID) (*domain.PayoutBatch, error)
	GetPayeeByID(ctx context.Context, id uuid.UUID) (*domain.PayoutPayee, error)
	UpdatePayoutItemStatusTx(ctx context.Context, tx pgx.Tx, itemID uuid.UUID, status domain.PayoutItemStatus, cfTransferID, utr *string, settledAt *time.Time, failureReason *string) error
	UpdateBatchStatusFromItemsTx(ctx context.Context, tx pgx.Tx, batchID uuid.UUID) (*domain.PayoutBatch, error)
	SetBatchDispatchUnknown(ctx context.Context, batchID uuid.UUID, reason string) error
	RecordBatchRejectionObservation(ctx context.Context, batchID uuid.UUID, reason string) error
	SetBatchFailed(ctx context.Context, batchID uuid.UUID, reason string) error
}

// PayoutOutboxReconciler is an optional extension of PayoutWebhookStore that
// atomically locks the payout item, enforces the transition table, and inserts
// ledger outbox events in the same database transaction.
type PayoutOutboxReconciler interface {
	ReconcilePayoutItemTx(ctx context.Context, tx pgx.Tx, params domain.PayoutReconcileParams) (*domain.PayoutReconcileResult, error)
}

// PayoutBulkRejectionRecorder is an optional extension of PayoutWebhookStore that
// atomically resolves batch property scope, records the reconciliation incident
// and batch note, and enqueues the owner notification outbox event in one transaction.
type PayoutBulkRejectionRecorder interface {
	RecordBulkBatchRejectionAtomic(ctx context.Context, batchID uuid.UUID, incidentType, details string, outboxPayload []byte) error
}

// PayoutPlatformStore defines cross-property payout operations for platform operations.
type PayoutPlatformStore interface {
	ListPayoutExceptions(ctx context.Context, limit, offset int) ([]domain.PayoutExceptionItem, error)
	ListAllPayoutBatches(ctx context.Context, status *domain.PayoutBatchStatus, limit, offset int) ([]domain.PayoutBatch, error)
	GetBatchByIDCrossProperty(ctx context.Context, id uuid.UUID) (*domain.PayoutBatch, error)
	ListPayoutItemsByBatchCrossProperty(ctx context.Context, batchID uuid.UUID) ([]domain.PayoutItem, error)
	ReconcilePayoutItemManual(ctx context.Context, itemID uuid.UUID, newStatus domain.PayoutItemStatus, cfTransferID, utr *string, settledAt *time.Time, failureReason *string, operatorID uuid.UUID, notes string) (*domain.PayoutItem, error)
	CreatePayoutReconciliationCase(ctx context.Context, params domain.CreatePayoutReconciliationCaseParams) (*domain.PlatformPayoutReconciliationCase, error)
	GetPayoutReconciliationCase(ctx context.Context, caseID uuid.UUID) (*domain.PlatformPayoutReconciliationCase, error)
	ListPayoutReconciliationCases(ctx context.Context, status *domain.PayoutReconciliationCaseStatus, limit, offset int) ([]domain.PlatformPayoutReconciliationCase, error)
	ApprovePayoutReconciliationCase(ctx context.Context, caseID uuid.UUID, checkerID uuid.UUID, checkerNotes string) (*domain.PayoutItem, error)
	RejectPayoutReconciliationCase(ctx context.Context, caseID uuid.UUID, checkerID uuid.UUID, rejectionReason string) (*domain.PlatformPayoutReconciliationCase, error)
	ListPayoutReconciliationCaseEvents(ctx context.Context, caseID uuid.UUID) ([]domain.PayoutReconciliationCaseEvent, error)
}

// PayoutBatchApprovalStore is the optional extension implemented by platform payout
// stores to enforce two-person maker-checker batch release approval (ADR-009 amendment).
type PayoutBatchApprovalStore interface {
	CreatePayoutBatchApprovalCase(ctx context.Context, params domain.CreatePayoutBatchApprovalCaseParams) (*domain.PlatformPayoutBatchApprovalCase, error)
	ListPayoutBatchApprovalCases(ctx context.Context, status *domain.PayoutBatchApprovalCaseStatus, limit, offset int) ([]domain.PlatformPayoutBatchApprovalCase, error)
	GetPayoutBatchApprovalCase(ctx context.Context, caseID uuid.UUID) (*domain.PlatformPayoutBatchApprovalCase, error)
	ApprovePayoutBatchApprovalCase(ctx context.Context, caseID uuid.UUID, checkerID uuid.UUID, checkerNotes string) (*domain.PayoutBatch, error)
	RejectPayoutBatchApprovalCase(ctx context.Context, caseID uuid.UUID, checkerID uuid.UUID, rejectionReason string) (*domain.PlatformPayoutBatchApprovalCase, error)
	HasApprovedBatchApprovalCase(ctx context.Context, batchID uuid.UUID) (bool, error)
}

// SignedPayoutBatchApprovalStore extends PayoutBatchApprovalStore so platform-ops approval
// atomically persists an HMAC-signed payout_approval_snapshots row required by PayoutDispatcher.
type SignedPayoutBatchApprovalStore interface {
	ApprovePayoutBatchApprovalCaseSigned(ctx context.Context, caseID uuid.UUID, checkerID uuid.UUID, checkerNotes string, signingKey []byte, keyID string) (*domain.PayoutBatch, error)
}

// PaymentIntentQuarantineStore defines store operations for reading quarantined payment orders.
type PaymentIntentQuarantineStore interface {
	CountNeedsReviewByProperty(ctx context.Context, propertyID uuid.UUID) (int, error)
	ListByProperty(ctx context.Context, propertyID uuid.UUID, status string, limit int) ([]domain.PaymentIntentQuarantine, error)
}

// PlatformRefundRecoveryService defines platform-ops dead-letter refund recovery operations.
type PlatformRefundRecoveryService interface {
	ListDeadLetters(ctx context.Context, filter domain.PlatformRefundDeadLetterFilter) ([]domain.PlatformRefundDeadLetterItem, int, error)
	GetDeadLetter(ctx context.Context, commandID int64) (*domain.PlatformRefundDeadLetterDetail, error)
	ReconcileDeadLetter(ctx context.Context, actorID uuid.UUID, commandID int64, req domain.PlatformRefundReconcileRequest) (*domain.PlatformRefundRecoveryResult, error)
	RequeueDeadLetter(ctx context.Context, actorID uuid.UUID, commandID int64, req domain.PlatformRefundRequeueRequest) (*domain.PlatformRefundRecoveryResult, error)
}
