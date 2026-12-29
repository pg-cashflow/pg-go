package domain

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

type PayeeType string

const (
	PayeeTypeStaff           PayeeType = "staff"
	PayeeTypeVendor          PayeeType = "vendor"
	PayeeTypeTenantDeposit   PayeeType = "tenant_deposit"
	PayeeTypeGuardianDeposit PayeeType = "guardian_deposit"
)

type PayeeVerificationStatus string

const (
	PayeeVerificationUnverified       PayeeVerificationStatus = "unverified"
	PayeeVerificationOwnerAttested    PayeeVerificationStatus = "owner_attested"
	PayeeVerificationProviderPending  PayeeVerificationStatus = "provider_pending"
	PayeeVerificationProviderVerified PayeeVerificationStatus = "provider_verified"
	PayeeVerificationProviderFailed   PayeeVerificationStatus = "provider_failed"
)

type PayoutPayee struct {
	ID                     uuid.UUID               `json:"id"`
	PropertyID             uuid.UUID               `json:"property_id"`
	TenantID               *uuid.UUID              `json:"tenant_id,omitempty"`
	PayeeType              PayeeType               `json:"payee_type"`
	Name                   string                  `json:"name"`
	Phone                  *string                 `json:"phone,omitempty"`
	AccountNumberEncrypted []byte                  `json:"-"`
	AccountNumberLast4     *string                 `json:"account_number_last4,omitempty"`
	AccountNumberHash      string                  `json:"-"`
	IFSC                   *string                 `json:"ifsc,omitempty"`
	BankName               *string                 `json:"bank_name,omitempty"`
	UPIVPA                 *string                 `json:"upi_vpa,omitempty"`
	KeyVersion             int                     `json:"key_version"`
	IsVerified             bool                    `json:"is_verified"`
	VerificationStatus     PayeeVerificationStatus `json:"verification_status"`
	VerificationMethod     string                  `json:"verification_method,omitempty"`
	VerificationRef        *string                 `json:"verification_ref,omitempty"`
	NameAtBank             *string                 `json:"name_at_bank,omitempty"`
	NameMatchScore         *float64                `json:"name_match_score,omitempty"`
	NameMatchResult        *string                 `json:"name_match_result,omitempty"`
	VerifiedBy             *uuid.UUID              `json:"verified_by,omitempty"`
	VerifiedAt             *time.Time              `json:"verified_at,omitempty"`
	CreatedAt              time.Time               `json:"created_at"`
	UpdatedAt              time.Time               `json:"updated_at"`
}

type DepartureStatus string

const (
	DeparturePending   DepartureStatus = "pending"
	DepartureInspected DepartureStatus = "inspected"
	DepartureApproved  DepartureStatus = "approved"
	DepartureRefunded  DepartureStatus = "refunded"
	DepartureCancelled DepartureStatus = "cancelled"
)

type DeductionStatus string

const (
	DeductionAgreed   DeductionStatus = "agreed"
	DeductionDisputed DeductionStatus = "disputed"
	DeductionWaived   DeductionStatus = "waived"
)

type TenantDeparture struct {
	ID                         uuid.UUID       `json:"id"`
	TenantID                   uuid.UUID       `json:"tenant_id"`
	PropertyID                 uuid.UUID       `json:"property_id"`
	NoticeGivenAt              time.Time       `json:"notice_given_at"`
	PlannedVacateDate          time.Time       `json:"planned_vacate_date"`
	ActualVacateDate           *time.Time      `json:"actual_vacate_date,omitempty"`
	InspectedAt                *time.Time      `json:"inspected_at,omitempty"`
	SLADeadlineAt              *time.Time      `json:"sla_deadline_at,omitempty"`
	DepositAmountPaise         int64           `json:"deposit_amount_paise"`
	UnusedRentRefundPaise      int64           `json:"unused_rent_refund_paise"`
	ProratedRentOwedPaise      int64           `json:"prorated_rent_owed_paise"`
	OutstandingDuesNettedPaise int64           `json:"outstanding_dues_netted_paise"`
	DeductionsPaise            int64           `json:"deductions_paise"`
	NetRefundPaise             int64           `json:"net_refund_paise"`
	ReceivableBalancePaise     int64           `json:"receivable_balance_paise"`
	Status                     DepartureStatus `json:"status"`
	Notes                      *string         `json:"notes,omitempty"`
	SettlementMode             string          `json:"settlement_mode"`
	CashReceiptRef             *string         `json:"cash_receipt_ref,omitempty"`
	CashDisbursedAt            *time.Time      `json:"cash_disbursed_at,omitempty"`
	CashDisbursedBy            *uuid.UUID      `json:"cash_disbursed_by,omitempty"`
	CreatedAt                  time.Time       `json:"created_at"`
	UpdatedAt                  time.Time       `json:"updated_at"`
}

