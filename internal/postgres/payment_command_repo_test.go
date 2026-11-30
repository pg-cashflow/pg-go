package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type mockCommandTx struct {
	pgx.Tx
	lastSQL      string
	lastArgs     []any
	rowsAffected *int64
	queryRowFn   func(ctx context.Context, sql string, args ...any) pgx.Row
}

func (m *mockCommandTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	m.lastSQL = sql
	m.lastArgs = args
	if m.queryRowFn != nil {
		return m.queryRowFn(ctx, sql, args...)
	}
	return nil
}

type mockCommandRow struct {
	scanFn func(dest ...any) error
}

func (r *mockCommandRow) Scan(dest ...any) error {
	return r.scanFn(dest...)
}

func (m *mockCommandTx) Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	m.lastSQL = sql
	m.lastArgs = arguments
	rows := int64(1)
	if m.rowsAffected != nil {
		rows = *m.rowsAffected
	}
	return pgconn.NewCommandTag(fmt.Sprintf("UPDATE %d", rows)), nil
}

func TestPaymentCommandRepo_RecordCommandFailureTx_DeadLetter(t *testing.T) {
	repo := NewPaymentCommandRepo(nil)
	ctx := context.Background()

	t.Run("dead letters when attempt count reaches max attempts", func(t *testing.T) {
		tx := &mockCommandTx{}
		cmd := &domain.PaymentCommand{
			ID:           101,
			AttemptCount: 5,
			MaxAttempts:  5,
			CreatedAt:    time.Now().Add(-1 * time.Hour),
		}

		err := repo.RecordCommandFailureTx(ctx, tx, cmd, "gateway timeout", 10*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cmd.Status != domain.PaymentCommandStatusDeadLetter {
			t.Fatalf("expected status dead_letter, got %s", cmd.Status)
		}
		if !strings.Contains(tx.lastSQL, "status = 'dead_letter'") {
			t.Fatalf("expected SQL to set status dead_letter, got: %s", tx.lastSQL)
		}
		if !strings.Contains(tx.lastSQL, "failed_at = now()") {
			t.Fatalf("expected SQL to set failed_at, got: %s", tx.lastSQL)
		}
	})

	t.Run("dead letters when age exceeds MaxPaymentCommandRetryAge even with low attempts", func(t *testing.T) {
		tx := &mockCommandTx{}
		cmd := &domain.PaymentCommand{
			ID:           102,
			AttemptCount: 1,
			MaxAttempts:  5,
			CreatedAt:    time.Now().Add(-49 * time.Hour), // Older than domain.MaxPaymentCommandRetryAge (48h)
		}

		err := repo.RecordCommandFailureTx(ctx, tx, cmd, "age expired failure", 10*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cmd.Status != domain.PaymentCommandStatusDeadLetter {
			t.Fatalf("expected status dead_letter for expired age, got %s", cmd.Status)
		}
		if !strings.Contains(tx.lastSQL, "status = 'dead_letter'") {
			t.Fatalf("expected SQL to set status dead_letter, got: %s", tx.lastSQL)
		}
		if !strings.Contains(tx.lastSQL, "failed_at = now()") {
			t.Fatalf("expected SQL to set failed_at, got: %s", tx.lastSQL)
		}
	})

	t.Run("retries as pending when under both attempt limit and retry age", func(t *testing.T) {
		tx := &mockCommandTx{}
		cmd := &domain.PaymentCommand{
			ID:           103,
			AttemptCount: 2,
			MaxAttempts:  5,
			CreatedAt:    time.Now().Add(-2 * time.Hour),
		}

		err := repo.RecordCommandFailureTx(ctx, tx, cmd, "temporary connection error", 15*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cmd.Status != domain.PaymentCommandStatusPending {
			t.Fatalf("expected status pending, got %s", cmd.Status)
		}
		if !strings.Contains(tx.lastSQL, "status = 'pending'") {
			t.Fatalf("expected SQL to set status pending, got: %s", tx.lastSQL)
		}
		if !strings.Contains(tx.lastSQL, "next_retry_at = $3") {
			t.Fatalf("expected SQL to schedule next_retry_at, got: %s", tx.lastSQL)
		}
	})

	t.Run("returns ErrPaymentCommandLeaseLost when zero rows updated on failure record", func(t *testing.T) {
		zero := int64(0)
		tx := &mockCommandTx{rowsAffected: &zero}
		cmd := &domain.PaymentCommand{
			ID:           104,
			AttemptCount: 1,
			MaxAttempts:  5,
			FenceToken:   42,
			CreatedAt:    time.Now().Add(-1 * time.Hour),
		}

		err := repo.RecordCommandFailureTx(ctx, tx, cmd, "transient error", 10*time.Second)
		if !errors.Is(err, domain.ErrPaymentCommandLeaseLost) {
			t.Fatalf("expected ErrPaymentCommandLeaseLost, got: %v", err)
		}
	})

	t.Run("mark completed verifies fence token and returns ErrPaymentCommandLeaseLost on 0 rows", func(t *testing.T) {
		zero := int64(0)
		tx := &mockCommandTx{rowsAffected: &zero}
		err := repo.MarkCompletedTx(ctx, tx, 105, 99)
		if !errors.Is(err, domain.ErrPaymentCommandLeaseLost) {
			t.Fatalf("expected ErrPaymentCommandLeaseLost, got: %v", err)
		}
		if !strings.Contains(tx.lastSQL, "fence_token = $2") {
			t.Fatalf("expected SQL to check fence_token, got: %s", tx.lastSQL)
		}
		if !strings.Contains(tx.lastSQL, "status = 'processing'") {
			t.Fatalf("expected SQL to check status processing, got: %s", tx.lastSQL)
		}
	})

	t.Run("requeued command uses LastRequeuedAt instead of CreatedAt for retry age", func(t *testing.T) {
		tx := &mockCommandTx{}
		recentRequeue := time.Now().Add(-1 * time.Hour)
		cmd := &domain.PaymentCommand{
			ID:             106,
			AttemptCount:   13,
			MaxAttempts:    17,
			CreatedAt:      time.Now().Add(-72 * time.Hour),
			LastRequeuedAt: &recentRequeue,
			FenceToken:     9,
		}

		err := repo.RecordCommandFailureTx(ctx, tx, cmd, "transient 503 after requeue", 15*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cmd.Status != domain.PaymentCommandStatusPending {
			t.Fatalf("expected requeued command within 48h of LastRequeuedAt to stay pending, got %s", cmd.Status)
		}
		if !strings.Contains(tx.lastSQL, "status = 'pending'") {
			t.Fatalf("expected SQL to set status pending, got: %s", tx.lastSQL)
		}
	})

	t.Run("requeued command dead-letters when LastRequeuedAt exceeds MaxPaymentCommandRetryAge", func(t *testing.T) {
		tx := &mockCommandTx{}
		staleRequeue := time.Now().Add(-49 * time.Hour)
		cmd := &domain.PaymentCommand{
			ID:             107,
			AttemptCount:   13,
			MaxAttempts:    17,
			CreatedAt:      time.Now().Add(-96 * time.Hour),
			LastRequeuedAt: &staleRequeue,
			FenceToken:     10,
		}

		err := repo.RecordCommandFailureTx(ctx, tx, cmd, "expired post-requeue age", 15*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cmd.Status != domain.PaymentCommandStatusDeadLetter {
			t.Fatalf("expected status dead_letter when LastRequeuedAt > 48h, got %s", cmd.Status)
		}
	})
}

func TestPaymentCommandRepo_LockAndClaimCommandTx_ScansRecoveryColumns(t *testing.T) {
	repo := NewPaymentCommandRepo(nil)
	ctx := context.Background()

	propID := uuid.New()
	sourceID := uuid.New()
	actorID := uuid.New()
	createdAt := time.Now().Add(-72 * time.Hour).UTC()
	requeuedAt := time.Now().Add(-1 * time.Hour).UTC()
	reconciledAt := time.Now().Add(-2 * time.Hour).UTC()
	requeueReason := "Cashfree confirmed 404; safe retry"
	outcome := "inconclusive_404"
	provStatus := "NOT_FOUND_404"

	var queries []string
	tx := &mockCommandTx{
		queryRowFn: func(ctx context.Context, sql string, args ...any) pgx.Row {
			queries = append(queries, sql)
			if strings.Contains(sql, "FOR UPDATE SKIP LOCKED") {
				return &mockCommandRow{
					scanFn: func(dest ...any) error {
						if len(dest) != 24 {
							return fmt.Errorf("expected 24 scanned columns in LockAndClaimCommandTx, got %d", len(dest))
						}
						*dest[0].(*int64) = 555
						*dest[1].(*string) = domain.PaymentCommandRefundDispatch
						*dest[2].(*uuid.UUID) = propID
						*dest[3].(*uuid.UUID) = sourceID
						*dest[4].(*[]byte) = []byte(`{}`)
						*dest[5].(*string) = "refund_dispatch:" + sourceID.String()
						*dest[6].(*domain.PaymentCommandStatus) = domain.PaymentCommandStatusPending
						*dest[7].(*int) = 12
						*dest[8].(*int) = 17
						*dest[11].(*time.Time) = time.Now().UTC()
						*dest[12].(*time.Time) = createdAt
						*dest[15].(*int64) = 6
						*dest[16].(*int) = 1
						*dest[17].(**time.Time) = &requeuedAt
						*dest[18].(**uuid.UUID) = &actorID
						*dest[19].(**string) = &requeueReason
						*dest[20].(**time.Time) = &reconciledAt
						*dest[21].(**uuid.UUID) = &actorID
						*dest[22].(**string) = &outcome
						*dest[23].(**string) = &provStatus
						return nil
					},
				}
			}
			return &mockCommandRow{
				scanFn: func(dest ...any) error {
					*dest[0].(*int64) = 7
					return nil
				},
			}
		},
	}

	cmd, err := repo.LockAndClaimCommandTx(ctx, tx, 555, 2*time.Minute)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cmd == nil {
		t.Fatal("expected claimed command, got nil")
	}
	if cmd.LastRequeuedAt == nil || !cmd.LastRequeuedAt.Equal(requeuedAt) {
		t.Fatalf("expected LastRequeuedAt=%v, got %v", requeuedAt, cmd.LastRequeuedAt)
	}
	if cmd.RequeueCount != 1 || cmd.FenceToken != 7 || cmd.AttemptCount != 13 {
		t.Fatalf("unexpected claimed command state: requeue_count=%d fence=%d attempts=%d", cmd.RequeueCount, cmd.FenceToken, cmd.AttemptCount)
	}
	if !cmd.RetryWindowStart().Equal(requeuedAt) {
		t.Fatalf("expected RetryWindowStart()=%v, got %v", requeuedAt, cmd.RetryWindowStart())
	}
}
