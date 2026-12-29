package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/crypto"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/invite"
	"github.com/pg-cashflow/pg-go/internal/mailer"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/sms"
)

const (
	OTPTTL              = 5 * time.Minute
	OTPRateWindow       = 10 * time.Minute
	OTPMaxPerWindow     = 3
	OTPMaxAttempts      = 5
	OTPCooldownWindow   = 30 * time.Second
	PurposeBulkMarkPaid = "bulk_mark_paid"
)

var (
	ErrRateLimited                  = errors.New("otp rate limit exceeded")
	ErrInvalidOTP                   = errors.New("invalid otp")
	ErrOTPExpired                   = errors.New("otp expired")
	ErrOTPLocked                    = errors.New("otp locked")
	ErrNoAccount                    = errors.New("no account for phone")
	ErrInvalidInvite                = errors.New("invalid invite code")
	ErrTenantVacated                = errors.New("tenant vacated")
	ErrInvalidFirebaseToken         = errors.New("invalid firebase token")
	ErrFirebaseNotConfigured        = errors.New("firebase auth not configured")
	ErrEmailNotVerified             = errors.New("firebase email not verified")
	ErrNoDeliveryChannel            = errors.New("no delivery channel configured for otp")
	ErrStaleAuthToken               = errors.New("auth token is stale: fresh re-authentication required")
	ErrRefreshTokenExpired          = errors.New("refresh token expired")
	ErrNoCurrentSession             = errors.New("cannot identify current session")
	ErrSessionNotFound              = errors.New("session not found")
	ErrSessionRepositoryUnavailable = errors.New("session repository unavailable")
	ErrAccountReLinkDenied          = errors.New("auth: account re-link denied")
	ErrAccessRevoked                = errors.New("auth: account disabled or access revoked")
	ErrIdentityMergeRequired        = errors.New("auth: identity merge required")
	ErrIdentityAlreadyLinked        = errors.New("auth: identity already linked to another user")
	ErrRateLimiterUnavailable       = errors.New("auth: rate limiter unavailable")
)

// RateLimitError conveys the remaining duration until retry is permitted.
type RateLimitError struct {
	Message    string
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return ErrRateLimited.Error()
}

func (e *RateLimitError) Is(target error) bool {
	return target == ErrRateLimited
}

// FirebaseTokenVerifier validates Firebase ID tokens (implemented by FirebaseVerifier).
type FirebaseTokenVerifier interface {
	IdentityFromIDToken(ctx context.Context, idToken string) (FirebaseIdentity, error)
}

// PhoneLimiter checks rate limits per normalized identity (phone or email) before
// expensive provisioning operations. Infrastructure errors must be returned so callers fail closed.
type PhoneLimiter interface {
	Allow(ctx context.Context, identity string) (bool, error)
}

// Service handles OTP request/verify and JWT issuance.
// Rate limits live here (not in HTTP middleware).
type Service struct {
	otp                 OTPRepository
	users               UserRepository
	tenants             TenantRepository
	properties          PropertyRepository
	gateway             sms.SMSGateway
	mailer              mailer.Mailer
	firebase            FirebaseTokenVerifier
	refreshRepo         RefreshTokenRepository
	inviteResolver      InviteCodeResolver
	phoneLimiter        PhoneLimiter
	mfaRepo             MFARepository
	mfaKey              []byte
	mfaLegacyKey        []byte
	otpSecret           string
	jwtSecret           string
	refreshGraceKey     string
	requireRefreshGrace bool
	auditHMACKey        string
	atomicAudit         AtomicAuthAudit
	cooldownWindow      time.Duration
}

// InviteCodeResolver resolves property vs slot invite codes (P0-B).
type InviteCodeResolver interface {
	Resolve(ctx context.Context, code string) (*domain.InviteResolution, error)
}

func NewService(
	otp OTPRepository,
	users UserRepository,
	tenants TenantRepository,
	properties PropertyRepository,
	gateway sms.SMSGateway,
	otpSecret, jwtSecret string,
) *Service {
	return &Service{
		otp:            otp,
		users:          users,
		tenants:        tenants,
		properties:     properties,
		gateway:        gateway,
		otpSecret:      otpSecret,
		jwtSecret:      jwtSecret,
		cooldownWindow: OTPCooldownWindow,
	}
}

// SetCooldownWindow overrides the minimum cooldown between OTP requests (useful for testing).
func (s *Service) SetCooldownWindow(d time.Duration) {
	s.cooldownWindow = d
}

// SetMailer sets the HTML email mailer for dual-channel OTP delivery and fallback.
func (s *Service) SetMailer(m mailer.Mailer) {
	s.mailer = m
}

// SetRefreshTokenRepo enables refresh token family rotation and persistence.
func (s *Service) SetRefreshTokenRepo(r RefreshTokenRepository) {
	s.refreshRepo = r
}

// SetRefreshGraceKey sets the independent key used to protect refresh-token grace recovery payloads.
func (s *Service) SetRefreshGraceKey(key string) {
	s.refreshGraceKey = key
}

// SetRequireRefreshGraceKey enforces that an independent refresh grace key is configured
// without falling back to jwtSecret (used in production and staging).
func (s *Service) SetRequireRefreshGraceKey(require bool) {
	s.requireRefreshGrace = require
}

// SetAuditHMACKey sets the independent HMAC key used for durable auth audit fingerprints.
func (s *Service) SetAuditHMACKey(key string) {
	s.auditHMACKey = strings.TrimSpace(key)
}

type auditedHookRefreshRepo interface {
	StoreRefreshTokenWithAuditHook(ctx context.Context, rt *domain.RefreshToken, ev postgres.AuthAuditEvent, auditTxFn func(ctx context.Context, tx pgx.Tx, ev postgres.AuthAuditEvent) (func(), error)) (func(), error)
	RotateTokenWithAuditHookTx(ctx context.Context, oldHash string, newRT *domain.RefreshToken, successEv, replayEv *postgres.AuthAuditEvent, auditTxFn func(ctx context.Context, tx pgx.Tx, ev postgres.AuthAuditEvent) (func(), error)) (*domain.RefreshToken, func(), error)
}

// ValidateAtomicAuditDependencies verifies that the service is wired with AtomicAuthAudit
// and all required audited repository capabilities for fail-closed operation.
func (s *Service) ValidateAtomicAuditDependencies() error {
	if s == nil || s.atomicAudit == nil {
		return ErrAtomicAuditUnavailable
	}
	if _, ok := s.refreshRepo.(auditedHookRefreshRepo); !ok {
		return fmt.Errorf("%w: refresh repository does not support atomic audit hooks", ErrAtomicAuditUnavailable)
	}
	if _, ok := s.users.(AtomicUserIdentityRepository); !ok {
		return fmt.Errorf("%w: user repository does not support atomic identity audit hooks", ErrAtomicAuditUnavailable)
	}
	return nil
}

type auditedRefreshRepo interface {
	RevokeFamilyWithAudit(ctx context.Context, familyID uuid.UUID, ev postgres.AuthAuditEvent) error
	RevokeFamilyByUserWithAudit(ctx context.Context, userID, familyID uuid.UUID, ev postgres.AuthAuditEvent) error
	RevokeAllExceptFamilyWithAudit(ctx context.Context, userID, exceptFamilyID uuid.UUID, ev postgres.AuthAuditEvent) ([]uuid.UUID, error)
}

