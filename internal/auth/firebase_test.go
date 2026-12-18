package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/sms"
)

type stubFirebaseVerifier struct {
	uid           string
	phone         string
	email         string
	emailVerified bool
	authTime      time.Time
	err           error
}

func (s stubFirebaseVerifier) IdentityFromIDToken(_ context.Context, _ string) (FirebaseIdentity, error) {
	if s.err != nil {
		return FirebaseIdentity{}, s.err
	}
	return FirebaseIdentity{
		UID:           s.uid,
		Phone:         s.phone,
		Email:         s.email,
		EmailVerified: s.emailVerified,
		AuthTime:      s.authTime,
	}, nil
}

type stubPropsByOwnerPhone map[string]*domain.Property

func (m stubPropsByOwnerPhone) GetByOwnerPhone(_ context.Context, phone string) (*domain.Property, error) {
	p, ok := m[phone]
	if !ok {
		return nil, pgx.ErrNoRows
	}
	cp := *p
	return &cp, nil
}

func (m stubPropsByOwnerPhone) GetByOwnerEmail(_ context.Context, email string) (*domain.Property, error) {
	clean := strings.ToLower(strings.TrimSpace(email))
	for _, p := range m {
		if strings.ToLower(strings.TrimSpace(p.OwnerEmail)) == clean && clean != "" {
			cp := *p
			return &cp, nil
		}
	}
	return nil, pgx.ErrNoRows
}

func (m stubPropsByOwnerPhone) GetByInviteCode(_ context.Context, code string) (*domain.Property, error) {
	for _, p := range m {
		if p.InviteCode == code && code != "" {
			cp := *p
			return &cp, nil
		}
	}
	return nil, pgx.ErrNoRows
}

type stubProps struct {
	byPhone map[string]*domain.Property
	byEmail map[string]*domain.Property
	byCode  map[string]*domain.Property
}

func (m stubProps) GetByOwnerPhone(_ context.Context, phone string) (*domain.Property, error) {
	if m.byPhone != nil {
		if p, ok := m.byPhone[phone]; ok {
			cp := *p
			return &cp, nil
		}
	}
	return nil, pgx.ErrNoRows
}

func (m stubProps) GetByOwnerEmail(_ context.Context, email string) (*domain.Property, error) {
	if m.byEmail != nil {
		if p, ok := m.byEmail[strings.ToLower(strings.TrimSpace(email))]; ok {
			cp := *p
			return &cp, nil
		}
	}
	return nil, pgx.ErrNoRows
}

func (m stubProps) GetByInviteCode(_ context.Context, code string) (*domain.Property, error) {
	if m.byCode != nil {
		if p, ok := m.byCode[code]; ok {
			cp := *p
			return &cp, nil
		}
	}
	return nil, pgx.ErrNoRows
}

type stubTenantsNone struct{}

func (stubTenantsNone) GetByID(context.Context, uuid.UUID) (*domain.Tenant, error) {
	return nil, pgx.ErrNoRows
}
func (stubTenantsNone) GetByPhone(context.Context, string) (*domain.Tenant, error) {
	return nil, pgx.ErrNoRows
}

func newTestFirebaseSvc(otp OTPRepository, users UserRepository, tenants TenantRepository, props PropertyRepository, gw sms.SMSGateway, otpSec, jwtSec string) *Service {
	svc := NewService(otp, users, tenants, props, gw, otpSec, jwtSec)
	svc.SetAtomicAudit(&stubAtomicAudit{})
	return svc
}

func TestVerifyFirebaseAndIssueTokenOwner(t *testing.T) {
	phone := "+919999000001"
	uid := "firebase-owner-1"
	pid := uuid.New()
	users := &stubUsers{byPhone: map[string]*domain.User{}}
	tenants := stubTenantsNone{}
	props := stubPropsByOwnerPhone{
		phone: {ID: pid, OwnerPhone: phone, OwnerEmail: "owner@test.com"},
	}

	svc := newTestFirebaseSvc(&stubOTP{}, users, tenants, props, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: uid, phone: phone})

	token, user, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "fake-firebase-token", "")
	if err != nil {
		t.Fatalf("VerifyFirebaseAndIssueToken: %v", err)
	}
	if token == "" {
		t.Fatal("expected token")
	}
	if user == nil || user.Role != domain.RoleOwner {
		t.Fatalf("expected owner user, got %+v", user)
	}
	if user.FirebaseUID == nil || *user.FirebaseUID != uid {
		t.Fatalf("expected firebase uid %s, got %+v", uid, user.FirebaseUID)
	}
	if user.Email != "owner@test.com" {
		t.Fatalf("expected backfilled email owner@test.com, got %s", user.Email)
	}
}

