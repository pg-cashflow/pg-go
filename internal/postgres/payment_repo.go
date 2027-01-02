package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// ErrRefundAllocationMismatch indicates that a gateway refund could not be allocated across
// the payment's dues for the full refund amount.
var ErrRefundAllocationMismatch = errors.New("refund allocation mismatch")

type PaymentRepo struct {
	db     DBTX
	txRole string
}

func NewPaymentRepo(db DBTX) *PaymentRepo { return &PaymentRepo{db: db} }

func (r *PaymentRepo) WithTx(tx pgx.Tx) *PaymentRepo { return &PaymentRepo{db: tx, txRole: r.txRole} }

// WithTxRole configures the explicit PostgreSQL role used for transactions opened by this repo.
func (r *PaymentRepo) WithTxRole(role string) *PaymentRepo {
	r.txRole = role
	return r
}

const paymentCols = `id, due_id, tenant_id, upi_txn_id, bank_reference, cf_payment_id, provider_payment_id, provider, amount, matched_by, recorded_by, matched_at, raw_note, is_unapplied, created_at, property_id, provider_payment_at, batch_ref`

func scanPayment(row pgx.Row) (*domain.Payment, error) {
	var p domain.Payment
	var dueID *uuid.UUID
	err := row.Scan(&p.ID, &dueID, &p.TenantID, &p.UPITxnID, &p.BankReference, &p.CFPaymentID, &p.ProviderPaymentID, &p.Provider, &p.Amount, &p.MatchedBy, &p.RecordedBy, &p.MatchedAt, &p.RawNote, &p.IsUnapplied, &p.CreatedAt, &p.PropertyID, &p.ProviderPaymentAt, &p.BatchRef)
	if err != nil {
		return nil, err
	}
	if dueID != nil {
		p.DueID = *dueID
	}
	if p.ProviderPaymentID == nil && p.CFPaymentID != nil {
		p.ProviderPaymentID = p.CFPaymentID
	}
	if p.CFPaymentID == nil && p.ProviderPaymentID != nil {
		p.CFPaymentID = p.ProviderPaymentID
	}
	return &p, nil
}

func (r *PaymentRepo) Create(ctx context.Context, p *domain.Payment) error {
	insertAll := func(repo *PaymentRepo) error {
		now := time.Now().UTC()
		if p.MatchedAt.IsZero() {
			p.MatchedAt = now
		}
		p.CreatedAt = now
		if p.Provider == "" {
			switch p.MatchedBy {
			case domain.MatchedByCash:
				p.Provider = "cash"
			case domain.MatchedByManual:
				p.Provider = "manual"
			case domain.MatchedByDueCode, domain.MatchedByAmountDateWindow:
				p.Provider = "bank"
			case domain.MatchedByCashfree:
				p.Provider = "cashfree"
			default:
				return fmt.Errorf("cannot create payment: unsupported matched_by %q without explicit provider", p.MatchedBy)
			}
		}
		if p.Provider == "cashfree" || p.MatchedBy == domain.MatchedByCashfree {
			// F1: Cashfree payments must never store bank_reference or cf_payment_id in upi_txn_id.
			// If a caller still passed a bank_reference in UPITxnID without BankReference, preserve it in BankReference.
			if p.BankReference == nil && p.UPITxnID != nil && strings.TrimSpace(*p.UPITxnID) != "" {
				v := strings.TrimSpace(*p.UPITxnID)
				if p.CFPaymentID == nil || v != *p.CFPaymentID {
					p.BankReference = &v
				}
			}
			p.UPITxnID = nil
			if p.CFPaymentID == nil && p.ProviderPaymentID != nil {
				p.CFPaymentID = p.ProviderPaymentID
			}
			if p.ProviderPaymentID == nil && p.CFPaymentID != nil {
				p.ProviderPaymentID = p.CFPaymentID
			}
		}
		var dueIDArg *uuid.UUID
		if p.DueID != uuid.Nil {
			dueIDArg = &p.DueID
		}
		// Resolve property_id if omitted
		if p.PropertyID == nil || *p.PropertyID == uuid.Nil {
			var propID uuid.UUID
			if p.DueID != uuid.Nil {
				_ = repo.db.QueryRow(ctx, `SELECT property_id FROM dues WHERE id = $1`, p.DueID).Scan(&propID)
			}
			if propID == uuid.Nil && p.TenantID != uuid.Nil {
				_ = repo.db.QueryRow(ctx, `SELECT property_id FROM tenants WHERE id = $1`, p.TenantID).Scan(&propID)
			}
			if propID != uuid.Nil {
				p.PropertyID = &propID
			} else {
				return fmt.Errorf("cannot create payment: missing or unresolvable property_id")
			}
		}
		// A payment with no due and not marked unapplied has no allocation yet, so its
		// eager ledger mirror would carry a debit with no credit and can never post
		// (outbox "journal lines do not balance"). Such callers must set
		// SkipOutboxEnqueue and enqueue the mirror after allocating.
		if p.DueID == uuid.Nil && !p.IsUnapplied && !p.SkipOutboxEnqueue && p.Amount > 0 {
			return fmt.Errorf("payment %s has no due_id and is not unapplied: set SkipOutboxEnqueue and enqueue the mirror after allocating", p.ID)
		}
		err := repo.db.QueryRow(ctx, `
			INSERT INTO payments (due_id, tenant_id, upi_txn_id, bank_reference, cf_payment_id, provider_payment_id, provider, amount, matched_by, recorded_by, matched_at, raw_note, is_unapplied, created_at, property_id, provider_payment_at, batch_ref)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
			RETURNING id`,
			dueIDArg, p.TenantID, p.UPITxnID, p.BankReference, p.CFPaymentID, p.ProviderPaymentID, p.Provider, p.Amount, p.MatchedBy, p.RecordedBy, p.MatchedAt, p.RawNote, p.IsUnapplied, p.CreatedAt, p.PropertyID, p.ProviderPaymentAt, p.BatchRef,
		).Scan(&p.ID)
		if err != nil {
			if isUnique(err) {
				return fmt.Errorf("%w: %w", domain.ErrDuplicateTxn, err)
			}
			return err
		}
		if p.DueID != uuid.Nil && p.Amount > 0 && !p.IsUnapplied {
			// Dual-Write Rationale:
			// PaymentRepo.Create is the canonical Go application entrypoint for single-due payments
			// (Cash, Manual, and legacy Single-Due Gateway paths). We explicitly insert into
			// payment_allocations here so that all callers using transactions or mock repos have
			// allocations populated immediately.
			//
			// Concurrently, migration 020 defines PostgreSQL trigger `trg_payments_auto_allocate`
			// which performs the identical ON CONFLICT DO UPDATE upsert on AFTER INSERT ON payments.
			// The trigger exists as an infrastructure-level safety net for direct SQL scripts, manual DB
			// repairs, and raw migration backfills. Because both writes use idempotent
			// ON CONFLICT (payment_id, due_id) DO UPDATE, concurrent or duplicate execution is completely safe.
			_, err = repo.db.Exec(ctx, `
				INSERT INTO payment_allocations (payment_id, due_id, amount_paise, created_at)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (payment_id, due_id) DO UPDATE SET amount_paise = EXCLUDED.amount_paise`,
				p.ID, p.DueID, int64(p.Amount), p.CreatedAt,
			)
			if err != nil {
				return fmt.Errorf("create payment allocation for single due: %w", err)
			}
		}

		// In-transaction universal payment ledger outbox enqueue (C-09)
		if !p.SkipOutboxEnqueue && p.Amount > 0 && p.PropertyID != nil && *p.PropertyID != uuid.Nil {
			var allocs []domain.PaymentAllocationItemPayload
			var unappliedPaise int64
			if p.IsUnapplied {
				unappliedPaise = int64(p.Amount)
			} else if p.DueID != uuid.Nil {
				var dueKind string
				_ = repo.db.QueryRow(ctx, `SELECT kind FROM dues WHERE id = $1`, p.DueID).Scan(&dueKind)
				if dueKind == "" {
					dueKind = string(domain.DueKindRent)
				}
				allocs = append(allocs, domain.PaymentAllocationItemPayload{
					AmountPaise: int64(p.Amount),
					DueKind:     dueKind,
				})
			}
			mirrorPayload := domain.PaymentMirrorPayload{
				PropertyID:     *p.PropertyID,
				PaymentID:      p.ID,
				Allocations:    allocs,
				UnappliedPaise: unappliedPaise,
				IsUnapplied:    p.IsUnapplied,
				MatchedAt:      p.MatchedAt,
				MatchedBy:      p.MatchedBy,
				AmountPaise:    int64(p.Amount),
			}
			rawPayload, err := json.Marshal(mirrorPayload)
			if err != nil {
				return fmt.Errorf("marshal payment mirror outbox payload: %w", err)
			}
			outboxKey := fmt.Sprintf("payment_mirror:%s", p.ID)
			_, err = repo.db.Exec(ctx, `
				INSERT INTO ledger_outbox_events (event_type, property_id, source_id, payload, idempotency_key, created_at)
				VALUES ($1, $2, $3, $4, $5, NOW())
				ON CONFLICT (idempotency_key) DO NOTHING`,
				domain.LedgerOutboxPayment, *p.PropertyID, p.ID, rawPayload, outboxKey,
			)
			if err != nil {
				return fmt.Errorf("enqueue payment ledger outbox: %w", err)
			}
		}
		return nil
	}

	if existingTx, ok := TxFromContext(ctx); ok {
		return insertAll(r.WithTx(existingTx))
	}
	if tx, ok := r.db.(pgx.Tx); ok {
		return insertAll(r.WithTx(tx))
	}
	if pool := PoolFromDB(r.db); pool != nil {
		return withinConfiguredTx(ctx, pool, r.txRole, "payment_repo.Create", func(tx pgx.Tx) error {
			return insertAll(r.WithTx(tx))
		})
	}
	return errors.New("payment create: database handle does not support transactions")
}

func (r *PaymentRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.Payment, error) {
	return scanPayment(r.db.QueryRow(ctx, `SELECT `+paymentCols+` FROM payments WHERE id=$1`, id))
}

func (r *PaymentRepo) GetByIDForUpdate(ctx context.Context, id uuid.UUID) (*domain.Payment, error) {
	return scanPayment(r.db.QueryRow(ctx, `SELECT `+paymentCols+` FROM payments WHERE id=$1 FOR UPDATE`, id))
}

