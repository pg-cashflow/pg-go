package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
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