func TestVerifyFirebaseNotConfigured(t *testing.T) {
	svc := newTestFirebaseSvc(&stubOTP{}, &stubUsers{}, stubTenantsNone{}, stubProps{}, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")
	_, _, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token", "")
	if err != ErrFirebaseNotConfigured {
		t.Fatalf("expected ErrFirebaseNotConfigured, got %v", err)
	}
}

func TestVerifyFirebaseRejectsNoPhoneAndNoEmail(t *testing.T) {
	svc := newTestFirebaseSvc(&stubOTP{}, &stubUsers{}, stubTenantsNone{}, stubProps{}, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: "empty-claims", phone: "", email: ""})
	_, _, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token", "")
	if !errors.Is(err, ErrInvalidFirebaseToken) {
		t.Fatalf("expected ErrInvalidFirebaseToken, got %v", err)
	}
}

func TestVerifyFirebaseGoogleOwnerEmailMatch(t *testing.T) {
	email := "Owner.Test@GMAIL.com"
	storedPhone := "9876543210" // bare 10-digit Indian number in DB
	uid := "google-owner-uid-1"
	pid := uuid.New()

	users := &stubUsers{byPhone: map[string]*domain.User{}, byEmail: map[string]*domain.User{}}
	props := stubPropsByOwnerPhone{
		"+919876543210": {ID: pid, OwnerPhone: storedPhone, OwnerEmail: "owner.test@gmail.com"},
	}

	svc := newTestFirebaseSvc(&stubOTP{}, users, stubTenantsNone{}, props, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")
	svc.SetFirebaseVerifier(stubFirebaseVerifier{
		uid:           uid,
		email:         email,
		emailVerified: true,
	})

	token, user, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "fake-google-token", "")
	if err != nil {
		t.Fatalf("Google login failed: %v", err)
	}
	if token == "" {
		t.Fatal("expected JWT token")
	}
	if user.Role != domain.RoleOwner {
		t.Fatalf("expected role owner, got %v", user.Role)
	}
	if user.Email != "owner.test@gmail.com" {
		t.Fatalf("expected normalized email, got %s", user.Email)
	}
	// Verify phone was normalized to E.164 upon backfill
	if user.Phone != "+919876543210" {
		t.Fatalf("expected E.164 backfilled phone +919876543210, got %s", user.Phone)
	}
}

func TestVerifyFirebaseConvergencePhoneAndGoogle(t *testing.T) {
	phone := "+919876543210"
	email := "converge@test.com"
	pid := uuid.New()
	phoneUID := "uid-phone-login"
	googleUID := "uid-google-login"

	users := &stubUsers{byPhone: map[string]*domain.User{}, byEmail: map[string]*domain.User{}}
	props := stubPropsByOwnerPhone{
		phone: {ID: pid, OwnerPhone: phone, OwnerEmail: email},
	}

	svc := newTestFirebaseSvc(&stubOTP{}, users, stubTenantsNone{}, props, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")

	// Step 1: Owner logs in via Phone OTP
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: phoneUID, phone: phone})
	_, _, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token1", "")
	if err != nil {
		t.Fatalf("phone login: %v", err)
	}

	// Step 2: Owner logs in later via Google (same email, different UID) -> must require explicit merge
	// rather than silently overwriting the Phone UID and locking out Phone logins.
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: googleUID, email: email, emailVerified: true})
	_, _, err = svc.VerifyFirebaseAndIssueToken(context.Background(), "token2", "")
	if !errors.Is(err, ErrIdentityMergeRequired) {
		t.Fatalf("expected ErrIdentityMergeRequired on divergent Google UID, got: %v", err)
	}
}

