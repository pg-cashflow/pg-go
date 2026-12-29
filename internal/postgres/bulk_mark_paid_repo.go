package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// ErrBulkPreviewExpired is returned when the database lifecycle trigger
// (chk_bulk_mark_paid_preview_not_expired) rejects confirming an expired preview.
var ErrBulkPreviewExpired = errors.New("postgres: bulk mark-paid preview expired")

// translateBulkMarkPaidPgErr maps ONLY the specific lifecycle trigger expiry
// check_violation into ErrBulkPreviewExpired, leaving unrelated 23514 violations
// as internal integrity errors.
func translateBulkMarkPaidPgErr(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) &&
		pgErr.Code == "23514" &&
		(pgErr.ConstraintName == "chk_bulk_mark_paid_preview_not_expired" ||
			(pgErr.ConstraintName == "" && pgErr.Message == "bulk_mark_paid preview expired")) {
		return fmt.Errorf("%w: %w", ErrBulkPreviewExpired, err)
	}
	return err
}

// BulkMarkPaidRepo manages durable bulk_mark_paid_batches persistence,
// C1 lock acquisition, Cashfree/quarantine fencing, and maintenance cleanup.
type BulkMarkPaidRepo struct {
	pool *pgxpool.Pool
	db   DBTX
}

func NewBulkMarkPaidRepo(pool *pgxpool.Pool) *BulkMarkPaidRepo {
	return &BulkMarkPaidRepo{pool: pool, db: pool}
}

func (r *BulkMarkPaidRepo) WithTx(tx pgx.Tx) *BulkMarkPaidRepo {
	return &BulkMarkPaidRepo{pool: r.pool, db: tx}
}

const bulkBatchCols = `id, batch_ref, property_id, actor_user_id, status, due_ids, snapshot_items, payload_hash, expected_total_paise, idempotency_key, request_fingerprint, settled_count, total_settled_paise, committed_response_json, expires_at, confirmed_at, created_at`

