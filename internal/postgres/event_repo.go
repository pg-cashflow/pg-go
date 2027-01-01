package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// ErrIdentityAlreadyLinked is returned when an external identity is already owned by
// another account or when a cross-user transfer is rejected because the source account
// is ineligible (has domain, financial, operational, or compliance associations).
var ErrIdentityAlreadyLinked = errors.New("identity already linked to another account")

type EventRepo struct{ db DBTX }

func NewEventRepo(db DBTX) *EventRepo { return &EventRepo{db: db} }

func (r *EventRepo) WithTx(tx pgx.Tx) *EventRepo { return &EventRepo{db: tx} }

func (r *EventRepo) Insert(ctx context.Context, e *domain.Event) error {
	if e.OccurredAt.IsZero() {
		e.OccurredAt = time.Now().UTC()
	}
	return r.db.QueryRow(ctx, `
		INSERT INTO events (tenant_id, property_id, event_type, due_id, occurred_at, payload)
		VALUES ($1,$2,$3,$4,$5,$6)
		RETURNING id, created_at`,
		e.TenantID, e.PropertyID, e.EventType, e.DueID, e.OccurredAt, e.Payload,
	).Scan(&e.ID, &e.CreatedAt)
}

type EventFilter struct {
	PropertyID uuid.UUID
	TenantID   *uuid.UUID
	EventType  *domain.EventType
	From       *time.Time
	To         *time.Time
	Limit      int
}

func (r *EventRepo) List(ctx context.Context, f EventFilter) ([]domain.Event, error) {
	q := `SELECT id, tenant_id, property_id, event_type, due_id, occurred_at, payload, created_at
		FROM events WHERE property_id=$1`
	args := []any{f.PropertyID}
	n := 2
	if f.TenantID != nil {
		q += ` AND tenant_id=$` + itoa(n)
		args = append(args, *f.TenantID)
		n++
	}
	if f.EventType != nil {
		q += ` AND event_type=$` + itoa(n)
		args = append(args, *f.EventType)
		n++
	}
	if f.From != nil {
		q += ` AND occurred_at >= $` + itoa(n)
		args = append(args, *f.From)
		n++
	}
	if f.To != nil {
		q += ` AND occurred_at <= $` + itoa(n)
		args = append(args, *f.To)
		n++
	}
	q += ` ORDER BY occurred_at DESC`
	limit := f.Limit
	if limit <= 0 {
		limit = 200
	}
	q += ` LIMIT $` + itoa(n)
	args = append(args, limit)

	rows, err := r.db.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Event
	for rows.Next() {
		var e domain.Event
		var payload []byte
		if err := rows.Scan(&e.ID, &e.TenantID, &e.PropertyID, &e.EventType, &e.DueID, &e.OccurredAt, &payload, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Payload = json.RawMessage(payload)
		out = append(out, e)
	}
	return out, rows.Err()
}

func itoa(n int) string {
	const digits = "0123456789"
	if n < 10 {
		return string(digits[n])
	}
	return itoa(n/10) + string(digits[n%10])
}

type UserRepo struct {
	db              DBTX
	platformOpsPool *pgxpool.Pool
}

func NewUserRepo(db DBTX) *UserRepo { return &UserRepo{db: db} }

func (r *UserRepo) WithTx(tx pgx.Tx) *UserRepo {
	return &UserRepo{db: tx, platformOpsPool: r.platformOpsPool}
}

func (r *UserRepo) WithPlatformOpsPool(pool *pgxpool.Pool) *UserRepo {
	cp := *r
	if pool != nil {
		cp.platformOpsPool = pool
	}
	return &cp
}

const userCols = `id, phone, email, role, tenant_id, property_id, firebase_uid, token_version, created_at, last_login_at, disabled_at, COALESCE(profile, 'custom')`

func scanUser(row pgx.Row) (*domain.User, error) {
	var u domain.User
	var phone, email, profile sql.NullString
	err := row.Scan(&u.ID, &phone, &email, &u.Role, &u.TenantID, &u.PropertyID, &u.FirebaseUID, &u.TokenVersion, &u.CreatedAt, &u.LastLoginAt, &u.DisabledAt, &profile)
	if err != nil {
		return nil, err
	}
	if phone.Valid {
		u.Phone = phone.String
	}
	if email.Valid {
		u.Email = email.String
	}
	if profile.Valid {
		u.Profile = profile.String
	} else {
		u.Profile = "custom"
	}
	if u.TokenVersion < 1 {
		u.TokenVersion = 1
	}
	return &u, nil
}

func nullIfEmptyStr(s string) *string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func (r *UserRepo) Create(ctx context.Context, u *domain.User) error {
	u.CreatedAt = time.Now().UTC()
	var email *string
	if strings.TrimSpace(u.Email) != "" {
		lower := strings.ToLower(strings.TrimSpace(u.Email))
		email = &lower
	}
	phone := nullIfEmptyStr(u.Phone)
	profile := strings.TrimSpace(u.Profile)
	if profile == "" {
		profile = "custom"
	}
	return r.db.QueryRow(ctx, `
		INSERT INTO users (phone, email, role, tenant_id, property_id, firebase_uid, created_at, last_login_at, disabled_at, profile)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING id`,
		phone, email, u.Role, u.TenantID, u.PropertyID, u.FirebaseUID, u.CreatedAt, u.LastLoginAt, u.DisabledAt, profile,
	).Scan(&u.ID)
}

func (r *UserRepo) GetByPhone(ctx context.Context, phone string) (*domain.User, error) {
	return scanUser(r.db.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE phone=$1`, strings.TrimSpace(phone)))
}

func (r *UserRepo) GetByEmail(ctx context.Context, email string) (*domain.User, error) {
	clean := strings.ToLower(strings.TrimSpace(email))
	return scanUser(r.db.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE LOWER(email)=$1`, clean))
}