func TestVerifyFirebaseRejectsUnverifiedEmail(t *testing.T) {
	users := &stubUsers{}
	props := stubPropsByOwnerPhone{
		"+919876543210": {ID: uuid.New(), OwnerPhone: "+919876543210", OwnerEmail: "unverified@test.com"},
	}

	svc := newTestFirebaseSvc(&stubOTP{}, users, stubTenantsNone{}, props, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")
	svc.SetFirebaseVerifier(stubFirebaseVerifier{
		uid:           "unverified-uid",
		email:         "unverified@test.com",
		emailVerified: false,
	})

	_, _, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token", "")
	if !errors.Is(err, ErrEmailNotVerified) {
		t.Fatalf("expected ErrEmailNotVerified, got %v", err)
	}
}

func TestMultiPropertyOwnerConsistentBinding(t *testing.T) {
	phone := "+919999000005"
	email := "multi@owner.com"
	pid1 := uuid.New()

	users := &stubUsers{}
	// First created property
	props := stubPropsByOwnerPhone{
		phone: {ID: pid1, OwnerPhone: phone, OwnerEmail: email},
	}

	svc := newTestFirebaseSvc(&stubOTP{}, users, stubTenantsNone{}, props, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")

	// Phone login
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: "uid-phone", phone: phone})
	_, uPhone, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token1", "")
	if err != nil {
		t.Fatalf("phone login: %v", err)
	}

	// Google login with unlinked UID requires explicit merge, keeping phone user's PropertyID intact
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: "uid-google", email: email, emailVerified: true})
	_, _, err = svc.VerifyFirebaseAndIssueToken(context.Background(), "token2", "")
	if !errors.Is(err, ErrIdentityMergeRequired) {
		t.Fatalf("expected ErrIdentityMergeRequired, got: %v", err)
	}
	if *uPhone.PropertyID != pid1 {
		t.Fatalf("inconsistent property binding: phone=%v, expected=%v", uPhone.PropertyID, pid1)
	}
}

type conflictUsersStub struct {
	stubUsers
	attempts int
}

func (c *conflictUsersStub) Create(ctx context.Context, u *domain.User) error {
	c.attempts++
	if c.attempts == 1 {
		// First attempt creates and commits user in background
		_ = c.stubUsers.Create(ctx, u)
		return nil
	}
	// Simulated concurrent insert: Postgres 23505 unique_violation on firebase_uid
	return &pgconn.PgError{Code: "23505", ConstraintName: "idx_users_firebase_uid"}
}

func TestVerifyFirebaseProvisioningInsertConflictEmail(t *testing.T) {
	email := "race-email@test.com"
	pid := uuid.New()
	props := stubPropsByOwnerPhone{
		"+919876543210": {ID: pid, OwnerPhone: "+919876543210", OwnerEmail: email},
	}
	users := &conflictUsersStub{stubUsers: stubUsers{}}
	svc := newTestFirebaseSvc(&stubOTP{}, users, stubTenantsNone{}, props, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: "race-uid", email: email, emailVerified: true})

	_, _, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token1", "")
	if err != nil {
		t.Fatalf("first call: %v", err)
	}

	// F1: Email-only conflict without FirebaseUID must NOT silently log in as existing email user
	u2 := &domain.User{Email: email}
	err = svc.safeCreateUser(context.Background(), u2)
	if err == nil {
		t.Fatalf("expected error on email conflict without firebase_uid, got nil")
	}
}

func TestVerifyFirebaseProvisioningInsertConflictPhone(t *testing.T) {
	phone := "+919876543211"
	pid := uuid.New()
	props := stubPropsByOwnerPhone{
		phone: {ID: pid, OwnerPhone: phone, OwnerEmail: "owner-phone@test.com"},
	}
	users := &conflictUsersStub{stubUsers: stubUsers{}}
	svc := newTestFirebaseSvc(&stubOTP{}, users, stubTenantsNone{}, props, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: "race-phone-uid", phone: phone})

	_, _, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token1", "")
	if err != nil {
		t.Fatalf("first call: %v", err)
	}

	// F1: Phone-only conflict without FirebaseUID must NOT silently log in as existing phone user
	u2 := &domain.User{Phone: phone}
	err = svc.safeCreateUser(context.Background(), u2)
	if err == nil {
		t.Fatalf("expected error on phone conflict without firebase_uid, got nil")
	}
}

