package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

// TOTPState holds the persisted TOTP enrollment and lockout state for a user.
type TOTPState struct {
	UserID           uuid.UUID
	SecretCiphertext []byte
	Enabled          bool
	EnrolledAt       *time.Time
	LastUsedStep     int64
	FailedAttempts   int
	LockedUntil      *time.Time
}

// ErrMFAAlreadyEnrolled is returned when attempting to overwrite an already-enabled TOTP secret.
var ErrMFAAlreadyEnrolled = errors.New("mfa: totp already enrolled")

// MFARepo persists TOTP secrets, single-use recovery codes, replay steps, and session-family elevations.
type MFARepo struct {
	pool *pgxpool.Pool
}

// NewMFARepo creates a new MFARepo backed by pool.
func NewMFARepo(pool *pgxpool.Pool) *MFARepo {
	return &MFARepo{pool: pool}
}

func mfaCtx(ctx context.Context, userID uuid.UUID) context.Context {
	return requestscope.WithUserID(ctx, userID)
}

// GetTOTP returns the TOTP state for userID, or pgx.ErrNoRows if not yet enrolled.
func (r *MFARepo) GetTOTP(ctx context.Context, userID uuid.UUID) (*TOTPState, error) {
	var st TOTPState
	err := WithinTx(mfaCtx(ctx, userID), r.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT user_id, secret_ciphertext, enabled, enrolled_at, last_used_step, failed_attempts, locked_until
			FROM user_mfa_totp
			WHERE user_id = $1
		`, userID).Scan(
			&st.UserID,
			&st.SecretCiphertext,
			&st.Enabled,
			&st.EnrolledAt,
			&st.LastUsedStep,
			&st.FailedAttempts,
			&st.LockedUntil,
		)
	})
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// UpsertPendingTOTP stores a pending (not yet enabled) encrypted TOTP secret for userID.
func (r *MFARepo) UpsertPendingTOTP(ctx context.Context, userID uuid.UUID, secretCiphertext []byte) error {
	return WithinTx(mfaCtx(ctx, userID), r.pool, func(tx pgx.Tx) error {
		var enabled bool
		err := tx.QueryRow(ctx, `SELECT enabled FROM user_mfa_totp WHERE user_id = $1 FOR UPDATE`, userID).Scan(&enabled)
		if err == nil {
			if enabled {
				return ErrMFAAlreadyEnrolled
			}
			_, err = tx.Exec(ctx, `
				UPDATE user_mfa_totp
				SET secret_ciphertext = $2, failed_attempts = 0, locked_until = NULL, updated_at = NOW()
				WHERE user_id = $1
			`, userID, secretCiphertext)
			return err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO user_mfa_totp (user_id, secret_ciphertext, enabled)
			VALUES ($1, $2, false)
		`, userID, secretCiphertext)
		return err
	})
}

// EnableTOTPAndReplaceRecoveryCodes marks TOTP enabled at step and stores hashed single-use recovery codes.
func (r *MFARepo) EnableTOTPAndReplaceRecoveryCodes(ctx context.Context, userID uuid.UUID, step int64, codeHashes []string) error {
	return WithinTx(mfaCtx(ctx, userID), r.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE user_mfa_totp
			SET enabled = true,
			    enrolled_at = COALESCE(enrolled_at, NOW()),
			    last_used_step = GREATEST(last_used_step, $2),
			    failed_attempts = 0,
			    locked_until = NULL,
			    updated_at = NOW()
			WHERE user_id = $1
		`, userID, step)
		if err != nil {
			return fmt.Errorf("enable totp: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		if _, err := tx.Exec(ctx, `DELETE FROM user_mfa_recovery_codes WHERE user_id = $1`, userID); err != nil {
			return fmt.Errorf("clear recovery codes: %w", err)
		}
		for _, h := range codeHashes {
			if _, err := tx.Exec(ctx, `
				INSERT INTO user_mfa_recovery_codes (user_id, code_hash)
				VALUES ($1, $2)
			`, userID, h); err != nil {
				return fmt.Errorf("insert recovery code: %w", err)
			}
		}
		if _, err := tx.Exec(ctx, `SELECT mfa_complete_initial_owner_bootstrap($1)`, userID); err != nil {
			return fmt.Errorf("complete initial owner bootstrap: %w", err)
		}
		return nil
	})
}

// ConsumeTOTPStep atomically advances last_used_step if step > last_used_step, TOTP is enabled, and not locked.
// This prevents TOTP replay across multiple API replicas.
func (r *MFARepo) ConsumeTOTPStep(ctx context.Context, userID uuid.UUID, step int64) (bool, error) {
	var consumed bool
	err := WithinTx(mfaCtx(ctx, userID), r.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE user_mfa_totp
			SET last_used_step = $2,
			    failed_attempts = 0,
			    locked_until = NULL,
			    updated_at = NOW()
			WHERE user_id = $1
			  AND enabled = true
			  AND last_used_step < $2
			  AND (locked_until IS NULL OR locked_until <= NOW())
		`, userID, step)
		if err != nil {
			return err
		}
		consumed = tag.RowsAffected() == 1
		return nil
	})
	return consumed, err
}