func (s *Service) auditIdentityFingerprint(user *domain.User) string {
	if user == nil || s.auditHMACKey == "" {
		return ""
	}
	if strings.TrimSpace(user.Phone) != "" {
		return postgres.AuthAuditFingerprint(s.auditHMACKey, "phone", user.Phone)
	}
	if strings.TrimSpace(user.Email) != "" {
		return postgres.AuthAuditFingerprint(s.auditHMACKey, "email", user.Email)
	}
	return ""
}

func (s *Service) auditIPFingerprint(ip string) string {
	if s.auditHMACKey == "" {
		return ""
	}
	return postgres.AuthAuditFingerprint(s.auditHMACKey, "client_ip", ip)
}

// SetFirebaseVerifier enables POST /auth/firebase token exchange.
// SetInviteResolver enables slot invite code resolution during tenant provisioning.
func (s *Service) SetInviteResolver(r InviteCodeResolver) {
	s.inviteResolver = r
}

func (s *Service) SetFirebaseVerifier(v FirebaseTokenVerifier) {
	s.firebase = v
}

// SetPhoneLimiter sets the per-phone rate limiter.
func (s *Service) SetPhoneLimiter(l PhoneLimiter) {
	s.phoneLimiter = l
}

// RequestOTP generates, stores (hashed), and SMS-sends an OTP with login copy.
// Max 3 requests per phone per 10 minutes.
func (s *Service) RequestOTP(ctx context.Context, phone string) error {
	return s.RequestOTPWithPurpose(ctx, phone, "login")
}

// RequestStepUpOTPWithChannel generates, stores, and delivers an OTP via the appropriate active channel.
// Rate limiting is strictly bound to the canonical user phone identity, preventing channel-hopping resets.
func (s *Service) RequestStepUpOTPWithChannel(ctx context.Context, phone, purpose string, batchID *uuid.UUID) (string, string, error) {
	normPhone := NormalizePhone(phone)
	if normPhone != "" {
		phone = normPhone
	}
	if purpose == "" {
		purpose = "login"
	}

	// Prevent cost and enumeration abuse: for login OTP, verify account exists.
	if purpose == "login" && !s.hasAccount(ctx, phone) {
		// Return empty for anti-enumeration, skip DB insert and dispatch.
		return "", "", nil
	}

	guardianSMSOnly := strings.HasPrefix(purpose, "guardian_consent:")

	// Check if user has an email on file (skipped for guardian SMS-only OTP):
	var userEmail string
	if !guardianSMSOnly && s.users != nil {
		if u, err := s.users.GetByPhone(ctx, phone); err == nil && u != nil {
			userEmail = strings.TrimSpace(u.Email)
		}
	}
	if !guardianSMSOnly && userEmail == "" && s.properties != nil {
		if p, err := s.properties.GetByOwnerPhone(ctx, phone); err == nil && p != nil {
			userEmail = strings.TrimSpace(p.OwnerEmail)
		}
	}

	// Determine active delivery channel. Both checks follow the same
	// shape deliberately: an interface holding a Noop* value is non-nil,
	// so "!= nil" alone cannot distinguish "configured" from "discarding
	// silently" for either provider. Treating that distinction correctly
	// for SMS but not for the mailer was the root cause of REQ-SEC note
	// (silent step-up OTP loss) -- keep them symmetric.
	smsAvailable := s.gateway != nil
	if _, isNoop := s.gateway.(sms.NoopGateway); isNoop {
		smsAvailable = false
	}

	mailAvailable := !mailer.IsNoop(s.mailer)

	channel := "sms"
	destination := phone

	// Guardian consent OTP must use SMS to the guardian phone only — never email fallback.
	if guardianSMSOnly {
		if !smsAvailable {
			return "", "", ErrNoDeliveryChannel
		}
		channel = "sms"
		destination = phone
	} else if (!smsAvailable || purpose == "payout_approval") && userEmail != "" && mailAvailable {
		channel = "email"
		destination = userEmail
	} else if smsAvailable {
		channel = "sms"
		destination = phone
	} else if userEmail != "" && mailAvailable {
		channel = "email"
		destination = userEmail
	} else {
		// No real delivery channel configured. Fail closed loud.
		return "", "", ErrNoDeliveryChannel
	}

	code, err := GenerateOTP()
	if err != nil {
		return "", "", err
	}

	req := &postgres.OTPRequest{
		Phone:       phone,
		OTPHash:     HashOTP(s.otpSecret, code),
		Attempts:    0,
		ExpiresAt:   time.Now().UTC().Add(OTPTTL),
		Used:        false,
		Purpose:     purpose,
		BatchID:     batchID,
		Channel:     channel,
		Destination: destination,
	}
	// Atomically enforce cooldown and window rate limits under transactional advisory lock.
	if err := s.otp.CreateWithQuota(ctx, req, OTPRateWindow, OTPMaxPerWindow, s.cooldownWindow); err != nil {
		if errors.Is(err, postgres.ErrRateLimited) || errors.Is(err, ErrRateLimited) {
			var pgRLE *postgres.RateLimitError
			if errors.As(err, &pgRLE) {
				return "", "", &RateLimitError{Message: ErrRateLimited.Error(), RetryAfter: pgRLE.RetryAfter}
			}
			var authRLE *RateLimitError
			if errors.As(err, &authRLE) {
				return "", "", authRLE
			}
			return "", "", ErrRateLimited
		}
		return "", "", fmt.Errorf("store otp with quota: %w", err)
	}

	if channel == "email" {
		subject := fmt.Sprintf("Your PG Cashflow %s code", strings.ReplaceAll(purpose, "_", " "))
		switch purpose {
		case "payout_approval":
			subject = "Your PG Cashflow Payout Approval Code"
		case PurposeBulkMarkPaid:
			subject = "Your PG Cashflow Bulk Mark-Paid Verification Code"
		}
		body := fmt.Sprintf(
			"<h2>Verification Code</h2>"+
				"<p>Your %s verification code is: <b>%s</b></p>"+
				"<p>This code is valid for %d minutes. Do not share this code with anyone.</p>",
			strings.ReplaceAll(purpose, "_", " "), code, int(OTPTTL.Minutes()),
		)
		if err := s.mailer.Send(ctx, destination, subject, body); err != nil {
			return "", "", fmt.Errorf("send otp email: %w", err)
		}
		return channel, MaskEmail(destination), nil
	}

	// SMS channel:
	var msg string
	switch purpose {
	case "payout_approval":
		msg = fmt.Sprintf("Your payout approval code is %s. Valid for %d minutes.", code, int(OTPTTL.Minutes()))
	case PurposeBulkMarkPaid:
		msg = fmt.Sprintf("Your bulk mark-paid verification code is %s. Valid for %d minutes.", code, int(OTPTTL.Minutes()))
	default:
		msg = fmt.Sprintf("Your login OTP is %s. Valid for %d minutes.", code, int(OTPTTL.Minutes()))
	}

	if err := s.gateway.Send(ctx, destination, msg); err != nil {
		return "", "", fmt.Errorf("send otp sms: %w", err)
	}

	return channel, phone, nil
}

// RequestStepUpOTP generates, stores, and sends an OTP bound to purpose and optional batchID.
func (s *Service) RequestStepUpOTP(ctx context.Context, phone, purpose string, batchID *uuid.UUID) error {
	_, _, err := s.RequestStepUpOTPWithChannel(ctx, phone, purpose, batchID)
	return err
}

// RequestOTPWithPurpose generates, stores (hashed), and SMS-sends an OTP tailored to a specific purpose.
// Max 3 requests per phone per 10 minutes.
func (s *Service) RequestOTPWithPurpose(ctx context.Context, phone, purpose string) error {
	return s.RequestStepUpOTP(ctx, phone, purpose, nil)
}

