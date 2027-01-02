package domain

import "time"

const (
	OperationalAlertStatusOpen     = "OPEN"
	OperationalAlertStatusResolved = "RESOLVED"

	OperationalAlertSeverityInfo     = "INFO"
	OperationalAlertSeverityWarn     = "WARN"
	OperationalAlertSeverityCritical = "CRITICAL"
)

// MissingRefundRefSummary aggregates stale non-terminal gateway refunds that lack
// a usable merchant refund_reference and are therefore excluded from automated polling.
type MissingRefundRefSummary struct {
	Count            int
	OldestAffectedAt *time.Time
	Initiated        int
	Pending          int
	OnHold           int
	NeedsReview      int
}

// AlertIncidentClaim describes the atomic DB decision for an operational alert incident.
type AlertIncidentClaim struct {
	ShouldNotify             bool
	Reason                   string // opened | reopened | escalated | cooldown_expired | suppressed
	Status                   string
	Severity                 string
	PrevLastNotifiedAt       *time.Time
	PrevNextNotifyAt         *time.Time
	PrevLastNotifiedSeverity *string
}
