package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/crypto"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type stubMFARepo struct {
	totpState   *postgres.TOTPState
	recordErr   error
	lockedUntil *time.Time
	elevated    bool
}

func (s *stubMFARepo) GetTOTP(context.Context, uuid.UUID) (*postgres.TOTPState, error) {
	return s.totpState, nil
}
func (s *stubMFARepo) UpsertPendingTOTP(context.Context, uuid.UUID, []byte) error { return nil }
func (s *stubMFARepo) EnableTOTPAndReplaceRecoveryCodes(context.Context, uuid.UUID, int64, []string) error {
	return nil
}
func (s *stubMFARepo) ConsumeTOTPStep(context.Context, uuid.UUID, int64) (bool, error) {
	return false, nil
}
func (s *stubMFARepo) RecordFailedTOTPAttempt(context.Context, uuid.UUID, int, time.Duration) (*time.Time, error) {
	return s.lockedUntil, s.recordErr
}
func (s *stubMFARepo) ConsumeRecoveryCode(context.Context, uuid.UUID, string) (bool, error) {
	return false, nil
}
func (s *stubMFARepo) ElevateSessionFamily(context.Context, uuid.UUID, uuid.UUID, string, time.Time) error {
	s.elevated = true
	return nil
}
func (s *stubMFARepo) IsFamilyMFAElevated(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return false, nil
}
func (s *stubMFARepo) RevokeFamilyElevation(context.Context, uuid.UUID, uuid.UUID) error { return nil }
func (s *stubMFARepo) RevokeAllUserElevations(context.Context, uuid.UUID) error          { return nil }
func (s *stubMFARepo) CreateManagerBootstrapToken(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string, string, time.Time) error {
	return nil
}
func (s *stubMFARepo) ConsumeBootstrapAndUpsertPendingTOTP(context.Context, uuid.UUID, string, *uuid.UUID, string, []byte) (bool, error) {
	return false, nil
}
func (s *stubMFARepo) ConfirmTOTPEnrollmentAndElevate(ctx context.Context, _ uuid.UUID, _ uuid.UUID, _ int64, _ []string, _ string, _ time.Time, auditTxFn func(context.Context, pgx.Tx) (func(), error)) error {
	onCommit, err := auditTxFn(ctx, nil)
	if err != nil {
		return err
	}
	s.elevated = true
	if onCommit != nil {
		onCommit()
	}
	return nil
}
func (s *stubMFARepo) ConsumeTOTPStepAndElevate(ctx context.Context, _ uuid.UUID, _ uuid.UUID, _ int64, _ string, _ time.Time, auditTxFn func(context.Context, pgx.Tx) (func(), error)) (bool, error) {
	onCommit, err := auditTxFn(ctx, nil)
	if err != nil {
		return false, err
	}
	s.elevated = true
	if onCommit != nil {
		onCommit()
	}
	return true, nil
}
func (s *stubMFARepo) ConsumeRecoveryCodeAndElevate(_ context.Context, _ uuid.UUID, _ uuid.UUID, _, _ string, _ time.Time, _ func(context.Context, pgx.Tx) (func(), error)) (bool, error) {
	return false, nil
}
func (s *stubMFARepo) ConsumeRecoveryCodeAndElevateOrRecordFailure(_ context.Context, _ uuid.UUID, _ uuid.UUID, _, _ string, _ time.Time, _ int, _ time.Duration, _ func(context.Context, pgx.Tx) (func(), error)) (bool, *time.Time, error) {
	return false, s.lockedUntil, s.recordErr
}

type stubAtomicAudit struct {
	err error
}

func (a *stubAtomicAudit) RecordInTx(_ context.Context, _ pgx.Tx, _ postgres.AuthAuditEvent) (func(), error) {
	return func() {}, a.err
}