// VerifyStepUpOTP validates an OTP for step-up reauthentication without issuing a new JWT.
// Marks the OTP as used to prevent replay attacks.
func (s *Service) VerifyStepUpOTP(ctx context.Context, phone, otp string) error {
	return s.VerifyStepUpOTPSpecific(ctx, phone, otp, "payout_approval", nil)
}

// VerifyStepUpOTPSpecific validates an OTP bound to purpose and optional batchID.
func (s *Service) VerifyStepUpOTPSpecific(ctx context.Context, phone, otp, purpose string, batchID *uuid.UUID) error {
	normPhone := NormalizePhone(phone)
	if normPhone != "" {
		phone = normPhone
	}
	req, err := s.otp.LatestUnusedByPurpose(ctx, phone, purpose, batchID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidOTP
		}
		return fmt.Errorf("load otp: %w", err)
	}

	if time.Now().UTC().After(req.ExpiresAt) {
		return ErrOTPExpired
	}
	if req.Attempts >= OTPMaxAttempts {
		return ErrOTPLocked
	}

	// Atomically consume attempt quota before comparing guess to prevent parallel bypass
	if err := s.otp.IncrementAttempts(ctx, req.ID); err != nil {
		if errors.Is(err, postgres.ErrOTPLocked) {
			return ErrOTPLocked
		}
		return fmt.Errorf("increment otp attempts: %w", err)
	}

	if !VerifyOTP(s.otpSecret, otp, req.OTPHash) {
		return ErrInvalidOTP
	}

	if err := s.otp.MarkUsed(ctx, req.ID); err != nil {
		if errors.Is(err, domain.ErrOTPAlreadyUsed) {
			return ErrInvalidOTP
		}
		return fmt.Errorf("mark otp used: %w", err)
	}

	return nil
}

func (s *Service) hasAccount(ctx context.Context, phone string) bool {
	if s.users == nil && s.tenants == nil && s.properties == nil {
		return true
	}
	norm := NormalizePhone(phone)
	if norm == "" {
		norm = phone
	}
	if s.users != nil {
		if _, err := s.users.GetByPhone(ctx, norm); err == nil {
			return true
		}
	}
	if s.properties != nil {
		if _, err := s.properties.GetByOwnerPhone(ctx, norm); err == nil {
			return true
		}
	}
	if s.tenants != nil {
		if t, err := s.tenants.GetByPhone(ctx, norm); err == nil && t != nil {
			if t.Status == domain.TenantStatusActive || t.Status == domain.TenantStatusPendingAllocation {
				return true
			}
		}
	}
	return false
}

// VerifyFirebaseAndIssueToken validates a Firebase ID token and returns an app JWT.
// inviteCode, when set, lets an unknown phone or email create a pending tenant user for that property.
func (s *Service) VerifyFirebaseAndIssueToken(ctx context.Context, idToken, inviteCode string) (string, *domain.User, error) {
	if s.firebase == nil {
		return "", nil, ErrFirebaseNotConfigured
	}
	ident, err := s.firebase.IdentityFromIDToken(ctx, idToken)
	if err != nil {
		return "", nil, err
	}
	ident.Phone = NormalizePhone(ident.Phone)
	ident.Email = strings.ToLower(strings.TrimSpace(ident.Email))

	if ident.UID == "" || (ident.Phone == "" && ident.Email == "") {
		return "", nil, ErrInvalidFirebaseToken
	}

	if ident.Phone != "" && s.phoneLimiter != nil {
		allowed, err := s.phoneLimiter.Allow(ctx, "phone:"+ident.Phone)
		if err != nil {
			return "", nil, fmt.Errorf("%w: %v", ErrRateLimiterUnavailable, err)
		}
		if !allowed {
			return "", nil, ErrRateLimited
		}
	}
	if ident.Email != "" && s.phoneLimiter != nil {
		allowed, err := s.phoneLimiter.Allow(ctx, "email:"+ident.Email)
		if err != nil {
			return "", nil, fmt.Errorf("%w: %v", ErrRateLimiterUnavailable, err)
		}
		if !allowed {
			return "", nil, ErrRateLimited
		}
	}

	// 1. Matched existing user by Firebase UID?
	user, err := s.users.GetByFirebaseUID(ctx, ident.UID)
	if err == nil {
		return s.finishLogin(ctx, user)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", nil, fmt.Errorf("get user by firebase uid: %w", err)
	}

	// 2. Matched existing user by phone?
	if ident.Phone != "" {
		user, err = s.users.GetByPhone(ctx, ident.Phone)
		if err == nil {
			if user.FirebaseUID != nil && *user.FirebaseUID != "" && *user.FirebaseUID != ident.UID {
				// Re-link attempt detected: phone matches, but Firebase UID differs.
				// Protect all accounts (owners, managers, and tenants) against SIM swaps and recycled phone numbers.
				// Any re-link requires an active verified matching email. Without it, account takeover via recycled SIM is denied.
				if user.Email == "" || !ident.EmailVerified || !strings.EqualFold(ident.Email, user.Email) {
					return "", nil, ErrAccountReLinkDenied
				}
				// Revoke prior access and refresh tokens for security
				if err := s.users.IncrementTokenVersion(ctx, user.ID); err != nil {
					return "", nil, fmt.Errorf("auth: relink token version increment: %w", err)
				}
				InvalidateTokenVersionCache(user.ID)
				user.TokenVersion++
				if s.refreshRepo != nil {
					if err := s.refreshRepo.RevokeUserTokens(ctx, user.ID); err != nil {
						return "", nil, fmt.Errorf("auth: relink session revocation: %w", err)
					}
				}
			}
			if err := s.linkIdentity(ctx, user.ID, ident, "signup"); err != nil {
				return "", nil, fmt.Errorf("link firebase uid: %w", err)
			}
			if user.FirebaseUID == nil || *user.FirebaseUID == "" {
				uid := ident.UID
				user.FirebaseUID = &uid
			}
			return s.finishLogin(ctx, user)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", nil, fmt.Errorf("get user by phone: %w", err)
		}
	}

	// 3. Matched existing user by email (only if email is verified)?
	if ident.Email != "" {
		if !ident.EmailVerified {
			return "", nil, ErrEmailNotVerified
		}
		user, err = s.users.GetByEmail(ctx, ident.Email)
		if err == nil {
			if user.FirebaseUID != nil && *user.FirebaseUID != "" && *user.FirebaseUID != ident.UID {
				// Do not silently overwrite an existing Firebase UID (e.g. Phone UID) on email match,
				// which would lock out Phone logins. Require explicit authenticated linking/merge.
				return "", nil, ErrIdentityMergeRequired
			}
			if err := s.linkIdentity(ctx, user.ID, ident, "signup"); err != nil {
				return "", nil, fmt.Errorf("link firebase uid: %w", err)
			}
			if user.FirebaseUID == nil || *user.FirebaseUID == "" {
				uid := ident.UID
				user.FirebaseUID = &uid
			}
			return s.finishLogin(ctx, user)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", nil, fmt.Errorf("get user by email: %w", err)
		}
	}

	// 4. Provisioning fallback for new users
	user, err = s.createUserForIdentity(ctx, ident, inviteCode)
	if err != nil {
		return "", nil, err
	}
	return s.finishLogin(ctx, user)
}

