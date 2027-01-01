package postgres

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	shellBlockPhoneSeq      atomic.Uint64
	errSimulatedSeedFailure = errors.New("simulated fixture seed failure")
)

type shellBlockFixture struct {
	tag          string
	propID       uuid.UUID
	ownerID      uuid.UUID
	tenantID     uuid.UUID
	dueID        uuid.UUID
	targetUserID uuid.UUID
	sourceUserID uuid.UUID
	batchID      uuid.UUID
	batchRef     string
	inviteCode   string
	dueCode      string
	projectID    string
	firebaseUID  string
	ownerPhone   string
	tenantPhone  string
	targetPhone  string
	sourcePhone  string
}

func nextShellBlockPhone(prefix string, id uuid.UUID) string {
	seq := shellBlockPhoneSeq.Add(1)
	uDigits := binary.BigEndian.Uint64(id[:8]) % 1000000
	return fmt.Sprintf("+91%s%06d%03d", prefix, uDigits, seq%1000)
}

func newShellBlockFixture(tag string) shellBlockFixture {
	propID := uuid.New()
	ownerID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	targetUserID := uuid.New()
	sourceUserID := uuid.New()
	batchID := uuid.New()

	return shellBlockFixture{
		tag:          tag,
		propID:       propID,
		ownerID:      ownerID,
		tenantID:     tenantID,
		dueID:        dueID,
		targetUserID: targetUserID,
		sourceUserID: sourceUserID,
		batchID:      batchID,
		batchRef:     "BMPB-" + batchID.String()[:12],
		inviteCode:   "T1" + propID.String()[:6],
		dueCode:      "T1" + dueID.String()[:6],
		projectID:    "test-project",
		firebaseUID:  "fb-" + sourceUserID.String(),
		ownerPhone:   nextShellBlockPhone("9", ownerID),
		tenantPhone:  nextShellBlockPhone("8", tenantID),
		targetPhone:  nextShellBlockPhone("7", targetUserID),
		sourcePhone:  nextShellBlockPhone("6", sourceUserID),
	}
}

