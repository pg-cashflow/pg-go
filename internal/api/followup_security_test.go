package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestCloudflareRealIP_IPv4IPv6AndMalformed(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name     string
		remote   string
		cfHeader string
		wantAddr string
	}{
		{
			name:     "valid IPv4 from trusted proxy",
			remote:   "127.0.0.1:54321",
			cfHeader: "203.0.113.10",
			wantAddr: "203.0.113.10:0",
		},
		{
			name:     "valid IPv6 from trusted proxy is bracketed",
			remote:   "127.0.0.1:54321",
			cfHeader: "2001:db8::1",
			wantAddr: "[2001:db8::1]:0",
		},
		{
			name:     "malformed header is ignored",
			remote:   "127.0.0.1:54321",
			cfHeader: "not-an-ip",
			wantAddr: "127.0.0.1:54321",
		},
		{
			name:     "untrusted peer header is ignored",
			remote:   "198.51.100.5:54321",
			cfHeader: "203.0.113.10",
			wantAddr: "198.51.100.5:54321",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := gin.New()
			r.Use(CloudflareRealIP([]string{"127.0.0.1/32"}))
			var gotAddr string
			r.GET("/ip", func(c *gin.Context) {
				gotAddr = c.Request.RemoteAddr
				c.Status(http.StatusOK)
			})
			req := httptest.NewRequest(http.MethodGet, "/ip", nil)
			req.RemoteAddr = tc.remote
			if tc.cfHeader != "" {
				req.Header.Set("CF-Connecting-IP", tc.cfHeader)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if gotAddr != tc.wantAddr {
				t.Fatalf("expected RemoteAddr %q, got %q", tc.wantAddr, gotAddr)
			}
		})
	}
}

func TestPublicPaymentLink_HasRateLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(gin.Recovery())
	h := &Handlers{}
	registerPublicRoutes(r, Deps{}, h, func(c *gin.Context) { c.Status(http.StatusOK) })

	// First 30 requests (burst) pass the limiter; 31st must be rate-limited (429).
	var got429 bool
	for i := 0; i < 35; i++ {
		req := httptest.NewRequest(http.MethodGet, "/p/test-token-value", nil)
		req.RemoteAddr = "203.0.113.77:1234"
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("expected GET /p/:token to enforce IP rate limit and return 429 on burst overflow")
	}
}