// VerifyFirebaseStepUp validates a Firebase ID token and ensures the token's auth_time is within maxAge.
func (s *Service) VerifyFirebaseStepUp(ctx context.Context, idToken string, maxAge time.Duration) (FirebaseIdentity, error) {
	if s.firebase == nil {
		return FirebaseIdentity{}, ErrFirebaseNotConfigured
	}
	ident, err := s.firebase.IdentityFromIDToken(ctx, idToken)
	if err != nil {
		return FirebaseIdentity{}, err
	}
	if ident.UID == "" {
		return FirebaseIdentity{}, ErrInvalidFirebaseToken
	}
	if maxAge > 0 {
		if ident.AuthTime.IsZero() || time.Since(ident.AuthTime) > maxAge {
			return ident, ErrStaleAuthToken
		}
	}
	return ident, nil
}

// IssueTokenForVerifiedPhone loads or creates the user for a verified phone and issues a JWT.
func (s *Service) IssueTokenForVerifiedPhone(ctx context.Context, phone string) (string, *domain.User, error) {
	normPhone := NormalizePhone(phone)
	user, err := s.users.GetByPhone(ctx, normPhone)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", nil, fmt.Errorf("get user: %w", err)
		}
		user, err = s.createUserForIdentity(ctx, FirebaseIdentity{Phone: normPhone}, "")
		if err != nil {
			return "", nil, err
		}
	}
	return s.finishLogin(ctx, user)
}

func (s *Service) finishLogin(ctx context.Context, user *domain.User) (string, *domain.User, error) {
	if user.IsDisabled() {
		return "", nil, ErrAccessRevoked
	}
	if user.Role == domain.RoleTenant && user.TenantID != nil {
		tenant, terr := s.tenants.GetByID(ctx, *user.TenantID)
		if terr != nil {
			return "", nil, fmt.Errorf("get tenant for user: %w", terr)
		}
		if !tenant.CanSignIn() {
			return "", nil, ErrTenantVacated
		}
	}

	if err := s.users.TouchLogin(ctx, user.ID); err != nil {
		return "", nil, fmt.Errorf("touch login: %w", err)
	}
	now := time.Now().UTC()
	user.LastLoginAt = &now

	var token string
	var err error
	if IsPrivilegedRole(user.Role) {
		token, err = IssueRestrictedPreMFAAccessToken(s.jwtSecret, user, nil)
	} else {
		token, err = IssueAccessToken(s.jwtSecret, user)
	}
	if err != nil {
		return "", nil, err
	}
	return token, user, nil
}

func (s *Service) createUserForIdentity(ctx context.Context, ident FirebaseIdentity, inviteCode string) (*domain.User, error) {
	// A. Owner match by verified email (with phone backfill for anti-divergence)
	if ident.Email != "" && ident.EmailVerified {
		prop, err := s.properties.GetByOwnerEmail(ctx, ident.Email)
		if err == nil {
			pid := prop.ID
			u := &domain.User{
				Phone:      NormalizePhone(prop.OwnerPhone),
				Email:      ident.Email,
				Role:       domain.RoleOwner,
				PropertyID: &pid,
			}
			setFirebaseUID(u, ident.UID)
			if err := s.safeCreateUser(ctx, u); err != nil {
				return nil, err
			}
			return u, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("get property by owner email: %w", err)
		}
	}

	// B. Owner match by phone (with email backfill for anti-divergence)
	if ident.Phone != "" {
		prop, err := s.properties.GetByOwnerPhone(ctx, ident.Phone)
		if err == nil {
			pid := prop.ID
			u := &domain.User{
				Phone:      ident.Phone,
				Email:      strings.ToLower(strings.TrimSpace(prop.OwnerEmail)),
				Role:       domain.RoleOwner,
				PropertyID: &pid,
			}
			setFirebaseUID(u, ident.UID)
			if err := s.safeCreateUser(ctx, u); err != nil {
				return nil, err
			}
			return u, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("get property by owner phone: %w", err)
		}

		// C. Tenant match by phone
		tenant, err := s.tenants.GetByPhone(ctx, ident.Phone)
		if err == nil {
			if tenant.Status != domain.TenantStatusActive && tenant.Status != domain.TenantStatusPendingAllocation {
				return nil, ErrTenantVacated
			}
			verifiedEmail := ""
			if ident.EmailVerified {
				verifiedEmail = ident.Email
			}
			tid := tenant.ID
			pid := tenant.PropertyID
			u := &domain.User{
				Phone:      ident.Phone,
				Email:      verifiedEmail,
				Role:       domain.RoleTenant,
				TenantID:   &tid,
				PropertyID: &pid,
			}
			setFirebaseUID(u, ident.UID)
			if err := s.safeCreateUser(ctx, u); err != nil {
				return nil, err
			}
			return u, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("get tenant by phone: %w", err)
		}
	}

	// D. Pending tenant onboarding via invite code
	code := strings.ToUpper(strings.TrimSpace(inviteCode))
	if code == "" {
		return nil, ErrNoAccount
	}
	var pid uuid.UUID
	if s.inviteResolver != nil {
		res, err := s.inviteResolver.Resolve(ctx, code)
		if err != nil {
			if errors.Is(err, invite.ErrInvalidInvite) {
				return nil, ErrInvalidInvite
			}
			return nil, err
		}
		if res.SlotInvite != nil && res.SlotInvite.BoundPhone != "" &&
			NormalizePhone(ident.Phone) != NormalizePhone(res.SlotInvite.BoundPhone) {
			return nil, ErrInvalidInvite
		}
		pid = res.PropertyID
	} else {
		invited, err := s.properties.GetByInviteCode(ctx, code)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, ErrInvalidInvite
			}
			return nil, fmt.Errorf("get property by invite: %w", err)
		}
		pid = invited.ID
	}
	verifiedEmail := ""
	if ident.EmailVerified {
		verifiedEmail = ident.Email
	}
	u := &domain.User{
		Phone:      ident.Phone,
		Email:      verifiedEmail,
		Role:       domain.RoleTenant,
		PropertyID: &pid,
	}
	setFirebaseUID(u, ident.UID)
	if err := s.safeCreateUser(ctx, u); err != nil {
		return nil, fmt.Errorf("create pending tenant user: %w", err)
	}
	return u, nil
}

func (s *Service) safeCreateUser(ctx context.Context, u *domain.User) error {
	err := s.users.Create(ctx, u)
	if err == nil {
		if u.FirebaseUID != nil && *u.FirebaseUID != "" {
			if lerr := s.linkIdentity(ctx, u.ID, FirebaseIdentity{UID: *u.FirebaseUID, Provider: "firebase"}, "signup"); lerr != nil {
				return fmt.Errorf("link user identity: %w", lerr)
			}
		}
		return nil
	}

	// F1: Only treat Postgres unique_violation (23505) on firebase_uid as a concurrent
	// double-click provisioning race. Any other DB error (timeout, FK, check, etc.)
	// must surface as an error rather than logging in as an existing email/phone user.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		if u.FirebaseUID != nil && *u.FirebaseUID != "" &&
			(pgErr.ConstraintName == "" || strings.Contains(pgErr.ConstraintName, "firebase_uid")) {
			if existing, ferr := s.users.GetByFirebaseUID(ctx, *u.FirebaseUID); ferr == nil {
				*u = *existing
				return nil
			}
		}
	}

	return fmt.Errorf("create user: %w", err)
}