func TestVerifyFirebaseProvisioningInsertConflictUID(t *testing.T) {
	uid := "race-uid-direct"
	users := &conflictUsersStub{stubUsers: stubUsers{}, attempts: 1}
	svc := newTestFirebaseSvc(&stubOTP{}, users, stubTenantsNone{}, stubProps{}, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")

	existing := &domain.User{ID: uuid.New(), FirebaseUID: &uid, Phone: "+919876543212"}
	_ = users.stubUsers.Create(context.Background(), existing)

	u2 := &domain.User{FirebaseUID: &uid}
	err := svc.safeCreateUser(context.Background(), u2)
	if err != nil {
		t.Fatalf("safeCreateUser failed on UID conflict: %v", err)
	}
	if u2.ID != existing.ID {
		t.Fatalf("expected resolved user id %s, got %s", existing.ID, u2.ID)
	}
}

func TestVerifyFirebaseLinksExistingUser(t *testing.T) {
	phone := "+919999000002"
	uid := "firebase-link-1"
	existing := &domain.User{ID: uuid.New(), Phone: phone, Role: domain.RoleOwner}
	users := &stubUsers{byPhone: map[string]*domain.User{phone: existing}}
	svc := newTestFirebaseSvc(&stubOTP{}, users, stubTenantsNone{}, stubProps{}, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: uid, phone: phone})

	_, user, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token", "")
	if err != nil {
		t.Fatalf("VerifyFirebaseAndIssueToken: %v", err)
	}
	if user.ID != existing.ID {
		t.Fatalf("expected existing user %s, got %s", existing.ID, user.ID)
	}
	if user.FirebaseUID == nil || *user.FirebaseUID != uid {
		t.Fatalf("expected linked firebase uid %s, got %+v", uid, user.FirebaseUID)
	}
}

func TestVerifyFirebaseFindsByUID(t *testing.T) {
	phone := "+919999000003"
	uid := "firebase-existing-uid"
	existing := &domain.User{ID: uuid.New(), Phone: phone, Role: domain.RoleOwner, FirebaseUID: &uid}
	users := &stubUsers{
		byPhone:    map[string]*domain.User{phone: existing},
		byFirebase: map[string]*domain.User{uid: existing},
	}
	svc := newTestFirebaseSvc(&stubOTP{}, users, stubTenantsNone{}, stubProps{}, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: uid, phone: phone})

	_, user, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token", "")
	if err != nil {
		t.Fatalf("VerifyFirebaseAndIssueToken: %v", err)
	}
	if user.ID != existing.ID {
		t.Fatalf("expected user %s, got %s", existing.ID, user.ID)
	}
}

func TestVerifyFirebaseNoAccount(t *testing.T) {
	svc := newTestFirebaseSvc(&stubOTP{}, &stubUsers{}, stubTenantsNone{}, stubProps{}, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: "firebase-unknown", phone: "+919999000099"})
	_, _, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token", "")
	if !errors.Is(err, ErrNoAccount) {
		t.Fatalf("expected ErrNoAccount, got %v", err)
	}
}

func TestVerifyFirebaseInviteCreatesPendingTenant(t *testing.T) {
	phone := "+919999000088"
	pid := uuid.New()
	props := stubPropsByOwnerPhone{
		"owner-not-this": {ID: pid, InviteCode: "ABCD1234"},
	}
	users := &stubUsers{byPhone: map[string]*domain.User{}}
	svc := newTestFirebaseSvc(&stubOTP{}, users, stubTenantsNone{}, props, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: "firebase-join", phone: phone})

	_, user, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token", "abcd1234")
	if err != nil {
		t.Fatalf("invite join: %v", err)
	}
	if user.Role != domain.RoleTenant || user.TenantID != nil {
		t.Fatalf("expected pending tenant, got %+v", user)
	}
	if user.PropertyID == nil || *user.PropertyID != pid {
		t.Fatalf("expected property %s, got %+v", pid, user.PropertyID)
	}
}

