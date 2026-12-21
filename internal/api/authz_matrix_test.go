package api

// AUTH-01 supplementary cross-property / cross-boundary tests & A2-02 rate-limit isolation.
//
// Complements:
//   - internal/api/route_role_matrix_test.go (all registered routes × 6 caller classes)
//   - internal/api/idor_matrix_test.go (seeded cross-property & cross-tenant object IDOR)
//
// Specifically tests:
//   - Owner of propA sending X-Property-ID: propB on /api/owner/* and /api/manager/* -> 403 auth.forbidden
//   - Tenant of propA sending X-Property-ID: propB on /api/owner/* and /api/manager/* -> 403 auth.*
//   - Tenant of propB sending X-Property-ID: propA on non-tenant-allowed routes -> 403
//   - platform_ops token on /api/owner/*, /api/manager/*, and /api/tenant/* -> 403 auth.*
//   - A2-02: two tenants sharing one IP receive independent rate-limit buckets on
//     /api/tenant/kyc/aadhaar/otp/request and /api/tenant/kyc/aadhaar/otp/verify.

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type twoTenantMatrixRepo struct {
	tenants map[uuid.UUID]*domain.Tenant
}

func (r twoTenantMatrixRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.Tenant, error) {
	t, ok := r.tenants[id]
	if !ok {
		return nil, errors.New("tenant not found")
	}
	cp := *t
	return &cp, nil
}

func (r twoTenantMatrixRepo) GetByPhone(_ context.Context, _ string) (*domain.Tenant, error) {
	return nil, errors.New("tenant not found")
}

func TestAuthzMatrix_TwoPropertyCrossTenantNegative(t *testing.T) {
	gin.SetMode(gin.TestMode)

	f := newMatrixFixture(t)
	tenantBID := uuid.New()
	tenantBUser := &domain.User{
		ID:         uuid.New(),
		Role:       domain.RoleTenant,
		Phone:      "+919000000203",
		PropertyID: &f.propB,
		TenantID:   &tenantBID,
	}
	tenantBTok, err := auth.IssueToken(f.secret, tenantBUser)
	if err != nil {
		t.Fatalf("issue tenant B token: %v", err)
	}

	routes := f.newRouter().Routes()
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Path != routes[j].Path {
			return routes[i].Path < routes[j].Path
		}
		return routes[i].Method < routes[j].Method
	})

	var unclassified []string
	checks := 0
	for _, rt := range routes {
		class, ok := classifyRoute(rt.Path)
		if !ok {
			unclassified = append(unclassified, rt.Method+" "+rt.Path)
			continue
		}
		if class.anonOK || class.secretGated {
			continue
		}
		path := fillPath(rt.Path, f.propA)
		name := rt.Method + " " + rt.Path

		// Owner of propA attempting propB via X-Property-ID on owner/manager routes.
		if strings.HasPrefix(rt.Path, "/api/owner/") || strings.HasPrefix(rt.Path, "/api/manager/") {
			res := f.do(t, f.newRouter(), rt.Method, path, callerOwner, map[string]string{
				"X-Property-ID": f.propB.String(),
			})
			checks++
			if res.status != http.StatusForbidden || res.errCode != "auth.forbidden" {
				t.Errorf("%s ownerA->propB: got %d/%q, want 403 auth.forbidden", name, res.status, res.errCode)
			}

			// Tenant of propA attempting owner/manager routes with propB header.
			resT := f.do(t, f.newRouter(), rt.Method, path, callerTenant, map[string]string{
				"X-Property-ID": f.propB.String(),
			})
			checks++
			if resT.status != http.StatusForbidden || !strings.HasPrefix(resT.errCode, "auth.") {
				t.Errorf("%s tenantA->propB: got %d/%q, want 403 auth.*", name, resT.status, resT.errCode)
			}
		}

		// platform_ops must not cross into /api/owner/*, /api/manager/*, or /api/tenant/*.
		if strings.HasPrefix(rt.Path, "/api/owner/") || strings.HasPrefix(rt.Path, "/api/manager/") || strings.HasPrefix(rt.Path, "/api/tenant/") {
			resPO := f.do(t, f.newRouter(), rt.Method, path, callerPlatformOps, nil)
			checks++
			if resPO.status != http.StatusForbidden || !strings.HasPrefix(resPO.errCode, "auth.") {
				t.Errorf("%s platform_ops cross-boundary: got %d/%q, want 403 auth.*", name, resPO.status, resPO.errCode)
			}
		}

		// Tenant B on propB must not reach tenant-disallowed routes or owner/manager/platform routes.
		if !class.allowed[callerTenant] {
			req := httptest.NewRequest(rt.Method, path, bytes.NewBufferString("{}"))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+tenantBTok)
			req.Header.Set("X-Property-ID", f.propA.String())
			w := httptest.NewRecorder()
			r := NewRouter(Deps{
				JWTSecret:     f.secret,
				MetricsSecret: "matrix-metrics-secret",
				MagicLink:     &stubRouterMagicLink{},
				PropertyStore: &scopeTestPropertyStore{
					props: map[uuid.UUID]*domain.Property{
						f.propA: {ID: f.propA, OwnerPhone: f.ownerUser.Phone},
						f.propB: {ID: f.propB, OwnerPhone: "+919000000199"},
					},
					owners: map[uuid.UUID]map[uuid.UUID]bool{
						f.propA: {f.ownerUser.ID: true},
					},
				},
				UserStore: &scopeTestUserStore{users: map[uuid.UUID]*domain.User{
					f.ownerUser.ID: f.ownerUser,
					tenantBUser.ID: tenantBUser,
				}},
				AuthTenantRepo: twoTenantMatrixRepo{tenants: map[uuid.UUID]*domain.Tenant{
					f.tenantID: {ID: f.tenantID, PropertyID: f.propA, Status: domain.TenantStatusActive},
					tenantBID:  {ID: tenantBID, PropertyID: f.propB, Status: domain.TenantStatusActive},
				}},
				AuthUserRepo: &elevatedManagerSessionStore{
					SessionStore: &scopeTestUserStore{users: map[uuid.UUID]*domain.User{
						f.ownerUser.ID: f.ownerUser,
						tenantBUser.ID: tenantBUser,
					}},
					elevated: map[uuid.UUID]bool{},
				},
				KYCSvc:          verifiedKYCSvc(),
				CapabilityStore: &stubCapabilityStore{allActive: true},
			})
			r.ServeHTTP(w, req)
			checks++
			if w.Code != http.StatusForbidden {
				t.Errorf("%s tenantB->propA: got %d, want 403 (body=%s)", name, w.Code, w.Body.String())
			}
		}
	}
	if len(unclassified) > 0 {
		t.Fatalf("%d unclassified route(s): %s", len(unclassified), strings.Join(unclassified, ", "))
	}
	t.Logf("authz matrix two-property negative suite: %d checks passed", checks)
}

