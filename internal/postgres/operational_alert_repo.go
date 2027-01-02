package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// OperationalAlertRepo manages durable incident deduplication state in public.operational_alert_incidents.
type OperationalAlertRepo struct {
	pool *pgxpool.Pool
}

// NewOperationalAlertRepo constructs an OperationalAlertRepo backed by pool.
func NewOperationalAlertRepo(pool *pgxpool.Pool) *OperationalAlertRepo {
	return &OperationalAlertRepo{pool: pool}
}

func alertSeverityRank(sev string) int {
	switch strings.ToUpper(strings.TrimSpace(sev)) {
	case domain.OperationalAlertSeverityCritical:
		return 3
	case domain.OperationalAlertSeverityWarn:
		return 2
	case domain.OperationalAlertSeverityInfo:
		return 1
	default:
		return 0
	}
}

// SummarizeMissingRefundRefStale returns a single aggregate snapshot of stale non-terminal
// gateway_refunds rows whose refund_reference is NULL or blank.
func (r *OperationalAlertRepo) SummarizeMissingRefundRefStale(ctx context.Context, olderThan time.Time) (domain.MissingRefundRefSummary, error) {
	var s domain.MissingRefundRefSummary
	err := r.pool.QueryRow(ctx, `
		SELECT
			COUNT(*)::int,
			MIN(created_at),
			COALESCE(SUM(CASE WHEN status = 'initiated' THEN 1 ELSE 0 END), 0)::int,
			COALESCE(SUM(CASE WHEN status = 'pending' THEN 1 ELSE 0 END), 0)::int,
			COALESCE(SUM(CASE WHEN status = 'on_hold' THEN 1 ELSE 0 END), 0)::int,
			COALESCE(SUM(CASE WHEN status = 'needs_review' THEN 1 ELSE 0 END), 0)::int
		FROM gateway_refunds
		WHERE status IN ('initiated', 'pending', 'on_hold', 'needs_review')
			AND created_at < $1
			AND (refund_reference IS NULL OR BTRIM(refund_reference, E' \t\n\r\f\v') = '')`,
		olderThan,
	).Scan(&s.Count, &s.OldestAffectedAt, &s.Initiated, &s.Pending, &s.OnHold, &s.NeedsReview)
	if err != nil {
		return domain.MissingRefundRefSummary{}, fmt.Errorf("summarize missing refund_reference stale refunds: %w", err)
	}
	return s, nil
}