func cleanupShellBlockFixture(t *testing.T, pool *pgxpool.Pool, f shellBlockFixture) {
	t.Helper()

	cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cleanCancel()

	tx, err := pool.Begin(cleanCtx)
	if err != nil {
		t.Errorf("cleanup begin tx: %v", err)
		return
	}
	defer func() { _ = tx.Rollback(cleanCtx) }()

	var dbName string
	if err := tx.QueryRow(cleanCtx, `SELECT current_database()`).Scan(&dbName); err != nil {
		t.Errorf("cleanup inspect current_database: %v", err)
		return
	}
	if dbName != "pg_test" && dbName != "pg_cashflow_test" {
		t.Errorf("cleanup refused on non-test database %q", dbName)
		return
	}

	var hasBatch bool
	if err := tx.QueryRow(cleanCtx, `SELECT EXISTS (SELECT 1 FROM public.bulk_mark_paid_batches WHERE id = $1)`, f.batchID).Scan(&hasBatch); err != nil {
		t.Errorf("cleanup check bulk_mark_paid_batches existence: %v", err)
		return
	}

	if hasBatch {
		var curUser, tableOwner, trigEnabled string
		if err := tx.QueryRow(cleanCtx, `
			SELECT
				CURRENT_USER::text,
				pg_get_userbyid(c.relowner)::text,
				t.tgenabled::text
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_trigger t ON t.tgrelid = c.oid
			WHERE n.nspname = 'public'
			  AND c.relname = 'bulk_mark_paid_batches'
			  AND t.tgname = 'trg_bulk_mark_paid_batches_lifecycle'
		`).Scan(&curUser, &tableOwner, &trigEnabled); err != nil {
			t.Errorf("cleanup inspect owner/trigger: %v", err)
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
	}

	deletes := []struct {
		name string
		sql  string
		args []any
	}{
		{"user_identity_audit_events", `DELETE FROM public.user_identity_audit_events WHERE firebase_project_id = $1 AND firebase_uid = $2`, []any{f.projectID, f.firebaseUID}},
		{"bulk_mark_paid_batches", `DELETE FROM public.bulk_mark_paid_batches WHERE id = $1`, []any{f.batchID}},
		{"user_identities", `DELETE FROM public.user_identities WHERE firebase_project_id = $1 AND firebase_uid = $2`, []any{f.projectID, f.firebaseUID}},
		{"dues", `DELETE FROM public.dues WHERE id = $1`, []any{f.dueID}},
		{"tenants", `DELETE FROM public.tenants WHERE id = $1`, []any{f.tenantID}},
		{"users", `DELETE FROM public.users WHERE id IN ($1, $2, $3)`, []any{f.targetUserID, f.sourceUserID, f.ownerID}},
		{"properties", `DELETE FROM public.properties WHERE id = $1`, []any{f.propID}},
	}
	for _, d := range deletes {
		if _, err := tx.Exec(cleanCtx, d.sql, d.args...); err != nil {
			t.Errorf("cleanup %s failed: %v", d.name, err)
			return
		}
	}

	if hasBatch {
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
	}

	if err := tx.Commit(cleanCtx); err != nil {
		t.Errorf("cleanup commit: %v", err)
		return
	}

	if hasBatch {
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
	}
}

func seedShellBlockFixture(ctx context.Context, pool *pgxpool.Pool, f shellBlockFixture, beforeStep func(step string) error) error {
	steps := []struct {
		name string
		sql  string
		args []any
	}{
		{
			name: "property",
			sql: `
				INSERT INTO public.properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
				VALUES ($1, $2, '123 Test St', $3, 't1@upi', 'T1 Owner', 't1@test.com', $4)
			`,
			args: []any{f.propID, "T1 Prop " + f.tag, f.ownerPhone, f.inviteCode},
		},
		{
			name: "owner",
			sql: `
				INSERT INTO public.users (id, phone, role, property_id)
				VALUES ($1, $2, 'owner', $3)
			`,
			args: []any{f.ownerID, f.ownerPhone, f.propID},
		},
		{
			name: "tenant",
			sql: `
				INSERT INTO public.tenants (id, property_id, name, phone, rent_amount, status)
				VALUES ($1, $2, $3, $4, 1500000, 'active')
			`,
			args: []any{f.tenantID, f.propID, "T1 Tenant " + f.tag, f.tenantPhone},
		},
		{
			name: "due",
			sql: `
				INSERT INTO public.dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status)
				VALUES ($1, $2, $3, $4, 'rent', 1500000, 1500000, '2026-12-01', '2026-12-31', '2026-12-05', 'pending')
			`,
			args: []any{f.dueID, f.propID, f.tenantID, f.dueCode},
		},
		{
			name: "target_source_users",
			sql: `
				INSERT INTO public.users (id, phone, role)
				VALUES ($1, $2, 'owner'), ($3, $4, 'owner')
			`,
			args: []any{f.targetUserID, f.targetPhone, f.sourceUserID, f.sourcePhone},
		},
		{
			name: "user_identity",
			sql: `
				INSERT INTO public.user_identities (user_id, firebase_project_id, firebase_uid, provider, status, link_method, last_authenticated_at)
				VALUES ($1, $2, $3, 'firebase', 'active', 'firebase_link', NOW())
			`,
			args: []any{f.sourceUserID, f.projectID, f.firebaseUID},
		},
		{
			name: "bulk_mark_paid_batch",
			sql: `
				INSERT INTO public.bulk_mark_paid_batches (
					id, batch_ref, property_id, actor_user_id, status, due_ids,
					snapshot_items, payload_hash, expected_total_paise, expires_at
				) VALUES (
					$1, $2, $3, $4, 'previewed', ARRAY[$5::uuid],
					'[{"due_id":"seed"}]'::jsonb, repeat('a', 64), 1500000, NOW() + INTERVAL '1 hour'
				)
			`,
			args: []any{f.batchID, f.batchRef, f.propID, f.sourceUserID, f.dueID},
		},
	}

	for _, s := range steps {
		if beforeStep != nil {
			if err := beforeStep(s.name); err != nil {
				return fmt.Errorf("before %s: %w", s.name, err)
			}
		}
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			return fmt.Errorf("seed %s: %w", s.name, err)
		}
	}
	return nil
}