func TestTenantAadhaarOTPRoutes_RateLimitedPerTenantNotSharedIP(t *testing.T) {
	gin.SetMode(gin.TestMode)

	secret := "test-secret-key-with-sufficient-length-32"
	propID := uuid.New()
	tenantAID := uuid.New()
	tenantBID := uuid.New()
	userA := &domain.User{ID: uuid.New(), Role: domain.RoleTenant, Phone: "+919000001001", PropertyID: &propID, TenantID: &tenantAID}
	userB := &domain.User{ID: uuid.New(), Role: domain.RoleTenant, Phone: "+919000001002", PropertyID: &propID, TenantID: &tenantBID}

	tokA, err := auth.IssueToken(secret, userA)
	if err != nil {
		t.Fatalf("issue token A: %v", err)
	}
	tokB, err := auth.IssueToken(secret, userB)
	if err != nil {
		t.Fatalf("issue token B: %v", err)
	}

	userStore := &scopeTestUserStore{users: map[uuid.UUID]*domain.User{
		userA.ID: userA,
		userB.ID: userB,
	}}
	tenantRepo := twoTenantMatrixRepo{tenants: map[uuid.UUID]*domain.Tenant{
		tenantAID: {ID: tenantAID, PropertyID: propID, Status: domain.TenantStatusActive},
		tenantBID: {ID: tenantBID, PropertyID: propID, Status: domain.TenantStatusActive},
	}}
	r := NewRouter(Deps{
		JWTSecret:       secret,
		MetricsSecret:   "matrix-metrics-secret",
		MagicLink:       &stubRouterMagicLink{},
		UserStore:       userStore,
		AuthUserRepo:    &elevatedManagerSessionStore{SessionStore: userStore, elevated: map[uuid.UUID]bool{}},
		AuthTenantRepo:  tenantRepo,
		KYCSvc:          verifiedKYCSvc(),
		CapabilityStore: &stubCapabilityStore{allActive: true},
	})

	doReq := func(path, tok string) int {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString("{}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		req.RemoteAddr = "203.0.113.10:54321" // shared hostel Wi-Fi IP
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}

	// Exhaust tenant A's burst (2) on /request; 3rd call must return 429.
	for i := 0; i < 2; i++ {
		if code := doReq("/api/tenant/kyc/aadhaar/otp/request", tokA); code != http.StatusGone {
			t.Fatalf("tenantA request #%d: got %d, want 410", i+1, code)
		}
	}
	if code := doReq("/api/tenant/kyc/aadhaar/otp/request", tokA); code != http.StatusTooManyRequests {
		t.Fatalf("tenantA request #3: got %d, want 429", code)
	}

	// Tenant B on the SAME IP must still have its own bucket and receive 410, not 429.
	if code := doReq("/api/tenant/kyc/aadhaar/otp/request", tokB); code != http.StatusGone {
		t.Fatalf("tenantB request #1 on shared IP: got %d, want 410 (not throttled by tenantA)", code)
	}

	// Verify route also uses per-tenant bucket.
	for i := 0; i < domain.AadhaarOTPMaxAttempts; i++ {
		if code := doReq("/api/tenant/kyc/aadhaar/otp/verify", tokA); code != http.StatusGone {
			t.Fatalf("tenantA verify #%d: got %d, want 410", i+1, code)
		}
	}
	if code := doReq("/api/tenant/kyc/aadhaar/otp/verify", tokA); code != http.StatusTooManyRequests {
		t.Fatalf("tenantA verify after burst: got %d, want 429", code)
	}
	if code := doReq("/api/tenant/kyc/aadhaar/otp/verify", tokB); code != http.StatusGone {
		t.Fatalf("tenantB verify #1 on shared IP: got %d, want 410 (not throttled by tenantA)", code)
	}
}