type DepartureDeduction struct {
	ID                   uuid.UUID       `json:"id"`
	DepartureID          uuid.UUID       `json:"departure_id"`
	Description          string          `json:"description"`
	AmountPaise          int64           `json:"amount_paise"`
	EvidencePhotoKey     *string         `json:"evidence_photo_key,omitempty"`
	Status               DeductionStatus `json:"status"`
	TenantAcknowledgedAt *time.Time      `json:"tenant_acknowledged_at,omitempty"`
	CreatedAt            time.Time       `json:"created_at"`
}

type DepartureDueAdjustment struct {
	ID             uuid.UUID `json:"id"`
	DepartureID    uuid.UUID `json:"departure_id"`
	DueID          uuid.UUID `json:"due_id"`
	AmountPaise    int64     `json:"amount_paise"`
	AdjustmentType string    `json:"adjustment_type"` // unused_rent_reversal
	CreatedAt      time.Time `json:"created_at"`
}

type PayoutBatchStatus string

const (
	BatchDraft           PayoutBatchStatus = "draft"
	BatchPendingApproval PayoutBatchStatus = "pending_approval"
	BatchApproved        PayoutBatchStatus = "approved"
	BatchProcessing      PayoutBatchStatus = "processing"
	BatchDispatchUnknown PayoutBatchStatus = "dispatch_unknown"
	BatchCompleted       PayoutBatchStatus = "completed"
	BatchPartiallyFailed PayoutBatchStatus = "partially_failed"
	BatchFailed          PayoutBatchStatus = "failed"
	BatchCancelled       PayoutBatchStatus = "cancelled"
)

// PayoutBatchApprovalCaseStatus represents the lifecycle state of a Platform Operations
// two-person payout batch release approval case.
type PayoutBatchApprovalCaseStatus string

const (
	BatchApprovalPending  PayoutBatchApprovalCaseStatus = "pending"
	BatchApprovalApproved PayoutBatchApprovalCaseStatus = "approved"
	BatchApprovalRejected PayoutBatchApprovalCaseStatus = "rejected"
)

// PlatformPayoutBatchApprovalCase records a maker-checker release approval attempt
// for a payout batch. Rejected cases are preserved permanently.
type PlatformPayoutBatchApprovalCase struct {
	ID              uuid.UUID                     `json:"id"`
	PayoutBatchID   uuid.UUID                     `json:"payout_batch_id"`
	PropertyID      uuid.UUID                     `json:"property_id"`
	MakerID         uuid.UUID                     `json:"maker_id"`
	CheckerID       *uuid.UUID                    `json:"checker_id,omitempty"`
	Status          PayoutBatchApprovalCaseStatus `json:"status"`
	BatchSnapshot   []byte                        `json:"batch_snapshot"`
	SnapshotHash    string                        `json:"snapshot_hash"`
	SchemaVersion   int                           `json:"schema_version"`
	Notes           string                        `json:"notes"`
	EvidenceRef     string                        `json:"evidence_ref"`
	EvidenceHash    string                        `json:"evidence_hash"`
	RejectionReason *string                       `json:"rejection_reason,omitempty"`
	CreatedAt       time.Time                     `json:"created_at"`
	ReviewedAt      *time.Time                    `json:"reviewed_at,omitempty"`
	UpdatedAt       time.Time                     `json:"updated_at"`
}

