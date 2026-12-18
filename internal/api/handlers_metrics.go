package api

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/gin-gonic/gin"
	"github.com/pg-cashflow/pg-go/internal/auth"
)

var (
	metricsTokenWarnOnce      sync.Once
	authAuditWriteFailures    atomic.Uint64
	authAuditRepoMissing      atomic.Uint64
	authAuditDeliveryRetries  atomic.Uint64
	authAuditDeliveryRecover  atomic.Uint64
	authAuditReceiptFailures  atomic.Uint64
	authAuditTotalLoss        atomic.Uint64
	authAuditEventsMu         sync.Mutex
	authAuditEventsByTypeOutc = make(map[string]uint64)
)

// RecordAuthAuditWriteFailure increments the counter for failed auth audit writes.
func RecordAuthAuditWriteFailure() {
	authAuditWriteFailures.Add(1)
}

// RecordAuthAuditRepoMissing increments the counter when the AuthAudit repository is nil.
func RecordAuthAuditRepoMissing() {
	authAuditRepoMissing.Add(1)
}

// RecordAuthAuditDeliveryRetry increments the counter when a buffered audit event is retried.
func RecordAuthAuditDeliveryRetry() {
	authAuditDeliveryRetries.Add(1)
}

// RecordAuthAuditDeliveryRecovered increments the counter when a buffered audit event is recovered.
func RecordAuthAuditDeliveryRecovered() {
	authAuditDeliveryRecover.Add(1)
}

// RecordAuthAuditTotalLoss increments the counter when both PostgreSQL and the durable audit spool fail.
func RecordAuthAuditTotalLoss() {
	authAuditTotalLoss.Add(1)
}

// RecordAuthAuditReceiptFailure increments the counter when spool preparation succeeded but transactional receipt insertion failed.
func RecordAuthAuditReceiptFailure() {
	authAuditReceiptFailures.Add(1)
}

type apiAtomicAuditTelemetry struct{}

// NewAtomicAuditTelemetry returns an auth.AtomicAuditTelemetry backed by the API metrics counters.
func NewAtomicAuditTelemetry() auth.AtomicAuditTelemetry {
	return apiAtomicAuditTelemetry{}
}

func (apiAtomicAuditTelemetry) RecordDBWriteFailure(_ string) {
	RecordAuthAuditWriteFailure()
}

func (apiAtomicAuditTelemetry) RecordReceiptFailure(_ string) {
	RecordAuthAuditReceiptFailure()
}

func (apiAtomicAuditTelemetry) RecordTotalLoss(_ string) {
	RecordAuthAuditTotalLoss()
}

// RecordAuthAuditEvent increments the low-cardinality counter for committed auth audit events.
func RecordAuthAuditEvent(eventType, outcome string) {
	if eventType == "" {
		eventType = "unknown"
	}
	if outcome == "" {
		outcome = "unknown"
	}
	key := eventType + "|" + outcome
	authAuditEventsMu.Lock()
	authAuditEventsByTypeOutc[key]++
	authAuditEventsMu.Unlock()
}

func slogMetricsTokenOnce() {
	metricsTokenWarnOnce.Do(func() {
		slog.Warn("METRICS_TOKEN is ignored; set METRICS_SECRET and send X-Metrics-Token")
	})
}

// MetricsResponse holds operational database, runtime, and performance telemetry.
type MetricsResponse struct {
	Status                     string                           `json:"status"`
	Runtime                    RuntimeMetrics                   `json:"runtime"`
	Database                   DatabaseMetrics                  `json:"database"`
	QueryPerf                  QueryPerfSummary                 `json:"query_performance"`
	Outbox                     *OutboxMetrics                   `json:"outbox,omitempty"`
	AuthAuditWriteFailures     uint64                           `json:"auth_audit_write_failures_total"`
	AuthAuditRepoMissing       uint64                           `json:"auth_audit_repository_missing_total"`
	AuthAuditDeliveryRetries   uint64                           `json:"auth_audit_delivery_retries_total"`
	AuthAuditDeliveryRecovered uint64                           `json:"auth_audit_delivery_recovered_total"`
	AuthAuditReceiptFailures   uint64                           `json:"auth_audit_receipt_failures_total"`
	AuthAuditTotalLoss         uint64                           `json:"auth_audit_total_loss_total"`
	AuthAuditReadiness         *auth.AuthAuditReadinessSnapshot `json:"auth_audit_readiness,omitempty"`
}

