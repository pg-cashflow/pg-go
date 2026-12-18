package postgres

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// AuthAuditEvent represents an immutable authentication security event.
// Never populate Metadata or Fingerprints with raw tokens, OTPs, phones, or emails.
type AuthAuditEvent struct {
	ID                  uuid.UUID
	EventType           string
	Outcome             string
	ReasonCode          string
	ActorID             *uuid.UUID
	SubjectUserID       *uuid.UUID
	PropertyID          *uuid.UUID
	SessionFamilyID     *uuid.UUID
	AuthMethod          string
	RequestID           *uuid.UUID
	IdentityFingerprint   string
	ClientIPFingerprint   string
	FingerprintKeyVersion int16
	Metadata              map[string]any
	CreatedAt           time.Time
}

// AuthAuditRepo persists append-only authentication audit events.
type AuthAuditRepo struct {
	db DBTX
}

// NewAuthAuditRepo creates an AuthAuditRepo backed by pgapp_app (INSERT/SELECT).
func NewAuthAuditRepo(db DBTX) *AuthAuditRepo {
	return &AuthAuditRepo{db: db}
}

// WithTx returns an AuthAuditRepo bound to the given transaction.
func (r *AuthAuditRepo) WithTx(tx pgx.Tx) *AuthAuditRepo {
	return &AuthAuditRepo{db: tx}
}

// Record inserts a single authentication audit event.
// Fails closed if the repository or database handle is nil.
func (r *AuthAuditRepo) Record(ctx context.Context, ev AuthAuditEvent) error {
	if r == nil || r.db == nil {
		return errors.New("auth_audit_repo: repository is nil or uninitialized")
	}
	if ev.ID == uuid.Nil {
		ev.ID = uuid.New()
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	if ev.FingerprintKeyVersion <= 0 {
		ev.FingerprintKeyVersion = 1
	}
	metaJSON := []byte("{}")
	if len(ev.Metadata) > 0 {
		b, err := json.Marshal(ev.Metadata)
		if err != nil {
			return err
		}
		metaJSON = b
	}
	_, err := r.db.Exec(ctx, `
		INSERT INTO auth_audit_events (
			id, event_type, outcome, reason_code,
			actor_id, subject_user_id, property_id, session_family_id,
			auth_method, request_id, identity_fingerprint, client_ip_fingerprint,
			fingerprint_key_version, metadata, created_at
		) VALUES (
			$1, $2, $3, NULLIF($4, ''),
			$5, $6, $7, $8,
			NULLIF($9, ''), $10, NULLIF($11, ''), NULLIF($12, ''),
			$13, $14::jsonb, $15
		)
		ON CONFLICT (id) DO NOTHING`,
		ev.ID,
		ev.EventType,
		ev.Outcome,
		ev.ReasonCode,
		ev.ActorID,
		ev.SubjectUserID,
		ev.PropertyID,
		ev.SessionFamilyID,
		ev.AuthMethod,
		ev.RequestID,
		ev.IdentityFingerprint,
		ev.ClientIPFingerprint,
		ev.FingerprintKeyVersion,
		string(metaJSON),
		ev.CreatedAt,
	)
	return err
}

// RecordBestEffortInSavepoint attempts to insert ev inside a PostgreSQL SAVEPOINT
// on an active transaction so a failure rolls back only the audit write without
// aborting the surrounding transaction (used for refresh-replay family revocation).
func RecordBestEffortInSavepoint(ctx context.Context, tx pgx.Tx, ev AuthAuditEvent) error {
	if tx == nil {
		return errors.New("auth_audit_repo: transaction is nil")
	}
	if _, err := tx.Exec(ctx, `SAVEPOINT auth_audit_sp`); err != nil {
		return err
	}
	if err := NewAuthAuditRepo(tx).Record(ctx, ev); err != nil {
		_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT auth_audit_sp`)
		return err
	}
	_, _ = tx.Exec(ctx, `RELEASE SAVEPOINT auth_audit_sp`)
	return nil
}

// AuthAuditFingerprint returns a domain-separated keyed HMAC-SHA256 hex digest
// for safe correlation without storing raw PII (phone, email, IP).
func AuthAuditFingerprint(secret, domainTag, value string) string {
	trimmed := strings.ToLower(strings.TrimSpace(value))
	if secret == "" || trimmed == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(domainTag + ":" + trimmed))
	return hex.EncodeToString(mac.Sum(nil))
}
