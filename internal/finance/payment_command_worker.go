package finance

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

// ErrRefundLeaseBusy indicates another operation currently holds the refund operation lease.
// Workers must reschedule the command without consuming retry budget or triggering dead-letter alerts.
var ErrRefundLeaseBusy = errors.New("refund dispatcher: refund lease held by another operation")

// PaymentCommandAlerter alerts operators when a payment command permanently fails.
type PaymentCommandAlerter interface {
	NotifyPaymentCommandDeadLetter(ctx context.Context, cmd *domain.PaymentCommand, failureErr string) error
}

// paymentCommandStore abstracts payment_commands persistence and transaction boundaries for unit testing.
type paymentCommandStore interface {
	ListPendingCommandIDs(ctx context.Context, limit int) ([]int64, error)
	ClaimCommand(ctx context.Context, id int64, leaseDuration time.Duration) (*domain.PaymentCommand, error)
	MarkCompleted(ctx context.Context, id int64, fenceToken int64) error
	Reschedule(ctx context.Context, cmd *domain.PaymentCommand, retryDelay time.Duration) error
	RecordFailure(ctx context.Context, cmd *domain.PaymentCommand, errorMsg string, retryDelay time.Duration) error
}

type postgresPaymentCommandStore struct {
	pool *pgxpool.Pool
	repo *postgres.PaymentCommandRepo
}

func (s *postgresPaymentCommandStore) ListPendingCommandIDs(ctx context.Context, limit int) ([]int64, error) {
	return s.repo.ListPendingCommandIDs(ctx, limit)
}

func (s *postgresPaymentCommandStore) ClaimCommand(ctx context.Context, id int64, leaseDuration time.Duration) (*domain.PaymentCommand, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin payment command tx: %w", err)
	}
	defer tx.Rollback(ctx)

	cmd, err := s.repo.LockAndClaimCommandTx(ctx, tx, id, leaseDuration)
	if err != nil {
		return nil, fmt.Errorf("lock and claim payment command %d: %w", id, err)
	}
	if cmd == nil {
		return nil, nil
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit claim payment command %d: %w", id, err)
	}
	return cmd, nil
}

func (s *postgresPaymentCommandStore) MarkCompleted(ctx context.Context, id int64, fenceToken int64) error {
	updateTx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin post-execution tx: %w", err)
	}
	defer updateTx.Rollback(ctx)

	if err := s.repo.MarkCompletedTx(ctx, updateTx, id, fenceToken); err != nil {
		if errors.Is(err, domain.ErrPaymentCommandLeaseLost) {
			slog.Warn("payment command lease lost; skipping completion write", "command_id", id, "fence_token", fenceToken)
			return domain.ErrPaymentCommandLeaseLost
		}
		return fmt.Errorf("mark payment command %d completed: %w", id, err)
	}
	return updateTx.Commit(ctx)
}

func (s *postgresPaymentCommandStore) Reschedule(ctx context.Context, cmd *domain.PaymentCommand, retryDelay time.Duration) error {
	updateTx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin reschedule tx: %w", err)
	}
	defer updateTx.Rollback(ctx)

	if err := s.repo.RescheduleCommandTx(ctx, updateTx, cmd, retryDelay); err != nil {
		if errors.Is(err, domain.ErrPaymentCommandLeaseLost) {
			slog.Warn("payment command lease lost; skipping reschedule write", "command_id", cmd.ID, "fence_token", cmd.FenceToken)
			return domain.ErrPaymentCommandLeaseLost
		}
		return fmt.Errorf("reschedule payment command %d: %w", cmd.ID, err)
	}
	return updateTx.Commit(ctx)
}

func (s *postgresPaymentCommandStore) RecordFailure(ctx context.Context, cmd *domain.PaymentCommand, errorMsg string, retryDelay time.Duration) error {
	updateTx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin post-execution tx: %w", err)
	}
	defer updateTx.Rollback(ctx)

	if err := s.repo.RecordCommandFailureTx(ctx, updateTx, cmd, errorMsg, retryDelay); err != nil {
		if errors.Is(err, domain.ErrPaymentCommandLeaseLost) {
			slog.Warn("payment command lease lost; skipping failure write", "command_id", cmd.ID, "fence_token", cmd.FenceToken)
			return domain.ErrPaymentCommandLeaseLost
		}
		return fmt.Errorf("record payment command failure %d: %w", cmd.ID, err)
	}
	return updateTx.Commit(ctx)
}

// PaymentCommandWorker processes pending asynchronous payment gateway commands.
type PaymentCommandWorker struct {
	store            paymentCommandStore
	refundDispatcher RefundDispatcher
	alerter          PaymentCommandAlerter
}

func NewPaymentCommandWorker(
	pool *pgxpool.Pool,
	repo *postgres.PaymentCommandRepo,
	refundDispatcher RefundDispatcher,
	alerter ...PaymentCommandAlerter,
) *PaymentCommandWorker {
	var store paymentCommandStore
	if pool != nil && repo != nil {
		store = &postgresPaymentCommandStore{pool: pool, repo: repo}
	}
	return newPaymentCommandWorkerWithStore(store, refundDispatcher, alerter...)
}

func newPaymentCommandWorkerWithStore(
	store paymentCommandStore,
	refundDispatcher RefundDispatcher,
	alerter ...PaymentCommandAlerter,
) *PaymentCommandWorker {
	var a PaymentCommandAlerter
	if len(alerter) > 0 {
		a = alerter[0]
	}
	return &PaymentCommandWorker{
		store:            store,
		refundDispatcher: refundDispatcher,
		alerter:          a,
	}
}

