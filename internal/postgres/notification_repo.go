package postgres

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// NotificationRepo manages notifications and notification_deliveries.
type NotificationRepo struct {
	db   DBTX
	pool *pgxpool.Pool // for unread count (separate query outside caller tx)
}

func NewNotificationRepo(pool *pgxpool.Pool) *NotificationRepo {
	return &NotificationRepo{db: pool, pool: pool}
}

// CreateOrGetNotificationTx inserts a notification row inside the caller's
// transaction (or savepoint). Uses ON CONFLICT DO NOTHING so retries after a
// crash are safe — if the row already exists it fetches and returns the
// existing id instead, so the delivery bookkeeping row can be correctly linked.
func (r *NotificationRepo) CreateOrGetNotificationTx(ctx context.Context, tx pgx.Tx, n *domain.Notification) (uuid.UUID, error) {
	if n.ID == uuid.Nil {
		n.ID = uuid.New()
	}
	if n.CreatedAt.IsZero() {
		n.CreatedAt = time.Now().UTC()
	}

	var id uuid.UUID
	err := tx.QueryRow(ctx, `
		INSERT INTO notifications
			(id, source_event_id, recipient_id, property_id, type, title, deep_link, is_action_required, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (source_event_id, recipient_id) DO NOTHING
		RETURNING id`,
		n.ID, n.SourceEventID, n.RecipientID, n.PropertyID,
		n.Type, n.Title, n.DeepLink, n.IsActionRequired, n.CreatedAt,
	).Scan(&id)

	if err == pgx.ErrNoRows {
		// Conflict: row already exists from a prior (crashed) attempt.
		// Fetch the existing id so delivery bookkeeping can be linked correctly.
		err = tx.QueryRow(ctx, `
			SELECT id FROM notifications
			WHERE source_event_id = $1 AND recipient_id = $2`,
			n.SourceEventID, n.RecipientID,
		).Scan(&id)
	}
	return id, err
}