type OutboxMetrics struct {
	PendingCount        int64   `json:"pending_count"`
	DeadLetterCount     int64   `json:"dead_letter_count"`
	RetryingCount       int64   `json:"retrying_count"`
	OldestPendingAgeSec float64 `json:"oldest_pending_age_sec"`
}

type RuntimeMetrics struct {
	NumGoroutine int    `json:"num_goroutines"`
	AllocBytes   uint64 `json:"alloc_bytes"`
	TotalAlloc   uint64 `json:"total_alloc_bytes"`
	SysBytes     uint64 `json:"sys_bytes"`
	NumGC        uint32 `json:"num_gc"`
	GoVersion    string `json:"go_version"`
}

type DatabaseMetrics struct {
	TotalConns    int32 `json:"total_conns"`
	AcquiredConns int32 `json:"acquired_conns"`
	IdleConns     int32 `json:"idle_conns"`
	MaxConns      int32 `json:"max_conns"`
}

type QueryPerfSummary struct {
	TotalQueries  uint64  `json:"total_queries"`
	SlowQueries   uint64  `json:"slow_queries"`
	ErrorQueries  uint64  `json:"error_queries"`
	AvgDurationMs float64 `json:"avg_duration_ms"`
	P50DurationMs float64 `json:"p50_duration_ms"`
	P95DurationMs float64 `json:"p95_duration_ms"`
	P99DurationMs float64 `json:"p99_duration_ms"`
	MaxDurationMs float64 `json:"max_duration_ms"`
}