func (r *UserRepo) GetByFirebaseUID(ctx context.Context, firebaseUID string) (*domain.User, error) {
	var status string
	var u domain.User
	var phone, email, profile sql.NullString
	err := r.db.QueryRow(ctx, `
		SELECT ui.status,
		       u.id, u.phone, u.email, u.role, u.tenant_id, u.property_id, u.firebase_uid,
		       u.token_version, u.created_at, u.last_login_at, u.disabled_at, COALESCE(u.profile, 'custom')
		FROM user_identities ui
		JOIN users u ON u.id = ui.user_id
		WHERE ui.firebase_uid = $1
		ORDER BY (ui.status = 'active') DESC, ui.created_at DESC
		LIMIT 1`, firebaseUID).Scan(
		&status,
		&u.ID, &phone, &email, &u.Role, &u.TenantID, &u.PropertyID, &u.FirebaseUID,
		&u.TokenVersion, &u.CreatedAt, &u.LastLoginAt, &u.DisabledAt, &profile,
	)
	if err == nil {
		if status != "active" {
			// Revoked identity must NOT fall back to legacy users.firebase_uid.
			return nil, pgx.ErrNoRows
		}
		if phone.Valid {
			u.Phone = phone.String
		}
		if email.Valid {
			u.Email = email.String
		}
		if profile.Valid {
			u.Profile = profile.String
		} else {
			u.Profile = "custom"
		}
		if u.TokenVersion < 1 {
			u.TokenVersion = 1
		}
		return &u, nil
	}
	if err != pgx.ErrNoRows {
		return nil, err
	}
	return scanUser(r.db.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE firebase_uid=$1`, firebaseUID))
}

func (r *UserRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.User, error) {
	return scanUser(r.db.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id=$1`, id))
}

// ListUserIdentities returns all active/revoked external identities linked to userID.
func (r *UserRepo) ListUserIdentities(ctx context.Context, userID uuid.UUID) ([]domain.UserIdentity, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, user_id, firebase_project_id, firebase_uid, provider, status, link_method, created_at, linked_at, last_authenticated_at
		FROM user_identities
		WHERE user_id = $1
		ORDER BY created_at ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.UserIdentity
	for rows.Next() {
		var ui domain.UserIdentity
		if err := rows.Scan(
			&ui.ID, &ui.UserID, &ui.FirebaseProjectID, &ui.FirebaseUID,
			&ui.Provider, &ui.Status, &ui.LinkMethod, &ui.CreatedAt, &ui.LinkedAt, &ui.LastAuthenticatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, ui)
	}
	return out, rows.Err()
}

