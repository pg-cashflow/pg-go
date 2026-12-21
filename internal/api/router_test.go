package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/magiclink"
)

type stubRouterMagicLink struct{}

func (s *stubRouterMagicLink) CreatePaymentToken(_ context.Context, _ uuid.UUID) (string, error) {
	return "", nil
}

func (s *stubRouterMagicLink) ResolveToken(_ context.Context, raw string) (*magiclink.DueView, error) {
	if raw == "expired-token" {
		return nil, magiclink.ErrTokenExpired
	}
	room := "101"
	return &magiclink.DueView{
		PropertyName: "Green PG",
		OwnerName:    "Ramesh",
		RoomNumber:   &room,
		AmountPaise:  1500000,
		Due:          domain.Due{DueCode: "0402", Status: domain.DueStatusPending},
		ExpiresAt:    time.Now().Add(24 * time.Hour),
	}, nil
}

func TestRedactingLogFormatter(t *testing.T) {
	buf := new(bytes.Buffer)
	r := gin.New()
	r.Use(gin.LoggerWithConfig(gin.LoggerConfig{
		Output:    buf,
		Formatter: redactingLogFormatter,
	}))

	r.GET("/p/:token", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	secretToken := "secret-magic-token-xyz-12345"
	req := httptest.NewRequest(http.MethodGet, "/p/"+secretToken, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	logOutput := buf.String()
	if strings.Contains(logOutput, secretToken) {
		t.Fatalf("security violation: log output leaked magic link token %q: %s", secretToken, logOutput)
	}

	if !strings.Contains(logOutput, "/p/[REDACTED]") {
		t.Fatalf("expected log output to contain /p/[REDACTED], got: %s", logOutput)
	}

	buf.Reset()
	r.GET("/api/owner/calendar.ics", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	calSecret := "calendar-feed-secret-token-98765"
	reqCal := httptest.NewRequest(http.MethodGet, "/api/owner/calendar.ics?token="+calSecret+"&view=full", nil)
	wCal := httptest.NewRecorder()
	r.ServeHTTP(wCal, reqCal)

	calLog := buf.String()
	if strings.Contains(calLog, calSecret) {
		t.Fatalf("security violation: log output leaked calendar query token %q: %s", calSecret, calLog)
	}
	if !strings.Contains(calLog, "/api/owner/calendar.ics?") || !strings.Contains(calLog, "view=full") {
		t.Fatalf("expected non-sensitive query params to remain intact, got: %s", calLog)
	}
}

func TestCalendarICSRoutesBeforeAppCheck(t *testing.T) {
	gin.SetMode(gin.TestMode)
	deps := Deps{
		JWTSecret:        "test-secret-key-with-sufficient-length-32",
		AppCheckRequired: true,
		AppCheckVerifier: &stubAppCheckVerifier{},
	}
	r := NewRouter(deps)

	// External calendar readers send no X-Firebase-AppCheck header.
	// The request must reach OwnerCalendarICS (401 "missing token"), NOT RequireAppCheck (401 "app check token required").
	reqICS := httptest.NewRequest(http.MethodGet, "/api/owner/calendar.ics", nil)
	wICS := httptest.NewRecorder()
	r.ServeHTTP(wICS, reqICS)
	if wICS.Code != http.StatusUnauthorized || !strings.Contains(wICS.Body.String(), "missing token") {
		t.Fatalf("expected /api/owner/calendar.ics to bypass App Check and reach handler (missing token), got %d: %s", wICS.Code, wICS.Body.String())
	}

	// Other API routes must still enforce App Check.
	reqProtected := httptest.NewRequest(http.MethodGet, "/api/push/vapid-public-key", nil)
	wProtected := httptest.NewRecorder()
	r.ServeHTTP(wProtected, reqProtected)
	if wProtected.Code != http.StatusUnauthorized || !strings.Contains(wProtected.Body.String(), "app check token required") {
		t.Fatalf("expected protected route to require App Check, got %d: %s", wProtected.Code, wProtected.Body.String())
	}
}

func TestRouterVerificationSuite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	deps := Deps{
		JWTSecret: "test-secret-key-with-sufficient-length-32",
		MagicLink: &stubRouterMagicLink{},
	}
	r := NewRouter(deps)

	tests := []struct {
		name         string
		method       string
		path         string
		expectedCode int
		expectedType string
		bodyContains string
	}{
		{
			name:         "Root healthz",
			method:       "GET",
			path:         "/healthz",
			expectedCode: http.StatusOK,
			expectedType: "application/json",
			bodyContains: `{"status":"ok"}`,
		},
		{
			name:         "API healthz",
			method:       "GET",
			path:         "/api/healthz",
			expectedCode: http.StatusOK,
			expectedType: "application/json",
			bodyContains: `{"status":"ok"}`,
		},
		{
			name:         "Root SPA index",
			method:       "GET",
			path:         "/",
			expectedCode: http.StatusOK,
			expectedType: "text/html",
			bodyContains: "id=\"root\"",
		},
		{
			name:         "SPA Client Route Fallback",
			method:       "GET",
			path:         "/tenant/dashboard",
			expectedCode: http.StatusOK,
			expectedType: "text/html",
			bodyContains: "id=\"root\"",
		},
		{
			name:         "API Route Gated by Auth (Returns 401 JSON, NOT HTML)",
			method:       "GET",
			path:         "/api/owner/properties",
			expectedCode: http.StatusUnauthorized,
			expectedType: "application/json",
			bodyContains: "missing bearer token",
		},
		{
			name:         "Standalone HTML Payment Page (Not SPA, Not JSON)",
			method:       "GET",
			path:         "/p/valid-token",
			expectedCode: http.StatusOK,
			expectedType: "text/html",
			bodyContains: "Green PG",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, nil)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != tt.expectedCode {
				t.Fatalf("expected status %d, got %d (body: %s)", tt.expectedCode, w.Code, w.Body.String())
			}
			ct := w.Header().Get("Content-Type")
			if !strings.Contains(ct, tt.expectedType) {
				t.Fatalf("expected Content-Type containing %q, got %q", tt.expectedType, ct)
			}
			if !strings.Contains(w.Body.String(), tt.bodyContains) {
				t.Fatalf("expected body to contain %q, got %q", tt.bodyContains, w.Body.String())
			}
		})
	}
}