func TestVerifyFirebaseBadInvite(t *testing.T) {
	svc := newTestFirebaseSvc(&stubOTP{}, &stubUsers{}, stubTenantsNone{}, stubProps{}, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: "firebase-bad", phone: "+919999000077"})
	_, _, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token", "NOPE0000")
	if !errors.Is(err, ErrInvalidInvite) {
		t.Fatalf("expected ErrInvalidInvite, got %v", err)
	}
}

type stubTenantsByPhone map[string]*domain.Tenant

func (m stubTenantsByPhone) GetByID(_ context.Context, id uuid.UUID) (*domain.Tenant, error) {
	for _, t := range m {
		if t.ID == id {
			return t, nil
		}
	}
	return nil, pgx.ErrNoRows
}

func (m stubTenantsByPhone) GetByPhone(_ context.Context, phone string) (*domain.Tenant, error) {
	t, ok := m[phone]
	if !ok {
		return nil, pgx.ErrNoRows
	}
	return t, nil
}

func TestVerifyFirebaseTenantCreatedWith10DigitPhone(t *testing.T) {
	normalizedPhone := "+919876543210"
	tid := uuid.New()
	pid := uuid.New()
	tenants := stubTenantsByPhone{
		normalizedPhone: {
			ID:         tid,
			PropertyID: pid,
			Phone:      &normalizedPhone,
			Status:     domain.TenantStatusActive,
		},
	}
	users := &stubUsers{byPhone: map[string]*domain.User{}}
	svc := newTestFirebaseSvc(&stubOTP{}, users, tenants, stubProps{}, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")

	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: "firebase-tenant-1", phone: "9876543210"})

	token, user, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token", "")
	if err != nil {
		t.Fatalf("VerifyFirebaseAndIssueToken failed: %v", err)
	}
	if token == "" {
		t.Fatal("expected token to be issued")
	}
	if user == nil || user.Role != domain.RoleTenant {
		t.Fatalf("expected tenant role, got %+v", user)
	}
	if user.TenantID == nil || *user.TenantID != tid {
		t.Fatalf("expected tenant id %s, got %+v", tid, user.TenantID)
	}
	if user.PropertyID == nil || *user.PropertyID != pid {
		t.Fatalf("expected property id %s, got %+v", pid, user.PropertyID)
	}
}

func TestVerifyFirebaseReLinkGuards(t *testing.T) {
	phone := "+919999888877"
	email := "owner@pg.test"
	pid := uuid.New()
	initialUID := "uid-original"
	attackerUID := "uid-attacker"

	users := &stubUsers{
		byPhone: map[string]*domain.User{
			phone: {
				ID:           uuid.New(),
				Phone:        phone,
				Email:        email,
				Role:         domain.RoleOwner,
				PropertyID:   &pid,
				FirebaseUID:  &initialUID,
				TokenVersion: 1,
			},
		},
		byFirebase: map[string]*domain.User{},
	}
	users.byFirebase[initialUID] = users.byPhone[phone]
	users.byEmail = map[string]*domain.User{email: users.byPhone[phone]}

	svc := newTestFirebaseSvc(&stubOTP{}, users, stubTenantsNone{}, stubProps{}, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")

	// 1. Attacker signs in with the same phone via phone OTP, getting a different UID without verified email
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: attackerUID, phone: phone})
	_, _, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token-attacker", "")
	if !errors.Is(err, ErrAccountReLinkDenied) {
		t.Fatalf("expected ErrAccountReLinkDenied, got %v", err)
	}

	// 2. Different Google UID matching verified email -> requires explicit merge (no silent UID overwrite)
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: "uid-new-google", email: email, emailVerified: true})
	_, _, err = svc.VerifyFirebaseAndIssueToken(context.Background(), "token-google", "")
	if !errors.Is(err, ErrIdentityMergeRequired) {
		t.Fatalf("expected ErrIdentityMergeRequired, got %v", err)
	}
}

