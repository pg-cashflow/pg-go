package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type batchDAuthAuditCapture struct {
	recorded []postgres.AuthAuditEvent
}

func (c *batchDAuthAuditCapture) Record(_ context.Context, ev postgres.AuthAuditEvent) error {
	c.recorded = append(c.recorded, ev)
	return nil
}

func TestHealthHandler_ChecksDatabaseReadiness(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("returns 503 degraded when DB ping fails", func(t *testing.T) {
		var hadDeadline bool
		r := gin.New()
		r.GET("/healthz", healthHandler(Deps{
			DBPinger: func(ctx context.Context) error {
				_, hadDeadline = ctx.Deadline()
				return errors.New("connection refused")
			},
		}))

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))

		if !hadDeadline {
			t.Fatal("expected healthcheck DB ping to use a bounded timeout context")
		}
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 when DB ping fails, got %d: %s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"database":"unavailable"`) {
			t.Fatalf("expected database unavailable check in body, got: %s", w.Body.String())
		}
	})

	t.Run("returns 200 ok when DB ping succeeds", func(t *testing.T) {
		r := gin.New()
		r.GET("/healthz", healthHandler(Deps{
			DBPinger: func(ctx context.Context) error { return nil },
		}))

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 when DB ping succeeds, got %d: %s", w.Code, w.Body.String())
		}
	})

	t.Run("coalesces and caches concurrent burst pings", func(t *testing.T) {
		var calls atomic.Int32
		r := gin.New()
		r.GET("/healthz", healthHandler(Deps{
			DBPinger: func(ctx context.Context) error {
				calls.Add(1)
				time.Sleep(15 * time.Millisecond)
				return nil
			},
		}))

		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				w := httptest.NewRecorder()
				r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
				if w.Code != http.StatusOK {
					t.Errorf("expected 200, got %d", w.Code)
				}
			}()
		}
		wg.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("expected burst of 20 /healthz requests to trigger 1 DB ping, got %d", got)
		}
	})
}

func TestRequestIDCorrelation_LogFormatterAndAuthAudit(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("redactingLogFormatter includes request_id from request context", func(t *testing.T) {
		reqID := uuid.New().String()
		req := httptest.NewRequest(http.MethodGet, "/api/healthz", nil)
		req = req.WithContext(context.WithValue(req.Context(), requestIDCtxKey, reqID))

		line := redactingLogFormatter(gin.LogFormatterParams{
			Request:    req,
			StatusCode: http.StatusOK,
			Method:     http.MethodGet,
			Path:       "/api/healthz",
		})
		if !strings.Contains(line, reqID) {
			t.Fatalf("expected access log line to include request_id %q, got: %q", reqID, line)
		}
	})

	t.Run("recordAuthAudit captures server-generated request_id from context", func(t *testing.T) {
		audit := &batchDAuthAuditCapture{}
		h := &Handlers{
			Deps: Deps{
				AuthAudit: audit,
			},
		}

		r := gin.New()
		r.Use(RequestIDMiddleware())
		r.POST("/auth/test", func(c *gin.Context) {
			h.recordAuthAudit(c, postgres.AuthAuditEvent{
				EventType: "login_attempt",
				Outcome:   "success",
			})
			c.Status(http.StatusOK)
		})

		// Deliberately omit incoming X-Request-ID header so middleware generates one.
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/auth/test", nil))

		genID := w.Header().Get("X-Request-ID")
		if genID == "" {
			t.Fatal("expected RequestIDMiddleware to generate X-Request-ID")
		}
		if len(audit.recorded) != 1 {
			t.Fatalf("expected 1 audit event, got %d", len(audit.recorded))
		}
		if audit.recorded[0].RequestID == nil || audit.recorded[0].RequestID.String() != genID {
			t.Fatalf("expected auth audit RequestID = %s, got %v", genID, audit.recorded[0].RequestID)
		}
	})
}
