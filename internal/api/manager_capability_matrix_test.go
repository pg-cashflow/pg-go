package api

// Manager capability-denial matrix (C2-AUTH-04 closure).
//
// Enumerates every /api/manager/** route registered by NewRouter and verifies:
//   1. Every route is explicitly classified as either self/exempt or capability-gated.
//      Adding a new manager route without classifying it fails this test.
//   2. Missing capabilities return HTTP 403 (AUTH_FORBIDDEN) on 100% of gated routes
//      with zero handler side effects (verified with nil downstream stores — if any
//      handler ran past RequireAnyCapability, it would fail/panic instead of returning
//      a clean 403 AUTH_FORBIDDEN — and exact capability lookup assertions).
//   3. Revoked capabilities return HTTP 403 immediately with AUTH_CACHE_MODE=disabled.
//   4. Sensitive capabilities (expenses.post, expenses.void, refunds.request) bypass
//      the 30s local cache and return HTTP 403 immediately even under AUTH_CACHE_MODE=local.
//   5. Multi-capability OR routes accept either grant alone and deny when neither is held.
//   6. Capability store errors and nil stores fail closed with HTTP 503.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type managerCapRequirement struct {
	exempt bool     // self/settings routes that do not require a feature capability
	anyOf  []string // manager must hold at least one of these capabilities
}

// managerCapabilityMatrix statically mirrors the intended authorization policy for every
// route under /api/manager/**. Unclassified routes cause the test to fail.
var managerCapabilityMatrix = map[string]managerCapRequirement{
	"GET /api/manager/me/capabilities":                   {exempt: true},
	"GET /api/manager/onboarding-settings":               {exempt: true},
	"POST /api/manager/slot-invites":                     {anyOf: []string{"slot_invites.create"}},
	"GET /api/manager/slot-invites":                      {anyOf: []string{"slot_invites.create"}},
	"POST /api/manager/slot-invites/:id/revoke":          {anyOf: []string{"slot_invites.create"}},
	"GET /api/manager/tenants":                           {anyOf: []string{"tenants.view"}},
	"GET /api/manager/dues":                              {anyOf: []string{"dues.view"}},
	"POST /api/manager/attendance/daily":                 {anyOf: []string{"attendance.mark"}},
	"POST /api/manager/inspections":                      {anyOf: []string{"inspections.write"}},
	"GET /api/manager/inspections":                       {anyOf: []string{"inspections.write"}},
	"GET /api/manager/rooms":                             {anyOf: []string{"inspections.write", "meters.write"}},
	"GET /api/manager/floors":                            {anyOf: []string{"inspections.write", "meters.write"}},
	"GET /api/manager/violation-tenants":                 {anyOf: []string{"inspections.write"}},
	"POST /api/manager/inspections/items/:id/resolve":    {anyOf: []string{"inspections.write"}},
	"POST /api/manager/violations":                       {anyOf: []string{"inspections.write"}},
	"POST /api/manager/meter-readings":                   {anyOf: []string{"meters.write"}},
	"GET /api/manager/kitchen/headcount":                 {anyOf: []string{"kitchen.headcount"}},
	"GET /api/manager/hazards":                           {anyOf: []string{"complaints.respond", "inspections.write"}},
	"POST /api/manager/hazards/:id/resolve":              {anyOf: []string{"complaints.respond", "inspections.write"}},
	"GET /api/manager/complaints":                        {anyOf: []string{"complaints.respond", "inspections.write"}},
	"POST /api/manager/complaints/:id/resolve":           {anyOf: []string{"complaints.respond", "inspections.write"}},
	"POST /api/manager/vendor-inspections":               {anyOf: []string{"inspections.write"}},
	"GET /api/manager/finance/expenses":                  {anyOf: []string{"expenses.post"}},
	"POST /api/manager/finance/expenses":                 {anyOf: []string{"expenses.post"}},
	"POST /api/manager/finance/expenses/:id/void":        {anyOf: []string{"expenses.void"}},
	"POST /api/manager/finance/expenses/:id/payments":    {anyOf: []string{"expenses.post"}},
	"GET /api/manager/finance/today":                     {anyOf: []string{"expenses.post"}},
	"POST /api/manager/finance/meal-prep":                {anyOf: []string{"expenses.post"}},
	"POST /api/manager/payments/:id/refund/requests":     {anyOf: []string{"refunds.request"}},
	"POST /api/manager/payments/:id/refunds/:refund_id/cancel": {anyOf: []string{"refunds.request"}},
	"GET /api/manager/payments/:id/refunds":              {anyOf: []string{"refunds.request"}},
}