func (s *Service) linkIdentity(ctx context.Context, userID uuid.UUID, ident FirebaseIdentity, linkMethod string) error {
	if s.atomicAudit == nil {
		return ErrAtomicAuditUnavailable
	}
	atomicRepo, ok := s.users.(AtomicUserIdentityRepository)
	if !ok {
		return ErrAtomicAuditUnavailable
	}
	eventType := "auth.identity.auto_link"
	if linkMethod == "signup_phone" || linkMethod == "signup_email" || linkMethod == "firebase_signup" {
		eventType = "auth.identity.signup_link"
	}
	ev := postgres.AuthAuditEvent{
		EventType:     eventType,
		Outcome:       "success",
		ActorID:       &userID,
		SubjectUserID: &userID,
		AuthMethod:    "firebase",
		Metadata:      map[string]any{"link_method": linkMethod},
	}
	onCommit, err := atomicRepo.LinkUserIdentityAtomic(ctx, userID, ident.ProjectID, ident.UID, ident.Provider, linkMethod, func(txCtx context.Context, tx pgx.Tx) (func(), error) {
		return s.atomicAudit.RecordInTx(txCtx, tx, ev)
	})
	if err != nil {
		if errors.Is(err, postgres.ErrIdentityAlreadyLinked) {
			return ErrIdentityAlreadyLinked
		}
		return err
	}
	if onCommit != nil {
		return fmt.Errorf("%w: external transaction lacks PostCommitQueue", ErrAtomicAuditUnavailable)
	}
	return nil
}

// ListIdentities returns all external Firebase identities linked to the user.
func (s *Service) ListIdentities(ctx context.Context, userID uuid.UUID) ([]UserIdentity, error) {
	if repo, ok := s.users.(UserIdentityRepository); ok {
		return repo.ListUserIdentities(ctx, userID)
	}
	u, err := s.users.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if u.FirebaseUID == nil || *u.FirebaseUID == "" {
		return nil, nil
	}
	return []UserIdentity{{
		UserID:      u.ID,
		FirebaseUID: *u.FirebaseUID,
		Provider:    "firebase",
		Status:      "active",
		LinkMethod:  "backfill",
	}}, nil
}

// AtomicUserIdentityRepository supports single-transaction identity linking/merging
// with mandatory central auth_audit_events persistence.
type AtomicUserIdentityRepository interface {
	LinkUserIdentityAtomic(ctx context.Context, userID uuid.UUID, projectID, firebaseUID, provider, linkMethod string, auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error)) (func(), error)
	MergeUserIdentityAtomic(ctx context.Context, targetUserID, sourceUserID uuid.UUID, projectID, firebaseUID, provider string, auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error)) (func(), error)
}

// LinkIdentity attaches a Firebase identity (typically after client-side linkWithCredential)
// to the currently authenticated user, rejecting if the UID belongs to another user.
func (s *Service) LinkIdentity(ctx context.Context, userID uuid.UUID, idToken string) error {
	if s.firebase == nil {
		return ErrFirebaseNotConfigured
	}
	if s.atomicAudit == nil {
		return ErrAtomicAuditUnavailable
	}
	atomicRepo, ok := s.users.(AtomicUserIdentityRepository)
	if !ok {
		return ErrAtomicAuditUnavailable
	}
	ident, err := s.firebase.IdentityFromIDToken(ctx, idToken)
	if err != nil {
		return err
	}
	if ident.UID == "" {
		return ErrInvalidFirebaseToken
	}
	if ident.AuthTime.IsZero() || time.Since(ident.AuthTime) > 10*time.Minute {
		return ErrStaleAuthToken
	}
	if existing, err := s.users.GetByFirebaseUID(ctx, ident.UID); err == nil && existing.ID != userID {
		return ErrIdentityAlreadyLinked
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("check existing identity: %w", err)
	}
	ev := postgres.AuthAuditEvent{
		EventType:     "auth.identity.link",
		Outcome:       "success",
		ActorID:       &userID,
		SubjectUserID: &userID,
		AuthMethod:    "firebase",
	}
	onCommit, err := atomicRepo.LinkUserIdentityAtomic(ctx, userID, ident.ProjectID, ident.UID, ident.Provider, "firebase_link", func(txCtx context.Context, tx pgx.Tx) (func(), error) {
		return s.atomicAudit.RecordInTx(txCtx, tx, ev)
	})
	if err != nil {
		if errors.Is(err, postgres.ErrIdentityAlreadyLinked) {
			return ErrIdentityAlreadyLinked
		}
		return err
	}
	if onCommit != nil {
		return fmt.Errorf("%w: external transaction lacks PostCommitQueue", ErrAtomicAuditUnavailable)
	}
	return nil
}

// MergeIdentity performs an explicit, dual-token-verified merge of a secondary Firebase UID
// into the currently authenticated canonical user (e.g. when Phone and Google created separate UIDs).
func (s *Service) MergeIdentity(ctx context.Context, currentUserID uuid.UUID, currentFreshIDToken, secondaryIDToken string) error {
	if s.firebase == nil {
		return ErrFirebaseNotConfigured
	}
	primaryIdent, err := s.firebase.IdentityFromIDToken(ctx, currentFreshIDToken)
	if err != nil {
		return err
	}
	if primaryIdent.AuthTime.IsZero() || time.Since(primaryIdent.AuthTime) > 10*time.Minute {
		return ErrStaleAuthToken
	}
	primaryUser, err := s.users.GetByFirebaseUID(ctx, primaryIdent.UID)
	if err != nil || primaryUser.ID != currentUserID {
		return ErrInvalidFirebaseToken
	}

	secIdent, err := s.firebase.IdentityFromIDToken(ctx, secondaryIDToken)
	if err != nil {
		return err
	}
	if secIdent.AuthTime.IsZero() || time.Since(secIdent.AuthTime) > 10*time.Minute {
		return ErrStaleAuthToken
	}
	if secIdent.UID == "" || secIdent.UID == primaryIdent.UID {
		return ErrInvalidFirebaseToken
	}

	var sourceUserID uuid.UUID
	if existing, err := s.users.GetByFirebaseUID(ctx, secIdent.UID); err == nil {
		if existing.ID != currentUserID && existing.IsDisabled() {
			return ErrIdentityAlreadyLinked
		}
		sourceUserID = existing.ID
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("lookup secondary identity: %w", err)
	}

	if s.atomicAudit == nil {
		return ErrAtomicAuditUnavailable
	}
	atomicRepo, ok := s.users.(AtomicUserIdentityRepository)
	if !ok {
		return ErrAtomicAuditUnavailable
	}
	ev := postgres.AuthAuditEvent{
		EventType:     "auth.identity.merge",
		Outcome:       "success",
		ActorID:       &currentUserID,
		SubjectUserID: &currentUserID,
		AuthMethod:    "firebase",
	}
	onCommit, err := atomicRepo.MergeUserIdentityAtomic(ctx, currentUserID, sourceUserID, secIdent.ProjectID, secIdent.UID, secIdent.Provider, func(txCtx context.Context, tx pgx.Tx) (func(), error) {
		return s.atomicAudit.RecordInTx(txCtx, tx, ev)
	})
	if err != nil {
		if errors.Is(err, postgres.ErrIdentityAlreadyLinked) {
			return ErrIdentityAlreadyLinked
		}
		return err
	}
	if onCommit != nil {
		return fmt.Errorf("%w: external transaction lacks PostCommitQueue", ErrAtomicAuditUnavailable)
	}
	return nil
}

func setFirebaseUID(u *domain.User, firebaseUID string) {
	if firebaseUID == "" {
		return
	}
	u.FirebaseUID = &firebaseUID
}