func TestMFAFailurePaths_PropagateCounterErrorsAndLockout(t *testing.T) {
	mfaKey := make([]byte, 32)
	for i := range mfaKey {
		mfaKey[i] = byte(i + 1)
	}
	ct, err := crypto.Encrypt(mfaKey, []byte("JBSWY3DPEHPK3PXP"))
	if err != nil {
		t.Fatalf("crypto.Encrypt error: %v", err)
	}

	user := &domain.User{
		ID:   uuid.New(),
		Role: domain.RoleOwner,
	}
	familyID := uuid.New()
	futureLock := time.Now().UTC().Add(10 * time.Minute)
	dbErr := errors.New("postgres write failed")

	tests := []struct {
		name      string
		enabled   bool
		recordErr error
		lockUntil *time.Time
		invoke    func(svc *Service) (string, error)
		wantErr   error
	}{
		{
			name:    "enrollment confirm invalid code persists counter",
			enabled: false,
			invoke: func(svc *Service) (string, error) {
				_, tok, err := svc.ConfirmTOTPEnrollment(context.Background(), user, &familyID, "000000")
				return tok, err
			},
			wantErr: ErrMFACodeInvalid,
		},
		{
			name:      "enrollment confirm counter write error fails closed",
			enabled:   false,
			recordErr: dbErr,
			invoke: func(svc *Service) (string, error) {
				_, tok, err := svc.ConfirmTOTPEnrollment(context.Background(), user, &familyID, "000000")
				return tok, err
			},
			wantErr: dbErr,
		},
		{
			name:      "enrollment confirm lockout returns ErrMFALocked",
			enabled:   false,
			lockUntil: &futureLock,
			invoke: func(svc *Service) (string, error) {
				_, tok, err := svc.ConfirmTOTPEnrollment(context.Background(), user, &familyID, "000000")
				return tok, err
			},
			wantErr: ErrMFALocked,
		},
		{
			name:    "verify totp invalid code persists counter",
			enabled: true,
			invoke: func(svc *Service) (string, error) {
				return svc.VerifyTOTPAndElevate(context.Background(), user, &familyID, "000000")
			},
			wantErr: ErrMFACodeInvalid,
		},
		{
			name:      "verify totp counter write error fails closed",
			enabled:   true,
			recordErr: dbErr,
			invoke: func(svc *Service) (string, error) {
				return svc.VerifyTOTPAndElevate(context.Background(), user, &familyID, "000000")
			},
			wantErr: dbErr,
		},
		{
			name:      "verify totp lockout returns ErrMFALocked",
			enabled:   true,
			lockUntil: &futureLock,
			invoke: func(svc *Service) (string, error) {
				return svc.VerifyTOTPAndElevate(context.Background(), user, &familyID, "000000")
			},
			wantErr: ErrMFALocked,
		},
		{
			name:    "verify recovery invalid code persists counter",
			enabled: true,
			invoke: func(svc *Service) (string, error) {
				return svc.VerifyRecoveryCodeAndElevate(context.Background(), user, &familyID, "WRONG-CODE")
			},
			wantErr: ErrMFACodeInvalid,
		},
		{
			name:      "verify recovery counter write error fails closed",
			enabled:   true,
			recordErr: dbErr,
			invoke: func(svc *Service) (string, error) {
				return svc.VerifyRecoveryCodeAndElevate(context.Background(), user, &familyID, "WRONG-CODE")
			},
			wantErr: dbErr,
		},
		{
			name:      "verify recovery lockout returns ErrMFALocked",
			enabled:   true,
			lockUntil: &futureLock,
			invoke: func(svc *Service) (string, error) {
				return svc.VerifyRecoveryCodeAndElevate(context.Background(), user, &familyID, "WRONG-CODE")
			},
			wantErr: ErrMFALocked,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := &stubMFARepo{
				totpState: &postgres.TOTPState{
					UserID:           user.ID,
					Enabled:          tc.enabled,
					SecretCiphertext: ct,
				},
				recordErr:   tc.recordErr,
				lockedUntil: tc.lockUntil,
			}
			svc := &Service{
				jwtSecret:   "test-jwt-secret-min-32-chars-long-abc",
				mfaKey:      mfaKey,
				mfaRepo:     repo,
				atomicAudit: &stubAtomicAudit{},
			}
			tok, err := tc.invoke(svc)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err=%v, want %v", err, tc.wantErr)
			}
			if tok != "" {
				t.Fatalf("expected empty access token on failure, got %q", tok)
			}
			if repo.elevated {
				t.Fatal("expected session family not to be elevated on failure")
			}
		})
	}
}
