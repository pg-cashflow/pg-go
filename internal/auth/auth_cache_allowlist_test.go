package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestIsSafeAuthCacheRead_FailClosedAllowlist(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Exact-map assertion: reject any additional allowlist entry.
	if len(safeAuthCacheReadPaths) != 1 || !safeAuthCacheReadPaths["/api/me/preferences"] {
		t.Fatalf("safeAuthCacheReadPaths must contain only /api/me/preferences, got %v", safeAuthCacheReadPaths)
	}

	cases := []struct {
		name   string
		method string
		path   string
		want   bool
	}{
		// Non-GET requests (including HEAD) and unknown methods MUST be authoritative.
		{name: "POST notifications", method: http.MethodPost, path: "/api/notifications", want: false},
		{name: "POST preferences", method: http.MethodPost, path: "/api/me/preferences", want: false},
		{name: "PUT preferences", method: http.MethodPut, path: "/api/me/preferences", want: false},
		{name: "PATCH preferences", method: http.MethodPatch, path: "/api/me/preferences", want: false},
		{name: "DELETE session", method: http.MethodDelete, path: "/api/auth/sessions/:id", want: false},
		{name: "HEAD notifications", method: http.MethodHead, path: "/api/notifications", want: false},
		{name: "HEAD preferences", method: http.MethodHead, path: "/api/me/preferences", want: false},
		{name: "unknown method", method: "PROPFIND", path: "/api/notifications", want: false},

		// Explicitly allowlisted low-risk read-only GET route (exact match only).
		{name: "GET preferences", method: http.MethodGet, path: "/api/me/preferences", want: true},

		// Notifications expose internal IDs and financial event metadata -> MUST be authoritative.
		{name: "GET notifications", method: http.MethodGet, path: "/api/notifications", want: false},

		// Trailing-slash variants and prefix extensions MUST be authoritative.
		{name: "GET notifications trailing slash", method: http.MethodGet, path: "/api/notifications/", want: false},
		{name: "GET preferences trailing slash", method: http.MethodGet, path: "/api/me/preferences/", want: false},
		{name: "GET prefix extension not matched", method: http.MethodGet, path: "/api/notifications/extra", want: false},

		// Removed sensitive / financial / personal / unlisted GET routes MUST be authoritative.
		{name: "GET search", method: http.MethodGet, path: "/api/search", want: false},
		{name: "GET me onboarding", method: http.MethodGet, path: "/api/me/onboarding", want: false},
		{name: "GET tenant me", method: http.MethodGet, path: "/api/tenant/me", want: false},
		{name: "GET tenant lifecycle", method: http.MethodGet, path: "/api/tenant/lifecycle", want: false},
		{name: "GET tenant dues", method: http.MethodGet, path: "/api/tenant/dues", want: false},
		{name: "GET tenant dues options", method: http.MethodGet, path: "/api/tenant/dues/options", want: false},
		{name: "GET tenant points", method: http.MethodGet, path: "/api/tenant/points", want: false},
		{name: "GET tenant rewards", method: http.MethodGet, path: "/api/tenant/rewards", want: false},
		{name: "GET tenant inspections", method: http.MethodGet, path: "/api/tenant/inspections", want: false},
		{name: "GET tenant meal-rsvp", method: http.MethodGet, path: "/api/tenant/meal-rsvp", want: false},
		{name: "GET tenant menu-poll", method: http.MethodGet, path: "/api/tenant/menu-poll", want: false},
		{name: "GET tenant violations", method: http.MethodGet, path: "/api/tenant/violations", want: false},
		{name: "GET tenant leaderboard", method: http.MethodGet, path: "/api/tenant/leaderboard", want: false},
		{name: "GET tenant referrals", method: http.MethodGet, path: "/api/tenant/referrals", want: false},
		{name: "GET owner tenants", method: http.MethodGet, path: "/api/owner/tenants", want: false},
		{name: "GET owner dashboard", method: http.MethodGet, path: "/api/owner/dashboard/summary", want: false},
		{name: "GET tenants", method: http.MethodGet, path: "/api/tenants", want: false},
		{name: "GET finance expenses", method: http.MethodGet, path: "/api/manager/finance/expenses", want: false},
		{name: "GET auth sessions", method: http.MethodGet, path: "/api/auth/sessions", want: false},
		{name: "GET auth identities", method: http.MethodGet, path: "/api/auth/identities", want: false},
		{name: "GET tenant kyc status", method: http.MethodGet, path: "/api/tenant/kyc/status", want: false},
		{name: "GET new unlisted route", method: http.MethodGet, path: "/api/new-feature/read", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(tc.method, tc.path, nil)
			if got := isSafeAuthCacheRead(c); got != tc.want {
				t.Fatalf("isSafeAuthCacheRead(%s %s) = %v, want %v", tc.method, tc.path, got, tc.want)
			}
		})
	}
}

type revocationProbeUserRepo struct {
	user         *domain.User
	activeFamily bool
	getCalls     int
	familyCalls  int
}

func (r *revocationProbeUserRepo) GetByID(_ context.Context, _ uuid.UUID) (*domain.User, error) {
	r.getCalls++
	cp := *r.user
	return &cp, nil
}

func (r *revocationProbeUserRepo) IsFamilyActive(_ context.Context, _ uuid.UUID) (bool, error) {
	r.familyCalls++
	return r.activeFamily, nil
}

func TestSessionStillValid_RevokedSessionDetectedOnUnlistedGET(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ResetTokenVersionCache()
	ResetRevokedFamilyCache()
	defer ResetTokenVersionCache()
	defer ResetRevokedFamilyCache()

	uid := uuid.New()
	fid := uuid.New()
	propID := uuid.New()
	user := &domain.User{
		ID:           uid,
		Role:         domain.RoleOwner,
		PropertyID:   &propID,
		TokenVersion: 1,
	}
	repo := &revocationProbeUserRepo{user: user, activeFamily: true}

	// Seed positive caches simulating a prior safe GET.
	SetFamilyCachedActive(fid)
	setCachedUserIdentity(user)

	// Revoke the family in the authoritative DB without evicting local cache.
	repo.activeFamily = false

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/owner/tenants", nil)
	claims := &Claims{
		UserID:       uid,
		Role:         domain.RoleOwner,
		PropertyID:   &propID,
		TokenVersion: 1,
		FamilyID:     &fid,
	}

	if ok := sessionStillValid(c, repo, claims); ok {
		t.Fatalf("expected revoked session to be rejected on authoritative GET /api/owner/tenants")
	}
	if repo.familyCalls != 1 {
		t.Fatalf("expected authoritative IsFamilyActive call, got %d", repo.familyCalls)
	}
}
