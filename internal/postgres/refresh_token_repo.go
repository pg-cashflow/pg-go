package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

var (
	ErrRefreshTokenNotFound = domain.ErrRefreshTokenNotFound
	ErrReplayDetected       = domain.ErrReplayDetected
	ErrRefreshTokenExpired  = domain.ErrRefreshTokenExpired
)

type RefreshTokenRepo struct {
	pool *pgxpool.Pool
	db   DBTX
}

func NewRefreshTokenRepo(db DBTX) *RefreshTokenRepo {
	repo := &RefreshTokenRepo{db: db}
	if pool, ok := db.(*pgxpool.Pool); ok {
		repo.pool = pool
	}
	return repo
}

func (r *RefreshTokenRepo) WithTx(tx pgx.Tx) *RefreshTokenRepo {
	return &RefreshTokenRepo{pool: r.pool, db: tx}
}

func (r *RefreshTokenRepo) StoreRefreshToken(ctx context.Context, rt *domain.RefreshToken) error {
	return r.storeRefreshToken(ctx, r.db, rt)
}

// StoreRefreshTokenWithAuditHook atomically stores rt and persists ev via mandatory auditTxFn
// inside the same PostgreSQL transaction.
// When executing inside an external pgx.Tx without a PostCommitQueue, the post-commit
// callback is returned to the caller instead of being executed prematurely.
func (r *RefreshTokenRepo) StoreRefreshTokenWithAuditHook(
	ctx context.Context,
	rt *domain.RefreshToken,
	ev AuthAuditEvent,
	auditTxFn func(ctx context.Context, tx pgx.Tx, ev AuthAuditEvent) (func(), error),
) (func(), error) {
	if auditTxFn == nil {
		return nil, fmt.Errorf("store refresh token: atomic audit hook is required")
	}
	var pendingOnCommit func()
	if err := ExecuteInTx(ctx, r.db, func(tx pgx.Tx) error {
		if err := r.storeRefreshToken(ctx, tx, rt); err != nil {
			return err
		}
		ev.SessionFamilyID = &rt.FamilyID
		onCommit, aerr := auditTxFn(ctx, tx, ev)
		if aerr != nil {
			return aerr
		}
		if !AddPostCommit(ctx, tx, onCommit) {
			pendingOnCommit = onCommit
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return pendingOnCommit, nil
}

func (r *RefreshTokenRepo) storeRefreshToken(ctx context.Context, db DBTX, rt *domain.RefreshToken) error {
	if rt.ID == uuid.Nil {
		rt.ID = uuid.New()
	}
	if rt.CreatedAt.IsZero() {
		rt.CreatedAt = time.Now().UTC()
	}
	if rt.FamilyStartedAt.IsZero() {
		rt.FamilyStartedAt = rt.CreatedAt
	}
	if rt.LastUsedAt.IsZero() {
		rt.LastUsedAt = rt.CreatedAt
	}
	_, err := db.Exec(ctx, `
		INSERT INTO refresh_tokens (id, user_id, family_id, token_hash, expires_at, revoked, revoked_at, family_started_at, user_agent, ip_address, last_used_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		rt.ID, rt.UserID, rt.FamilyID, rt.TokenHash, rt.ExpiresAt, rt.Revoked, rt.RevokedAt, rt.FamilyStartedAt, rt.UserAgent, rt.IPAddress, rt.LastUsedAt, rt.CreatedAt,
	)
	return err
}

func (r *RefreshTokenRepo) GetRefreshTokenByHash(ctx context.Context, hash string) (*domain.RefreshToken, error) {
	var rt domain.RefreshToken
	err := r.db.QueryRow(ctx, `
		SELECT id, user_id, family_id, token_hash, expires_at, revoked, revoked_at, family_started_at, user_agent, ip_address, last_used_at, created_at
		FROM refresh_tokens
		WHERE token_hash = $1`, hash,
	).Scan(&rt.ID, &rt.UserID, &rt.FamilyID, &rt.TokenHash, &rt.ExpiresAt, &rt.Revoked, &rt.RevokedAt, &rt.FamilyStartedAt, &rt.UserAgent, &rt.IPAddress, &rt.LastUsedAt, &rt.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRefreshTokenNotFound
		}
		return nil, err
	}
	return &rt, nil
}

func (r *RefreshTokenRepo) RevokeRefreshToken(ctx context.Context, id uuid.UUID) error {
	_, err := r.db.Exec(ctx, `
		UPDATE refresh_tokens
		SET revoked = TRUE, revoked_at = NOW(), grace_ciphertext = NULL, grace_expires_at = NULL
		WHERE id = $1`, id,
	)
	return err
}

func (r *RefreshTokenRepo) RevokeFamily(ctx context.Context, familyID uuid.UUID) error {
	noActiveRows := false
	if err := ExecuteInTx(ctx, r.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE refresh_tokens
			SET revoked = TRUE, revoked_at = NOW()
			WHERE family_id = $1 AND revoked = FALSE`, familyID,
		)
		if err != nil {
			return err
		}
		noActiveRows = tag.RowsAffected() == 0
		_, err = tx.Exec(ctx, `
			UPDATE refresh_tokens
			SET grace_ciphertext = NULL, grace_expires_at = NULL
			WHERE family_id = $1`, familyID,
		)
		return err
	}); err != nil {
		return err
	}
	if noActiveRows {
		return pgx.ErrNoRows
	}
	return nil
}

func (r *RefreshTokenRepo) RevokeFamilyWithAudit(ctx context.Context, familyID uuid.UUID, ev AuthAuditEvent) error {
	noActiveRows := false
	if err := ExecuteInTx(ctx, r.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE refresh_tokens
			SET revoked = TRUE, revoked_at = NOW()
			WHERE family_id = $1 AND revoked = FALSE`, familyID,
		)
		if err != nil {
			return err
		}
		noActiveRows = tag.RowsAffected() == 0
		if _, err := tx.Exec(ctx, `
			UPDATE refresh_tokens
			SET grace_ciphertext = NULL, grace_expires_at = NULL
			WHERE family_id = $1`, familyID,
		); err != nil {
			return err
		}
		if noActiveRows {
			return nil
		}
		ev.SessionFamilyID = &familyID
		return NewAuthAuditRepo(tx).Record(ctx, ev)
	}); err != nil {
		return err
	}
	if noActiveRows {
		return pgx.ErrNoRows
	}
	return nil
}

func (r *RefreshTokenRepo) RevokeFamilyByUser(ctx context.Context, userID, familyID uuid.UUID) error {
	return r.revokeFamilyByUser(ctx, r.db, userID, familyID)
}

func (r *RefreshTokenRepo) RevokeFamilyByUserWithAudit(ctx context.Context, userID, familyID uuid.UUID, ev AuthAuditEvent) error {
	return ExecuteInTx(ctx, r.db, func(tx pgx.Tx) error {
		if err := r.revokeFamilyByUser(ctx, tx, userID, familyID); err != nil {
			return err
		}
		ev.SessionFamilyID = &familyID
		return NewAuthAuditRepo(tx).Record(ctx, ev)
	})
}

func (r *RefreshTokenRepo) revokeFamilyByUser(ctx context.Context, db DBTX, userID, familyID uuid.UUID) error {
	tag, err := db.Exec(ctx, `
		UPDATE refresh_tokens
		SET revoked = TRUE, revoked_at = NOW(), grace_ciphertext = NULL, grace_expires_at = NULL
		WHERE user_id = $1 AND family_id = $2 AND revoked = FALSE`, userID, familyID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

func (r *RefreshTokenRepo) RevokeAllExceptFamily(ctx context.Context, userID, exceptFamilyID uuid.UUID) ([]uuid.UUID, error) {
	return r.revokeAllExceptFamily(ctx, r.db, userID, exceptFamilyID)
}

func (r *RefreshTokenRepo) RevokeAllExceptFamilyWithAudit(ctx context.Context, userID, exceptFamilyID uuid.UUID, ev AuthAuditEvent) ([]uuid.UUID, error) {
	var familyIDs []uuid.UUID
	err := ExecuteInTx(ctx, r.db, func(tx pgx.Tx) error {
		var err error
		familyIDs, err = r.revokeAllExceptFamily(ctx, tx, userID, exceptFamilyID)
		if err != nil {
			return err
		}
		ev.SessionFamilyID = &exceptFamilyID
		return NewAuthAuditRepo(tx).Record(ctx, ev)
	})
	if err != nil {
		return nil, err
	}
	return familyIDs, nil
}

func (r *RefreshTokenRepo) revokeAllExceptFamily(ctx context.Context, db DBTX, userID, exceptFamilyID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := db.Query(ctx, `
		WITH revoked AS (
			UPDATE refresh_tokens
			SET revoked = TRUE, revoked_at = NOW(), grace_ciphertext = NULL, grace_expires_at = NULL
			WHERE user_id = $1 AND family_id != $2 AND revoked = FALSE
			RETURNING family_id
		)
		SELECT DISTINCT family_id
		FROM revoked`, userID, exceptFamilyID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var familyIDs []uuid.UUID
	for rows.Next() {
		var fid uuid.UUID
		if err := rows.Scan(&fid); err != nil {
			return nil, err
		}
		familyIDs = append(familyIDs, fid)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return familyIDs, nil
}

func (r *RefreshTokenRepo) RevokeUserTokens(ctx context.Context, userID uuid.UUID) error {
	_, err := r.db.Exec(ctx, `
		UPDATE refresh_tokens
		SET revoked = TRUE, revoked_at = NOW(), grace_ciphertext = NULL, grace_expires_at = NULL
		WHERE user_id = $1`, userID,
	)
	return err
}

func (r *RefreshTokenRepo) ListActiveSessions(ctx context.Context, userID uuid.UUID) ([]domain.ActiveSession, error) {
	rows, err := r.db.Query(ctx, `
		SELECT DISTINCT ON (family_id)
			family_id,
			COALESCE(user_agent, ''),
			COALESCE(ip_address, ''),
			last_used_at,
			family_started_at
		FROM refresh_tokens
		WHERE user_id = $1
		  AND revoked = FALSE
		  AND expires_at > NOW()
		ORDER BY family_id, last_used_at DESC
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("list active sessions: %w", err)
	}
	defer rows.Close()

	var sessions []domain.ActiveSession
	for rows.Next() {
		var s domain.ActiveSession
		if err := rows.Scan(&s.ID, &s.UserAgent, &s.IPAddress, &s.LastSeen, &s.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan active session: %w", err)
		}
		s.DeviceLabel = domain.ParseDeviceLabel(s.UserAgent)
		sessions = append(sessions, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].LastSeen.After(sessions[j].LastSeen)
	})
	return sessions, nil
}

