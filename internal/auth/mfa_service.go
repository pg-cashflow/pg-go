package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/crypto"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

const (
	mfaMaxFailedAttempts   = 5
	mfaLockDuration        = 15 * time.Minute
	mfaRecoveryCodeCount   = 8
	mfaBootstrapTTL        = 15 * time.Minute
	mfaElevationMethodTOTP = "totp"
	mfaElevationMethodCode = "recovery_code"
)

var (
	ErrMFANotConfigured    = errors.New("mfa: not configured")
	ErrMFANotEnrolled      = errors.New("mfa: totp not enrolled")
	ErrMFAAlreadyEnrolled  = errors.New("mfa: totp already enrolled")
	ErrMFACodeInvalid      = errors.New("mfa: invalid verification code")
	ErrMFALocked           = errors.New("mfa: too many failed attempts; try again later")
	ErrMFARequired         = errors.New("mfa: verification required")
	ErrMFASessionMissing   = errors.New("mfa: session family required")
	ErrMFABootstrapInvalid = errors.New("mfa: invalid or expired enrollment bootstrap token")
)

// MFARepository persists TOTP secrets, recovery codes, and session-family MFA elevations.
type MFARepository interface {
	GetTOTP(ctx context.Context, userID uuid.UUID) (*postgres.TOTPState, error)
	UpsertPendingTOTP(ctx context.Context, userID uuid.UUID, secretCiphertext []byte) error
	EnableTOTPAndReplaceRecoveryCodes(ctx context.Context, userID uuid.UUID, step int64, codeHashes []string) error
	ConsumeTOTPStep(ctx context.Context, userID uuid.UUID, step int64) (bool, error)
	RecordFailedTOTPAttempt(ctx context.Context, userID uuid.UUID, maxAttempts int, lockDuration time.Duration) (*time.Time, error)
	ConsumeRecoveryCode(ctx context.Context, userID uuid.UUID, codeHash string) (bool, error)
	ElevateSessionFamily(ctx context.Context, userID, familyID uuid.UUID, method string, expiresAt time.Time) error
	IsFamilyMFAElevated(ctx context.Context, userID, familyID uuid.UUID) (bool, error)
	RevokeFamilyElevation(ctx context.Context, userID, familyID uuid.UUID) error
	RevokeAllUserElevations(ctx context.Context, userID uuid.UUID) error
	CreateManagerBootstrapToken(ctx context.Context, ownerID, ownerPropID, managerID uuid.UUID, tokenHash, issuedBy string, expiresAt time.Time) error
	ConsumeBootstrapAndUpsertPendingTOTP(ctx context.Context, userID uuid.UUID, targetRole string, propertyID *uuid.UUID, tokenHash string, secretCiphertext []byte) (bool, error)
}

// AtomicMFARepository executes MFA state transitions, family elevation, and required
// audit persistence in a single PostgreSQL transaction.
type AtomicMFARepository interface {
	ConfirmTOTPEnrollmentAndElevate(ctx context.Context, userID, familyID uuid.UUID, step int64, codeHashes []string, method string, expiresAt time.Time, auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error)) error
	ConsumeTOTPStepAndElevate(ctx context.Context, userID, familyID uuid.UUID, step int64, method string, expiresAt time.Time, auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error)) (bool, error)
	ConsumeRecoveryCodeAndElevate(ctx context.Context, userID, familyID uuid.UUID, codeHash, method string, expiresAt time.Time, auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error)) (bool, error)
}

// AtomicMFARecoveryRepository consumes a recovery code and records failed/locked
// attempts in the same PostgreSQL transaction while holding the user_mfa_totp row lock.
type AtomicMFARecoveryRepository interface {
	ConsumeRecoveryCodeAndElevateOrRecordFailure(
		ctx context.Context,
		userID, familyID uuid.UUID,
		codeHash, method string,
		expiresAt time.Time,
		maxAttempts int,
		lockDuration time.Duration,
		auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error),
	) (consumed bool, lockedUntil *time.Time, err error)
}

