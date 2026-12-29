package postgres

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestOTPRepo_TxAwareMarkUsed_LivePG verifies C5 OTP transaction semantics against live PostgreSQL 17:
// 1. MarkUsed inside ContextWithTx rolls back used=FALSE when caller's tx rolls back,
//    while IncrementAttempts persists independently on r.pool across the rollback.
// 2. MarkUsed inside ContextWithTx commits used=TRUE when caller's tx commits.
// 3. Concurrent MarkUsed calls on the same OTP ID allow at most ONE winner; loser receives ErrOTPAlreadyUsed.
// 4. Ordinary non-tx MarkUsed (without ContextWithTx) commits immediately on r.pool (login OTP unchanged).
func TestOTPRepo_TxAwareMarkUsed_LivePG(t *testing.T) {
	ctx, cancel, pool, _ := openT1LivePool(t)
	defer cancel()
	defer pool.Close()

	repo := NewOTPRepo(pool)

	createOTP := func(phone, purpose string, batchID *uuid.UUID) *OTPRequest {
		req := &OTPRequest{
			ID:        uuid.New(),
			Phone:     phone,
			OTPHash:   "hash-" + uuid.NewString(),
			ExpiresAt: time.Now().UTC().Add(5 * time.Minute),
			Purpose:   purpose,
			BatchID:   batchID,
			Channel:   "sms",
		}
		if err := repo.Create(ctx, req); err != nil {
			t.Fatalf("create otp: %v", err)
		}
		return req
	}

	readState := func(id uuid.UUID) (used bool, attempts int16) {
		if err := pool.QueryRow(ctx, `SELECT used, attempts FROM public.otp_requests WHERE id = $1`, id).Scan(&used, &attempts); err != nil {
			t.Fatalf("read otp state: %v", err)
		}
		return used, attempts
	}

	t.Run("rollback_reverts_MarkUsed_but_persists_IncrementAttempts", func(t *testing.T) {
		batchID := uuid.New()
		otp := createOTP("+919111111101", "bulk_mark_paid", &batchID)

		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		txCtx := ContextWithTx(ctx, tx)

		// Wrong attempt increment MUST persist on r.pool even though tx rolls back
		if err := repo.IncrementAttempts(txCtx, otp.ID); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("IncrementAttempts: %v", err)
		}
		// MarkUsed MUST participate in tx so rollback reverts used=FALSE
		if err := repo.MarkUsed(txCtx, otp.ID); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("MarkUsed inside tx: %v", err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatalf("rollback tx: %v", err)
		}

		used, attempts := readState(otp.ID)
		if used {
			t.Fatalf("expected used=FALSE after tx rollback, got used=TRUE (MarkUsed bypassed tx!)")
		}
		if attempts != 1 {
			t.Fatalf("expected attempts=1 persisted across tx rollback, got %d", attempts)
		}

		// Subsequent valid tx commit MUST succeed
		tx2, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin tx2: %v", err)
		}
		if err := repo.MarkUsed(ContextWithTx(ctx, tx2), otp.ID); err != nil {
			_ = tx2.Rollback(ctx)
			t.Fatalf("MarkUsed on retry commit tx: %v", err)
		}
		if err := tx2.Commit(ctx); err != nil {
			t.Fatalf("commit tx2: %v", err)
		}
		used, _ = readState(otp.ID)
		if !used {
			t.Fatalf("expected used=TRUE after tx2 commit")
		}
	})

	t.Run("concurrent_MarkUsed_exactly_one_wins", func(t *testing.T) {
		batchID := uuid.New()
		otp := createOTP("+919111111102", "bulk_mark_paid", &batchID)

		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, 2)

		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				tx, err := pool.Begin(ctx)
				if err != nil {
					errs[idx] = err
					return
				}
				if err := repo.MarkUsed(ContextWithTx(ctx, tx), otp.ID); err != nil {
					_ = tx.Rollback(ctx)
					errs[idx] = err
					return
				}
				errs[idx] = tx.Commit(ctx)
			}(i)
		}
		close(start)
		wg.Wait()

		wins, alreadyUsed := 0, 0
		for _, err := range errs {
			if err == nil {
				wins++
			} else if errors.Is(err, ErrOTPAlreadyUsed) {
				alreadyUsed++
			} else {
				t.Fatalf("unexpected concurrent MarkUsed error: %v", err)
			}
		}
		if wins != 1 || alreadyUsed != 1 {
			t.Fatalf("concurrent MarkUsed: wins=%d alreadyUsed=%d, want 1/1 (errs=%v)", wins, alreadyUsed, errs)
		}
	})

	t.Run("non_tx_login_MarkUsed_unchanged", func(t *testing.T) {
		otp := createOTP("+919111111103", "login", nil)
		if err := repo.MarkUsed(ctx, otp.ID); err != nil {
			t.Fatalf("non-tx MarkUsed: %v", err)
		}
		used, _ := readState(otp.ID)
		if !used {
			t.Fatalf("expected non-tx MarkUsed to commit used=TRUE immediately")
		}
		if err := repo.MarkUsed(ctx, otp.ID); !errors.Is(err, ErrOTPAlreadyUsed) {
			t.Fatalf("second non-tx MarkUsed: got %v, want ErrOTPAlreadyUsed", err)
		}
	})
}
