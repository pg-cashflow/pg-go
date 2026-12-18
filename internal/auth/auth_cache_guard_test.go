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
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type cacheGuardUserLookup struct {
	user  *domain.User
	err   error
	calls int
}

func (l *cacheGuardUserLookup) GetByID(_ context.Context, _ uuid.UUID) (*domain.User, error) {
	l.calls++
	if l.err != nil {
		return nil, l.err
	}
	return l.user, nil
}

func (l *cacheGuardUserLookup) IsFamilyActive(_ context.Context, _ uuid.UUID) (bool, error) {
	return true, nil
}

func (l *cacheGuardUserLookup) IsFamilyMFAElevated(_ context.Context, _, _ uuid.UUID) (bool, error) {
	return true, nil
}

type cacheGuardTenantRepo struct {
	tenant *domain.Tenant
	err    error
	calls  int
}

func (r *cacheGuardTenantRepo) GetByID(_ context.Context, _ uuid.UUID) (*domain.Tenant, error) {
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	return r.tenant, nil
}

func (r *cacheGuardTenantRepo) GetByPhone(_ context.Context, _ string) (*domain.Tenant, error) {
	return nil, nil
}

type cacheGuardCapChecker struct {
	ok    bool
	err   error
	calls int
}

func (c *cacheGuardCapChecker) HasActive(_ context.Context, _, _ uuid.UUID, _ string) (bool, error) {
	c.calls++
	if c.err != nil {
		return false, c.err
	}
	return c.ok, nil
}

func TestPositiveAuthCachesDisabled_BypassesAllPositiveCaches(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ResetTokenVersionCache()
	ResetTenantCache()
	SetPositiveAuthCachesDisabled(true)
	defer func() {
		SetPositiveAuthCachesDisabled(false)
		ResetTokenVersionCache()
		ResetTenantCache()
	}()

	userID := uuid.New()
	propID := uuid.New()
	tenantID := uuid.New()
	familyID := uuid.New()
	secret := "test-jwt-secret-at-least-32-chars-long"

	users := &cacheGuardUserLookup{
		user: &domain.User{ID: userID, Role: domain.RoleTenant, PropertyID: &propID, TenantID: &tenantID, TokenVersion: 1},
	}
	tenants := &cacheGuardTenantRepo{
		tenant: &domain.Tenant{ID: tenantID, PropertyID: propID, Status: domain.TenantStatusActive},
	}
	caps := &cacheGuardCapChecker{ok: true}

	// 1. Token version & active family cache bypass: revoking user token version takes effect immediately.
	tenantUser := &domain.User{ID: userID, Role: domain.RoleTenant, PropertyID: &propID, TenantID: &tenantID, TokenVersion: 1}
	tok, err := IssueAccessTokenWithFamily(secret, tenantUser, &familyID)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	r := gin.New()
	r.GET("/tenant", RequireTenant(secret, tenants, users), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	r.GET("/mgr", RequireManagerOrOwner(secret, users), RequireAnyCapability(caps, "tenants.read"), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req1 := httptest.NewRequest(http.MethodGet, "/tenant", nil)
	req1.Header.Set("Authorization", "Bearer "+tok)
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w1.Code)
	}

	// Bump token version in authoritative store; must reject immediately without 30s cache lag.
	users.user.TokenVersion = 2
	req2 := httptest.NewRequest(http.MethodGet, "/tenant", nil)
	req2.Header.Set("Authorization", "Bearer "+tok)
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusForbidden {
		t.Fatalf("expected 403 after token version bump, got %d", w2.Code)
	}
	if users.calls != 2 {
		t.Fatalf("expected 2 authoritative user lookups, got %d", users.calls)
	}

	// 2. Tenant status cache bypass: vacating tenant rejects immediately.
	users.user.TokenVersion = 1
	tenants.tenant.Status = domain.TenantStatusVacated
	req3 := httptest.NewRequest(http.MethodGet, "/tenant", nil)
	req3.Header.Set("Authorization", "Bearer "+tok)
	w3 := httptest.NewRecorder()
	r.ServeHTTP(w3, req3)
	if w3.Code != http.StatusForbidden {
		t.Fatalf("expected 403 after tenant vacated, got %d", w3.Code)
	}
	if tenants.calls != 2 {
		t.Fatalf("expected 2 authoritative tenant lookups, got %d", tenants.calls)
	}

	// 3. Manager capability cache bypass + DB error fail-closed.
	mgrUser := &domain.User{ID: userID, Role: domain.RoleManager, PropertyID: &propID, TokenVersion: 1}
	users.user = mgrUser
	mgrTok, err := IssuePrivilegedAccessToken(secret, mgrUser, &familyID)
	if err != nil {
		t.Fatalf("sign mgr token: %v", err)
	}
	req4 := httptest.NewRequest(http.MethodGet, "/mgr", nil)
	req4.Header.Set("Authorization", "Bearer "+mgrTok)
	w4 := httptest.NewRecorder()
	r.ServeHTTP(w4, req4)
	if w4.Code != http.StatusOK {
		t.Fatalf("expected 200 for active manager grant, got %d", w4.Code)
	}

	caps.ok = false
	req5 := httptest.NewRequest(http.MethodGet, "/mgr", nil)
	req5.Header.Set("Authorization", "Bearer "+mgrTok)
	w5 := httptest.NewRecorder()
	r.ServeHTTP(w5, req5)
	if w5.Code != http.StatusForbidden {
		t.Fatalf("expected 403 after manager grant revoked, got %d", w5.Code)
	}

	caps.err = errors.New("db down")
	req6 := httptest.NewRequest(http.MethodGet, "/mgr", nil)
	req6.Header.Set("Authorization", "Bearer "+mgrTok)
	w6 := httptest.NewRecorder()
	r.ServeHTTP(w6, req6)
	if w6.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on capability DB error, got %d", w6.Code)
	}

	// 4. Positive active family cache helper is a no-op when disabled.
	SetFamilyCachedActive(familyID)
	if IsFamilyCachedActive(familyID) {
		t.Fatalf("expected IsFamilyCachedActive to be false when positive caches are disabled")
	}
	_ = time.Second
}
