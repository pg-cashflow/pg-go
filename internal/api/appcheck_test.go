package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

type stubAppCheckVerifier struct {
	err error
}

func (s *stubAppCheckVerifier) VerifyAppCheckToken(_ context.Context, token string) error {
	if s.err != nil {
		return s.err
	}
	if token != "valid-appcheck-token" {
		return errors.New("invalid app check token")
	}
	return nil
}

func TestRequireAppCheck(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("missing token returns 401 when required", func(t *testing.T) {
		r := gin.New()
		r.Use(RequireAppCheck(&stubAppCheckVerifier{}, true))
		r.GET("/api/ping", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/ping", nil))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %d", w.Code)
		}
	})

	t.Run("invalid or wrong-project token returns 401", func(t *testing.T) {
		r := gin.New()
		r.Use(RequireAppCheck(&stubAppCheckVerifier{}, true))
		r.GET("/api/ping", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

		req := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
		req.Header.Set(AppCheckHeader, "bad-token")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %d", w.Code)
		}
	})

	t.Run("nil verifier fails closed 503 when required", func(t *testing.T) {
		r := gin.New()
		r.Use(RequireAppCheck(nil, true))
		r.GET("/api/ping", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

		req := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
		req.Header.Set(AppCheckHeader, "valid-appcheck-token")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 when verifier nil and required, got %d", w.Code)
		}
	})

	t.Run("valid token passes through", func(t *testing.T) {
		r := gin.New()
		r.Use(RequireAppCheck(&stubAppCheckVerifier{}, true))
		r.GET("/api/ping", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

		req := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
		req.Header.Set(AppCheckHeader, "valid-appcheck-token")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
	})
}
