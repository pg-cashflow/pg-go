package domain

import (
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

type MatchedBy string

const (
	MatchedByDueCode          MatchedBy = "due_code"
	MatchedByAmountDateWindow MatchedBy = "amount_date_window"
	MatchedByManual           MatchedBy = "manual"
	MatchedByCash             MatchedBy = "cash"
	MatchedByCashfree         MatchedBy = "cashfree"
)

type Payment struct {
	ID                uuid.UUID  `json:"id"`
	PropertyID        *uuid.UUID `json:"property_id,omitempty"`
	DueID             uuid.UUID  `json:"due_id"`
	TenantID          uuid.UUID  `json:"tenant_id"`
	UPITxnID          *string    `json:"upi_txn_id,omitempty"`
	BankReference     *string    `json:"bank_reference,omitempty"`
	CFPaymentID       *string    `json:"cf_payment_id,omitempty"`
	ProviderPaymentID *string    `json:"provider_payment_id,omitempty"`
	Provider          string     `json:"provider,omitempty"`
	Amount            int64      `json:"amount"` // in paise
	MatchedBy         MatchedBy  `json:"matched_by"`
	RecordedBy        *uuid.UUID `json:"recorded_by,omitempty"`
	MatchedAt         time.Time  `json:"matched_at"`
	ProviderPaymentAt *time.Time `json:"provider_payment_at,omitempty"`
	RawNote           *string    `json:"raw_note,omitempty"`
	BatchRef          *string    `json:"batch_ref,omitempty"`
	IsUnapplied       bool       `json:"is_unapplied"`
	CreatedAt         time.Time  `json:"created_at"`
	SkipOutboxEnqueue bool       `json:"-"`
}

// BulkMarkPaidSnapshotItem captures an immutable due snapshot inside bulk_mark_paid_batches.
type BulkMarkPaidSnapshotItem struct {
	DueID          uuid.UUID `json:"due_id"`
	TenantID       uuid.UUID `json:"tenant_id"`
	AmountPaise    int64     `json:"amount_paise"`
	ExpectedStatus DueStatus `json:"expected_status"`
}

// BulkMarkPaidBatch represents a durable server-side preview/confirmed bulk cash batch (ADR-038).
type BulkMarkPaidBatch struct {
	ID                    uuid.UUID   `json:"id"`
	BatchRef              string      `json:"batch_ref"`
	PropertyID            uuid.UUID   `json:"property_id"`
	ActorUserID           uuid.UUID   `json:"actor_user_id"`
	Status                string      `json:"status"`
	DueIDs                []uuid.UUID `json:"due_ids"`
	SnapshotItems         []byte      `json:"snapshot_items"`
	PayloadHash           string      `json:"payload_hash"`
	ExpectedTotalPaise    int64       `json:"expected_total_paise"`
	IdempotencyKey        *string     `json:"idempotency_key,omitempty"`
	RequestFingerprint    *string     `json:"request_fingerprint,omitempty"`
	SettledCount          *int        `json:"settled_count,omitempty"`
	TotalSettledPaise     *int64      `json:"total_settled_paise,omitempty"`
	CommittedResponseJSON []byte      `json:"committed_response_json,omitempty"`
	ExpiresAt             time.Time   `json:"expires_at"`
	ConfirmedAt           *time.Time  `json:"confirmed_at,omitempty"`
	CreatedAt             time.Time   `json:"created_at"`
}

type FinancialCorrection struct {
	ID                 uuid.UUID  `json:"id"`
	PropertyID         uuid.UUID  `json:"property_id"`
	OriginalPaymentID  uuid.UUID  `json:"original_payment_id"`
	ReversalPaymentID  *uuid.UUID `json:"reversal_payment_id,omitempty"`
	CorrectedPaymentID *uuid.UUID `json:"corrected_payment_id,omitempty"`
	Reason             string     `json:"reason"`
	CorrectedBy        uuid.UUID  `json:"corrected_by"`
	OccurredAt         time.Time  `json:"occurred_at"`
	CreatedAt          time.Time  `json:"created_at"`
}

type PaymentAllocation struct {
	ID          uuid.UUID `json:"id"`
	PaymentID   uuid.UUID `json:"payment_id"`
	DueID       uuid.UUID `json:"due_id"`
	AmountPaise int64     `json:"amount_paise"`
	CreatedAt   time.Time `json:"created_at"`
}

type GatewayRefund struct {
	ID               uuid.UUID  `json:"id"`
	PaymentID        uuid.UUID  `json:"payment_id"`
	PropertyID       uuid.UUID  `json:"property_id"`
	Provider         string     `json:"provider"`
	CFRefundID       *string    `json:"cf_refund_id,omitempty"`
	ProviderRefundID *string    `json:"provider_refund_id,omitempty"`
	RefundReference  *string    `json:"refund_reference,omitempty"`
	IdempotencyKey   *string    `json:"idempotency_key,omitempty"`
	AmountPaise      int64      `json:"amount_paise"`
	Status           string     `json:"status"` // initiated, pending, succeeded, failed, cancelled, on_hold
	Source           string     `json:"source"` // owner, manager, system, cashfree_auto, dashboard
	InitiatedBy      *uuid.UUID `json:"initiated_by,omitempty"`
	Reason           string     `json:"reason"`
	RawPayload       []byte     `json:"raw_payload,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// CashfreeRefundIdempotencyKey derives the deterministic UUID provider idempotency key for a refund row.
// Used for the first dispatch attempt only; recovery after a confirmed-absent refund rotates the key
// because Cashfree replays the cached result (including 5xx) for a repeated key.
func CashfreeRefundIdempotencyKey(refundID uuid.UUID) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("cashfree:refund:"+refundID.String())).String()
}

// CashfreeRefundRecoveryIdempotencyKey derives a fresh provider idempotency key for re-creating a
// refund that Cashfree confirmed it never stored (fetch returned 404). A repeated key replays the
// cached first result, including a 5xx, so reusing the first key can never succeed.
// Double-refund safety does NOT depend on this key: the merchant refund_id stays fixed, and Cashfree
// rejects a repeated refund_id. If a recovery create succeeds but is not recorded, the next
// recovery fetch finds the refund and does not create again.
func CashfreeRefundRecoveryIdempotencyKey(refundID uuid.UUID, at time.Time) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("cashfree:refund:recover:"+refundID.String()+":"+at.UTC().Format(time.RFC3339Nano))).String()
}

type RefundAllocation struct {
	ID          uuid.UUID  `json:"id"`
	RefundID    uuid.UUID  `json:"refund_id"`
	DueID       *uuid.UUID `json:"due_id,omitempty"`
	AmountPaise int64      `json:"amount_paise"`
	CreatedAt   time.Time  `json:"created_at"`
}

type WebhookEvent struct {
	ID               uuid.UUID  `json:"id"`
	Provider         string     `json:"provider"`
	EventType        string     `json:"event_type"`
	EventID          *string    `json:"event_id,omitempty"`
	Signature        *string    `json:"signature,omitempty"`
	TimestampHeader  *string    `json:"timestamp_header,omitempty"`
	RawPayload       []byte     `json:"raw_payload"`
	ProcessingStatus string     `json:"processing_status"` // received, processed, dead_letter, duplicate
	ErrorMessage     *string    `json:"error_message,omitempty"`
	ReceivedAt       time.Time  `json:"received_at"`
	ProcessedAt      *time.Time `json:"processed_at,omitempty"`
}

var (
	ErrInvalidUTRFormat = errors.New("invalid UTR format: must be 6-50 alphanumeric characters")
	ErrEmptyUTR         = errors.New("UTR cannot be empty")
	ErrDuplicateTxn     = errors.New("payment: duplicate upi txn id")
)

var utrRegex = regexp.MustCompile(`^[A-Z0-9]{6,50}$`)

// NormalizeUTR normalizes a UTR string:
// 1. Removes leading and trailing spaces
// 2. Converts to consistent upper-case
// 3. Validates that it matches required 6-50 alphanumeric characters format
func NormalizeUTR(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ErrEmptyUTR
	}
	normalized := strings.ToUpper(trimmed)
	if !utrRegex.MatchString(normalized) {
		return "", ErrInvalidUTRFormat
	}
	return normalized, nil
}

// Canonical refund status values matching the database check constraint:
// CHECK (status IN ('initiated', 'pending', 'on_hold', 'needs_review', 'succeeded', 'failed', 'cancelled'))
const (
	RefundStatusInitiated   = "initiated"
	RefundStatusPending     = "pending"
	RefundStatusOnHold      = "on_hold"
	RefundStatusNeedsReview = "needs_review"
	RefundStatusSucceeded   = "succeeded"
	RefundStatusFailed      = "failed"
	RefundStatusCancelled   = "cancelled"
)

// NormalizeRefundStatus normalizes provider refund status strings (such as Cashfree "ONHOLD" or "SUCCESS")
// to database-compliant status enum values.
func NormalizeRefundStatus(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "success", "succeeded":
		return RefundStatusSucceeded
	case "onhold", "on_hold", "flagged":
		return RefundStatusOnHold
	case "needs_review", "needsreview":
		return RefundStatusNeedsReview
	case "pending", "pending_approval", "approval_pending":
		return RefundStatusPending
	case "failed", "rejected":
		return RefundStatusFailed
	case "cancelled", "canceled":
		return RefundStatusCancelled
	case "initiated":
		return RefundStatusInitiated
	default:
		// Safe fallback: map unknown or in-progress gateway states to pending
		// so database check constraints do not abort the transaction.
		return RefundStatusPending
	}
}

// Receipt and reconciliation status constants shared across Passbook (GET /tenant/payments)
// and Receipt (GET /tenant/payments/:id/receipt) per v2 design §5.
const (
	ReceiptStatusPaid              = "paid"
	ReceiptStatusPartiallyRefunded = "partially_refunded"
	ReceiptStatusRefunded          = "refunded"
	ReceiptStatusReversed          = "reversed"
	ReceiptStatusReversalEntry     = "reversal_entry"

	ReconciliationStatusClear   = "clear"
	ReconciliationStatusPending = "pending"
)

// PaymentRefundAggregate holds non-truncated SQL refund aggregates for a single payment.
type PaymentRefundAggregate struct {
	PaymentID          uuid.UUID
	RefundedPaise      int64
	PendingRefundPaise int64
	MinAmountPaise     int64
}

// PaymentCorrectionRoles records how a payment participates in financial_corrections.
type PaymentCorrectionRoles struct {
	IsOriginal  bool
	IsReversal  bool
	IsCorrected bool
}

// Any reports whether the payment participates in any role of a financial correction.
func (r PaymentCorrectionRoles) Any() bool {
	return r.IsOriginal || r.IsReversal || r.IsCorrected
}