type trackingCapabilityStore struct {
	mu        sync.Mutex
	active    map[string]bool
	allActive bool
	err       error
	calls     []string
}

func (s *trackingCapabilityStore) HasActive(_ context.Context, _ uuid.UUID, _ uuid.UUID, capability string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, capability)
	if s.err != nil {
		return false, s.err
	}
	if s.allActive {
		return true, nil
	}
	return s.active[capability], nil
}

func (s *trackingCapabilityStore) resetCalls() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = nil
}

func (s *trackingCapabilityStore) callsCopy() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.calls))
	copy(out, s.calls)
	return out
}

func (s *trackingCapabilityStore) ListActive(context.Context, uuid.UUID, uuid.UUID) ([]string, error) {
	return nil, nil
}
func (s *trackingCapabilityStore) Grant(context.Context, uuid.UUID, uuid.UUID, string, uuid.UUID) error {
	return nil
}
func (s *trackingCapabilityStore) Revoke(context.Context, uuid.UUID, uuid.UUID, string) error {
	return nil
}
func (s *trackingCapabilityStore) RevokeAll(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}

func newManagerCapRouter(t *testing.T, capStore ManagerCapabilityStore, withOwnerProp bool) (*gin.Engine, string, *domain.User, uuid.UUID) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	secret := "manager-cap-matrix-secret-32bytes!!"
	propID := uuid.New()
	mgr := &domain.User{
		ID:           uuid.New(),
		Role:         domain.RoleManager,
		Phone:        "+919000000222",
		PropertyID:   &propID,
		TokenVersion: 1,
	}
	tok, err := issueTestToken(secret, mgr)
	if err != nil {
		t.Fatalf("issue manager token: %v", err)
	}
	var propStore PropertyStore
	if withOwnerProp {
		propStore = &scopeTestPropertyStore{
			props: map[uuid.UUID]*domain.Property{
				propID: {ID: propID, OwnerPhone: "+919000000111"},
			},
			owners: map[uuid.UUID]map[uuid.UUID]bool{},
		}
	}
	userStore := &scopeTestUserStore{users: map[uuid.UUID]*domain.User{mgr.ID: mgr}}
	// Downstream domain stores are intentionally nil so any handler execution past
	// the capability guard cannot silently read or mutate state.
	r := NewRouter(Deps{
		JWTSecret:       secret,
		AuthUserRepo:    userStore,
		UserStore:       userStore,
		PropertyStore:   propStore,
		CapabilityStore: capStore,
	})
	return r, tok, mgr, propID
}

func managerConcretePath(path string) string {
	r := strings.NewReplacer(
		":id", uuid.New().String(),
		":refund_id", uuid.New().String(),
	)
	return r.Replace(path)
}

func doManagerReq(r *gin.Engine, method, path, tok string) *httptest.ResponseRecorder {
	var body *bytes.Reader
	if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
		body = bytes.NewReader([]byte(`{}`))
	} else {
		body = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, managerConcretePath(path), body)
	req.Header.Set("Authorization", "Bearer "+tok)
	if body.Len() > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertAuthForbidden(t *testing.T, key string, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusForbidden {
		t.Errorf("%s: expected 403 AUTH_FORBIDDEN, got %d (%s)", key, w.Code, w.Body.String())
		return
	}
	var payload struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Errorf("%s: expected JSON error body, got %q (%v)", key, w.Body.String(), err)
		return
	}
	if payload.Code != string(apierr.CodeAuthCapabilityDenied) {
		t.Errorf("%s: expected error code %q, got %q (%s)", key, apierr.CodeAuthCapabilityDenied, payload.Code, w.Body.String())
	}
}

func setAuthCacheDisabledForTest(t *testing.T, disabled bool) {
	t.Helper()
	prev := auth.ArePositiveAuthCachesDisabled()
	auth.SetPositiveAuthCachesDisabled(disabled)
	t.Cleanup(func() {
		auth.SetPositiveAuthCachesDisabled(prev)
	})
}

func isMiddlewareCapForbidden(w *httptest.ResponseRecorder) bool {
	if w.Code != http.StatusForbidden {
		return false
	}
	var payload struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		return false
	}
	return payload.Code == string(apierr.CodeAuthForbidden)
}

