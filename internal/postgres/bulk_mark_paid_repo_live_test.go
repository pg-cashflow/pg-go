package postgres

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

// TestBulkMarkPaidRepo_LifecyclePaymentBatchRefAndCleanup_LivePG verifies T3 exit gates on live PG 17.4:
// - Snapshot create, idempotency lock, deterministic multi-tenant LockTenantsAndDues, FindBlockingDueIDs
// - PaymentRepo.Create with BatchRef atomically commits payments + payment_allocations + ledger_outbox_events
// - Transaction rollback leaves zero partial financial writes
// - ExpireAndCleanup runs via WithinMaintTx as pgapp_maint, expires stale previews, deletes ONLY >=90d expired
// - C8: multiple tied-created_at unresolved quarantine rows locked deterministically across intent_repo & BulkMarkPaidRepo
// - HA/crisis concurrency: concurrent ClaimInitiatingIntent + BulkMarkPaidRepo + cleanup retry -> zero deadlocks
func TestBulkMarkPaidRepo_LifecyclePaymentBatchRefAndCleanup_LivePG(t *testing.T) {
	ctx, cancel, pool, _ := openT1LivePool(t)
	defer cancel()
	defer pool.Close()

	repo := NewBulkMarkPaidRepo(pool)
	payRepo := NewPaymentRepo(pool)

	propA, ownerA, tenantA, dueA := seedT1PropertyAndOwner(t, ctx, pool, "t3A")
	// Seed a second tenant + due in the same property to exercise multi-tenant lock ordering
	tenantA2 := uuid.New()
	dueA2 := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.tenants (id, property_id, name, phone, rent_amount, status)
		VALUES ($1, $2, 'T3 Tenant 2', $3, 1200000, 'active')
	`, tenantA2, propA, fmt.Sprintf("+9187%08d", time.Now().UnixNano()%100000000)); err != nil {
		t.Fatalf("seed tenantA2: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status)
		VALUES ($1, $2, $3, $4, 'rent', 1200000, 1200000, '2026-12-01', '2026-12-31', '2026-12-06', 'pending')
	`, dueA2, propA, tenantA2, "T3"+dueA2.String()[:6]); err != nil {
		t.Fatalf("seed dueA2: %v", err)
	}

	scopedCtx := requestscope.WithPropertyID(ctx, propA)

	t.Run("atomic_payment_batch_ref_allocations_and_outbox_plus_rollback", func(t *testing.T) {
		batchRef := "bulk_cash_t3_" + uuid.New().String()[:8]
		items := []domain.BulkMarkPaidSnapshotItem{
			{DueID: dueA, TenantID: tenantA, AmountPaise: 1500000, ExpectedStatus: domain.DueStatusPending},
			{DueID: dueA2, TenantID: tenantA2, AmountPaise: 1200000, ExpectedStatus: domain.DueStatusPending},
		}
		itemsJSON, _ := json.Marshal(items)
		batch := &domain.BulkMarkPaidBatch{
			BatchRef:           batchRef,
			PropertyID:         propA,
			ActorUserID:        ownerA,
			Status:             "previewed",
			DueIDs:             []uuid.UUID{dueA, dueA2},
			SnapshotItems:      itemsJSON,
			PayloadHash:        "hash_t3_atomic",
			ExpectedTotalPaise: 2700000,
			ExpiresAt:          time.Now().UTC().Add(10 * time.Minute),
		}
		if err := WithinPropertyTx(scopedCtx, pool, propA, func(tx pgx.Tx) error {
			return repo.WithTx(tx).CreateSnapshot(scopedCtx, batch)
		}); err != nil {
			t.Fatalf("CreateSnapshot: %v", err)
		}

		// 1. Rollback test: insert payment + confirm inside tx, then return error -> zero partial writes
		sentinelErr := errors.New("injected rollback on payment 2")
		err := WithinPropertyTx(scopedCtx, pool, propA, func(tx pgx.Tx) error {
			txRepo := repo.WithTx(tx)
			if err := txRepo.AcquireIdempotencyLock(scopedCtx, propA, ownerA, "idem_rollback"); err != nil {
				return err
			}
			lockedBatch, err := txRepo.LockByBatchRefForUpdate(scopedCtx, batchRef, propA)
			if err != nil {
				return err
			}
			if lockedBatch.ID != batch.ID {
				return fmt.Errorf("batch ID mismatch")
			}
			if _, err := txRepo.LockTenantsAndDues(scopedCtx, propA, []uuid.UUID{tenantA, tenantA2}, []uuid.UUID{dueA, dueA2}); err != nil {
				return err
			}
			p1 := &domain.Payment{
				PropertyID: &propA,
				DueID:      dueA,
				TenantID:   tenantA,
				Amount:     1500000,
				MatchedBy:  domain.MatchedByCash,
				RecordedBy: &ownerA,
				BatchRef:   &batchRef,
			}
			if err := payRepo.WithTx(tx).Create(scopedCtx, p1); err != nil {
				return err
			}
			return sentinelErr
		})
		if !errors.Is(err, sentinelErr) {
			t.Fatalf("expected sentinelErr, got %v", err)
		}
		var payCount, allocCount, outboxCount int
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE batch_ref = $1`, batchRef).Scan(&payCount)
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payment_allocations WHERE due_id IN ($1, $2)`, dueA, dueA2).Scan(&allocCount)
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.ledger_outbox_events WHERE property_id = $1`, propA).Scan(&outboxCount)
		if payCount != 0 || allocCount != 0 || outboxCount != 0 {
			t.Fatalf("rollback leaked partial financial writes: payments=%d allocations=%d ledger_outbox=%d", payCount, allocCount, outboxCount)
		}

		// 2. Commit test: both payments + allocations + ledger_outbox + MarkConfirmed commit atomically
		if err := WithinPropertyTx(scopedCtx, pool, propA, func(tx pgx.Tx) error {
			txRepo := repo.WithTx(tx)
			if err := txRepo.AcquireIdempotencyLock(scopedCtx, propA, ownerA, "idem_commit_ok"); err != nil {
				return err
			}
			if _, err := txRepo.LockByBatchRefForUpdate(scopedCtx, batchRef, propA); err != nil {
				return err
			}
			if _, err := txRepo.LockTenantsAndDues(scopedCtx, propA, []uuid.UUID{tenantA, tenantA2}, []uuid.UUID{dueA, dueA2}); err != nil {
				return err
			}
			blocked, err := txRepo.FindBlockingDueIDs(scopedCtx, []uuid.UUID{dueA, dueA2})
			if err != nil {
				return err
			}
			if len(blocked) != 0 {
				return fmt.Errorf("expected 0 blocked dues, got %v", blocked)
			}
			for _, it := range items {
				p := &domain.Payment{
					PropertyID: &propA,
					DueID:      it.DueID,
					TenantID:   it.TenantID,
					Amount:     it.AmountPaise,
					MatchedBy:  domain.MatchedByCash,
					RecordedBy: &ownerA,
					BatchRef:   &batchRef,
				}
				if err := payRepo.WithTx(tx).Create(scopedCtx, p); err != nil {
					return err
				}
			}
			return txRepo.MarkConfirmed(scopedCtx, batch.ID, "idem_commit_ok", "fp_ok", 2, 2700000, []byte(`{"settled_count":2}`), time.Now().UTC())
		}); err != nil {
			t.Fatalf("atomic confirm commit: %v", err)
		}

		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE batch_ref = $1`, batchRef).Scan(&payCount)
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payment_allocations WHERE due_id IN ($1, $2)`, dueA, dueA2).Scan(&allocCount)
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.ledger_outbox_events WHERE property_id = $1`, propA).Scan(&outboxCount)
		if payCount != 2 || allocCount != 2 || outboxCount != 2 {
			t.Fatalf("expected 2 payments, 2 allocations, 2 ledger_outbox_events; got %d/%d/%d", payCount, allocCount, outboxCount)
		}
	})

	t.Run("runDaily_ExpireAndCleanup_via_pgapp_maint", func(t *testing.T) {
		stalePreviewRef := "bulk_t3_stale_" + uuid.New().String()[:8]
		prematureExpRef := "bulk_t3_exp10d_" + uuid.New().String()[:8]
		eligibleExpRef := "bulk_t3_exp95d_" + uuid.New().String()[:8]
		conflictedRef := "bulk_t3_conf_" + uuid.New().String()[:8]

		for _, tc := range []struct {
			ref    string
			offset string
			next   string
		}{
			{stalePreviewRef, "-2 hours", ""},
			{prematureExpRef, "-10 days", "expired"},
			{eligibleExpRef, "-95 days", "expired"},
			{conflictedRef, "-120 days", "conflicted"},
		} {
			if _, err := pool.Exec(ctx, `
				INSERT INTO public.bulk_mark_paid_batches
					(batch_ref, property_id, actor_user_id, status, due_ids, snapshot_items, payload_hash, expected_total_paise, expires_at)
				VALUES ($1, $2, $3, 'previewed', ARRAY[$4::uuid], '[]'::jsonb, 'h', 1500000, NOW() + $5::interval)
			`, tc.ref, propA, ownerA, dueA, tc.offset); err != nil {
				t.Fatalf("seed %s: %v", tc.ref, err)
			}
			if tc.next != "" {
				if _, err := pool.Exec(ctx, `UPDATE public.bulk_mark_paid_batches SET status = $1 WHERE batch_ref = $2`, tc.next, tc.ref); err != nil {
					t.Fatalf("transition %s -> %s: %v", tc.ref, tc.next, err)
				}
			}
		}

		expiredCount, deletedCount, err := repo.ExpireAndCleanup(ctx)
		if err != nil {
			t.Fatalf("ExpireAndCleanup: %v", err)
		}
		if expiredCount < 1 {
			t.Fatalf("expected >=1 stale preview expired, got %d", expiredCount)
		}
		if deletedCount < 1 {
			t.Fatalf("expected >=1 eligible 95d expired batch deleted, got %d", deletedCount)
		}

		// Verify stalePreviewRef transitioned to expired; eligibleExpRef deleted; premature & conflicted preserved
		var st string
		if err := pool.QueryRow(ctx, `SELECT status FROM public.bulk_mark_paid_batches WHERE batch_ref = $1`, stalePreviewRef).Scan(&st); err != nil || st != "expired" {
			t.Fatalf("stalePreviewRef status=%q err=%v, want expired", st, err)
		}
		var exists int
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.bulk_mark_paid_batches WHERE batch_ref = $1`, eligibleExpRef).Scan(&exists)
		if exists != 0 {
			t.Fatalf("expected eligibleExpRef deleted, still exists")
		}
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.bulk_mark_paid_batches WHERE batch_ref IN ($1, $2)`, prematureExpRef, conflictedRef).Scan(&exists)
		if exists != 2 {
			t.Fatalf("expected prematureExpRef and conflictedRef preserved, count=%d", exists)
		}
	})

	t.Run("C8_multiple_tied_quarantine_rows_and_concurrent_deadlock_safety", func(t *testing.T) {
		propC, _, tenantC, dueC := seedT1PropertyAndOwner(t, ctx, pool, "t3C8")
		tiedTS := time.Now().UTC().Truncate(time.Second)

		// Seed 2 unresolved quarantine rows with IDENTICAL created_at overlapping dueC
		for i := 0; i < 2; i++ {
			piID := uuid.New()
			orderID := fmt.Sprintf("ord_t3_c8_%d_%s", i, uuid.New().String()[:6])
			if _, err := pool.Exec(ctx, `
				INSERT INTO public.payment_intents (id, property_id, due_id, provider, provider_order_id, amount_paise, status, expires_at, created_at)
				VALUES ($1, $2, $3, 'cashfree', $4, 1500000, 'superseded', NOW() + INTERVAL '5 minutes', $5)
			`, piID, propC, dueC, orderID, tiedTS); err != nil {
				t.Fatalf("seed superseded intent %d: %v", i, err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO public.payment_intent_quarantine (
					payment_intent_id, due_id, property_id, provider_order_id, amount_paise,
					original_status, quarantine_reason, due_ids, status, created_at
				)
				VALUES ($1, $2, $3, $4, 1500000, 'created', 'test_c8_tied_quarantine', ARRAY[$2::uuid], 'pending', $5)
				ON CONFLICT DO NOTHING
			`, piID, dueC, propC, orderID, tiedTS); err != nil {
				t.Fatalf("seed quarantine %d: %v", i, err)
			}
		}

		// Verify FindBlockingDueIDs detects dueC via quarantine, and concurrent ClaimInitiatingIntent + FindBlockingDueIDs + ExpireAndCleanup have 0 deadlocks
		intentRepo := NewPaymentIntentRepo(pool)
		scopedC := requestscope.WithPropertyID(ctx, propC)

		var wg sync.WaitGroup
		errCh := make(chan error, 6)
		start := make(chan struct{})

		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				err := WithinPropertyTx(scopedC, pool, propC, func(tx pgx.Tx) error {
					txRepo := repo.WithTx(tx)
					if _, err := txRepo.LockTenantsAndDues(scopedC, propC, []uuid.UUID{tenantC}, []uuid.UUID{dueC}); err != nil {
						return err
					}
					blocked, err := txRepo.FindBlockingDueIDs(scopedC, []uuid.UUID{dueC})
					if err != nil {
						return err
					}
					if _, ok := blocked[dueC]; !ok {
						return fmt.Errorf("expected dueC blocked by quarantine")
					}
					return nil
				})
				if err != nil {
					errCh <- err
				}
			}()
		}

		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _, _, err := intentRepo.ClaimInitiatingIntent(scopedC, tenantC, []uuid.UUID{dueC}, []int64{1500000}, 1500000, "cashfree", time.Minute)
				if !errors.Is(err, ErrPaymentIntentQuarantinePending) {
					errCh <- fmt.Errorf("ClaimInitiatingIntent want ErrPaymentIntentQuarantinePending, got %v", err)
				}
			}()
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, _, err := repo.ExpireAndCleanup(ctx); err != nil {
				errCh <- fmt.Errorf("concurrent ExpireAndCleanup: %w", err)
			}
		}()

		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent C8/HA test failed: %v", err)
		}
	})
}
