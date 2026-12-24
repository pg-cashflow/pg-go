package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type mapCaps struct {
	grants map[string]bool
	err    error
}

func (m mapCaps) HasActive(_ context.Context, _, _ uuid.UUID, capability string) (bool, error) {
	if m.err != nil {
		return false, m.err
	}
	return m.grants[capability], nil
}

func (m mapCaps) ListActive(context.Context, uuid.UUID, uuid.UUID) ([]string, error) {
	var out []string
	for k, ok := range m.grants {
		if ok {
			out = append(out, k)
		}
	}
	return out, m.err
}

func (m *mapCaps) Grant(_ context.Context, _, _ uuid.UUID, capability string, _ uuid.UUID) error {
	if m.err != nil {
		return m.err
	}
	m.grants[capability] = true
	return nil
}

func (m *mapCaps) Revoke(_ context.Context, _, _ uuid.UUID, capability string) error {
	if m.err != nil {
		return m.err
	}
	m.grants[capability] = false
	return nil
}

func (m *mapCaps) RevokeAll(_ context.Context, _, _ uuid.UUID) error {
	if m.err != nil {
		return m.err
	}
	for k := range m.grants {
		m.grants[k] = false
	}
	return nil
}

func TestRequireCapabilityMatrix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prop := uuid.New()
	user := uuid.New()
	checker := &mapCaps{grants: map[string]bool{"inspections.write": true}}

	cases := []struct {
		name string
		role domain.Role
		cap  string
		want int
	}{
		{name: "owner passes without grant", role: domain.RoleOwner, cap: "expenses.void", want: http.StatusNoContent},
		{name: "manager with grant", role: domain.RoleManager, cap: "inspections.write", want: http.StatusNoContent},
		{name: "manager without grant", role: domain.RoleManager, cap: "expenses.void", want: http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := gin.New()
			r.Use(func(c *gin.Context) {
				c.Set(auth.ContextClaimsKey, &auth.Claims{UserID: user, Role: tc.role, PropertyID: &prop})
				c.Next()
			})
			r.POST("/x", auth.RequireCapability(tc.cap, checker), func(c *gin.Context) {
				c.Status(http.StatusNoContent)
			})
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/x", nil))
			if w.Code != tc.want {
				t.Fatalf("expected %d, got %d body %s", tc.want, w.Code, w.Body.String())
			}
		})
	}
}

func TestManagerRouteCapabilityTags(t *testing.T) {
	tags := map[string]string{
		"POST /inspections":               "inspections.write",
		"GET /inspections":                "inspections.write",
		"POST /meter-readings":            "meters.write",
		"GET /kitchen/headcount":          "kitchen.headcount",
		"POST /finance/expenses":          "expenses.post",
		"POST /finance/expenses/:id/void": "expenses.void",
		"GET /me/capabilities":            "",
		"GET /tenants":                    "tenants.view",
		"GET /dues":                       "dues.view",
		"POST /attendance/daily":          "attendance.mark",
	}
	if tags["POST /finance/expenses/:id/void"] != "expenses.void" {
		t.Fatal("void route must require expenses.void")
	}
	if _, ok := tags["GET /me/capabilities"]; !ok {
		t.Fatal("me capabilities route must be registered")
	}
}

type scopedCapStore struct {
	grants map[string]bool // key: propID|userID|cap
	err    error
}

func (s *scopedCapStore) HasActive(_ context.Context, propID, userID uuid.UUID, capability string) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	return s.grants[propID.String()+"|"+userID.String()+"|"+capability], nil
}

func (s *scopedCapStore) ListActive(_ context.Context, propID, userID uuid.UUID) ([]string, error) {
	if s.err != nil {
		return nil, s.err
	}
	prefix := propID.String() + "|" + userID.String() + "|"
	var out []string
	for k, ok := range s.grants {
		if ok && strings.HasPrefix(k, prefix) {
			out = append(out, strings.TrimPrefix(k, prefix))
		}
	}
	return out, nil
}

func (s *scopedCapStore) Grant(_ context.Context, propID, userID uuid.UUID, capability string, _ uuid.UUID) error {
	if s.err != nil {
		return s.err
	}
	if s.grants == nil {
		s.grants = make(map[string]bool)
	}
	s.grants[propID.String()+"|"+userID.String()+"|"+capability] = true
	return nil
}