func TestLegacyAppShellEnabled(t *testing.T) {
	if legacyAppShellEnabled(Deps{AppEnv: "production"}) {
		t.Fatal("expected legacyAppShellEnabled to be false in production")
	}
	if legacyAppShellEnabled(Deps{AppEnv: "Production"}) {
		t.Fatal("expected legacyAppShellEnabled to be false in Production (case insensitive)")
	}
	if !legacyAppShellEnabled(Deps{AppEnv: "development"}) {
		t.Fatal("expected legacyAppShellEnabled to be true in development")
	}
	if !legacyAppShellEnabled(Deps{AppEnv: ""}) {
		t.Fatal("expected legacyAppShellEnabled to be true when AppEnv is empty")
	}
}

type countingAuthUserRepo struct {
	user  *domain.User
	calls int
}

func (c *countingAuthUserRepo) GetByID(_ context.Context, _ uuid.UUID) (*domain.User, error) {
	c.calls++
	return c.user, nil
}

func (c *countingAuthUserRepo) IsFamilyActive(_ context.Context, _ uuid.UUID) (bool, error) {
	return true, nil
}

func (c *countingAuthUserRepo) IncrementTokenVersion(_ context.Context, _ uuid.UUID) error {
	return nil
}

func TestAuthoritativeAuthWiredOnSensitiveRoutes_F2(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "test-secret-key-with-sufficient-length-32"
	uid := uuid.New()
	pid := uuid.New()
	user := &domain.User{
		ID:           uid,
		Role:         domain.RoleOwner,
		PropertyID:   &pid,
		TokenVersion: 1,
	}
	userRepo := &countingAuthUserRepo{user: user}
	r := NewRouter(Deps{
		JWTSecret:    secret,
		AuthUserRepo: userRepo,
		MagicLink:    &stubRouterMagicLink{},
	})

	tok, err := issueTestToken(secret, user)
	if err != nil {
		t.Fatalf("IssueAccessToken: %v", err)
	}

	// 1. Warm the positive token-version cache with an allowlisted read
	req1 := httptest.NewRequest(http.MethodGet, "/api/me/preferences", nil)
	req1.Header.Set("Authorization", "Bearer "+tok)
	r.ServeHTTP(httptest.NewRecorder(), req1)
	if userRepo.calls != 1 {
		t.Fatalf("expected 1 GetByID call on cold cache, got %d", userRepo.calls)
	}

	// 2. Second allowlisted read uses cache (0 new DB calls)
	req2 := httptest.NewRequest(http.MethodGet, "/api/me/preferences", nil)
	req2.Header.Set("Authorization", "Bearer "+tok)
	r.ServeHTTP(httptest.NewRecorder(), req2)
	if userRepo.calls != 1 {
		t.Fatalf("expected cached read to make 0 new GetByID calls, got total %d", userRepo.calls)
	}

	// 3. Authoritative endpoints (/api/auth/identities, /api/auth/sessions) MUST bypass cache
	// even though they are GET requests (not in safeAuthCacheReadPaths).
	for _, path := range []string{"/api/auth/identities", "/api/auth/sessions"} {
		before := userRepo.calls
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		r.ServeHTTP(httptest.NewRecorder(), req)
		if userRepo.calls != before+1 {
			t.Fatalf("expected %s to bypass auth cache via RequireAuthoritativeAuth (before=%d, after=%d)", path, before, userRepo.calls)
		}
	}

	// 4. Mutating owner routes fixed in G-4 MUST also bypass auth cache via RequireAuthoritativeAuth.
	g4Routes := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/owner/recommendations/" + uuid.NewString() + "/dismiss"},
		{http.MethodPatch, "/api/owner/gamification/settings"},
		{http.MethodPost, "/api/owner/floors"},
		{http.MethodPost, "/api/owner/floors/bulk"},
		{http.MethodPost, "/api/owner/rooms"},
		{http.MethodPost, "/api/owner/gamification/redemptions/" + uuid.NewString() + "/fulfil"},
		{http.MethodPut, "/api/owner/attendance/leave-policy"},
		{http.MethodPost, "/api/owner/attendance/daily"},
	}
	for _, rt := range g4Routes {
		before := userRepo.calls
		req := httptest.NewRequest(rt.method, rt.path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		r.ServeHTTP(httptest.NewRecorder(), req)
		if userRepo.calls != before+1 {
			t.Fatalf("expected %s %s to bypass auth cache via RequireAuthoritativeAuth (before=%d, after=%d)", rt.method, rt.path, before, userRepo.calls)
		}
	}
}

