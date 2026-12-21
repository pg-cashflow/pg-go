package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// PaymentCommandRepo manages the payment_commands table for durable gateway network requests.
type PaymentCommandRepo struct {
	db DBTX
}

func NewPaymentCommandRepo(db DBTX) *PaymentCommandRepo {
	return &PaymentCommandRepo{db: db}
}

// InsertPaymentCommandTx inserts a payment command within a database transaction.
func (r *PaymentCommandRepo) InsertPaymentCommandTx(ctx context.Context, tx pgx.Tx, cmd *domain.PaymentCommand) error {
	if cmd.Payload == nil {
		cmd.Payload = json.RawMessage("{}")
	}
	if cmd.MaxAttempts <= 0 {
		cmd.MaxAttempts = domain.DefaultPaymentCommandMaxAttempts
	}
	if cmd.Status == "" {
		cmd.Status = domain.PaymentCommandStatusPending
	}

	var (
		existingID      int64
		existingPayload []byte
		existingCreated time.Time
	)
	err := tx.QueryRow(ctx, `
		SELECT id, payload, created_at FROM payment_commands
		WHERE idempotency_key = $1`, cmd.IdempotencyKey,
	).Scan(&existingID, &existingPayload, &existingCreated)

	if err == nil {
		if !jsonPayloadsMatch(existingPayload, cmd.Payload) {
			return fmt.Errorf("%w: idempotency key '%s' already exists with conflicting payload", domain.ErrIdempotencyConflict, cmd.IdempotencyKey)
		}
		cmd.ID = existingID
		cmd.CreatedAt = existingCreated
		return nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}

	return tx.QueryRow(ctx, `
		INSERT INTO payment_commands (
			command_type, property_id, source_id, payload, idempotency_key, status, max_attempts
		) VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, created_at`,
		cmd.CommandType, cmd.PropertyID, cmd.SourceID, cmd.Payload, cmd.IdempotencyKey, cmd.Status, cmd.MaxAttempts,
	).Scan(&cmd.ID, &cmd.CreatedAt)
}

// HasActiveRefundDispatchCommand reports whether a refund has a pending or processing
// cashfree_refund_dispatch command.
func (r *PaymentCommandRepo) HasActiveRefundDispatchCommand(ctx context.Context, refundID uuid.UUID) (bool, error) {
	var exists bool
	err := r.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM payment_commands
			WHERE command_type = $1
			  AND source_id = $2
			  AND status IN ('pending', 'processing')
		)`, domain.PaymentCommandRefundDispatch, refundID).Scan(&exists)
	return exists, err
}

// ListPendingCommandIDs returns IDs of pending payment commands that are due for execution.
func (r *PaymentCommandRepo) ListPendingCommandIDs(ctx context.Context, limit int) ([]int64, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := r.db.Query(ctx, `
		SELECT id FROM payment_commands
		WHERE status IN ('pending', 'processing')
		  AND next_retry_at <= now()
		  AND (locked_until IS NULL OR locked_until <= now())
		ORDER BY next_retry_at ASC, id ASC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// LockAndClaimCommandTx claims an individual payment command using FOR UPDATE SKIP LOCKED.
func (r *PaymentCommandRepo) LockAndClaimCommandTx(ctx context.Context, tx pgx.Tx, id int64, leaseDuration time.Duration) (*domain.PaymentCommand, error) {
	var cmd domain.PaymentCommand
	var lastError *string
	var lockedUntil *time.Time
	var processedAt *time.Time
	var failedAt *time.Time

	err := tx.QueryRow(ctx, `
		SELECT id, command_type, property_id, source_id, payload, idempotency_key,
		       status, attempt_count, max_attempts, last_error, locked_until, next_retry_at,
		       created_at, processed_at, failed_at, fence_token,
		       requeue_count, last_requeued_at, last_requeued_by, last_requeue_reason,
		       last_reconciled_at, last_reconciled_by, last_reconcile_outcome, last_provider_status
		FROM payment_commands
		WHERE id = $1
		  AND status IN ('pending', 'processing')
		  AND (locked_until IS NULL OR locked_until <= now())
		FOR UPDATE SKIP LOCKED`, id,
	).Scan(
		&cmd.ID, &cmd.CommandType, &cmd.PropertyID, &cmd.SourceID, &cmd.Payload, &cmd.IdempotencyKey,
		&cmd.Status, &cmd.AttemptCount, &cmd.MaxAttempts, &lastError, &lockedUntil, &cmd.NextRetryAt,
		&cmd.CreatedAt, &processedAt, &failedAt, &cmd.FenceToken,
		&cmd.RequeueCount, &cmd.LastRequeuedAt, &cmd.LastRequeuedBy, &cmd.LastRequeueReason,
		&cmd.LastReconciledAt, &cmd.LastReconciledBy, &cmd.LastReconcileOutcome, &cmd.LastProviderStatus,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil // Locked by concurrent worker or already processed
		}
		return nil, err
	}

	cmd.AttemptCount++
	leaseEnd := time.Now().UTC().Add(leaseDuration)
	var newFenceToken int64
	err = tx.QueryRow(ctx, `
		UPDATE payment_commands
		SET status = 'processing',
		    locked_until = $2,
		    attempt_count = $3,
		    fence_token = fence_token + 1
		WHERE id = $1
		RETURNING fence_token`, cmd.ID, leaseEnd, cmd.AttemptCount).Scan(&newFenceToken)
	if err != nil {
		return nil, fmt.Errorf("claim payment command %d: %w", cmd.ID, err)
	}

	cmd.Status = domain.PaymentCommandStatusProcessing
	cmd.LockedUntil = &leaseEnd
	cmd.FenceToken = newFenceToken
	cmd.LastError = lastError
	cmd.ProcessedAt = processedAt
	cmd.FailedAt = failedAt
	return &cmd, nil
}