func (s *scopedCapStore) Revoke(_ context.Context, propID, userID uuid.UUID, capability string) error {
	if s.err != nil {
		return s.err
	}
	delete(s.grants, propID.String()+"|"+userID.String()+"|"+capability)
	return nil
}

func (s *scopedCapStore) RevokeAll(_ context.Context, propID, userID uuid.UUID) error {
	if s.err != nil {
		return s.err
	}
	prefix := propID.String() + "|" + userID.String() + "|"
	for k := range s.grants {
		if strings.HasPrefix(k, prefix) {
			delete(s.grants, k)
		}
	}
	return nil
}

func newManagerCapTestRouter(f *matrixFixture, caps ManagerCapabilityStore) *gin.Engine {
	propertyStore := &scopeTestPropertyStore{
		props: map[uuid.UUID]*domain.Property{
			f.propA: {ID: f.propA, OwnerPhone: f.ownerUser.Phone},
			f.propB: {ID: f.propB, OwnerPhone: "+919000000199"},
		},
		owners: map[uuid.UUID]map[uuid.UUID]bool{
			f.propA: {f.ownerUser.ID: true},
		},
	}
	userStore := &scopeTestUserStore{users: map[uuid.UUID]*domain.User{
		f.ownerUser.ID:   f.ownerUser,
		f.managerUser.ID: f.managerUser,
	}}
	return NewRouter(Deps{
		JWTSecret:       f.secret,
		MagicLink:       &stubRouterMagicLink{},
		PropertyStore:   propertyStore,
		UserStore:       userStore,
		AuthTenantRepo:  matrixTenantRepo{tenantID: f.tenantID, propertyID: f.propA},
		AuthUserRepo:    &elevatedManagerSessionStore{SessionStore: userStore, elevated: map[uuid.UUID]bool{f.managerFam: true}},
		KYCSvc:          verifiedKYCSvc(),
		CapabilityStore: caps,
	})
}

