package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestRefreshCookieSecure_StagingUnconditional(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := &Handlers{
		Deps: Deps{
			AppEnv:         "staging",
			FrontendURL:    "http://spoofed-or-misconfigured.example.com",
			TrustedProxies: []string{"10.0.0.0/8"},
		},
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/auth/refresh", nil)
	c.Request.RemoteAddr = "203.0.113.99:12345"
	c.Request.Header.Set("X-Forwarded-Proto", "http")

	h.setRefreshCookie(c, "refresh-token-value", time.Now().Add(time.Hour))

	cookies := w.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected 1 cookie, got %d", len(cookies))
	}
	ck := cookies[0]
	if !ck.Secure {
		t.Fatalf("expected Secure=true unconditionally in staging")
	}
	if !ck.HttpOnly {
		t.Fatalf("expected HttpOnly=true")
	}
	if ck.SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected SameSite=Strict, got %v", ck.SameSite)
	}
}