// ProcessBatch processes up to limit pending payment commands.
func (w *PaymentCommandWorker) ProcessBatch(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 50
	}
	ids, err := w.store.ListPendingCommandIDs(ctx, limit)
	if err != nil {
		return 0, fmt.Errorf("list pending payment commands: %w", err)
	}

	processedCount := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			return processedCount, ctx.Err()
		}
		if err := w.ProcessSingleCommand(ctx, id); err != nil {
			slog.Error("failed processing payment command", "command_id", id, "err", err)
		} else {
			processedCount++
		}
	}
	return processedCount, nil
}

// ProcessSingleCommand locks, executes, and finalizes a single payment command under row lock.
func (w *PaymentCommandWorker) ProcessSingleCommand(ctx context.Context, id int64) error {
	leaseDuration := 2 * time.Minute

	cmd, err := w.store.ClaimCommand(ctx, id, leaseDuration)
	if err != nil {
		return err
	}
	if cmd == nil {
		return nil // Already claimed or processed
	}

	// Execute command outside transaction to avoid holding locks during network I/O
	execErr := w.executeCommand(ctx, cmd)

	if execErr == nil {
		return w.store.MarkCompleted(ctx, cmd.ID, cmd.FenceToken)
	}
	if errors.Is(execErr, ErrRefundLeaseBusy) {
		attemptForBackoff := cmd.AttemptCount - 1
		if attemptForBackoff < 1 {
			attemptForBackoff = 1
		}
		retryDelay := w.computeBackoff(attemptForBackoff)
		return w.store.Reschedule(ctx, cmd, retryDelay)
	}

	retryDelay := w.computeBackoff(cmd.AttemptCount)
	retryAnchor := cmd.RetryWindowStart()
	isDeadLetter := cmd.AttemptCount >= cmd.MaxAttempts || (!retryAnchor.IsZero() && time.Since(retryAnchor) > domain.MaxPaymentCommandRetryAge)
	if err := w.store.RecordFailure(ctx, cmd, execErr.Error(), retryDelay); err != nil {
		return err
	}

	if isDeadLetter && w.alerter != nil {
		if alertErr := w.alerter.NotifyPaymentCommandDeadLetter(ctx, cmd, execErr.Error()); alertErr != nil {
			slog.Error("payment command worker: failed to send dead-letter alert",
				"command_id", cmd.ID, "command_type", cmd.CommandType, "err", alertErr)
		}
	}

	return execErr
}

func (w *PaymentCommandWorker) executeCommand(ctx context.Context, cmd *domain.PaymentCommand) error {
	switch cmd.CommandType {
	case domain.PaymentCommandRefundDispatch:
		if w.refundDispatcher == nil {
			return fmt.Errorf("refund dispatcher not configured")
		}
		var p domain.RefundDispatchPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return fmt.Errorf("unmarshal refund dispatch payload: %w", err)
		}
		if cmd.PropertyID != ([16]byte{}) && p.PropertyID != ([16]byte{}) && cmd.PropertyID != p.PropertyID {
			return fmt.Errorf("payment command %d property mismatch: command=%s payload=%s", cmd.ID, cmd.PropertyID, p.PropertyID)
		}
		pctx := ctx
		if cmd.PropertyID != ([16]byte{}) {
			pctx = requestscope.WithPropertyID(ctx, cmd.PropertyID)
		} else if p.PropertyID != ([16]byte{}) {
			pctx = requestscope.WithPropertyID(ctx, p.PropertyID)
		}
		return w.refundDispatcher.DispatchRefund(pctx, p.RefundID)
	default:
		return fmt.Errorf("unrecognized payment command type '%s'", cmd.CommandType)
	}
}

func (w *PaymentCommandWorker) computeBackoff(attempt int) time.Duration {
	base := 5.0
	multiplier := 2.0
	seconds := base * math.Pow(multiplier, float64(attempt-1))

	// Add 0% to 25% pseudo-random jitter
	jitterFrac := 0.0
	var n [1]byte
	if _, err := rand.Read(n[:]); err == nil {
		jitterFrac = float64(n[0]) / 255.0 * 0.25
	}
	seconds = seconds * (1.0 + jitterFrac)

	// Cap delay at 900 seconds (15 minutes) AFTER applying jitter
	if seconds > 900.0 {
		seconds = 900.0
	}
	return time.Duration(seconds) * time.Second
}

// Start runs the payment command worker in a background loop until ctx is cancelled.
func (w *PaymentCommandWorker) Start(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := w.ProcessBatch(ctx, 25); err != nil {
				logPaymentCommandBatchError(ctx, slog.Default(), err)
				if ctx.Err() != nil {
					return
				}
			}
		}
	}
}

func paymentCommandInstanceID() string {
	if id := os.Getenv("RENDER_INSTANCE_ID"); id != "" {
		return id
	}
	host, _ := os.Hostname()
	return host
}

func logPaymentCommandBatchError(ctx context.Context, logger *slog.Logger, err error) {
	if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		logger.InfoContext(ctx, "payment command worker stopping on context shutdown",
			"worker", "payment_command",
			"instance", paymentCommandInstanceID(),
			"reason", ctx.Err().Error(),
			"err", err,
		)
		return
	}
	logger.ErrorContext(ctx, "payment command worker error",
		"worker", "payment_command",
		"instance", paymentCommandInstanceID(),
		"err", err,
	)
}