// IssueSession creates an access token (15m) and a newly seeded refresh token family (30d).
func (s *Service) IssueSession(ctx context.Context, user *domain.User) (accessToken string, plaintextRefreshToken string, err error) {
	return s.IssueSessionWithClient(ctx, user, "", "")
}

// IssueSessionWithClient creates an access token and binds device metadata to the refresh token family.
func (s *Service) IssueSessionWithClient(ctx context.Context, user *domain.User, userAgent, ipAddress string) (accessToken string, plaintextRefreshToken string, err error) {
	if user.IsDisabled() {
		return "", "", ErrAccessRevoked
	}
	if s.refreshRepo == nil || s.atomicAudit == nil {
		return "", "", ErrAtomicAuditUnavailable
	}
	hooked, ok := s.refreshRepo.(auditedHookRefreshRepo)
	if !ok {
		return "", "", ErrAtomicAuditUnavailable
	}
	familyID := uuid.New()
	if IsPrivilegedRole(user.Role) {
		accessToken, err = IssueRestrictedPreMFAAccessToken(s.jwtSecret, user, &familyID)
	} else {
		accessToken, err = IssueAccessTokenWithFamily(s.jwtSecret, user, &familyID)
	}
	if err != nil {
		return "", "", fmt.Errorf("issue access token: %w", err)
	}
	setCachedUserIdentity(user)

	plaintext, hash, err := GenerateRefreshToken()
	if err != nil {
		return "", "", fmt.Errorf("generate refresh token: %w", err)
	}

	now := time.Now().UTC()
	var uaPtr, ipPtr *string
	if strings.TrimSpace(userAgent) != "" {
		trimmedUA := strings.TrimSpace(userAgent)
		uaPtr = &trimmedUA
	}
	if strings.TrimSpace(ipAddress) != "" {
		trimmedIP := strings.TrimSpace(ipAddress)
		ipPtr = &trimmedIP
	}

	rt := &domain.RefreshToken{
		ID:              uuid.New(),
		UserID:          user.ID,
		FamilyID:        familyID,
		TokenHash:       hash,
		ExpiresAt:       now.Add(RefreshTokenTTL),
		Revoked:         false,
		FamilyStartedAt: now,
		UserAgent:       uaPtr,
		IPAddress:       ipPtr,
		LastUsedAt:      now,
		CreatedAt:       now,
	}
	ev := postgres.AuthAuditEvent{
		EventType:           "auth.login",
		Outcome:             "success",
		ActorID:             &user.ID,
		SubjectUserID:       &user.ID,
		PropertyID:          user.PropertyID,
		AuthMethod:          "firebase",
		IdentityFingerprint: s.auditIdentityFingerprint(user),
		ClientIPFingerprint: s.auditIPFingerprint(ipAddress),
		Metadata:            map[string]any{"role": string(user.Role)},
	}
	onCommit, err := hooked.StoreRefreshTokenWithAuditHook(ctx, rt, ev, func(txCtx context.Context, tx pgx.Tx, auditEv postgres.AuthAuditEvent) (func(), error) {
		return s.atomicAudit.RecordInTx(txCtx, tx, auditEv)
	})
	if err != nil {
		return "", "", fmt.Errorf("store refresh token with audit: %w", err)
	}
	if onCommit != nil {
		return "", "", fmt.Errorf("%w: external transaction lacks PostCommitQueue", ErrAtomicAuditUnavailable)
	}
	return accessToken, plaintext, nil
}

func (s *Service) deriveGraceRecoveryKey() ([]byte, error) {
	if s.refreshGraceKey != "" {
		if s.refreshGraceKey == s.jwtSecret {
			return nil, errors.New("auth: REFRESH_GRACE_KEY must not reuse JWT_SECRET")
		}
		return crypto.DeriveKeyHKDF([]byte(s.refreshGraceKey), nil, "pg-go:refresh-grace-recovery:v1")
	}
	if s.requireRefreshGrace {
		return nil, errors.New("auth: REFRESH_GRACE_KEY is required")
	}
	if s.jwtSecret == "" {
		return nil, nil
	}
	return crypto.DeriveKeyHKDF([]byte(s.jwtSecret), nil, "pg-go:refresh-grace-recovery:v1")
}

// RotateRefreshToken verifies a refresh token, executes replay detection, rotates the token within the family, and returns a new access token and new refresh token.
func (s *Service) RotateRefreshToken(ctx context.Context, plaintextToken string) (newAccessToken string, newPlaintextRefreshToken string, user *domain.User, err error) {
	return s.RotateRefreshTokenWithClient(ctx, plaintextToken, "", "")
}

