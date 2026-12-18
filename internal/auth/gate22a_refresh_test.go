package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type preflightSpyRefreshRepo struct {
	RefreshTokenRepository
	getErr          error
	token           *domain.RefreshToken
	rotateCalled    bool
	revokeFamilyErr error
}

func (r *preflightSpyRefreshRepo) CreateRefreshToken(_ context.Context, _ *domain.RefreshToken) error {
	return nil
}
func (r *preflightSpyRefreshRepo) GetRefreshTokenByHash(_ context.Context, _ string) (*domain.RefreshToken, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	return r.token, nil
}
func (r *preflightSpyRefreshRepo) RotateTokenTx(_ context.Context, _ string, _ *domain.RefreshToken) (*domain.RefreshToken, error) {
	r.rotateCalled = true
	return nil, errors.New("RotateTokenTx should not have been called")
}
func (r *preflightSpyRefreshRepo) StoreRefreshTokenWithAuditHook(_ context.Context, _ *domain.RefreshToken, _ postgres.AuthAuditEvent, _ func(context.Context, pgx.Tx, postgres.AuthAuditEvent) (func(), error)) (func(), error) {
	return nil, nil
}
func (r *preflightSpyRefreshRepo) RotateTokenWithAuditHookTx(_ context.Context, _ string, _ *domain.RefreshToken, _, _ *postgres.AuthAuditEvent, _ func(context.Context, pgx.Tx, postgres.AuthAuditEvent) (func(), error)) (*domain.RefreshToken, func(), error) {
	r.rotateCalled = true
	return nil, nil, errors.New("RotateTokenWithAuditHookTx should not have been called")
}
func (r *preflightSpyRefreshRepo) RevokeFamily(_ context.Context, _ uuid.UUID) error {
	return r.revokeFamilyErr
}
func (r *preflightSpyRefreshRepo) RevokeFamilyByUser(_ context.Context, _, _ uuid.UUID) error {
	return r.revokeFamilyErr
}
func (r *preflightSpyRefreshRepo) ListActiveSessionsByUser(_ context.Context, _ uuid.UUID) ([]domain.ActiveSession, error) {
	return nil, nil
}
func (r *preflightSpyRefreshRepo) ListActiveSessions(_ context.Context, _ uuid.UUID) ([]domain.ActiveSession, error) {
	return nil, nil
}

type stubErrUserRepo struct {
	UserRepository
	user *domain.User
	err  error
}

func (u *stubErrUserRepo) GetByID(_ context.Context, _ uuid.UUID) (*domain.User, error) {
	if u.err != nil {
		return nil, u.err
	}
	return u.user, nil
}
func (u *stubErrUserRepo) GetByPhone(_ context.Context, _ string) (*domain.User, error) {
	return nil, domain.ErrNotFound
}
func (u *stubErrUserRepo) GetByEmail(_ context.Context, _ string) (*domain.User, error) {
	return nil, domain.ErrNotFound
}
func (u *stubErrUserRepo) GetByFirebaseUID(_ context.Context, _ string) (*domain.User, error) {
	return nil, domain.ErrNotFound
}
func (u *stubErrUserRepo) Create(_ context.Context, _ *domain.User) error { return nil }
func (u *stubErrUserRepo) UpdateFirebaseIdentity(_ context.Context, _ uuid.UUID, _ string, _ *string) error {
	return nil
}
func (u *stubErrUserRepo) IncrementTokenVersion(_ context.Context, _ uuid.UUID) error {
	return nil
}

type stubErrTenantRepo struct {
	TenantRepository
	tenant *domain.Tenant
	err    error
}

func (t *stubErrTenantRepo) GetByID(_ context.Context, _ uuid.UUID) (*domain.Tenant, error) {
	if t.err != nil {
		return nil, t.err
	}
	return t.tenant, nil
}
func (t *stubErrTenantRepo) GetByPhoneAndProperty(_ context.Context, _ string, _ uuid.UUID) (*domain.Tenant, error) {
	return nil, domain.ErrNotFound
}
func (t *stubErrTenantRepo) GetByPhone(_ context.Context, _ string) (*domain.Tenant, error) {
	return nil, domain.ErrNotFound
}

