package jobs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/pg-cashflow/pg-go/internal/domain"
)

type fakeMissingRefAlertStore struct {
	summary    domain.MissingRefundRefSummary
	summaryErr error
	claim      domain.AlertIncidentClaim
	claimErr   error
	resolved     bool
	resolveErr   error
	releaseCalls int

	gotClaimSev  string
	resolveCalls int
	claimCalls   int
}

func (f *fakeMissingRefAlertStore) SummarizeMissingRefundRefStale(context.Context, time.Time) (domain.MissingRefundRefSummary, error) {
	return f.summary, f.summaryErr
}
func (f *fakeMissingRefAlertStore) ClaimIncidentNotification(_ context.Context, _ string, severity string, _ int, _ *time.Time, _ time.Time, _ time.Duration) (domain.AlertIncidentClaim, error) {
	f.claimCalls++
	f.gotClaimSev = severity
	return f.claim, f.claimErr
}
func (f *fakeMissingRefAlertStore) ReleaseFailedNotificationClaim(context.Context, string, domain.AlertIncidentClaim) error {
	f.releaseCalls++
	return nil
}
func (f *fakeMissingRefAlertStore) ResolveIncident(context.Context, string, time.Time) (bool, error) {
	f.resolveCalls++
	return f.resolved, f.resolveErr
}

type fakeRef01Alerter struct {
	calls  int
	reason string
	err    error
}

func (f *fakeRef01Alerter) NotifyRefundStuck(_ context.Context, _, _ string, _ int64, reason string, _ time.Duration) error {
	f.calls++
	f.reason = reason
	return f.err
}

func TestREF01_ObserveMissingRefundRefIncident(t *testing.T) {
	now := time.Now().UTC()
	oldestWarn := now.Add(-10 * time.Hour)
	oldestCrit := now.Add(-80 * time.Hour)

	t.Run("first detection logs single summary and sends alert when claim permits", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		store := &fakeMissingRefAlertStore{
			summary: domain.MissingRefundRefSummary{
				Count: 4, OldestAffectedAt: &oldestCrit, Initiated: 1, Pending: 1, OnHold: 1, NeedsReview: 1,
			},
			claim: domain.AlertIncidentClaim{ShouldNotify: true, Reason: "opened", Status: domain.OperationalAlertStatusOpen, Severity: domain.OperationalAlertSeverityCritical},
		}
		alerter := &fakeRef01Alerter{}
		job := &CashfreePollJob{MissingRefAlerts: store, RefundAlerter: alerter}

		if err := job.observeMissingRefundRefIncident(context.Background(), now, CashfreeRefundPollStale, log); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if store.gotClaimSev != domain.OperationalAlertSeverityCritical {
			t.Fatalf("expected CRITICAL severity for 80h age, got %s", store.gotClaimSev)
		}
		if alerter.calls != 1 {
			t.Fatalf("expected exactly 1 alert, got %d", alerter.calls)
		}
		out := buf.String()
		for _, want := range []string{"affected_count=4", "severity=CRITICAL", "initiated=1", "pending=1", "on_hold=1", "needs_review=1"} {
			if !strings.Contains(out, want) {
				t.Fatalf("expected summary log to contain %q, got: %s", want, out)
			}
		}
	})

	t.Run("suppressed claim logs summary without sending duplicate alert", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		store := &fakeMissingRefAlertStore{
			summary: domain.MissingRefundRefSummary{Count: 2, OldestAffectedAt: &oldestWarn, NeedsReview: 2},
			claim:   domain.AlertIncidentClaim{ShouldNotify: false, Reason: "suppressed", Status: domain.OperationalAlertStatusOpen, Severity: domain.OperationalAlertSeverityWarn},
		}
		alerter := &fakeRef01Alerter{}
		job := &CashfreePollJob{MissingRefAlerts: store, RefundAlerter: alerter}

		if err := job.observeMissingRefundRefIncident(context.Background(), now, CashfreeRefundPollStale, log); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if store.gotClaimSev != domain.OperationalAlertSeverityWarn {
			t.Fatalf("expected WARN severity for 10h age, got %s", store.gotClaimSev)
		}
		if alerter.calls != 0 {
			t.Fatalf("expected 0 alerts while suppressed, got %d", alerter.calls)
		}
	})

	t.Run("zero affected count resolves incident", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		store := &fakeMissingRefAlertStore{summary: domain.MissingRefundRefSummary{Count: 0}, resolved: true}
		alerter := &fakeRef01Alerter{}
		job := &CashfreePollJob{MissingRefAlerts: store, RefundAlerter: alerter}

		if err := job.observeMissingRefundRefIncident(context.Background(), now, CashfreeRefundPollStale, log); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if store.resolveCalls != 1 {
			t.Fatalf("expected 1 ResolveIncident call, got %d", store.resolveCalls)
		}
		if store.claimCalls != 0 || alerter.calls != 0 {
			t.Fatalf("expected no claim/alert on count=0, got claim=%d alert=%d", store.claimCalls, alerter.calls)
		}
	})

	t.Run("summary query error never resolves incident", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		store := &fakeMissingRefAlertStore{summaryErr: errors.New("db temporarily unavailable")}
		alerter := &fakeRef01Alerter{}
		job := &CashfreePollJob{MissingRefAlerts: store, RefundAlerter: alerter}

		err := job.observeMissingRefundRefIncident(context.Background(), now, CashfreeRefundPollStale, log)
		if err == nil {
			t.Fatalf("expected error from summary query failure")
		}
		if store.resolveCalls != 0 {
			t.Fatalf("DB outage must never trigger ResolveIncident, got %d calls", store.resolveCalls)
		}
	})

	t.Run("nil alerter skips claim so cooldown is not burned", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		store := &fakeMissingRefAlertStore{
			summary: domain.MissingRefundRefSummary{Count: 1, OldestAffectedAt: &oldestWarn, Initiated: 1},
		}
		job := &CashfreePollJob{MissingRefAlerts: store, RefundAlerter: nil}

		if err := job.observeMissingRefundRefIncident(context.Background(), now, CashfreeRefundPollStale, log); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if store.claimCalls != 0 {
			t.Fatalf("expected 0 claims when RefundAlerter is nil, got %d", store.claimCalls)
		}
	})

	t.Run("failed alert releases claim so next poll retries", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		store := &fakeMissingRefAlertStore{
			summary: domain.MissingRefundRefSummary{Count: 1, OldestAffectedAt: &oldestCrit, NeedsReview: 1},
			claim:   domain.AlertIncidentClaim{ShouldNotify: true, Reason: "opened", Status: domain.OperationalAlertStatusOpen, Severity: domain.OperationalAlertSeverityCritical},
		}
		alerter := &fakeRef01Alerter{err: errors.New("smtp unavailable")}
		job := &CashfreePollJob{MissingRefAlerts: store, RefundAlerter: alerter}

		if err := job.observeMissingRefundRefIncident(context.Background(), now, CashfreeRefundPollStale, log); err == nil {
			t.Fatalf("expected error on alert dispatch failure")
		}
		if store.releaseCalls != 1 {
			t.Fatalf("expected ReleaseFailedNotificationClaim called once, got %d", store.releaseCalls)
		}
	})
}