func assertShellBlockFixtureAbsent(t *testing.T, ctx context.Context, pool *pgxpool.Pool, f shellBlockFixture) {
	t.Helper()

	checks := []struct {
		table string
		sql   string
		args  []any
	}{
		{
			table: "bulk_mark_paid_batches",
			sql:   `SELECT COUNT(*) FROM public.bulk_mark_paid_batches WHERE id = $1 OR property_id = $2 OR actor_user_id = $3`,
			args:  []any{f.batchID, f.propID, f.sourceUserID},
		},
		{
			table: "user_identities",
			sql:   `SELECT COUNT(*) FROM public.user_identities WHERE (firebase_project_id = $1 AND firebase_uid = $2) OR user_id IN ($3, $4, $5)`,
			args:  []any{f.projectID, f.firebaseUID, f.targetUserID, f.sourceUserID, f.ownerID},
		},
		{
			table: "dues",
			sql:   `SELECT COUNT(*) FROM public.dues WHERE id = $1 OR property_id = $2 OR tenant_id = $3`,
			args:  []any{f.dueID, f.propID, f.tenantID},
		},
		{
			table: "tenants",
			sql:   `SELECT COUNT(*) FROM public.tenants WHERE id = $1 OR property_id = $2`,
			args:  []any{f.tenantID, f.propID},
		},
		{
			table: "users",
			sql:   `SELECT COUNT(*) FROM public.users WHERE id IN ($1, $2, $3) OR property_id = $4`,
			args:  []any{f.targetUserID, f.sourceUserID, f.ownerID, f.propID},
		},
		{
			table: "properties",
			sql:   `SELECT COUNT(*) FROM public.properties WHERE id = $1`,
			args:  []any{f.propID},
		},
	}

	for _, c := range checks {
		var cnt int
		if err := pool.QueryRow(ctx, c.sql, c.args...).Scan(&cnt); err != nil {
			t.Fatalf("count %s for cleanup verification: %v", c.table, err)
		}
		if cnt != 0 {
			t.Fatalf("expected 0 remaining %s rows after cleanup, got %d", c.table, cnt)
		}
	}
}

