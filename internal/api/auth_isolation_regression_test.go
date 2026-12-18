package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/search"
)

type searchCaptureRepo struct {
	calls []search.Params
}

func (r *searchCaptureRepo) SearchLexical(_ context.Context, p search.Params, _ []search.EntityType, _ int) ([]search.Result, bool, error) {
	r.calls = append(r.calls, p)
	var out []search.Result
	for _, t := range p.Types {
		out = append(out, search.Result{
			Type:  t,
			ID:    uuid.NewString(),
			Title: "Match " + string(t),
		})
	}
	return out, false, nil
}

type capStoreStub struct {
	grants map[string]bool
}

func (s *capStoreStub) HasActive(_ context.Context, propID, userID uuid.UUID, capName string) (bool, error) {
	return s.grants[propID.String()+"|"+userID.String()+"|"+capName], nil
}
func (s *capStoreStub) ListActive(context.Context, uuid.UUID, uuid.UUID) ([]string, error) {
	return nil, nil
}
func (s *capStoreStub) Grant(context.Context, uuid.UUID, uuid.UUID, string, uuid.UUID) error {
	return nil
}
func (s *capStoreStub) Revoke(context.Context, uuid.UUID, uuid.UUID, string) error {
	return nil
}
func (s *capStoreStub) RevokeAll(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}

type vacateUserRepoStub struct {
	usersByID     map[uuid.UUID]*domain.User
	usersByTenant map[uuid.UUID]*domain.User
	incremented   map[uuid.UUID]int
}

func (s *vacateUserRepoStub) GetByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	if u, ok := s.usersByID[id]; ok {
		return u, nil
	}
	return nil, pgx.ErrNoRows
}

func (s *vacateUserRepoStub) IncrementTokenVersion(_ context.Context, id uuid.UUID) error {
	if s.incremented == nil {
		s.incremented = map[uuid.UUID]int{}
	}
	s.incremented[id]++
	if u, ok := s.usersByID[id]; ok {
		u.TokenVersion++
	}
	return nil
}

func (s *vacateUserRepoStub) GetByTenantID(_ context.Context, tenantID uuid.UUID) (*domain.User, error) {
	if u, ok := s.usersByTenant[tenantID]; ok {
		return u, nil
	}
	return nil, pgx.ErrNoRows
}

type vacateAuthSvcStub struct {
	AuthService
	revokedUsers []uuid.UUID
}

func (s *vacateAuthSvcStub) RevokeUserSessions(_ context.Context, userID uuid.UUID) error {
	auth.InvalidateTokenVersionCache(userID)
	s.revokedUsers = append(s.revokedUsers, userID)
	return nil
}

type vacateTenantSvcStub struct {
	TenantService
	vacated []uuid.UUID
}

func (s *vacateTenantSvcStub) Vacate(_ context.Context, tenantID uuid.UUID) error {
	s.vacated = append(s.vacated, tenantID)
	return nil
}