func scanBulkBatch(row pgx.Row) (*domain.BulkMarkPaidBatch, error) {
	var b domain.BulkMarkPaidBatch
	err := row.Scan(
		&b.ID, &b.BatchRef, &b.PropertyID, &b.ActorUserID, &b.Status,
		&b.DueIDs, &b.SnapshotItems, &b.PayloadHash, &b.ExpectedTotalPaise,
		&b.IdempotencyKey, &b.RequestFingerprint, &b.SettledCount,
		&b.TotalSettledPaise, &b.CommittedResponseJSON, &b.ExpiresAt,
		&b.ConfirmedAt, &b.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// CreateSnapshot inserts a new previewed bulk_mark_paid_batches record.
func (r *BulkMarkPaidRepo) CreateSnapshot(ctx context.Context, b *domain.BulkMarkPaidBatch) error {
	return r.db.QueryRow(ctx, `
		INSERT INTO public.bulk_mark_paid_batches
			(batch_ref, property_id, actor_user_id, status, due_ids, snapshot_items, payload_hash, expected_total_paise, expires_at)
		VALUES ($1, $2, $3, 'previewed', $4, $5, $6, $7, $8)
		RETURNING id, created_at
	`, b.BatchRef, b.PropertyID, b.ActorUserID, b.DueIDs, b.SnapshotItems, b.PayloadHash, b.ExpectedTotalPaise, b.ExpiresAt).
		Scan(&b.ID, &b.CreatedAt)
}

// AcquireIdempotencyLock acquires the Level -1 transaction-scoped advisory lock
// over (property_id, actor_user_id, idempotency_key) to serialize concurrent retries.
func (r *BulkMarkPaidRepo) AcquireIdempotencyLock(ctx context.Context, propertyID, actorUserID uuid.UUID, idempotencyKey string) error {
	lockKey := fmt.Sprintf("bulk_mark_paid:%s:%s:%s", propertyID.String(), actorUserID.String(), idempotencyKey)
	_, err := r.db.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lockKey)
	return err
}

// LockByIdempotencyKeyForUpdate performs Level 0 Step 0a lookup (pre-OTP replay/conflict).
// Returns (nil, nil) when no batch exists for that scoped idempotency key.
func (r *BulkMarkPaidRepo) LockByIdempotencyKeyForUpdate(ctx context.Context, propertyID, actorUserID uuid.UUID, idempotencyKey string) (*domain.BulkMarkPaidBatch, error) {
	b, err := scanBulkBatch(r.db.QueryRow(ctx, `
		SELECT `+bulkBatchCols+`
		FROM public.bulk_mark_paid_batches
		WHERE property_id = $1 AND actor_user_id = $2 AND idempotency_key = $3
		FOR UPDATE
	`, propertyID, actorUserID, idempotencyKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return b, err
}

// LockByBatchRefForUpdate performs Level 0 Step 0b lookup by (batch_ref, property_id).
func (r *BulkMarkPaidRepo) LockByBatchRefForUpdate(ctx context.Context, batchRef string, propertyID uuid.UUID) (*domain.BulkMarkPaidBatch, error) {
	b, err := scanBulkBatch(r.db.QueryRow(ctx, `
		SELECT `+bulkBatchCols+`
		FROM public.bulk_mark_paid_batches
		WHERE batch_ref = $1 AND property_id = $2
		FOR UPDATE
	`, batchRef, propertyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	return b, err
}

// GetByBatchRef loads a batch without FOR UPDATE (used by Step-Up validation).
func (r *BulkMarkPaidRepo) GetByBatchRef(ctx context.Context, batchRef string, propertyID uuid.UUID) (*domain.BulkMarkPaidBatch, error) {
	b, err := scanBulkBatch(r.db.QueryRow(ctx, `
		SELECT `+bulkBatchCols+`
		FROM public.bulk_mark_paid_batches
		WHERE batch_ref = $1 AND property_id = $2
	`, batchRef, propertyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	return b, err
}

// LockTenantsAndDues enforces Level 1 (tenants ORDER BY id ASC FOR UPDATE)
// followed by Level 2 (dues ORDER BY due_date ASC, id ASC FOR UPDATE) inside
// the caller's transaction, matching Cashfree ClaimInitiatingIntent's lock order.
func (r *BulkMarkPaidRepo) LockTenantsAndDues(ctx context.Context, propertyID uuid.UUID, tenantIDs, dueIDs []uuid.UUID) ([]*domain.Due, error) {
	// Level 1: Lock ALL participating tenants in ascending tenant_id order before any due lock.
	tRows, err := r.db.Query(ctx, `
		SELECT id FROM public.tenants
		WHERE id = ANY($1::uuid[]) AND property_id = $2
		ORDER BY id ASC
		FOR UPDATE
	`, tenantIDs, propertyID)
	if err != nil {
		return nil, fmt.Errorf("lock tenants: %w", err)
	}
	for tRows.Next() {
		var tid uuid.UUID
		if err := tRows.Scan(&tid); err != nil {
			tRows.Close()
			return nil, fmt.Errorf("scan locked tenant: %w", err)
		}
	}
	if err := tRows.Err(); err != nil {
		tRows.Close()
		return nil, fmt.Errorf("iterate locked tenants: %w", err)
	}
	tRows.Close()

	// Level 2: Lock all snapshot dues in deterministic (due_date ASC, id ASC) order.
	dRows, err := r.db.Query(ctx, `
		SELECT `+dueCols+`
		FROM public.dues
		WHERE id = ANY($1::uuid[]) AND property_id = $2
		ORDER BY due_date ASC, id ASC
		FOR UPDATE
	`, dueIDs, propertyID)
	if err != nil {
		return nil, fmt.Errorf("lock dues: %w", err)
	}
	defer dRows.Close()

	rawDues, err := scanDues(dRows)
	if err != nil {
		return nil, fmt.Errorf("scan locked dues: %w", err)
	}
	dues := make([]*domain.Due, len(rawDues))
	for i := range rawDues {
		d := rawDues[i]
		dues[i] = &d
	}
	return dues, nil
}

// FindBlockingDueIDs executes Level 2.5a (all unresolved payment_intent_quarantine
// rows ordered by created_at ASC, id ASC FOR UPDATE) and Level 2.5b (all blocking
// payment_intents via both due_id and payment_intent_dues.due_id ordered by id ASC
// FOR UPDATE), returning the set of due IDs blocked from manual cash settlement.
func (r *BulkMarkPaidRepo) FindBlockingDueIDs(ctx context.Context, dueIDs []uuid.UUID) (map[uuid.UUID]string, error) {
	blocked := make(map[uuid.UUID]string)
	if len(dueIDs) == 0 {
		return blocked, nil
	}
	want := make(map[uuid.UUID]struct{}, len(dueIDs))
	for _, id := range dueIDs {
		want[id] = struct{}{}
	}

	// Level 2.5a: Lock ALL matching unresolved quarantine records deterministically.
	qRows, err := r.db.Query(ctx, `
		SELECT id, due_ids
		FROM public.payment_intent_quarantine
		WHERE status <> 'resolved' AND due_ids && $1::uuid[]
		ORDER BY created_at ASC, id ASC
		FOR UPDATE
	`, dueIDs)
	if err != nil {
		return nil, fmt.Errorf("lock payment_intent_quarantine: %w", err)
	}
	for qRows.Next() {
		var qID int64
		var qDues []uuid.UUID
		if err := qRows.Scan(&qID, &qDues); err != nil {
			qRows.Close()
			return nil, fmt.Errorf("scan quarantine row: %w", err)
		}
		for _, dID := range qDues {
			if _, ok := want[dID]; ok {
				blocked[dID] = "gateway_intent_in_flight"
			}
		}
	}
	if err := qRows.Err(); err != nil {
		qRows.Close()
		return nil, fmt.Errorf("iterate quarantine rows: %w", err)
	}
	qRows.Close()

	// Level 2.5b: Lock ALL blocking payment_intents in id ASC order across both due_id and payment_intent_dues.
	iRows, err := r.db.Query(ctx, `
		SELECT pi.id, pi.due_id, pi.status
		FROM public.payment_intents pi
		WHERE pi.status NOT IN ('expired', 'failed', 'superseded')
		  AND (
			pi.due_id = ANY($1::uuid[])
			OR pi.id IN (SELECT payment_intent_id FROM public.payment_intent_dues WHERE due_id = ANY($1::uuid[]))
		  )
		ORDER BY pi.id ASC
		FOR UPDATE
	`, dueIDs)
	if err != nil {
		return nil, fmt.Errorf("lock payment_intents: %w", err)
	}
	var blockingIntentIDs []uuid.UUID
	for iRows.Next() {
		var piID uuid.UUID
		var directDueID *uuid.UUID
		var st domain.PaymentIntentStatus
		if err := iRows.Scan(&piID, &directDueID, &st); err != nil {
			iRows.Close()
			return nil, fmt.Errorf("scan payment_intent: %w", err)
		}
		if !st.IsBlockingManualSettlement() {
			continue
		}
		blockingIntentIDs = append(blockingIntentIDs, piID)
		if directDueID != nil {
			if _, ok := want[*directDueID]; ok {
				blocked[*directDueID] = "gateway_intent_in_flight"
			}
		}
	}
	if err := iRows.Err(); err != nil {
		iRows.Close()
		return nil, fmt.Errorf("iterate payment_intents: %w", err)
	}
	iRows.Close()

	if len(blockingIntentIDs) > 0 {
		pidRows, err := r.db.Query(ctx, `
			SELECT due_id FROM public.payment_intent_dues
			WHERE payment_intent_id = ANY($1::uuid[]) AND due_id = ANY($2::uuid[])
		`, blockingIntentIDs, dueIDs)
		if err != nil {
			return nil, fmt.Errorf("query payment_intent_dues: %w", err)
		}
		for pidRows.Next() {
			var dID uuid.UUID
			if err := pidRows.Scan(&dID); err != nil {
				pidRows.Close()
				return nil, fmt.Errorf("scan payment_intent_dues: %w", err)
			}
			blocked[dID] = "gateway_intent_in_flight"
		}
		if err := pidRows.Err(); err != nil {
			pidRows.Close()
			return nil, fmt.Errorf("iterate payment_intent_dues: %w", err)
		}
		pidRows.Close()
	}

	return blocked, nil
}

// MarkConfirmed transitions a previewed batch to confirmed inside the caller's tx,
// translating ONLY chk_bulk_mark_paid_preview_not_expired into ErrBulkPreviewExpired.
func (r *BulkMarkPaidRepo) MarkConfirmed(
	ctx context.Context,
	batchID uuid.UUID,
	idempotencyKey, requestFingerprint string,
	settledCount int,
	totalSettledPaise int64,
	committedResponseJSON []byte,
	confirmedAt time.Time,
) error {
	tag, err := r.db.Exec(ctx, `
		UPDATE public.bulk_mark_paid_batches
		SET status = 'confirmed',
		    idempotency_key = $2,
		    request_fingerprint = $3,
		    settled_count = $4,
		    total_settled_paise = $5,
		    committed_response_json = $6,
		    confirmed_at = $7
		WHERE id = $1 AND status = 'previewed'
	`, batchID, idempotencyKey, requestFingerprint, settledCount, totalSettledPaise, committedResponseJSON, confirmedAt)
	if err != nil {
		return translateBulkMarkPaidPgErr(err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// ExpireAndCleanup runs via WithinMaintTx as pgapp_maint (global cross-property
// maintenance cleanup for runDaily):
// 1. Transitions stale previewed batches (>1h past expires_at) to expired.
// 2. Deletes expired batches >=90 days past expires_at (operational retention
//    proposal; previewed, conflicted, confirmed, and payment-referenced rows
//    remain protected by RLS, lifecycle trigger, and ON DELETE RESTRICT).
func (r *BulkMarkPaidRepo) ExpireAndCleanup(ctx context.Context) (expiredCount int64, deletedCount int64, err error) {
	err = WithinMaintTx(ctx, r.pool, "bulk_mark_paid_cleanup", func(tx pgx.Tx) error {
		expTag, err := tx.Exec(ctx, `
			UPDATE public.bulk_mark_paid_batches
			SET status = 'expired'
			WHERE status = 'previewed'
			  AND expires_at < statement_timestamp() - INTERVAL '1 hour'
		`)
		if err != nil {
			return fmt.Errorf("expire stale bulk_mark_paid_batches: %w", err)
		}
		expiredCount = expTag.RowsAffected()

		delTag, err := tx.Exec(ctx, `
			DELETE FROM public.bulk_mark_paid_batches
			WHERE status = 'expired'
			  AND expires_at <= statement_timestamp() - INTERVAL '90 days'
		`)
		if err != nil {
			return fmt.Errorf("purge expired bulk_mark_paid_batches: %w", err)
		}
		deletedCount = delTag.RowsAffected()
		return nil
	})
	return expiredCount, deletedCount, err
}