// RotateRefreshTokenWithClient verifies and rotates a refresh token, refreshing its device metadata and returning a fresh access token bound to the family.
func (s *Service) RotateRefreshTokenWithClient(ctx context.Context, plaintextToken, userAgent, ipAddress string) (newAccessToken string, newPlaintextRefreshToken string, user *domain.User, err error) {
	if s.refreshRepo == nil {
		return "", "", nil, errors.New("auth: refresh repository not configured")
	}
	if s.atomicAudit == nil {
		return "", "", nil, ErrAtomicAuditUnavailable
	}
	if _, ok := s.refreshRepo.(auditedHookRefreshRepo); !ok {
		return "", "", nil, ErrAtomicAuditUnavailable
	}
	trimmed := strings.TrimSpace(plaintextToken)
	if trimmed == "" {
		return "", "", nil, ErrInvalidToken
	}

	oldHash := HashRefreshToken(trimmed)

	newPlaintext, newHash, err := GenerateRefreshToken()
	if err != nil {
		return "", "", nil, fmt.Errorf("generate new refresh token: %w", err)
	}

	var uaPtr, ipPtr *string
	if strings.TrimSpace(userAgent) != "" {
		trimmedUA := strings.TrimSpace(userAgent)
		uaPtr = &trimmedUA
	}
	if strings.TrimSpace(ipAddress) != "" {
		trimmedIP := strings.TrimSpace(ipAddress)
		ipPtr = &trimmedIP
	}

	now := time.Now().UTC()
	graceExpiresAt := now.Add(domain.RefreshGraceWindow)
	graceKey, err := s.deriveGraceRecoveryKey()
	if err != nil {
		return "", "", nil, fmt.Errorf("derive grace recovery key: %w", err)
	}
	var graceCiphertext []byte
	if len(graceKey) == 32 {
		graceCiphertext, err = crypto.Encrypt(graceKey, []byte(newPlaintext))
		if err != nil {
			return "", "", nil, fmt.Errorf("encrypt grace recovery token: %w", err)
		}
	}
	newRT := &domain.RefreshToken{
		TokenHash:       newHash,
		ExpiresAt:       now.Add(RefreshTokenTTL),
		UserAgent:       uaPtr,
		IPAddress:       ipPtr,
		LastUsedAt:      now,
		GraceCiphertext: graceCiphertext,
		GraceExpiresAt:  &graceExpiresAt,
	}

	// Pre-validate refresh token, user existence/status, and tenant status BEFORE
	// committing rotation so transient lookup errors fail closed without consuming
	// the valid refresh token.
	var preUser *domain.User
	var preStatusVerified bool
	existingRT, err := s.refreshRepo.GetRefreshTokenByHash(ctx, oldHash)
	if err != nil {
		if errors.Is(err, domain.ErrRefreshTokenNotFound) {
			return "", "", nil, ErrInvalidToken
		}
		return "", "", nil, fmt.Errorf("preflight refresh token: %w", err)
	}
	if existingRT != nil {
		ctx = requestscope.WithUserID(ctx, existingRT.UserID)
		u, uerr := s.users.GetByID(ctx, existingRT.UserID)
		if uerr != nil {
			if errors.Is(uerr, pgx.ErrNoRows) || errors.Is(uerr, domain.ErrNotFound) {
				if rerr := s.revokeFamilyChecked(ctx, existingRT.FamilyID); rerr != nil {
					return "", "", nil, rerr
				}
				return "", "", nil, ErrAccessRevoked
			}
			return "", "", nil, fmt.Errorf("preflight load user: %w", uerr)
		}
		if u == nil || u.IsDisabled() {
			if rerr := s.revokeFamilyChecked(ctx, existingRT.FamilyID); rerr != nil {
				return "", "", nil, rerr
			}
			return "", "", nil, ErrAccessRevoked
		}
		if u.TenantID != nil && s.tenants != nil {
			t, terr := s.tenants.GetByID(ctx, *u.TenantID)
			if terr != nil {
				if errors.Is(terr, pgx.ErrNoRows) || errors.Is(terr, domain.ErrNotFound) {
					if rerr := s.revokeFamilyChecked(ctx, existingRT.FamilyID); rerr != nil {
						return "", "", nil, rerr
					}
					return "", "", nil, ErrTenantVacated
				}
				return "", "", nil, fmt.Errorf("preflight load tenant: %w", terr)
			}
			if t != nil && !t.CanSignIn() {
				if rerr := s.revokeFamilyChecked(ctx, existingRT.FamilyID); rerr != nil {
					return "", "", nil, rerr
				}
				return "", "", nil, ErrTenantVacated
			}
		}
		preUser = u
		preStatusVerified = true
	}

	if s.atomicAudit == nil {
		return "", "", nil, ErrAtomicAuditUnavailable
	}
	hooked, ok := s.refreshRepo.(auditedHookRefreshRepo)
	if !ok {
		return "", "", nil, ErrAtomicAuditUnavailable
	}
	var propID *uuid.UUID
	var identFP string
	var meta map[string]any
	if preUser != nil {
		propID = preUser.PropertyID
		identFP = s.auditIdentityFingerprint(preUser)
		meta = map[string]any{"role": string(preUser.Role)}
	}
	successEv := &postgres.AuthAuditEvent{
		EventType:           "auth.refresh",
		Outcome:             "success",
		PropertyID:          propID,
		AuthMethod:          "refresh",
		IdentityFingerprint: identFP,
		ClientIPFingerprint: s.auditIPFingerprint(ipAddress),
		Metadata:            meta,
	}
	replayEv := &postgres.AuthAuditEvent{
		EventType:           "auth.refresh_replay",
		Outcome:             "blocked",
		ReasonCode:          "replay_detected",
		PropertyID:          propID,
		AuthMethod:          "refresh",
		IdentityFingerprint: identFP,
		ClientIPFingerprint: s.auditIPFingerprint(ipAddress),
	}
	var rotatedRT *domain.RefreshToken
	var onCommit func()
	rotatedRT, onCommit, err = hooked.RotateTokenWithAuditHookTx(ctx, oldHash, newRT, successEv, replayEv, func(txCtx context.Context, tx pgx.Tx, auditEv postgres.AuthAuditEvent) (func(), error) {
		return s.atomicAudit.RecordInTx(txCtx, tx, auditEv)
	})
	if err == nil && onCommit != nil {
		return "", "", nil, fmt.Errorf("%w: external transaction lacks PostCommitQueue", ErrAtomicAuditUnavailable)
	}
	if err != nil {
		if errors.Is(err, domain.ErrRefreshTokenNotFound) {
			return "", "", nil, ErrInvalidToken
		}
		if errors.Is(err, domain.ErrReplayDetected) {
			var lost *postgres.ReplayAuditLostError
			if errors.As(err, &lost) {
				return "", "", nil, lost
			}
			return "", "", nil, ErrReplayDetected
		}
		if errors.Is(err, domain.ErrRefreshTokenExpired) {
			return "", "", nil, ErrRefreshTokenExpired
		}
		// Grace-window: a duplicate request arrived within RefreshGraceWindow of the original
		// rotation. The repo walked the replaced_by chain and found the current active leaf.
		// rotatedRT carries the leaf's UserID and short-lived AEAD-encrypted recovery material
		// so we can issue a fresh access token and heal a lost Set-Cookie response with the
		// exact same successor token without minting a new token.
		if errors.Is(err, domain.ErrGraceWindow) && rotatedRT != nil {
			if preStatusVerified && preUser != nil && preUser.ID == rotatedRT.UserID {
				user = preUser
			} else {
				var uerr error
				ctx = requestscope.WithUserID(ctx, rotatedRT.UserID)
				user, uerr = s.users.GetByID(ctx, rotatedRT.UserID)
				if uerr != nil {
					return "", "", nil, fmt.Errorf("grace-window load user: %w", uerr)
				}
				if user.IsDisabled() {
					if rerr := s.revokeFamilyChecked(ctx, rotatedRT.FamilyID); rerr != nil {
						return "", "", nil, rerr
					}
					return "", "", nil, ErrAccessRevoked
				}
				if user.TenantID != nil && s.tenants != nil {
					t, terr := s.tenants.GetByID(ctx, *user.TenantID)
					if terr != nil {
						return "", "", nil, fmt.Errorf("grace-window load tenant: %w", terr)
					}
					if t != nil && !t.CanSignIn() {
						if rerr := s.revokeFamilyChecked(ctx, rotatedRT.FamilyID); rerr != nil {
							return "", "", nil, rerr
						}
						return "", "", nil, ErrTenantVacated
					}
				}
			}
			accessToken, aerr := s.issueSessionAccessToken(ctx, user, &rotatedRT.FamilyID)
			if aerr != nil {
				return "", "", nil, fmt.Errorf("grace-window issue access token: %w", aerr)
			}
			setCachedUserIdentity(user)
			recoveredRefresh := ""
			if len(graceKey) == 32 && len(rotatedRT.GraceCiphertext) > 0 &&
				(rotatedRT.GraceExpiresAt == nil || !time.Now().UTC().After(*rotatedRT.GraceExpiresAt)) {
				if pt, _, derr := crypto.Decrypt(graceKey, rotatedRT.GraceCiphertext); derr == nil {
					candidate := string(pt)
					if HashRefreshToken(candidate) == rotatedRT.TokenHash {
						recoveredRefresh = candidate
					}
				}
			}
			return accessToken, recoveredRefresh, user, nil
		}
		return "", "", nil, fmt.Errorf("rotate refresh token: %w", err)
	}

	if preStatusVerified && preUser != nil && preUser.ID == rotatedRT.UserID {
		user = preUser
	} else {
		user, err = s.users.GetByID(ctx, rotatedRT.UserID)
		if err != nil {
			return "", "", nil, fmt.Errorf("load user: %w", err)
		}
		if user.IsDisabled() {
			if rerr := s.revokeFamilyChecked(ctx, rotatedRT.FamilyID); rerr != nil {
				return "", "", nil, rerr
			}
			return "", "", nil, ErrAccessRevoked
		}

		// Verify tenant status if tenant
		if user.TenantID != nil && s.tenants != nil {
			t, err := s.tenants.GetByID(ctx, *user.TenantID)
			if err != nil {
				return "", "", nil, fmt.Errorf("load tenant: %w", err)
			}
			if t != nil && !t.CanSignIn() {
				if rerr := s.revokeFamilyChecked(ctx, rotatedRT.FamilyID); rerr != nil {
					return "", "", nil, rerr
				}
				return "", "", nil, ErrTenantVacated
			}
		}
	}

	newAccessToken, err = s.issueSessionAccessToken(ctx, user, &rotatedRT.FamilyID)
	if err != nil {
		return "", "", nil, fmt.Errorf("issue new access token: %w", err)
	}
	setCachedUserIdentity(user)

	return newAccessToken, newPlaintext, user, nil
}

