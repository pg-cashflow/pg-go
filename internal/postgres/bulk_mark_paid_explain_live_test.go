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
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

// TestBulkMarkPaid_ExplainAnalyzeBuffers_LivePG measures actual PostgreSQL 17.4
// EXPLAIN (ANALYZE, BUFFERS) plans against a bounded realistic baseline:
// 50 properties, 10,000 bulk_mark_paid_batches, 5,000 payment_intents, and
// 1,000 payment_intent_quarantine rows, using ONLY existing indexes from
// migrations 001-198 (no speculative indexes, no enable_seqscan overrides).
// Every fixture is scoped to a unique runID and removed transactionally via
// t.Cleanup so repeated executions (-count=2) against the same DB stay clean.
func TestBulkMarkPaid_ExplainAnalyzeBuffers_LivePG(t *testing.T) {
	ctx, cancel, pool, _ := openT1LivePool(t)
	defer cancel()

	runID := uuid.NewString()[:8]
	phoneBase := 100000 + int(time.Now().UnixNano()%800000)

	propIDs := make([]uuid.UUID, 50)
	ownerIDs := make([]uuid.UUID, 50)
	dueIDs := make([]uuid.UUID, 50)
	for i := 0; i < 50; i++ {
		propIDs[i] = uuid.New()
		ownerIDs[i] = uuid.New()
		dueIDs[i] = uuid.New()
	}

	// Register transactional cleanup BEFORE seeding so even partial failures clean up;
	// pool.Close() runs at the end of this cleanup so pool remains open during cleanup.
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

		// Disable ONLY the named lifecycle trigger inside this single transaction
		// (FK triggers and CHECK constraints remain enabled).
		if _, err := tx.Exec(cleanCtx, `ALTER TABLE public.bulk_mark_paid_batches DISABLE TRIGGER trg_bulk_mark_paid_batches_lifecycle`); err != nil {
			t.Errorf("cleanup disable lifecycle trigger: %v", err)
			return
		}

		// Delete ONLY records belonging to this run's generated property_ids in dependency order
		for _, stmt := range []string{
			`DELETE FROM public.payment_intent_quarantine WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.payment_intent_dues WHERE payment_intent_id IN (SELECT id FROM public.payment_intents WHERE property_id = ANY($1::uuid[]))`,
			`DELETE FROM public.payment_intents WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.payment_allocations WHERE payment_id IN (SELECT id FROM public.payments WHERE property_id = ANY($1::uuid[]))`,
			`DELETE FROM public.payments WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.bulk_mark_paid_batches WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.dues WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.tenants WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.users WHERE property_id = ANY($1::uuid[])`,
			`DELETE FROM public.properties WHERE id = ANY($1::uuid[])`,
		} {
			if _, err := tx.Exec(cleanCtx, stmt, propIDs); err != nil {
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

		// Post-commit verification: trigger enabled ('O') and 0 residual rows for this run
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
		if err := pool.QueryRow(cleanCtx, `SELECT COUNT(*) FROM public.bulk_mark_paid_batches WHERE property_id = ANY($1::uuid[])`, propIDs).Scan(&remaining); err != nil || remaining != 0 {
			t.Errorf("expected 0 remaining bulk_mark_paid_batches for run %s, got %d (err=%v)", runID, remaining, err)
		}
	})

	// Seed 50 properties, 50 owners, 50 tenants, 50 dues
	for i := 0; i < 50; i++ {
		tenantID := uuid.New()
		ownerPhone := fmt.Sprintf("+9177%02d%06d", i, phoneBase)
		tenantPhone := fmt.Sprintf("+9178%02d%06d", i, phoneBase)
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
			VALUES ($1, $2, 'Addr', $3, 'exp@upi', 'Exp Owner', 'exp@test.com', $4)
		`, propIDs[i], fmt.Sprintf("ExpProp-%s-%02d", runID, i), ownerPhone, fmt.Sprintf("E%s%02d", propIDs[i].String()[:5], i)); err != nil {
			t.Fatalf("seed prop %d: %v", i, err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO public.users (id, phone, role, property_id) VALUES ($1, $2, 'owner', $3)`, ownerIDs[i], ownerPhone, propIDs[i]); err != nil {
			t.Fatalf("seed owner %d: %v", i, err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO public.tenants (id, property_id, name, phone, rent_amount, status) VALUES ($1, $2, $3, $4, 1500000, 'active')`, tenantID, propIDs[i], fmt.Sprintf("ExpTenant-%s-%02d", runID, i), tenantPhone); err != nil {
			t.Fatalf("seed tenant %d: %v", i, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status)
			VALUES ($1, $2, $3, $4, 'rent', 1500000, 1500000, '2026-12-01', '2026-12-31', '2026-12-05', 'pending')
		`, dueIDs[i], propIDs[i], tenantID, fmt.Sprintf("D%s%02d", dueIDs[i].String()[:5], i)); err != nil {
			t.Fatalf("seed due %d: %v", i, err)
		}
	}

	batchPrefix := "bulk_exp_" + runID + "_"
	orderPrefix := "ord_exp_" + runID + "_"

	// Bulk-seed 10,000 bulk_mark_paid_batches across the 50 properties:
	//   1..6500   -> confirmed (expires_at > NOW(), then confirmed)
	//   6501..8000 -> expired (> 90 days old: eligible for global cleanup)
	//   8001..9000 -> expired (10..60 days old: premature, must be preserved)
	//   9001..9500 -> previewed (-2h..-24h: stale, eligible for expiration)
	//   9501..9800 -> previewed (+1m..+10m: fresh)
	//   9801..10000 -> conflicted (-120 days)
	if _, err := pool.Exec(ctx, `
		WITH props AS (
			SELECT id AS property_id, row_number() OVER () - 1 AS idx FROM unnest($1::uuid[]) AS id
		),
		owners AS (
			SELECT id AS owner_id, row_number() OVER () - 1 AS idx FROM unnest($2::uuid[]) AS id
		),
		dues_list AS (
			SELECT id AS due_id, row_number() OVER () - 1 AS idx FROM unnest($3::uuid[]) AS id
		),
		gs AS (
			SELECT g, (g % 50) AS idx FROM generate_series(1, 10000) AS g
		)
		INSERT INTO public.bulk_mark_paid_batches
			(batch_ref, property_id, actor_user_id, status, due_ids, snapshot_items, payload_hash, expected_total_paise, expires_at)
		SELECT
			$4 || gs.g,
			p.property_id,
			o.owner_id,
			'previewed',
			ARRAY[d.due_id],
			'[]'::jsonb,
			'hash_' || $4 || gs.g,
			1500000,
			CASE
				WHEN gs.g <= 6500 THEN NOW() + INTERVAL '10 minutes'
				WHEN gs.g <= 8000 THEN NOW() - INTERVAL '95 days'
				WHEN gs.g <= 9000 THEN NOW() - INTERVAL '30 days'
				WHEN gs.g <= 9500 THEN NOW() - INTERVAL '3 hours'
				WHEN gs.g <= 9800 THEN NOW() + INTERVAL '5 minutes'
				ELSE NOW() - INTERVAL '120 days'
			END
		FROM gs
		JOIN props p ON p.idx = gs.idx
		JOIN owners o ON o.idx = gs.idx
		JOIN dues_list d ON d.idx = gs.idx
	`, propIDs, ownerIDs, dueIDs, batchPrefix); err != nil {
		t.Fatalf("seed 10000 batches: %v", err)
	}

	prefixLen := len(batchPrefix) + 1
	if _, err := pool.Exec(ctx, `
		UPDATE public.bulk_mark_paid_batches
		SET status = 'confirmed',
		    idempotency_key = 'idem_' || batch_ref,
		    request_fingerprint = 'fp_' || batch_ref,
		    settled_count = 1,
		    total_settled_paise = 1500000,
		    committed_response_json = '{"ok":true}'::jsonb,
		    confirmed_at = NOW()
		WHERE property_id = ANY($1::uuid[])
		  AND substring(batch_ref FROM $2::int)::int <= 6500
	`, propIDs, prefixLen); err != nil {
		t.Fatalf("transition 6500 confirmed batches: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE public.bulk_mark_paid_batches
		SET status = 'expired'
		WHERE property_id = ANY($1::uuid[])
		  AND substring(batch_ref FROM $2::int)::int BETWEEN 6501 AND 9000
	`, propIDs, prefixLen); err != nil {
		t.Fatalf("transition 2500 expired batches: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE public.bulk_mark_paid_batches
		SET status = 'conflicted'
		WHERE property_id = ANY($1::uuid[])
		  AND substring(batch_ref FROM $2::int)::int > 9800
	`, propIDs, prefixLen); err != nil {
		t.Fatalf("transition 200 conflicted batches: %v", err)
	}

	// Bulk-seed 5,000 payment_intents (4,950 historical expired/failed/superseded + 50 active created)
	if _, err := pool.Exec(ctx, `
		WITH props AS (
			SELECT id AS property_id, row_number() OVER () - 1 AS idx FROM unnest($1::uuid[]) AS id
		),
		dues_list AS (
			SELECT id AS due_id, row_number() OVER () - 1 AS idx FROM unnest($2::uuid[]) AS id
		),
		gs AS (
			SELECT g, (g % 50) AS idx FROM generate_series(1, 5000) AS g
		)
		INSERT INTO public.payment_intents
			(id, property_id, due_id, provider, provider_order_id, amount_paise, status, expires_at)
		SELECT
			gen_random_uuid(),
			p.property_id,
			d.due_id,
			'cashfree',
			$3 || gs.g,
			1500000,
			CASE
				WHEN gs.g <= 50 THEN 'created'
				WHEN gs.g % 3 = 0 THEN 'superseded'
				WHEN gs.g % 3 = 1 THEN 'expired'
				ELSE 'failed'
			END,
			NOW() + INTERVAL '10 minutes'
		FROM gs
		JOIN props p ON p.idx = gs.idx
		JOIN dues_list d ON d.idx = gs.idx
	`, propIDs, dueIDs, orderPrefix); err != nil {
		t.Fatalf("seed 5000 payment_intents: %v", err)
	}

	// Bulk-seed 1,000 payment_intent_quarantine rows (950 resolved, 50 pending)
	if _, err := pool.Exec(ctx, `
		WITH sup AS (
			SELECT id, property_id, due_id, provider_order_id, row_number() OVER () AS rn
			FROM public.payment_intents
			WHERE property_id = ANY($1::uuid[])
			  AND status = 'superseded'
			LIMIT 1000
		)
		INSERT INTO public.payment_intent_quarantine
			(payment_intent_id, due_id, property_id, provider_order_id, amount_paise, original_status, quarantine_reason, due_ids, status)
		SELECT
			id,
			due_id,
			property_id,
			provider_order_id,
			1500000,
			'created',
			'explain_baseline',
			ARRAY[due_id],
			CASE WHEN rn <= 50 THEN 'pending' ELSE 'resolved' END
		FROM sup
	`, propIDs); err != nil {
		t.Fatalf("seed 1000 payment_intent_quarantine: %v", err)
	}

	// Verify exact baseline counts for this run before running ANALYZE
	var batchCnt, intentCnt, quarCnt int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.bulk_mark_paid_batches WHERE property_id = ANY($1::uuid[])`, propIDs).Scan(&batchCnt)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payment_intents WHERE property_id = ANY($1::uuid[])`, propIDs).Scan(&intentCnt)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payment_intent_quarantine WHERE property_id = ANY($1::uuid[])`, propIDs).Scan(&quarCnt)
	if batchCnt != 10000 || intentCnt != 5000 || quarCnt != 1000 {
		t.Fatalf("baseline row count mismatch: batches=%d intents=%d quarantine=%d (want 10000/5000/1000)", batchCnt, intentCnt, quarCnt)
	}

	// Run ANALYZE on all target tables before capturing plans
	if _, err := pool.Exec(ctx, `ANALYZE public.bulk_mark_paid_batches, public.payment_intents, public.payment_intent_dues, public.payment_intent_quarantine`); err != nil {
		t.Fatalf("ANALYZE failed: %v", err)
	}

	errRollbackExplain := errors.New("rollback explain tx")

	runExplainInTx := func(tx pgx.Tx, name, wantRole, wantProp, sqlQuery string, args ...any) string {
		t.Helper()
		var curRole, curProp string
		if err := tx.QueryRow(ctx, `SELECT CURRENT_USER::text, COALESCE(current_setting('app.current_property_id', true), '')`).Scan(&curRole, &curProp); err != nil {
			t.Fatalf("%s inspect role/setting: %v", name, err)
		}
		if curRole != wantRole {
			t.Fatalf("%s role = %q, want %q", name, curRole, wantRole)
		}
		if curProp != wantProp {
			t.Fatalf("%s app.current_property_id = %q, want %q", name, curProp, wantProp)
		}

		rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+sqlQuery, args...)
		if err != nil {
			t.Fatalf("%s explain failed: %v", name, err)
		}
		var lines []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				rows.Close()
				t.Fatalf("%s scan plan: %v", name, err)
			}
			lines = append(lines, line)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatalf("%s rows err: %v", name, err)
		}
		plan := strings.Join(lines, "\n")
		t.Logf("\n=== EXPLAIN (ANALYZE, BUFFERS) [%s | role=%s | app.current_property_id=%q] ===\n%s\n", name, curRole, curProp, plan)
		return plan
	}

	// 1. Stale-preview expiration (UPDATE under WithinMaintTx as pgapp_maint with property unset, rolled back)
	if err := WithinMaintTx(ctx, pool, "explain_stale_preview", func(tx pgx.Tx) error {
		runExplainInTx(
			tx,
			"1_stale_preview_expiration",
			"pgapp_maint",
			"",
			`UPDATE public.bulk_mark_paid_batches
			 SET status = 'expired'
			 WHERE status = 'previewed'
			   AND expires_at < statement_timestamp() - INTERVAL '1 hour'`,
		)
		return errRollbackExplain
	}); !errors.Is(err, errRollbackExplain) {
		t.Fatalf("explain 1 unexpected err: %v", err)
	}

	// 2. Global 90-day expired-batch deletion (DELETE under WithinMaintTx as pgapp_maint with property unset, rolled back)
	if err := WithinMaintTx(ctx, pool, "explain_global_90d_delete", func(tx pgx.Tx) error {
		runExplainInTx(
			tx,
			"2_global_90d_expired_deletion",
			"pgapp_maint",
			"",
			`DELETE FROM public.bulk_mark_paid_batches
			 WHERE status = 'expired'
			   AND expires_at <= statement_timestamp() - INTERVAL '90 days'`,
		)
		return errRollbackExplain
	}); !errors.Is(err, errRollbackExplain) {
		t.Fatalf("explain 2 unexpected err: %v", err)
	}

	// 3 & 4. Blocking payment-intent & unresolved quarantine lookups under WithinPropertyTx as pgapp_app
	sampleDues := dueIDs[:5]
	scopedAppCtx := requestscope.WithPropertyID(ctx, propIDs[0])
	if err := WithinPropertyTx(scopedAppCtx, pool, propIDs[0], func(tx pgx.Tx) error {
		runExplainInTx(
			tx,
			"3_blocking_payment_intent_lookup",
			"pgapp_app",
			propIDs[0].String(),
			`SELECT pi.id, pi.due_id, pi.status
			 FROM public.payment_intents pi
			 WHERE pi.status NOT IN ('expired', 'failed', 'superseded')
			   AND (
				pi.due_id = ANY($1::uuid[])
				OR pi.id IN (SELECT payment_intent_id FROM public.payment_intent_dues WHERE due_id = ANY($1::uuid[]))
			   )
			 ORDER BY pi.id ASC
			 FOR UPDATE`,
			sampleDues,
		)
		runExplainInTx(
			tx,
			"4_unresolved_quarantine_lookup",
			"pgapp_app",
			propIDs[0].String(),
			`SELECT id, due_ids
			 FROM public.payment_intent_quarantine
			 WHERE status <> 'resolved' AND due_ids && $1::uuid[]
			 ORDER BY created_at ASC, id ASC
			 FOR UPDATE`,
			sampleDues,
		)
		return errRollbackExplain
	}); !errors.Is(err, errRollbackExplain) {
		t.Fatalf("explain 3/4 unexpected err: %v", err)
	}
}
