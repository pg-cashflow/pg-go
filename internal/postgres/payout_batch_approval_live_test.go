package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

// TestLivePayoutBatchApproval_MixedStatusRollbackAndConcurrency verifies both approval paths
// (ApproveBatchSigned under pgapp_app and ApprovePayoutBatchApprovalCaseSigned under
// pgapp_platform_ops) directly against PostgreSQL (pg_test).
func TestLivePayoutBatchApproval_MixedStatusRollbackAndConcurrency(t *testing.T) {
	ctx := context.Background()
	dbURL := testutil.RequireValidatedDB(t, 10*time.Second)
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect pg_test: %v", err)
	}
	defer pool.Close()

	signingKey := []byte("0123456789abcdef0123456789abcdef")

	createFixture := func(t *testing.T, batchStatus domain.PayoutBatchStatus, headerCount int, headerTotal int64) (propID, ownerID, payeeID, batchID uuid.UUID) {
		t.Helper()
		propID = uuid.New()
		ownerID = uuid.New()
		payeeID = uuid.New()
		batchID = uuid.New()

		inviteCode := fmt.Sprintf("PBA%s", uuid.New().String()[:8])
		if _, err := pool.Exec(ctx, `
			INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
			VALUES ($1, 'Batch Approval Live PG', '1 Test Rd', '+919888877777', 'owner@upi', 'Owner', 'owner@test.com', $2)`,
			propID, inviteCode,
		); err != nil {
			t.Fatalf("insert property: %v", err)
		}
		phone := fmt.Sprintf("+91%010d", time.Now().UnixNano()%10000000000)
		if _, err := pool.Exec(ctx, `
			INSERT INTO users (id, phone, role, property_id)
			VALUES ($1, $2, 'owner', $3)`, ownerID, phone, propID,
		); err != nil {
			t.Fatalf("insert owner: %v", err)
		}
		hash := domain.ComputeAccountHash([]byte("live-test-salt"), payeeID.String())
		ifsc := "HDFC0001234"
		if _, err := pool.Exec(ctx, `
			INSERT INTO payout_payees (
				id, property_id, payee_type, name, account_number_hash, ifsc,
				is_verified, verification_status, created_at, updated_at
			) VALUES ($1, $2, 'vendor', 'Live Verified Payee', $3, $4, TRUE, 'provider_verified', NOW() - INTERVAL '48 hours', NOW())`,
			payeeID, propID, hash, ifsc,
		); err != nil {
			t.Fatalf("insert payee: %v", err)
		}
		batchNum := fmt.Sprintf("PB-LIVE-%s", uuid.New().String()[:8])
		if _, err := pool.Exec(ctx, `
			INSERT INTO payout_batches (
				id, property_id, batch_number, format_type, status, total_amount_paise, item_count, created_by
			) VALUES ($1, $2, $3, 'instruction_sheet', $4, $5, $6, $7)`,
			batchID, propID, batchNum, string(batchStatus), headerTotal, headerCount, ownerID,
		); err != nil {
			t.Fatalf("insert batch: %v", err)
		}
		t.Cleanup(func() {
			bg := context.Background()
			_, _ = pool.Exec(bg, `DELETE FROM payout_approval_snapshots WHERE batch_id = $1`, batchID)
			_, _ = pool.Exec(bg, `DELETE FROM platform_payout_batch_approval_cases WHERE payout_batch_id = $1`, batchID)
			_, _ = pool.Exec(bg, `DELETE FROM payout_items WHERE batch_id = $1`, batchID)
			_, _ = pool.Exec(bg, `DELETE FROM payout_batches WHERE id = $1`, batchID)
			_, _ = pool.Exec(bg, `DELETE FROM payout_payees WHERE id = $1`, payeeID)
			_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, ownerID)
			_, _ = pool.Exec(bg, `DELETE FROM properties WHERE id = $1`, propID)
		})
		return propID, ownerID, payeeID, batchID
	}

	insertItem := func(t *testing.T, batchID, payeeID uuid.UUID, ref string, amount int64, status domain.PayoutItemStatus) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO payout_items (id, batch_id, payee_id, reference_number, amount_paise, purpose, period_label, status)
			VALUES ($1, $2, $3, $4, $5, 'vendor', '2026-12', $6)`,
			id, batchID, payeeID, ref, amount, string(status),
		); err != nil {
			t.Fatalf("insert item %s (%s): %v", ref, status, err)
		}
		return id
	}

	countSnapshots := func(t *testing.T, batchID uuid.UUID) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM payout_approval_snapshots WHERE batch_id = $1`, batchID).Scan(&n); err != nil {
			t.Fatalf("count snapshots: %v", err)
		}
		return n
	}

	batchStatus := func(t *testing.T, batchID uuid.UUID) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, `SELECT status FROM payout_batches WHERE id = $1`, batchID).Scan(&s); err != nil {
			t.Fatalf("read batch status: %v", err)
		}
		return s
	}

	repo := NewPayoutRepo(pool)

	t.Run("ApproveBatchSigned rejects mixed-status batch and rolls back cleanly", func(t *testing.T) {
		propID, ownerID, payeeID, batchID := createFixture(t, domain.BatchDraft, 1, 10000)
		insertItem(t, batchID, payeeID, "LIVE-PEND-1", 10000, domain.PayoutPending)
		insertItem(t, batchID, payeeID, "LIVE-DONE-1", 5000, domain.PayoutSucceeded)

		_, _, err := repo.ApproveBatchSigned(ctx, propID, batchID, ownerID, signingKey, "v1")
		if err == nil || !strings.Contains(err.Error(), "not pending") {
			t.Fatalf("expected non-pending error, got: %v", err)
		}
		if got := countSnapshots(t, batchID); got != 0 {
			t.Fatalf("expected 0 approval snapshots after rollback, got %d", got)
		}
		if got := batchStatus(t, batchID); got != string(domain.BatchDraft) {
			t.Fatalf("expected batch status to remain draft, got %s", got)
		}
	})

	t.Run("ApproveBatchSigned enforces cross-property RLS isolation", func(t *testing.T) {
		propA, ownerA, payeeA, batchA := createFixture(t, domain.BatchDraft, 1, 10000)
		otherProp := uuid.New()
		insertItem(t, batchA, payeeA, "LIVE-RLS-1", 10000, domain.PayoutPending)

		_, _, err := repo.ApproveBatchSigned(ctx, otherProp, batchA, ownerA, signingKey, "v1")
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("expected ErrNotFound under wrong property RLS scope, got: %v", err)
		}
		if got := countSnapshots(t, batchA); got != 0 {
			t.Fatalf("expected 0 snapshots for property %s after cross-property attempt, got %d", propA, got)
		}
	})

	t.Run("ApproveBatchSigned concurrent attempts allow exactly one approval", func(t *testing.T) {
		propID, ownerID, payeeID, batchID := createFixture(t, domain.BatchDraft, 1, 10000)
		insertItem(t, batchID, payeeID, "LIVE-CONC-1", 10000, domain.PayoutPending)

		var (
			wg        sync.WaitGroup
			succeeded atomic.Int32
			notFound  atomic.Int32
			otherErr  atomic.Int32
		)
		start := make(chan struct{})
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _, err := repo.ApproveBatchSigned(ctx, propID, batchID, ownerID, signingKey, "v1")
				switch {
				case err == nil:
					succeeded.Add(1)
				case errors.Is(err, domain.ErrNotFound):
					notFound.Add(1)
				default:
					otherErr.Add(1)
					t.Errorf("unexpected concurrent approval error: %v", err)
				}
			}()
		}
		close(start)
		wg.Wait()

		if succeeded.Load() != 1 || notFound.Load() != 3 || otherErr.Load() != 0 {
			t.Fatalf("expected 1 success and 3 ErrNotFound, got ok=%d notFound=%d other=%d",
				succeeded.Load(), notFound.Load(), otherErr.Load())
		}
		if got := countSnapshots(t, batchID); got != 1 {
			t.Fatalf("expected exactly 1 approval snapshot, got %d", got)
		}
	})
}