func TestManagerCapabilityMatrix_AllRoutesClassifiedAndDenied(t *testing.T) {
	setAuthCacheDisabledForTest(t, true)
	capStore := &trackingCapabilityStore{active: map[string]bool{}}
	r, tok, _, _ := newManagerCapRouter(t, capStore, true)

	seen := make(map[string]bool)
	for _, rt := range r.Routes() {
		if !strings.HasPrefix(rt.Path, "/api/manager/") && rt.Path != "/api/manager" {
			continue
		}
		key := rt.Method + " " + rt.Path
		seen[key] = true
		req, ok := managerCapabilityMatrix[key]
		if !ok {
			t.Fatalf("unclassified manager route %q — add it to managerCapabilityMatrix", key)
		}

		capStore.resetCalls()
		w := doManagerReq(r, rt.Method, rt.Path, tok)

		if req.exempt {
			if w.Code == http.StatusForbidden {
				t.Errorf("exempt route %s: expected non-403 without capabilities, got 403 (%s)", key, w.Body.String())
			}
			continue
		}

		assertAuthForbidden(t, key, w)
		calls := capStore.callsCopy()
		if len(calls) != len(req.anyOf) {
			t.Errorf("%s: expected %d capability lookups (%v), got %d (%v)", key, len(req.anyOf), req.anyOf, len(calls), calls)
			continue
		}
		for i, wantCap := range req.anyOf {
			if calls[i] != wantCap {
				t.Errorf("%s: lookup[%d] expected %q, got %q", key, i, wantCap, calls[i])
			}
		}
	}

	for key := range managerCapabilityMatrix {
		if !seen[key] {
			t.Errorf("stale entry in managerCapabilityMatrix: %q is no longer registered", key)
		}
	}
}

func TestManagerCapabilityMatrix_RevokedCapabilityImmediateDenial(t *testing.T) {
	setAuthCacheDisabledForTest(t, true)
	capStore := &trackingCapabilityStore{allActive: true}
	r, tok, _, _ := newManagerCapRouter(t, capStore, true)

	// Step 1: With all capabilities granted, confirm every gated route passes the capability guard.
	for _, rt := range r.Routes() {
		if !strings.HasPrefix(rt.Path, "/api/manager/") {
			continue
		}
		key := rt.Method + " " + rt.Path
		req := managerCapabilityMatrix[key]
		if req.exempt {
			continue
		}
		w := doManagerReq(r, rt.Method, rt.Path, tok)
		if isMiddlewareCapForbidden(w) {
			t.Errorf("granted %s: expected capability middleware to pass, got %d (%s)", key, w.Code, w.Body.String())
		}
	}

	// Step 2: Revoke all capabilities -> immediate 403 on every single gated route.
	capStore.mu.Lock()
	capStore.allActive = false
	capStore.active = map[string]bool{}
	capStore.mu.Unlock()

	for _, rt := range r.Routes() {
		if !strings.HasPrefix(rt.Path, "/api/manager/") {
			continue
		}
		key := rt.Method + " " + rt.Path
		req := managerCapabilityMatrix[key]
		if req.exempt {
			continue
		}
		capStore.resetCalls()
		w := doManagerReq(r, rt.Method, rt.Path, tok)
		assertAuthForbidden(t, "revoked "+key, w)
		if len(capStore.callsCopy()) == 0 {
			t.Errorf("revoked %s: expected live capability lookup after revocation", key)
		}
	}
}

func TestManagerCapabilityMatrix_SensitiveCapabilitiesBypassLocalCache(t *testing.T) {
	setAuthCacheDisabledForTest(t, false)
	capStore := &trackingCapabilityStore{allActive: true}
	r, tok, _, _ := newManagerCapRouter(t, capStore, true)

	var sensitiveKeys []string
	for key, req := range managerCapabilityMatrix {
		if req.exempt {
			continue
		}
		for _, c := range req.anyOf {
			if auth.IsSensitiveCapability(c) {
				sensitiveKeys = append(sensitiveKeys, key)
				break
			}
		}
	}
	if len(sensitiveKeys) == 0 {
		t.Fatal("expected at least one sensitive manager route")
	}

	// Warm the route once while granted.
	for _, key := range sensitiveKeys {
		parts := strings.SplitN(key, " ", 2)
		w := doManagerReq(r, parts[0], parts[1], tok)
		if isMiddlewareCapForbidden(w) {
			t.Fatalf("warm sensitive %s: expected capability middleware to pass, got %d (%s)", key, w.Code, w.Body.String())
		}
	}

	// Revoke all capabilities immediately (within the 30s local TTL).
	capStore.mu.Lock()
	capStore.allActive = false
	capStore.active = map[string]bool{}
	capStore.mu.Unlock()

	for _, key := range sensitiveKeys {
		parts := strings.SplitN(key, " ", 2)
		w := doManagerReq(r, parts[0], parts[1], tok)
		assertAuthForbidden(t, "sensitive revoked "+key, w)
	}
}