// LinkUserIdentityAtomic links an external Firebase identity, records user_identity_audit_events,
// and executes mandatory auditTxFn inside the same PostgreSQL transaction.
// When executing inside an external pgx.Tx without a PostCommitQueue, the post-commit
// callback is returned to the caller instead of being executed prematurely.
func (r *UserRepo) LinkUserIdentityAtomic(
	ctx context.Context,
	userID uuid.UUID,
	projectID, firebaseUID, provider, linkMethod string,
	auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error),
) (func(), error) {
	if auditTxFn == nil {
		return nil, fmt.Errorf("link identity atomic: central audit hook is required")
	}
	type beginner interface {
		Begin(context.Context) (pgx.Tx, error)
	}
	if existingTx, ok := TxFromContext(ctx); ok {
		return r.linkUserIdentityWithTx(ctx, existingTx, false, userID, projectID, firebaseUID, provider, linkMethod, auditTxFn)
	}
	if t, ok := r.db.(pgx.Tx); ok {
		return r.linkUserIdentityWithTx(ctx, t, false, userID, projectID, firebaseUID, provider, linkMethod, auditTxFn)
	}
	if b, ok := r.db.(beginner); ok {
		return r.linkUserIdentityTx(ctx, b, userID, projectID, firebaseUID, provider, linkMethod, auditTxFn)
	}
	return nil, fmt.Errorf("link identity: requires pool or tx")
}