// RotateTokenTx atomically validates, revokes, and rotates a refresh token inside a single transaction.
func (r *RefreshTokenRepo) RotateTokenTx(ctx context.Context, oldHash string, newRT *domain.RefreshToken) (*domain.RefreshToken, error) {
	rt, _, err := r.rotateTokenTx(ctx, oldHash, newRT, nil, nil, nil)
	return rt, err
}

// RotateTokenWithAuditHookTx atomically rotates the refresh token and delegates mandatory
// success audit persistence to auditTxFn (allowing savepoint + prepared-spool fallback).
// When executing inside an external pgx.Tx without a PostCommitQueue, the post-commit
// callback is returned to the caller instead of being executed prematurely.
// ReplayAuditLostError wraps ErrReplayDetected when the compromised token family
// was successfully revoked and committed, but the best-effort savepoint audit
// write inside PostgreSQL failed. Callers must route Event through the durable
// outbox / fallback pipeline without restoring the compromised session.
type ReplayAuditLostError struct {
	Event AuthAuditEvent
	Err   error
}

func (e *ReplayAuditLostError) Error() string {
	if e == nil || e.Err == nil {
		return ErrReplayDetected.Error()
	}
	return fmt.Sprintf("%s (replay audit write failed: %v)", ErrReplayDetected.Error(), e.Err)
}