type multiTenantAuthRepo struct {
	tenants map[uuid.UUID]*domain.Tenant
}

func (m multiTenantAuthRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.Tenant, error) {
	if t, ok := m.tenants[id]; ok {
		return t, nil
	}
	return nil, context.DeadlineExceeded
}

func (m multiTenantAuthRepo) GetByPhone(_ context.Context, _ string) (*domain.Tenant, error) {
	return nil, context.DeadlineExceeded
}

type multiUserAuthRepo struct {
	users map[uuid.UUID]*domain.User
}

func (m multiUserAuthRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	if u, ok := m.users[id]; ok {
		return u, nil
	}
	return nil, context.DeadlineExceeded
}

func (m multiUserAuthRepo) IsFamilyActive(_ context.Context, _ uuid.UUID) (bool, error) {
	return true, nil
}

func (m multiUserAuthRepo) IncrementTokenVersion(_ context.Context, _ uuid.UUID) error {
	return nil
}

func TestTenantDigiLockerStatus_RateLimitAndIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "test-secret-key-with-sufficient-length-32"
	propID := uuid.New()
	tAID := uuid.New()
	tBID := uuid.New()
	uAID := uuid.New()
	uBID := uuid.New()

	userA := &domain.User{ID: uAID, Role: domain.RoleTenant, TenantID: &tAID, PropertyID: &propID, TokenVersion: 1}
	userB := &domain.User{ID: uBID, Role: domain.RoleTenant, TenantID: &tBID, PropertyID: &propID, TokenVersion: 1}

	r := NewRouter(Deps{
		JWTSecret:            secret,
		FeatureKYCDigiLocker: true,
		AuthUserRepo: multiUserAuthRepo{users: map[uuid.UUID]*domain.User{
			uAID: userA,
			uBID: userB,
		}},
		AuthTenantRepo: multiTenantAuthRepo{tenants: map[uuid.UUID]*domain.Tenant{
			tAID: {ID: tAID, PropertyID: propID, Status: domain.TenantStatusActive},
			tBID: {ID: tBID, PropertyID: propID, Status: domain.TenantStatusActive},
		}},
		MagicLink: &stubRouterMagicLink{},
	})

	tokA, err := issueTestToken(secret, userA)
	if err != nil {
		t.Fatalf("IssueAccessToken A: %v", err)
	}
	tokB, err := issueTestToken(secret, userB)
	if err != nil {
		t.Fatalf("IssueAccessToken B: %v", err)
	}

	// Tenant A: first 5 requests within burst=5 must pass rate limiter (non-429).
	for i := 1; i <= 5; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/tenant/kyc/digilocker/status", nil)
		req.Header.Set("Authorization", "Bearer "+tokA)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code == http.StatusTooManyRequests {
			t.Fatalf("tenant A request %d unexpectedly rate-limited (429)", i)
		}
	}

	// Tenant A: 6th request must be rate-limited with 429.
	reqA6 := httptest.NewRequest(http.MethodGet, "/api/tenant/kyc/digilocker/status", nil)
	reqA6.Header.Set("Authorization", "Bearer "+tokA)
	wA6 := httptest.NewRecorder()
	r.ServeHTTP(wA6, reqA6)
	if wA6.Code != http.StatusTooManyRequests {
		t.Fatalf("tenant A request 6 expected 429 Too Many Requests, got %d", wA6.Code)
	}

	// Tenant B: isolated bucket, 1st request must NOT be rate-limited.
	reqB1 := httptest.NewRequest(http.MethodGet, "/api/tenant/kyc/digilocker/status", nil)
	reqB1.Header.Set("Authorization", "Bearer "+tokB)
	wB1 := httptest.NewRecorder()
	r.ServeHTTP(wB1, reqB1)
	if wB1.Code == http.StatusTooManyRequests {
		t.Fatalf("tenant B request 1 was rate-limited by tenant A's bucket (isolation failure)")
	}
}
