package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRequireSameOrigin(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newRouter := func(allowedOrigins []string) *gin.Engine {
		r := gin.New()
		r.POST("/api/auth/firebase", RequireSameOrigin(allowedOrigins), func(c *gin.Context) {
			c.String(http.StatusOK, "ok")
		})
		return r
	}

	t.Run("No Origin and no Sec-Fetch-Site: pass through (native app / curl)", func(t *testing.T) {
		r := newRouter(nil)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/firebase", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
	})

	t.Run("Sec-Fetch-Site: same-origin → pass", func(t *testing.T) {
		r := newRouter(nil)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/firebase", nil)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
	})

	t.Run("Sec-Fetch-Site: none → pass (top-level navigation form)", func(t *testing.T) {
		r := newRouter(nil)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/firebase", nil)
		req.Header.Set("Sec-Fetch-Site", "none")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
	})

	t.Run("Sec-Fetch-Site: cross-site → 403", func(t *testing.T) {
		r := newRouter(nil)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/firebase", nil)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Origin", "https://evil.example.com")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for cross-site, got %d", w.Code)
		}
	})

	t.Run("Sec-Fetch-Site: same-site → 403 (not same-origin)", func(t *testing.T) {
		r := newRouter(nil)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/firebase", nil)
		req.Header.Set("Sec-Fetch-Site", "same-site")
		req.Header.Set("Origin", "https://sub.example.com")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for same-site, got %d", w.Code)
		}
	})

	t.Run("Sec-Fetch-Site: same-site with allow-listed Origin → 403 (A-01 locked policy)", func(t *testing.T) {
		r := newRouter([]string{"https://app.example.com"})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/firebase", nil)
		req.Header.Set("Sec-Fetch-Site", "same-site")
		req.Header.Set("Origin", "https://app.example.com")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for same-site even with allow-listed origin, got %d", w.Code)
		}
	})

	t.Run("Origin matches Host header (no allowed-list) → pass", func(t *testing.T) {
		r := newRouter(nil)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/firebase", nil)
		req.Host = "pg.example.com"
		req.Header.Set("Origin", "https://pg.example.com")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
	})

	t.Run("Origin does not match Host header (no allowed-list) → 403", func(t *testing.T) {
		r := newRouter(nil)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/firebase", nil)
		req.Host = "pg.example.com"
		req.Header.Set("Origin", "https://evil.example.com")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for origin/host mismatch, got %d", w.Code)
		}
	})

	t.Run("Origin null → 403", func(t *testing.T) {
		r := newRouter(nil)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/firebase", nil)
		req.Header.Set("Origin", "null")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for null origin, got %d", w.Code)
		}
	})

	t.Run("Origin in allowed-list → pass", func(t *testing.T) {
		r := newRouter([]string{"https://app.pg.example.com"})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/firebase", nil)
		req.Header.Set("Origin", "https://app.pg.example.com")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
	})

	t.Run("Origin not in allowed-list → 403", func(t *testing.T) {
		r := newRouter([]string{"https://app.pg.example.com"})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/firebase", nil)
		req.Header.Set("Origin", "https://attacker.example.com")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d", w.Code)
		}
	})

	t.Run("Malformed Origin → 403", func(t *testing.T) {
		r := newRouter(nil)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/firebase", nil)
		req.Header.Set("Origin", "not-a-url")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for malformed origin, got %d", w.Code)
		}
	})
}

// TestAuthLogoutRetainsCookieOnRevokeError ensures failed revocation remains retryable.
// The browser clears its local session, but the HttpOnly refresh cookie must remain
// until the server confirms that the token family has been revoked.
func TestAuthLogoutRetainsCookieOnRevokeError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	h := &Handlers{
		Deps: Deps{
			AppEnv: "test",
			Auth: &stubAuthRevokeErrService{
				revokeErr: errors.New("database connection refused"),
			},
		},
	}
	r.POST("/auth/logout", h.AuthLogout)

	req := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: RefreshCookieName, Value: "some-token"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 Service Unavailable from AuthLogout on revocation error, got %d", w.Code)
	}
	if cookie := w.Header().Get("Set-Cookie"); cookie != "" {
		t.Fatalf("refresh cookie must remain available for a revocation retry, got Set-Cookie %q", cookie)
	}
}

func TestAuthLogoutClearsCookieAfterSuccessfulRevocation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	h := &Handlers{Deps: Deps{AppEnv: "test", Auth: successfulLogoutContractService()}}
	r.POST("/auth/logout", h.AuthLogout)

	req := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: RefreshCookieName, Value: "some-token"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK after successful revocation, got %d", w.Code)
	}
	var response map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode logout response: %v", err)
	}
	if response["revoked"] != true {
		t.Fatalf("expected confirmed revocation, got %#v", response)
	}
	cookie := w.Header().Get("Set-Cookie")
	if cookie == "" || !strings.Contains(cookie, "Max-Age=0") {
		t.Fatalf("expected refresh cookie to be expired after successful revocation, got %q", cookie)
	}
}

type stubAuthRevokeErrService struct {
	stubAuthService
	revokeErr error
}

func (s *stubAuthRevokeErrService) RevokeSession(_ context.Context, _ string) error {
	return s.revokeErr
}

// API-02: RequireSameOrigin must compare full scheme://host[:port], not bare Host.
func TestRequireSameOrigin_SchemeEnforcement(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/auth/firebase", RequireSameOrigin([]string{"https://app.example.com"}), func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})

	cases := []struct {
		name   string
		origin string
		want   int
	}{
		{"exact https origin allowed", "https://app.example.com", http.StatusOK},
		{"uppercase scheme+host normalized and allowed", "HTTPS://APP.EXAMPLE.COM", http.StatusOK},
		{"http downgrade rejected against https allowlist", "http://app.example.com", http.StatusForbidden},
		{"explicit non-matching port rejected", "https://app.example.com:8443", http.StatusForbidden},
		{"non-http scheme rejected", "ftp://app.example.com", http.StatusForbidden},
		{"different host rejected", "https://evil.example.com", http.StatusForbidden},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/auth/firebase", nil)
			req.Host = "app.example.com"
			req.Header.Set("Origin", tc.origin)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("Origin=%q: expected %d, got %d", tc.origin, tc.want, w.Code)
			}
		})
	}
}
