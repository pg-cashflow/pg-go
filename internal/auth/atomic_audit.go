package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

var (
	// ErrAtomicAuditUnavailable is returned when neither PostgreSQL audit persistence nor
	// the prepared-spool + transactional-receipt fallback can secure a required audit event.
	ErrAtomicAuditUnavailable = errors.New("auth: atomic audit persistence unavailable")
)

// AtomicAuthAudit records a required authentication audit event inside an active
// PostgreSQL transaction, using a savepoint + prepared-spool + transactional-receipt
// fallback when the primary audit insert fails.
type AtomicAuthAudit interface {
	RecordInTx(ctx context.Context, tx pgx.Tx, ev postgres.AuthAuditEvent) error
}

// AuthAuditSpoolPreparer appends and fsyncs a PREPARED audit event to durable storage.
type AuthAuditSpoolPreparer interface {
	Prepare(ev postgres.AuthAuditEvent) (uuid.UUID, error)
}

// AtomicAuditTelemetry records audit write failures, total losses, and readiness transitions.
type AtomicAuditTelemetry interface {
	RecordDBWriteFailure(op string)
	RecordTotalLoss(op string)
}

// DefaultAtomicAuthAudit implements AtomicAuthAudit with PostgreSQL savepoint isolation
// and prepared-spool + transactional-receipt fallback.
type DefaultAtomicAuthAudit struct {
	preparer  AuthAuditSpoolPreparer
	readiness AuthAuditReadiness
	telemetry AtomicAuditTelemetry
}

// NewDefaultAtomicAuthAudit constructs a DefaultAtomicAuthAudit.
func NewDefaultAtomicAuthAudit(preparer AuthAuditSpoolPreparer, readiness AuthAuditReadiness, telemetry AtomicAuditTelemetry) *DefaultAtomicAuthAudit {
	return &DefaultAtomicAuthAudit{
		preparer:  preparer,
		readiness: readiness,
		telemetry: telemetry,
	}
}

// RecordInTx inserts ev into auth_audit_events inside tx using a savepoint.
// If the primary audit insert fails and preparer is configured, it appends a PREPARED
// event to durable storage and inserts a transactional receipt in auth_audit_spool_receipts
// inside tx so both commit or roll back atomically.
func (a *DefaultAtomicAuthAudit) RecordInTx(ctx context.Context, tx pgx.Tx, ev postgres.AuthAuditEvent) error {
	if a == nil || tx == nil {
		return ErrAtomicAuditUnavailable
	}
	if ev.ID == uuid.Nil {
		ev.ID = uuid.New()
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}

	if _, err := tx.Exec(ctx, `SAVEPOINT auth_audit_insert`); err != nil {
		return fmt.Errorf("auth audit savepoint: %w", err)
	}
	if err := postgres.NewAuthAuditRepo(tx).Record(ctx, ev); err == nil {
		_, _ = tx.Exec(ctx, `RELEASE SAVEPOINT auth_audit_insert`)
		if a.readiness != nil {
			a.readiness.MarkHealthy("db")
		}
		return nil
	} else {
		_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT auth_audit_insert`)
		_, _ = tx.Exec(ctx, `RELEASE SAVEPOINT auth_audit_insert`)
		if a.telemetry != nil {
			a.telemetry.RecordDBWriteFailure(ev.EventType)
		}
		slog.Error("security.auth.atomic_audit_db_failed",
			"event", ev.EventType,
			"outcome", ev.Outcome,
			"err", err,
		)

		if a.preparer == nil {
			if a.telemetry != nil {
				a.telemetry.RecordTotalLoss(ev.EventType)
			}
			if a.readiness != nil {
				a.readiness.MarkDegraded("total_audit_loss")
			}
			slog.Error("CRITICAL: security.auth.audit_total_loss",
				"event", ev.EventType,
				"outcome", ev.Outcome,
				"reason", "spool_preparer_nil",
			)
			return fmt.Errorf("%w: %v", ErrAtomicAuditUnavailable, err)
		}

		preparedID, prepErr := a.preparer.Prepare(ev)
		if prepErr != nil {
			if a.telemetry != nil {
				a.telemetry.RecordTotalLoss(ev.EventType)
			}
			if a.readiness != nil {
				a.readiness.MarkDegraded("total_audit_loss")
			}
			slog.Error("CRITICAL: security.auth.audit_total_loss",
				"event", ev.EventType,
				"outcome", ev.Outcome,
				"db_err", err,
				"spool_err", prepErr,
			)
			return fmt.Errorf("%w: spool prepare: %v", ErrAtomicAuditUnavailable, prepErr)
		}

		if recErr := postgres.InsertSpoolReceiptTx(ctx, tx, preparedID, ev.EventType); recErr != nil {
			if a.telemetry != nil {
				a.telemetry.RecordTotalLoss(ev.EventType)
			}
			if a.readiness != nil {
				a.readiness.MarkDegraded("total_audit_loss")
			}
			slog.Error("CRITICAL: security.auth.audit_total_loss",
				"event", ev.EventType,
				"outcome", ev.Outcome,
				"db_err", err,
				"receipt_err", recErr,
			)
			return fmt.Errorf("%w: spool receipt: %v", ErrAtomicAuditUnavailable, recErr)
		}

		if a.readiness != nil {
			a.readiness.MarkHealthy("spool_prepared")
		}
		return nil
	}
}
