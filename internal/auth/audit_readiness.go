package auth

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// AuthAuditReadinessSnapshot captures the current replica-local audit persistence readiness.
type AuthAuditReadinessSnapshot struct {
	Healthy       bool       `json:"healthy"`
	DegradedAt    *time.Time `json:"degraded_at,omitempty"`
	LastRecovered *time.Time `json:"last_recovered,omitempty"`
	LastSuccess   *time.Time `json:"last_success,omitempty"`
	Reason        string     `json:"reason,omitempty"`
}

// AuthAuditReadiness tracks recoverable runtime audit-persistence health per replica.
type AuthAuditReadiness interface {
	MarkDegraded(reason string)
	MarkHealthy(source string)
	Snapshot() AuthAuditReadinessSnapshot
}

// AuditReadinessTracker is a thread-safe implementation of AuthAuditReadiness.
type AuditReadinessTracker struct {
	mu            sync.RWMutex
	healthy       bool
	degradedAt    *time.Time
	lastRecovered *time.Time
	lastSuccess   *time.Time
	reason        string
	recoveries    atomic.Uint64
}

// NewAuditReadinessTracker creates a new replica-local readiness tracker initialized to healthy.
func NewAuditReadinessTracker() *AuditReadinessTracker {
	return &AuditReadinessTracker{healthy: true}
}

func (t *AuditReadinessTracker) MarkDegraded(reason string) {
	if t == nil {
		return
	}
	now := time.Now().UTC()
	t.mu.Lock()
	wasHealthy := t.healthy
	t.healthy = false
	if wasHealthy || t.degradedAt == nil {
		t.degradedAt = &now
	}
	t.reason = reason
	t.mu.Unlock()
	if wasHealthy {
		slog.Error("CRITICAL: security.auth.audit_readiness_degraded", "reason", reason)
	}
}

func (t *AuditReadinessTracker) MarkHealthy(source string) {
	if t == nil {
		return
	}
	now := time.Now().UTC()
	t.mu.Lock()
	wasDegraded := !t.healthy
	t.healthy = true
	t.lastSuccess = &now
	t.reason = ""
	if wasDegraded {
		t.lastRecovered = &now
	}
	t.mu.Unlock()
	if wasDegraded {
		t.recoveries.Add(1)
		slog.Info("security.auth.audit_readiness_recovered", "source", source)
	}
}

func (t *AuditReadinessTracker) Recoveries() uint64 {
	if t == nil {
		return 0
	}
	return t.recoveries.Load()
}

func (t *AuditReadinessTracker) Snapshot() AuthAuditReadinessSnapshot {
	if t == nil {
		return AuthAuditReadinessSnapshot{Healthy: true}
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	snap := AuthAuditReadinessSnapshot{
		Healthy: t.healthy,
		Reason:  t.reason,
	}
	if t.degradedAt != nil {
		v := *t.degradedAt
		snap.DegradedAt = &v
	}
	if t.lastRecovered != nil {
		v := *t.lastRecovered
		snap.LastRecovered = &v
	}
	if t.lastSuccess != nil {
		v := *t.lastSuccess
		snap.LastSuccess = &v
	}
	return snap
}