func (s *Service) revokeFamilyChecked(ctx context.Context, familyID uuid.UUID) error {
	InvalidateFamily(familyID)
	if s.refreshRepo == nil {
		return nil
	}
	if err := s.refreshRepo.RevokeFamily(context.WithoutCancel(ctx), familyID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("revoke session family: %w", err)
	}
	return nil
}

// RevokeUserSessions revokes all stored refresh tokens for a user and invalidates
// their active session families and token-version cache. Fails closed if refreshRepo is nil.
func (s *Service) RevokeUserSessions(ctx context.Context, userID uuid.UUID) error {
	if s.refreshRepo == nil {
		return errors.New("auth: refresh repository not configured")
	}
	sessions, err := s.refreshRepo.ListActiveSessions(ctx, userID)
	if err != nil {
		return fmt.Errorf("auth: list active sessions for revocation: %w", err)
	}
	if err := s.refreshRepo.RevokeUserTokens(ctx, userID); err != nil {
		return fmt.Errorf("auth: revoke user tokens: %w", err)
	}
	for _, sess := range sessions {
		InvalidateFamily(sess.ID)
	}
	InvalidateTokenVersionCache(userID)
	return nil
}

// RevokedSession identifies the user and session family revoked on logout.
type RevokedSession struct {
	UserID   uuid.UUID
	FamilyID uuid.UUID
}

// RevokeSession revokes the presented refresh token and its family.
func (s *Service) RevokeSession(ctx context.Context, plaintextToken string) error {
	_, err := s.RevokeSessionWithDetails(ctx, plaintextToken)
	return err
}

// RevokeSessionWithDetails revokes the presented refresh token family and returns
// the resolved user and family IDs when the token existed in the store.
func (s *Service) RevokeSessionWithDetails(ctx context.Context, plaintextToken string) (*RevokedSession, error) {
	if s.refreshRepo == nil {
		return nil, ErrSessionRepositoryUnavailable
	}
	trimmed := strings.TrimSpace(plaintextToken)
	if trimmed == "" {
		return nil, nil
	}
	hash := HashRefreshToken(trimmed)
	rt, err := s.refreshRepo.GetRefreshTokenByHash(ctx, hash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, domain.ErrRefreshTokenNotFound) {
			return nil, nil // token genuinely unknown — already revoked or never issued
		}
		return nil, fmt.Errorf("auth: revoke session lookup: %w", err) // infrastructure failure — propagate
	}
	if rt == nil {
		return nil, nil
	}
	if audited, ok := s.refreshRepo.(auditedRefreshRepo); ok {
		ev := postgres.AuthAuditEvent{
			EventType:     "auth.logout",
			Outcome:       "success",
			ActorID:       &rt.UserID,
			SubjectUserID: &rt.UserID,
			AuthMethod:    "refresh",
			Metadata:      map[string]any{"refresh_cookie_present": true},
		}
		err = audited.RevokeFamilyWithAudit(ctx, rt.FamilyID, ev)
	} else {
		err = s.refreshRepo.RevokeFamily(ctx, rt.FamilyID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil // the family has no active refresh token to revoke
	}
	if err != nil {
		return nil, err
	}
	InvalidateFamily(rt.FamilyID)
	return &RevokedSession{UserID: rt.UserID, FamilyID: rt.FamilyID}, nil
}

// ListSessions returns active sessions for a user, marking the current session.
func (s *Service) ListSessions(ctx context.Context, userID uuid.UUID, currentFamilyID *uuid.UUID, currentRefreshToken string) ([]domain.ActiveSession, error) {
	if s.refreshRepo == nil {
		return nil, nil
	}
	sessions, err := s.refreshRepo.ListActiveSessions(ctx, userID)
	if err != nil {
		return nil, err
	}

	var activeFamily uuid.UUID
	if currentFamilyID != nil && *currentFamilyID != uuid.Nil {
		activeFamily = *currentFamilyID
	} else if strings.TrimSpace(currentRefreshToken) != "" {
		hash := HashRefreshToken(strings.TrimSpace(currentRefreshToken))
		if rt, err := s.refreshRepo.GetRefreshTokenByHash(ctx, hash); err == nil && rt != nil {
			activeFamily = rt.FamilyID
		}
	}

	for i := range sessions {
		if activeFamily != uuid.Nil && sessions[i].ID == activeFamily {
			sessions[i].IsCurrent = true
		}
	}

	return sessions, nil
}

// RevokeDeviceSession revokes an individual session family belonging to the user.
// Ownership is verified in the durable store before invalidating the local family cache.
func (s *Service) RevokeDeviceSession(ctx context.Context, userID, familyID uuid.UUID) error {
	if userID == uuid.Nil || familyID == uuid.Nil {
		return ErrSessionNotFound
	}
	if s.refreshRepo == nil {
		return ErrSessionRepositoryUnavailable
	}
	if audited, ok := s.refreshRepo.(auditedRefreshRepo); ok {
		ev := postgres.AuthAuditEvent{
			EventType:     "auth.session.revoke",
			Outcome:       "success",
			ActorID:       &userID,
			SubjectUserID: &userID,
		}
		if err := audited.RevokeFamilyByUserWithAudit(ctx, userID, familyID, ev); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrSessionNotFound
			}
			return err
		}
	} else if err := s.refreshRepo.RevokeFamilyByUser(ctx, userID, familyID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSessionNotFound
		}
		return err
	}
	if s.mfaRepo != nil {
		_ = s.mfaRepo.RevokeFamilyElevation(ctx, userID, familyID)
	}
	InvalidateFamily(familyID)
	return nil
}

// RevokeOtherSessions revokes all active session families belonging to the user except the caller's current session family.
func (s *Service) RevokeOtherSessions(ctx context.Context, userID uuid.UUID, currentFamilyID *uuid.UUID, currentRefreshToken string) error {
	if s.refreshRepo == nil {
		return nil
	}
	var activeFamily uuid.UUID
	if currentFamilyID != nil && *currentFamilyID != uuid.Nil {
		activeFamily = *currentFamilyID
	} else if strings.TrimSpace(currentRefreshToken) != "" {
		hash := HashRefreshToken(strings.TrimSpace(currentRefreshToken))
		if rt, err := s.refreshRepo.GetRefreshTokenByHash(ctx, hash); err == nil && rt != nil {
			activeFamily = rt.FamilyID
		}
	}
	if activeFamily == uuid.Nil {
		return ErrNoCurrentSession
	}
	var familyIDs []uuid.UUID
	var err error
	if audited, ok := s.refreshRepo.(auditedRefreshRepo); ok {
		ev := postgres.AuthAuditEvent{
			EventType:     "auth.sessions.revoke_others",
			Outcome:       "success",
			ActorID:       &userID,
			SubjectUserID: &userID,
		}
		familyIDs, err = audited.RevokeAllExceptFamilyWithAudit(ctx, userID, activeFamily, ev)
	} else {
		familyIDs, err = s.refreshRepo.RevokeAllExceptFamily(ctx, userID, activeFamily)
	}
	if err != nil {
		return err
	}
	for _, familyID := range familyIDs {
		InvalidateFamily(familyID)
	}
	return nil
}
