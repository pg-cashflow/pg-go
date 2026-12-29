package postgres

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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

	t.Run("C8_initial_quarantine_inspection_locks_all_tied_rows_in_deterministic_order", func(t *testing.T) {
		propC, _, tenantC, dueC := seedT1PropertyAndOwner(t, ctx, pool, "t3C8init")
		tiedTS := time.Now().UTC().Truncate(time.Second)

		// Seed 2 unresolved quarantine rows with IDENTICAL created_at overlapping dueC
		var qIDs []int64
		var orderIDs []string
		for i := 0; i < 2; i++ {
			piID := uuid.New()
			orderID := fmt.Sprintf("ord_t3_c8_init_%d_%s", i, uuid.New().String()[:6])
			if _, err := pool.Exec(ctx, `
				INSERT INTO public.payment_intents (id, property_id, due_id, provider, provider_order_id, amount_paise, status, expires_at, created_at)
				VALUES ($1, $2, $3, 'cashfree', $4, 1500000, 'superseded', NOW() + INTERVAL '5 minutes', $5)
			`, piID, propC, dueC, orderID, tiedTS); err != nil {
				t.Fatalf("seed superseded intent %d: %v", i, err)
			}
			var qID int64
			if err := pool.QueryRow(ctx, `
				INSERT INTO public.payment_intent_quarantine (
					payment_intent_id, due_id, property_id, provider_order_id, amount_paise,
					original_status, quarantine_reason, due_ids, status, created_at
				)
				VALUES ($1, $2, $3, $4, 1500000, 'created', 'test_c8_tied_quarantine', ARRAY[$2::uuid], 'pending', $5)
				RETURNING id
			`, piID, dueC, propC, orderID, tiedTS).Scan(&qID); err != nil {
				t.Fatalf("seed quarantine %d: %v", i, err)
			}
			qIDs = append(qIDs, qID)
			orderIDs = append(orderIDs, orderID)
		}
		if qIDs[0] >= qIDs[1] {
			t.Fatalf("expected strictly ascending quarantine ids for tie-break test, got %v", qIDs)
		}

		scopedC := requestscope.WithPropertyID(ctx, propC)
		intentRepo := NewPaymentIntentRepo(pool)

		// Proof A: FindBlockingDueIDs holds FOR UPDATE locks on ALL matching quarantine rows
		// (a LIMIT 1 regression would leave qIDs[1] unlocked for SKIP LOCKED).
		if err := WithinPropertyTx(scopedC, pool, propC, func(tx pgx.Tx) error {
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
			var unlocked int
			if err := pool.QueryRow(ctx, `
				SELECT COUNT(*) FROM (
					SELECT id FROM public.payment_intent_quarantine
					WHERE id = ANY($1::bigint[])
					FOR UPDATE SKIP LOCKED
				) s
			`, qIDs).Scan(&unlocked); err != nil {
				return fmt.Errorf("skip locked probe: %w", err)
			}
			if unlocked != 0 {
				return fmt.Errorf("expected 0 unlocked quarantine rows while FindBlockingDueIDs holds locks, got %d", unlocked)
			}
			return nil
		}); err != nil {
			t.Fatalf("FindBlockingDueIDs multi-row lock proof failed: %v", err)
		}

		// Proof B: ClaimInitiatingIntent initial inspection (intent_repo.go:328) locks ALL
		// matching rows, not just LIMIT 1. Hold FOR UPDATE on the SECOND tied row (qIDs[1])
		// and verify deterministically via pg_stat_activity + pg_blocking_pids(pid) that
		// ClaimInitiatingIntent's backend is actually blocked waiting on holdTx's PID before
		// releasing holdTx. A LIMIT 1 regression returns early without ever waiting on qIDs[1].
		holdTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin hold tx: %v", err)
		}
		var holderPID int32
		if err := holdTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
			_ = holdTx.Rollback(ctx)
			t.Fatalf("get holder pg_backend_pid: %v", err)
		}
		var lockedID int64
		if err := holdTx.QueryRow(ctx, `SELECT id FROM public.payment_intent_quarantine WHERE id = $1 FOR UPDATE`, qIDs[1]).Scan(&lockedID); err != nil {
			_ = holdTx.Rollback(ctx)
			t.Fatalf("lock second quarantine row %d: %v", qIDs[1], err)
		}

		claimDone := make(chan error, 1)
		go func() {
			_, _, _, cErr := intentRepo.ClaimInitiatingIntent(scopedC, tenantC, []uuid.UUID{dueC}, []int64{1500000}, 1500000, "ord_claim_init_probe", time.Minute)
			claimDone <- cErr
		}()

		waitDeadline := time.NewTimer(5 * time.Second)
		defer waitDeadline.Stop()
		pollTicker := time.NewTicker(10 * time.Millisecond)
		defer pollTicker.Stop()

		var claimantPID int32
		for claimantPID == 0 {
			select {
			case cErr := <-claimDone:
				_ = holdTx.Rollback(ctx)
				t.Fatalf("ClaimInitiatingIntent returned before pg_blocking_pids confirmed lock wait on second tied quarantine row %d (LIMIT 1 regression?): %v", qIDs[1], cErr)
			case <-waitDeadline.C:
				_ = holdTx.Rollback(ctx)
				t.Fatalf("timed out waiting for pg_stat_activity/pg_blocking_pids to observe claimant blocked by holder PID %d on qIDs[1]=%d", holderPID, qIDs[1])
			case <-pollTicker.C:
				var pid int32
				qErr := pool.QueryRow(ctx, `
					SELECT pid
					FROM pg_stat_activity
					WHERE datname = current_database()
					  AND wait_event_type = 'Lock'
					  AND $1 = ANY(pg_blocking_pids(pid))
					  AND query ILIKE '%payment_intent_quarantine%'
					LIMIT 1
				`, holderPID).Scan(&pid)
				if qErr == nil && pid > 0 {
					claimantPID = pid
				}
			}
		}

		if err := holdTx.Rollback(ctx); err != nil {
			t.Fatalf("rollback hold tx: %v", err)
		}

		select {
		case cErr := <-claimDone:
			if !errors.Is(cErr, ErrPaymentIntentQuarantinePending) {
				t.Fatalf("ClaimInitiatingIntent want ErrPaymentIntentQuarantinePending, got %v", cErr)
			}
			if !strings.Contains(cErr.Error(), orderIDs[0]) {
				t.Fatalf("expected deterministic first order %q in error %q", orderIDs[0], cErr.Error())
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("ClaimInitiatingIntent (pid=%d) did not complete after second quarantine lock released", claimantPID)
		}
	})

	t.Run("C8_post_supersession_quarantine_inspection_locks_all_trigger_rows", func(t *testing.T) {
		propD, _, tenantD, dueD1 := seedT1PropertyAndOwner(t, ctx, pool, "t3C8post")
		dueD2 := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status)
			VALUES ($1, $2, $3, $4, 'rent', 1200000, 1200000, '2027-01-01', '2027-01-31', '2027-01-05', 'pending')
		`, dueD2, propD, tenantD, "C8"+dueD2.String()[:6]); err != nil {
			t.Fatalf("seed second dueD2: %v", err)
		}

		// Confirm ZERO pre-existing quarantine rows so ClaimInitiatingIntent bypasses
		// the initial check and reaches step 4 supersession + post-supersession check (intent_repo.go:500).
		var preQ int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payment_intent_quarantine WHERE property_id = $1`, propD).Scan(&preQ); err != nil || preQ != 0 {
			t.Fatalf("expected 0 pre-existing quarantine rows, got %d (err=%v)", preQ, err)
		}

		// Seed 2 expiring 'created' intents (one on dueD1, one on dueD2) so superseding
		// both triggers 2 durable quarantine rows in the same transaction.
		sess1 := "sess_t3_post_1"
		sess2 := "sess_t3_post_2"
		ord1 := "ord_t3_post_1_" + uuid.New().String()[:6]
		ord2 := "ord_t3_post_2_" + uuid.New().String()[:6]
		for _, tc := range []struct {
			dueID   uuid.UUID
			amount  int64
			orderID string
			sess    string
		}{
			{dueD1, 1500000, ord1, sess1},
			{dueD2, 1200000, ord2, sess2},
		} {
			piID := uuid.New()
			if _, err := pool.Exec(ctx, `
				INSERT INTO public.payment_intents (id, property_id, due_id, provider, provider_order_id, payment_session_id, amount_paise, status, expires_at)
				VALUES ($1, $2, $3, 'cashfree', $4, $5, $6, 'created', NOW() + INTERVAL '5 seconds')
			`, piID, propD, tc.dueID, tc.orderID, tc.sess, tc.amount); err != nil {
				t.Fatalf("seed expiring created intent %s: %v", tc.orderID, err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO public.payment_intent_dues (payment_intent_id, due_id, amount_paise, status)
				VALUES ($1, $2, $3, 'created')
			`, piID, tc.dueID, tc.amount); err != nil {
				t.Fatalf("seed payment_intent_dues %s: %v", tc.orderID, err)
			}
		}

		scopedD := requestscope.WithPropertyID(ctx, propD)
		intentRepo := NewPaymentIntentRepo(pool)

		// Independent MVCC row-lock proof inside the open transaction right after
		// intent_repo.go:500 scans all post-supersession quarantine rows:
		// 1. Independently look up all trigger-created quarantine row IDs for propD
		//    (not from lockedOrders, so a LIMIT 1 regression cannot hide the 2nd row).
		// 2. Assert xmax = pg_current_xact_id()::xid is true on 2/2 rows (newly inserted
		//    rows have xmax=0 until locked by FOR UPDATE) and deterministic order matches.
		var hookCalled bool
		var hookErr error
		intentRepo.afterPostSupersessionQuarantineLock = func(db DBTX, lockedOrders []string) {
			hookCalled = true
			idRows, err := db.Query(ctx, `
				SELECT id FROM public.payment_intent_quarantine
				WHERE property_id = $1 AND status <> 'resolved'
				ORDER BY created_at ASC, id ASC
			`, propD)
			if err != nil {
				hookErr = fmt.Errorf("independent quarantine id lookup: %w", err)
				return
			}
			var independentIDs []int64
			for idRows.Next() {
				var id int64
				if err := idRows.Scan(&id); err != nil {
					idRows.Close()
					hookErr = fmt.Errorf("scan independent quarantine id: %w", err)
					return
				}
				independentIDs = append(independentIDs, id)
			}
			idRows.Close()
			if len(independentIDs) != 2 {
				hookErr = fmt.Errorf("expected 2 independently queried trigger-created quarantine rows, got %d", len(independentIDs))
				return
			}
			if len(lockedOrders) != 2 {
				hookErr = fmt.Errorf("expected repository post-supersession scan to return 2 orders, got %d (%v)", len(lockedOrders), lockedOrders)
				return
			}

			lockRows, err := db.Query(ctx, `
				SELECT
					id,
					provider_order_id,
					xmin = pg_current_xact_id()::xid AS inserted_by_current_tx,
					xmax = pg_current_xact_id()::xid AS locked_by_current_tx
				FROM public.payment_intent_quarantine
				WHERE id = ANY($1::bigint[])
				ORDER BY created_at ASC, id ASC
			`, independentIDs)
			if err != nil {
				hookErr = fmt.Errorf("inspect MVCC xmin/xmax lock state: %w", err)
				return
			}
			defer lockRows.Close()

			var checked int
			var orderedFromDB []string
			for lockRows.Next() {
				var id int64
				var oid string
				var insertedByCurrentTx, lockedByCurrentTx bool
				if err := lockRows.Scan(&id, &oid, &insertedByCurrentTx, &lockedByCurrentTx); err != nil {
					hookErr = fmt.Errorf("scan MVCC xmin/xmax lock state: %w", err)
					return
				}
				if !insertedByCurrentTx {
					hookErr = fmt.Errorf("trigger-created quarantine row id=%d (%s) was NOT inserted by current tx (xmin != pg_current_xact_id()::xid)", id, oid)
					return
				}
				if !lockedByCurrentTx {
					hookErr = fmt.Errorf("trigger-created quarantine row id=%d (%s) was NOT locked by current tx (xmax != pg_current_xact_id()::xid; LIMIT 1 or missing FOR UPDATE regression)", id, oid)
					return
				}
				orderedFromDB = append(orderedFromDB, oid)
				checked++
			}
			if checked != 2 {
				hookErr = fmt.Errorf("expected 2/2 rows verified inserted and locked by current tx, got %d", checked)
				return
			}
			if orderedFromDB[0] != lockedOrders[0] || orderedFromDB[1] != lockedOrders[1] {
				hookErr = fmt.Errorf("deterministic (created_at ASC, id ASC) order mismatch: repo=%v db=%v", lockedOrders, orderedFromDB)
				return
			}
		}

		_, _, _, cErr := intentRepo.ClaimInitiatingIntent(
			scopedD,
			tenantD,
			[]uuid.UUID{dueD1, dueD2},
			[]int64{1500000, 1200000},
			2700000,
			"ord_t3_post_new_"+uuid.New().String()[:6],
			time.Minute,
		)
		if !hookCalled {
			t.Fatalf("expected afterPostSupersessionQuarantineLock hook to run (initial check should not have intercepted)")
		}
		if hookErr != nil {
			t.Fatalf("post-supersession MVCC multi-row lock proof failed: %v", hookErr)
		}
		if !errors.Is(cErr, ErrPaymentIntentQuarantinePending) {
			t.Fatalf("post-supersession ClaimInitiatingIntent want ErrPaymentIntentQuarantinePending, got %v", cErr)
		}

		// Verify BOTH created intents were superseded and BOTH quarantine rows committed durably
		var supersededCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payment_intents WHERE property_id = $1 AND status = 'superseded'`, propD).Scan(&supersededCount); err != nil || supersededCount != 2 {
			t.Fatalf("expected 2 superseded intents, got %d (err=%v)", supersededCount, err)
		}
		var initiatingCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payment_intents WHERE property_id = $1 AND status = 'initiating'`, propD).Scan(&initiatingCount); err != nil || initiatingCount != 0 {
			t.Fatalf("expected 0 initiating intents created while quarantined, got %d (err=%v)", initiatingCount, err)
		}

		qRows, err := pool.Query(ctx, `
			SELECT id, provider_order_id
			FROM public.payment_intent_quarantine
			WHERE property_id = $1 AND status <> 'resolved'
			ORDER BY created_at ASC, id ASC
		`, propD)
		if err != nil {
			t.Fatalf("query post-supersession quarantine rows: %v", err)
		}
		defer qRows.Close()
		var gotOrders []string
		for qRows.Next() {
			var qID int64
			var oid string
			if err := qRows.Scan(&qID, &oid); err != nil {
				t.Fatalf("scan post-supersession quarantine row: %v", err)
			}
			gotOrders = append(gotOrders, oid)
		}
		if len(gotOrders) != 2 {
			t.Fatalf("expected 2 trigger-created quarantine rows, got %d (%v)", len(gotOrders), gotOrders)
		}
		if !strings.Contains(cErr.Error(), gotOrders[0]) {
			t.Fatalf("expected post-supersession error %q to reference deterministic first order %q (all=%v)", cErr.Error(), gotOrders[0], gotOrders)
		}
	})

	t.Run("C8_production_crisis_concurrent_supersession_bulk_confirm_and_cleanup", func(t *testing.T) {
		propE, _, tenantE, dueE1 := seedT1PropertyAndOwner(t, ctx, pool, "t3C8crisis")
		dueE2 := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status)
			VALUES ($1, $2, $3, $4, 'rent', 1200000, 1200000, '2027-01-01', '2027-01-31', '2027-01-05', 'pending')
		`, dueE2, propE, tenantE, "CR"+dueE2.String()[:6]); err != nil {
			t.Fatalf("seed dueE2: %v", err)
		}
		for i, did := range []uuid.UUID{dueE1, dueE2} {
			piID := uuid.New()
			oid := fmt.Sprintf("ord_t3_crisis_%d_%s", i, uuid.New().String()[:6])
			amt := int64(1500000)
			if i == 1 {
				amt = 1200000
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO public.payment_intents (id, property_id, due_id, provider, provider_order_id, payment_session_id, amount_paise, status, expires_at)
				VALUES ($1, $2, $3, 'cashfree', $4, 'sess_crisis', $5, 'created', NOW() + INTERVAL '5 seconds')
			`, piID, propE, did, oid, amt); err != nil {
				t.Fatalf("seed crisis intent %d: %v", i, err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO public.payment_intent_dues (payment_intent_id, due_id, amount_paise, status)
				VALUES ($1, $2, $3, 'created')
			`, piID, did, amt); err != nil {
				t.Fatalf("seed crisis intent_due %d: %v", i, err)
			}
		}

		intentRepo := NewPaymentIntentRepo(pool)
		scopedE := requestscope.WithPropertyID(ctx, propE)

		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		start := make(chan struct{})

		// 2 concurrent ClaimInitiatingIntent calls superseding / checking quarantine
		for i := 0; i < 2; i++ {
			idx := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _, _, err := intentRepo.ClaimInitiatingIntent(
					scopedE, tenantE, []uuid.UUID{dueE1, dueE2}, []int64{1500000, 1200000}, 2700000,
					fmt.Sprintf("ord_crisis_claim_%d_%s", idx, uuid.New().String()[:6]), time.Minute,
				)
				if !errors.Is(err, ErrPaymentIntentQuarantinePending) {
					errCh <- fmt.Errorf("ClaimInitiatingIntent %d want ErrPaymentIntentQuarantinePending, got %v", idx, err)
				}
			}()
		}

		// 2 concurrent owner bulk-confirm lock + fencing checks (must see either active created intent or quarantine — NEVER unblocked!)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				err := WithinPropertyTx(scopedE, pool, propE, func(tx pgx.Tx) error {
					txRepo := repo.WithTx(tx)
					if _, err := txRepo.LockTenantsAndDues(scopedE, propE, []uuid.UUID{tenantE}, []uuid.UUID{dueE1, dueE2}); err != nil {
						return err
					}
					blocked, err := txRepo.FindBlockingDueIDs(scopedE, []uuid.UUID{dueE1, dueE2})
					if err != nil {
						return err
					}
					if len(blocked) != 2 {
						return fmt.Errorf("expected both dues blocked during crisis, got %v", blocked)
					}
					return nil
				})
				if err != nil {
					errCh <- err
				}
			}()
		}

		// 2 concurrent maintenance cleanup sweeps
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if _, _, err := repo.ExpireAndCleanup(ctx); err != nil {
					errCh <- fmt.Errorf("concurrent ExpireAndCleanup: %w", err)
				}
			}()
		}

		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent C8 crisis test failed: %v", err)
		}
	})
}