// RecordFailedTOTPAttempt increments failed_attempts and applies a lockout when maxAttempts is reached.
func (r *MFARepo) RecordFailedTOTPAttempt(ctx context.Context, userID uuid.UUID, maxAttempts int, lockDuration time.Duration) (*time.Time, error) {
	var lockedUntil *time.Time
	err := WithinTx(mfaCtx(ctx, userID), r.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			UPDATE user_mfa_totp
			SET failed_attempts = CASE
			        WHEN locked_until IS NOT NULL AND locked_until <= NOW() THEN 1
			        ELSE failed_attempts + 1
			    END,
			    locked_until = CASE
			        WHEN (CASE WHEN locked_until IS NOT NULL AND locked_until <= NOW() THEN 1 ELSE failed_attempts + 1 END) >= $2
			        THEN NOW() + ($3 * INTERVAL '1 second')
			        WHEN locked_until IS NOT NULL AND locked_until <= NOW()
			        THEN NULL
			        ELSE locked_until
			    END,
			    updated_at = NOW()
			WHERE user_id = $1
			RETURNING locked_until
		`, userID, maxAttempts, int64(lockDuration.Seconds())).Scan(&lockedUntil)
	})
	if err != nil {
		return nil, err
	}
	return lockedUntil, nil
}

// ConsumeRecoveryCode atomically marks a single-use recovery code as used.
func (r *MFARepo) ConsumeRecoveryCode(ctx context.Context, userID uuid.UUID, codeHash string) (bool, error) {
	var consumed bool
	err := WithinTx(mfaCtx(ctx, userID), r.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE user_mfa_recovery_codes
			SET used_at = NOW()
			WHERE user_id = $1
			  AND code_hash = $2
			  AND used_at IS NULL
		`, userID, codeHash)
		if err != nil {
			return err
		}
		consumed = tag.RowsAffected() == 1
		return nil
	})
	return consumed, err
}

// ElevateSessionFamily persists MFA elevation for a refresh token family in PostgreSQL.
func (r *MFARepo) ElevateSessionFamily(ctx context.Context, userID, familyID uuid.UUID, method string, expiresAt time.Time) error {
	return WithinTx(mfaCtx(ctx, userID), r.pool, func(tx pgx.Tx) error {
		return elevateSessionFamilyTx(ctx, tx, userID, familyID, method, expiresAt)
	})
}