// Metrics handles GET /metrics and GET /api/metrics.
// Supports application/json format or Prometheus text format based on Accept header.
func (h *Handlers) Metrics(c *gin.Context) {
	// REQ-SEC-003b: metricsAuth is the only authentication gate.
	if tok := strings.TrimSpace(os.Getenv("METRICS_TOKEN")); tok != "" {
		slogMetricsTokenOnce()
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	rtMetrics := RuntimeMetrics{
		NumGoroutine: runtime.NumGoroutine(),
		AllocBytes:   m.Alloc,
		TotalAlloc:   m.TotalAlloc,
		SysBytes:     m.Sys,
		NumGC:        m.NumGC,
		GoVersion:    runtime.Version(),
	}

	var dbMetrics DatabaseMetrics
	if h.Pool != nil {
		stat := h.Pool.Stat()
		dbMetrics = DatabaseMetrics{
			TotalConns:    stat.TotalConns(),
			AcquiredConns: stat.AcquiredConns(),
			IdleConns:     stat.IdleConns(),
			MaxConns:      stat.MaxConns(),
		}
	}

	var perfSummary QueryPerfSummary
	if h.DBCluster != nil {
		stats := h.DBCluster.Stats()
		perfSummary = QueryPerfSummary{
			TotalQueries:  stats.QueryPerf.TotalQueries,
			SlowQueries:   stats.QueryPerf.SlowQueries,
			ErrorQueries:  stats.QueryPerf.ErrorQueries,
			AvgDurationMs: float64(stats.QueryPerf.AvgDuration.Microseconds()) / 1000.0,
			P50DurationMs: float64(stats.QueryPerf.P50Duration.Microseconds()) / 1000.0,
			P95DurationMs: float64(stats.QueryPerf.P95Duration.Microseconds()) / 1000.0,
			P99DurationMs: float64(stats.QueryPerf.P99Duration.Microseconds()) / 1000.0,
			MaxDurationMs: float64(stats.QueryPerf.MaxDuration.Microseconds()) / 1000.0,
		}
	}

	var outboxMetrics *OutboxMetrics
	if h.LedgerOutboxRepo != nil {
		stats, err := h.LedgerOutboxRepo.GetOutboxQueueStats(c.Request.Context())
		if err == nil {
			outboxMetrics = &OutboxMetrics{
				PendingCount:        stats.PendingCount,
				DeadLetterCount:     stats.DeadLetterCount,
				RetryingCount:       stats.RetryingCount,
				OldestPendingAgeSec: stats.OldestPendingAgeSec,
			}
		}
	}

	// Prometheus text format support
	accept := c.GetHeader("Accept")
	format := c.Query("format")
	if strings.Contains(accept, "text/plain") || format == "prometheus" {
		promOutput := fmt.Sprintf(`# HELP go_goroutines Number of active goroutines.
# TYPE go_goroutines gauge
go_goroutines %d

# HELP go_memstats_alloc_bytes Number of bytes allocated and still in use.
# TYPE go_memstats_alloc_bytes gauge
go_memstats_alloc_bytes %d

# HELP pg_pool_total_connections Total connections in pgx pool.
# TYPE pg_pool_total_connections gauge
pg_pool_total_connections %d

# HELP pg_pool_idle_connections Idle connections in pgx pool.
# TYPE pg_pool_idle_connections gauge
pg_pool_idle_connections %d

# HELP pg_pool_acquired_connections In-use connections in pgx pool.
# TYPE pg_pool_acquired_connections gauge
pg_pool_acquired_connections %d

# HELP pg_queries_total Total executed database queries.
# TYPE pg_queries_total counter
pg_queries_total %d

# HELP pg_queries_slow_total Total queries exceeding slow query threshold.
# TYPE pg_queries_slow_total counter
pg_queries_slow_total %d

# HELP pg_query_duration_p50_ms 50th percentile query latency in milliseconds.
# TYPE pg_query_duration_p50_ms gauge
pg_query_duration_p50_ms %.3f

# HELP pg_query_duration_p95_ms 95th percentile query latency in milliseconds.
# TYPE pg_query_duration_p95_ms gauge
pg_query_duration_p95_ms %.3f

# HELP pg_query_duration_p99_ms 99th percentile query latency in milliseconds.
# TYPE pg_query_duration_p99_ms gauge
pg_query_duration_p99_ms %.3f

# HELP auth_audit_write_failures_total Total failed authentication audit log writes.
# HELP auth_audit_write_failures_total Total failed authentication audit writes (reason=write_failed).
# TYPE auth_audit_write_failures_total counter
auth_audit_write_failures_total{reason="write_failed"} %d

# HELP auth_audit_repository_missing_total Total authentication audit attempts where AuthAudit repository was nil.
# TYPE auth_audit_repository_missing_total counter
auth_audit_repository_missing_total %d

# HELP auth_audit_delivery_retries_total Total durable audit outbox delivery retry attempts.
# TYPE auth_audit_delivery_retries_total counter
auth_audit_delivery_retries_total %d

# HELP auth_audit_delivery_recovered_total Total durable audit outbox events successfully recovered.
# TYPE auth_audit_delivery_recovered_total counter
auth_audit_delivery_recovered_total %d

# HELP auth_audit_total_loss_total Total authentication audit events lost when both database and durable spool failed.
# TYPE auth_audit_total_loss_total counter
auth_audit_total_loss_total %d

# HELP auth_audit_receipt_failures_total Total transactional spool receipt insertion failures after successful spool prepare.
# TYPE auth_audit_receipt_failures_total counter
auth_audit_receipt_failures_total %d
`,
			rtMetrics.NumGoroutine,
			rtMetrics.AllocBytes,
			dbMetrics.TotalConns,
			dbMetrics.IdleConns,
			dbMetrics.AcquiredConns,
			perfSummary.TotalQueries,
			perfSummary.SlowQueries,
			perfSummary.P50DurationMs,
			perfSummary.P95DurationMs,
			perfSummary.P99DurationMs,
			authAuditWriteFailures.Load(),
			authAuditRepoMissing.Load(),
			authAuditDeliveryRetries.Load(),
			authAuditDeliveryRecover.Load(),
			authAuditTotalLoss.Load(),
			authAuditReceiptFailures.Load(),
		)

		if outboxMetrics != nil {
			promOutput += fmt.Sprintf(`
# HELP ledger_outbox_pending_events Current number of pending ledger outbox events.
# TYPE ledger_outbox_pending_events gauge
ledger_outbox_pending_events %d

# HELP ledger_outbox_dead_letter_events Total events in permanent failure / dead letter state.
# TYPE ledger_outbox_dead_letter_events gauge
ledger_outbox_dead_letter_events %d

# HELP ledger_outbox_retrying_events Events currently retrying with attempt_count > 0.
# TYPE ledger_outbox_retrying_events gauge
ledger_outbox_retrying_events %d

# HELP ledger_outbox_oldest_age_seconds Age of the oldest pending ledger outbox event in seconds.
# TYPE ledger_outbox_oldest_age_seconds gauge
ledger_outbox_oldest_age_seconds %.3f
`,
				outboxMetrics.PendingCount,
				outboxMetrics.DeadLetterCount,
				outboxMetrics.RetryingCount,
				outboxMetrics.OldestPendingAgeSec,
			)
		}

		if h.AuthAuditReadiness != nil {
			snap := h.AuthAuditReadiness.Snapshot()
			readyVal := 0
			if snap.Healthy {
				readyVal = 1
			}
			var lastSuccessSec float64
			if snap.LastSuccess != nil {
				lastSuccessSec = float64(snap.LastSuccess.UnixNano()) / 1e9
			}
			var recoveries uint64
			if tr, ok := h.AuthAuditReadiness.(*auth.AuditReadinessTracker); ok {
				recoveries = tr.Recoveries()
			}
			promOutput += fmt.Sprintf(`
# HELP auth_audit_readiness Current auth audit persistence readiness (1=healthy, 0=degraded).
# TYPE auth_audit_readiness gauge
auth_audit_readiness %d

# HELP auth_audit_last_success_timestamp_seconds Unix timestamp of the last confirmed durable auth audit write.
# TYPE auth_audit_last_success_timestamp_seconds gauge
auth_audit_last_success_timestamp_seconds %.3f

# HELP auth_audit_recoveries_total Total transitions from degraded to healthy auth audit readiness.
# TYPE auth_audit_recoveries_total counter
auth_audit_recoveries_total %d
`,
				readyVal,
				lastSuccessSec,
				recoveries,
			)
		}

		c.Data(http.StatusOK, "text/plain; version=0.0.4; charset=utf-8", []byte(promOutput))
		return
	}

	var readinessSnap *auth.AuthAuditReadinessSnapshot
	if h.AuthAuditReadiness != nil {
		s := h.AuthAuditReadiness.Snapshot()
		readinessSnap = &s
	}

	c.JSON(http.StatusOK, MetricsResponse{
		Status:                     "ok",
		Runtime:                    rtMetrics,
		Database:                   dbMetrics,
		QueryPerf:                  perfSummary,
		Outbox:                     outboxMetrics,
		AuthAuditWriteFailures:     authAuditWriteFailures.Load(),
		AuthAuditRepoMissing:       authAuditRepoMissing.Load(),
		AuthAuditDeliveryRetries:   authAuditDeliveryRetries.Load(),
		AuthAuditDeliveryRecovered: authAuditDeliveryRecover.Load(),
		AuthAuditReceiptFailures:   authAuditReceiptFailures.Load(),
		AuthAuditTotalLoss:         authAuditTotalLoss.Load(),
		AuthAuditReadiness:         readinessSnap,
	})
}