func TestRotateRefreshToken_PreflightTransientErrorsDoNotConsumeToken(t *testing.T) {
	ctx := context.Background()
	uid := uuid.New()
	tid := uuid.New()
	fid := uuid.New()
	transient := errors.New("db connection reset")

	t.Run("GetRefreshTokenByHash_transient_error", func(t *testing.T) {
		repo := &preflightSpyRefreshRepo{getErr: transient}
		svc := NewService(nil, &stubErrUserRepo{}, nil, nil, nil, "test-otp-hmac-secret-32-chars!!", "test-jwt-secret-at-least-32-chars!!")
		svc.SetRefreshTokenRepo(repo)
		svc.SetAtomicAudit(&stubAtomicAudit{})

		_, _, _, err := svc.RotateRefreshTokenWithClient(ctx, "raw-token-123", "ua", "127.0.0.1")
		if !errors.Is(err, transient) {
			t.Fatalf("expected transient error, got %v", err)
		}
		if repo.rotateCalled {
			t.Fatal("RotateTokenTx must NOT be called when GetRefreshTokenByHash fails transiently")
		}
	})

	t.Run("UsersGetByID_transient_error", func(t *testing.T) {
		repo := &preflightSpyRefreshRepo{
			token: &domain.RefreshToken{ID: uuid.New(), UserID: uid, FamilyID: fid, ExpiresAt: time.Now().Add(time.Hour)},
		}
		svc := NewService(nil, &stubErrUserRepo{err: transient}, nil, nil, nil, "test-otp-hmac-secret-32-chars!!", "test-jwt-secret-at-least-32-chars!!")
		svc.SetRefreshTokenRepo(repo)
		svc.SetAtomicAudit(&stubAtomicAudit{})

		_, _, _, err := svc.RotateRefreshTokenWithClient(ctx, "raw-token-123", "ua", "127.0.0.1")
		if !errors.Is(err, transient) {
			t.Fatalf("expected transient error, got %v", err)
		}
		if repo.rotateCalled {
			t.Fatal("RotateTokenTx must NOT be called when user preflight lookup fails transiently")
		}
	})

	t.Run("TenantsGetByID_transient_error", func(t *testing.T) {
		repo := &preflightSpyRefreshRepo{
			token: &domain.RefreshToken{ID: uuid.New(), UserID: uid, FamilyID: fid, ExpiresAt: time.Now().Add(time.Hour)},
		}
		u := &domain.User{ID: uid, Role: domain.RoleTenant, TenantID: &tid}
		svc := NewService(nil, &stubErrUserRepo{user: u}, &stubErrTenantRepo{err: transient}, nil, nil, "test-otp-hmac-secret-32-chars!!", "test-jwt-secret-at-least-32-chars!!")
		svc.SetRefreshTokenRepo(repo)
		svc.SetAtomicAudit(&stubAtomicAudit{})

		_, _, _, err := svc.RotateRefreshTokenWithClient(ctx, "raw-token-123", "ua", "127.0.0.1")
		if !errors.Is(err, transient) {
			t.Fatalf("expected transient error, got %v", err)
		}
		if repo.rotateCalled {
			t.Fatal("RotateTokenTx must NOT be called when tenant preflight lookup fails transiently")
		}
	})
}

func TestRotateRefreshToken_RevokeFamilyErrorPropagated(t *testing.T) {
	ctx := context.Background()
	uid := uuid.New()
	fid := uuid.New()
	now := time.Now().UTC()
	revokeErr := errors.New("revoke family db write failed")

	repo := &preflightSpyRefreshRepo{
		token:           &domain.RefreshToken{ID: uuid.New(), UserID: uid, FamilyID: fid, ExpiresAt: now.Add(time.Hour)},
		revokeFamilyErr: revokeErr,
	}
	u := &domain.User{ID: uid, Role: domain.RoleOwner, DisabledAt: &now}
	svc := NewService(nil, &stubErrUserRepo{user: u}, nil, nil, nil, "test-otp-hmac-secret-32-chars!!", "test-jwt-secret-at-least-32-chars!!")
	svc.SetRefreshTokenRepo(repo)
	svc.SetAtomicAudit(&stubAtomicAudit{})

	_, _, _, err := svc.RotateRefreshTokenWithClient(ctx, "raw-token-123", "ua", "127.0.0.1")
	if !errors.Is(err, revokeErr) {
		t.Fatalf("expected RevokeFamily error to be propagated, got %v", err)
	}
}

func TestMiddleware_SensitiveReadsBypassTokenVersionCache(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "test-jwt-secret-must-be-at-least-32-bytes"
	uid := uuid.New()
	user := &domain.User{ID: uid, Role: domain.RoleOwner, TokenVersion: 1}
	tok, err := IssueAccessToken(secret, user)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	// Simulate stale cache saying token_version=1 while DB has bumped to 2.
	dbUser := &domain.User{ID: uid, Role: domain.RoleOwner, TokenVersion: 2}
	lookup := &stubErrUserRepo{user: dbUser}

	sensitivePaths := []string{
		"/api/owner/kyc/status",
		"/api/platform/payouts/exceptions",
		"/api/auth/sessions",
		"/api/owner/payouts",
		"/api/owner/bank-accounts",
	}

	for _, p := range sensitivePaths {
		setCachedTokenVersion(uid, 1)
		r := gin.New()
		r.Use(RequireOwner(secret, lookup))
		r.GET(p, func(c *gin.Context) { c.Status(http.StatusOK) })

		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusForbidden {
			t.Fatalf("GET %s: expected 403 when DB token_version bumped (bypassing stale cache), got %d", p, w.Code)
		}
	}
}