// MFAElevationLookup is an optional extension of UserLookup for authoritative DB checks in middleware.
type MFAElevationLookup interface {
	IsFamilyMFAElevated(ctx context.Context, userID, familyID uuid.UUID) (bool, error)
}

// MFAFreshElevationLookup enforces a maximum elevation age against verified_at
// so legacy long-lived elevation rows cannot satisfy short-lived manager step-up rules.
type MFAFreshElevationLookup interface {
	IsFamilyMFAElevatedWithin(ctx context.Context, userID, familyID uuid.UUID, maxAge time.Duration) (bool, error)
}

func mfaElevationTTLForRole(role domain.Role) time.Duration {
	if role == domain.RoleManager {
		return ManagerSensitiveMFAElevationTTL
	}
	return RefreshTokenTTL
}

// MFAStatus describes a user's TOTP enrollment and current session elevation state.
type MFAStatus struct {
	Required        bool `json:"required"`
	Enrolled        bool `json:"enrolled"`
	SessionVerified bool `json:"session_verified"`
}

// SetMFARepo configures TOTP MFA storage and AES-256-GCM encryption key material.
func (s *Service) SetMFARepo(repo MFARepository, encryptionKey string) {
	s.mfaRepo = repo
	if encryptionKey != "" {
		sum := sha256.Sum256([]byte("pg-cashflow-totp-key:" + encryptionKey))
		s.mfaKey = sum[:]
	} else {
		s.mfaKey = nil
	}
}

// SetMFALegacyEncryptionKey configures an optional read-only legacy decryption key
// (e.g., REFRESH_GRACE_KEY during AUTH-A1 transition) so existing TOTP ciphertexts
// remain readable while all new enrollments encrypt strictly under mfaKey.
func (s *Service) SetMFALegacyEncryptionKey(legacyKey string) {
	if legacyKey != "" {
		sum := sha256.Sum256([]byte("pg-cashflow-totp-key:" + legacyKey))
		s.mfaLegacyKey = sum[:]
	} else {
		s.mfaLegacyKey = nil
	}
}

func (s *Service) decryptTOTPSecret(ciphertext []byte) ([]byte, bool, error) {
	plain, _, err := crypto.Decrypt(s.mfaKey, ciphertext)
	if err == nil {
		return plain, false, nil
	}
	if len(s.mfaLegacyKey) > 0 {
		if legacyPlain, _, legacyErr := crypto.Decrypt(s.mfaLegacyKey, ciphertext); legacyErr == nil {
			slog.Warn("auth.mfa.legacy_key_decrypt_used", "action", "re-encrypt_or_rotate_totp_secret")
			return legacyPlain, true, nil
		}
	}
	return nil, false, err
}

// SetAtomicAudit configures the mandatory transaction-scoped audit recorder for MFA and
// session-granting operations.
func (s *Service) SetAtomicAudit(a AtomicAuthAudit) {
	s.atomicAudit = a
}

func (s *Service) mfaSuccessAuditEvent(user *domain.User, familyID *uuid.UUID, eventType string) postgres.AuthAuditEvent {
	var uid *uuid.UUID
	var propID *uuid.UUID
	if user != nil {
		id := user.ID
		uid = &id
		propID = user.PropertyID
	}
	return postgres.AuthAuditEvent{
		EventType:           eventType,
		Outcome:             "success",
		ActorID:             uid,
		SubjectUserID:       uid,
		PropertyID:          propID,
		SessionFamilyID:     familyID,
		AuthMethod:          "totp",
		IdentityFingerprint: s.auditIdentityFingerprint(user),
	}
}

func (s *Service) requireMFAConfigured() error {
	if s.mfaRepo == nil || len(s.mfaKey) != 32 {
		return ErrMFANotConfigured
	}
	return nil
}