// CreatePayoutBatchApprovalCaseParams contains validated maker inputs for proposing
// a payout batch approval case.
type CreatePayoutBatchApprovalCaseParams struct {
	PayoutBatchID uuid.UUID
	MakerID       uuid.UUID
	Notes         string
	EvidenceRef   string
	EvidenceHash  string
}

// MaxPayoutBatchItems is the maximum number of items permitted in a single payout batch
// across creation, approval, and dispatch.
const MaxPayoutBatchItems = 500

// MaxPayoutDispatchReconciliationAttempts bounds automatic provider status polling before manual review.
const MaxPayoutDispatchReconciliationAttempts int16 = 5

var (
	// ErrBatchItemLimitExceeded is returned when a payout batch exceeds MaxPayoutBatchItems.
	ErrBatchItemLimitExceeded = errors.New("payout batch exceeds maximum allowed item count")
	// ErrStaleDispatchLease is returned when a worker attempts a mutation with an expired or superseded lease/generation.
	ErrStaleDispatchLease = errors.New("payout dispatch lease is stale or lost")
	// ErrInvalidCFBatchTransferID is returned when an empty or whitespace-only cf_batch_transfer_id is supplied.
	ErrInvalidCFBatchTransferID = errors.New("payout dispatch: cf_batch_transfer_id must be non-empty")
	// ErrCFBatchTransferIDConflict is returned when a batch already has a different cf_batch_transfer_id recorded.
	ErrCFBatchTransferIDConflict = errors.New("payout dispatch: conflicting cf_batch_transfer_id already recorded")
	// ErrBatchDispatchAttemptAlreadyOpened prevents a second POST while a prior dispatch may have reached the provider.
	ErrBatchDispatchAttemptAlreadyOpened = errors.New("payout batch dispatch attempt is already open")
	// ErrBatchDispatchManualReview prevents automatic work after bounded reconciliation is exhausted.
	ErrBatchDispatchManualReview = errors.New("payout batch dispatch requires manual review")
)

type PayoutBatch struct {
	ID                             uuid.UUID         `json:"id"`
	PropertyID                     uuid.UUID         `json:"property_id"`
	BatchNumber                    string            `json:"batch_number"`
	FormatType                     string            `json:"format_type"` // instruction_sheet
	Status                         PayoutBatchStatus `json:"status"`
	TotalAmountPaise               int64             `json:"total_amount_paise"`
	ItemCount                      int               `json:"item_count"`
	CreatedBy                      uuid.UUID         `json:"created_by"`
	ApprovedBy                     *uuid.UUID        `json:"approved_by,omitempty"`
	ApprovedAt                     *time.Time        `json:"approved_at,omitempty"`
	FileChecksum                   *string           `json:"file_checksum,omitempty"`
	Notes                          *string           `json:"notes,omitempty"`
	CFBatchTransferID              *string           `json:"cf_batch_transfer_id,omitempty"`
	DispatchFenceGeneration        int64             `json:"dispatch_fence_generation"`
	DispatchAttemptOpenedAt        *time.Time        `json:"dispatch_attempt_opened_at,omitempty"`
	DispatchAttemptCount           int               `json:"dispatch_attempt_count"`
	DispatchReconciliationAttempts int16             `json:"dispatch_reconciliation_attempts"`
	DispatchLastReconciledAt       *time.Time        `json:"dispatch_last_reconciled_at,omitempty"`
	DispatchReviewRequiredAt       *time.Time        `json:"dispatch_review_required_at,omitempty"`
	CreatedAt                      time.Time         `json:"created_at"`
	UpdatedAt                      time.Time         `json:"updated_at"`
}

type PayoutItemStatus string