func TestSearch_ManagerCapabilityEnforcement(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "search-cap-test-secret-32-bytes!!"
	propA := uuid.New()
	propB := uuid.New()
	mgrID := uuid.New()

	mgrToken, err := issueTestToken(jwtSecret, &domain.User{
		ID:           mgrID,
		Role:         domain.RoleManager,
		PropertyID:   &propA,
		TokenVersion: 1,
	})
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	// 1. Nil CapabilityStore fails closed with 503.
	t.Run("nil capability store fails closed", func(t *testing.T) {
		repo := &searchCaptureRepo{}
		h := &Handlers{Deps: Deps{
			JWTSecret: jwtSecret,
			SearchSvc: &search.Service{Repo: repo},
		}}
		r := gin.New()
		r.GET("/api/search", auth.RequireOwnerOrManagerOrTenant(jwtSecret, nil), h.Search)

		req := httptest.NewRequest(http.MethodGet, "/api/search?q=rahul", nil)
		req.Header.Set("Authorization", "Bearer "+mgrToken)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if len(repo.calls) != 0 {
			t.Fatalf("expected SearchSvc not to be called when CapabilityStore is nil")
		}
	})

	// 2. Manager with only kitchen.headcount (and tenants.view on propB only) gets empty results on propA.
	t.Run("cross-property and unrelated grant returns empty results", func(t *testing.T) {
		repo := &searchCaptureRepo{}
		caps := &capStoreStub{grants: map[string]bool{
			propA.String() + "|" + mgrID.String() + "|kitchen.headcount": true,
			propB.String() + "|" + mgrID.String() + "|tenants.view":      true,
		}}
		h := &Handlers{Deps: Deps{
			JWTSecret:       jwtSecret,
			CapabilityStore: caps,
			SearchSvc:       &search.Service{Repo: repo},
		}}
		r := gin.New()
		r.GET("/api/search", auth.RequireOwnerOrManagerOrTenant(jwtSecret, nil), h.Search)

		req := httptest.NewRequest(http.MethodGet, "/api/search?q=rahul", nil)
		req.Header.Set("Authorization", "Bearer "+mgrToken)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var body struct {
			Results []any `json:"results"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(body.Results) != 0 || len(repo.calls) != 0 {
			t.Fatalf("expected 0 results and 0 repo calls, got results=%d calls=%d", len(body.Results), len(repo.calls))
		}
	})

	// 3. Manager with tenants.view on propA only searches TypeTenant, never TypeInspection.
	t.Run("tenants.view narrows search to tenant type only", func(t *testing.T) {
		repo := &searchCaptureRepo{}
		caps := &capStoreStub{grants: map[string]bool{
			propA.String() + "|" + mgrID.String() + "|tenants.view": true,
		}}
		h := &Handlers{Deps: Deps{
			JWTSecret:       jwtSecret,
			CapabilityStore: caps,
			SearchSvc:       &search.Service{Repo: repo},
		}}
		r := gin.New()
		r.GET("/api/search", auth.RequireOwnerOrManagerOrTenant(jwtSecret, nil), h.Search)

		req := httptest.NewRequest(http.MethodGet, "/api/search?q=rahul", nil)
		req.Header.Set("Authorization", "Bearer "+mgrToken)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if len(repo.calls) != 1 || len(repo.calls[0].Types) != 1 || repo.calls[0].Types[0] != search.TypeTenant {
			t.Fatalf("expected only TypeTenant queried, got %+v", repo.calls)
		}

		reqDisallowed := httptest.NewRequest(http.MethodGet, "/api/search?q=rahul&types=inspection", nil)
		reqDisallowed.Header.Set("Authorization", "Bearer "+mgrToken)
		w2 := httptest.NewRecorder()
		r.ServeHTTP(w2, reqDisallowed)
		if w2.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w2.Code, w2.Body.String())
		}
		if len(repo.calls) != 1 {
			t.Fatalf("expected disallowed explicit type filter not to query repo")
		}
	})
}

func TestVacatedTenant_RevokesSessionsAndBlockedOnSharedRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	auth.ResetTokenVersionCache()
	auth.ResetTenantCache()
	t.Cleanup(func() {
		auth.ResetTokenVersionCache()
		auth.ResetTenantCache()
	})

	jwtSecret := "vacate-isolation-secret-32-bytes!"
	propID := uuid.New()
	ownerID := uuid.New()
	tenantID := uuid.New()
	tenantUserID := uuid.New()

	ownerUser := &domain.User{ID: ownerID, Role: domain.RoleOwner, PropertyID: &propID, TokenVersion: 1}
	tenantUser := &domain.User{ID: tenantUserID, Role: domain.RoleTenant, PropertyID: &propID, TenantID: &tenantID, TokenVersion: 1}

	userRepo := &vacateUserRepoStub{
		usersByID:     map[uuid.UUID]*domain.User{ownerID: ownerUser, tenantUserID: tenantUser},
		usersByTenant: map[uuid.UUID]*domain.User{tenantID: tenantUser},
	}
	tenantRepo := &isolationTenantRepo{
		tenants: map[uuid.UUID]*domain.Tenant{
			tenantID: {ID: tenantID, PropertyID: propID, Name: "Tenant A", Status: domain.TenantStatusActive},
		},
	}
	authSvc := &vacateAuthSvcStub{}
	tenantSvc := &vacateTenantSvcStub{}

	h := &Handlers{Deps: Deps{
		JWTSecret: jwtSecret,
		Auth:      authSvc,
		Tenants:   tenantSvc,
		PropertyStore: &scopeTestPropertyStore{
			props:  map[uuid.UUID]*domain.Property{propID: {ID: propID}},
			owners: map[uuid.UUID]map[uuid.UUID]bool{propID: {ownerID: true}},
		},
		TenantStore:    tenantRepo,
		AuthUserRepo:   userRepo,
		AuthTenantRepo: tenantRepo,
		SearchSvc:      &search.Service{Repo: &searchCaptureRepo{}},
	}}

	r := gin.New()
	r.POST("/api/owner/tenants/:id/vacate", auth.RequireOwner(jwtSecret, userRepo), h.ResolveOwnerPropertyScope(), h.TenantVacate)
	r.GET("/api/search", auth.RequireOwnerOrManagerOrTenant(jwtSecret, userRepo), auth.RequireActiveTenantIfTenant(tenantRepo), h.Search)
	r.GET("/api/notifications", auth.RequireOwnerOrManagerOrTenant(jwtSecret, userRepo), auth.RequireActiveTenantIfTenant(tenantRepo), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	r.GET("/api/me/preferences", auth.RequireOwnerOrManagerOrTenant(jwtSecret, userRepo), auth.RequireActiveTenantIfTenant(tenantRepo), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	ownerToken, err := issueTestToken(jwtSecret, ownerUser)
	if err != nil {
		t.Fatalf("issue owner token: %v", err)
	}
	tenantToken, err := issueTestToken(jwtSecret, tenantUser)
	if err != nil {
		t.Fatalf("issue tenant token: %v", err)
	}

	// Before vacate: tenant can access shared route.
	reqBefore := httptest.NewRequest(http.MethodGet, "/api/notifications", nil)
	reqBefore.Header.Set("Authorization", "Bearer "+tenantToken)
	wBefore := httptest.NewRecorder()
	r.ServeHTTP(wBefore, reqBefore)
	if wBefore.Code != http.StatusOK {
		t.Fatalf("expected 200 before vacate, got %d (%s)", wBefore.Code, wBefore.Body.String())
	}

	// Owner vacates tenant.
	tenantRepo.tenants[tenantID].Status = domain.TenantStatusVacated
	reqVac := httptest.NewRequest(http.MethodPost, "/api/owner/tenants/"+tenantID.String()+"/vacate", nil)
	reqVac.Header.Set("Authorization", "Bearer "+ownerToken)
	wVac := httptest.NewRecorder()
	r.ServeHTTP(wVac, reqVac)
	if wVac.Code != http.StatusOK {
		t.Fatalf("vacate status=%d body=%s", wVac.Code, wVac.Body.String())
	}

	if userRepo.incremented[tenantUserID] != 1 {
		t.Fatalf("expected IncrementTokenVersion called once for vacated tenant user, got %d", userRepo.incremented[tenantUserID])
	}
	if len(authSvc.revokedUsers) != 1 || authSvc.revokedUsers[0] != tenantUserID {
		t.Fatalf("expected RevokeUserSessions called for %s, got %+v", tenantUserID, authSvc.revokedUsers)
	}

	// After vacate: old access token is rejected with 403 on all shared routes.
	for _, path := range []string{"/api/search?q=rent", "/api/notifications", "/api/me/preferences"} {
		reqAfter := httptest.NewRequest(http.MethodGet, path, nil)
		reqAfter.Header.Set("Authorization", "Bearer "+tenantToken)
		wAfter := httptest.NewRecorder()
		r.ServeHTTP(wAfter, reqAfter)
		if wAfter.Code != http.StatusForbidden {
			t.Fatalf("path %s: expected 403 after vacate, got %d (%s)", path, wAfter.Code, wAfter.Body.String())
		}
	}

	// Owner is unaffected on shared routes.
	reqOwner := httptest.NewRequest(http.MethodGet, "/api/notifications", nil)
	reqOwner.Header.Set("Authorization", "Bearer "+ownerToken)
	wOwner := httptest.NewRecorder()
	r.ServeHTTP(wOwner, reqOwner)
	if wOwner.Code != http.StatusOK {
		t.Fatalf("expected owner 200 on shared route, got %d", wOwner.Code)
	}
}