// GetMFAStatus returns whether MFA is globally required, whether TOTP is enrolled, and whether the current session family is elevated.
func (s *Service) GetMFAStatus(ctx context.Context, userID uuid.UUID, role domain.Role, familyID *uuid.UUID) (MFAStatus, error) {
	st := MFAStatus{Required: RequiresGlobalMFA(role)}
	if !CanEnrollMFA(role) {
		st.SessionVerified = true
		return st, nil
	}
	if s.mfaRepo == nil {
		return st, nil
	}
	rec, err := s.mfaRepo.GetTOTP(ctx, userID)
	if err == nil {
		st.Enrolled = rec.Enabled
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return st, fmt.Errorf("get totp status: %w", err)
	}
	if familyID != nil && *familyID != uuid.Nil {
		elevated, err := s.mfaRepo.IsFamilyMFAElevated(ctx, userID, *familyID)
		if err != nil {
			return st, fmt.Errorf("check session mfa elevation: %w", err)
		}
		st.SessionVerified = elevated
	}
	return st, nil
}

// BeginTOTPEnrollment atomically consumes a single-use bootstrap token bound to user's identity, role,
// and property scope AND persists the encrypted pending TOTP secret in one PostgreSQL transaction.
func (s *Service) BeginTOTPEnrollment(ctx context.Context, user *domain.User, accountLabel, bootstrapToken string) (secret, otpauthURI string, err error) {
	if err := s.requireMFAConfigured(); err != nil {
		return "", "", err
	}
	if user == nil || !CanEnrollMFA(user.Role) {
		return "", "", ErrMFARequired
	}
	if bootstrapToken == "" {
		return "", "", ErrMFABootstrapInvalid
	}

	secret, err = GenerateTOTPSecret()
	if err != nil {
		return "", "", err
	}
	ct, err := crypto.Encrypt(s.mfaKey, []byte(secret))
	if err != nil {
		return "", "", fmt.Errorf("encrypt totp secret: %w", err)
	}
	consumed, err := s.mfaRepo.ConsumeBootstrapAndUpsertPendingTOTP(ctx, user.ID, string(user.Role), user.PropertyID, HashBootstrapToken(bootstrapToken), ct)
	if err != nil {
		if errors.Is(err, postgres.ErrMFAAlreadyEnrolled) {
			return "", "", ErrMFAAlreadyEnrolled
		}
		return "", "", fmt.Errorf("enroll totp with bootstrap token: %w", err)
	}
	if !consumed {
		return "", "", ErrMFABootstrapInvalid
	}
	return secret, BuildTOTPURI(accountLabel, secret), nil
}

// IssueManagerBootstrapToken issues a single-use, 15-minute enrollment bootstrap token for a manager
// scoped to ownerPropID.
func (s *Service) IssueManagerBootstrapToken(ctx context.Context, ownerID, ownerPropID uuid.UUID, manager *domain.User) (string, time.Time, error) {
	if err := s.requireMFAConfigured(); err != nil {
		return "", time.Time{}, err
	}
	if manager == nil || manager.Role != domain.RoleManager || manager.PropertyID == nil || *manager.PropertyID != ownerPropID {
		return "", time.Time{}, ErrMFABootstrapInvalid
	}
	plain, hash, err := GenerateBootstrapToken()
	if err != nil {
		return "", time.Time{}, err
	}
	exp := time.Now().UTC().Add(mfaBootstrapTTL)
	issuedBy := "owner:" + ownerID.String()
	if err := s.mfaRepo.CreateManagerBootstrapToken(ctx, ownerID, ownerPropID, manager.ID, hash, issuedBy, exp); err != nil {
		return "", time.Time{}, fmt.Errorf("create manager bootstrap token: %w", err)
	}
	return plain, exp, nil
}

// recordMFAFailure persists a failed MFA attempt and fails closed on persistence errors.
func (s *Service) recordMFAFailure(ctx context.Context, userID uuid.UUID) error {
	lockedUntil, err := s.mfaRepo.RecordFailedTOTPAttempt(ctx, userID, mfaMaxFailedAttempts, mfaLockDuration)
	if err != nil {
		return fmt.Errorf("record failed mfa attempt: %w", err)
	}
	if lockedUntil != nil && lockedUntil.After(time.Now().UTC()) {
		return ErrMFALocked
	}
	return ErrMFACodeInvalid
}