const (
	PayoutPending                 PayoutItemStatus = "pending"
	PayoutProcessing              PayoutItemStatus = "processing"
	PayoutCashfreeApprovalPending PayoutItemStatus = "cashfree_approval_pending"
	PayoutSucceeded               PayoutItemStatus = "succeeded"
	PayoutFailed                  PayoutItemStatus = "failed"
	PayoutRetriableFailed         PayoutItemStatus = "retriable_failed"
	PayoutRejected                PayoutItemStatus = "rejected"
	PayoutReversed                PayoutItemStatus = "reversed"
	PayoutCancelled               PayoutItemStatus = "cancelled"
)

type PayoutItem struct {
	ID              uuid.UUID        `json:"id"`
	BatchID         *uuid.UUID       `json:"batch_id,omitempty"`
	PayeeID         uuid.UUID        `json:"payee_id"`
	DepartureID     *uuid.UUID       `json:"departure_id,omitempty"`
	ReferenceNumber string           `json:"reference_number"`
	AmountPaise     int64            `json:"amount_paise"`
	Purpose         string           `json:"purpose"`
	PeriodLabel     string           `json:"period_label"`
	Status          PayoutItemStatus `json:"status"`
	UTR             *string          `json:"utr,omitempty"`
	SettledAt       *time.Time       `json:"settled_at,omitempty"`
	FailureReason   *string          `json:"failure_reason,omitempty"`
	CFTransferID    *string          `json:"cf_transfer_id,omitempty"`
	RetryOf         *uuid.UUID       `json:"retry_of,omitempty"`
	CreatedAt       time.Time        `json:"created_at"`
	UpdatedAt       time.Time        `json:"updated_at"`
}

type PayoutExceptionItem struct {
	PayoutItem
	PropertyID   uuid.UUID `json:"property_id"`
	PropertyName string    `json:"property_name"`
	PayeeName    string    `json:"payee_name"`
	PayeeType    PayeeType `json:"payee_type"`
	BatchNumber  *string   `json:"batch_number,omitempty"`
}

type PayoutReconciliationCaseStatus string

const (
	ReconciliationCasePending  PayoutReconciliationCaseStatus = "pending"
	ReconciliationCaseApproved PayoutReconciliationCaseStatus = "approved"
	ReconciliationCaseRejected PayoutReconciliationCaseStatus = "rejected"
)

type PlatformPayoutReconciliationCase struct {
	ID              uuid.UUID                      `json:"id"`
	PayoutItemID    uuid.UUID                      `json:"payout_item_id"`
	ProposedStatus  PayoutItemStatus               `json:"proposed_status"`
	UTR             *string                        `json:"utr,omitempty"`
	CFTransferID    *string                        `json:"cf_transfer_id,omitempty"`
	SettledAt       *time.Time                     `json:"settled_at,omitempty"`
	FailureReason   *string                        `json:"failure_reason,omitempty"`
	Notes           string                         `json:"notes"`
	EvidenceRef     string                         `json:"evidence_ref"`
	EvidenceHash    string                         `json:"evidence_hash"`
	MakerID         uuid.UUID                      `json:"maker_id"`
	CheckerID       *uuid.UUID                     `json:"checker_id,omitempty"`
	Status          PayoutReconciliationCaseStatus `json:"status"`
	ItemSnapshot    string                         `json:"item_snapshot"`
	RejectionReason *string                        `json:"rejection_reason,omitempty"`
	CreatedAt       time.Time                      `json:"created_at"`
	ReviewedAt      *time.Time                     `json:"reviewed_at,omitempty"`
	UpdatedAt       time.Time                      `json:"updated_at"`
}

type CreatePayoutReconciliationCaseParams struct {
	PayoutItemID   uuid.UUID
	ProposedStatus PayoutItemStatus
	UTR            *string
	CFTransferID   *string
	SettledAt      *time.Time
	FailureReason  *string
	Notes          string
	EvidenceRef    string
	EvidenceHash   string
	MakerID        uuid.UUID
}

