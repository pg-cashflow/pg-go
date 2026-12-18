package auth

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type recordingTelemetry struct {
	dbFailures      int
	receiptFailures int
	totalLosses     int
}

func (t *recordingTelemetry) RecordDBWriteFailure(string) { t.dbFailures++ }
func (t *recordingTelemetry) RecordReceiptFailure(string) { t.receiptFailures++ }
func (t *recordingTelemetry) RecordTotalLoss(string)      { t.totalLosses++ }

type mockSpoolPreparer struct {
	id  uuid.UUID
	err error
}

func (p *mockSpoolPreparer) Prepare(ev postgres.AuthAuditEvent) (uuid.UUID, error) {
	if p.err != nil {
		return uuid.Nil, p.err
	}
	if p.id != uuid.Nil {
		return p.id, nil
	}
	return ev.ID, nil
}

type mockAuditTx struct {
	pgx.Tx
	failAuditInsert   bool
	failReceiptInsert bool
}

func (m *mockAuditTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "INSERT INTO auth_audit_events") && m.failAuditInsert {
		return pgconn.CommandTag{}, errors.New("db audit insert failed")
	}
	if strings.Contains(sql, "INSERT INTO auth_audit_spool_receipts") && m.failReceiptInsert {
		return pgconn.CommandTag{}, errors.New("receipt insert failed")
	}
	return pgconn.CommandTag{}, nil
}

func TestDefaultAtomicAuthAudit_ReadinessAndMetricSemantics(t *testing.T) {
	t.Run("F-07D1: readiness recovers only when post-commit callback is invoked", func(t *testing.T) {
		readiness := NewAuditReadinessTracker()
		readiness.MarkDegraded("prior_outage")
		tel := &recordingTelemetry{}
		aa := NewDefaultAtomicAuthAudit(&mockSpoolPreparer{}, readiness, tel)

		onCommit, err := aa.RecordInTx(context.Background(), &mockAuditTx{}, postgres.AuthAuditEvent{
			EventType: "auth.mfa.verify",
			Outcome:   "success",
		})
		if err != nil {
			t.Fatalf("RecordInTx error: %v", err)
		}
		if readiness.Snapshot().Healthy {
			t.Fatal("F-07D1 violation: readiness became healthy BEFORE transaction commit")
		}
		onCommit()
		if !readiness.Snapshot().Healthy {
			t.Fatal("expected readiness to become healthy AFTER post-commit callback")
		}
	})

	t.Run("F-07D3: receipt failure after successful spool prepare increments receiptFailures, NOT totalLosses", func(t *testing.T) {
		readiness := NewAuditReadinessTracker()
		tel := &recordingTelemetry{}
		aa := NewDefaultAtomicAuthAudit(&mockSpoolPreparer{}, readiness, tel)

		tx := &mockAuditTx{failAuditInsert: true, failReceiptInsert: true}
		onCommit, err := aa.RecordInTx(context.Background(), tx, postgres.AuthAuditEvent{
			EventType: "auth.login",
			Outcome:   "success",
		})
		if !errors.Is(err, ErrAtomicAuditUnavailable) {
			t.Fatalf("want ErrAtomicAuditUnavailable, got %v", err)
		}
		if onCommit != nil {
			t.Fatal("expected nil onCommit on failure")
		}
		if tel.dbFailures != 1 {
			t.Fatalf("expected dbFailures=1, got %d", tel.dbFailures)
		}
		if tel.receiptFailures != 1 {
			t.Fatalf("expected receiptFailures=1, got %d", tel.receiptFailures)
		}
		if tel.totalLosses != 0 {
			t.Fatalf("F-07D3 violation: expected totalLosses=0 when spool prepare succeeded, got %d", tel.totalLosses)
		}
		if !readiness.Snapshot().Healthy {
			t.Fatal("expected readiness not to be marked total_audit_loss when spool prepare succeeded")
		}
	})

	t.Run("both DB audit and spool prepare failing increments totalLosses and marks degraded", func(t *testing.T) {
		readiness := NewAuditReadinessTracker()
		tel := &recordingTelemetry{}
		aa := NewDefaultAtomicAuthAudit(&mockSpoolPreparer{err: errors.New("disk full")}, readiness, tel)

		tx := &mockAuditTx{failAuditInsert: true}
		_, err := aa.RecordInTx(context.Background(), tx, postgres.AuthAuditEvent{
			EventType: "auth.login",
			Outcome:   "success",
		})
		if !errors.Is(err, ErrAtomicAuditUnavailable) {
			t.Fatalf("want ErrAtomicAuditUnavailable, got %v", err)
		}
		if tel.totalLosses != 1 {
			t.Fatalf("expected totalLosses=1, got %d", tel.totalLosses)
		}
		if readiness.Snapshot().Healthy {
			t.Fatal("expected readiness to be degraded on total audit loss")
		}
	})
}