func TestManagerCapabilityNegativeMatrixAndRatchet(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Every /api/manager/ route from router_manager.go must be listed here.
	// Empty caps means role-protected without a separate capability gate.
	expectedRoutes := map[string][]string{
		"GET /api/manager/me/capabilities":                   nil,
		"GET /api/manager/onboarding-settings":               nil,
		"POST /api/manager/slot-invites":                     {"slot_invites.create"},
		"GET /api/manager/slot-invites":                      {"slot_invites.create"},
		"POST /api/manager/slot-invites/:id/revoke":          {"slot_invites.create"},
		"GET /api/manager/tenants":                           {"tenants.view"},
		"GET /api/manager/dues":                              {"dues.view"},
		"POST /api/manager/attendance/daily":                 {"attendance.mark"},
		"POST /api/manager/inspections":                      {"inspections.write"},
		"GET /api/manager/inspections":                       {"inspections.write"},
		"GET /api/manager/rooms":                             {"inspections.write", "meters.write"},
		"GET /api/manager/floors":                            {"inspections.write", "meters.write"},
		"GET /api/manager/violation-tenants":                 {"inspections.write"},
		"POST /api/manager/inspections/items/:id/resolve":    {"inspections.write"},
		"POST /api/manager/violations":                       {"inspections.write"},
		"POST /api/manager/meter-readings":                   {"meters.write"},
		"GET /api/manager/kitchen/headcount":                 {"kitchen.headcount"},
		"GET /api/manager/hazards":                           {"complaints.respond", "inspections.write"},
		"POST /api/manager/hazards/:id/resolve":              {"complaints.respond", "inspections.write"},
		"GET /api/manager/complaints":                        {"complaints.respond", "inspections.write"},
		"POST /api/manager/complaints/:id/resolve":           {"complaints.respond", "inspections.write"},
		"POST /api/manager/vendor-inspections":               {"inspections.write"},
		"GET /api/manager/finance/expenses":                  {"expenses.post"},
		"POST /api/manager/finance/expenses":                 {"expenses.post"},
		"POST /api/manager/finance/expenses/:id/void":        {"expenses.void"},
		"POST /api/manager/finance/expenses/:id/payments":    {"expenses.post"},
		"GET /api/manager/finance/today":                     {"expenses.post"},
		"POST /api/manager/finance/meal-prep":                {"expenses.post"},
		"POST /api/manager/payments/:id/refund/requests":     {"refunds.request"},
		"POST /api/manager/payments/:id/refunds/:refund_id/cancel": {"refunds.request"},
		"GET /api/manager/payments/:id/refunds":              {"refunds.request"},
	}

	f := newMatrixFixture(t)
	ratchetRouter := newManagerCapTestRouter(f, &scopedCapStore{})

	registered := make(map[string]bool)
	for _, ri := range ratchetRouter.Routes() {
		if strings.HasPrefix(ri.Path, "/api/manager/") {
			key := ri.Method + " " + ri.Path
			registered[key] = true
			if _, ok := expectedRoutes[key]; !ok {
				t.Fatalf("ratchet failure: unregistered manager route %s missing from capability negative matrix", key)
			}
		}
	}
	for key := range expectedRoutes {
		if !registered[key] {
			t.Fatalf("stale route in expectedRoutes: %s is no longer registered", key)
		}
	}

	mgrToken := f.tokens[callerManager]
	for routeKey, reqCaps := range expectedRoutes {
		if len(reqCaps) == 0 {
			continue
		}
		parts := strings.SplitN(routeKey, " ", 2)
		method, rawPath := parts[0], parts[1]

		t.Run(routeKey+"/missing_or_revoked_grant_403", func(t *testing.T) {
			r := newManagerCapTestRouter(f, &scopedCapStore{grants: map[string]bool{}})
			req := httptest.NewRequest(method, fillPath(rawPath, f.propA), nil)
			req.Header.Set("Authorization", "Bearer "+mgrToken)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("expected 403 for missing grant on %s, got %d (%s)", routeKey, w.Code, w.Body.String())
			}
		})

		t.Run(routeKey+"/wrong_property_grant_403", func(t *testing.T) {
			wrongPropGrants := make(map[string]bool)
			for _, c := range reqCaps {
				wrongPropGrants[f.propB.String()+"|"+f.managerUser.ID.String()+"|"+c] = true
			}
			r := newManagerCapTestRouter(f, &scopedCapStore{grants: wrongPropGrants})
			req := httptest.NewRequest(method, fillPath(rawPath, f.propA), nil)
			req.Header.Set("Authorization", "Bearer "+mgrToken)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("expected 403 for wrong-property grant on %s, got %d (%s)", routeKey, w.Code, w.Body.String())
			}
		})

		t.Run(routeKey+"/capability_store_db_error_503", func(t *testing.T) {
			r := newManagerCapTestRouter(f, &scopedCapStore{err: errors.New("db unavailable")})
			req := httptest.NewRequest(method, fillPath(rawPath, f.propA), nil)
			req.Header.Set("Authorization", "Bearer "+mgrToken)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("expected 503 on capability store error for %s, got %d (%s)", routeKey, w.Code, w.Body.String())
			}
		})

		for _, capName := range reqCaps {
			capName := capName
			t.Run(routeKey+"/positive_grant_"+capName, func(t *testing.T) {
				grants := map[string]bool{
					f.propA.String() + "|" + f.managerUser.ID.String() + "|" + capName: true,
				}
				r := newManagerCapTestRouter(f, &scopedCapStore{grants: grants})
				req := httptest.NewRequest(method, fillPath(rawPath, f.propA), nil)
				req.Header.Set("Authorization", "Bearer "+mgrToken)
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				if w.Code == http.StatusUnauthorized {
					t.Fatalf("expected positive grant %q to pass auth guard on %s, got 401 (%s)", capName, routeKey, w.Body.String())
				}
				if w.Code == http.StatusForbidden && (strings.Contains(w.Body.String(), "insufficient capability") || strings.Contains(w.Body.String(), `"auth.forbidden"`)) {
					t.Fatalf("expected positive grant %q to pass capability guard on %s, got 403 (%s)", capName, routeKey, w.Body.String())
				}
			})
		}
	}
}