type PayoutReconciliationCaseEvent struct {
	ID           int64     `json:"id"`
	CaseID       uuid.UUID `json:"case_id"`
	EventType    string    `json:"event_type"`
	ActorID      uuid.UUID `json:"actor_id"`
	Reason       string    `json:"reason"`
	EvidenceRef  *string   `json:"evidence_ref,omitempty"`
	EvidenceHash *string   `json:"evidence_hash,omitempty"`
	Metadata     string    `json:"metadata,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// ComputeBatchChecksum computes HMAC-SHA256 over deterministic concatenation of payout items.
func ComputeBatchChecksum(secret []byte, items []PayoutItem) string {
	h := hmac.New(sha256.New, secret)
	for _, it := range items {
		depStr := ""
		if it.DepartureID != nil {
			depStr = it.DepartureID.String()
		}
		data := fmt.Sprintf("%s|%s|%s|%d|%s|%s|%s\n",
			it.ID.String(), it.PayeeID.String(), depStr, it.AmountPaise, it.Purpose, it.PeriodLabel, it.ReferenceNumber,
		)
		h.Write([]byte(data))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ComputeAccountHash computes SHA-256 hex string of bank account or UPI VPA for deduplication.
func ComputeAccountHash(salt []byte, identifier string) string {
	h := hmac.New(sha256.New, salt)
	h.Write([]byte(identifier))
	return hex.EncodeToString(h.Sum(nil))
}

// PayoutTransitionDecision describes the deterministic outcome of attempting to
// transition a payout item from one status to another.
type PayoutTransitionDecision struct {
	Accepted          bool
	NoOp              bool
	Conflict          bool
	EnqueueSettlement bool
	EnqueueReversal   bool
}

// EvaluatePayoutTransition enforces the monotonic payout item state machine.
// Both webhook reconciliation and batch status polling share this transition table
// so status mutations and ledger outbox events always agree.
func EvaluatePayoutTransition(from, to PayoutItemStatus) PayoutTransitionDecision {
	if from == to {
		return PayoutTransitionDecision{NoOp: true}
	}

	switch from {
	case PayoutReversed, PayoutCancelled:
		return PayoutTransitionDecision{Conflict: true}

	case PayoutFailed, PayoutRejected, PayoutRetriableFailed:
		if to == PayoutSucceeded || to == PayoutReversed || to == PayoutProcessing || to == PayoutPending {
			return PayoutTransitionDecision{Conflict: true}
		}
		return PayoutTransitionDecision{Accepted: true}

	case PayoutSucceeded:
		if to == PayoutReversed {
			return PayoutTransitionDecision{
				Accepted:        true,
				EnqueueReversal: true,
			}
		}
		return PayoutTransitionDecision{Conflict: true}

	case PayoutPending, PayoutProcessing, PayoutCashfreeApprovalPending:
		d := PayoutTransitionDecision{Accepted: true}
		if to == PayoutSucceeded {
			d.EnqueueSettlement = true
		} else if to == PayoutReversed {
			d.EnqueueSettlement = true
			d.EnqueueReversal = true
		}
		return d

	default:
		return PayoutTransitionDecision{Conflict: true}
	}
}

// PayoutReconcileParams holds the inputs for atomically reconciling a payout item
// and its associated ledger outbox events inside one database transaction.
type PayoutReconcileParams struct {
	PropertyID    uuid.UUID
	ItemID        uuid.UUID
	AmountPaise   int64
	TargetStatus  PayoutItemStatus
	CFTransferID  *string
	UTR           *string
	SettledAt     *time.Time
	FailureReason *string
	Source        string // e.g. "webhook:TRANSFER_ACKNOWLEDGED" or "poller:batch_reconcile"
}

// PayoutReconcileResult reports the exact committed transition outcome.
type PayoutReconcileResult struct {
	PriorStatus        PayoutItemStatus
	NewStatus          PayoutItemStatus
	Committed          bool
	NoOp               bool
	Conflict           bool
	EnqueuedSettlement bool
	EnqueuedReversal   bool
}
