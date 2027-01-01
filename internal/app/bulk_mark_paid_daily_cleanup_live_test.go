package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestRunDailyCleanup_FencedLeaseCancellationAndRetentionMatrix_LivePG(t *testing.T) {
	dsn := testutil.RequireValidatedDB(t, 5*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New failed: %v", err)
	}

	if err := postgres.Migrate(ctx, pool, "../../migrations"); err != nil {
		pool.Close()
		t.Fatalf("migrate failed: %v", err)
	}

	// Verify migrated pgapp_maint role exists with least-privilege attributes and is settable (strictly read-only; never grant privileges or memberships here).
	var rolSuper, rolBypassRLS, canSet bool
	if err := pool.QueryRow(ctx, `
		SELECT rolsuper, rolbypassrls, pg_has_role(current_user, 'pgapp_maint', 'SET')
		FROM pg_roles WHERE rolname = 'pgapp_maint'
	`).Scan(&rolSuper, &rolBypassRLS, &canSet); err != nil {
		pool.Close()
		t.Fatalf("required migrated role pgapp_maint missing or unreadable (run migrations first): %v", err)
	}
	if rolSuper || rolBypassRLS {
		pool.Close()
		t.Fatalf("role pgapp_maint must be NOSUPERUSER NOBYPASSRLS (rolsuper=%v, rolbypassrls=%v)", rolSuper, rolBypassRLS)
	}
	if !canSet {
		pool.Close()
		t.Fatalf("current_user cannot SET ROLE pgapp_maint; check test connection privileges")
	}

	runID := uuid.NewString()[:8]
	phoneSeq := 10000000 + int(time.Now().UnixNano()%80000000)
	ownerPhone := fmt.Sprintf("+9191%08d", phoneSeq)
	tenantPhone := fmt.Sprintf("+9192%08d", phoneSeq)

	propID := uuid.New()
	ownerID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()

	// Safeguarded transactional cleanup scoped strictly to propID; pool closes after cleanup.
	t.Cleanup(func() {
		defer pool.Close()
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanCancel()

		tx, err := pool.Begin(cleanCtx)
		if err != nil {
			t.Errorf("cleanup begin tx: %v", err)
			return
		}
		defer func() { _ = tx.Rollback(cleanCtx) }()

		var dbName, curUser, tableOwner, trigEnabled string
		if err := tx.QueryRow(cleanCtx, `
			SELECT
				current_database(),
				CURRENT_USER::text,
				pg_get_userbyid(c.relowner)::text,
				t.tgenabled::text
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_trigger t ON t.tgrelid = c.oid
			WHERE n.nspname = 'public'
			  AND c.relname = 'bulk_mark_paid_batches'
			  AND t.tgname = 'trg_bulk_mark_paid_batches_lifecycle'
		`).Scan(&dbName, &curUser, &tableOwner, &trigEnabled); err != nil {
			t.Errorf("cleanup inspect db/owner/trigger: %v", err)
			return
		}
		if dbName != "pg_test" && dbName != "pg_cashflow_test" {
			t.Errorf("cleanup refused on non-test database %q", dbName)
			return
		}
		if curUser != tableOwner {
			t.Errorf("cleanup role %q does not own bulk_mark_paid_batches (owner=%q)", curUser, tableOwner)
			return
		}
		if trigEnabled != "O" {
			t.Errorf("expected trg_bulk_mark_paid_batches_lifecycle enabled ('O') before cleanup, got %q", trigEnabled)
			return
		}

		if _, err := tx.Exec(cleanCtx, `ALTER TABLE public.bulk_mark_paid_batches DISABLE TRIGGER trg_bulk_mark_paid_batches_lifecycle`); err != nil {
			t.Errorf("cleanup disable lifecycle trigger: %v", err)
			return
		}

		// Delete dependent payment_allocations and payments BEFORE batches; FK triggers remain enabled.
		for _, stmt := range []string{
			`DELETE FROM public.payment_allocations WHERE payment_id IN (SELECT id FROM public.payments WHERE property_id = $1)`,
			`DELETE FROM public.payments WHERE property_id = $1`,
			`DELETE FROM public.bulk_mark_paid_batches WHERE property_id = $1`,
			`DELETE FROM public.dues WHERE property_id = $1`,
			`DELETE FROM public.tenants WHERE property_id = $1`,
			`DELETE FROM public.users WHERE property_id = $1`,
			`DELETE FROM public.properties WHERE id = $1`,
		} {
			if _, err := tx.Exec(cleanCtx, stmt, propID); err != nil {
				t.Errorf("cleanup exec %q: %v", stmt, err)
				return
			}
		}

		if _, err := tx.Exec(cleanCtx, `ALTER TABLE public.bulk_mark_paid_batches ENABLE TRIGGER trg_bulk_mark_paid_batches_lifecycle`); err != nil {
			t.Errorf("cleanup re-enable lifecycle trigger: %v", err)
			return
		}

		var trigBeforeCommit string
		if err := tx.QueryRow(cleanCtx, `
			SELECT t.tgenabled::text
			FROM pg_trigger t
			JOIN pg_class c ON c.oid = t.tgrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = 'bulk_mark_paid_batches' AND t.tgname = 'trg_bulk_mark_paid_batches_lifecycle'
		`).Scan(&trigBeforeCommit); err != nil || trigBeforeCommit != "O" {
			t.Errorf("cleanup trigger state before commit = %q (err=%v), want 'O'", trigBeforeCommit, err)
			return
		}

		if err := tx.Commit(cleanCtx); err != nil {
			t.Errorf("cleanup commit: %v", err)
			return
		}

		var trigAfter string
		if err := pool.QueryRow(cleanCtx, `
			SELECT t.tgenabled::text
			FROM pg_trigger t
			JOIN pg_class c ON c.oid = t.tgrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = 'bulk_mark_paid_batches' AND t.tgname = 'trg_bulk_mark_paid_batches_lifecycle'
		`).Scan(&trigAfter); err != nil || trigAfter != "O" {
			t.Errorf("post-commit lifecycle trigger state = %q (err=%v), want 'O'", trigAfter, err)
		}
		var remaining int
		if err := pool.QueryRow(cleanCtx, `SELECT COUNT(*) FROM public.bulk_mark_paid_batches WHERE property_id = $1`, propID).Scan(&remaining); err != nil || remaining != 0 {
			t.Errorf("expected 0 remaining bulk_mark_paid_batches for propID %s, got %d (err=%v)", propID, remaining, err)
		}
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO public.properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, $2, 'Addr', $3, 'daily@upi', 'Daily Owner', 'daily@test.com', $4)
	`, propID, "T3 Daily Prop "+runID, ownerPhone, "DL"+propID.String()[:6]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO public.users (id, phone, role, property_id) VALUES ($1, $2, 'owner', $3)`, ownerID, ownerPhone, propID); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO public.tenants (id, property_id, name, phone, rent_amount, status) VALUES ($1, $2, $3, $4, 1500000, 'active')`, tenantID, propID, "Tenant Daily "+runID, tenantPhone); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status)
		VALUES ($1, $2, $3, $4, 'rent', 1500000, 1500000, '2026-12-01', '2026-12-31', '2026-12-05', 'pending')
	`, dueID, propID, tenantID, "DL"+dueID.String()[:6]); err != nil {
		t.Fatalf("seed due: %v", err)
	}

	// Seed all 6 retention-matrix cases scoped to runID
	stalePreviewRef := "bulk_daily_stale_" + runID
	freshPreviewRef := "bulk_daily_fresh_" + runID
	eligibleExpRef := "bulk_daily_exp95d_" + runID
	prematureExpRef := "bulk_daily_exp10d_" + runID
	confirmedRef := "bulk_daily_conf_" + runID
	conflictedRef := "bulk_daily_cflct_" + runID
	payRefBatch := "bulk_daily_payfk_" + runID

	seedBatch := func(ref, offset string) uuid.UUID {
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `
			INSERT INTO public.bulk_mark_paid_batches
				(batch_ref, property_id, actor_user_id, status, due_ids, snapshot_items, payload_hash, expected_total_paise, expires_at)
			VALUES ($1, $2, $3, 'previewed', ARRAY[$4::uuid], '[]'::jsonb, 'hash', 1500000, NOW() + $5::interval)
			RETURNING id
		`, ref, propID, ownerID, dueID, offset).Scan(&id); err != nil {
			t.Fatalf("seed batch %s: %v", ref, err)
		}
		return id
	}

	seedBatch(stalePreviewRef, "-2 hours")
	seedBatch(freshPreviewRef, "+10 minutes")
	seedBatch(eligibleExpRef, "-95 days")
	seedBatch(prematureExpRef, "-10 days")
	seedBatch(conflictedRef, "-120 days")

	// Seed confirmed batch
	seedBatch(confirmedRef, "+10 minutes")
	if _, err := pool.Exec(ctx, `
		UPDATE public.bulk_mark_paid_batches
		SET status = 'confirmed',
		    idempotency_key = $2,
		    request_fingerprint = 'fp_daily_conf',
		    settled_count = 1,
		    total_settled_paise = 1500000,
		    committed_response_json = '{"ok":true}'::jsonb,
		    confirmed_at = NOW()
		WHERE batch_ref = $1
	`, confirmedRef, "idem_daily_conf_"+runID); err != nil {
		t.Fatalf("confirm confirmedRef: %v", err)
	}

	// Seed payment-referenced confirmed batch
	seedBatch(payRefBatch, "+10 minutes")
	if _, err := pool.Exec(ctx, `
		UPDATE public.bulk_mark_paid_batches
		SET status = 'confirmed',
		    idempotency_key = $2,
		    request_fingerprint = 'fp_daily_payfk',
		    settled_count = 1,
		    total_settled_paise = 1500000,
		    committed_response_json = '{"ok":true}'::jsonb,
		    confirmed_at = NOW()
		WHERE batch_ref = $1
	`, payRefBatch, "idem_daily_payfk_"+runID); err != nil {
		t.Fatalf("confirm payRefBatch: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.payments (id, property_id, tenant_id, due_id, amount, matched_by, provider, batch_ref)
		VALUES ($1, $2, $3, $4, 1500000, 'cash', 'manual', $5)
	`, uuid.New(), propID, tenantID, dueID, payRefBatch); err != nil {
		t.Fatalf("seed payment referencing payRefBatch: %v", err)
	}

	for _, tr := range []struct {
		ref    string
		status string
	}{
		{eligibleExpRef, "expired"},
		{prematureExpRef, "expired"},
		{conflictedRef, "conflicted"},
	} {
		if _, err := pool.Exec(ctx, `UPDATE public.bulk_mark_paid_batches SET status = $1 WHERE batch_ref = $2`, tr.status, tr.ref); err != nil {
			t.Fatalf("transition %s -> %s: %v", tr.ref, tr.status, err)
		}
	}

	silentLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	maintBulkRepo := postgres.NewBulkMarkPaidRepo(pool)

	// 1. Pre-lease cancellation: cancelled ctx before runDailyCleanup -> no lease acquired, no DB mutation.
	cancelledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if acquired := runDailyCleanup(cancelledCtx, backgroundConfig{
		maintPool:             pool,
		maintBulkMarkPaidRepo: maintBulkRepo,
		logger:                silentLogger,
	}); acquired {
		t.Fatalf("expected runDailyCleanup with pre-cancelled ctx to skip without acquiring lease")
	}

	var preStaleStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM public.bulk_mark_paid_batches WHERE batch_ref = $1`, stalePreviewRef).Scan(&preStaleStatus); err != nil || preStaleStatus != "previewed" {
		t.Fatalf("pre-cancelled run mutated stalePreviewRef: status=%q err=%v", preStaleStatus, err)
	}

	// 2. Production failure scenario: Replica A acquires fenced daily_cleanup lease;
	//    Replica B contends and MUST skip; Replica A's ctx is cancelled after lease
	//    acquisition and before financial maintenance -> A stops safely with 0 mutations;
	//    Replica B then recovers on next run and completes cleanup via pgapp_maint.
	ctxA, cancelA := context.WithCancel(ctx)
	leaseHeld := make(chan struct{})
	allowAProceed := make(chan struct{})
	replicaADone := make(chan bool, 1)

	go func() {
		acquired := runDailyCleanup(ctxA, backgroundConfig{
			maintPool:             pool,
			maintBulkMarkPaidRepo: maintBulkRepo,
			logger:                silentLogger,
			dailyCleanupAfterLeaseHook: func() {
				close(leaseHeld)
				<-allowAProceed
			},
		})
		replicaADone <- acquired
	}()

	<-leaseHeld

	// Replica B attempts runDailyCleanup while Replica A holds the fenced lease
	if acquiredB := runDailyCleanup(ctx, backgroundConfig{
		maintPool:             pool,
		maintBulkMarkPaidRepo: maintBulkRepo,
		logger:                silentLogger,
	}); acquiredB {
		t.Fatalf("Replica B acquired daily_cleanup lease concurrently while Replica A held it")
	}

	// Cancel Replica A after acquiring the lease, before ExpireAndCleanup executes
	cancelA()
	close(allowAProceed)
	if !<-replicaADone {
		t.Fatalf("expected Replica A to report lease was acquired before cancellation")
	}

	// Verify ZERO mutations occurred during Replica A's cancelled run
	var midStaleStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM public.bulk_mark_paid_batches WHERE batch_ref = $1`, stalePreviewRef).Scan(&midStaleStatus); err != nil || midStaleStatus != "previewed" {
		t.Fatalf("post-lease cancelled Replica A mutated stalePreviewRef: status=%q err=%v", midStaleStatus, err)
	}
	var midEligibleCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.bulk_mark_paid_batches WHERE batch_ref = $1`, eligibleExpRef).Scan(&midEligibleCount); err != nil || midEligibleCount != 1 {
		t.Fatalf("post-lease cancelled Replica A deleted eligibleExpRef: count=%d err=%v", midEligibleCount, err)
	}

	// 3. Recovery: Replica B now runs runDailyCleanup cleanly via pgapp_maint
	if acquiredB2 := runDailyCleanup(ctx, backgroundConfig{
		maintPool:             pool,
		maintBulkMarkPaidRepo: maintBulkRepo,
		logger:                silentLogger,
	}); !acquiredB2 {
		t.Fatalf("Replica B failed to acquire daily_cleanup lease after Replica A released it")
	}

	// 4. Assert actual DB state for all 6 retention-matrix cases
	assertStatus := func(ref, want string) {
		t.Helper()
		var got string
		if err := pool.QueryRow(ctx, `SELECT status FROM public.bulk_mark_paid_batches WHERE batch_ref = $1`, ref).Scan(&got); err != nil {
			t.Fatalf("batch %s missing or query failed (want %q): %v", ref, want, err)
		}
		if got != want {
			t.Fatalf("batch %s status = %q, want %q", ref, got, want)
		}
	}

	assertStatus(stalePreviewRef, "expired")
	assertStatus(freshPreviewRef, "previewed")
	assertStatus(prematureExpRef, "expired")
	assertStatus(confirmedRef, "confirmed")
	assertStatus(conflictedRef, "conflicted")
	assertStatus(payRefBatch, "confirmed")

	var eligibleAfter int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.bulk_mark_paid_batches WHERE batch_ref = $1`, eligibleExpRef).Scan(&eligibleAfter); err != nil || eligibleAfter != 0 {
		t.Fatalf("expected eligibleExpRef deleted by runDailyCleanup, count=%d err=%v", eligibleAfter, err)
	}

	// 5. Isolated Payment FK (ON DELETE RESTRICT, SQLSTATE 23503) proof:
	//    Use an eligible >90d expired batch so trg_bulk_mark_paid_batches_lifecycle
	//    permits deletion, proving fk_payments_bulk_batch independently rejects it.
	t.Run("isolated_payment_fk_23503_on_eligible_expired_batch", func(t *testing.T) {
		fkTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin fk tx: %v", err)
		}
		defer func() { _ = fkTx.Rollback(ctx) }()

		expiredFKRef := "bulk_daily_expfk_" + runID
		if _, err := fkTx.Exec(ctx, `
			INSERT INTO public.bulk_mark_paid_batches
				(batch_ref, property_id, actor_user_id, status, due_ids, snapshot_items, payload_hash, expected_total_paise, expires_at)
			VALUES ($1, $2, $3, 'previewed', ARRAY[$4::uuid], '[]'::jsonb, 'hash', 1500000, NOW() - INTERVAL '95 days')
		`, expiredFKRef, propID, ownerID, dueID); err != nil {
			t.Fatalf("seed expiredFKRef: %v", err)
		}
		if _, err := fkTx.Exec(ctx, `UPDATE public.bulk_mark_paid_batches SET status = 'expired' WHERE batch_ref = $1`, expiredFKRef); err != nil {
			t.Fatalf("expire expiredFKRef: %v", err)
		}
		if _, err := fkTx.Exec(ctx, `
			INSERT INTO public.payments (id, property_id, tenant_id, due_id, amount, matched_by, provider, batch_ref)
			VALUES ($1, $2, $3, $4, 1500000, 'cash', 'manual', $5)
		`, uuid.New(), propID, tenantID, dueID, expiredFKRef); err != nil {
			t.Fatalf("seed payment referencing expiredFKRef: %v", err)
		}

		var serverVersionNum int
		if err := fkTx.QueryRow(ctx, `SELECT current_setting('server_version_num')::int`).Scan(&serverVersionNum); err != nil {
			t.Fatalf("query server_version_num: %v", err)
		}
		expectedSQLState := "23503" // PG 17 and earlier: foreign_key_violation
		if serverVersionNum >= 180000 {
			expectedSQLState = "23001" // PG 18+: restrict_violation (commit 086c84b23)
		}

		_, delErr := fkTx.Exec(ctx, `DELETE FROM public.bulk_mark_paid_batches WHERE batch_ref = $1`, expiredFKRef)
		if delErr == nil {
			t.Fatalf("expected DELETE of payment-referenced eligible expired batch %s to fail with SQLSTATE %s", expiredFKRef, expectedSQLState)
		}
		var pgErr *pgconn.PgError
		if !errors.As(delErr, &pgErr) {
			t.Fatalf("expected *pgconn.PgError (%s), got %T: %v", expectedSQLState, delErr, delErr)
		}
		if pgErr.Code != expectedSQLState {
			t.Fatalf("expected SQLSTATE %s on PostgreSQL server_version_num=%d, got %s (constraint=%q, msg=%q)", expectedSQLState, serverVersionNum, pgErr.Code, pgErr.ConstraintName, pgErr.Message)
		}
		if pgErr.ConstraintName != "fk_payments_bulk_batch" {
			t.Fatalf("expected constraint fk_payments_bulk_batch, got %q", pgErr.ConstraintName)
		}
	})
}