func TestManagerCapabilityMatrix_MultiCapabilityORRoutes(t *testing.T) {
	setAuthCacheDisabledForTest(t, true)
	orRoutes := []string{
		"GET /api/manager/hazards",
		"POST /api/manager/hazards/:id/resolve",
		"GET /api/manager/complaints",
		"POST /api/manager/complaints/:id/resolve",
	}

	cases := []struct {
		name      string
		active    map[string]bool
		wantAllow bool
	}{
		{"neither", map[string]bool{}, false},
		{"only complaints.respond", map[string]bool{"complaints.respond": true}, true},
		{"only inspections.write", map[string]bool{"inspections.write": true}, true},
		{"both", map[string]bool{"complaints.respond": true, "inspections.write": true}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capStore := &trackingCapabilityStore{active: tc.active}
			r, tok, _, _ := newManagerCapRouter(t, capStore, true)
			for _, key := range orRoutes {
				parts := strings.SplitN(key, " ", 2)
				w := doManagerReq(r, parts[0], parts[1], tok)
				if tc.wantAllow {
					if w.Code == http.StatusForbidden {
						t.Errorf("%s (%s): expected middleware to allow (non-403), got 403 (%s)", key, tc.name, w.Body.String())
					}
				} else {
					assertAuthForbidden(t, key+" ("+tc.name+")", w)
				}
			}
		})
	}
	t.Run("rooms_and_floors_OR_semantics", func(t *testing.T) {
		rfRoutes := []string{"GET /api/manager/rooms", "GET /api/manager/floors"}
		rfCases := []struct {
			name      string
			active    map[string]bool
			wantAllow bool
		}{
			{"neither", map[string]bool{}, false},
			{"only inspections.write", map[string]bool{"inspections.write": true}, true},
			{"only meters.write", map[string]bool{"meters.write": true}, true},
			{"both", map[string]bool{"inspections.write": true, "meters.write": true}, true},
		}
		for _, tc := range rfCases {
			t.Run(tc.name, func(t *testing.T) {
				capStore := &trackingCapabilityStore{active: tc.active}
				r, tok, _, _ := newManagerCapRouter(t, capStore, true)
				for _, key := range rfRoutes {
					parts := strings.SplitN(key, " ", 2)
					w := doManagerReq(r, parts[0], parts[1], tok)
					if tc.wantAllow {
						if w.Code == http.StatusForbidden {
							t.Errorf("%s (%s): expected non-403, got 403 (%s)", key, tc.name, w.Body.String())
						}
					} else {
						assertAuthForbidden(t, key+" ("+tc.name+")", w)
					}
				}
			})
		}
	})
}

func TestManagerCapabilityMatrix_StoreErrorAndNilStoreFailClosed(t *testing.T) {
	setAuthCacheDisabledForTest(t, true)

	t.Run("store error returns 503", func(t *testing.T) {
		capStore := &trackingCapabilityStore{err: errors.New("db unavailable")}
		r, tok, _, _ := newManagerCapRouter(t, capStore, true)
		for _, rt := range r.Routes() {
			if !strings.HasPrefix(rt.Path, "/api/manager/") {
				continue
			}
			key := rt.Method + " " + rt.Path
			if managerCapabilityMatrix[key].exempt {
				continue
			}
			w := doManagerReq(r, rt.Method, rt.Path, tok)
			if w.Code != http.StatusServiceUnavailable {
				t.Errorf("%s: expected 503 on capability store error, got %d (%s)", key, w.Code, w.Body.String())
			}
		}
	})

	t.Run("nil store returns 503", func(t *testing.T) {
		r, tok, _, _ := newManagerCapRouter(t, nil, true)
		for _, rt := range r.Routes() {
			if !strings.HasPrefix(rt.Path, "/api/manager/") {
				continue
			}
			key := rt.Method + " " + rt.Path
			if managerCapabilityMatrix[key].exempt {
				continue
			}
			w := doManagerReq(r, rt.Method, rt.Path, tok)
			if w.Code != http.StatusServiceUnavailable {
				t.Errorf("%s: expected 503 on nil capability store, got %d (%s)", key, w.Code, w.Body.String())
			}
		}
	})
}
