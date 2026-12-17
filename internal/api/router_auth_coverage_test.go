package api

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestAuthoritativeAuth_OwnerAndPlatformRoutes(t *testing.T) {
	fset := token.NewFileSet()

	apiFile, err := parser.ParseFile(fset, "router_api.go", nil, 0)
	if err != nil {
		t.Fatalf("parse router_api.go: %v", err)
	}
	apiSrc := exprSource(fset, apiFile)
	for _, required := range []string{
		`ownerAuth := api.Group("/owner", auth.RequireAuthoritativeAuth()`,
		`managerAuth := api.Group("/manager", auth.RequireAuthoritativeAuth()`,
		`tenantAuth := api.Group("/tenant", auth.RequireAuthoritativeAuth()`,
		`platform := api.Group("/platform", auth.RequireAuthoritativeAuth()`,
	} {
		if !strings.Contains(apiSrc, required) {
			t.Fatalf("router_api.go missing authoritative auth group definition: %s", required)
		}
	}

	ownerFile, err := parser.ParseFile(fset, "router_owner.go", nil, 0)
	if err != nil {
		t.Fatalf("parse router_owner.go: %v", err)
	}

	// Read-only computation endpoint explicitly allowed on non-authoritative owner group.
	allowNonAuthMutation := map[string]bool{
		"POST /roi/scenario": true,
	}

	ast.Inspect(ownerFile, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		recv, ok := sel.X.(*ast.Ident)
		if !ok || recv.Name != "owner" {
			return true
		}
		method := sel.Sel.Name
		if method != "POST" && method != "PUT" && method != "PATCH" && method != "DELETE" {
			return true
		}
		if len(call.Args) == 0 {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok {
			return true
		}
		routePath := strings.Trim(lit.Value, `"`)
		key := method + " " + routePath
		if !allowNonAuthMutation[key] {
			t.Errorf("mutating owner route %s must be registered on ownerAuth (with RequireAuthoritativeAuth), not owner", key)
		}
		return true
	})
}

func exprSource(fset *token.FileSet, f *ast.File) string {
	var b strings.Builder
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		for _, stmt := range fn.Body.List {
			if assign, ok := stmt.(*ast.AssignStmt); ok {
				for _, lhs := range assign.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						b.WriteString(id.Name)
						b.WriteString(" := ")
					}
				}
				for _, rhs := range assign.Rhs {
					if call, ok := rhs.(*ast.CallExpr); ok {
						if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
							if x, ok := sel.X.(*ast.Ident); ok {
								b.WriteString(x.Name + "." + sel.Sel.Name + "(")
								for i, arg := range call.Args {
									if i > 0 {
										b.WriteString(", ")
									}
									if lit, ok := arg.(*ast.BasicLit); ok {
										b.WriteString(lit.Value)
									} else if ac, ok := arg.(*ast.CallExpr); ok {
										if asel, ok := ac.Fun.(*ast.SelectorExpr); ok {
											if ax, ok := asel.X.(*ast.Ident); ok {
												b.WriteString(ax.Name + "." + asel.Sel.Name + "()")
											}
										}
									}
								}
								b.WriteString(")\n")
							}
						}
					}
				}
			}
		}
	}
	return b.String()
}

func TestCalendarICS_RateLimited(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := NewRouter(Deps{
		JWTSecret: "test-secret-key-with-sufficient-length-32",
	})

	saw429 := false
	for i := 0; i < 25; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/owner/calendar.ics", nil)
		req.RemoteAddr = "198.51.100.42:12345"
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code == http.StatusTooManyRequests {
			saw429 = true
			break
		}
	}
	if !saw429 {
		t.Fatal("expected GET /api/owner/calendar.ics to enforce ipRateLimit and return 429 after burst")
	}
}

func TestAuthoritativeAuth_ManagerMutatingRoutes(t *testing.T) {
	fset := token.NewFileSet()
	mgrFile, err := parser.ParseFile(fset, "router_manager.go", nil, 0)
	if err != nil {
		t.Fatalf("parse router_manager.go: %v", err)
	}

	ast.Inspect(mgrFile, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		recv, ok := sel.X.(*ast.Ident)
		if !ok || recv.Name != "manager" {
			return true
		}
		method := sel.Sel.Name
		if method != "POST" && method != "PUT" && method != "PATCH" && method != "DELETE" {
			return true
		}
		if len(call.Args) == 0 {
			return true
		}
		if lit, ok := call.Args[0].(*ast.BasicLit); ok {
			t.Errorf("mutating manager route %s %s must be registered on managerAuth (with RequireAuthoritativeAuth), not manager", method, strings.Trim(lit.Value, `"`))
		}
		return true
	})
}

type a01MockUserRepo struct {
	auth.SessionStore
	user *domain.User
}

func (m *a01MockUserRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	if m.user != nil && m.user.ID == id {
		cp := *m.user
		return &cp, nil
	}
	return nil, domain.ErrNotFound
}

type a01MockCapStore struct {
	ManagerCapabilityStore
	allowed bool
}