func TestVerifyFirebaseAndIssueToken_OwnerWithoutEmailDeniedRelink(t *testing.T) {
	phone := "+919876543210"
	initialUID := "uid-owner-initial"
	attackerUID := "uid-attacker"
	pid := uuid.New()

	users := &stubUsers{
		byPhone: map[string]*domain.User{
			phone: {
				ID:           uuid.New(),
				Phone:        phone,
				Email:        "", // No email on file
				Role:         domain.RoleOwner,
				PropertyID:   &pid,
				FirebaseUID:  &initialUID,
				TokenVersion: 1,
			},
		},
		byFirebase: map[string]*domain.User{},
	}
	users.byFirebase[initialUID] = users.byPhone[phone]

	svc := newTestFirebaseSvc(&stubOTP{}, users, stubTenantsNone{}, stubProps{}, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")

	// Attacker tries to relink using the phone with a new Firebase UID
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: attackerUID, phone: phone})
	_, _, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token-attacker", "")
	if !errors.Is(err, ErrAccountReLinkDenied) {
		t.Fatalf("expected ErrAccountReLinkDenied for owner without email, got %v", err)
	}
}

func TestVerifyFirebaseAndIssueToken_TenantDeniedRelinkWithoutMatchingEmail(t *testing.T) {
	phone := "+919876543211"
	initialUID := "uid-tenant-initial"
	attackerUID := "uid-recycled-sim-holder"
	pid := uuid.New()
	tid := uuid.New()

	// Tenant without email
	users := &stubUsers{
		byPhone: map[string]*domain.User{
			phone: {
				ID:           uuid.New(),
				Phone:        phone,
				Email:        "", // Tenant registered with phone only
				Role:         domain.RoleTenant,
				TenantID:     &tid,
				PropertyID:   &pid,
				FirebaseUID:  &initialUID,
				TokenVersion: 1,
			},
		},
		byFirebase: map[string]*domain.User{},
	}
	users.byFirebase[initialUID] = users.byPhone[phone]

	tenants := stubTenantsByPhone{
		phone: {
			ID:         tid,
			PropertyID: pid,
			Phone:      &phone,
			Status:     domain.TenantStatusActive,
		},
	}
	svc := newTestFirebaseSvc(&stubOTP{}, users, tenants, stubProps{}, sms.NoopGateway{}, "otp-secret", "jwt-secret-long-enough")

	// Recycled SIM holder tries to log in with the same phone but new Firebase UID
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: attackerUID, phone: phone})
	_, _, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token-attacker", "")
	if !errors.Is(err, ErrAccountReLinkDenied) {
		t.Fatalf("expected ErrAccountReLinkDenied for tenant without email on re-link, got %v", err)
	}

	// Now tenant with email on file: attacker tries phone-only OTP (empty email)
	users.byPhone[phone].Email = "tenant@gmail.com"
	_, _, err = svc.VerifyFirebaseAndIssueToken(context.Background(), "token-attacker", "")
	if !errors.Is(err, ErrAccountReLinkDenied) {
		t.Fatalf("expected ErrAccountReLinkDenied when email is missing from incoming token, got %v", err)
	}

	// Incoming token has different email
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: attackerUID, phone: phone, email: "other@gmail.com", emailVerified: true})
	_, _, err = svc.VerifyFirebaseAndIssueToken(context.Background(), "token-attacker", "")
	if !errors.Is(err, ErrAccountReLinkDenied) {
		t.Fatalf("expected ErrAccountReLinkDenied when email mismatches, got %v", err)
	}

	// Legitimate tenant re-link with matching verified email succeeds
	svc.SetFirebaseVerifier(stubFirebaseVerifier{uid: "uid-tenant-new-device", phone: phone, email: "tenant@gmail.com", emailVerified: true})
	token, u, err := svc.VerifyFirebaseAndIssueToken(context.Background(), "token-tenant-ok", "")
	if err != nil {
		t.Fatalf("expected success with matching verified email, got %v", err)
	}
	if token == "" || u == nil {
		t.Fatal("expected valid token and user")
	}
}
