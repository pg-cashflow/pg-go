package postgres

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

const authLookupCols = `id, phone, email, role, tenant_id, property_id, firebase_uid, token_version, created_at, last_login_at, disabled_at, profile`

// AuthIdentityRepo separates global pre-authentication identity lookups and
// restricted auth-writer mutations (executed via SECURITY DEFINER functions on
// scopedDB/appPool) from property-scoped UserRepo operations.
type AuthIdentityRepo struct {
	scopedDB  DBTX
	identRepo *UserRepo
}

// NewAuthIdentityRepo constructs an AuthIdentityRepo backed by scopedDB
// (pgapp_app) for RLS-enforced self-scope reads and SECURITY DEFINER auth
// functions, plus identDB (maintPool) solely for user_identities/refresh_tokens.
func NewAuthIdentityRepo(scopedDB, identDB DBTX) *AuthIdentityRepo {
	return &AuthIdentityRepo{
		scopedDB:  scopedDB,
		identRepo: NewUserRepo(identDB),
	}
}

func (r *AuthIdentityRepo) GetByPhone(ctx context.Context, phone string) (*domain.User, error) {
	return scanUser(r.scopedDB.QueryRow(ctx,
		`SELECT `+authLookupCols+` FROM auth_lookup_user_by_phone($1)`,
		strings.TrimSpace(phone),
	))
}

func (r *AuthIdentityRepo) GetByEmail(ctx context.Context, email string) (*domain.User, error) {
	return scanUser(r.scopedDB.QueryRow(ctx,
		`SELECT `+authLookupCols+` FROM auth_lookup_user_by_email($1)`,
		strings.ToLower(strings.TrimSpace(email)),
	))
}

func (r *AuthIdentityRepo) GetByFirebaseUID(ctx context.Context, firebaseUID string) (*domain.User, error) {
	return scanUser(r.scopedDB.QueryRow(ctx,
		`SELECT `+authLookupCols+` FROM auth_lookup_user_by_firebase_uid($1)`,
		firebaseUID,
	))
}

// GetByID reads via pgapp_app RLS self-scope (requires app.current_user_id or
// app.current_property_id in context).
func (r *AuthIdentityRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.User, error) {
	return scanUser(r.scopedDB.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id=$1`, id))
}

// GetByTenantID reads via pgapp_app RLS property-scope.
func (r *AuthIdentityRepo) GetByTenantID(ctx context.Context, tenantID uuid.UUID) (*domain.User, error) {
	return scanUser(r.scopedDB.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE tenant_id=$1`, tenantID))
}

func (r *AuthIdentityRepo) Create(ctx context.Context, u *domain.User) error {
	u.CreatedAt = time.Now().UTC()
	var email *string
	if strings.TrimSpace(u.Email) != "" {
		lower := strings.ToLower(strings.TrimSpace(u.Email))
		email = &lower
	}
	phone := nullIfEmptyStr(u.Phone)
	profile := strings.TrimSpace(u.Profile)
	if profile == "" {
		profile = "custom"
	}
	if _, hasActor := requestscope.UserIDFromContext(ctx); hasActor {
		return r.scopedDB.QueryRow(ctx, `
			SELECT auth_create_user($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			phone, email, string(u.Role), u.TenantID, u.PropertyID, u.FirebaseUID, u.CreatedAt, u.LastLoginAt, u.DisabledAt, profile,
		).Scan(&u.ID)
	}
	return r.identRepo.db.QueryRow(ctx, `
		SELECT auth_preauth_create_user($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		phone, email, string(u.Role), u.TenantID, u.PropertyID, u.FirebaseUID, u.CreatedAt, u.LastLoginAt, u.DisabledAt, profile,
	).Scan(&u.ID)
}

func (r *AuthIdentityRepo) TouchLogin(ctx context.Context, id uuid.UUID) error {
	_, err := r.scopedDB.Exec(ctx, `SELECT auth_touch_login($1)`, id)
	return err
}

func (r *AuthIdentityRepo) IncrementTokenVersion(ctx context.Context, id uuid.UUID) error {
	var rows int
	if err := r.scopedDB.QueryRow(ctx, `SELECT auth_increment_token_version($1)`, id).Scan(&rows); err != nil {
		return err
	}
	if rows == 0 {
		return fmt.Errorf("user not found %s", id)
	}
	return nil
}

func (r *AuthIdentityRepo) SetPropertyID(ctx context.Context, userID, propertyID uuid.UUID) error {
	_, err := r.scopedDB.Exec(ctx, `SELECT auth_set_user_property_id($1, $2)`, userID, propertyID)
	return err
}

func (r *AuthIdentityRepo) ListUserIdentities(ctx context.Context, userID uuid.UUID) ([]domain.UserIdentity, error) {
	return r.identRepo.ListUserIdentities(ctx, userID)
}

func (r *AuthIdentityRepo) LinkUserIdentityAtomic(
	ctx context.Context,
	userID uuid.UUID,
	projectID, firebaseUID, provider, linkMethod string,
	auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error),
) (func(), error) {
	return r.identRepo.LinkUserIdentityAtomic(ctx, userID, projectID, firebaseUID, provider, linkMethod, auditTxFn)
}

func (r *AuthIdentityRepo) MergeUserIdentityAtomic(
	ctx context.Context,
	targetUserID, sourceUserID uuid.UUID,
	projectID, firebaseUID, provider string,
	auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error),
) (func(), error) {
	return r.identRepo.MergeUserIdentityAtomic(ctx, targetUserID, sourceUserID, projectID, firebaseUID, provider, auditTxFn)
}

func (r *AuthIdentityRepo) IsFamilyActive(ctx context.Context, familyID uuid.UUID) (bool, error) {
	return r.identRepo.IsFamilyActive(ctx, familyID)
}

// IsFamilyMFAElevated satisfies auth.MFAElevationLookup on AuthIdentityRepo for
// authoritative middleware checks under pgapp_app FORCE RLS.
func (r *AuthIdentityRepo) IsFamilyMFAElevated(ctx context.Context, userID, familyID uuid.UUID) (bool, error) {
	if r == nil || r.scopedDB == nil {
		return false, fmt.Errorf("auth identity repo: nil scoped db")
	}
	scopedCtx := requestscope.WithUserID(ctx, userID)
	var elevated bool
	err := r.scopedDB.QueryRow(scopedCtx, `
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

// IsFamilyMFAElevatedWithin satisfies auth.MFAFreshElevationLookup on AuthIdentityRepo
// under pgapp_app FORCE RLS.
func (r *AuthIdentityRepo) IsFamilyMFAElevatedWithin(ctx context.Context, userID, familyID uuid.UUID, maxAge time.Duration) (bool, error) {
	if r == nil || r.scopedDB == nil {
		return false, fmt.Errorf("auth identity repo: nil scoped db")
	}
	scopedCtx := requestscope.WithUserID(ctx, userID)
	var elevated bool
	maxAgeSec := int64(maxAge.Seconds())
	err := r.scopedDB.QueryRow(scopedCtx, `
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