func elevateSessionFamilyTx(ctx context.Context, tx pgx.Tx, userID, familyID uuid.UUID, method string, expiresAt time.Time) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO session_mfa_elevations (family_id, user_id, method, verified_at, expires_at)
		VALUES ($1, $2, $3, NOW(), $4)
		ON CONFLICT (family_id) DO UPDATE
		SET method = EXCLUDED.method,
		    verified_at = NOW(),
		    expires_at = EXCLUDED.expires_at
	`, familyID, userID, method, expiresAt)
	return err
}

// ConfirmTOTPEnrollmentAndElevate atomically enables TOTP, replaces recovery codes,
// completes initial owner bootstrap, elevates the session family, and runs auditTxFn
// in one PostgreSQL transaction.
func (r *MFARepo) ConfirmTOTPEnrollmentAndElevate(
	ctx context.Context,
	userID, familyID uuid.UUID,
	step int64,
	codeHashes []string,
	method string,
	expiresAt time.Time,
	auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error),
) error {
	if auditTxFn == nil {
		return fmt.Errorf("mfa: atomic audit hook is required")
	}
	if err := WithinTx(mfaCtx(ctx, userID), r.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE user_mfa_totp
			SET enabled = true,
			    enrolled_at = COALESCE(enrolled_at, NOW()),
			    last_used_step = GREATEST(last_used_step, $2),
			    failed_attempts = 0,
			    locked_until = NULL,
			    updated_at = NOW()
			WHERE user_id = $1
			  AND enabled = false
			  AND (locked_until IS NULL OR locked_until <= NOW())
		`, userID, step)
		if err != nil {
			return fmt.Errorf("enable totp: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		if _, err := tx.Exec(ctx, `DELETE FROM user_mfa_recovery_codes WHERE user_id = $1`, userID); err != nil {
			return fmt.Errorf("clear recovery codes: %w", err)
		}
		for _, h := range codeHashes {
			if _, err := tx.Exec(ctx, `
				INSERT INTO user_mfa_recovery_codes (user_id, code_hash)
				VALUES ($1, $2)
			`, userID, h); err != nil {
				return fmt.Errorf("insert recovery code: %w", err)
			}
		}
		if _, err := tx.Exec(ctx, `SELECT mfa_complete_initial_owner_bootstrap($1)`, userID); err != nil {
			return fmt.Errorf("complete initial owner bootstrap: %w", err)
		}
		if err := elevateSessionFamilyTx(ctx, tx, userID, familyID, method, expiresAt); err != nil {
			return fmt.Errorf("elevate session family: %w", err)
		}
		onCommit, aerr := auditTxFn(ctx, tx)
		if aerr != nil {
			return aerr
		}
		if !AddPostCommit(ctx, tx, onCommit) {
			return fmt.Errorf("mfa: cannot defer post-commit callback without PostCommitQueue")
		}
		return nil
	}); err != nil {
		return err
	}
	return nil
}

