package domain

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
)

// Payment command types for external gateway side-effects.
const (
	PaymentCommandRefundDispatch = "cashfree_refund_dispatch"
)

// Standard error for worker lease ownership fencing
var ErrPaymentCommandLeaseLost = errors.New("payment command lease lost or modified by concurrent worker")

// Platform refund dead-letter recovery sentinel errors.
var (
	ErrPaymentCommandNotFound             = errors.New("payment command not found")
	ErrPaymentCommandNotDeadLetter        = errors.New("payment command is not in dead_letter status")
	ErrPlatformRefundFenceMismatch        = errors.New("payment command fence_token mismatch; refresh before retrying")
	ErrPlatformRefundReasonInvalid        = errors.New("reason must be between 3 and 500 characters")
	ErrPlatformRefundConfirmationRequired = errors.New("explicit confirmation (confirm=true) is required")
	ErrPlatformRefundGatewayRefsMissing   = errors.New("refund is missing gateway order_id or refund_reference")
	ErrPlatformRefundProviderUnavailable  = errors.New("cashfree gateway client is unavailable")
	ErrPlatformRefundProviderFetchFailed  = errors.New("failed to fetch authoritative refund status from cashfree")
	ErrPlatformRefundValidationFailed     = errors.New("cashfree refund response failed identity or amount validation")
	ErrPlatformRefundRequeueBlocked         = errors.New("refund already exists at cashfree; requeue is blocked")
	ErrPlatformRefundInvalidStateForRequeue = errors.New("refund is not eligible for requeue (must be initiated without cf_refund_id)")
	ErrPlatformRefundOperationInFlight      = errors.New("refund operation lock is currently held")
	ErrPlatformRefundAuditFailed            = errors.New("platform refund: audit write failed; operation aborted")
	ErrPlatformRefundRequeueAlreadyUsed     = errors.New("refund command has already been requeued once; requeue is not repeatable")
)

const (
	DefaultPaymentCommandMaxAttempts = 12
	MaxPaymentCommandRetryAge        = 48 * time.Hour
)

// PaymentCommandStatus defines the processing lifecycle for payment commands.
type PaymentCommandStatus string

const (
	PaymentCommandStatusPending    PaymentCommandStatus = "pending"
	PaymentCommandStatusProcessing PaymentCommandStatus = "processing"
	PaymentCommandStatusCompleted  PaymentCommandStatus = "completed"
	PaymentCommandStatusFailed     PaymentCommandStatus = "failed"
	PaymentCommandStatusDeadLetter PaymentCommandStatus = "dead_letter"
)

// PaymentCommand represents a durable external payment gateway command.
type PaymentCommand struct {
	ID                   int64                `json:"id"`
	CommandType          string               `json:"command_type"`
	PropertyID           uuid.UUID            `json:"property_id"`
	SourceID             uuid.UUID            `json:"source_id"`
	Payload              []byte               `json:"payload"`
	IdempotencyKey       string               `json:"idempotency_key"`
	Status               PaymentCommandStatus `json:"status"`
	AttemptCount         int                  `json:"attempt_count"`
	MaxAttempts          int                  `json:"max_attempts"`
	LastError            *string              `json:"last_error,omitempty"`
	LockedUntil          *time.Time           `json:"locked_until,omitempty"`
	NextRetryAt          time.Time            `json:"next_retry_at"`
	CreatedAt            time.Time            `json:"created_at"`
	ProcessedAt          *time.Time           `json:"processed_at,omitempty"`
	FailedAt             *time.Time           `json:"failed_at,omitempty"`
	FenceToken           int64                `json:"fence_token"`
	RequeueCount         int                  `json:"requeue_count"`
	LastRequeuedAt       *time.Time           `json:"last_requeued_at,omitempty"`
	LastRequeuedBy       *uuid.UUID           `json:"last_requeued_by,omitempty"`
	LastRequeueReason    *string              `json:"last_requeue_reason,omitempty"`
	LastReconciledAt     *time.Time           `json:"last_reconciled_at,omitempty"`
	LastReconciledBy     *uuid.UUID           `json:"last_reconciled_by,omitempty"`
	LastReconcileOutcome *string              `json:"last_reconcile_outcome,omitempty"`
	LastProviderStatus   *string              `json:"last_provider_status,omitempty"`
}

// RetryWindowStart returns the anchor timestamp for MaxPaymentCommandRetryAge:
// LastRequeuedAt when a dead-lettered command has been explicitly requeued, otherwise CreatedAt.
func (c *PaymentCommand) RetryWindowStart() time.Time {
	if c == nil {
		return time.Time{}
	}
	if c.LastRequeuedAt != nil && !c.LastRequeuedAt.IsZero() {
		return *c.LastRequeuedAt
	}
	return c.CreatedAt
}

// Platform refund dead-letter recovery types.

// PlatformRefundDeadLetterFilter configures listing of dead-letter refund commands.
type PlatformRefundDeadLetterFilter struct {
	Status     string
	PropertyID *uuid.UUID
	Limit      int
	Offset     int
}