func (s *a01MockCapStore) HasActive(_ context.Context, _, _ uuid.UUID, _ string) (bool, error) {
	return s.allowed, nil
}
func (s *a01MockCapStore) HasCapability(_ context.Context, _, _ uuid.UUID, _ string) (bool, error) {
	return s.allowed, nil
}
func (s *a01MockCapStore) HasAnyCapability(_ context.Context, _, _ uuid.UUID, _ ...string) (bool, error) {
	return s.allowed, nil
}
func (s *a01MockCapStore) GetManagerCapabilities(_ context.Context, _, _ uuid.UUID) ([]string, error) {
	if s.allowed {
		return []string{"attendance.mark", "inspections.write", "meters.write", "complaints.respond"}, nil
	}
	return nil, nil
}
func (s *a01MockCapStore) ListActive(_ context.Context, _, _ uuid.UUID) ([]string, error) {
	if s.allowed {
		return []string{"attendance.mark"}, nil
	}
	return nil, nil
}

func TestManagerAuthoritativeAuth_DeactivatedManagerAndRevokedCapability(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("AUTH_CACHE_MODE", "local")

	secret := "test-secret-key-with-sufficient-length-32"
	propID := uuid.New()
	mgrID := uuid.New()
	mgr := &domain.User{
		ID:           mgrID,
		Role:         domain.RoleManager,
		PropertyID:   &propID,
		TokenVersion: 1,
	}
	tok, err := auth.IssueAccessToken(secret, mgr)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	userRepo := &a01MockUserRepo{user: mgr}
	capStore := &a01MockCapStore{allowed: true}
	r := NewRouter(Deps{
		JWTSecret:       secret,
		AuthUserRepo:    userRepo,
		CapabilityStore: capStore,
	})

	// 1. Warm the local auth cache with a read-only GET
	wGet := httptest.NewRecorder()
	reqGet := httptest.NewRequest(http.MethodGet, "/api/manager/me/capabilities", nil)
	reqGet.Header.Set("Authorization", "Bearer "+tok)
	r.ServeHTTP(wGet, reqGet)
	if wGet.Code != http.StatusOK {
		t.Fatalf("warm cache GET /api/manager/me/capabilities: expected 200, got %d (%s)", wGet.Code, wGet.Body.String())
	}

	// 2. Deactivate manager in DB (cache still warm for 30s)
	now := time.Now().UTC()
	userRepo.user.DisabledAt = &now

	eightRoutes := []string{
		"/api/manager/attendance/daily",
		"/api/manager/inspections",
		"/api/manager/inspections/items/" + uuid.New().String() + "/resolve",
		"/api/manager/violations",
		"/api/manager/meter-readings",
		"/api/manager/hazards/" + uuid.New().String() + "/resolve",
		"/api/manager/complaints/" + uuid.New().String() + "/resolve",
		"/api/manager/vendor-inspections",
	}
	for _, p := range eightRoutes {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, p, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden {
			t.Errorf("deactivated manager POST %s: expected 401 or 403, got %d (%s)", p, w.Code, w.Body.String())
		}
	}

	// 3. Re-enable manager, revoke capabilities -> must return 403
	userRepo.user.DisabledAt = nil
	capStore.allowed = false
	for _, p := range eightRoutes {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, p, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("revoked capability POST %s: expected 403, got %d (%s)", p, w.Code, w.Body.String())
		}
	}
}

func TestAuthoritativeAuth_SensitiveFinancialGETRoutes(t *testing.T) {
	fset := token.NewFileSet()

	checkFile := func(filename, nonAuthGroup, authGroup string, requiredAuthPaths []string) {
		t.Helper()
		f, err := parser.ParseFile(fset, filename, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", filename, err)
		}
		foundAuth := make(map[string]bool)
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			recv, ok := sel.X.(*ast.Ident)
			if !ok || sel.Sel.Name != "GET" || len(call.Args) == 0 {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok {
				return true
			}
			routePath := strings.Trim(lit.Value, `"`)
			if recv.Name == authGroup {
				foundAuth[routePath] = true
			}
			if recv.Name == nonAuthGroup {
				for _, reqPath := range requiredAuthPaths {
					if routePath == reqPath {
						t.Errorf("%s: sensitive financial GET %s must be registered on %s, not %s", filename, routePath, authGroup, nonAuthGroup)
					}
				}
			}
			return true
		})
		for _, reqPath := range requiredAuthPaths {
			if !foundAuth[reqPath] {
				t.Errorf("%s: expected sensitive financial GET %s on %s", filename, reqPath, authGroup)
			}
		}
	}

	checkFile("router_owner.go", "owner", "ownerAuth", []string{
		"/dashboard/monthly-cashflow",
		"/payment-reports",
		"/statements/transactions",
		"/payments",
		"/payments/quarantine",
		"/payments/unapplied-receipts",
		"/payments/unapplied-receipts/:id",
		"/payments/:id/refund/requests",
		"/payments/:id/refunds",
		"/payments/:id/refunds/:refund_id/provider-status",
		"/reconciliation",
	})
	checkFile("router_tenant.go", "tenant", "tenantAuth", []string{
		"/payments",
		"/payments/:id/receipt",
		"/refund-account",
	})
}

func TestPublicPaymentPushSubscribeRemoved(t *testing.T) {
	r := NewRouter(Deps{})
	for _, ri := range r.Routes() {
		if ri.Path == "/p/:token/push/subscribe" {
			t.Fatalf("public route %s %s must be removed (C2-01)", ri.Method, ri.Path)
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/p/some-token/push/subscribe", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for removed /p/:token/push/subscribe, got %d", w.Code)
	}
}