// ConsumeTOTPStepAndElevate atomically consumes a TOTP step, elevates the session family,
// and runs auditTxFn in one PostgreSQL transaction.
func (r *MFARepo) ConsumeTOTPStepAndElevate(
	ctx context.Context,
	userID, familyID uuid.UUID,
	step int64,
	method string,
	expiresAt time.Time,
	auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error),
) (bool, error) {
	if auditTxFn == nil {
		return false, fmt.Errorf("mfa: atomic audit hook is required")
	}
	var consumed bool
	err := WithinTx(mfaCtx(ctx, userID), r.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE user_mfa_totp
			SET last_used_step = $2,
			    failed_attempts = 0,
			    locked_until = NULL,
			    updated_at = NOW()
			WHERE user_id = $1
			  AND enabled = true
			  AND last_used_step < $2
			  AND (locked_until IS NULL OR locked_until <= NOW())
		`, userID, step)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			consumed = false
			return nil
		}
		if err := elevateSessionFamilyTx(ctx, tx, userID, familyID, method, expiresAt); err != nil {
			return fmt.Errorf("elevate session family: %w", err)
		}
		onCommit, aerr := auditTxFn(ctx, tx)
		if aerr != nil {
			return aerr
		}
		if !AddPostCommit(ctx, tx, onCommit) {
			return fmt.Errorf("mfa: cannot defer post-commit callback without PostCommitQueue")
		}
		consumed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return consumed, nil
}

// ConsumeRecoveryCodeAndElevate atomically consumes a single-use recovery code, elevates the
// session family, and runs auditTxFn in one PostgreSQL transaction.
func (r *MFARepo) ConsumeRecoveryCodeAndElevate(
	ctx context.Context,
	userID, familyID uuid.UUID,
	codeHash string,
	method string,
	expiresAt time.Time,
	auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error),
) (bool, error) {
	if auditTxFn == nil {
		return false, fmt.Errorf("mfa: atomic audit hook is required")
	}
	var consumed bool
	err := WithinTx(mfaCtx(ctx, userID), r.pool, func(tx pgx.Tx) error {
		// Serialize concurrent recovery attempts against user_mfa_totp and enforce lockout
		// atomically inside the transaction so parallel requests cannot bypass locked_until.
		var lockedUntil *time.Time
		var enabled bool
		if err := tx.QueryRow(ctx, `
			SELECT enabled, locked_until
			FROM user_mfa_totp
			WHERE user_id = $1
			FOR UPDATE
		`, userID).Scan(&enabled, &lockedUntil); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				consumed = false
				return nil
			}
			return err
		}
		if !enabled || (lockedUntil != nil && lockedUntil.After(time.Now().UTC())) {
			consumed = false
			return nil
		}
		tag, err := tx.Exec(ctx, `
			UPDATE user_mfa_recovery_codes
			SET used_at = NOW()
			WHERE user_id = $1
			  AND code_hash = $2
			  AND used_at IS NULL
		`, userID, codeHash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			consumed = false
			return nil
		}
		if _, err := tx.Exec(ctx, `
			UPDATE user_mfa_totp
			SET failed_attempts = 0,
			    locked_until = NULL,
			    updated_at = NOW()
			WHERE user_id = $1
		`, userID); err != nil {
			return err
		}
		if err := elevateSessionFamilyTx(ctx, tx, userID, familyID, method, expiresAt); err != nil {
			return fmt.Errorf("elevate session family: %w", err)
		}
		onCommit, aerr := auditTxFn(ctx, tx)
		if aerr != nil {
			return aerr
		}
		if !AddPostCommit(ctx, tx, onCommit) {
			return fmt.Errorf("mfa: cannot defer post-commit callback without PostCommitQueue")
		}
		consumed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return consumed, nil
}

// ConsumeRecoveryCodeAndElevateOrRecordFailure atomically checks lockout under FOR UPDATE
// on user_mfa_totp, consumes a single-use recovery code and elevates the session family on
// match, or increments failed_attempts (applying lockout at maxAttempts) inside the same
// transaction on mismatch. This prevents concurrent invalid guesses from passing the lockout
// check before earlier failures are recorded.
func (r *MFARepo) ConsumeRecoveryCodeAndElevateOrRecordFailure(
	ctx context.Context,
	userID, familyID uuid.UUID,
	codeHash string,
	method string,
	expiresAt time.Time,
	maxAttempts int,
	lockDuration time.Duration,
	auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error),
) (bool, *time.Time, error) {
	if auditTxFn == nil {
		return false, nil, fmt.Errorf("mfa: atomic audit hook is required")
	}
	var consumed bool
	var lockedUntilOut *time.Time
	err := WithinTx(mfaCtx(ctx, userID), r.pool, func(tx pgx.Tx) error {
		var lockedUntil *time.Time
		var enabled bool
		if err := tx.QueryRow(ctx, `
			SELECT enabled, locked_until
			FROM user_mfa_totp
			WHERE user_id = $1
			FOR UPDATE
		`, userID).Scan(&enabled, &lockedUntil); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				consumed = false
				return nil
			}
			return err
		}
		if !enabled {
			consumed = false
			return nil
		}
		if lockedUntil != nil && lockedUntil.After(time.Now().UTC()) {
			consumed = false
			lockedUntilOut = lockedUntil
			return nil
		}
		tag, err := tx.Exec(ctx, `
			UPDATE user_mfa_recovery_codes
			SET used_at = NOW()
			WHERE user_id = $1
			  AND code_hash = $2
			  AND used_at IS NULL
		`, userID, codeHash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			if err := tx.QueryRow(ctx, `
				UPDATE user_mfa_totp
				SET failed_attempts = CASE
				        WHEN locked_until IS NOT NULL AND locked_until <= NOW() THEN 1
				        ELSE failed_attempts + 1
				    END,
				    locked_until = CASE
				        WHEN (CASE WHEN locked_until IS NOT NULL AND locked_until <= NOW() THEN 1 ELSE failed_attempts + 1 END) >= $2
				        THEN NOW() + ($3 * INTERVAL '1 second')
				        WHEN locked_until IS NOT NULL AND locked_until <= NOW()
				        THEN NULL
				        ELSE locked_until
				    END,
				    updated_at = NOW()
				WHERE user_id = $1
				RETURNING locked_until
			`, userID, maxAttempts, int64(lockDuration.Seconds())).Scan(&lockedUntilOut); err != nil {
				return err
			}
			consumed = false
			return nil
		}
		if _, err := tx.Exec(ctx, `
			UPDATE user_mfa_totp
			SET failed_attempts = 0,
			    locked_until = NULL,
			    updated_at = NOW()
			WHERE user_id = $1
		`, userID); err != nil {
			return err
		}
		if err := elevateSessionFamilyTx(ctx, tx, userID, familyID, method, expiresAt); err != nil {
			return fmt.Errorf("elevate session family: %w", err)
		}
		onCommit, aerr := auditTxFn(ctx, tx)
		if aerr != nil {
			return aerr
		}
		if !AddPostCommit(ctx, tx, onCommit) {
			return fmt.Errorf("mfa: cannot defer post-commit callback without PostCommitQueue")
		}
		consumed = true
		return nil
	})
	if err != nil {
		return false, nil, err
	}
	return consumed, lockedUntilOut, nil
}

// IsFamilyMFAElevated returns true if familyID has an active, non-expired MFA elevation for userID.
func (r *MFARepo) IsFamilyMFAElevated(ctx context.Context, userID, familyID uuid.UUID) (bool, error) {
	var elevated bool
	err := WithinTx(mfaCtx(ctx, userID), r.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM session_mfa_elevations
				WHERE family_id = $1
				  AND user_id = $2
				  AND expires_at > NOW()
			)
		`, familyID, userID).Scan(&elevated)
	})
	return elevated, err
}