// ClaimIncidentNotification atomically opens/reopens/updates an operational alert incident
// and decides whether the caller holds the right to emit a notification.
func (r *OperationalAlertRepo) ClaimIncidentNotification(
	ctx context.Context,
	incidentKey string,
	severity string,
	affectedCount int,
	oldestAffectedAt *time.Time,
	now time.Time,
	cooldown time.Duration,
) (domain.AlertIncidentClaim, error) {
	incidentKey = strings.TrimSpace(incidentKey)
	severity = strings.ToUpper(strings.TrimSpace(severity))
	if incidentKey == "" {
		return domain.AlertIncidentClaim{}, errors.New("claim incident notification: incident_key is required")
	}
	if alertSeverityRank(severity) == 0 {
		return domain.AlertIncidentClaim{}, fmt.Errorf("claim incident notification: invalid severity %q", severity)
	}
	if affectedCount <= 0 {
		return domain.AlertIncidentClaim{}, errors.New("claim incident notification: affected_count must be > 0")
	}
	if cooldown <= 0 {
		cooldown = 6 * time.Hour
	}
	nextNotify := now.Add(cooldown)

	var claim domain.AlertIncidentClaim
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return domain.AlertIncidentClaim{}, fmt.Errorf("claim incident begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Ensure a row exists without overwriting an existing incident.
	_, err = tx.Exec(ctx, `
		INSERT INTO public.operational_alert_incidents (
			incident_key, status, severity, first_seen_at, last_seen_at,
			affected_count, oldest_affected_at, last_notified_at, next_notify_at,
			last_notified_severity, resolved_at, updated_at
		) VALUES ($1, 'RESOLVED', $2, $3, $3, 0, NULL, NULL, NULL, NULL, $3, $3)
		ON CONFLICT (incident_key) DO NOTHING`,
		incidentKey, severity, now,
	)
	if err != nil {
		return domain.AlertIncidentClaim{}, fmt.Errorf("claim incident ensure row: %w", err)
	}

	var (
		curStatus       string
		curLastNotified *time.Time
		curNextNotify   *time.Time
		curLastSev      *string
	)
	err = tx.QueryRow(ctx, `
		SELECT status, last_notified_at, next_notify_at, last_notified_severity
		FROM public.operational_alert_incidents
		WHERE incident_key = $1
		FOR UPDATE`,
		incidentKey,
	).Scan(&curStatus, &curLastNotified, &curNextNotify, &curLastSev)
	if err != nil {
		return domain.AlertIncidentClaim{}, fmt.Errorf("claim incident lock row: %w", err)
	}

	shouldNotify := false
	reason := "suppressed"
	prevRank := 0
	if curLastSev != nil {
		prevRank = alertSeverityRank(*curLastSev)
	}

	switch {
	case curStatus != domain.OperationalAlertStatusOpen:
		shouldNotify = true
		if curLastNotified == nil {
			reason = "opened"
		} else {
			reason = "reopened"
		}
	case alertSeverityRank(severity) > prevRank:
		shouldNotify = true
		reason = "escalated"
	case curNextNotify == nil || !now.Before(*curNextNotify):
		shouldNotify = true
		reason = "cooldown_expired"
	}

	if shouldNotify {
		var firstSeenExpr string
		if curStatus != domain.OperationalAlertStatusOpen {
			firstSeenExpr = "$3"
		} else {
			firstSeenExpr = "first_seen_at"
		}
		_, err = tx.Exec(ctx, `
			UPDATE public.operational_alert_incidents
			SET status = 'OPEN',
				severity = $2,
				first_seen_at = `+firstSeenExpr+`,
				last_seen_at = $3,
				affected_count = $4,
				oldest_affected_at = $5,
				last_notified_at = $3,
				next_notify_at = $6,
				last_notified_severity = $2,
				resolved_at = NULL,
				updated_at = NOW()
			WHERE incident_key = $1`,
			incidentKey, severity, now, affectedCount, oldestAffectedAt, nextNotify,
		)
	} else {
		_, err = tx.Exec(ctx, `
			UPDATE public.operational_alert_incidents
			SET severity = $2,
				last_seen_at = $3,
				affected_count = $4,
				oldest_affected_at = $5,
				updated_at = NOW()
			WHERE incident_key = $1`,
			incidentKey, severity, now, affectedCount, oldestAffectedAt,
		)
	}
	if err != nil {
		return domain.AlertIncidentClaim{}, fmt.Errorf("claim incident update row: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.AlertIncidentClaim{}, fmt.Errorf("claim incident commit: %w", err)
	}

	claim = domain.AlertIncidentClaim{
		ShouldNotify:             shouldNotify,
		Reason:                   reason,
		Status:                   domain.OperationalAlertStatusOpen,
		Severity:                 severity,
		PrevLastNotifiedAt:       curLastNotified,
		PrevNextNotifyAt:         curNextNotify,
		PrevLastNotifiedSeverity: curLastSev,
	}
	return claim, nil
}

// ReleaseFailedNotificationClaim restores the prior notification timestamps and severity
// when external alert dispatch fails, preventing a transient mailer/SMS outage from
// silently burning the full cooldown window.
func (r *OperationalAlertRepo) ReleaseFailedNotificationClaim(ctx context.Context, incidentKey string, claim domain.AlertIncidentClaim) error {
	incidentKey = strings.TrimSpace(incidentKey)
	if incidentKey == "" || !claim.ShouldNotify {
		return nil
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE public.operational_alert_incidents
		SET last_notified_at = $2,
			next_notify_at = $3,
			last_notified_severity = $4,
			updated_at = NOW()
		WHERE incident_key = $1 AND status = 'OPEN'`,
		incidentKey, claim.PrevLastNotifiedAt, claim.PrevNextNotifyAt, claim.PrevLastNotifiedSeverity,
	)
	if err != nil {
		return fmt.Errorf("release failed notification claim: %w", err)
	}
	return nil
}

// ResolveIncident marks an OPEN operational alert incident RESOLVED after a successful
// complete query confirms zero affected rows.
func (r *OperationalAlertRepo) ResolveIncident(ctx context.Context, incidentKey string, now time.Time) (bool, error) {
	incidentKey = strings.TrimSpace(incidentKey)
	if incidentKey == "" {
		return false, errors.New("resolve incident: incident_key is required")
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE public.operational_alert_incidents
		SET status = 'RESOLVED',
			last_seen_at = $2,
			affected_count = 0,
			oldest_affected_at = NULL,
			resolved_at = $2,
			updated_at = NOW()
		WHERE incident_key = $1 AND status = 'OPEN'`,
		incidentKey, now,
	)
	if err != nil {
		return false, fmt.Errorf("resolve incident: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
