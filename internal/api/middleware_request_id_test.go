package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestRequestIDMiddleware_GeneratedWhenMissing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(RequestIDMiddleware())

	var capturedCtxID string
	r.GET("/test", func(c *gin.Context) {
		capturedCtxID = RequestIDFromContext(c.Request.Context())
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	respID := w.Header().Get(RequestIDHeader)
	if respID == "" {
		t.Fatalf("expected non-empty %s header in response", RequestIDHeader)
	}
	if capturedCtxID != respID {
		t.Errorf("expected context ID %s to match response header %s", capturedCtxID, respID)
	}
}

func TestRequestIDMiddleware_PropagatesExisting(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(RequestIDMiddleware())

	existingID := "req-trace-xyz-12345"
	var capturedCtxID string
	r.GET("/test", func(c *gin.Context) {
		capturedCtxID = RequestIDFromContext(c.Request.Context())
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set(RequestIDHeader, existingID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	respID := w.Header().Get(RequestIDHeader)
	if respID != existingID {
		t.Errorf("expected %s, got %s", existingID, respID)
	}
	if capturedCtxID != existingID {
		t.Errorf("expected context %s, got %s", existingID, capturedCtxID)
	}
}

// API-03: Malformed or oversized X-Request-ID / X-Correlation-ID must not be reflected.
func TestRequestIDMiddleware_RejectsInvalidValues(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(RequestIDMiddleware())

	var capturedCtxID string
	r.GET("/test", func(c *gin.Context) {
		capturedCtxID = RequestIDFromContext(c.Request.Context())
		c.Status(http.StatusOK)
	})

	invalidCases := []struct {
		name   string
		header string
		value  string
	}{
		{"oversized 65 chars", RequestIDHeader, strings.Repeat("a", 65)},
		{"contains newline", RequestIDHeader, "abc\ndef"},
		{"contains space", RequestIDHeader, "req id with spaces"},
		{"contains angle brackets", RequestIDHeader, "<script>alert(1)</script>"},
		{"contains semicolon", CorrelationIDHeader, "abc;foo=bar"},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			req.Header.Set(tc.header, tc.value)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			respID := w.Header().Get(RequestIDHeader)
			if respID == tc.value {
				t.Fatalf("expected invalid %s value %q to be rejected, but it was reflected", tc.header, tc.value)
			}
			if _, err := uuid.Parse(respID); err != nil {
				t.Fatalf("expected fallback UUID, got %q (err=%v)", respID, err)
			}
			if capturedCtxID != respID {
				t.Fatalf("expected context ID %q to match response header %q", capturedCtxID, respID)
			}
		})
	}

	t.Run("max boundary 64 chars accepted", func(t *testing.T) {
		id := strings.Repeat("a", 64)
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set(RequestIDHeader, id)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if got := w.Header().Get(RequestIDHeader); got != id {
			t.Fatalf("expected 64-char valid ID to be preserved, got %q", got)
		}
	})
}