func (r *PaymentRepo) ListDuesForPayment(ctx context.Context, paymentID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.db.Query(ctx, `
		SELECT due_id FROM (
			SELECT due_id FROM payments WHERE id = $1 AND due_id IS NOT NULL
			UNION
			SELECT due_id FROM payment_allocations WHERE payment_id = $1
		) d
		ORDER BY due_id ASC`, paymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id != uuid.Nil {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

func (r *PaymentRepo) GetByDueID(ctx context.Context, dueID uuid.UUID) (*domain.Payment, error) {
	return scanPayment(r.db.QueryRow(ctx, `
		SELECT `+paymentCols+` 
		FROM payments p
		WHERE p.due_id = $1 
		   OR p.id IN (SELECT pa.payment_id FROM payment_allocations pa WHERE pa.due_id = $1)
		ORDER BY p.created_at DESC
		LIMIT 1`, dueID))
}

func (r *PaymentRepo) GetByUPITxnID(ctx context.Context, txnID string) (*domain.Payment, error) {
	return scanPayment(r.db.QueryRow(ctx, `
		SELECT `+paymentCols+`
		FROM payments
		WHERE UPPER(upi_txn_id) = UPPER($1)
		  AND matched_by <> 'cashfree'
		  AND provider <> 'cashfree'`, txnID))
}

func (r *PaymentRepo) GetByCFPaymentID(ctx context.Context, cfID string) (*domain.Payment, error) {
	return scanPayment(r.db.QueryRow(ctx, `SELECT `+paymentCols+` FROM payments WHERE cf_payment_id=$1`, cfID))
}

func (r *PaymentRepo) GetByProviderPaymentID(ctx context.Context, providerPaymentID string) (*domain.Payment, error) {
	return r.GetByCFPaymentID(ctx, providerPaymentID)
}

func (r *PaymentRepo) ListByProperty(ctx context.Context, propertyID uuid.UUID, matchedBy *domain.MatchedBy) ([]domain.Payment, error) {
	q := `
		SELECT DISTINCT ` + paymentCols + `
		FROM payments p
		WHERE (
			p.property_id = $1
			OR p.due_id IN (SELECT id FROM dues WHERE property_id=$1)
			OR p.id IN (SELECT pa.payment_id FROM payment_allocations pa JOIN dues d ON d.id = pa.due_id WHERE d.property_id=$1)
			OR p.tenant_id IN (SELECT id FROM tenants WHERE property_id=$1)
		)`
	args := []any{propertyID}
	if matchedBy != nil {
		q += ` AND matched_by=$2`
		args = append(args, *matchedBy)
	}
	q += ` ORDER BY matched_at DESC, id DESC LIMIT 50`
	rows, err := r.db.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Payment
	for rows.Next() {
		p, err := scanPayment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (r *PaymentRepo) ListByTenant(ctx context.Context, tenantID uuid.UUID) ([]domain.Payment, error) {
	rows, err := r.db.Query(ctx, `
		SELECT `+paymentCols+`
		FROM payments WHERE tenant_id=$1 ORDER BY matched_at DESC`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Payment
	for rows.Next() {
		p, err := scanPayment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// TryAcquirePaymentLock attempts to acquire a short-lived atomic lease for in-flight payment intent creation.
func (r *PaymentRepo) TryAcquirePaymentLock(ctx context.Context, dueID uuid.UUID, ttl time.Duration) (bool, error) {
	now := time.Now().UTC()
	cutoff := now.Add(-ttl)
	tag, err := r.db.Exec(ctx, `
		INSERT INTO payment_in_flight_lock (due_id, locked_at, expires_at)
		VALUES ($1, $2, $3)
		ON CONFLICT (due_id)
		DO UPDATE SET locked_at = EXCLUDED.locked_at, expires_at = EXCLUDED.expires_at
		WHERE payment_in_flight_lock.locked_at <= $4
	`, dueID, now, now.Add(ttl), cutoff)
	if err != nil {
		return false, fmt.Errorf("payment: acquire in-flight lock: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ReleasePaymentLock removes the in-flight lease for a due.
func (r *PaymentRepo) ReleasePaymentLock(ctx context.Context, dueID uuid.UUID) error {
	_, err := r.db.Exec(ctx, `DELETE FROM payment_in_flight_lock WHERE due_id = $1`, dueID)
	if err != nil {
		return fmt.Errorf("payment: release in-flight lock: %w", err)
	}
	return nil
}

// RecordProcessedEvent inserts into processed_webhook_events inside the calling transaction.
// Returns true if newly inserted, or false if already processed.
func (r *PaymentRepo) RecordProcessedEvent(ctx context.Context, provider, eventType, providerRefID, eventStatus string) (bool, error) {
	if provider == "" {
		provider = "cashfree"
	}
	tag, err := r.db.Exec(ctx, `
		INSERT INTO processed_webhook_events (provider, event_type, provider_reference_id, event_status, created_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (provider, event_type, provider_reference_id, event_status) DO NOTHING
	`, provider, eventType, providerRefID, eventStatus)
	if err != nil {
		return false, fmt.Errorf("payment: record processed event: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// DeleteProcessedEvent removes a recorded event from processed_webhook_events.
// Used to release idempotency reservations when webhook processing encounters a transient error.
func (r *PaymentRepo) DeleteProcessedEvent(ctx context.Context, provider, eventType, providerRefID string) error {
	if provider == "" {
		provider = "cashfree"
	}
	_, err := r.db.Exec(ctx, `
		DELETE FROM processed_webhook_events
		WHERE provider = $1 AND event_type = $2 AND provider_reference_id = $3
	`, provider, eventType, providerRefID)
	if err != nil {
		return fmt.Errorf("payment: delete processed event: %w", err)
	}
	return nil
}

// HasProcessedEvent checks if a webhook event with the given provider, eventType, providerRefID, and eventStatus
// has already been recorded in processed_webhook_events.
func (r *PaymentRepo) HasProcessedEvent(ctx context.Context, provider, eventType, providerRefID, eventStatus string) (bool, error) {
	if provider == "" {
		provider = "cashfree"
	}
	var exists bool
	err := r.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM processed_webhook_events
			WHERE provider = $1 AND event_type = $2 AND provider_reference_id = $3 AND event_status = $4
		)
	`, provider, eventType, providerRefID, eventStatus).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("payment: check processed event: %w", err)
	}
	return exists, nil
}

// RecordWebhookEvent provides backwards compatibility with older interfaces.
func (r *PaymentRepo) RecordWebhookEvent(ctx context.Context, dedupKey, provider, eventType string) (bool, error) {
	return r.RecordProcessedEvent(ctx, provider, eventType, dedupKey, "")
}

// CreateAllocation links a payment to a due for net paid derived accounting.
func (r *PaymentRepo) CreateAllocation(ctx context.Context, paymentID, dueID uuid.UUID, amountPaise int64) error {
	_, err := r.db.Exec(ctx, `
		INSERT INTO payment_allocations (payment_id, due_id, amount_paise, created_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (payment_id, due_id) DO UPDATE SET amount_paise = EXCLUDED.amount_paise`,
		paymentID, dueID, amountPaise)
	return err
}

func (r *PaymentRepo) ListAllocationsByPayment(ctx context.Context, paymentID uuid.UUID) ([]domain.PaymentAllocation, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, payment_id, due_id, amount_paise, created_at
		FROM payment_allocations WHERE payment_id=$1`, paymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.PaymentAllocation
	for rows.Next() {
		var a domain.PaymentAllocation
		if err := rows.Scan(&a.ID, &a.PaymentID, &a.DueID, &a.AmountPaise, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (r *PaymentRepo) ListAllocationsByPaymentForUpdate(ctx context.Context, paymentID uuid.UUID) ([]domain.PaymentAllocation, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, payment_id, due_id, amount_paise, created_at
		FROM payment_allocations
		WHERE payment_id = $1
		ORDER BY due_id ASC, id ASC
		FOR UPDATE`, paymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.PaymentAllocation
	for rows.Next() {
		var a domain.PaymentAllocation
		if err := rows.Scan(&a.ID, &a.PaymentID, &a.DueID, &a.AmountPaise, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (r *PaymentRepo) LockRefundsByPayment(ctx context.Context, paymentID uuid.UUID) error {
	rows, err := r.db.Query(ctx, `
		SELECT id FROM gateway_refunds
		WHERE payment_id = $1
		ORDER BY created_at ASC, id ASC
		FOR UPDATE`, paymentID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (r *PaymentRepo) CreateWebhookEvent(ctx context.Context, evt *domain.WebhookEvent) error {
	if evt.Provider == "" {
		evt.Provider = "cashfree"
	}
	now := time.Now().UTC()
	evt.ReceivedAt = now
	return r.db.QueryRow(ctx, `
		INSERT INTO webhook_events (provider, event_type, signature, timestamp_header, raw_payload, processing_status, received_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id`,
		evt.Provider, evt.EventType, evt.Signature, evt.TimestampHeader, evt.RawPayload, evt.ProcessingStatus, evt.ReceivedAt,
	).Scan(&evt.ID)
}

func (r *PaymentRepo) UpdateWebhookEventStatus(ctx context.Context, id uuid.UUID, status string, errMsg *string) error {
	tag, err := r.db.Exec(ctx, `
		UPDATE webhook_events
		SET processing_status=$2, error_message=$3, processed_at=NOW()
		WHERE id=$1`, id, status, errMsg)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("webhook event %s: expected 1 row updated, got %d", id, tag.RowsAffected())
	}
	return nil
}

func (r *PaymentRepo) RecordUnmatchedReceipt(ctx context.Context, orderID, paymentID string, intentID *uuid.UUID, amountPaise int64, failureReason string, payload []byte) error {
	return r.RecordUnmatchedReceiptWithCurrency(ctx, orderID, paymentID, intentID, amountPaise, "INR", failureReason, payload)
}

const maxMalformedRawPayloadBytes = 64 * 1024

func parseHex4(b []byte) (uint16, bool) {
	if len(b) < 4 {
		return 0, false
	}
	var v uint16
	for i := 0; i < 4; i++ {
		c := b[i]
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= uint16(c - '0')
		case c >= 'a' && c <= 'f':
			v |= uint16(c - 'a' + 10)
		case c >= 'A' && c <= 'F':
			v |= uint16(c - 'A' + 10)
		default:
			return 0, false
		}
	}
	return v, true
}

// IsValidPGJSONB reports whether data is valid UTF-8, valid JSON, and free of
// PostgreSQL JSONB-disallowed NUL bytes/escapes (\x00, \u0000) and unpaired
// UTF-16 surrogates (\uD800-\uDFFF). Escaped backslashes (e.g. \\u0000) are
// handled accurately via string-state scanning.
func IsValidPGJSONB(data []byte) bool {
	if len(data) == 0 || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 || !json.Valid(data) {
		return false
	}
	inString := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			continue
		}
		if c == '"' {
			inString = false
			continue
		}
		if c != '\\' {
			continue
		}
		// Inside a JSON string after a single unescaped backslash.
		if i+1 >= len(data) {
			return false
		}
		next := data[i+1]
		if next != 'u' {
			// Skip escaped char (including \\, \", \n, etc.) so \\u0000 is NOT treated as \u0000.
			i++
			continue
		}
		u1, ok := parseHex4(data[i+2:])
		if !ok {
			return false
		}
		if u1 == 0x0000 {
			return false
		}
		i += 5 // advance to last hex digit of \uXXXX
		if utf16.IsSurrogate(rune(u1)) {
			// Must be a high surrogate immediately followed by a low surrogate \uDC00-\uDFFF.
			if u1 < 0xD800 || u1 > 0xDBFF {
				return false
			}
			if i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
				return false
			}
			u2, ok2 := parseHex4(data[i+3:])
			if !ok2 || u2 < 0xDC00 || u2 > 0xDFFF {
				return false
			}
			i += 6 // consume the paired low surrogate \uYYYY
		}
	}
	return true
}

// NormalizeUnmatchedRawPayload ensures any payload written to unmatched_gateway_receipts.raw_payload
// (JSONB NOT NULL) is valid, non-empty, PostgreSQL-JSONB-safe JSON.
//   - nil / empty / whitespace-only -> {}
//   - valid PG JSONB (valid UTF-8, valid JSON, no \x00/\u0000 or unpaired surrogates) -> preserved verbatim (trimmed)
//   - malformed / invalid UTF-8 / NUL / lone-surrogate payload -> wrapped into a bounded valid JSON object
func NormalizeUnmatchedRawPayload(payload []byte) []byte {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return []byte("{}")
	}
	if IsValidPGJSONB(trimmed) {
		return trimmed
	}

	// Strip literal NUL bytes (Go's json.Marshal would otherwise re-encode \x00 as \u0000)
	// and coerce invalid UTF-8 to U+FFFD. Literal backslash sequences like \u0000 are
	// escaped as \\u0000 by json.Marshal, which is valid PostgreSQL JSONB.
	sanitized := strings.ReplaceAll(string(trimmed), "\x00", "")
	sanitized = strings.ToValidUTF8(sanitized, "\uFFFD")

	truncated := false
	if len(sanitized) > maxMalformedRawPayloadBytes {
		sanitized = strings.ToValidUTF8(sanitized[:maxMalformedRawPayloadBytes], "")
		truncated = true
	}

	wrapped := map[string]any{
		"_malformed_raw_payload": sanitized,
	}
	if truncated {
		wrapped["_truncated"] = true
	}
	out, err := json.Marshal(wrapped)
	if err != nil {
		return []byte("{}")
	}
	return out
}

func normalizeUnmatchedRawPayload(payload []byte) []byte {
	return NormalizeUnmatchedRawPayload(payload)
}

// RecordUnmatchedReceiptWithCurrency persists an unmatched gateway capture along
// with its actual reported currency (using "UNKNOWN" if blank rather than defaulting to INR).
func (r *PaymentRepo) RecordUnmatchedReceiptWithCurrency(ctx context.Context, orderID, paymentID string, intentID *uuid.UUID, amountPaise int64, currency, failureReason string, payload []byte) error {
	curr := strings.ToUpper(strings.TrimSpace(currency))
	if curr == "" {
		curr = "UNKNOWN"
	}
	safePayload := normalizeUnmatchedRawPayload(payload)
	_, err := r.db.Exec(ctx, `
		INSERT INTO unmatched_gateway_receipts (
			provider, provider_order_id, provider_payment_id, cf_payment_id,
			payment_intent_id, due_id, property_id, tenant_id,
			amount_paise, currency, failure_reason, raw_payload, status, created_at, updated_at
		)
		SELECT
			'cashfree', $1, $2, $2,
			pi.id, linked.due_id, pi.property_id, linked.tenant_id,
			$4, $5, $6, $7, 'held', NOW(), NOW()
		FROM (SELECT 1) AS dummy
		LEFT JOIN LATERAL (
			SELECT id, due_id, property_id FROM payment_intents
			WHERE (id = $3 OR ($3 IS NULL AND provider_order_id = $1))
			ORDER BY created_at DESC LIMIT 1
		) pi ON true
		LEFT JOIN LATERAL (
			SELECT d.id AS due_id, d.property_id, d.tenant_id
			FROM (
				SELECT pi.due_id AS due_id WHERE pi.due_id IS NOT NULL
				UNION
				SELECT pid.due_id FROM payment_intent_dues pid WHERE pid.payment_intent_id = pi.id
			) intent_due
			JOIN dues d ON d.id = intent_due.due_id
			ORDER BY d.due_date ASC, d.id ASC
			LIMIT 1
		) linked ON true
		ON CONFLICT (provider, provider_payment_id) DO NOTHING`,
		orderID, paymentID, intentID, amountPaise, curr, failureReason, safePayload)
	return err
}

// LinkUnmatchedReceiptPayment links the unapplied payment row to the held receipt.
// This is required so owner resolution updates the existing capture rather than
// attempting to create a second payment with the same provider payment ID.
func (r *PaymentRepo) LinkUnmatchedReceiptPaymentByProvider(ctx context.Context, orderID, providerPaymentID string, paymentID uuid.UUID) error {
	if paymentID == uuid.Nil || strings.TrimSpace(orderID) == "" || strings.TrimSpace(providerPaymentID) == "" {
		return errors.New("link unmatched receipt: order ID, provider payment ID and payment ID are required")
	}
	result, err := r.db.Exec(ctx, `
		UPDATE unmatched_gateway_receipts
		SET payment_id = $1, updated_at = NOW()
		WHERE provider = 'cashfree'
		  AND provider_order_id = $2
		  AND provider_payment_id = $3
		  AND status <> 'resolved'
		  AND (payment_id IS NULL OR payment_id = $1)`, paymentID, orderID, providerPaymentID)
	if err != nil {
		return fmt.Errorf("link unmatched receipt payment: %w", err)
	}
	if result.RowsAffected() == 1 {
		return nil
	}
	var existingPaymentID *uuid.UUID
	lookupErr := r.db.QueryRow(ctx, `
		SELECT payment_id FROM unmatched_gateway_receipts
		WHERE provider = 'cashfree' AND provider_order_id = $1 AND provider_payment_id = $2`,
		orderID, providerPaymentID,
	).Scan(&existingPaymentID)
	if lookupErr != nil {
		return fmt.Errorf("link unmatched receipt payment affected no row: %w", lookupErr)
	}
	if existingPaymentID != nil && *existingPaymentID == paymentID {
		return nil
	}
	return errors.New("unmatched receipt is missing, resolved, or linked to a different payment")
}

const unmatchedReceiptCols = `id, property_id, payment_intent_id, due_id, tenant_id, payment_id, provider, provider_order_id, provider_payment_id, cf_payment_id, amount_paise, currency, payment_method, failure_reason, raw_payload, status, resolved_at, resolved_by, resolution_action, resolution_refund_id, resolution_idempotency_key, resolution_notes, held_notified_at, resolution_notified_at, created_at, updated_at`

func scanUnmatchedReceipt(row pgx.Row) (*domain.UnmatchedGatewayReceipt, error) {
	var r domain.UnmatchedGatewayReceipt
	err := row.Scan(
		&r.ID, &r.PropertyID, &r.PaymentIntentID, &r.DueID, &r.TenantID, &r.PaymentID,
		&r.Provider, &r.ProviderOrderID, &r.ProviderPaymentID, &r.CFPaymentID,
		&r.AmountPaise, &r.Currency, &r.PaymentMethod, &r.FailureReason, &r.RawPayload,
		&r.Status, &r.ResolvedAt, &r.ResolvedBy, &r.ResolutionAction, &r.ResolutionRefundID,
		&r.ResolutionIdempotencyKey, &r.ResolutionNotes, &r.HeldNotifiedAt,
		&r.ResolutionNotifiedAt, &r.CreatedAt, &r.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if r.ProviderPaymentID == "" && r.CFPaymentID != nil {
		r.ProviderPaymentID = *r.CFPaymentID
	}
	if r.CFPaymentID == nil && r.ProviderPaymentID != "" {
		r.CFPaymentID = &r.ProviderPaymentID
	}
	return &r, nil
}

func (r *PaymentRepo) GetUnmatchedReceiptByID(ctx context.Context, id uuid.UUID) (*domain.UnmatchedGatewayReceipt, error) {
	return scanUnmatchedReceipt(r.db.QueryRow(ctx, `SELECT `+unmatchedReceiptCols+` FROM unmatched_gateway_receipts WHERE id=$1`, id))
}

func (r *PaymentRepo) GetUnmatchedReceiptByPaymentID(ctx context.Context, paymentID uuid.UUID) (*domain.UnmatchedGatewayReceipt, error) {
	return scanUnmatchedReceipt(r.db.QueryRow(ctx, `SELECT `+unmatchedReceiptCols+` FROM unmatched_gateway_receipts WHERE payment_id=$1`, paymentID))
}

func (r *PaymentRepo) GetUnmatchedReceiptByProviderPaymentID(ctx context.Context, provider, providerPaymentID string) (*domain.UnmatchedGatewayReceipt, error) {
	return scanUnmatchedReceipt(r.db.QueryRow(ctx, `SELECT `+unmatchedReceiptCols+` FROM unmatched_gateway_receipts WHERE provider=$1 AND (provider_payment_id=$2 OR cf_payment_id=$2)`, provider, providerPaymentID))
}

func (r *PaymentRepo) ListUnmatchedReceipts(ctx context.Context, propertyID uuid.UUID, status string) ([]domain.UnmatchedGatewayReceipt, error) {
	query := `SELECT ` + unmatchedReceiptCols + ` FROM unmatched_gateway_receipts WHERE property_id = $1`
	var rows pgx.Rows
	var err error
	if status != "" {
		query += ` AND status = $2 ORDER BY created_at ASC`
		rows, err = r.db.Query(ctx, query, propertyID, status)
	} else {
		query += ` ORDER BY created_at ASC`
		rows, err = r.db.Query(ctx, query, propertyID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []domain.UnmatchedGatewayReceipt
	for rows.Next() {
		item, err := scanUnmatchedReceipt(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *item)
	}
	return list, rows.Err()
}

func (r *PaymentRepo) ListUnmatchedReceiptsByTenant(ctx context.Context, tenantID uuid.UUID) ([]domain.UnmatchedGatewayReceipt, error) {
	rows, err := r.db.Query(ctx, `
		SELECT `+unmatchedReceiptCols+`
		FROM unmatched_gateway_receipts
		WHERE tenant_id = $1
		ORDER BY created_at DESC`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []domain.UnmatchedGatewayReceipt
	for rows.Next() {
		item, err := scanUnmatchedReceipt(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *item)
	}
	return list, rows.Err()
}

func (r *PaymentRepo) MarkUnmatchedReceiptResolving(ctx context.Context, receiptID uuid.UUID, idempotencyKey string, notes string) error {
	res, err := r.db.Exec(ctx, `
		UPDATE unmatched_gateway_receipts
		SET status = 'resolving',
		    resolution_idempotency_key = $1,
		    resolution_notes = $2,
		    updated_at = NOW()
		WHERE id = $3 AND status = 'held'`,
		idempotencyKey, notes, receiptID)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 0 {
		return errors.New("receipt is not in held status or does not exist")
	}
	return nil
}

func (r *PaymentRepo) LinkUnmatchedReceiptRefund(ctx context.Context, receiptID uuid.UUID, refundID uuid.UUID) error {
	_, err := r.db.Exec(ctx, `
		UPDATE unmatched_gateway_receipts
		SET resolution_refund_id = $1,
		    updated_at = NOW()
		WHERE id = $2`, refundID, receiptID)
	return err
}

func (r *PaymentRepo) LinkUnmatchedReceiptPayment(ctx context.Context, receiptID uuid.UUID, paymentID uuid.UUID) error {
	_, err := r.db.Exec(ctx, `
		UPDATE unmatched_gateway_receipts
		SET payment_id = $1,
		    updated_at = NOW()
		WHERE id = $2`, paymentID, receiptID)
	return err
}

func (r *PaymentRepo) MarkUnmatchedReceiptHeldNotified(ctx context.Context, receiptID uuid.UUID) error {
	_, err := r.db.Exec(ctx, `
		UPDATE unmatched_gateway_receipts
		SET held_notified_at = NOW(), updated_at = NOW()
		WHERE id = $1`, receiptID)
	return err
}

func (r *PaymentRepo) MarkUnmatchedReceiptResolutionNotified(ctx context.Context, receiptID uuid.UUID) error {
	_, err := r.db.Exec(ctx, `
		UPDATE unmatched_gateway_receipts
		SET resolution_notified_at = NOW(), updated_at = NOW()
		WHERE id = $1`, receiptID)
	return err
}

// resolveQuarantineIfReceiptsAreClosed releases a payment-intent quarantine only
// after every unmatched receipt for that provider order has a completed owner action.
// It runs in the same transaction that resolves the receipt.
func resolveQuarantineIfReceiptsAreClosed(ctx context.Context, tx pgx.Tx, paymentIntentID *uuid.UUID, providerOrderID string) error {
	if (paymentIntentID == nil || *paymentIntentID == uuid.Nil) && strings.TrimSpace(providerOrderID) == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `
		UPDATE payment_intent_quarantine q
		SET status = 'resolved',
		    last_error = NULL,
		    resolved_at = COALESCE(resolved_at, NOW()),
		    updated_at = NOW()
		WHERE (($1::uuid IS NOT NULL AND q.payment_intent_id = $1) OR ($2 <> '' AND q.provider_order_id = $2))
		  AND q.status <> 'resolved'
		  AND q.last_provider_status IN ('PAID', 'EXPIRED', 'TERMINATED')
		  AND q.terminal_confirmation_count >= 2
		  AND NOT EXISTS (
		      SELECT 1
		      FROM unmatched_gateway_receipts r
		      WHERE (r.payment_intent_id = q.payment_intent_id OR r.provider_order_id = q.provider_order_id)
		        AND r.status <> 'resolved'
		  )`, paymentIntentID, strings.TrimSpace(providerOrderID))
	if err != nil {
		return fmt.Errorf("resolve payment intent quarantine after receipt resolution: %w", err)
	}
	return nil
}

var (
	ErrReceiptNotHeld       = errors.New("cannot apply credit: receipt is not held")
	ErrReceiptCreditInvalid = errors.New("cannot apply credit: invalid receipt")
)

func (r *PaymentRepo) ResolveUnmatchedReceiptAsCredit(ctx context.Context, receiptID uuid.UUID, resolvedBy uuid.UUID, idempotencyKey string, notes string) (*domain.Payment, error) {
	pool, isPool := r.db.(*pgxpool.Pool)
	if isPool {
		var res *domain.Payment
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			var err error
			res, err = r.WithTx(tx).ResolveUnmatchedReceiptAsCredit(ctx, receiptID, resolvedBy, idempotencyKey, notes)
			return err
		})
		return res, err
	}

	tx, ok := r.db.(pgx.Tx)
	if !ok {
		return nil, errors.New("database connection does not support transactions")
	}

	row := tx.QueryRow(ctx, `SELECT `+unmatchedReceiptCols+` FROM unmatched_gateway_receipts WHERE id = $1 FOR UPDATE`, receiptID)
	receipt, err := scanUnmatchedReceipt(row)
	if err != nil {
		return nil, fmt.Errorf("fetch unmatched receipt: %w", err)
	}

	if receipt.Status == domain.ReceiptStatusResolved {
		if receipt.ResolutionIdempotencyKey != nil && *receipt.ResolutionIdempotencyKey == idempotencyKey &&
			receipt.ResolutionAction != nil && *receipt.ResolutionAction == domain.ReceiptActionCredit {
			if receipt.PaymentID != nil {
				return r.WithTx(tx).GetByID(ctx, *receipt.PaymentID)
			}
		}
		return nil, fmt.Errorf("receipt %s is already resolved", receiptID)
	}
	if receipt.Status != domain.ReceiptStatusHeld {
		return nil, fmt.Errorf("%w: receipt status is %q, expected %q", ErrReceiptNotHeld, receipt.Status, domain.ReceiptStatusHeld)
	}
	if strings.ToUpper(strings.TrimSpace(receipt.Currency)) != "INR" {
		return nil, fmt.Errorf("%w: unsupported currency %q (INR required)", ErrReceiptCreditInvalid, receipt.Currency)
	}
	if receipt.AmountPaise <= 0 {
		return nil, fmt.Errorf("%w: receipt amount must be positive", ErrReceiptCreditInvalid)
	}
	if receipt.PropertyID == nil || *receipt.PropertyID == uuid.Nil {
		return nil, fmt.Errorf("%w: receipt has no property assigned", ErrReceiptCreditInvalid)
	}

	if receipt.TenantID == nil {
		return nil, fmt.Errorf("%w: receipt has no tenant assigned", ErrReceiptCreditInvalid)
	}
	tenantID := *receipt.TenantID

	// Canonical lock hierarchy: Level 0 (unmatched_gateway_receipts) -> Level 1 (tenants) -> Level 3 (payments).
	var lockedTenantID uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM tenants WHERE id = $1 FOR UPDATE`, tenantID).Scan(&lockedTenantID); err != nil {
		return nil, fmt.Errorf("lock tenant for unmatched receipt credit: %w", err)
	}

	txPayRepo := r.WithTx(tx)
	var paymentID uuid.UUID
	var p *domain.Payment
	enqueueUnappliedMirror := func(pay *domain.Payment) error {
		matchedBy := pay.MatchedBy
		if matchedBy == "" {
			matchedBy = domain.MatchedByCashfree
		}
		mirrorPayload := domain.PaymentMirrorPayload{
			PropertyID:     *receipt.PropertyID,
			PaymentID:      pay.ID,
			UnappliedPaise: int64(pay.Amount),
			IsUnapplied:    true,
			MatchedAt:      pay.MatchedAt,
			MatchedBy:      matchedBy,
			AmountPaise:    int64(pay.Amount),
		}
		rawPayload, err := json.Marshal(mirrorPayload)
		if err != nil {
			return fmt.Errorf("marshal payment mirror outbox payload: %w", err)
		}
		outboxKey := fmt.Sprintf("payment_mirror:%s", pay.ID)
		_, err = tx.Exec(ctx, `
			INSERT INTO ledger_outbox_events (event_type, property_id, source_id, payload, idempotency_key, created_at)
			VALUES ($1, $2, $3, $4, $5, NOW())
			ON CONFLICT (idempotency_key) DO NOTHING`,
			domain.LedgerOutboxPayment, *receipt.PropertyID, pay.ID, rawPayload, outboxKey,
		)
		if err != nil {
			return fmt.Errorf("enqueue payment ledger outbox: %w", err)
		}
		return nil
	}

	if receipt.PaymentID != nil {
		paymentID = *receipt.PaymentID
		p, err = txPayRepo.GetByIDForUpdate(ctx, paymentID)
		if err != nil {
			return nil, fmt.Errorf("get existing payment: %w", err)
		}
		if p.Amount <= 0 {
			return nil, fmt.Errorf("%w: non-positive payment is ineligible", ErrReceiptCreditInvalid)
		}
		if p.Amount != receipt.AmountPaise {
			return nil, fmt.Errorf("%w: payment amount (%d) does not match receipt amount (%d)", ErrReceiptCreditInvalid, p.Amount, receipt.AmountPaise)
		}
		if p.PropertyID == nil || *p.PropertyID != *receipt.PropertyID {
			return nil, fmt.Errorf("%w: payment property does not match receipt property", ErrReceiptCreditInvalid)
		}
		if p.TenantID != tenantID {
			return nil, fmt.Errorf("%w: payment tenant does not match receipt tenant", ErrReceiptCreditInvalid)
		}
		if p.Provider != receipt.Provider {
			return nil, fmt.Errorf("%w: payment provider %q does not match receipt provider %q", ErrReceiptCreditInvalid, p.Provider, receipt.Provider)
		}
		if !p.IsUnapplied {
			return nil, fmt.Errorf("%w: payment is already applied and cannot be converted to advance credit", ErrReceiptNotHeld)
		}
		hasCorr, err := txPayRepo.HasCorrectionParticipation(ctx, p.ID)
		if err != nil {
			return nil, fmt.Errorf("check correction participation: %w", err)
		}
		if hasCorr {
			return nil, errors.New("cannot apply credit: payment is involved in a financial correction")
		}
		refundedPaise, reservedPaise, err := txPayRepo.GetPaymentRefundAggregates(ctx, p.ID)
		if err != nil {
			return nil, fmt.Errorf("check payment refund aggregates: %w", err)
		}
		if refundedPaise > 0 || reservedPaise > 0 {
			return nil, errors.New("cannot apply credit: payment already has existing or pending refund")
		}
		note := "applied as advance credit by owner"
		if notes != "" {
			note = notes
		}
		_, err = tx.Exec(ctx, `
			UPDATE payments
			SET is_unapplied = false, raw_note = $1
			WHERE id = $2`, note, paymentID)
		if err != nil {
			return nil, fmt.Errorf("update payment unapplied status: %w", err)
		}
		p.IsUnapplied = false
		p.RawNote = &note
		if err := enqueueUnappliedMirror(p); err != nil {
			return nil, err
		}
	} else {
		paymentID = uuid.New()
		note := "applied as advance credit by owner from unmatched receipt"
		if notes != "" {
			note = notes
		}
		now := time.Now().UTC()
		// M-3: Keep due_id NULL and is_unapplied = true so trg_payments_auto_allocate_single_due
		// never fires and double-allocates the receipt while tenants.credit_balance_paise is incremented.
		p = &domain.Payment{
			ID:                paymentID,
			PropertyID:        receipt.PropertyID,
			DueID:             uuid.Nil,
			TenantID:          tenantID,
			Amount:            receipt.AmountPaise,
			Provider:          receipt.Provider,
			ProviderPaymentID: &receipt.ProviderPaymentID,
			CFPaymentID:       &receipt.ProviderPaymentID,
			MatchedBy:         domain.MatchedByCashfree,
			RecordedBy:        &resolvedBy,
			MatchedAt:         now,
			IsUnapplied:       true,
			RawNote:           &note,
			CreatedAt:         now,
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO payments (id, property_id, due_id, tenant_id, amount, provider, provider_payment_id, cf_payment_id, matched_by, recorded_by, matched_at, is_unapplied, raw_note, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
			p.ID, p.PropertyID, nil, p.TenantID, p.Amount, p.Provider, p.ProviderPaymentID, p.CFPaymentID, p.MatchedBy, p.RecordedBy, p.MatchedAt, p.IsUnapplied, p.RawNote, p.CreatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("insert payment from receipt: %w", err)
		}
		if err := enqueueUnappliedMirror(p); err != nil {
			return nil, err
		}
		if receipt.PaymentIntentID != nil {
			if _, err := tx.Exec(ctx, `UPDATE payment_intents SET status = 'paid', updated_at = NOW() WHERE id = $1 AND status <> 'paid'`, *receipt.PaymentIntentID); err != nil {
				return nil, fmt.Errorf("update payment intent status to paid: %w", err)
			}
		}
	}

	_, err = tx.Exec(ctx, `
		UPDATE tenants
		SET credit_balance_paise = credit_balance_paise + $1, updated_at = NOW()
		WHERE id = $2`, receipt.AmountPaise, tenantID)
	if err != nil {
		return nil, fmt.Errorf("update tenant credit balance: %w", err)
	}

	now := time.Now().UTC()
	action := domain.ReceiptActionCredit
	_, err = tx.Exec(ctx, `
		UPDATE unmatched_gateway_receipts
		SET status = $1,
		    resolved_at = $2,
		    resolved_by = $3,
		    resolution_action = $4,
		    resolution_idempotency_key = $5,
		    resolution_notes = $6,
		    payment_id = $7,
		    updated_at = $2
		WHERE id = $8`,
		domain.ReceiptStatusResolved, now, resolvedBy, action, idempotencyKey, notes, paymentID, receiptID)
	if err != nil {
		return nil, fmt.Errorf("update receipt resolved: %w", err)
	}
	if err := resolveQuarantineIfReceiptsAreClosed(ctx, tx, receipt.PaymentIntentID, receipt.ProviderOrderID); err != nil {
		return nil, err
	}

	if receipt.PropertyID != nil {
		payloadBytes, _ := json.Marshal(map[string]any{
			"receipt_id":   receiptID,
			"payment_id":   paymentID,
			"amount_paise": receipt.AmountPaise,
			"action":       action,
		})
		_, _ = tx.Exec(ctx, `
			INSERT INTO outbox_events (event_type, property_id, tenant_id, actor_role, payload)
			VALUES ($1, $2, $3, $4, $5)`,
			"UnappliedReceiptResolved", *receipt.PropertyID, tenantID, "owner", payloadBytes)
	}

	return p, nil
}

const refundCols = `id, payment_id, property_id, provider, provider_refund_id, refund_reference, idempotency_key, amount_paise, status, cf_refund_id, reason, source, initiated_by, raw_response, created_at, updated_at`

func scanRefund(row pgx.Row) (*domain.GatewayRefund, error) {
	var ref domain.GatewayRefund
	err := row.Scan(
		&ref.ID, &ref.PaymentID, &ref.PropertyID, &ref.Provider, &ref.ProviderRefundID,
		&ref.RefundReference, &ref.IdempotencyKey, &ref.AmountPaise, &ref.Status,
		&ref.CFRefundID, &ref.Reason, &ref.Source, &ref.InitiatedBy,
		&ref.RawPayload, &ref.CreatedAt, &ref.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if ref.ProviderRefundID == nil && ref.CFRefundID != nil {
		ref.ProviderRefundID = ref.CFRefundID
	}
	if ref.CFRefundID == nil && ref.ProviderRefundID != nil {
		ref.CFRefundID = ref.ProviderRefundID
	}
	return &ref, nil
}

func (r *PaymentRepo) GetRefundByID(ctx context.Context, id uuid.UUID) (*domain.GatewayRefund, error) {
	return scanRefund(r.db.QueryRow(ctx, `SELECT `+refundCols+` FROM gateway_refunds WHERE id=$1`, id))
}

func (r *PaymentRepo) GetRefundByCFRefundID(ctx context.Context, cfRefundID string) (*domain.GatewayRefund, error) {
	return scanRefund(r.db.QueryRow(ctx, `SELECT `+refundCols+` FROM gateway_refunds WHERE cf_refund_id=$1`, cfRefundID))
}

func (r *PaymentRepo) GetRefundByProviderRefundID(ctx context.Context, providerRefundID string) (*domain.GatewayRefund, error) {
	return r.GetRefundByCFRefundID(ctx, providerRefundID)
}

func (r *PaymentRepo) GetRefundByReference(ctx context.Context, ref string) (*domain.GatewayRefund, error) {
	return scanRefund(r.db.QueryRow(ctx, `SELECT `+refundCols+` FROM gateway_refunds WHERE refund_reference=$1`, ref))
}

func (r *PaymentRepo) GetRefundByPaymentAndIdempotency(ctx context.Context, paymentID uuid.UUID, idempotencyKey string) (*domain.GatewayRefund, error) {
	return scanRefund(r.db.QueryRow(ctx, `SELECT `+refundCols+` FROM gateway_refunds WHERE payment_id=$1 AND idempotency_key=$2`, paymentID, idempotencyKey))
}

func (r *PaymentRepo) GetPaymentRefundAggregates(ctx context.Context, paymentID uuid.UUID) (refundedPaise int64, reservedPaise int64, err error) {
	err = r.db.QueryRow(ctx, `
		SELECT 
			COALESCE(SUM(CASE WHEN status = 'succeeded' THEN amount_paise ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status IN ('initiated', 'pending', 'on_hold', 'needs_review') THEN amount_paise ELSE 0 END), 0)
		FROM gateway_refunds
		WHERE payment_id = $1`, paymentID).Scan(&refundedPaise, &reservedPaise)
	return refundedPaise, reservedPaise, err
}

func (r *PaymentRepo) GetPaymentRefundedPaise(ctx context.Context, paymentID uuid.UUID) (int64, error) {
	var total int64
	err := r.db.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount_paise), 0)
		FROM gateway_refunds
		WHERE payment_id = $1 AND status NOT IN ('failed', 'cancelled')`, paymentID).Scan(&total)
	return total, err
}

func (r *PaymentRepo) ListRefundsByPayment(ctx context.Context, paymentID uuid.UUID) ([]domain.GatewayRefund, error) {
	rows, err := r.db.Query(ctx, `SELECT `+refundCols+` FROM gateway_refunds WHERE payment_id=$1 ORDER BY created_at ASC LIMIT 100`, paymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.GatewayRefund
	for rows.Next() {
		ref, err := scanRefund(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ref)
	}
	return out, rows.Err()
}

// ListRefundsByProperty returns gateway refunds for a property ordered newest first,
// optionally filtered by canonical status.
func (r *PaymentRepo) ListRefundsByProperty(ctx context.Context, propertyID uuid.UUID, status string, limit, offset int) ([]domain.GatewayRefund, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	var (
		rows pgx.Rows
		err  error
	)
	if status != "" {
		rows, err = r.db.Query(
			ctx,
			`SELECT `+refundCols+` FROM gateway_refunds WHERE property_id=$1 AND status=$2 ORDER BY created_at DESC LIMIT $3 OFFSET $4`,
			propertyID, status, limit, offset,
		)
	} else {
		rows, err = r.db.Query(
			ctx,
			`SELECT `+refundCols+` FROM gateway_refunds WHERE property_id=$1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`,
			propertyID, limit, offset,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.GatewayRefund
	for rows.Next() {
		ref, scanErr := scanRefund(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, *ref)
	}
	return out, rows.Err()
}

func (r *PaymentRepo) CreateOrUpdateRefund(ctx context.Context, ref *domain.GatewayRefund) error {
	now := time.Now().UTC()
	if ref.CreatedAt.IsZero() {
		ref.CreatedAt = now
	}
	ref.UpdatedAt = now
	if ref.Provider == "" {
		ref.Provider = "cashfree"
	}
	if ref.CFRefundID != nil && strings.TrimSpace(*ref.CFRefundID) == "" {
		ref.CFRefundID = nil
	}
	if ref.ProviderRefundID != nil && strings.TrimSpace(*ref.ProviderRefundID) == "" {
		ref.ProviderRefundID = nil
	}
	if ref.RefundReference != nil && strings.TrimSpace(*ref.RefundReference) == "" {
		ref.RefundReference = nil
	}
	if ref.Provider == "cashfree" {
		if ref.CFRefundID == nil && ref.ProviderRefundID != nil {
			ref.CFRefundID = ref.ProviderRefundID
		}
		if ref.ProviderRefundID == nil && ref.CFRefundID != nil {
			ref.ProviderRefundID = ref.CFRefundID
		}
	}
	if ref.ID == uuid.Nil {
		ref.ID = uuid.New()
	}
	err := r.db.QueryRow(ctx, `
		INSERT INTO gateway_refunds (id, payment_id, property_id, provider, provider_refund_id, cf_refund_id, refund_reference, idempotency_key, amount_paise, status, source, initiated_by, reason, raw_response, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		ON CONFLICT (id) DO UPDATE SET
			-- Mirrors domain.MergeRefundStatus: succeeded is final; failed/cancelled may only
			-- be upgraded to succeeded (the gateway is the source of truth for money movement).
			status = CASE
				WHEN gateway_refunds.status = 'succeeded' THEN gateway_refunds.status
				WHEN gateway_refunds.status IN ('failed', 'cancelled') AND EXCLUDED.status <> 'succeeded' THEN gateway_refunds.status
				ELSE EXCLUDED.status
			END,
			cf_refund_id = COALESCE(EXCLUDED.cf_refund_id, gateway_refunds.cf_refund_id),
			provider_refund_id = COALESCE(EXCLUDED.provider_refund_id, gateway_refunds.provider_refund_id),
			refund_reference = COALESCE(NULLIF(BTRIM(gateway_refunds.refund_reference, E' \t\n\r\f\v'), ''), EXCLUDED.refund_reference),
			amount_paise = CASE
				WHEN gateway_refunds.status = 'succeeded' THEN gateway_refunds.amount_paise
				WHEN gateway_refunds.status IN ('failed', 'cancelled') AND EXCLUDED.status <> 'succeeded' THEN gateway_refunds.amount_paise
				ELSE EXCLUDED.amount_paise
			END,
			raw_response = COALESCE(EXCLUDED.raw_response, gateway_refunds.raw_response),
			updated_at = NOW()
		RETURNING id, status`,
		ref.ID, ref.PaymentID, ref.PropertyID, ref.Provider, ref.ProviderRefundID, ref.CFRefundID,
		ref.RefundReference, ref.IdempotencyKey, ref.AmountPaise, ref.Status, ref.Source,
		ref.InitiatedBy, ref.Reason, ref.RawPayload, ref.CreatedAt, ref.UpdatedAt,
	).Scan(&ref.ID, &ref.Status)
	if err != nil && ref.IdempotencyKey != nil && *ref.IdempotencyKey != "" {
		var pgErr *pgconn.PgError
		_, hasCtxTx := TxFromContext(ctx)
		_, isDBTx := r.db.(pgx.Tx)
		if !hasCtxTx && !isDBTx && errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "uq_refund_idempotency" {
			existing, getErr := r.GetRefundByPaymentAndIdempotency(ctx, ref.PaymentID, *ref.IdempotencyKey)
			if getErr != nil {
				return fmt.Errorf("create or update refund idempotency conflict (%w): lookup existing failed: %w", err, getErr)
			}
			if existing != nil {
				*ref = *existing
				return nil
			}
		}
	}
	return err
}

// MarkRefundNeedsReviewIfInitiated transitions a refund to 'needs_review' only if it is
// still 'initiated' in the database, preventing stale 404 poll observations from overwriting
// newer gateway-confirmed states (such as 'pending', 'on_hold', or 'succeeded').
func (r *PaymentRepo) MarkRefundNeedsReviewIfInitiated(ctx context.Context, refundID uuid.UUID) (bool, error) {
	if refundID == uuid.Nil {
		return false, errors.New("mark refund needs_review: invalid refund identity")
	}
	tag, err := r.db.Exec(ctx, `
		UPDATE gateway_refunds
		SET status = $2,
		    updated_at = NOW()
		WHERE id = $1
		  AND status = $3`,
		refundID, domain.RefundStatusNeedsReview, domain.RefundStatusInitiated,
	)
	if err != nil {
		return false, fmt.Errorf("mark refund needs_review if initiated: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

func (r *PaymentRepo) CreateRefundAllocation(ctx context.Context, alloc *domain.RefundAllocation) error {
	dueID := uuid.Nil
	if alloc.DueID != nil {
		dueID = *alloc.DueID
	}
	_, err := r.db.Exec(ctx, `
		INSERT INTO refund_allocations (refund_id, due_id, amount_paise, created_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (refund_id, due_id) DO UPDATE SET amount_paise = EXCLUDED.amount_paise`,
		alloc.RefundID, dueID, alloc.AmountPaise)
	return err
}

func (r *PaymentRepo) GetDueNetPaidPaise(ctx context.Context, dueID uuid.UUID) (int64, error) {
	var netPaid int64
	err := r.db.QueryRow(ctx, `
		SELECT 
			COALESCE((SELECT SUM(amount_paise) FROM payment_allocations WHERE due_id = $1 AND NOT EXISTS (SELECT 1 FROM financial_corrections fc WHERE fc.original_payment_id = payment_allocations.payment_id)), 0) -
			COALESCE((SELECT SUM(ra.amount_paise) FROM refund_allocations ra JOIN gateway_refunds gr ON gr.id = ra.refund_id WHERE ra.due_id = $1 AND gr.status = 'succeeded'), 0) -
			COALESCE((SELECT SUM(amount_paise) FROM departure_due_adjustments WHERE due_id = $1), 0)`, dueID).Scan(&netPaid)
	return netPaid, err
}

func (r *PaymentRepo) GetDueUnreservedPaidPaise(ctx context.Context, dueID uuid.UUID) (int64, error) {
	var unreserved int64
	err := r.db.QueryRow(ctx, `
		SELECT 
			COALESCE((SELECT SUM(amount_paise) FROM payment_allocations WHERE due_id = $1 AND NOT EXISTS (SELECT 1 FROM financial_corrections fc WHERE fc.original_payment_id = payment_allocations.payment_id)), 0) -
			COALESCE((SELECT SUM(ra.amount_paise) FROM refund_allocations ra JOIN gateway_refunds gr ON gr.id = ra.refund_id WHERE ra.due_id = $1 AND gr.status NOT IN ('failed', 'cancelled')), 0) -
			COALESCE((SELECT SUM(amount_paise) FROM departure_due_adjustments WHERE due_id = $1), 0)`, dueID).Scan(&unreserved)
	return unreserved, err
}

func (r *PaymentRepo) GetPaymentDueRefundedPaise(ctx context.Context, paymentID, dueID, excludeRefundID uuid.UUID) (int64, error) {
	var refunded int64
	err := r.db.QueryRow(ctx, `
		SELECT COALESCE(SUM(ra.amount_paise), 0)
		FROM refund_allocations ra
		JOIN gateway_refunds gr ON gr.id = ra.refund_id
		WHERE ra.due_id = $1 AND gr.payment_id = $2 AND gr.id != $3 AND gr.status NOT IN ('failed', 'cancelled')`,
		dueID, paymentID, excludeRefundID).Scan(&refunded)
	return refunded, err
}

func (r *PaymentRepo) GetRefundDueIDs(ctx context.Context, refundID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.db.Query(ctx, `
		SELECT DISTINCT due_id 
		FROM refund_allocations 
		WHERE refund_id = $1 AND due_id IS NOT NULL`, refundID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err == nil && id != uuid.Nil {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

func (r *PaymentRepo) ListStaleNonTerminalRefunds(ctx context.Context, olderThan time.Time) ([]domain.GatewayRefund, error) {
	rows, err := r.db.Query(ctx, `
		SELECT `+refundCols+`
		FROM gateway_refunds
		WHERE status IN ('initiated', 'pending', 'on_hold', 'needs_review')
			AND created_at < $1
			AND refund_reference IS NOT NULL
			AND BTRIM(refund_reference, E' \t\n\r\f\v') <> ''
		ORDER BY created_at ASC`, olderThan)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.GatewayRefund
	for rows.Next() {
		ref, err := scanRefund(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ref)
	}
	return out, rows.Err()
}

func collectRefundReconcileDueIDs(
	ctx context.Context,
	db DBTX,
	refundID, paymentPrimaryDueID, paymentID uuid.UUID,
) ([]uuid.UUID, error) {
	if refundID == uuid.Nil || paymentID == uuid.Nil {
		return nil, errors.New("collect refund reconcile due IDs: nil refund_id or payment_id")
	}
	dueMap := make(map[uuid.UUID]struct{})
	if paymentPrimaryDueID != uuid.Nil {
		dueMap[paymentPrimaryDueID] = struct{}{}
	}

	queries := []struct {
		name string
		sql  string
		arg  uuid.UUID
	}{
		{name: "refund_allocations", sql: `SELECT due_id FROM refund_allocations WHERE refund_id = $1`, arg: refundID},
		{name: "payment_allocations", sql: `SELECT due_id FROM payment_allocations WHERE payment_id = $1`, arg: paymentID},
	}

	for _, q := range queries {
		rows, err := db.Query(ctx, q.sql, q.arg)
		if err != nil {
			return nil, fmt.Errorf("query %s for refund reconcile: %w", q.name, err)
		}
		if rows == nil {
			return nil, fmt.Errorf("query %s for refund reconcile: nil rows", q.name)
		}
		for rows.Next() {
			var dID *uuid.UUID
			if err := rows.Scan(&dID); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan %s due_id for refund reconcile: %w", q.name, err)
			}
			if dID != nil && *dID != uuid.Nil {
				dueMap[*dID] = struct{}{}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate %s for refund reconcile: %w", q.name, err)
		}
	}

	allDueIDs := make([]uuid.UUID, 0, len(dueMap))
	for dID := range dueMap {
		allDueIDs = append(allDueIDs, dID)
	}
	slices.SortFunc(allDueIDs, func(a, b uuid.UUID) int {
		return bytes.Compare(a[:], b[:])
	})
	return allDueIDs, nil
}

// ReleaseOrResolveReceiptOnRefundFailureTx handles an unmatched receipt linked
// to refundID when that refund reaches failed/cancelled. If another succeeded
// refund on the same payment already covers the full receipt amount (e.g. a late
// failed->succeeded confirmation on an earlier attempt), the receipt is marked
// resolved against that succeeded refund; otherwise it is reset to held so the
// owner can retry with a new Idempotency-Key.
func ReleaseOrResolveReceiptOnRefundFailureTx(ctx context.Context, tx pgx.Tx, refundID uuid.UUID) error {
	var receiptID uuid.UUID
	var paymentID, propertyID *uuid.UUID
	var receiptAmount int64
	err := tx.QueryRow(ctx, `
		SELECT id, payment_id, property_id, amount_paise
		FROM unmatched_gateway_receipts
		WHERE resolution_refund_id = $1 AND status = 'resolving'
		FOR UPDATE`, refundID).Scan(&receiptID, &paymentID, &propertyID, &receiptAmount)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load resolving unmatched receipt for refund failure: %w", err)
	}

	if paymentID != nil && *paymentID != uuid.Nil && propertyID != nil && *propertyID != uuid.Nil {
		var priorSucceededID uuid.UUID
		priorErr := tx.QueryRow(ctx, `
			SELECT id
			FROM gateway_refunds
			WHERE payment_id = $1
			  AND property_id = $2
			  AND status = 'succeeded'
			  AND amount_paise >= $3
			ORDER BY updated_at DESC, id ASC
			LIMIT 1`, *paymentID, *propertyID, receiptAmount).Scan(&priorSucceededID)
		if priorErr == nil {
			if _, err := tx.Exec(ctx, `
				UPDATE unmatched_gateway_receipts
				SET status = 'resolved',
				    resolved_at = NOW(),
				    resolution_action = 'refunded',
				    resolution_refund_id = $1,
				    resolution_idempotency_key = NULL,
				    updated_at = NOW()
				WHERE id = $2 AND status = 'resolving'`, priorSucceededID, receiptID); err != nil {
				return fmt.Errorf("resolve unmatched receipt from prior succeeded refund: %w", err)
			}
			return nil
		}
		if !errors.Is(priorErr, pgx.ErrNoRows) {
			return fmt.Errorf("check prior succeeded refund for receipt: %w", priorErr)
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE unmatched_gateway_receipts
		SET status = 'held',
		    resolution_refund_id = NULL,
		    resolution_idempotency_key = NULL,
		    updated_at = NOW()
		WHERE id = $1 AND resolution_refund_id = $2 AND status = 'resolving'`, receiptID, refundID); err != nil {
		return fmt.Errorf("reset unmatched receipt to held on refund failure: %w", err)
	}
	return nil
}

func (r *PaymentRepo) ReconcileRefundTransition(ctx context.Context, ref *domain.GatewayRefund, newStatus string) error {
	if ref == nil || ref.ID == uuid.Nil || ref.PaymentID == uuid.Nil {
		return errors.New("reconcile refund transition: invalid refund or payment identity")
	}
	origStatus := ref.Status
	origUpdatedAt := ref.UpdatedAt

	reconcile := func(txRepo *PaymentRepo, tx pgx.Tx) error {
		p, err := txRepo.GetByID(ctx, ref.PaymentID)
		if err != nil || p == nil {
			return fmt.Errorf("reconcile refund payment lookup: %w", err)
		}

		var dummy uuid.UUID
		// AUTH-05 Monotonic lock hierarchy: lock receipt before tenant if linked (including held receipt
		// on late failed/cancelled -> succeeded confirmation after resolution_refund_id was cleared).
		if _, err := tx.Exec(ctx, `SELECT id FROM unmatched_gateway_receipts WHERE resolution_refund_id = $1 OR payment_id = $2 ORDER BY id FOR UPDATE`, ref.ID, ref.PaymentID); err != nil {
			return fmt.Errorf("lock unmatched receipt for refund reconcile: %w", err)
		}

		if err := tx.QueryRow(ctx, `SELECT id FROM tenants WHERE id = $1 FOR UPDATE`, p.TenantID).Scan(&dummy); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("lock tenant for refund reconcile: %w", err)
		}

		txDueRepo := NewDueRepo(tx)
		// Collect all relevant due IDs (fail-closed) and lock them deterministically before locking payment and gateway refund.
		allDueIDs, err := collectRefundReconcileDueIDs(ctx, tx, ref.ID, p.DueID, p.ID)
		if err != nil {
			return err
		}
		if len(allDueIDs) > 0 {
			_, err = tx.Exec(ctx, `
				SELECT id FROM dues
				WHERE id = ANY($1)
				ORDER BY due_date ASC, id ASC FOR UPDATE`, allDueIDs)
			if err != nil {
				return fmt.Errorf("lock dues for refund reconcile: %w", err)
			}
		}

		var primaryDue *domain.Due
		if p.DueID != uuid.Nil {
			var pDueErr error
			primaryDue, pDueErr = txDueRepo.GetByID(ctx, p.DueID)
			if pDueErr != nil && !errors.Is(pDueErr, pgx.ErrNoRows) {
				return fmt.Errorf("load primary due for refund reconcile: %w", pDueErr)
			}
		}

		if err := tx.QueryRow(ctx, `SELECT id FROM payments WHERE id = $1 FOR UPDATE`, p.ID).Scan(&dummy); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("lock payment for refund reconcile: %w", err)
		}

		if err := tx.QueryRow(ctx, `SELECT id FROM gateway_refunds WHERE id = $1 FOR UPDATE`, ref.ID).Scan(&dummy); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("lock gateway refund for reconcile: %w", err)
		}

		prevStatus := ref.Status
		ref.Status = newStatus
		ref.UpdatedAt = time.Now().UTC()
		if err := txRepo.CreateOrUpdateRefund(ctx, ref); err != nil {
			return fmt.Errorf("update refund status in reconcile: %w", err)
		}
		// CreateOrUpdateRefund returns the persisted status. Side effects follow what is stored,
		// never what was merely requested, so a rejected regression cannot touch dues or ledger.
		if ref.Status != newStatus {
			slog.Warn("refund reconcile: requested status rejected by forward-only merge",
				"refund_id", ref.ID, "requested", newStatus, "persisted", ref.Status)
		}
		if newStatus == domain.RefundStatusSucceeded && ref.Status == domain.RefundStatusSucceeded &&
			(prevStatus == domain.RefundStatusFailed || prevStatus == domain.RefundStatusCancelled) {
			slog.Error("CRITICAL: refund previously marked failed/cancelled was confirmed succeeded by gateway; verify books",
				"refund_id", ref.ID, "payment_id", ref.PaymentID, "previous_status", prevStatus)
		}

		// Check if payment participates in any financial correction (all 3 columns)
		var corrID, corrPropID uuid.UUID
		corrErr := tx.QueryRow(ctx, `
			SELECT id, property_id
			FROM financial_corrections
			WHERE original_payment_id = $1
			   OR reversal_payment_id = $1
			   OR corrected_payment_id = $1
			LIMIT 1`, p.ID).Scan(&corrID, &corrPropID)
		if corrErr != nil && !errors.Is(corrErr, pgx.ErrNoRows) {
			return fmt.Errorf("check financial corrections in refund reconcile: %w", corrErr)
		}
		if corrErr == nil {
			switch ref.Status {
			case domain.RefundStatusSucceeded:
				propID := ref.PropertyID
				if propID == uuid.Nil && p.PropertyID != nil {
					propID = *p.PropertyID
				}
				if propID == uuid.Nil {
					propID = corrPropID
				}
				excID, inserted, excErr := recordRefundCorrectionExceptionTx(ctx, tx, propID, p.ID, ref.ID, corrID, p.TenantID, ref.AmountPaise)
				if excErr != nil {
					return excErr
				}
				if inserted {
					slog.Error("CRITICAL: succeeded refund overlaps financial correction",
						"refund_id", ref.ID, "payment_id", p.ID, "correction_id", corrID, "exception_id", excID)
				} else {
					slog.Warn("refund reconcile: reconciliation exception already exists for succeeded refund overlapping correction",
						"refund_id", ref.ID, "payment_id", p.ID, "correction_id", corrID)
				}
				if _, err := tx.Exec(ctx, `
					UPDATE unmatched_gateway_receipts
					SET status = 'resolved',
					    resolved_at = NOW(),
					    resolution_action = 'refunded',
					    resolution_refund_id = $1,
					    updated_at = NOW()
					WHERE (resolution_refund_id = $1 AND status <> 'resolved')
					   OR (payment_id = $2 AND property_id = $3 AND status = 'held' AND resolution_refund_id IS NULL AND amount_paise <= $4)`, ref.ID, ref.PaymentID, propID, ref.AmountPaise); err != nil {
					return fmt.Errorf("reconcile update unmatched receipt resolved: %w", err)
				}
				if _, err := tx.Exec(ctx, `
					UPDATE payment_intent_quarantine q
					SET status = 'resolved',
					    last_error = NULL,
					    resolved_at = COALESCE(q.resolved_at, NOW()),
					    updated_at = NOW()
					WHERE q.status <> 'resolved'
					  AND q.last_provider_status IN ('PAID', 'EXPIRED', 'TERMINATED')
					  AND q.terminal_confirmation_count >= 2
					  AND EXISTS (
					      SELECT 1 FROM unmatched_gateway_receipts r
					      WHERE r.resolution_refund_id = $1
					        AND r.status = 'resolved'
					        AND (r.payment_intent_id = q.payment_intent_id OR r.provider_order_id = q.provider_order_id)
					  )
					  AND NOT EXISTS (
					      SELECT 1 FROM unmatched_gateway_receipts pending
					      WHERE (pending.payment_intent_id = q.payment_intent_id OR pending.provider_order_id = q.provider_order_id)
					        AND pending.status <> 'resolved'
					  )`, ref.ID); err != nil {
					return fmt.Errorf("resolve payment intent quarantine after refund reconciliation: %w", err)
				}
				return nil

			case domain.RefundStatusFailed, domain.RefundStatusCancelled:
				if _, err := tx.Exec(ctx, `DELETE FROM refund_allocations WHERE refund_id = $1`, ref.ID); err != nil {
					return fmt.Errorf("delete refund allocations in reconcile: %w", err)
				}
				if err := ReleaseOrResolveReceiptOnRefundFailureTx(ctx, tx, ref.ID); err != nil {
					return fmt.Errorf("reconcile update unmatched receipt failed: %w", err)
				}
				return nil
			default:
				return nil
			}
		}

		switch ref.Status {
		case "succeeded":
			type allocItem struct {
				dueID       uuid.UUID
				amountPaise int64
			}
			var existingAllocs []allocItem
			allocRows, qErr := tx.Query(ctx, `SELECT due_id, amount_paise FROM refund_allocations WHERE refund_id = $1`, ref.ID)
			if qErr != nil {
				return fmt.Errorf("query refund allocations: %w", qErr)
			}
			for allocRows.Next() {
				var item allocItem
				if err := allocRows.Scan(&item.dueID, &item.amountPaise); err != nil {
					allocRows.Close()
					return fmt.Errorf("scan refund allocation: %w", err)
				}
				if item.dueID != uuid.Nil {
					existingAllocs = append(existingAllocs, item)
				}
			}
			allocRows.Close()
			if err := allocRows.Err(); err != nil {
				return fmt.Errorf("iterate refund allocations: %w", err)
			}

			var mirrorAllocs []domain.RefundAllocationItemPayload
			if len(existingAllocs) > 0 {
				for _, item := range existingAllocs {
					targetDue, err := txDueRepo.GetByIDForUpdate(ctx, item.dueID)
					if err != nil {
						return fmt.Errorf("get due %s for update: %w", item.dueID, err)
					}
					if targetDue == nil {
						return fmt.Errorf("due %s not found for update", item.dueID)
					}
					if err := txRepo.recomputeDueStatusUnderLock(ctx, txDueRepo, targetDue); err != nil {
						return err
					}
					mirrorAllocs = append(mirrorAllocs, domain.RefundAllocationItemPayload{
						AmountPaise: item.amountPaise,
						DueKind:     string(targetDue.Kind),
					})
				}
			} else if !p.IsUnapplied {
				pAllocRows, paErr := tx.Query(ctx, `
					SELECT pa.due_id, pa.amount_paise, d.kind
					FROM payment_allocations pa
					JOIN dues d ON d.id = pa.due_id
					WHERE pa.payment_id = $1
					ORDER BY d.due_date DESC, d.id DESC`, p.ID)

				type pAllocItem struct {
					dueID       uuid.UUID
					amountPaise int64
					kind        domain.DueKind
				}
				var pAllocs []pAllocItem
				if paErr != nil {
					return fmt.Errorf("query payment allocations for refund %s: %w", ref.ID, paErr)
				}

				for pAllocRows.Next() {
					var pa pAllocItem
					if err := pAllocRows.Scan(&pa.dueID, &pa.amountPaise, &pa.kind); err != nil {
						pAllocRows.Close()
						return fmt.Errorf("scan payment allocation for refund %s: %w", ref.ID, err)
					}
					pAllocs = append(pAllocs, pa)
				}
				pAllocRows.Close()
				if err := pAllocRows.Err(); err != nil {
					return fmt.Errorf("iterate payment allocations for refund %s: %w", ref.ID, err)
				}

				remRefund := ref.AmountPaise
				for _, pa := range pAllocs {
					if remRefund <= 0 {
						break
					}
					prevRefunded, err := txRepo.GetPaymentDueRefundedPaise(ctx, p.ID, pa.dueID, ref.ID)
					if err != nil {
						return err
					}
					remAlloc := pa.amountPaise - prevRefunded
					if remAlloc <= 0 {
						continue
					}
					netPaid, err := txRepo.GetDueUnreservedPaidPaise(ctx, pa.dueID)
					if err != nil {
						return err
					}
					maxAlloc := remAlloc
					if netPaid < maxAlloc {
						maxAlloc = netPaid
					}
					if maxAlloc <= 0 {
						continue
					}
					allocAmt := remRefund
					if allocAmt > maxAlloc {
						allocAmt = maxAlloc
					}
					dueIDCopy := pa.dueID
					if err := txRepo.CreateRefundAllocation(ctx, &domain.RefundAllocation{
						RefundID:    ref.ID,
						DueID:       &dueIDCopy,
						AmountPaise: allocAmt,
					}); err != nil {
						return err
					}
					targetDue, err := txDueRepo.GetByIDForUpdate(ctx, pa.dueID)
					if err != nil {
						return fmt.Errorf("lock due %s for refund %s: %w", pa.dueID, ref.ID, err)
					}
					if targetDue == nil {
						return fmt.Errorf("due %s not found while reconciling refund %s", pa.dueID, ref.ID)
					}
					if err := txRepo.recomputeDueStatusUnderLock(ctx, txDueRepo, targetDue); err != nil {
						return err
					}
					mirrorAllocs = append(mirrorAllocs, domain.RefundAllocationItemPayload{
						AmountPaise: allocAmt,
						DueKind:     string(pa.kind),
					})
					remRefund -= allocAmt
				}
			}

			if len(mirrorAllocs) == 0 && primaryDue != nil && !p.IsUnapplied {
				prevRefunded, err := txRepo.GetPaymentDueRefundedPaise(ctx, p.ID, primaryDue.ID, ref.ID)
				if err != nil {
					return err
				}
				netPaid, err := txRepo.GetDueUnreservedPaidPaise(ctx, primaryDue.ID)
				if err != nil {
					return err
				}
				maxAlloc := p.Amount - prevRefunded
				if netPaid < maxAlloc {
					maxAlloc = netPaid
				}
				allocAmt := ref.AmountPaise
				if allocAmt > maxAlloc {
					allocAmt = maxAlloc
				}
				if allocAmt > 0 {
					if err := txRepo.CreateRefundAllocation(ctx, &domain.RefundAllocation{
						RefundID:    ref.ID,
						DueID:       &primaryDue.ID,
						AmountPaise: allocAmt,
					}); err != nil {
						return err
					}
					if err := txRepo.recomputeDueStatusUnderLock(ctx, txDueRepo, primaryDue); err != nil {
						return err
					}
					mirrorAllocs = append(mirrorAllocs, domain.RefundAllocationItemPayload{
						AmountPaise: allocAmt,
						DueKind:     string(primaryDue.Kind),
					})
				}
			}

			// A cash refund must reverse the same amount from due allocations.
			// Never post a full-value ledger mirror when only part (or none) of the
			// refund can be mapped to the payment's dues. The transaction rollback
			// leaves the provider event available for retry or manual review.
			if !p.IsUnapplied {
				var allocatedPaise int64
				for _, allocation := range mirrorAllocs {
					allocatedPaise += allocation.AmountPaise
				}
				if allocatedPaise != ref.AmountPaise {
					return fmt.Errorf("%w: refund %s refund=%d allocated=%d", ErrRefundAllocationMismatch, ref.ID, ref.AmountPaise, allocatedPaise)
				}
			}

			propID := ref.PropertyID
			if propID == uuid.Nil && primaryDue != nil {
				propID = primaryDue.PropertyID
			}
			if propID == uuid.Nil && p.PropertyID != nil {
				propID = *p.PropertyID
			}
			dueKind := string(domain.DueKindRent)
			if len(mirrorAllocs) > 0 {
				dueKind = mirrorAllocs[0].DueKind
			} else if primaryDue != nil {
				dueKind = string(primaryDue.Kind)
			}
			refundPayload := domain.RefundMirrorPayload{
				PropertyID:  propID,
				RefundID:    ref.ID,
				PaymentID:   p.ID,
				AmountPaise: ref.AmountPaise,
				IsUnapplied: p.IsUnapplied,
				Allocations: mirrorAllocs,
				DueKind:     dueKind,
				OccurredAt:  time.Now().UTC(),
			}
			rawPayload, err := json.Marshal(refundPayload)
			if err != nil {
				return fmt.Errorf("marshal refund mirror outbox: %w", err)
			}
			outboxKey := fmt.Sprintf("refund_mirror:%s", ref.ID)
			_, err = tx.Exec(ctx, `
				INSERT INTO ledger_outbox_events (event_type, property_id, source_id, payload, idempotency_key, created_at)
				VALUES ($1, $2, $3, $4, $5, NOW())
				ON CONFLICT (idempotency_key) DO NOTHING`,
				domain.LedgerOutboxRefund, propID, ref.ID, rawPayload, outboxKey,
			)
			if err != nil {
				return fmt.Errorf("enqueue refund ledger outbox in reconcile: %w", err)
			}
			if _, err := tx.Exec(ctx, `
				UPDATE unmatched_gateway_receipts
				SET status = 'resolved',
				    resolved_at = NOW(),
				    resolution_action = 'refunded',
				    resolution_refund_id = $1,
				    updated_at = NOW()
				WHERE (resolution_refund_id = $1 AND status <> 'resolved')
				   OR (payment_id = $2 AND property_id = $3 AND status = 'held' AND resolution_refund_id IS NULL AND amount_paise <= $4)`, ref.ID, ref.PaymentID, propID, ref.AmountPaise); err != nil {
				return fmt.Errorf("reconcile update unmatched receipt resolved: %w", err)
			}
			if _, err := tx.Exec(ctx, `
				UPDATE payment_intent_quarantine q
				SET status = 'resolved',
				    last_error = NULL,
				    resolved_at = COALESCE(q.resolved_at, NOW()),
				    updated_at = NOW()
				WHERE q.status <> 'resolved'
				  AND q.last_provider_status IN ('PAID', 'EXPIRED', 'TERMINATED')
				  AND q.terminal_confirmation_count >= 2
				  AND EXISTS (
				      SELECT 1 FROM unmatched_gateway_receipts r
				      WHERE r.resolution_refund_id = $1
				        AND r.status = 'resolved'
				        AND (r.payment_intent_id = q.payment_intent_id OR r.provider_order_id = q.provider_order_id)
				  )
				  AND NOT EXISTS (
				      SELECT 1 FROM unmatched_gateway_receipts pending
				      WHERE (pending.payment_intent_id = q.payment_intent_id OR pending.provider_order_id = q.provider_order_id)
				        AND pending.status <> 'resolved'
				  )`, ref.ID); err != nil {
				return fmt.Errorf("resolve payment intent quarantine after refund reconciliation: %w", err)
			}

		case "failed", "cancelled":
			if _, err := tx.Exec(ctx, `DELETE FROM refund_allocations WHERE refund_id = $1`, ref.ID); err != nil {
				return fmt.Errorf("delete refund allocations in reconcile: %w", err)
			}
			if err := ReleaseOrResolveReceiptOnRefundFailureTx(ctx, tx, ref.ID); err != nil {
				return fmt.Errorf("reconcile update unmatched receipt failed: %w", err)
			}
		}
		return nil
	}

	var runErr error
	if existingTx, ok := TxFromContext(ctx); ok {
		runErr = reconcile(r.WithTx(existingTx), existingTx)
	} else if tx, ok := r.db.(pgx.Tx); ok {
		runErr = reconcile(r, tx)
	} else if pool := PoolFromDB(r.db); pool != nil {
		runErr = withinConfiguredTx(ctx, pool, r.txRole, "payment_repo.ReconcileRefundTransition", func(tx pgx.Tx) error {
			return reconcile(r.WithTx(tx), tx)
		})
	} else {
		runErr = errors.New("database connection does not support transactions")
	}
	if runErr != nil {
		ref.Status = origStatus
		ref.UpdatedAt = origUpdatedAt
	}
	return runErr
}

func (r *PaymentRepo) recomputeDueStatusUnderLock(ctx context.Context, txDueRepo *DueRepo, d *domain.Due) error {
	netPaid, err := r.GetDueNetPaidPaise(ctx, d.ID)
	if err != nil {
		return err
	}
	ceiling := d.OriginalAmount
	if d.ContractualCeilingPaise != nil && *d.ContractualCeilingPaise > 0 {
		ceiling = *d.ContractualCeilingPaise
	}
	newStatus, newAmount := domain.RecomputeDueStatusMath(netPaid, ceiling)
	d.Status = newStatus
	d.Amount = newAmount
	if d.Status != domain.DueStatusPaid {
		d.PaidAt = nil
	}
	return txDueRepo.Update(ctx, d)
}

func (r *PaymentRepo) GetPaymentOrderID(ctx context.Context, paymentID uuid.UUID) (string, error) {
	var orderID string
	err := r.db.QueryRow(ctx, `
		SELECT COALESCE(
			(SELECT pi.provider_order_id 
			 FROM payments p 
			 JOIN payment_intents pi ON (
				 (p.cf_payment_id IS NOT NULL AND pi.cf_payment_id = p.cf_payment_id)
				 OR (p.provider_payment_id IS NOT NULL AND pi.cf_payment_id = p.provider_payment_id)
				 OR (p.due_id IS NOT NULL AND (
					 pi.due_id = p.due_id
					 OR EXISTS (
						 SELECT 1
						 FROM payment_intent_dues pid
						 WHERE pid.payment_intent_id = pi.id
						   AND pid.due_id = p.due_id
					 )
				 ))
			 )
			 WHERE p.id = $1 
			 ORDER BY pi.created_at DESC 
			 LIMIT 1),
			''
		)`, paymentID).Scan(&orderID)
	return orderID, err
}

func (r *PaymentRepo) HasCorrection(ctx context.Context, paymentID uuid.UUID) (bool, error) {
	var exists bool
	err := r.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM financial_corrections WHERE original_payment_id = $1)`, paymentID).Scan(&exists)
	return exists, err
}

func (r *PaymentRepo) HasCorrectionParticipation(ctx context.Context, paymentID uuid.UUID) (bool, error) {
	var exists bool
	err := r.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM financial_corrections
			WHERE original_payment_id = $1
			   OR reversal_payment_id = $1
			   OR corrected_payment_id = $1
		)`, paymentID).Scan(&exists)
	return exists, err
}

func recordRefundCorrectionExceptionTx(
	ctx context.Context,
	tx pgx.Tx,
	propID, paymentID, refundID, corrID, tenantID uuid.UUID,
	amountPaise int64,
) (uuid.UUID, bool, error) {
	var excID uuid.UUID
	excErr := tx.QueryRow(ctx, `
		INSERT INTO payment_reconciliation_exceptions (
			property_id, payment_id, refund_id, correction_id,
			exception_type, amount_paise, status
		) VALUES ($1, $2, $3, $4, 'refund_after_correction', $5, 'open')
		ON CONFLICT (refund_id, exception_type) DO NOTHING
		RETURNING id`,
		propID, paymentID, refundID, corrID, amountPaise,
	).Scan(&excID)
	if errors.Is(excErr, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if excErr != nil {
		return uuid.Nil, false, fmt.Errorf("insert payment reconciliation exception: %w", excErr)
	}

	alertPayload, err := json.Marshal(map[string]any{
		"exception_id":  excID.String(),
		"property_id":   propID.String(),
		"payment_id":    paymentID.String(),
		"refund_id":     refundID.String(),
		"correction_id": corrID.String(),
		"amount_paise":  amountPaise,
		"type":          "refund_after_correction",
	})
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("marshal reconciling alert payload: %w", err)
	}
	dedupKey := fmt.Sprintf("pay_recon_exception:%s", excID)
	var tenantPtr *uuid.UUID
	if tenantID != uuid.Nil {
		tid := tenantID
		tenantPtr = &tid
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO outbox_events (event_type, property_id, tenant_id, actor_role, payload, dedup_key, created_at)
		VALUES ($1, $2, $3, 'system', $4, $5, NOW())
		ON CONFLICT (dedup_key) WHERE dedup_key IS NOT NULL DO NOTHING`,
		string(domain.EvtReconcilingAlert), propID, tenantPtr, alertPayload, dedupKey,
	); err != nil {
		return uuid.Nil, false, fmt.Errorf("enqueue reconciling alert outbox: %w", err)
	}
	return excID, true, nil
}

// ReconcileUncapturedRefundCorrectionExceptions sweeps succeeded gateway refunds that overlap
// any financial correction and lack an open/resolved payment_reconciliation_exceptions row,
// inserting the exception and Platform Ops alert idempotently.
func (r *PaymentRepo) ReconcileUncapturedRefundCorrectionExceptions(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 50
	}
	type candidate struct {
		refundID     uuid.UUID
		paymentID    uuid.UUID
		correctionID uuid.UUID
		propertyID   uuid.UUID
		tenantID     uuid.UUID
		amountPaise  int64
	}
	queryCandidates := func(db DBTX) ([]candidate, error) {
		rows, err := db.Query(ctx, `
			SELECT gr.id, gr.payment_id, fc.id, gr.property_id, p.tenant_id, gr.amount_paise
			FROM gateway_refunds gr
			JOIN payments p ON p.id = gr.payment_id
			JOIN financial_corrections fc
			  ON gr.payment_id IN (fc.original_payment_id, fc.reversal_payment_id, fc.corrected_payment_id)
			WHERE gr.status = 'succeeded'
			  AND NOT EXISTS (
			      SELECT 1
			      FROM payment_reconciliation_exceptions e
			      WHERE e.refund_id = gr.id
			        AND e.exception_type = 'refund_after_correction'
			  )
			ORDER BY gr.updated_at ASC, gr.id ASC
			LIMIT $1`, limit)
		if err != nil {
			return nil, fmt.Errorf("query uncaptured refund correction exceptions: %w", err)
		}
		defer rows.Close()
		var out []candidate
		for rows.Next() {
			var c candidate
			if err := rows.Scan(&c.refundID, &c.paymentID, &c.correctionID, &c.propertyID, &c.tenantID, &c.amountPaise); err != nil {
				return nil, fmt.Errorf("scan uncaptured refund correction exception candidate: %w", err)
			}
			out = append(out, c)
		}
		return out, rows.Err()
	}

	if existingTx, ok := TxFromContext(ctx); ok {
		candidates, err := queryCandidates(existingTx)
		if err != nil {
			return 0, err
		}
		created := 0
		for _, c := range candidates {
			excID, ins, err := recordRefundCorrectionExceptionTx(ctx, existingTx, c.propertyID, c.paymentID, c.refundID, c.correctionID, c.tenantID, c.amountPaise)
			if err != nil {
				return created, err
			}
			if ins {
				created++
				slog.Error("CRITICAL: sweep captured succeeded refund overlapping financial correction",
					"refund_id", c.refundID, "payment_id", c.paymentID, "correction_id", c.correctionID, "exception_id", excID)
			}
		}
		return created, nil
	}
	if tx, ok := r.db.(pgx.Tx); ok {
		candidates, err := queryCandidates(tx)
		if err != nil {
			return 0, err
		}
		created := 0
		for _, c := range candidates {
			excID, ins, err := recordRefundCorrectionExceptionTx(ctx, tx, c.propertyID, c.paymentID, c.refundID, c.correctionID, c.tenantID, c.amountPaise)
			if err != nil {
				return created, err
			}
			if ins {
				created++
				slog.Error("CRITICAL: sweep captured succeeded refund overlapping financial correction",
					"refund_id", c.refundID, "payment_id", c.paymentID, "correction_id", c.correctionID, "exception_id", excID)
			}
		}
		return created, nil
	}
	pool := PoolFromDB(r.db)
	if pool == nil {
		return 0, errors.New("reconcile uncaptured refund correction exceptions: database handle does not support transactions")
	}
	var candidates []candidate
	if err := withinConfiguredTx(ctx, pool, r.txRole, "payment_repo.ReconcileUncapturedRefundCorrectionExceptions.select", func(tx pgx.Tx) error {
		var err error
		candidates, err = queryCandidates(tx)
		return err
	}); err != nil {
		return 0, err
	}
	created := 0
	for _, c := range candidates {
		var ins bool
		var excID uuid.UUID
		if err := withinConfiguredTx(ctx, pool, r.txRole, "payment_repo.ReconcileUncapturedRefundCorrectionExceptions.insert", func(tx pgx.Tx) error {
			var err error
			excID, ins, err = recordRefundCorrectionExceptionTx(ctx, tx, c.propertyID, c.paymentID, c.refundID, c.correctionID, c.tenantID, c.amountPaise)
			return err
		}); err != nil {
			return created, err
		}
		if ins {
			created++
			slog.Error("CRITICAL: sweep captured succeeded refund overlapping financial correction",
				"refund_id", c.refundID, "payment_id", c.paymentID, "correction_id", c.correctionID, "exception_id", excID)
		}
	}
	return created, nil
}

// SumOtherActiveAllocationsForDue returns the net paise allocated to dueID by
// active, non-corrected, non-unapplied positive payments other than excludePaymentID,
// subtracting succeeded refund_allocations on those other payments.
func (r *PaymentRepo) SumOtherActiveAllocationsForDue(ctx context.Context, dueID, excludePaymentID uuid.UUID) (int64, error) {
	var total int64
	err := r.db.QueryRow(ctx, `
		SELECT GREATEST(0,
			COALESCE((
				SELECT SUM(pa.amount_paise)::bigint
				FROM payment_allocations pa
				JOIN payments p ON p.id = pa.payment_id
				WHERE pa.due_id = $1
				  AND pa.payment_id <> $2
				  AND p.amount > 0
				  AND p.is_unapplied = false
				  AND NOT EXISTS (
				      SELECT 1 FROM financial_corrections fc
				      WHERE fc.original_payment_id = pa.payment_id
				  )
			), 0) -
			COALESCE((
				SELECT SUM(ra.amount_paise)::bigint
				FROM refund_allocations ra
				JOIN gateway_refunds gr ON gr.id = ra.refund_id
				WHERE ra.due_id = $1
				  AND gr.payment_id <> $2
				  AND gr.status = 'succeeded'
			), 0)
		)::bigint`, dueID, excludePaymentID).Scan(&total)
	if err != nil {
		return 0, err
	}
	return total, nil
}

func (r *PaymentRepo) RecordCorrection(ctx context.Context, c *domain.FinancialCorrection) error {
	now := time.Now().UTC()
	if c.OccurredAt.IsZero() {
		c.OccurredAt = now
	}
	c.CreatedAt = now
	err := r.db.QueryRow(ctx, `
		INSERT INTO financial_corrections (property_id, original_payment_id, reversal_payment_id, corrected_payment_id, reason, corrected_by, occurred_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id`,
		c.PropertyID, c.OriginalPaymentID, c.ReversalPaymentID, c.CorrectedPaymentID, c.Reason, c.CorrectedBy, c.OccurredAt, c.CreatedAt,
	).Scan(&c.ID)
	if err != nil {
		return err
	}

	// In-transaction universal correction outbox enqueue (C-10, C4-01, C4-03)
	var (
		origAmt       int64
		origMatchedBy string
		origDueID     *uuid.UUID
		origUnapplied bool
	)
	if err := r.db.QueryRow(ctx, `
		SELECT amount, matched_by, due_id, is_unapplied
		FROM payments
		WHERE id = $1`, c.OriginalPaymentID,
	).Scan(&origAmt, &origMatchedBy, &origDueID, &origUnapplied); err != nil {
		return fmt.Errorf("read original payment for correction mirror: %w", err)
	}
	if origAmt > 0 {
		var corrAllocs []domain.CorrectionAllocationItemPayload
		allocRows, err := r.db.Query(ctx, `
			SELECT pa.amount_paise, d.kind
			FROM payment_allocations pa
			JOIN dues d ON d.id = pa.due_id
			WHERE pa.payment_id = $1
			ORDER BY pa.id ASC`, c.OriginalPaymentID)
		if err != nil {
			return fmt.Errorf("read original payment allocations for correction mirror: %w", err)
		}
		for allocRows.Next() {
			var amt int64
			var kind string
			if err := allocRows.Scan(&amt, &kind); err != nil {
				allocRows.Close()
				return fmt.Errorf("scan original payment allocation for correction mirror: %w", err)
			}
			if amt > 0 {
				corrAllocs = append(corrAllocs, domain.CorrectionAllocationItemPayload{
					AmountPaise: amt,
					DueKind:     kind,
				})
			}
		}
		if err := allocRows.Err(); err != nil {
			allocRows.Close()
			return fmt.Errorf("iterate original payment allocations for correction mirror: %w", err)
		}
		allocRows.Close()

		// Legacy single-due payment without payment_allocations row: look up due kind directly.
		if len(corrAllocs) == 0 && !origUnapplied && origDueID != nil && *origDueID != uuid.Nil {
			var kind string
			if err := r.db.QueryRow(ctx, `SELECT kind FROM dues WHERE id = $1`, *origDueID).Scan(&kind); err != nil {
				return fmt.Errorf("read original due kind for correction mirror: %w", err)
			}
			corrAllocs = append(corrAllocs, domain.CorrectionAllocationItemPayload{
				AmountPaise: origAmt,
				DueKind:     kind,
			})
		}

		payload, err := json.Marshal(domain.CorrectionMirrorPayload{
			PropertyID:         c.PropertyID,
			CorrectionID:       c.ID,
			OriginalPaymentID:  c.OriginalPaymentID,
			ReversalPaymentID:  c.ReversalPaymentID,
			CorrectedPaymentID: c.CorrectedPaymentID,
			AmountPaise:        origAmt,
			MatchedBy:          origMatchedBy,
			IsUnapplied:        origUnapplied,
			Allocations:        corrAllocs,
			OccurredAt:         c.OccurredAt,
		})
		if err != nil {
			return fmt.Errorf("marshal correction mirror outbox payload: %w", err)
		}
		outboxKey := fmt.Sprintf("correction_mirror:%s", c.ID)
		_, err = r.db.Exec(ctx, `
			INSERT INTO ledger_outbox_events (event_type, property_id, source_id, payload, idempotency_key, created_at)
			VALUES ($1, $2, $3, $4, $5, NOW())
			ON CONFLICT (idempotency_key) DO NOTHING`,
			domain.LedgerOutboxCorrection, c.PropertyID, c.ID, payload, outboxKey,
		)
		if err != nil {
			return fmt.Errorf("enqueue correction ledger outbox: %w", err)
		}
	}
	return nil
}

func (r *PaymentRepo) ListCorrections(ctx context.Context, propertyID uuid.UUID) ([]domain.FinancialCorrection, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, property_id, original_payment_id, reversal_payment_id, corrected_payment_id, reason, corrected_by, occurred_at, created_at
		FROM financial_corrections
		WHERE property_id = $1
		ORDER BY occurred_at DESC`, propertyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.FinancialCorrection
	for rows.Next() {
		var c domain.FinancialCorrection
		if err := rows.Scan(&c.ID, &c.PropertyID, &c.OriginalPaymentID, &c.ReversalPaymentID, &c.CorrectedPaymentID, &c.Reason, &c.CorrectedBy, &c.OccurredAt, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (r *PaymentRepo) ListByPropertyPaginated(ctx context.Context, propertyID uuid.UUID, matchedBy *domain.MatchedBy, limit int, before *time.Time, beforeID *uuid.UUID) ([]domain.Payment, error) {
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	q := `
		SELECT DISTINCT ` + paymentCols + `
		FROM payments p
		WHERE (
			p.due_id IN (SELECT id FROM dues WHERE property_id=$1)
			OR p.id IN (SELECT pa.payment_id FROM payment_allocations pa JOIN dues d ON d.id = pa.due_id WHERE d.property_id=$1)
			OR p.tenant_id IN (SELECT id FROM tenants WHERE property_id=$1)
		)`
	args := []any{propertyID}
	argIdx := 2
	if matchedBy != nil {
		q += fmt.Sprintf(" AND matched_by=$%d", argIdx)
		args = append(args, *matchedBy)
		argIdx++
	}
	// REQ-PERF-005: compound keyset cursor prevents duplicates/skips at equal timestamps.
	if before != nil && !before.IsZero() && beforeID != nil {
		q += fmt.Sprintf(" AND (matched_at, id) < ($%d, $%d)", argIdx, argIdx+1)
		args = append(args, *before, *beforeID)
		argIdx += 2
	} else if before != nil && !before.IsZero() {
		// Backward-compat: timestamp-only when no beforeID provided.
		q += fmt.Sprintf(" AND matched_at < $%d", argIdx)
		args = append(args, *before)
		argIdx++
	}
	q += fmt.Sprintf(" ORDER BY matched_at DESC, id DESC LIMIT $%d", argIdx)
	args = append(args, limit)

	rows, err := r.db.Query(ctx, q, args...)

	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Payment
	for rows.Next() {
		p, err := scanPayment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// GetPaymentRefundAggregatesBatch returns non-truncated SQL refund aggregates for the given payment IDs.
// It computes succeeded totals, in-flight/pending totals, and MIN(amount_paise) so callers can detect
// negative refund rows without loading or truncating individual refund records.
func (r *PaymentRepo) GetPaymentRefundAggregatesBatch(ctx context.Context, paymentIDs []uuid.UUID) (map[uuid.UUID]domain.PaymentRefundAggregate, error) {
	out := make(map[uuid.UUID]domain.PaymentRefundAggregate, len(paymentIDs))
	if len(paymentIDs) == 0 {
		return out, nil
	}
	rows, err := r.db.Query(ctx, `
		SELECT
			payment_id,
			COALESCE(SUM(CASE WHEN status = 'succeeded' THEN amount_paise ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status IN ('initiated', 'pending', 'on_hold', 'needs_review') THEN amount_paise ELSE 0 END), 0),
			COALESCE(MIN(amount_paise), 0)
		FROM gateway_refunds
		WHERE payment_id = ANY($1)
		GROUP BY payment_id`, paymentIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var agg domain.PaymentRefundAggregate
		if err := rows.Scan(&agg.PaymentID, &agg.RefundedPaise, &agg.PendingRefundPaise, &agg.MinAmountPaise); err != nil {
			return nil, err
		}
		out[agg.PaymentID] = agg
	}
	return out, rows.Err()
}

// GetPaymentCorrectionRolesBatch returns correction participation flags for each payment ID
// across all three columns (original_payment_id, reversal_payment_id, corrected_payment_id).
func (r *PaymentRepo) GetPaymentCorrectionRolesBatch(ctx context.Context, paymentIDs []uuid.UUID) (map[uuid.UUID]domain.PaymentCorrectionRoles, error) {
	out := make(map[uuid.UUID]domain.PaymentCorrectionRoles, len(paymentIDs))
	if len(paymentIDs) == 0 {
		return out, nil
	}
	rows, err := r.db.Query(ctx, `
		SELECT original_payment_id, reversal_payment_id, corrected_payment_id
		FROM financial_corrections
		WHERE original_payment_id = ANY($1)
		   OR reversal_payment_id = ANY($1)
		   OR corrected_payment_id = ANY($1)`, paymentIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	wanted := make(map[uuid.UUID]struct{}, len(paymentIDs))
	for _, id := range paymentIDs {
		wanted[id] = struct{}{}
	}
	for rows.Next() {
		var origID uuid.UUID
		var revID, corrID *uuid.UUID
		if err := rows.Scan(&origID, &revID, &corrID); err != nil {
			return nil, err
		}
		if _, ok := wanted[origID]; ok {
			roles := out[origID]
			roles.IsOriginal = true
			out[origID] = roles
		}
		if revID != nil {
			if _, ok := wanted[*revID]; ok {
				roles := out[*revID]
				roles.IsReversal = true
				out[*revID] = roles
			}
		}
		if corrID != nil {
			if _, ok := wanted[*corrID]; ok {
				roles := out[*corrID]
				roles.IsCorrected = true
				out[*corrID] = roles
			}
		}
	}
	return out, rows.Err()
}

// GetOpenReconciliationExceptionsBatch returns a map of payment IDs that currently have an
// unresolved (status <> 'resolved') payment_reconciliation_exceptions row.
// Because migration 180 revokes direct access from pgapp_app (strict Gate 2.1 RLS isolation),
// an insufficient_privilege (42501) error returns (nil, false, nil) so callers can fall back
// to conservative conflict derivation without weakening RLS grants.
func (r *PaymentRepo) GetOpenReconciliationExceptionsBatch(ctx context.Context, paymentIDs []uuid.UUID) (map[uuid.UUID]bool, bool, error) {
	out := make(map[uuid.UUID]bool)
	if len(paymentIDs) == 0 {
		return out, true, nil
	}
	rows, err := r.db.Query(ctx, `
		SELECT DISTINCT payment_id
		FROM payment_reconciliation_exceptions
		WHERE payment_id = ANY($1)
		  AND status <> 'resolved'`, paymentIDs)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42501" {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var pid uuid.UUID
		if err := rows.Scan(&pid); err != nil {
			return nil, false, err
		}
		out[pid] = true
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return out, true, nil
}