// ConfirmTOTPEnrollment verifies the initial TOTP code, enables TOTP, generates recovery codes,
// elevates the current session family, and returns a privileged access token.
func (s *Service) ConfirmTOTPEnrollment(ctx context.Context, user *domain.User, familyID *uuid.UUID, code string) (recoveryCodes []string, accessToken string, err error) {
	if err := s.requireMFAConfigured(); err != nil {
		return nil, "", err
	}
	if user == nil || familyID == nil || *familyID == uuid.Nil {
		return nil, "", ErrMFASessionMissing
	}
	rec, err := s.mfaRepo.GetTOTP(ctx, user.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", ErrMFANotEnrolled
		}
		return nil, "", fmt.Errorf("load pending totp: %w", err)
	}
	if rec.Enabled {
		return nil, "", ErrMFAAlreadyEnrolled
	}
	if rec.LockedUntil != nil && rec.LockedUntil.After(time.Now().UTC()) {
		return nil, "", ErrMFALocked
	}

	plainSecret, _, err := s.decryptTOTPSecret(rec.SecretCiphertext)
	if err != nil {
		return nil, "", fmt.Errorf("decrypt totp secret: %w", err)
	}
	step, ok := VerifyTOTPCode(string(plainSecret), code, time.Now().UTC())
	if !ok {
		return nil, "", s.recordMFAFailure(ctx, user.ID)
	}

	plainCodes, hashes, err := GenerateRecoveryCodes(mfaRecoveryCodeCount)
	if err != nil {
		return nil, "", err
	}
	if s.atomicAudit == nil {
		return nil, "", ErrAtomicAuditUnavailable
	}
	atomicRepo, ok := s.mfaRepo.(AtomicMFARepository)
	if !ok {
		return nil, "", ErrAtomicAuditUnavailable
	}
	ev := s.mfaSuccessAuditEvent(user, familyID, "auth.mfa.enroll_confirm")
	if err := atomicRepo.ConfirmTOTPEnrollmentAndElevate(
		ctx,
		user.ID,
		*familyID,
		step,
		hashes,
		mfaElevationMethodTOTP,
		time.Now().UTC().Add(mfaElevationTTLForRole(user.Role)),
		func(txCtx context.Context, tx pgx.Tx) (func(), error) {
			return s.atomicAudit.RecordInTx(txCtx, tx, ev)
		},
	); err != nil {
		return nil, "", fmt.Errorf("confirm totp enrollment: %w", err)
	}
	tok, err := IssuePrivilegedAccessToken(s.jwtSecret, user, familyID)
	if err != nil {
		return nil, "", err
	}
	return plainCodes, tok, nil
}

// VerifyTOTPAndElevate verifies a TOTP code with cross-replica replay protection,
// elevates the session family in PostgreSQL, and issues a privileged access token.
func (s *Service) VerifyTOTPAndElevate(ctx context.Context, user *domain.User, familyID *uuid.UUID, code string) (string, error) {
	if err := s.requireMFAConfigured(); err != nil {
		return "", err
	}
	if user == nil || familyID == nil || *familyID == uuid.Nil {
		return "", ErrMFASessionMissing
	}
	rec, err := s.mfaRepo.GetTOTP(ctx, user.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrMFANotEnrolled
		}
		return "", fmt.Errorf("load totp: %w", err)
	}
	if !rec.Enabled {
		return "", ErrMFANotEnrolled
	}
	if rec.LockedUntil != nil && rec.LockedUntil.After(time.Now().UTC()) {
		return "", ErrMFALocked
	}

	plainSecret, _, err := s.decryptTOTPSecret(rec.SecretCiphertext)
	if err != nil {
		return "", fmt.Errorf("decrypt totp secret: %w", err)
	}
	step, ok := VerifyTOTPCode(string(plainSecret), code, time.Now().UTC())
	if !ok {
		return "", s.recordMFAFailure(ctx, user.ID)
	}

	if s.atomicAudit == nil {
		return "", ErrAtomicAuditUnavailable
	}
	atomicRepo, ok := s.mfaRepo.(AtomicMFARepository)
	if !ok {
		return "", ErrAtomicAuditUnavailable
	}
	ev := s.mfaSuccessAuditEvent(user, familyID, "auth.mfa.verify")
	consumed, err := atomicRepo.ConsumeTOTPStepAndElevate(
		ctx,
		user.ID,
		*familyID,
		step,
		mfaElevationMethodTOTP,
		time.Now().UTC().Add(mfaElevationTTLForRole(user.Role)),
		func(txCtx context.Context, tx pgx.Tx) (func(), error) {
			return s.atomicAudit.RecordInTx(txCtx, tx, ev)
		},
	)
	if err != nil {
		return "", fmt.Errorf("verify totp and elevate: %w", err)
	}
	if !consumed {
		// Either replayed step on another replica or locked concurrently.
		return "", ErrMFACodeInvalid
	}
	return IssuePrivilegedAccessToken(s.jwtSecret, user, familyID)
}

