package api

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/sync/singleflight"
)

// WorkerStatus captures the last-known health of a background worker.
type WorkerStatus struct {
	Healthy       bool       `json:"healthy"`
	LastRunAt     *time.Time `json:"last_run_at,omitempty"`
	LastSuccessAt *time.Time `json:"last_success_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
}

// WorkerHealthReporter exposes background worker health separately from HTTP readiness.
type WorkerHealthReporter interface {
	Snapshot() map[string]WorkerStatus
}

func registerPublicRoutes(r *gin.Engine, d Deps, h *Handlers, healthHandler gin.HandlerFunc) {
	r.GET("/healthz", healthHandler)
	r.GET("/metrics", metricsAuthForEnv(d.AppEnv, d.MetricsSecret), h.Metrics)
	r.GET("/p/:token", h.IPRateLimit(60.0/60, 30), h.PaymentPage)
	r.POST("/webhooks/cashfree", h.CashfreeWebhook)
	r.POST("/webhooks/cashfree/payouts", h.CashfreePayoutWebhook)
	r.POST("/webhooks/cashfree/settlements", h.CashfreeSettlementWebhook)
	r.POST("/webhooks/cashfree/kyc", h.CashfreeKYCWebhook)
}

func healthHandler(d Deps) gin.HandlerFunc {
	const dbPingCacheTTL = 2 * time.Second
	var (
		mu         sync.Mutex
		lastPingAt time.Time
		lastErr    error
		sf         singleflight.Group
	)
	pingFn := d.DBPinger
	if pingFn == nil {
		pool := d.AppPool
		if pool == nil {
			pool = d.Pool
		}
		if pool != nil {
			pingFn = pool.Ping
		}
	}

	return func(c *gin.Context) {
		if (d.AppEnv == "production" || d.AppEnv == "staging") && (d.AuthAudit == nil || d.AuthAuditOutbox == nil || d.AuthAuditReadiness == nil) {
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"status": "degraded",
				"checks": gin.H{"auth_audit": "unavailable"},
			})
			return
		}
		if d.AuthAuditReadiness != nil && !d.AuthAuditReadiness.Snapshot().Healthy {
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"status": "degraded",
				"checks": gin.H{"auth_audit": "unavailable"},
			})
			return
		}
		if pingFn != nil {
			mu.Lock()
			fresh := !lastPingAt.IsZero() && time.Since(lastPingAt) < dbPingCacheTTL
			err := lastErr
			mu.Unlock()

			if !fresh {
				_, sfErr, _ := sf.Do("db_ping", func() (any, error) {
					pingCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					pErr := pingFn(pingCtx)
					mu.Lock()
					lastPingAt = time.Now()
					lastErr = pErr
					mu.Unlock()
					return nil, pErr
				})
				err = sfErr
			}
			if err != nil {
				slog.Error("healthcheck database ping failed", "request_id", RequestIDFromContext(c.Request.Context()), "err", err)
				c.JSON(http.StatusServiceUnavailable, gin.H{
					"status": "degraded",
					"checks": gin.H{"database": "unavailable"},
				})
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

func platformWorkerHealthHandler(reporter WorkerHealthReporter) gin.HandlerFunc {
	return func(c *gin.Context) {
		if reporter == nil {
			c.JSON(http.StatusOK, gin.H{"status": "ok", "workers": map[string]WorkerStatus{}})
			return
		}
		workers := reporter.Snapshot()
		overall := "ok"
		code := http.StatusOK
		for _, st := range workers {
			if !st.Healthy {
				overall = "degraded"
				code = http.StatusServiceUnavailable
				break
			}
		}
		c.JSON(code, gin.H{"status": overall, "workers": workers})
	}
}