// PlatformRefundDeadLetterItem combines a cashfree_refund_dispatch command with its linked refund/payment metadata.
type PlatformRefundDeadLetterItem struct {
	CommandID            int64                `json:"command_id"`
	CommandType          string               `json:"command_type"`
	CommandStatus        PaymentCommandStatus `json:"command_status"`
	PropertyID           uuid.UUID            `json:"property_id"`
	RefundID             uuid.UUID            `json:"refund_id"`
	PaymentID            uuid.UUID            `json:"payment_id"`
	OrderID              string               `json:"order_id,omitempty"`
	CFRefundID           *string              `json:"cf_refund_id,omitempty"`
	RefundReference      *string              `json:"refund_reference,omitempty"`
	XIdempotencyKey      string               `json:"x_idempotency_key"`
	AmountPaise          int64                `json:"amount_paise"`
	RefundStatus         string               `json:"refund_status"`
	RefundReason         string               `json:"refund_reason,omitempty"`
	LastError            *string              `json:"last_error,omitempty"`
	AttemptCount         int                  `json:"attempt_count"`
	MaxAttempts          int                  `json:"max_attempts"`
	FenceToken           int64                `json:"fence_token"`
	RequeueCount         int                  `json:"requeue_count"`
	LastRequeuedAt       *time.Time           `json:"last_requeued_at,omitempty"`
	LastReconciledAt     *time.Time           `json:"last_reconciled_at,omitempty"`
	LastReconcileOutcome *string              `json:"last_reconcile_outcome,omitempty"`
	LastProviderStatus   *string              `json:"last_provider_status,omitempty"`
	CreatedAt            time.Time            `json:"created_at"`
	DeadLetteredAt       *time.Time           `json:"dead_lettered_at,omitempty"`
}

// PlatformRefundRecoveryAuditEntry represents an immutable row in platform_refund_recovery_audit.
type PlatformRefundRecoveryAuditEntry struct {
	ID                    int64           `json:"id"`
	CommandID             int64           `json:"command_id"`
	PropertyID            uuid.UUID       `json:"property_id"`
	RefundID              uuid.UUID       `json:"refund_id"`
	ActorID               uuid.UUID       `json:"actor_id"`
	Action                string          `json:"action"`
	Outcome               string          `json:"outcome"`
	Reason                string          `json:"reason"`
	PreviousCommandStatus string          `json:"previous_command_status"`
	NewCommandStatus      string          `json:"new_command_status"`
	PreviousRefundStatus  string          `json:"previous_refund_status"`
	NewRefundStatus       string          `json:"new_refund_status"`
	PreviousFenceToken    int64           `json:"previous_fence_token"`
	NewFenceToken         int64           `json:"new_fence_token"`
	ProviderStatus        *string         `json:"provider_status,omitempty"`
	CFRefundID            *string         `json:"cf_refund_id,omitempty"`
	RefundReference       *string         `json:"refund_reference,omitempty"`
	XIdempotencyKey       *string         `json:"x_idempotency_key,omitempty"`
	EvidencePayload       json.RawMessage `json:"evidence_payload"`
	CreatedAt             time.Time       `json:"created_at"`
}

// PlatformRefundDeadLetterDetail is the inspection view for a dead-lettered refund command.
type PlatformRefundDeadLetterDetail struct {
	Item         PlatformRefundDeadLetterItem       `json:"item"`
	Refund       *GatewayRefund                     `json:"refund,omitempty"`
	Payment      *Payment                           `json:"payment,omitempty"`
	AuditHistory []PlatformRefundRecoveryAuditEntry `json:"audit_history"`
}

// PlatformRefundRecoveryContext holds command and property-scoped refund/payment data for provider checks.
type PlatformRefundRecoveryContext struct {
	Command *PaymentCommand
	Refund  *GatewayRefund
	Payment *Payment
	OrderID string
}

// PlatformRefundReconcileRequest is the input for reconciling a dead-lettered refund command.
type PlatformRefundReconcileRequest struct {
	Reason             string `json:"reason"`
	ExpectedFenceToken *int64 `json:"expected_fence_token,omitempty"`
}

// PlatformRefundRequeueRequest is the input for controlled requeue of a dead-lettered refund command.
type PlatformRefundRequeueRequest struct {
	Reason             string `json:"reason"`
	Confirm            bool   `json:"confirm"`
	ExpectedFenceToken *int64 `json:"expected_fence_token,omitempty"`
}

// PlatformRefundRecoveryResult is returned by ReconcileDeadLetter and RequeueDeadLetter.
type PlatformRefundRecoveryResult struct {
	Inconclusive bool                              `json:"inconclusive"`
	Outcome      string                            `json:"outcome"`
	Item         PlatformRefundDeadLetterItem      `json:"item"`
	AuditEntry   *PlatformRefundRecoveryAuditEntry `json:"audit_entry,omitempty"`
}

// ApplyRefundReconcileParams describes a validated provider-backed reconciliation transition.
type ApplyRefundReconcileParams struct {
	CommandID          int64
	ActorID            uuid.UUID
	Reason             string
	ExpectedFenceToken *int64
	TargetRefundStatus string
	CompleteCommand    bool
	Outcome            string
	ProviderStatus     *string
	ProviderCFRefundID *string
	XIdempotencyKey    string
	EvidencePayload    json.RawMessage
}

// ApplyRefundRequeueParams describes an atomic dead_letter -> pending requeue transition.
type ApplyRefundRequeueParams struct {
	CommandID          int64
	ActorID            uuid.UUID
	Reason             string
	ExpectedFenceToken *int64
	ExtraAttempts      int
	ProviderStatus     string
	XIdempotencyKey    string
	EvidencePayload    json.RawMessage
}

// RecordRejectedAuditParams records an immutable rejected recovery attempt without mutating state.
type RecordRejectedAuditParams struct {
	CommandID       int64
	PropertyID      uuid.UUID
	RefundID        uuid.UUID
	ActorID         uuid.UUID
	Action          string
	Reason          string
	CommandStatus   string
	RefundStatus    string
	FenceToken      int64
	ProviderStatus  *string
	CFRefundID      *string
	RefundReference *string
	XIdempotencyKey string
	EvidencePayload json.RawMessage
}