// IsFamilyMFAElevatedWithin returns true if familyID has an active, non-expired MFA elevation
// for userID whose verified_at is no older than maxAge.
func (r *MFARepo) IsFamilyMFAElevatedWithin(ctx context.Context, userID, familyID uuid.UUID, maxAge time.Duration) (bool, error) {
	var elevated bool
	maxAgeSec := int64(maxAge.Seconds())
	err := WithinTx(mfaCtx(ctx, userID), r.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM session_mfa_elevations
				WHERE family_id = $1
				  AND user_id = $2
				  AND expires_at > NOW()
				  AND verified_at >= NOW() - ($3 * INTERVAL '1 second')
			)
		`, familyID, userID, maxAgeSec).Scan(&elevated)
	})
	return elevated, err
}

// RevokeFamilyElevation removes MFA elevation for a single session family.
func (r *MFARepo) RevokeFamilyElevation(ctx context.Context, userID, familyID uuid.UUID) error {
	return WithinTx(mfaCtx(ctx, userID), r.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			DELETE FROM session_mfa_elevations
			WHERE family_id = $1 AND user_id = $2
		`, familyID, userID)
		return err
	})
}

// RevokeAllUserElevations removes all MFA elevations for userID.
func (r *MFARepo) RevokeAllUserElevations(ctx context.Context, userID uuid.UUID) error {
	return WithinTx(mfaCtx(ctx, userID), r.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			DELETE FROM session_mfa_elevations
			WHERE user_id = $1
		`, userID)
		return err
	})
}

// BootstrapTokenInput captures authoritative identity metadata for CLI-issued bootstrap tokens.
type BootstrapTokenInput struct {
	UserID                     uuid.UUID
	TargetRole                 string
	PropertyID                 *uuid.UUID
	TokenHash                  string
	FirebaseProjectID          string
	IssuerUID                  string
	IssuerEmail                string
	ApproverUID                *string
	ApproverEmail              *string
	ExpiresAt                  time.Time
	AllowInitialOwnerBootstrap bool
}

// ErrAdminIdentityNotFound indicates the Firebase identity has no active canonical or legacy admin mapping.
var ErrAdminIdentityNotFound = errors.New("admin identity not found")

// CreateAdminBootstrapToken stores an admin/CLI-issued bootstrap token via the SECURITY DEFINER DB function.
func (r *MFARepo) CreateAdminBootstrapToken(ctx context.Context, in BootstrapTokenInput) error {
	_, err := r.CreateAdminBootstrapTokenWithID(ctx, in)
	return err
}

// CreateAdminBootstrapTokenWithID stores an admin/CLI-issued bootstrap token via the SECURITY DEFINER
// DB function and returns the created token record ID.
func (r *MFARepo) CreateAdminBootstrapTokenWithID(ctx context.Context, in BootstrapTokenInput) (uuid.UUID, error) {
	var approverUID, approverEmail string
	if in.ApproverUID != nil {
		approverUID = *in.ApproverUID
	}
	if in.ApproverEmail != nil {
		approverEmail = *in.ApproverEmail
	}
	var tokenID uuid.UUID
	err := r.pool.QueryRow(ctx, `
		SELECT mfa_create_admin_bootstrap_token($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
	`, in.UserID, in.TargetRole, in.PropertyID, in.TokenHash, in.FirebaseProjectID,
		in.IssuerUID, in.IssuerEmail, approverUID, approverEmail, in.ExpiresAt, in.AllowInitialOwnerBootstrap).Scan(&tokenID)
	return tokenID, err
}

// LookupAdminByFirebaseUID resolves an administrator account by Firebase project + UID via the SECURITY DEFINER DB function.
func (r *MFARepo) LookupAdminByFirebaseUID(ctx context.Context, projectID, uid string) (userID uuid.UUID, email, role string, active bool, err error) {
	err = r.pool.QueryRow(ctx, `
		SELECT user_id, email, role, is_active
		FROM mfa_lookup_admin_by_firebase_uid($1, $2)
	`, projectID, uid).Scan(&userID, &email, &role, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, "", "", false, ErrAdminIdentityNotFound
	}
	return userID, email, role, active, err
}

// LookupBootstrapTarget resolves an active bootstrap target user, its role, and optional property ID.
func (r *MFARepo) LookupBootstrapTarget(ctx context.Context, userID uuid.UUID) (role string, propertyID *uuid.UUID, err error) {
	var resolvedID uuid.UUID
	err = r.pool.QueryRow(ctx, `
		SELECT user_id, role, property_id
		FROM mfa_lookup_bootstrap_target($1)
	`, userID).Scan(&resolvedID, &role, &propertyID)
	return role, propertyID, err
}

// RevokeAdminBootstrapToken revokes an unconsumed admin bootstrap token record (e.g. if delivery fails).
func (r *MFARepo) RevokeAdminBootstrapToken(ctx context.Context, tokenID uuid.UUID, reason string) (bool, error) {
	var revoked bool
	err := r.pool.QueryRow(ctx, `
		SELECT mfa_revoke_admin_bootstrap_token($1, $2)
	`, tokenID, reason).Scan(&revoked)
	return revoked, err
}

// RecordBootstrapDeliveryAudit records the delivery and revocation outcome for an admin bootstrap token.
func (r *MFARepo) RecordBootstrapDeliveryAudit(ctx context.Context, tokenID uuid.UUID, deliveryMethod, deliveryOutcome, revocationOutcome string) error {
	_, err := r.pool.Exec(ctx, `
		SELECT mfa_record_bootstrap_delivery_audit($1, $2, $3, $4)
	`, tokenID, deliveryMethod, deliveryOutcome, revocationOutcome)
	return err
}

// CreateManagerBootstrapToken issues a manager bootstrap token via the SECURITY DEFINER DB function
// while keeping user_mfa_bootstrap_tokens RLS strictly restricted to target user_id.
func (r *MFARepo) CreateManagerBootstrapToken(ctx context.Context, ownerID, ownerPropID, managerID uuid.UUID, tokenHash, issuedBy string, expiresAt time.Time) error {
	txCtx := requestscope.WithUserID(ctx, ownerID)
	txCtx = requestscope.WithPropertyID(txCtx, ownerPropID)
	txCtx = requestscope.WithRole(txCtx, "owner")
	return WithinTx(txCtx, r.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(txCtx, `SELECT mfa_create_manager_bootstrap_token($1, $2, $3, $4, $5)`,
			managerID, ownerPropID, tokenHash, issuedBy, expiresAt)
		return err
	})
}

// ConsumeBootstrapAndUpsertPendingTOTP atomically validates and consumes a bootstrap token
// and persists the pending TOTP secret within a single PostgreSQL transaction (C2-AUTH-01-F).
func (r *MFARepo) ConsumeBootstrapAndUpsertPendingTOTP(ctx context.Context, userID uuid.UUID, targetRole string, propertyID *uuid.UUID, tokenHash string, secretCiphertext []byte) (bool, error) {
	var consumed bool
	txCtx := mfaCtx(ctx, userID)
	err := WithinTx(txCtx, r.pool, func(tx pgx.Tx) error {
		var enabled bool
		err := tx.QueryRow(txCtx, `SELECT enabled FROM user_mfa_totp WHERE user_id = $1 FOR UPDATE`, userID).Scan(&enabled)
		if err == nil && enabled {
			return ErrMFAAlreadyEnrolled
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		tag, err := tx.Exec(txCtx, `
			UPDATE user_mfa_bootstrap_tokens
			SET consumed_at = NOW()
			WHERE token_hash = $1
			  AND user_id = $2
			  AND target_role = $3
			  AND ($3 <> 'manager' OR property_id = $4)
			  AND consumed_at IS NULL
			  AND revoked_at IS NULL
			  AND expires_at > NOW()
		`, tokenHash, userID, targetRole, propertyID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			consumed = false
			return nil
		}

		if _, err := tx.Exec(txCtx, `
			INSERT INTO user_mfa_totp (user_id, secret_ciphertext, enabled)
			VALUES ($1, $2, false)
			ON CONFLICT (user_id) DO UPDATE
			SET secret_ciphertext = EXCLUDED.secret_ciphertext,
			    failed_attempts = 0,
			    locked_until = NULL,
			    updated_at = NOW()
		`, userID, secretCiphertext); err != nil {
			return err
		}
		consumed = true
		return nil
	})
	return consumed, err
}

// IsFamilyMFAElevated satisfies auth.MFAElevationLookup on UserRepo for authoritative middleware checks.
// Always establishes transaction-scoped pgapp_app + app.current_user_id context for FORCE RLS.
func (r *UserRepo) IsFamilyMFAElevated(ctx context.Context, userID, familyID uuid.UUID) (bool, error) {
	if r.db == nil {
		return false, fmt.Errorf("mfa: nil db")
	}
	scopedCtx := requestscope.WithUserID(ctx, userID)
	if pool, ok := r.db.(*pgxpool.Pool); ok {
		return NewMFARepo(pool).IsFamilyMFAElevated(scopedCtx, userID, familyID)
	}
	var elevated bool
	err := r.db.QueryRow(scopedCtx, `
		SELECT EXISTS (
			SELECT 1
			FROM session_mfa_elevations
			WHERE family_id = $1
			  AND user_id = $2
			  AND expires_at > NOW()
		)
	`, familyID, userID).Scan(&elevated)
	return elevated, err
}

// IsFamilyMFAElevatedWithin satisfies auth.MFAFreshElevationLookup on UserRepo.
func (r *UserRepo) IsFamilyMFAElevatedWithin(ctx context.Context, userID, familyID uuid.UUID, maxAge time.Duration) (bool, error) {
	if r.db == nil {
		return false, fmt.Errorf("mfa: nil db")
	}
	scopedCtx := requestscope.WithUserID(ctx, userID)
	if pool, ok := r.db.(*pgxpool.Pool); ok {
		return NewMFARepo(pool).IsFamilyMFAElevatedWithin(scopedCtx, userID, familyID, maxAge)
	}
	var elevated bool
	maxAgeSec := int64(maxAge.Seconds())
	err := r.db.QueryRow(scopedCtx, `
		SELECT EXISTS (
			SELECT 1
			FROM session_mfa_elevations
			WHERE family_id = $1
			  AND user_id = $2
			  AND expires_at > NOW()
			  AND verified_at >= NOW() - ($3 * INTERVAL '1 second')
		)
	`, familyID, userID, maxAgeSec).Scan(&elevated)
	return elevated, err
}
