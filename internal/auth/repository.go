package auth

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

// TenantRepository is the subset of postgres.TenantRepo used by auth.
type TenantRepository interface {
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Tenant, error)
	GetByPhone(ctx context.Context, phone string) (*domain.Tenant, error)
}

// UserLookup is the subset of UserRepository used by JWT middleware
// for live token_version checks. Nil is allowed in tests that skip revocation.
type UserLookup interface {
	GetByID(ctx context.Context, id uuid.UUID) (*domain.User, error)
}

// SessionFamilyChecker checks whether a session family is active in durable storage.
type SessionFamilyChecker interface {
	IsFamilyActive(ctx context.Context, familyID uuid.UUID) (bool, error)
}

// SessionStore supports live JWT checks and POST /auth/revoke-sessions.
type SessionStore interface {
	UserLookup
	IncrementTokenVersion(ctx context.Context, id uuid.UUID) error
}

// ValidateAuthDependencies verifies that a production SessionStore implements
// the mandatory SessionFamilyChecker, MFAElevationLookup, and MFAFreshElevationLookup
// extensions before starting the HTTP server (returns an error instead of panicking).
func ValidateAuthDependencies(store SessionStore) error {
	if store == nil {
		return errors.New("auth: missing SessionStore")
	}
	if _, ok := store.(SessionFamilyChecker); !ok {
		return errors.New("auth: SessionStore missing SessionFamilyChecker")
	}
	if _, ok := store.(MFAElevationLookup); !ok {
		return errors.New("auth: SessionStore missing MFAElevationLookup")
	}
	if _, ok := store.(MFAFreshElevationLookup); !ok {
		return errors.New("auth: SessionStore missing MFAFreshElevationLookup")
	}
	return nil
}

// Compile-time assertions that production AuthIdentityRepo satisfies all
// mandatory session-revocation and MFA-elevation contracts.
var (
	_ SessionStore            = (*postgres.AuthIdentityRepo)(nil)
	_ SessionFamilyChecker    = (*postgres.AuthIdentityRepo)(nil)
	_ MFAElevationLookup      = (*postgres.AuthIdentityRepo)(nil)
	_ MFAFreshElevationLookup = (*postgres.AuthIdentityRepo)(nil)
)

// UserRepository is the subset of postgres.UserRepo used by auth.
type UserRepository interface {
	Create(ctx context.Context, u *domain.User) error
	GetByPhone(ctx context.Context, phone string) (*domain.User, error)
	GetByEmail(ctx context.Context, email string) (*domain.User, error)
	GetByFirebaseUID(ctx context.Context, firebaseUID string) (*domain.User, error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.User, error)
	TouchLogin(ctx context.Context, id uuid.UUID) error
	IncrementTokenVersion(ctx context.Context, id uuid.UUID) error
	SetPropertyID(ctx context.Context, userID, propertyID uuid.UUID) error
}

// UserIdentity is an alias to domain.UserIdentity.
type UserIdentity = domain.UserIdentity

// UserIdentityRepository is an optional extension of UserRepository for multi-identity
// listing. All mutations must use AtomicUserIdentityRepository so central auditing cannot be bypassed.
type UserIdentityRepository interface {
	ListUserIdentities(ctx context.Context, userID uuid.UUID) ([]domain.UserIdentity, error)
}

// OTPRepository is the subset of postgres.OTPRepo used by auth.
type OTPRepository interface {
	Create(ctx context.Context, req *postgres.OTPRequest) error
	CreateWithQuota(ctx context.Context, req *postgres.OTPRequest, window time.Duration, max int, cooldown time.Duration) error
	LatestUnused(ctx context.Context, phone string) (*postgres.OTPRequest, error)
	LatestUnusedByPurpose(ctx context.Context, phone string, purpose string, batchID *uuid.UUID) (*postgres.OTPRequest, error)
	IncrementAttempts(ctx context.Context, id uuid.UUID) error
	MarkUsed(ctx context.Context, id uuid.UUID) error
	CountRecent(ctx context.Context, phone string, since time.Time) (int, error)
	CountRecentByPurpose(ctx context.Context, phone string, purpose string, since time.Time) (int, error)
}

// PropertyRepository looks up properties by owner phone or email for first-login user creation.
type PropertyRepository interface {
	GetByOwnerPhone(ctx context.Context, phone string) (*domain.Property, error)
	GetByOwnerEmail(ctx context.Context, email string) (*domain.Property, error)
	GetByInviteCode(ctx context.Context, code string) (*domain.Property, error)
}