// VerifyRecoveryCodeAndElevate consumes a single-use recovery code, elevates the session family,
// and returns a privileged access token.
func (s *Service) VerifyRecoveryCodeAndElevate(ctx context.Context, user *domain.User, familyID *uuid.UUID, recoveryCode string) (string, error) {
	if err := s.requireMFAConfigured(); err != nil {
		return "", err
	}
	if user == nil || familyID == nil || *familyID == uuid.Nil {
		return "", ErrMFASessionMissing
	}
	rec, err := s.mfaRepo.GetTOTP(ctx, user.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrMFANotEnrolled
		}
		return "", fmt.Errorf("load totp: %w", err)
	}
	if !rec.Enabled {
		return "", ErrMFANotEnrolled
	}
	if rec.LockedUntil != nil && rec.LockedUntil.After(time.Now().UTC()) {
		return "", ErrMFALocked
	}

	if s.atomicAudit == nil {
		return "", ErrAtomicAuditUnavailable
	}
	atomicRecRepo, ok := s.mfaRepo.(AtomicMFARecoveryRepository)
	if !ok {
		return "", ErrAtomicAuditUnavailable
	}
	ev := s.mfaSuccessAuditEvent(user, familyID, "auth.mfa.recovery")
	consumed, lockedUntil, err := atomicRecRepo.ConsumeRecoveryCodeAndElevateOrRecordFailure(
		ctx,
		user.ID,
		*familyID,
		HashRecoveryCode(recoveryCode),
		mfaElevationMethodCode,
		time.Now().UTC().Add(mfaElevationTTLForRole(user.Role)),
		mfaMaxFailedAttempts,
		mfaLockDuration,
		func(txCtx context.Context, tx pgx.Tx) (func(), error) {
			return s.atomicAudit.RecordInTx(txCtx, tx, ev)
		},
	)
	if err != nil {
		return "", fmt.Errorf("consume recovery code: %w", err)
	}
	if !consumed {
		if lockedUntil != nil && lockedUntil.After(time.Now().UTC()) {
			return "", ErrMFALocked
		}
		return "", ErrMFACodeInvalid
	}
	return IssuePrivilegedAccessToken(s.jwtSecret, user, familyID)
}

func (s *Service) issueSessionAccessToken(ctx context.Context, user *domain.User, familyID *uuid.UUID) (string, error) {
	if user != nil && IsPrivilegedRole(user.Role) {
		if s.mfaRepo != nil && familyID != nil && *familyID != uuid.Nil {
			elevated, err := s.mfaRepo.IsFamilyMFAElevated(ctx, user.ID, *familyID)
			if err != nil {
				return "", fmt.Errorf("check session mfa elevation: %w", err)
			}
			if elevated {
				return IssuePrivilegedAccessToken(s.jwtSecret, user, familyID)
			}
		}
		return IssueRestrictedPreMFAAccessToken(s.jwtSecret, user, familyID)
	}
	return IssueAccessTokenWithFamily(s.jwtSecret, user, familyID)
}