func (r *UserRepo) linkUserIdentityTx(
	ctx context.Context,
	b interface {
		Begin(context.Context) (pgx.Tx, error)
	},
	userID uuid.UUID,
	projectID, firebaseUID, provider, linkMethod string,
	auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error),
) (func(), error) {
	tx, err := b.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("link identity: begin tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	return r.linkUserIdentityWithTx(ctx, tx, true, userID, projectID, firebaseUID, provider, linkMethod, auditTxFn)
}

func (r *UserRepo) linkUserIdentityWithTx(
	ctx context.Context,
	tx pgx.Tx,
	commitTx bool,
	userID uuid.UUID,
	projectID, firebaseUID, provider, linkMethod string,
	auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error),
) (func(), error) {
	if provider == "" {
		provider = "firebase"
	}
	if linkMethod == "" {
		linkMethod = "firebase_link"
	}

	var existingOwner uuid.UUID
	var existingStatus string
	err := tx.QueryRow(ctx, `
		SELECT user_id, status FROM user_identities
		WHERE firebase_project_id = $1 AND firebase_uid = $2
		FOR UPDATE`,
		projectID, firebaseUID,
	).Scan(&existingOwner, &existingStatus)
	if err == nil {
		if existingOwner != userID {
			return nil, ErrIdentityAlreadyLinked
		}
		if existingStatus == "revoked" {
			return nil, fmt.Errorf("identity has been revoked and cannot be re-linked automatically")
		}
		if _, err = tx.Exec(ctx, `
			UPDATE user_identities SET last_authenticated_at = NOW()
			WHERE firebase_project_id = $1 AND firebase_uid = $2`,
			projectID, firebaseUID); err != nil {
			return nil, fmt.Errorf("link identity: touch auth ts: %w", err)
		}
		var onCommit func()
		if auditTxFn != nil {
			var aerr error
			onCommit, aerr = auditTxFn(ctx, tx)
			if aerr != nil {
				return nil, aerr
			}
		}
		if commitTx {
			if err := tx.Commit(ctx); err != nil {
				return nil, err
			}
			RunPostCommitSafe(onCommit)
			return nil, nil
		}
		if AddPostCommit(ctx, tx, onCommit) {
			return nil, nil
		}
		return onCommit, nil
	}
	if err != pgx.ErrNoRows {
		return nil, fmt.Errorf("link identity: check existing: %w", err)
	}

	tag, err := tx.Exec(ctx, `
		INSERT INTO user_identities (user_id, firebase_project_id, firebase_uid, provider, link_method, status)
		VALUES ($1, $2, $3, $4, $5, 'active')
		ON CONFLICT (firebase_project_id, firebase_uid) DO NOTHING`,
		userID, projectID, firebaseUID, provider, linkMethod)
	if err != nil {
		return nil, fmt.Errorf("link identity: insert: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, fmt.Errorf("link identity: insert conflicted — concurrent linking detected for (project=%s uid=%s)", projectID, firebaseUID)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO user_identity_audit_events (user_id, actor_user_id, event_type, firebase_project_id, firebase_uid, metadata)
		VALUES ($1, $1, 'identity_linked', $2, $3, jsonb_build_object('provider', $4::text, 'link_method', $5::text))`,
		userID, projectID, firebaseUID, provider, linkMethod); err != nil {
		return nil, fmt.Errorf("link identity: append audit event: %w", err)
	}
	var onCommit func()
	if auditTxFn != nil {
		var aerr error
		onCommit, aerr = auditTxFn(ctx, tx)
		if aerr != nil {
			return nil, aerr
		}
	}
	if commitTx {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		RunPostCommitSafe(onCommit)
		return nil, nil
	}
	if AddPostCommit(ctx, tx, onCommit) {
		return nil, nil
	}
	return onCommit, nil
}

// MergeUserIdentityAtomic reassigns a secondary Firebase UID from sourceUserID to targetUserID,
// enforces shell-account eligibility when sourceUserID != targetUserID, records
// user_identity_audit_events, and executes mandatory auditTxFn inside the same PostgreSQL transaction.
// When executing inside an external pgx.Tx without a PostCommitQueue, the post-commit
// callback is returned to the caller instead of being executed prematurely.
func (r *UserRepo) MergeUserIdentityAtomic(
	ctx context.Context,
	targetUserID, sourceUserID uuid.UUID,
	projectID, firebaseUID, provider string,
	auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error),
) (func(), error) {
	if auditTxFn == nil {
		return nil, fmt.Errorf("merge identity atomic: central audit hook is required")
	}
	return r.mergeUserIdentity(ctx, targetUserID, sourceUserID, projectID, firebaseUID, provider, auditTxFn)
}

func (r *UserRepo) mergeUserIdentity(
	ctx context.Context,
	targetUserID, sourceUserID uuid.UUID,
	projectID, firebaseUID, provider string,
	auditTxFn func(ctx context.Context, tx pgx.Tx) (func(), error),
) (func(), error) {
	if provider == "" {
		provider = "firebase"
	}
	var err error
	type beginner interface {
		Begin(context.Context) (pgx.Tx, error)
	}
	type txBeginner interface {
		BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
	}
	var tx pgx.Tx
	commitTx := false
	if existingTx, ok := TxFromContext(ctx); ok {
		tx = existingTx
	} else if t, ok := r.db.(pgx.Tx); ok {
		tx = t
	} else if sourceUserID != uuid.Nil && sourceUserID != targetUserID {
		if tb, ok := r.db.(txBeginner); ok {
			tx, err = tb.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
			if err != nil {
				return nil, fmt.Errorf("begin serializable merge identity tx: %w", err)
			}
			defer tx.Rollback(ctx)
			commitTx = true
		} else if b, ok := r.db.(beginner); ok {
			tx, err = b.Begin(ctx)
			if err != nil {
				return nil, fmt.Errorf("begin merge identity tx: %w", err)
			}
			defer tx.Rollback(ctx)
			commitTx = true
		} else {
			return nil, fmt.Errorf("merge user identity requires pool or tx")
		}
	} else if b, ok := r.db.(beginner); ok {
		tx, err = b.Begin(ctx)
		if err != nil {
			return nil, fmt.Errorf("begin merge identity tx: %w", err)
		}
		defer tx.Rollback(ctx)
		commitTx = true
	} else {
		return nil, fmt.Errorf("merge user identity requires pool or tx")
	}

	// Deterministic user row locking when transferring from a distinct source account (F-08A).
	if sourceUserID != uuid.Nil && sourceUserID != targetUserID {
		if err := lockAndVerifyShellSourceUserTx(ctx, tx, targetUserID, sourceUserID, projectID, firebaseUID); err != nil {
			return nil, err
		}
	}

	// Lock identity row if present and enforce ownership inside the transaction (F-08).
	var existingOwner uuid.UUID
	var existingStatus string
	err = tx.QueryRow(ctx, `
		SELECT user_id, status FROM user_identities
		WHERE firebase_project_id = $1 AND firebase_uid = $2
		FOR UPDATE`, projectID, firebaseUID).Scan(&existingOwner, &existingStatus)
	if err != nil && err != pgx.ErrNoRows {
		return nil, fmt.Errorf("lock identity for merge: %w", err)
	}
	if err == nil {
		if existingStatus == "revoked" {
			return nil, fmt.Errorf("identity has been revoked and cannot be merged")
		}
		if existingOwner != targetUserID && (sourceUserID == uuid.Nil || existingOwner != sourceUserID) {
			return nil, ErrIdentityAlreadyLinked
		}
		tag, uerr := tx.Exec(ctx, `
			UPDATE user_identities
			SET user_id = $1, status = 'active', link_method = 'verified_merge', linked_at = NOW(), last_authenticated_at = NOW()
			WHERE firebase_project_id = $2
			  AND firebase_uid = $3
			  AND user_id = $4
			  AND status <> 'revoked'`,
			targetUserID, projectID, firebaseUID, existingOwner)
		if uerr != nil {
			return nil, fmt.Errorf("reassign user identity: %w", uerr)
		}
		if tag.RowsAffected() != 1 {
			return nil, fmt.Errorf("merge identity conditional update failed: concurrent owner/status change")
		}
	} else {
		tag, ierr := tx.Exec(ctx, `
			INSERT INTO user_identities (user_id, firebase_project_id, firebase_uid, provider, status, link_method, last_authenticated_at)
			VALUES ($1, $2, $3, $4, 'active', 'verified_merge', NOW())
			ON CONFLICT (firebase_project_id, firebase_uid) DO NOTHING`,
			targetUserID, projectID, firebaseUID, provider)
		if ierr != nil {
			return nil, fmt.Errorf("insert merged user identity: %w", ierr)
		}
		if tag.RowsAffected() != 1 {
			return nil, fmt.Errorf("merge identity insert conflicted — concurrent claim detected for (project=%s uid=%s)", projectID, firebaseUID)
		}
	}

	if sourceUserID != uuid.Nil && sourceUserID != targetUserID {
		if _, err := tx.Exec(ctx, `UPDATE users SET firebase_uid = NULL, disabled_at = COALESCE(disabled_at, NOW()), token_version = token_version + 1 WHERE id = $1`, sourceUserID); err != nil {
			return nil, fmt.Errorf("retire source user account: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE refresh_tokens SET revoked = TRUE, revoked_at = NOW() WHERE user_id = $1 AND revoked = FALSE`, sourceUserID); err != nil {
			return nil, fmt.Errorf("revoke source user tokens: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO user_identity_audit_events (user_id, actor_user_id, event_type, firebase_project_id, firebase_uid, source_user_id, metadata)
		VALUES ($1, $1, 'identity_merged', $2, $3, NULLIF($4::text, '')::uuid, jsonb_build_object('provider', $5::text))`,
		targetUserID, projectID, firebaseUID, func() string {
			if sourceUserID == uuid.Nil {
				return ""
			}
			return sourceUserID.String()
		}(), provider); err != nil {
		return nil, fmt.Errorf("audit identity merge: %w", err)
	}

	var onCommit func()
	if auditTxFn != nil {
		var aerr error
		onCommit, aerr = auditTxFn(ctx, tx)
		if aerr != nil {
			return nil, aerr
		}
	}

	if commitTx {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		RunPostCommitSafe(onCommit)
		return nil, nil
	}
	if AddPostCommit(ctx, tx, onCommit) {
		return nil, nil
	}
	return onCommit, nil
}

// lockAndVerifyShellSourceUserTx locks target and source user rows in deterministic ID order
// and enforces F-08A shell-account eligibility: sourceUserID must be active (not disabled),
// have no property/tenant linkage, no other active identities, and no financial, operational,
// or compliance records. Any uncertainty or association returns ErrIdentityAlreadyLinked.
func lockAndVerifyShellSourceUserTx(ctx context.Context, tx pgx.Tx, targetUserID, sourceUserID uuid.UUID, projectID, firebaseUID string) error {
	rows, err := tx.Query(ctx, `
		SELECT id, property_id, tenant_id, phone, email, disabled_at
		FROM users
		WHERE id IN ($1, $2)
		ORDER BY id ASC
		FOR UPDATE`, targetUserID, sourceUserID)
	if err != nil {
		return fmt.Errorf("lock users for merge: %w", err)
	}
	var foundTarget, foundSource bool
	var srcPropID, srcTenantID *uuid.UUID
	var srcPhone, srcEmail sql.NullString
	var srcDisabledAt sql.NullTime
	for rows.Next() {
		var id uuid.UUID
		var propID, tenantID *uuid.UUID
		var phone, email sql.NullString
		var disabledAt sql.NullTime
		if err := rows.Scan(&id, &propID, &tenantID, &phone, &email, &disabledAt); err != nil {
			rows.Close()
			return fmt.Errorf("scan locked user: %w", err)
		}
		if id == targetUserID {
			foundTarget = true
		}
		if id == sourceUserID {
			foundSource = true
			srcPropID = propID
			srcTenantID = tenantID
			srcPhone = phone
			srcEmail = email
			srcDisabledAt = disabledAt
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate locked users: %w", err)
	}
	rows.Close()

	if !foundTarget || !foundSource {
		return ErrIdentityAlreadyLinked
	}
	if srcDisabledAt.Valid || srcPropID != nil || srcTenantID != nil {
		return ErrIdentityAlreadyLinked
	}

	var hasAssociations bool
	err = tx.QueryRow(ctx, `
		SELECT (
			EXISTS (
				SELECT 1 FROM user_identities
				WHERE user_id = $1 AND status = 'active'
				  AND NOT (firebase_project_id = $2 AND firebase_uid = $3)
			)
			OR EXISTS (SELECT 1 FROM property_owners WHERE user_id = $1)
			OR ($4 <> '' AND EXISTS (SELECT 1 FROM properties WHERE owner_phone = $4))
			OR ($5 <> '' AND EXISTS (SELECT 1 FROM properties WHERE LOWER(owner_email) = LOWER($5)))
			OR ($4 <> '' AND EXISTS (SELECT 1 FROM tenants WHERE phone = $4))
			OR EXISTS (SELECT 1 FROM manager_capabilities WHERE user_id = $1)
			OR EXISTS (SELECT 1 FROM join_requests WHERE user_id = $1)
			OR EXISTS (SELECT 1 FROM join_idempotency WHERE user_id = $1)
			OR EXISTS (SELECT 1 FROM room_waitlist_entries WHERE user_id = $1)
			OR EXISTS (SELECT 1 FROM slot_invites WHERE consumed_by_user_id = $1 OR created_by_user_id = $1)
			OR EXISTS (SELECT 1 FROM capital_transactions WHERE owner_user_id = $1)
			OR EXISTS (SELECT 1 FROM payout_records WHERE owner_user_id = $1 OR marked_by = $1)
			OR EXISTS (SELECT 1 FROM manager_reimbursements WHERE manager_user_id = $1 OR recorded_by = $1)
			OR EXISTS (SELECT 1 FROM manager_advances WHERE manager_user_id = $1)
			OR EXISTS (SELECT 1 FROM payments WHERE recorded_by = $1)
			OR EXISTS (SELECT 1 FROM payment_reports WHERE reported_by = $1 OR reviewed_by = $1)
			OR EXISTS (SELECT 1 FROM expenses WHERE created_by = $1 OR voided_by = $1)
			OR EXISTS (SELECT 1 FROM expense_payments WHERE payer_user_id = $1)
			OR EXISTS (SELECT 1 FROM payout_batches WHERE created_by = $1 OR approved_by = $1)
			OR EXISTS (SELECT 1 FROM payout_payees WHERE verified_by = $1)
			OR EXISTS (SELECT 1 FROM payout_approval_snapshots WHERE approved_by = $1)
			OR EXISTS (SELECT 1 FROM approval_requests WHERE requested_by = $1 OR decided_by = $1)
			OR EXISTS (SELECT 1 FROM refund_approval_requests WHERE requested_by = $1 OR rejected_by = $1)
			OR EXISTS (SELECT 1 FROM gateway_refunds WHERE initiated_by = $1)
			OR EXISTS (SELECT 1 FROM gateway_settlements WHERE resolved_by = $1)
			OR EXISTS (SELECT 1 FROM bank_transactions WHERE matched_by = $1)
			OR EXISTS (SELECT 1 FROM unmatched_gateway_receipts WHERE resolved_by = $1)
			OR EXISTS (SELECT 1 FROM financial_corrections WHERE corrected_by = $1)
			OR EXISTS (SELECT 1 FROM kyc_verification WHERE reviewed_by = $1)
			OR EXISTS (SELECT 1 FROM tenant_departures WHERE cash_disbursed_by = $1)
			OR EXISTS (SELECT 1 FROM inspections WHERE inspector_user_id = $1)
			OR EXISTS (SELECT 1 FROM inspection_items WHERE resolved_by = $1)
			OR EXISTS (SELECT 1 FROM vendor_inspections WHERE inspector_user_id = $1)
			OR EXISTS (SELECT 1 FROM violations WHERE created_by = $1)
			OR EXISTS (SELECT 1 FROM hazards WHERE resolved_by = $1)
			OR EXISTS (SELECT 1 FROM meter_readings WHERE recorded_by = $1)
			OR EXISTS (SELECT 1 FROM attendance_records WHERE recorded_by = $1)
			OR EXISTS (SELECT 1 FROM wage_calculations WHERE finalized_by = $1)
			OR EXISTS (SELECT 1 FROM platform_payout_reconciliation_cases WHERE maker_id = $1 OR checker_id = $1)
			OR EXISTS (SELECT 1 FROM platform_payout_batch_approval_cases WHERE maker_id = $1 OR checker_id = $1)
			OR EXISTS (SELECT 1 FROM payment_reconciliation_exceptions WHERE resolved_by = $1)
			OR EXISTS (SELECT 1 FROM payment_commands WHERE last_requeued_by = $1 OR last_reconciled_by = $1)
			OR EXISTS (SELECT 1 FROM user_mfa_totp WHERE user_id = $1)
			OR EXISTS (SELECT 1 FROM user_mfa_recovery_codes WHERE user_id = $1)
			OR EXISTS (SELECT 1 FROM session_mfa_elevations WHERE user_id = $1)
			OR EXISTS (SELECT 1 FROM user_mfa_bootstrap_tokens WHERE user_id = $1 OR issuer_user_id = $1 OR approver_user_id = $1)
			OR EXISTS (SELECT 1 FROM mfa_bootstrap_state WHERE target_user_id = $1)
			OR EXISTS (SELECT 1 FROM bulk_mark_paid_batches WHERE actor_user_id = $1)
		)`, sourceUserID, projectID, firebaseUID, strings.TrimSpace(srcPhone.String), strings.TrimSpace(srcEmail.String)).Scan(&hasAssociations)
	if err != nil {
		return fmt.Errorf("check source shell eligibility: %w", err)
	}
	if hasAssociations {
		return ErrIdentityAlreadyLinked
	}
	return nil
}

func (r *UserRepo) TouchLogin(ctx context.Context, id uuid.UUID) error {
	_, err := r.db.Exec(ctx, `UPDATE users SET last_login_at=NOW() WHERE id=$1`, id)
	return err
}

func (r *UserRepo) IncrementTokenVersion(ctx context.Context, id uuid.UUID) error {
	tag, err := r.db.Exec(ctx, `UPDATE users SET token_version = token_version + 1 WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("user not found %s", id)
	}
	return nil
}

// IsFamilyActive checks whether a refresh token family has at least one active, unrevoked, unexpired token.
func (r *UserRepo) IsFamilyActive(ctx context.Context, familyID uuid.UUID) (bool, error) {
	var active bool
	err := r.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM refresh_tokens
			WHERE family_id = $1 AND revoked = FALSE AND expires_at > NOW()
		)`, familyID).Scan(&active)
	return active, err
}

func (r *UserRepo) SetTenantID(ctx context.Context, userID, tenantID uuid.UUID) error {
	_, err := r.db.Exec(ctx, `UPDATE users SET tenant_id=$2 WHERE id=$1`, userID, tenantID)
	return err
}

func (r *UserRepo) SetTenantIDAndPhone(ctx context.Context, userID, tenantID uuid.UUID, phone string) error {
	if phone != "" && !strings.HasPrefix(phone, "+G") {
		_, err := r.db.Exec(ctx, `UPDATE users SET tenant_id=$2, phone=COALESCE(NULLIF(phone,''), $3) WHERE id=$1`, userID, tenantID, phone)
		return err
	}
	_, err := r.db.Exec(ctx, `UPDATE users SET tenant_id=$2 WHERE id=$1`, userID, tenantID)
	return err
}

func (r *UserRepo) SetPropertyID(ctx context.Context, userID, propertyID uuid.UUID) error {
	_, err := r.db.Exec(ctx, `UPDATE users SET property_id=$2 WHERE id=$1`, userID, propertyID)
	return err
}

// GetByPropertyAndRole returns all users with a given role scoped to a property.
// Used by the notification resolver to find owner(s) or manager(s) for a property.
// An empty result (len == 0) is not an error — a property may have no manager yet.
func (r *UserRepo) GetByPropertyAndRole(ctx context.Context, propertyID uuid.UUID, role domain.Role) ([]domain.User, error) {
	rows, err := r.db.Query(ctx,
		`SELECT `+userCols+` FROM users WHERE property_id=$1 AND role=$2`,
		propertyID, role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// GetByTenantID returns the user account linked to a tenant record.
// Returns pgx.ErrNoRows if the tenant has no linked user account yet.
func (r *UserRepo) GetByTenantID(ctx context.Context, tenantID uuid.UUID) (*domain.User, error) {
	return scanUser(r.db.QueryRow(ctx,
		`SELECT `+userCols+` FROM users WHERE tenant_id=$1`, tenantID))
}

// ListPlatformOps returns all active platform_ops users inside an isolated pgapp_platform_ops transaction.
func (r *UserRepo) ListPlatformOps(ctx context.Context) ([]domain.User, error) {
	queryRows := func(db DBTX) ([]domain.User, error) {
		rows, err := db.Query(ctx,
			`SELECT `+userCols+` FROM users WHERE role = $1 AND disabled_at IS NULL ORDER BY created_at ASC, id ASC`,
			domain.RolePlatformOps,
		)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []domain.User
		for rows.Next() {
			u, err := scanUser(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, *u)
		}
		return out, rows.Err()
	}

	if pool := r.platformOpsPool; pool != nil {
		var out []domain.User
		err := WithinPlatformOpsTx(ctx, pool, func(tx pgx.Tx) error {
			var qErr error
			out, qErr = queryRows(tx)
			return qErr
		})
		return out, err
	}
	if pool := PoolFromDB(r.db); pool != nil {
		var out []domain.User
		err := WithinPlatformOpsTx(ctx, pool, func(tx pgx.Tx) error {
			var qErr error
			out, qErr = queryRows(tx)
			return qErr
		})
		return out, err
	}
	if existingTx, ok := TxFromContext(ctx); ok {
		return queryRows(existingTx)
	}
	if tx, ok := r.db.(pgx.Tx); ok {
		return queryRows(tx)
	}
	return nil, errors.New("user_repo: ListPlatformOps requires pool or tx")
}