// TestMergeUserIdentityAtomic_BlockedByBulkMarkPaidBatch_UnderMaintRole proves
// end-to-end against live PostgreSQL that:
//  1. pgapp_maint can see a cross-property bulk_mark_paid_batches row when app.current_property_id is unset.
//  2. MergeUserIdentityAtomic (executed via NewUserRepo(pool) as in production) succeeds on an
//     unblocked shell user control fixture without bulk_mark_paid_batches rows, transferring the identity.
//  3. MergeUserIdentityAtomic returns ErrIdentityAlreadyLinked when the source shell user is
//     referenced by bulk_mark_paid_batches.actor_user_id, leaving identity ownership unchanged.
func TestMergeUserIdentityAtomic_BlockedByBulkMarkPaidBatch_UnderMaintRole(t *testing.T) {
	ctx, cancel, pool, _ := openT1LivePool(t)
	ctrlFixture := newShellBlockFixture("shell-ctrl")
	f := newShellBlockFixture("shell-block")

	// Register cleanup BEFORE any fixture INSERT so even partial seeding failures clean up.
	t.Cleanup(func() {
		defer cancel()
		defer pool.Close()
		cleanupShellBlockFixture(t, pool, f)
		cleanupShellBlockFixture(t, pool, ctrlFixture)
	})

	// Control check: without a bulk_mark_paid_batches row, MergeUserIdentityAtomic succeeds.
	stopBeforeBatch := errors.New("stop before bulk_mark_paid_batch")
	if err := seedShellBlockFixture(ctx, pool, ctrlFixture, func(step string) error {
		if step == "bulk_mark_paid_batch" {
			return stopBeforeBatch
		}
		return nil
	}); !errors.Is(err, stopBeforeBatch) {
		t.Fatalf("seed control fixture err = %v, want %v", err, stopBeforeBatch)
	}

	ctrlAuditCalled := false
	ctrlRepo := NewUserRepo(pool)
	if _, err := ctrlRepo.MergeUserIdentityAtomic(
		ctx,
		ctrlFixture.targetUserID,
		ctrlFixture.sourceUserID,
		ctrlFixture.projectID,
		ctrlFixture.firebaseUID,
		"firebase",
		func(context.Context, pgx.Tx) (func(), error) {
			ctrlAuditCalled = true
			return func() {}, nil
		},
	); err != nil {
		t.Fatalf("control MergeUserIdentityAtomic without bulk_mark_paid_batches failed: %v", err)
	}
	if !ctrlAuditCalled {
		t.Fatalf("control audit hook must be called when unblocked merge succeeds")
	}
	var ctrlOwnerAfter uuid.UUID
	if err := pool.QueryRow(ctx, `
		SELECT user_id FROM public.user_identities
		WHERE firebase_project_id = $1 AND firebase_uid = $2
	`, ctrlFixture.projectID, ctrlFixture.firebaseUID).Scan(&ctrlOwnerAfter); err != nil {
		t.Fatalf("verify control identity owner after merge: %v", err)
	}
	if ctrlOwnerAfter != ctrlFixture.targetUserID {
		t.Fatalf("control identity ownership = %s, want targetUserID %s", ctrlOwnerAfter, ctrlFixture.targetUserID)
	}

	// Blocked case: seed full fixture including bulk_mark_paid_batches.actor_user_id = sourceUserID.
	if err := seedShellBlockFixture(ctx, pool, f, nil); err != nil {
		t.Fatalf("seed fixture: %v", err)
	}

	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatalf("begin maint tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SET LOCAL ROLE pgapp_maint`); err != nil {
		t.Fatalf("SET LOCAL ROLE pgapp_maint: %v", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('app.current_property_id', '', true)`); err != nil {
		t.Fatalf("unset app.current_property_id: %v", err)
	}

	var visibleCount int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM public.bulk_mark_paid_batches
		WHERE id = $1 AND actor_user_id = $2
	`, f.batchID, f.sourceUserID).Scan(&visibleCount); err != nil {
		t.Fatalf("pgapp_maint visibility query failed: %v", err)
	}
	if visibleCount != 1 {
		t.Fatalf("expected pgapp_maint to see 1 bulk_mark_paid_batches row with unset property scope, got %d", visibleCount)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback maint tx: %v", err)
	}

	auditCalled := false
	repo := NewUserRepo(pool)
	_, mergeErr := repo.MergeUserIdentityAtomic(
		ctx,
		f.targetUserID,
		f.sourceUserID,
		f.projectID,
		f.firebaseUID,
		"firebase",
		func(context.Context, pgx.Tx) (func(), error) {
			auditCalled = true
			return func() {}, nil
		},
	)
	if !errors.Is(mergeErr, ErrIdentityAlreadyLinked) {
		t.Fatalf("MergeUserIdentityAtomic err = %v, want ErrIdentityAlreadyLinked", mergeErr)
	}
	if auditCalled {
		t.Fatalf("audit hook must not be called when merge is blocked")
	}

	var ownerAfter uuid.UUID
	if err := pool.QueryRow(ctx, `
		SELECT user_id FROM public.user_identities
		WHERE firebase_project_id = $1 AND firebase_uid = $2
	`, f.projectID, f.firebaseUID).Scan(&ownerAfter); err != nil {
		t.Fatalf("verify identity owner after blocked merge: %v", err)
	}
	if ownerAfter != f.sourceUserID {
		t.Fatalf("identity ownership changed: got %s, want sourceUserID %s", ownerAfter, f.sourceUserID)
	}
}

// TestMergeUserIdentityAtomic_BlockedByBulkMarkPaidBatch_PartialSeedCleanup proves
// deterministically against live PostgreSQL that pre-registered t.Cleanup removes all
// fixture rows after both a mid-seed failure and a full successful seed.
func TestMergeUserIdentityAtomic_BlockedByBulkMarkPaidBatch_PartialSeedCleanup(t *testing.T) {
	ctx, cancel, pool, _ := openT1LivePool(t)
	defer cancel()
	defer pool.Close()

	partialFixture := newShellBlockFixture("partial-fail")
	t.Run("partial_setup_failure", func(subT *testing.T) {
		subT.Cleanup(func() {
			cleanupShellBlockFixture(subT, pool, partialFixture)
		})

		err := seedShellBlockFixture(ctx, pool, partialFixture, func(step string) error {
			if step == "tenant" {
				return errSimulatedSeedFailure
			}
			return nil
		})
		if !errors.Is(err, errSimulatedSeedFailure) {
			subT.Fatalf("seedShellBlockFixture err = %v, want %v", err, errSimulatedSeedFailure)
		}

		var propCount, ownerCount, tenantCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.properties WHERE id = $1`, partialFixture.propID).Scan(&propCount); err != nil {
			subT.Fatalf("verify partial property exists: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.users WHERE id = $1`, partialFixture.ownerID).Scan(&ownerCount); err != nil {
			subT.Fatalf("verify partial owner exists: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.tenants WHERE id = $1`, partialFixture.tenantID).Scan(&tenantCount); err != nil {
			subT.Fatalf("verify tenant not inserted: %v", err)
		}
		if propCount != 1 || ownerCount != 1 || tenantCount != 0 {
			subT.Fatalf("unexpected partial seed state: properties=%d owner=%d tenants=%d, want 1/1/0", propCount, ownerCount, tenantCount)
		}
	})
	assertShellBlockFixtureAbsent(t, ctx, pool, partialFixture)

	fullFixture := newShellBlockFixture("full-success")
	t.Run("successful_setup", func(subT *testing.T) {
		subT.Cleanup(func() {
			cleanupShellBlockFixture(subT, pool, fullFixture)
		})

		if err := seedShellBlockFixture(ctx, pool, fullFixture, nil); err != nil {
			subT.Fatalf("seed full fixture: %v", err)
		}

		var propCount, userCount, tenantCount, dueCount, identCount, batchCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.properties WHERE id = $1`, fullFixture.propID).Scan(&propCount); err != nil {
			subT.Fatalf("verify property exists: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.users WHERE id IN ($1, $2, $3)`, fullFixture.ownerID, fullFixture.targetUserID, fullFixture.sourceUserID).Scan(&userCount); err != nil {
			subT.Fatalf("verify users exist: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.tenants WHERE id = $1`, fullFixture.tenantID).Scan(&tenantCount); err != nil {
			subT.Fatalf("verify tenant exists: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.dues WHERE id = $1`, fullFixture.dueID).Scan(&dueCount); err != nil {
			subT.Fatalf("verify due exists: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.user_identities WHERE firebase_project_id = $1 AND firebase_uid = $2`, fullFixture.projectID, fullFixture.firebaseUID).Scan(&identCount); err != nil {
			subT.Fatalf("verify user_identity exists: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.bulk_mark_paid_batches WHERE id = $1`, fullFixture.batchID).Scan(&batchCount); err != nil {
			subT.Fatalf("verify bulk_mark_paid_batch exists: %v", err)
		}
		if propCount != 1 || userCount != 3 || tenantCount != 1 || dueCount != 1 || identCount != 1 || batchCount != 1 {
			subT.Fatalf("unexpected full seed counts: prop=%d users=%d tenant=%d due=%d ident=%d batch=%d", propCount, userCount, tenantCount, dueCount, identCount, batchCount)
		}
	})
	assertShellBlockFixtureAbsent(t, ctx, pool, fullFixture)
}
