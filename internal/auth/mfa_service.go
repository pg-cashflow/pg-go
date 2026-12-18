package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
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
	CreateBootstrapToken(ctx context.Context, userID uuid.UUID, targetRole string, propertyID *uuid.UUID, tokenHash, issuedBy string, approvedBy *string, expiresAt time.Time) error
	ConsumeBootstrapToken(ctx context.Context, userID uuid.UUID, targetRole string, propertyID *uuid.UUID, tokenHash string) (bool, error)
}

// MFAElevationLookup is an optional extension of UserLookup for authoritative DB checks in middleware.
type MFAElevationLookup interface {
	IsFamilyMFAElevated(ctx context.Context, userID, familyID uuid.UUID) (bool, error)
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

func (s *Service) requireMFAConfigured() error {
	if s.mfaRepo == nil || len(s.mfaKey) != 32 {
		return ErrMFANotConfigured
	}
	return nil
}

// GetMFAStatus returns whether MFA is required, whether TOTP is enrolled, and whether the current session family is elevated.
func (s *Service) GetMFAStatus(ctx context.Context, userID uuid.UUID, role domain.Role, familyID *uuid.UUID) (MFAStatus, error) {
	st := MFAStatus{Required: IsPrivilegedRole(role)}
	if !st.Required {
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
// and property scope, then generates and encrypts a pending TOTP secret.
func (s *Service) BeginTOTPEnrollment(ctx context.Context, user *domain.User, accountLabel, bootstrapToken string) (secret, otpauthURI string, err error) {
	if err := s.requireMFAConfigured(); err != nil {
		return "", "", err
	}
	if user == nil || !IsPrivilegedRole(user.Role) {
		return "", "", ErrMFARequired
	}
	if bootstrapToken == "" {
		return "", "", ErrMFABootstrapInvalid
	}
	if rec, gerr := s.mfaRepo.GetTOTP(ctx, user.ID); gerr == nil && rec.Enabled {
		return "", "", ErrMFAAlreadyEnrolled
	}
	consumed, err := s.mfaRepo.ConsumeBootstrapToken(ctx, user.ID, string(user.Role), user.PropertyID, HashBootstrapToken(bootstrapToken))
	if err != nil {
		return "", "", fmt.Errorf("consume bootstrap token: %w", err)
	}
	if !consumed {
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
	if err := s.mfaRepo.UpsertPendingTOTP(ctx, user.ID, ct); err != nil {
		if errors.Is(err, postgres.ErrMFAAlreadyEnrolled) {
			return "", "", ErrMFAAlreadyEnrolled
		}
		return "", "", fmt.Errorf("store pending totp: %w", err)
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
	if err := s.mfaRepo.CreateBootstrapToken(ctx, manager.ID, string(domain.RoleManager), &ownerPropID, hash, issuedBy, nil, exp); err != nil {
		return "", time.Time{}, fmt.Errorf("create manager bootstrap token: %w", err)
	}
	return plain, exp, nil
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

	plainSecret, _, err := crypto.Decrypt(s.mfaKey, rec.SecretCiphertext)
	if err != nil {
		return nil, "", fmt.Errorf("decrypt totp secret: %w", err)
	}
	step, ok := VerifyTOTPCode(string(plainSecret), code, time.Now().UTC())
	if !ok {
		_, _ = s.mfaRepo.RecordFailedTOTPAttempt(ctx, user.ID, mfaMaxFailedAttempts, mfaLockDuration)
		return nil, "", ErrMFACodeInvalid
	}

	plainCodes, hashes, err := GenerateRecoveryCodes(mfaRecoveryCodeCount)
	if err != nil {
		return nil, "", err
	}
	if err := s.mfaRepo.EnableTOTPAndReplaceRecoveryCodes(ctx, user.ID, step, hashes); err != nil {
		return nil, "", fmt.Errorf("enable totp: %w", err)
	}
	if err := s.mfaRepo.ElevateSessionFamily(ctx, user.ID, *familyID, mfaElevationMethodTOTP, time.Now().UTC().Add(RefreshTokenTTL)); err != nil {
		return nil, "", fmt.Errorf("elevate session family: %w", err)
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

	plainSecret, _, err := crypto.Decrypt(s.mfaKey, rec.SecretCiphertext)
	if err != nil {
		return "", fmt.Errorf("decrypt totp secret: %w", err)
	}
	step, ok := VerifyTOTPCode(string(plainSecret), code, time.Now().UTC())
	if !ok {
		lockedUntil, _ := s.mfaRepo.RecordFailedTOTPAttempt(ctx, user.ID, mfaMaxFailedAttempts, mfaLockDuration)
		if lockedUntil != nil && lockedUntil.After(time.Now().UTC()) {
			return "", ErrMFALocked
		}
		return "", ErrMFACodeInvalid
	}

	consumed, err := s.mfaRepo.ConsumeTOTPStep(ctx, user.ID, step)
	if err != nil {
		return "", fmt.Errorf("consume totp step: %w", err)
	}
	if !consumed {
		// Either replayed step on another replica or locked concurrently.
		return "", ErrMFACodeInvalid
	}
	if err := s.mfaRepo.ElevateSessionFamily(ctx, user.ID, *familyID, mfaElevationMethodTOTP, time.Now().UTC().Add(RefreshTokenTTL)); err != nil {
		return "", fmt.Errorf("elevate session family: %w", err)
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

	consumed, err := s.mfaRepo.ConsumeRecoveryCode(ctx, user.ID, HashRecoveryCode(recoveryCode))
	if err != nil {
		return "", fmt.Errorf("consume recovery code: %w", err)
	}
	if !consumed {
		lockedUntil, _ := s.mfaRepo.RecordFailedTOTPAttempt(ctx, user.ID, mfaMaxFailedAttempts, mfaLockDuration)
		if lockedUntil != nil && lockedUntil.After(time.Now().UTC()) {
			return "", ErrMFALocked
		}
		return "", ErrMFACodeInvalid
	}
	if err := s.mfaRepo.ElevateSessionFamily(ctx, user.ID, *familyID, mfaElevationMethodCode, time.Now().UTC().Add(RefreshTokenTTL)); err != nil {
		return "", fmt.Errorf("elevate session family: %w", err)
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