// RecordDeliveryTx inserts or updates a delivery attempt row inside the caller's
// transaction (or savepoint). ON CONFLICT (notification_id, channel) updates
// the status, attempt count, and last error across retries.
func (r *NotificationRepo) RecordDeliveryTx(ctx context.Context, tx pgx.Tx, d *domain.NotificationDelivery) error {
	if d.ID == uuid.Nil {
		d.ID = uuid.New()
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO notification_deliveries
			(id, notification_id, channel, status, attempt_count, last_error, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, now())
		ON CONFLICT (notification_id, channel) DO UPDATE SET
			status = EXCLUDED.status,
			attempt_count = EXCLUDED.attempt_count,
			last_error = EXCLUDED.last_error,
			updated_at = now()`,
		d.ID, d.NotificationID, d.Channel, d.Status, d.AttemptCount, d.LastError,
	)
	return err
}

// ListNotifications returns paginated notifications for a recipient using a
// compound (created_at DESC, id DESC) cursor to prevent duplicate or skipped
// items when multiple notifications share identical timestamps.
// Also returns the total unread count as a cheap sibling query.
func (r *NotificationRepo) ListNotifications(
	ctx context.Context,
	recipientID uuid.UUID,
	cursor *domain.NotificationCursor,
	limit int,
) ([]*domain.Notification, *domain.NotificationCursor, int, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}

	var rows pgx.Rows
	var err error
	if cursor == nil {
		rows, err = r.db.Query(ctx, `
			SELECT id, source_event_id, recipient_id, property_id, type, title, deep_link,
			       is_action_required, read_at, created_at
			FROM notifications
			WHERE recipient_id = $1
			ORDER BY created_at DESC, id DESC
			LIMIT $2`,
			recipientID, limit,
		)
	} else {
		rows, err = r.db.Query(ctx, `
			SELECT id, source_event_id, recipient_id, property_id, type, title, deep_link,
			       is_action_required, read_at, created_at
			FROM notifications
			WHERE recipient_id = $1
			  AND (created_at, id) < ($2, $3)
			ORDER BY created_at DESC, id DESC
			LIMIT $4`,
			recipientID, cursor.CreatedAt, cursor.ID, limit,
		)
	}
	if err != nil {
		return nil, nil, 0, err
	}
	defer rows.Close()

	var out []*domain.Notification
	for rows.Next() {
		n := &domain.Notification{}
		if err := rows.Scan(
			&n.ID, &n.SourceEventID, &n.RecipientID, &n.PropertyID,
			&n.Type, &n.Title, &n.DeepLink,
			&n.IsActionRequired, &n.ReadAt, &n.CreatedAt,
		); err != nil {
			return nil, nil, 0, err
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, err
	}

	var nextCursor *domain.NotificationCursor
	if len(out) == limit {
		last := out[len(out)-1]
		nextCursor = &domain.NotificationCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}

	var unread int
	_ = r.db.QueryRow(ctx, `
		SELECT COUNT(*) FROM notifications
		WHERE recipient_id = $1 AND read_at IS NULL`, recipientID,
	).Scan(&unread)

	return out, nextCursor, unread, nil
}

// MarkAsRead marks a single notification as read. The recipient_id scope
// ensures tenants can't mark other recipients' notifications.
func (r *NotificationRepo) MarkAsRead(ctx context.Context, notificationID, recipientID uuid.UUID) error {
	_, err := r.db.Exec(ctx, `
		UPDATE notifications SET read_at = now()
		WHERE id = $1 AND recipient_id = $2 AND read_at IS NULL`,
		notificationID, recipientID,
	)
	return err
}

// MarkAllAsRead marks every unread notification for a recipient as read.
func (r *NotificationRepo) MarkAllAsRead(ctx context.Context, recipientID uuid.UUID) error {
	_, err := r.db.Exec(ctx, `
		UPDATE notifications SET read_at = now()
		WHERE recipient_id = $1 AND read_at IS NULL`, recipientID,
	)
	return err
}

// ClaimPendingWhatsApp atomically claims up to limit eligible WhatsApp deliveries
// using FOR UPDATE SKIP LOCKED, a lease expiry (claimed_until), and a unique
// per-claim fencing token (claim_token) so crashed workers recover automatically
// and stale attempts (even from the same worker) cannot overwrite newer claims.
func (r *NotificationRepo) ClaimPendingWhatsApp(
	ctx context.Context,
	workerID string,
	limit, maxAttempts int,
	leaseTTL time.Duration,
) ([]domain.WhatsAppDeliveryJob, error) {
	if limit <= 0 {
		limit = 20
	}
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	if leaseTTL <= 0 {
		leaseTTL = 2 * time.Minute
	}

	rows, err := r.db.Query(ctx, `
		WITH candidates AS (
			SELECT id
			FROM notification_deliveries
			WHERE channel = 'whatsapp'
			  AND status IN ('pending', 'failed')
			  AND attempt_count < $2
			  AND (next_retry_at IS NULL OR next_retry_at <= now())
			  AND (claimed_until IS NULL OR claimed_until <= now())
			ORDER BY updated_at ASC
			LIMIT $3
			FOR UPDATE SKIP LOCKED
		),
		claimed AS (
			UPDATE notification_deliveries d
			SET claimed_by    = $1,
			    claim_token   = gen_random_uuid(),
			    claimed_until = now() + ($4 * interval '1 millisecond'),
			    attempt_count = d.attempt_count + 1,
			    updated_at    = now()
			FROM candidates c
			WHERE d.id = c.id
			RETURNING d.id, d.notification_id, d.attempt_count, d.claim_token
		)
		SELECT cl.id, cl.notification_id, n.recipient_id, n.title, n.deep_link, cl.attempt_count, cl.claim_token
		FROM claimed cl
		JOIN notifications n ON n.id = cl.notification_id`,
		workerID, maxAttempts, limit, leaseTTL.Milliseconds(),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []domain.WhatsAppDeliveryJob
	for rows.Next() {
		var j domain.WhatsAppDeliveryJob
		if err := rows.Scan(&j.DeliveryID, &j.NotificationID, &j.RecipientID, &j.Title, &j.DeepLink, &j.AttemptCount, &j.ClaimToken); err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

// MarkWhatsAppSent marks a claimed WhatsApp delivery as sent, fenced by claimToken and active lease.
func (r *NotificationRepo) MarkWhatsAppSent(ctx context.Context, deliveryID, claimToken uuid.UUID) error {
	_, err := r.db.Exec(ctx, `
		UPDATE notification_deliveries
		SET status        = 'sent',
		    last_error    = NULL,
		    claimed_by    = NULL,
		    claim_token   = NULL,
		    claimed_until = NULL,
		    next_retry_at = NULL,
		    updated_at    = now()
		WHERE id = $1 AND claim_token = $2 AND claimed_until > now()`,
		deliveryID, claimToken,
	)
	return err
}

// MarkWhatsAppSkippedPref marks a claimed WhatsApp delivery as skipped_pref (user opt-out),
// fenced by claimToken and active lease.
func (r *NotificationRepo) MarkWhatsAppSkippedPref(ctx context.Context, deliveryID, claimToken uuid.UUID) error {
	_, err := r.db.Exec(ctx, `
		UPDATE notification_deliveries
		SET status        = 'skipped_pref',
		    last_error    = NULL,
		    claimed_by    = NULL,
		    claim_token   = NULL,
		    claimed_until = NULL,
		    next_retry_at = NULL,
		    updated_at    = now()
		WHERE id = $1 AND claim_token = $2 AND claimed_until > now()`,
		deliveryID, claimToken,
	)
	return err
}

// MarkWhatsAppSkippedNoContact marks a claimed WhatsApp delivery as skipped_no_contact
// (missing or empty phone number), fenced by claimToken and active lease.
func (r *NotificationRepo) MarkWhatsAppSkippedNoContact(ctx context.Context, deliveryID, claimToken uuid.UUID) error {
	_, err := r.db.Exec(ctx, `
		UPDATE notification_deliveries
		SET status        = 'skipped_no_contact',
		    last_error    = NULL,
		    claimed_by    = NULL,
		    claim_token   = NULL,
		    claimed_until = NULL,
		    next_retry_at = NULL,
		    updated_at    = now()
		WHERE id = $1 AND claim_token = $2 AND claimed_until > now()`,
		deliveryID, claimToken,
	)
	return err
}

// MarkWhatsAppFailed records a failed WhatsApp delivery attempt and optional next_retry_at,
// fenced by claimToken and active lease.
func (r *NotificationRepo) MarkWhatsAppFailed(ctx context.Context, deliveryID, claimToken uuid.UUID, errMsg string, nextRetryAt *time.Time) error {
	_, err := r.db.Exec(ctx, `
		UPDATE notification_deliveries
		SET status        = 'failed',
		    last_error    = $3,
		    claimed_by    = NULL,
		    claim_token   = NULL,
		    claimed_until = NULL,
		    next_retry_at = $4,
		    updated_at    = now()
		WHERE id = $1 AND claim_token = $2 AND claimed_until > now()`,
		deliveryID, claimToken, errMsg, nextRetryAt,
	)
	return err
}