// MarkCompletedTx marks a payment command as completed inside the transaction, enforcing worker lease fencing.
func (r *PaymentCommandRepo) MarkCompletedTx(ctx context.Context, tx pgx.Tx, id int64, fenceToken int64) error {
	tag, err := tx.Exec(ctx, `
		UPDATE payment_commands
		SET status = 'completed',
		    processed_at = now(),
		    locked_until = NULL
		WHERE id = $1
		  AND fence_token = $2
		  AND status = 'processing'
		  AND locked_until > now()`, id, fenceToken)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrPaymentCommandLeaseLost
	}
	return nil
}

// RenewLeaseCommandTx extends the lease for long-running calls under lease fencing.
func (r *PaymentCommandRepo) RenewLeaseCommandTx(ctx context.Context, tx pgx.Tx, id int64, fenceToken int64, extension time.Duration) error {
	tag, err := tx.Exec(ctx, `
		UPDATE payment_commands
		SET locked_until = now() + $3::interval
		WHERE id = $1
		  AND fence_token = $2
		  AND status = 'processing'
		  AND locked_until > now()`, id, fenceToken, fmt.Sprintf("%d seconds", int(extension.Seconds())))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrPaymentCommandLeaseLost
	}
	return nil
}

// RecordCommandFailureTx records failure details, schedules next retry, or dead-letters on max attempts or max retry age, enforcing worker lease fencing.
func (r *PaymentCommandRepo) RecordCommandFailureTx(
	ctx context.Context,
	tx pgx.Tx,
	cmd *domain.PaymentCommand,
	errorMsg string,
	retryDelay time.Duration,
) error {
	retryAnchor := cmd.RetryWindowStart()
	if cmd.AttemptCount >= cmd.MaxAttempts || (!retryAnchor.IsZero() && time.Since(retryAnchor) > domain.MaxPaymentCommandRetryAge) {
		reason := "exceeded max attempts"
		if cmd.AttemptCount < cmd.MaxAttempts {
			reason = "exceeded max retry age"
		}
		slog.Error("CRITICAL: payment command dead-lettered - "+reason,
			"command_id", cmd.ID,
			"command_type", cmd.CommandType,
			"source_id", cmd.SourceID,
			"idempotency_key", cmd.IdempotencyKey,
			"attempts", cmd.AttemptCount,
			"created_at", cmd.CreatedAt,
			"last_requeued_at", cmd.LastRequeuedAt,
			"error", errorMsg,
		)
		cmd.Status = domain.PaymentCommandStatusDeadLetter
		tag, err := tx.Exec(ctx, `
			UPDATE payment_commands
			SET status = 'dead_letter',
			    last_error = $2,
			    failed_at = now(),
			    locked_until = NULL
			WHERE id = $1
			  AND fence_token = $3
			  AND status = 'processing'
			  AND locked_until > now()`, cmd.ID, errorMsg, cmd.FenceToken)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrPaymentCommandLeaseLost
		}
		return nil
	}

	cmd.Status = domain.PaymentCommandStatusPending
	nextRetry := time.Now().UTC().Add(retryDelay)
	tag, err := tx.Exec(ctx, `
		UPDATE payment_commands
		SET status = 'pending',
		    last_error = $2,
		    next_retry_at = $3,
		    locked_until = NULL
		WHERE id = $1
		  AND fence_token = $4
		  AND status = 'processing'
		  AND locked_until > now()`, cmd.ID, errorMsg, nextRetry, cmd.FenceToken)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrPaymentCommandLeaseLost
	}
	return nil
}

// RescheduleCommandTx returns a claimed command to 'pending' without consuming retry budget,
// reversing the claim-time attempt_count increment only while the fencing token and lease are still valid.
func (r *PaymentCommandRepo) RescheduleCommandTx(
	ctx context.Context,
	tx pgx.Tx,
	cmd *domain.PaymentCommand,
	retryDelay time.Duration,
) error {
	nextRetry := time.Now().UTC().Add(retryDelay)
	var restoredAttempts int
	err := tx.QueryRow(ctx, `
		UPDATE payment_commands
		SET status = 'pending',
		    attempt_count = GREATEST(attempt_count - 1, 0),
		    next_retry_at = $2,
		    locked_until = NULL
		WHERE id = $1
		  AND fence_token = $3
		  AND status = 'processing'
		  AND locked_until > now()
		RETURNING attempt_count`, cmd.ID, nextRetry, cmd.FenceToken).Scan(&restoredAttempts)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrPaymentCommandLeaseLost
		}
		return err
	}
	cmd.Status = domain.PaymentCommandStatusPending
	cmd.AttemptCount = restoredAttempts
	cmd.LockedUntil = nil
	cmd.NextRetryAt = nextRetry
	return nil
}
