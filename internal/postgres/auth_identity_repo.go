package postgres

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

const authLookupCols = `id, phone, email, role, tenant_id, property_id, firebase_uid, token_version, created_at, last_login_at, disabled_at, profile`

// AuthIdentityRepo separates global pre-authentication identity lookups
// (executed via narrowly scoped SECURITY DEFINER functions on the app pool)
// from maintenance-backed UserRepo mutations.
type AuthIdentityRepo struct {
	lookupDB DBTX
	users    *UserRepo
}

// NewAuthIdentityRepo constructs an AuthIdentityRepo backed by lookupDB
// (typically appPool) for SECURITY DEFINER lookups and users for mutations.
func NewAuthIdentityRepo(lookupDB DBTX, users *UserRepo) *AuthIdentityRepo {
	return &AuthIdentityRepo{lookupDB: lookupDB, users: users}
}

func (r *AuthIdentityRepo) GetByPhone(ctx context.Context, phone string) (*domain.User, error) {
	return scanUser(r.lookupDB.QueryRow(ctx,
		`SELECT `+authLookupCols+` FROM auth_lookup_user_by_phone($1)`,
		strings.TrimSpace(phone),
	))
}

func (r *AuthIdentityRepo) GetByEmail(ctx context.Context, email string) (*domain.User, error) {
	return scanUser(r.lookupDB.QueryRow(ctx,
		`SELECT `+authLookupCols+` FROM auth_lookup_user_by_email($1)`,
		strings.ToLower(strings.TrimSpace(email)),
	))
}

func (r *AuthIdentityRepo) GetByFirebaseUID(ctx context.Context, firebaseUID string) (*domain.User, error) {
	return scanUser(r.lookupDB.QueryRow(ctx,
		`SELECT `+authLookupCols+` FROM auth_lookup_user_by_firebase_uid($1)`,
		firebaseUID,
	))
}

func (r *AuthIdentityRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.User, error) {
	return scanUser(r.lookupDB.QueryRow(ctx,
		`SELECT `+authLookupCols+` FROM auth_lookup_user_by_id($1)`,
		id,
	))
}

func (r *AuthIdentityRepo) GetByTenantID(ctx context.Context, tenantID uuid.UUID) (*domain.User, error) {
	return scanUser(r.lookupDB.QueryRow(ctx,
		`SELECT `+authLookupCols+` FROM auth_lookup_user_by_tenant_id($1)`,
		tenantID,
	))
}

func (r *AuthIdentityRepo) Create(ctx context.Context, u *domain.User) error {
	return r.users.Create(ctx, u)
}

func (r *AuthIdentityRepo) LinkFirebaseUID(ctx context.Context, userID uuid.UUID, firebaseUID string) error {
	return r.users.LinkFirebaseUID(ctx, userID, firebaseUID)
}

func (r *AuthIdentityRepo) ListUserIdentities(ctx context.Context, userID uuid.UUID) ([]domain.UserIdentity, error) {
	return r.users.ListUserIdentities(ctx, userID)
}

func (r *AuthIdentityRepo) LinkUserIdentity(ctx context.Context, userID uuid.UUID, projectID, firebaseUID, provider, linkMethod string) error {
	return r.users.LinkUserIdentity(ctx, userID, projectID, firebaseUID, provider, linkMethod)
}

func (r *AuthIdentityRepo) MergeUserIdentity(ctx context.Context, targetUserID, sourceUserID uuid.UUID, projectID, firebaseUID, provider string) error {
	return r.users.MergeUserIdentity(ctx, targetUserID, sourceUserID, projectID, firebaseUID, provider)
}

func (r *AuthIdentityRepo) TouchLogin(ctx context.Context, id uuid.UUID) error {
	return r.users.TouchLogin(ctx, id)
}

func (r *AuthIdentityRepo) IncrementTokenVersion(ctx context.Context, id uuid.UUID) error {
	return r.users.IncrementTokenVersion(ctx, id)
}

func (r *AuthIdentityRepo) IsFamilyActive(ctx context.Context, familyID uuid.UUID) (bool, error) {
	return r.users.IsFamilyActive(ctx, familyID)
}

func (r *AuthIdentityRepo) SetPropertyID(ctx context.Context, userID, propertyID uuid.UUID) error {
	return r.users.SetPropertyID(ctx, userID, propertyID)
}