func (e *ReplayAuditLostError) Unwrap() error {
	return ErrReplayDetected
}

func (r *RefreshTokenRepo) RotateTokenWithAuditHookTx(
	ctx context.Context,
	oldHash string,
	newRT *domain.RefreshToken,
	successEv, replayEv *AuthAuditEvent,
	auditTxFn func(ctx context.Context, tx pgx.Tx, ev AuthAuditEvent) (func(), error),
) (*domain.RefreshToken, func(), error) {
	if auditTxFn == nil {
		return nil, nil, fmt.Errorf("rotate refresh token: atomic audit hook is required")
	}
	return r.rotateTokenTx(ctx, oldHash, newRT, successEv, replayEv, auditTxFn)
}

func (r *RefreshTokenRepo) rotateTokenTx(ctx context.Context, oldHash string, newRT *domain.RefreshToken, successEv, replayEv *AuthAuditEvent, auditTxFn func(ctx context.Context, tx pgx.Tx, ev AuthAuditEvent) (func(), error)) (*domain.RefreshToken, func(), error) {
	var tx pgx.Tx
	var err error
	commitTx := false

	if existingTx, ok := TxFromContext(ctx); ok {
		tx = existingTx
	} else if r.pool != nil {
		tx, err = r.pool.Begin(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("begin rotate token tx: %w", err)
		}
		defer tx.Rollback(ctx)
		commitTx = true
	} else if txDb, ok := r.db.(pgx.Tx); ok {
		tx = txDb
	} else {
		return nil, nil, errors.New("refresh token repo requires pool or transaction")
	}

	var current domain.RefreshToken
	var replacedBy *uuid.UUID
	query := `
		SELECT id, user_id, family_id, token_hash, expires_at, revoked, revoked_at, family_started_at, created_at, replaced_by
		FROM refresh_tokens
		WHERE token_hash = $1
		FOR UPDATE
	`
	err = tx.QueryRow(ctx, query, oldHash).Scan(
		&current.ID, &current.UserID, &current.FamilyID,
		&current.TokenHash, &current.ExpiresAt, &current.Revoked,
		&current.RevokedAt, &current.FamilyStartedAt, &current.CreatedAt, &replacedBy,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrRefreshTokenNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("select token for update: %w", err)
	}

	familyStarted := current.FamilyStartedAt
	if familyStarted.IsZero() {
		familyStarted = current.CreatedAt
	}

	// 1. Replay attack check
	if current.Revoked {
		// Check if the family has any active (unrevoked) tokens left
		var activeCount int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM refresh_tokens WHERE family_id = $1 AND revoked = FALSE AND expires_at > NOW()`, current.FamilyID).Scan(&activeCount); err != nil {
			return nil, nil, fmt.Errorf("check active family tokens: %w", err)
		}

		// Grace-window idempotency: only applies when the family still has active tokens,
		// the consumed token was revoked within RefreshGraceWindow, and a successor pointer exists.
		//
		// Design invariant: a duplicate use of a consumed token within the grace window must
		// return the SAME active successor without minting any new token. We walk the replaced_by
		// chain (capped at maxGraceChainDepth) to find the current unrevoked leaf, then return
		// (leaf, ErrGraceWindow). The caller issues a fresh access token from the leaf's UserID
		// but must NOT update the refresh cookie — the client's existing cookie is already the
		// valid successor. No INSERT or UPDATE is performed in this path.
		const maxGraceChainDepth = 16
		if activeCount > 0 && current.RevokedAt != nil && time.Since(*current.RevokedAt) <= domain.RefreshGraceWindow && replacedBy != nil {
			var leaf *domain.RefreshToken
			walkID := replacedBy
			exhausted := true
			for depth := 0; depth < maxGraceChainDepth && walkID != nil; depth++ {
				var node domain.RefreshToken
				var nodeReplacedBy *uuid.UUID
				err := tx.QueryRow(ctx, `
					SELECT id, user_id, family_id, token_hash, expires_at, revoked, revoked_at, family_started_at, created_at, replaced_by,
					       CASE WHEN grace_expires_at > NOW() THEN grace_ciphertext ELSE NULL END,
					       grace_expires_at
					FROM refresh_tokens
					WHERE id = $1
					FOR UPDATE
				`, *walkID).Scan(
					&node.ID, &node.UserID, &node.FamilyID,
					&node.TokenHash, &node.ExpiresAt, &node.Revoked,
					&node.RevokedAt, &node.FamilyStartedAt, &node.CreatedAt, &nodeReplacedBy,
					&node.GraceCiphertext, &node.GraceExpiresAt,
				)
				if err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						exhausted = false
						break
					}
					return nil, nil, fmt.Errorf("walk grace chain: %w", err)
				}
				if !node.Revoked {
					if !time.Now().UTC().After(node.ExpiresAt) {
						leaf = &node
					}
					exhausted = false
					break
				}
				walkID = nodeReplacedBy
			}

			// If the 16-hop walk reached maxGraceChainDepth without finding the leaf,
			// resolve the active unrevoked leaf in the family directly instead of
			// falsely revoking a valid session family as a replay attack.
			if leaf == nil && exhausted && walkID != nil {
				var node domain.RefreshToken
				err := tx.QueryRow(ctx, `
					SELECT id, user_id, family_id, token_hash, expires_at, revoked, revoked_at, family_started_at, created_at,
					       CASE WHEN grace_expires_at > NOW() THEN grace_ciphertext ELSE NULL END,
					       grace_expires_at
					FROM refresh_tokens
					WHERE family_id = $1 AND revoked = FALSE AND expires_at > NOW()
					ORDER BY created_at DESC, id DESC
					LIMIT 1
					FOR UPDATE
				`, current.FamilyID).Scan(
					&node.ID, &node.UserID, &node.FamilyID,
					&node.TokenHash, &node.ExpiresAt, &node.Revoked,
					&node.RevokedAt, &node.FamilyStartedAt, &node.CreatedAt,
					&node.GraceCiphertext, &node.GraceExpiresAt,
				)
				if err == nil {
					leaf = &node
				} else if !errors.Is(err, pgx.ErrNoRows) {
					return nil, nil, fmt.Errorf("resolve grace leaf fallback: %w", err)
				}
			}

			if leaf != nil {
				// Scrub any expired grace recovery ciphertext in this family, then return the active leaf.
				if _, err := tx.Exec(ctx, `UPDATE refresh_tokens SET grace_ciphertext = NULL, grace_expires_at = NULL WHERE family_id = $1 AND grace_expires_at IS NOT NULL AND grace_expires_at <= NOW()`, current.FamilyID); err != nil {
					return nil, nil, fmt.Errorf("scrub expired grace ciphertext: %w", err)
				}
				if commitTx {
					if err := tx.Commit(ctx); err != nil {
						return nil, nil, fmt.Errorf("commit grace-window read tx: %w", err)
					}
				}
				return leaf, nil, domain.ErrGraceWindow
			}
		}

		// Replay attack confirmed or family already nuked: ensure entire family is revoked!
		if _, err := tx.Exec(ctx, `UPDATE refresh_tokens SET revoked = TRUE, revoked_at = NOW(), grace_ciphertext = NULL, grace_expires_at = NULL WHERE family_id = $1`, current.FamilyID); err != nil {
			return nil, nil, fmt.Errorf("revoke compromised token family: %w", err)
		}
		var replayAuditErr error
		var lostReplayEv AuthAuditEvent
		if replayEv != nil {
			ev := *replayEv
			if ev.ID == uuid.Nil {
				ev.ID = uuid.New()
			}
			ev.ActorID = &current.UserID
			ev.SubjectUserID = &current.UserID
			ev.SessionFamilyID = &current.FamilyID
			if auditErr := RecordBestEffortInSavepoint(ctx, tx, ev); auditErr != nil {
				replayAuditErr = auditErr
				lostReplayEv = ev
				slog.Error("security.auth.replay_audit_write_failed",
					"event", "auth.refresh_replay",
					"session_family_id", current.FamilyID,
					"actor_user_id", current.UserID,
					"err", auditErr,
				)
			}
		}
		if commitTx {
			if err := tx.Commit(ctx); err != nil {
				return nil, nil, fmt.Errorf("commit revoke family tx: %w", err)
			}
		}
		if replayAuditErr != nil {
			return nil, nil, &ReplayAuditLostError{Event: lostReplayEv, Err: replayAuditErr}
		}
		return nil, nil, ErrReplayDetected
	}

	// 2. Absolute Maximum Session Lifetime check (90 days)
	// Uses immutable family_started_at so purging older revoked tokens never resets the ceiling
	const maxSessionFamilyLifetime = 90 * 24 * time.Hour
	if time.Since(familyStarted) > maxSessionFamilyLifetime {
		return nil, nil, ErrRefreshTokenExpired
	}
	maxExpiry := familyStarted.Add(maxSessionFamilyLifetime)
	if newRT.ExpiresAt.After(maxExpiry) {
		newRT.ExpiresAt = maxExpiry
	}

	// 3. Expiry check
	if time.Now().UTC().After(current.ExpiresAt) {
		return nil, nil, ErrRefreshTokenExpired
	}

	// 4. Insert new rotated token with inherited immutable family_started_at first so FK is satisfied
	now := time.Now().UTC()
	if newRT.ID == uuid.Nil {
		newRT.ID = uuid.New()
	}
	newRT.FamilyID = current.FamilyID
	newRT.UserID = current.UserID
	newRT.FamilyStartedAt = familyStarted
	newRT.CreatedAt = now
	newRT.LastUsedAt = now
	if newRT.UserAgent == nil {
		newRT.UserAgent = current.UserAgent
	}
	if newRT.IPAddress == nil {
		newRT.IPAddress = current.IPAddress
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO refresh_tokens (id, user_id, family_id, token_hash, expires_at, revoked, revoked_at, family_started_at, user_agent, ip_address, last_used_at, created_at, grace_ciphertext, grace_expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
		newRT.ID, newRT.UserID, newRT.FamilyID, newRT.TokenHash, newRT.ExpiresAt, false, nil, newRT.FamilyStartedAt, newRT.UserAgent, newRT.IPAddress, newRT.LastUsedAt, newRT.CreatedAt, newRT.GraceCiphertext, newRT.GraceExpiresAt,
	); err != nil {
		return nil, nil, fmt.Errorf("insert rotated token: %w", err)
	}

	// 5. Mark current token revoked with timestamp, pointer to successor token, and scrub any grace recovery material.
	if _, err := tx.Exec(ctx, `UPDATE refresh_tokens SET revoked = TRUE, revoked_at = $1, replaced_by = $2, grace_ciphertext = NULL, grace_expires_at = NULL WHERE id = $3`, now, newRT.ID, current.ID); err != nil {
		return nil, nil, fmt.Errorf("revoke current token: %w", err)
	}

	var onCommit func()
	if successEv != nil {
		ev := *successEv
		ev.ActorID = &newRT.UserID
		ev.SubjectUserID = &newRT.UserID
		ev.SessionFamilyID = &newRT.FamilyID
		if auditTxFn == nil {
			return nil, nil, fmt.Errorf("rotate refresh token: atomic audit hook is required")
		}
		var aerr error
		onCommit, aerr = auditTxFn(ctx, tx, ev)
		if aerr != nil {
			return nil, nil, fmt.Errorf("record refresh audit event: %w", aerr)
		}
	}

	if commitTx {
		if err := tx.Commit(ctx); err != nil {
			return nil, nil, fmt.Errorf("commit rotate token tx: %w", err)
		}
		RunPostCommitSafe(onCommit)
		return newRT, nil, nil
	}
	if AddPostCommit(ctx, tx, onCommit) {
		return newRT, nil, nil
	}
	return newRT, onCommit, nil
}

// PurgeExpiredTokens purges expired or revoked tokens older than the retention duration.
func (r *RefreshTokenRepo) PurgeExpiredTokens(ctx context.Context, olderThan time.Duration) (int64, error) {
	cutoff := time.Now().UTC().Add(-olderThan)
	res, err := r.db.Exec(ctx, `
		DELETE FROM refresh_tokens
		WHERE (revoked = TRUE AND revoked_at < $1)
		   OR (expires_at < $1)
	`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected(), nil
}
