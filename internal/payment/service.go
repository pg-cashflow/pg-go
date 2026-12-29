package payment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/billing"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/events"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

var (
	ErrCashPartialNotAllowed = errors.New("payment: cash must equal remaining due amount (D2)")
	ErrDuplicateTxn          = domain.ErrDuplicateTxn
	ErrDueNotOpen            = errors.New("payment: due is not open for payment")
	ErrNoDepositDue          = errors.New("payment: no deposit due for tenant")
	ErrEmptyTxnID            = errors.New("payment: upi txn id is required")
	ErrRequiresConfirmation    = errors.New("payment: heuristic match requires owner confirmation")
	ErrInvalidAmount           = errors.New("payment: amount must be strictly positive")
	ErrPropertyMismatch        = errors.New("payment: property mismatch")
	ErrCorrectionIneligible    = errors.New("payment: reversal or non-positive payment cannot be corrected")
	ErrPaymentAlreadyCorrected = errors.New("payment: already involved in a financial correction")
	ErrPaymentHasRefunds       = errors.New("payment: cannot correct payment with existing refund or pending refund reservation")
)

// txFn runs work with optionally transactional repos.
type txFn func(ctx context.Context, fn func(dues DueRepository, payments PaymentRepository, tenants TenantRepository, pub events.Publisher) error) error

// DepositSettler defines atomic deposit settlement persistence.
type DepositSettler interface {
	SettleDepositAtomic(ctx context.Context, p postgres.SettleDepositParams) (*domain.DepositSettlement, error)
}

// Service matches and records payments, settles deposits, and builds summaries.
type Service struct {
	dues           DueRepository
	payments       PaymentRepository
	tenants        TenantRepository
	summaries      SummaryRepository
	matcher        *Matcher
	pub            events.Publisher
	runInTx        txFn
	now            func() time.Time
	onSettle       func(ctx context.Context, p *domain.Payment, due *domain.Due)
	depositSettler DepositSettler
}

func NewService(
	dues DueRepository,
	payments PaymentRepository,
	tenants TenantRepository,
	summaries SummaryRepository,
	pub events.Publisher,
) *Service {
	s := &Service{
		dues:      dues,
		payments:  payments,
		tenants:   tenants,
		summaries: summaries,
		matcher:   NewMatcher(dues),
		pub:       pub,
		now:       func() time.Time { return time.Now().UTC() },
	}
	s.runInTx = func(ctx context.Context, fn func(DueRepository, PaymentRepository, TenantRepository, events.Publisher) error) error {
		return fn(s.dues, s.payments, s.tenants, s.pub)
	}
	return s
}

// NewServiceWithPool wires transactional settle paths using postgres repos.
func NewServiceWithPool(
	pool *pgxpool.Pool,
	dues *postgres.DueRepo,
	payments *postgres.PaymentRepo,
	tenants *postgres.TenantRepo,
	eventRepo *postgres.EventRepo,
	summaries SummaryRepository,
) *Service {
	pub := events.NewPostgresPublisher(eventRepo)
	s := NewService(dues, payments, tenants, summaries, pub)
	s.runInTx = func(ctx context.Context, fn func(DueRepository, PaymentRepository, TenantRepository, events.Publisher) error) error {
		return postgres.WithinTx(ctx, pool, func(tx pgx.Tx) error {
			return fn(dues.WithTx(tx), payments.WithTx(tx), tenants.WithTx(tx), events.NewPostgresPublisher(eventRepo.WithTx(tx)))
		})
	}
	return s
}

// SetSettlementHook runs after a successful collection. Hook must be idempotent (journal unique keys).
func (s *Service) SetSettlementHook(fn func(ctx context.Context, p *domain.Payment, due *domain.Due)) {
	s.onSettle = fn
}

// SetDepositSettler configures the atomic deposit settlement engine.
func (s *Service) SetDepositSettler(ds DepositSettler) {
	s.depositSettler = ds
}

func (s *Service) fireSettle(ctx context.Context, p *domain.Payment, dueID uuid.UUID) {
	if s.onSettle == nil || p == nil {
		return
	}
	due, err := s.dues.GetByID(ctx, dueID)
	if err != nil {
		return
	}
	s.onSettle(ctx, p, due)
}

// MatchPayment matches a CSV bank row to a due and records the payment.
// Invariant: ONLY deterministic matches (DueCode) are auto-settled. Heuristic matches (AmountDateWindow)
// return ErrRequiresConfirmation to prevent silent cross-attribution between identical due amounts.
func (s *Service) MatchPayment(ctx context.Context, propertyID uuid.UUID, txnID string, amountPaise int64, txnDate time.Time, note string) (*domain.Payment, error) {
	if propertyID == uuid.Nil {
		return nil, ErrPropertyMismatch
	}
	if amountPaise <= 0 {
		return nil, ErrInvalidAmount
	}
	ctx = requestscope.WithPropertyID(ctx, propertyID)
	if txnID != "" {
		norm, nErr := domain.NormalizeUTR(txnID)
		if nErr != nil {
			return nil, fmt.Errorf("invalid txn_id: %w", nErr)
		}
		txnID = norm
		if existing, err := s.payments.GetByUPITxnID(ctx, txnID); err == nil && existing != nil {
			return nil, ErrDuplicateTxn
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}

	res, err := s.matcher.Match(ctx, propertyID, amountPaise, txnDate, note)
	if err != nil {
		_ = s.publishMatchFailed(ctx, propertyID, txnID, amountPaise, note, err)
		return nil, err
	}
	if res.Due == nil || res.Due.PropertyID != propertyID {
		return nil, ErrPropertyMismatch
	}

	if !res.IsDeterministic {
		_ = s.publishMatchFailed(ctx, propertyID, txnID, amountPaise, note, ErrRequiresConfirmation)
		return nil, ErrRequiresConfirmation
	}

	var txnPtr *string
	if txnID != "" {
		txnPtr = &txnID
	}
	var notePtr *string
	if note != "" {
		notePtr = &note
	}
	return s.settleMatched(ctx, res.Due.ID, amountPaise, res.MatchedBy, txnPtr, nil, notePtr)
}

// SuggestMatch evaluates a bank statement row and returns candidate match results without mutating or settling the due.
func (s *Service) SuggestMatch(ctx context.Context, propertyID uuid.UUID, amountPaise int64, txnDate time.Time, note string) (*MatchResult, error) {
	return s.matcher.Match(ctx, propertyID, amountPaise, txnDate, note)
}

// ManualMatch records an owner-confirmed match with UTR normalization and idempotent replay.
func (s *Service) ManualMatch(ctx context.Context, dueID uuid.UUID, amountPaise int64, txnID string, recordedBy uuid.UUID) (*domain.Payment, error) {
	propID, ok := requestscope.PropertyIDFromContext(ctx)
	if !ok || propID == uuid.Nil {
		return nil, ErrPropertyMismatch
	}
	if amountPaise <= 0 {
		return nil, ErrInvalidAmount
	}
	due, err := s.dues.GetByID(ctx, dueID)
	if err != nil {
		return nil, err
	}
	if due.PropertyID != propID {
		return nil, ErrPropertyMismatch
	}
	if txnID != "" {
		norm, nErr := domain.NormalizeUTR(txnID)
		if nErr != nil {
			return nil, fmt.Errorf("invalid txn_id: %w", nErr)
		}
		txnID = norm
		if existing, err := s.payments.GetByUPITxnID(ctx, txnID); err == nil && existing != nil {
			if existing.DueID == dueID && existing.Amount == amountPaise {
				return existing, nil
			}
			return nil, ErrDuplicateTxn
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	if due.Status != domain.DueStatusPending && due.Status != domain.DueStatusPartial {
		return nil, ErrDueNotOpen
	}
	var txnPtr *string
	if txnID != "" {
		txnPtr = &txnID
	}
	return s.settleMatched(ctx, dueID, amountPaise, domain.MatchedByManual, txnPtr, &recordedBy, nil)
}

// VerifyPaymentInput defines validated arguments for the atomic payment verification operation.
type VerifyPaymentInput struct {
	PropertyID  uuid.UUID
	DueID       uuid.UUID
	AmountPaise int64
	UTR         string
	RecordedBy  uuid.UUID
	Note        string
}

// VerifyPayment implements requirement 4: Atomic, idempotent server-side payment verification.
// 1. Validates the payment and property scope.
// 2. Validates the amount (> 0 integer paise).
// 3. Normalizes and validates the UTR format.
// 4. Enforces UTR uniqueness and idempotent replay for the property.
// 5. Atomically creates payment, updates due, and records statistics within one transaction.
func (s *Service) VerifyPayment(ctx context.Context, in VerifyPaymentInput) (*domain.Payment, error) {
	if in.AmountPaise <= 0 {
		return nil, errors.New("payment: amount must be greater than zero paise")
	}
	normUTR, err := domain.NormalizeUTR(in.UTR)
	if err != nil {
		return nil, err
	}

	// Tenant scope MUST be established before any lookup that can return data.
	// Fail closed: a missing property scope is an error, never a wildcard.
	if in.PropertyID == uuid.Nil {
		return nil, errors.New("payment: property scope required")
	}
	due, err := s.dues.GetByID(ctx, in.DueID)
	if err != nil {
		return nil, err
	}
	if due.PropertyID != in.PropertyID {
		return nil, ErrPropertyMismatch
	}

	// Idempotency and UTR uniqueness check (INV-001)
	if existing, err := s.payments.GetByUPITxnID(ctx, normUTR); err == nil && existing != nil {
		if existing.DueID == in.DueID && existing.Amount == in.AmountPaise {
			return existing, nil
		}
		return nil, ErrDuplicateTxn
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	if due.Status != domain.DueStatusPending && due.Status != domain.DueStatusPartial {
		return nil, ErrDueNotOpen
	}

	var notePtr *string
	if in.Note != "" {
		notePtr = &in.Note
	}
	return s.settleMatched(ctx, in.DueID, in.AmountPaise, domain.MatchedByManual, &normUTR, &in.RecordedBy, notePtr)
}

// CorrectPaymentInput defines inputs to correct a previously verified payment.
type CorrectPaymentInput struct {
	PropertyID      uuid.UUID
	PaymentID       uuid.UUID
	CorrectedAmount int64
	CorrectedUTR    string
	Reason          string
	CorrectedBy     uuid.UUID
}

// CorrectPayment implements requirement 16: Immutable audit trail for financial corrections.
// Reversing entry + corrected entry + reason + user + timestamp. Original record is never modified.
func (s *Service) CorrectPayment(ctx context.Context, in CorrectPaymentInput) (*domain.FinancialCorrection, error) {
	if strings.TrimSpace(in.Reason) == "" {
		return nil, errors.New("payment: correction reason is required")
	}
	if in.CorrectedAmount <= 0 {
		return nil, errors.New("payment: corrected amount must be greater than zero")
	}
	normUTR := ""
	if in.CorrectedUTR != "" {
		nu, err := domain.NormalizeUTR(in.CorrectedUTR)
		if err != nil {
			return nil, err
		}
		normUTR = nu
	}

	// INV-PAY-2: Property scope is mandatory for corrections — fail closed, never bypass.
	// Mirrors the same invariant in VerifyPayment (line 213). A zero PropertyID must be
	// an explicit caller error, not a silent wildcard that permits cross-property mutations.
	if in.PropertyID == uuid.Nil {
		return nil, errors.New("payment: property scope required for correction")
	}

	var correction *domain.FinancialCorrection
	err := s.runInTx(ctx, func(dues DueRepository, payments PaymentRepository, tenants TenantRepository, pub events.Publisher) error {
		// Step 1: Discover tenant ID and acquire Level 1 (tenants) lock first.
		preOrig, err := payments.GetByID(ctx, in.PaymentID)
		if err != nil {
			return err
		}
		tenantID := preOrig.TenantID
		if tenantID != uuid.Nil {
			if err := lockTenantForUpdate(ctx, tenants, tenantID); err != nil {
				return fmt.Errorf("lock tenant for correction: %w", err)
			}
		}

		// Step 2: Discover all due IDs (union of payments.due_id and payment_allocations.due_id).
		dueIDSet := make(map[uuid.UUID]struct{})
		if dueLister, ok := payments.(interface {
			ListDuesForPayment(ctx context.Context, paymentID uuid.UUID) ([]uuid.UUID, error)
		}); ok {
			discovered, err := dueLister.ListDuesForPayment(ctx, in.PaymentID)
			if err != nil {
				return fmt.Errorf("list dues for correction: %w", err)
			}
			for _, id := range discovered {
				if id != uuid.Nil {
					dueIDSet[id] = struct{}{}
				}
			}
		} else {
			if preOrig.DueID != uuid.Nil {
				dueIDSet[preOrig.DueID] = struct{}{}
			}
			if allocLister, ok := payments.(interface {
				ListAllocationsByPayment(ctx context.Context, paymentID uuid.UUID) ([]domain.PaymentAllocation, error)
			}); ok {
				preAllocs, err := allocLister.ListAllocationsByPayment(ctx, in.PaymentID)
				if err != nil {
					return fmt.Errorf("list allocations for correction due discovery: %w", err)
				}
				for _, a := range preAllocs {
					if a.DueID != uuid.Nil {
						dueIDSet[a.DueID] = struct{}{}
					}
				}
			}
		}
		dueIDs := make([]uuid.UUID, 0, len(dueIDSet))
		for id := range dueIDSet {
			dueIDs = append(dueIDs, id)
		}
		slices.SortFunc(dueIDs, func(a, b uuid.UUID) int {
			return bytes.Compare(a[:], b[:])
		})

		// Step 3: Acquire Level 2 (dues) locks sorted deterministically ORDER BY due_date ASC, id ASC FOR UPDATE.
		lockedDues := make(map[uuid.UUID]*domain.Due, len(dueIDs))
		if len(dueIDs) > 0 {
			if multiLocker, ok := dues.(interface {
				GetDuesByIDsForUpdate(ctx context.Context, ids []uuid.UUID) ([]domain.Due, error)
			}); ok {
				gotDues, err := multiLocker.GetDuesByIDsForUpdate(ctx, dueIDs)
				if err != nil {
					return fmt.Errorf("lock dues for correction: %w", err)
				}
				if len(gotDues) != len(dueIDs) {
					return errors.New("payment: one or more associated dues not found during correction")
				}
				for i := range gotDues {
					d := gotDues[i]
					if d.PropertyID != in.PropertyID {
						return ErrPropertyMismatch
					}
					dCopy := d
					lockedDues[d.ID] = &dCopy
				}
			} else {
				for _, dID := range dueIDs {
					d, err := getDueForUpdate(ctx, dues, dID)
					if err != nil {
						return fmt.Errorf("lock due for correction: %w", err)
					}
					if d == nil {
						return errors.New("payment: due not found during correction")
					}
					if d.PropertyID != in.PropertyID {
						return ErrPropertyMismatch
					}
					lockedDues[d.ID] = d
				}
			}
		}

		// Step 4: Acquire Level 3 (payments) fresh FOR UPDATE read.
		var orig *domain.Payment
		if payLocker, ok := payments.(interface {
			GetByIDForUpdate(ctx context.Context, id uuid.UUID) (*domain.Payment, error)
		}); ok {
			orig, err = payLocker.GetByIDForUpdate(ctx, in.PaymentID)
		} else {
			orig, err = payments.GetByID(ctx, in.PaymentID)
		}
		if err != nil {
			return fmt.Errorf("lock payment for correction: %w", err)
		}

		// Step 5: Acquire Level 4 (payment_allocations) FOR UPDATE.
		var allocs []domain.PaymentAllocation
		if allocLocker, ok := payments.(interface {
			ListAllocationsByPaymentForUpdate(ctx context.Context, paymentID uuid.UUID) ([]domain.PaymentAllocation, error)
		}); ok {
			allocs, err = allocLocker.ListAllocationsByPaymentForUpdate(ctx, orig.ID)
			if err != nil {
				return fmt.Errorf("lock payment allocations for correction: %w", err)
			}
		} else if allocLister, ok := payments.(interface {
			ListAllocationsByPayment(ctx context.Context, paymentID uuid.UUID) ([]domain.PaymentAllocation, error)
		}); ok {
			allocs, err = allocLister.ListAllocationsByPayment(ctx, orig.ID)
			if err != nil {
				return fmt.Errorf("list payment allocations for correction: %w", err)
			}
		}

		// Step 6: Acquire Level 5 (gateway_refunds) FOR UPDATE.
		if refLocker, ok := payments.(interface {
			LockRefundsByPayment(ctx context.Context, paymentID uuid.UUID) error
		}); ok {
			if err := refLocker.LockRefundsByPayment(ctx, orig.ID); err != nil {
				return fmt.Errorf("lock refunds for correction: %w", err)
			}
		}

		// Step 7: Revalidate all invariants under lock.
		if orig.TenantID != tenantID {
			return errors.New("payment: tenant changed concurrently during correction")
		}
		if orig.PropertyID != nil && *orig.PropertyID != in.PropertyID {
			return ErrPropertyMismatch
		}
		if orig.PropertyID == nil && len(lockedDues) == 0 {
			return ErrPropertyMismatch
		}
		if orig.DueID != uuid.Nil {
			d, ok := lockedDues[orig.DueID]
			if !ok {
				return errors.New("payment: due membership changed concurrently during correction")
			}
			if d.PropertyID != in.PropertyID {
				return ErrPropertyMismatch
			}
		}
		for _, a := range allocs {
			d, ok := lockedDues[a.DueID]
			if !ok {
				return errors.New("payment: allocation membership changed concurrently during correction")
			}
			if d.PropertyID != in.PropertyID {
				return ErrPropertyMismatch
			}
		}
		if orig.IsUnapplied {
			return errors.New("payment: cannot correct unapplied payment")
		}
		if orig.Amount <= 0 || orig.Provider == "correction" {
			return ErrCorrectionIneligible
		}
		if len(allocs) > 1 {
			return errors.New("payment: cannot correct multi-due allocated payment via single-due correction")
		}

		if checker, ok := payments.(interface {
			HasCorrectionParticipation(ctx context.Context, paymentID uuid.UUID) (bool, error)
		}); ok {
			has, err := checker.HasCorrectionParticipation(ctx, orig.ID)
			if err != nil {
				return fmt.Errorf("check correction participation: %w", err)
			}
			if has {
				return ErrPaymentAlreadyCorrected
			}
		} else if checker, ok := payments.(interface {
			HasCorrection(ctx context.Context, paymentID uuid.UUID) (bool, error)
		}); ok {
			has, err := checker.HasCorrection(ctx, orig.ID)
			if err != nil {
				return fmt.Errorf("check correction: %w", err)
			}
			if has {
				return ErrPaymentAlreadyCorrected
			}
		}

		if refAgg, ok := payments.(interface {
			GetPaymentRefundAggregates(ctx context.Context, paymentID uuid.UUID) (refundedPaise int64, reservedPaise int64, err error)
		}); ok {
			refundedPaise, reservedPaise, err := refAgg.GetPaymentRefundAggregates(ctx, orig.ID)
			if err != nil {
				return fmt.Errorf("check payment refunds for correction: %w", err)
			}
			if refundedPaise > 0 || reservedPaise > 0 {
				return ErrPaymentHasRefunds
			}
		}

		targetDueID := orig.DueID
		if targetDueID == uuid.Nil && len(allocs) == 1 {
			targetDueID = allocs[0].DueID
		}
		due, ok := lockedDues[targetDueID]
		if !ok || due == nil {
			return errors.New("payment: no associated due found for correction")
		}

		// F-P1-12: Query other active allocations on this due BEFORE inserting
		// reversal/corrected payments so the newly inserted corrected row is never
		// self-counted in PostgreSQL within the same transaction.
		var otherPaid int64
		var hasOtherPaid bool
		if allocSummer, ok := payments.(interface {
			SumOtherActiveAllocationsForDue(ctx context.Context, dueID, excludePaymentID uuid.UUID) (int64, error)
		}); ok {
			var err error
			otherPaid, err = allocSummer.SumOtherActiveAllocationsForDue(ctx, due.ID, orig.ID)
			if err != nil {
				return fmt.Errorf("sum other active allocations for due: %w", err)
			}
			hasOtherPaid = true
		}

		at := s.now()
		// 1. Reversing entry
		revNote := fmt.Sprintf("Reversal of payment %s: %s", orig.ID, in.Reason)
		reversal := &domain.Payment{
			PropertyID: &due.PropertyID,
			DueID:      due.ID,
			TenantID:   orig.TenantID,
			Amount:     -orig.Amount,
			MatchedBy:  domain.MatchedByManual,
			Provider:   "correction",
			RecordedBy: &in.CorrectedBy,
			MatchedAt:  at,
			RawNote:    &revNote,
		}
		if err := payments.Create(ctx, reversal); err != nil {
			return fmt.Errorf("create reversal payment: %w", err)
		}

		// 2. Corrected payment entry
		corrNote := fmt.Sprintf("Correction for payment %s: %s", orig.ID, in.Reason)
		var corrUTRPtr *string
		if normUTR != "" {
			// If normUTR matches the original payment's UTR, do NOT assign it to the new row.
			// Reusing orig.UPITxnID causes a PostgreSQL unique-violation (23505) because
			// payments.upi_txn_id has a table-wide UNIQUE constraint, and the original payment
			// record remains in the table. The original UTR is permanently preserved on the
			// original record and linked via financial_corrections(original_payment_id).
			if orig.UPITxnID == nil || normUTR != *orig.UPITxnID {
				corrUTRPtr = &normUTR
			}
		}
		corrected := &domain.Payment{
			PropertyID: &due.PropertyID,
			DueID:      due.ID,
			TenantID:   orig.TenantID,
			UPITxnID:   corrUTRPtr,
			Amount:     in.CorrectedAmount,
			MatchedBy:  domain.MatchedByManual,
			Provider:   "manual",
			RecordedBy: &in.CorrectedBy,
			MatchedAt:  at,
			RawNote:    &corrNote,
		}
		if err := payments.Create(ctx, corrected); err != nil {
			return fmt.Errorf("create corrected payment: %w", err)
		}

		// 3. Update due amount and credit tenant on overpayment
		dueRemainingBeforeOrig := due.Amount + orig.Amount
		if dueRemainingBeforeOrig > int64(due.OriginalAmount) {
			dueRemainingBeforeOrig = int64(due.OriginalAmount)
		}
		if hasOtherPaid {
			maxRemaining := int64(due.OriginalAmount) - otherPaid
			if maxRemaining < due.Amount {
				maxRemaining = due.Amount
			}
			if maxRemaining < 0 {
				maxRemaining = 0
			}
			if maxRemaining < dueRemainingBeforeOrig {
				dueRemainingBeforeOrig = maxRemaining
			}
		}
		oldExcess := orig.Amount - (dueRemainingBeforeOrig - due.Amount)
		if oldExcess < 0 {
			oldExcess = 0
		}

		if in.CorrectedAmount >= dueRemainingBeforeOrig {
			newExcess := in.CorrectedAmount - dueRemainingBeforeOrig
			due.Amount = 0
			due.MarkPaid(at)
			creditDelta := newExcess - oldExcess
			if creditDelta != 0 {
				if err := addTenantCredit(ctx, tenants, due.TenantID, creditDelta); err != nil {
					return fmt.Errorf("adjust tenant credit: %w", err)
				}
			}
			if newExcess > 0 {
				overpayPayload, _ := json.Marshal(domain.OverpaymentCreditedPayload{
					DueID:       due.ID.String(),
					PaymentID:   corrected.ID.String(),
					TenantID:    due.TenantID.String(),
					AmountPaise: newExcess,
					MatchedBy:   string(domain.MatchedByManual),
					Reason:      "correction_overpayment",
				})
				did := due.ID
				_ = pub.Publish(ctx, domain.Event{
					TenantID:   domain.Ptr(due.TenantID),
					PropertyID: due.PropertyID,
					EventType:  domain.EvtOverpaymentCredited,
					DueID:      &did,
					OccurredAt: at,
					Payload:    overpayPayload,
				})
			}
		} else {
			due.Amount = dueRemainingBeforeOrig - in.CorrectedAmount
			due.Status = domain.DueStatusPartial
			due.PaidAt = nil
			if oldExcess > 0 {
				if err := addTenantCredit(ctx, tenants, due.TenantID, -oldExcess); err != nil {
					return fmt.Errorf("reclaim overpayment credit: %w", err)
				}
			}
		}
		if err := dues.Update(ctx, due); err != nil {
			return fmt.Errorf("update due: %w", err)
		}

		// 4. Record audit correction entry
		corr := &domain.FinancialCorrection{
			PropertyID:         due.PropertyID,
			OriginalPaymentID:  orig.ID,
			ReversalPaymentID:  &reversal.ID,
			CorrectedPaymentID: &corrected.ID,
			Reason:             in.Reason,
			CorrectedBy:        in.CorrectedBy,
			OccurredAt:         at,
		}
		if recorder, ok := payments.(interface {
			RecordCorrection(ctx context.Context, c *domain.FinancialCorrection) error
		}); ok {
			if err := recorder.RecordCorrection(ctx, corr); err != nil {
				return fmt.Errorf("record financial correction: %w", err)
			}
		}
		correction = corr
		return nil
	})
	return correction, err
}

// GatewaySettle records a payment-gateway capture (Cashfree webhook/poll).
// When dedupKey is provided (e.g. "cashfree:pg:<cf_payment_id>"), deduplication is keyed on
// dedupKey/cf_payment_id and bankRef is stored in BankReference (never UPITxnID).
// Legacy callers without dedupKey retain UPITxnID-based idempotency.
func (s *Service) GatewaySettle(ctx context.Context, dueID uuid.UUID, amountPaise int64, txnID string, dedupKey ...string) (*domain.Payment, error) {
	if amountPaise <= 0 {
		return nil, ErrInvalidAmount
	}
	var dedup string
	if len(dedupKey) > 0 {
		dedup = dedupKey[0]
	}
	if dedup == "" {
		if strings.TrimSpace(txnID) == "" {
			return nil, ErrEmptyTxnID
		}
		if existing, err := s.payments.GetByUPITxnID(ctx, txnID); err == nil && existing != nil {
			return existing, nil
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	return s.settleMatched(ctx, dueID, amountPaise, domain.MatchedByCashfree, &txnID, nil, nil, dedup)
}

// MarkCashPaid records a full cash settlement of the remaining due amount.
// D2 LOCKED: amount MUST equal due.Amount (current remaining). No cash partials.
func (s *Service) MarkCashPaid(ctx context.Context, dueID uuid.UUID, amountPaise int64, recordedBy uuid.UUID, note string) (*domain.Payment, error) {
	propID, ok := requestscope.PropertyIDFromContext(ctx)
	if !ok || propID == uuid.Nil {
		return nil, ErrPropertyMismatch
	}
	if amountPaise <= 0 {
		return nil, ErrInvalidAmount
	}
	var notePtr *string
	if note != "" {
		notePtr = &note
	}

	var out *domain.Payment
	err := s.runInTx(ctx, func(dues DueRepository, payments PaymentRepository, tenants TenantRepository, pub events.Publisher) error {
		due, err := lockTenantThenDue(ctx, dues, tenants, dueID)
		if err != nil {
			return err
		}
		if ctxPropID, ok := requestscope.PropertyIDFromContext(ctx); ok && ctxPropID != uuid.Nil && due.PropertyID != ctxPropID {
			return ErrPropertyMismatch
		}
		if due.PropertyID != propID {
			return ErrPropertyMismatch
		}
		if due.Status != domain.DueStatusPending && due.Status != domain.DueStatusPartial {
			return ErrDueNotOpen
		}
		if amountPaise != due.Amount {
			return ErrCashPartialNotAllowed
		}

		at := s.now()
		credit := due.ApplyPayment(amountPaise, at)
		if err := dues.Update(ctx, due); err != nil {
			return err
		}

		p := &domain.Payment{
			PropertyID: &due.PropertyID,
			DueID:      due.ID,
			TenantID:   due.TenantID,
			Amount:     amountPaise,
			MatchedBy:  domain.MatchedByCash,
			RecordedBy: &recordedBy,
			MatchedAt:  at,
			RawNote:    notePtr,
		}
		if err := payments.Create(ctx, p); err != nil {
			return err
		}
		if credit > 0 {
			if err := addTenantCredit(ctx, tenants, due.TenantID, credit); err != nil {
				return err
			}
		}

		cashPayload, _ := json.Marshal(domain.CashPaymentRecordedPayload{
			DueID:       due.ID.String(),
			DueCode:     due.DueCode,
			AmountPaise: amountPaise,
			RecordedBy:  recordedBy.String(),
			Note:        note,
		})
		did := due.ID
		if err := pub.Publish(ctx, domain.Event{
			TenantID:   domain.Ptr(due.TenantID),
			PropertyID: due.PropertyID,
			EventType:  domain.EvtCashPaymentRecorded,
			DueID:      &did,
			OccurredAt: at,
			Payload:    cashPayload,
		}); err != nil {
			return err
		}
		if due.Status == domain.DueStatusPaid {
			if err := publishDuePaid(ctx, pub, due, at, string(domain.MatchedByCash)); err != nil {
				return err
			}
		}
		out = p
		return nil
	})
	if err == nil {
		if tx, inTx := postgres.TxFromContext(ctx); inTx {
			pCopy := out
			postgres.AddPostCommit(ctx, tx, func() {
				s.fireSettle(postgres.DetachedPostCommitContext(ctx), pCopy, dueID)
			})
		} else {
			s.fireSettle(ctx, out, dueID)
		}
	}
	return out, err
}

// SettleDeposit records a deposit refund decision (owner moves money manually).
func (s *Service) SettleDeposit(ctx context.Context, tenantID uuid.UUID, refundedPaise int64, reason string) error {
	propID, ok := requestscope.PropertyIDFromContext(ctx)
	if !ok || propID == uuid.Nil {
		return ErrPropertyMismatch
	}
	tenant, err := s.tenants.GetByID(ctx, tenantID)
	if err != nil {
		return err
	}
	if tenant.PropertyID != propID {
		return ErrPropertyMismatch
	}
	deposit, err := s.findDepositDue(ctx, tenantID)
	if err != nil {
		return err
	}
	if deposit.PropertyID != propID {
		return ErrPropertyMismatch
	}
	if refundedPaise < 0 || refundedPaise > int64(deposit.OriginalAmount) {
		return fmt.Errorf("%w: requested %d > deposit %d", postgres.ErrInvalidRefundAmount, refundedPaise, deposit.OriginalAmount)
	}
	at := s.now()
	noticeDays, policyMet := billing.NoticeCompliance(tenant, at)

	if s.depositSettler != nil {
		deductionsPaise := int64(deposit.OriginalAmount) - refundedPaise
		if deductionsPaise < 0 {
			deductionsPaise = 0
		}
		refundMode := ""
		if refundedPaise > 0 {
			refundMode = "bank"
		}
		idempotencyKey := fmt.Sprintf("deposit-settle:%s:%s", deposit.ID, tenantID)
		params := postgres.SettleDepositParams{
			PropertyID:      tenant.PropertyID,
			TenantID:        tenantID,
			DepositDueID:    deposit.ID,
			RefundedPaise:   refundedPaise,
			DeductionsPaise: deductionsPaise,
			RefundMode:      refundMode,
			NoticeDaysGiven: noticeDays,
			PolicyMet:       policyMet,
			IdempotencyKey:  idempotencyKey,
			Reason:          reason,
			SettledAt:       at,
		}
		// F-P1-13: SettleDepositAtomic atomically persists deposit_settlements,
		// ledger_outbox_events, and the EvtDepositSettled domain event in ONE DB tx.
		_, err := s.depositSettler.SettleDepositAtomic(ctx, params)
		return err
	}

	payload, _ := json.Marshal(domain.DepositSettledPayload{
		DepositDueID:    deposit.ID.String(),
		OriginalPaise:   int64(deposit.OriginalAmount),
		RefundedPaise:   refundedPaise,
		NoticeDaysGiven: noticeDays,
		PolicyMet:       policyMet,
		Reason:          reason,
	})
	did := deposit.ID
	return s.pub.Publish(ctx, domain.Event{
		TenantID:   domain.Ptr(tenant.ID),
		PropertyID: tenant.PropertyID,
		EventType:  domain.EvtDepositSettled,
		DueID:      &did,
		OccurredAt: at,
		Payload:    payload,
	})
}

func providerForMatchedBy(m domain.MatchedBy) string {
	switch m {
	case domain.MatchedByCash:
		return "cash"
	case domain.MatchedByManual:
		return "manual"
	case domain.MatchedByDueCode, domain.MatchedByAmountDateWindow:
		return "bank"
	case domain.MatchedByCashfree:
		return "cashfree"
	default:
		return ""
	}
}

func (s *Service) settleMatched(
	ctx context.Context,
	dueID uuid.UUID,
	amountPaise int64,
	matchedBy domain.MatchedBy,
	txnID *string,
	recordedBy *uuid.UUID,
	rawNote *string,
	dedupKey ...string,
) (*domain.Payment, error) {
	var dedup string
	if len(dedupKey) > 0 {
		dedup = dedupKey[0]
	}
	var out *domain.Payment
	var isReplay bool
	err := s.runInTx(ctx, func(dues DueRepository, payments PaymentRepository, tenants TenantRepository, pub events.Publisher) error {
		if dedup != "" {
			if recorder, ok := payments.(interface {
				RecordWebhookEvent(ctx context.Context, dedupKey, provider, eventType string) (bool, error)
			}); ok {
				firstSeen, err := recorder.RecordWebhookEvent(ctx, dedup, "cashfree", "PAYMENT_SUCCESS_WEBHOOK")
				if err != nil {
					return err
				}
				if !firstSeen {
					isReplay = true
					if matchedBy == domain.MatchedByCashfree && strings.HasPrefix(dedup, "cashfree:pg:") {
						cfID := strings.TrimPrefix(dedup, "cashfree:pg:")
						if idx := strings.Index(cfID, ":due:"); idx >= 0 {
							cfID = cfID[:idx]
						}
						if cfGetter, ok := payments.(interface {
							GetByCFPaymentID(ctx context.Context, cfID string) (*domain.Payment, error)
						}); ok && cfID != "" {
							if existing, gErr := cfGetter.GetByCFPaymentID(ctx, cfID); gErr == nil && existing != nil {
								out = existing
							}
						}
					}
					return nil
				}
			}
		}
		due, err := lockTenantThenDue(ctx, dues, tenants, dueID)
		if err != nil {
			return err
		}
		if ctxPropID, ok := requestscope.PropertyIDFromContext(ctx); ok && ctxPropID != uuid.Nil && due.PropertyID != ctxPropID {
			return ErrPropertyMismatch
		}
		if due.Status != domain.DueStatusPending && due.Status != domain.DueStatusPartial {
			// If money was captured by Cashfree gateway on an already closed due (race loser vs cash/UTR confirmation),
			// never drop the payment write. Persist payment and credit 100% of the amount to tenant credit balance.
			if matchedBy == domain.MatchedByCashfree {
				at := s.now()
				overpaymentNote := "overpayment: due already closed, converted to tenant credit"
				if rawNote != nil && *rawNote != "" {
					overpaymentNote = *rawNote + " (" + overpaymentNote + ")"
				}
				var upiTxnPtr, bankRefPtr, cfPayPtr *string
				if matchedBy == domain.MatchedByCashfree && dedup != "" {
					if txnID != nil && strings.TrimSpace(*txnID) != "" {
						v := strings.TrimSpace(*txnID)
						bankRefPtr = &v
					}
					if strings.HasPrefix(dedup, "cashfree:pg:") {
						cfID := strings.TrimPrefix(dedup, "cashfree:pg:")
						if idx := strings.Index(cfID, ":due:"); idx >= 0 {
							cfID = cfID[:idx]
						}
						if cfID != "" {
							cfPayPtr = &cfID
						}
					}
				} else {
					upiTxnPtr = txnID
				}
				p := &domain.Payment{
					PropertyID:    &due.PropertyID,
					DueID:         due.ID,
					TenantID:      due.TenantID,
					UPITxnID:      upiTxnPtr,
					BankReference: bankRefPtr,
					CFPaymentID:   cfPayPtr,
					Amount:        amountPaise,
					MatchedBy:     matchedBy,
					Provider:      providerForMatchedBy(matchedBy),
					RecordedBy:    recordedBy,
					MatchedAt:     at,
					RawNote:       &overpaymentNote,
				}
				if err := payments.Create(ctx, p); err != nil {
					return err
				}
				if err := addTenantCredit(ctx, tenants, due.TenantID, amountPaise); err != nil {
					return err
				}
				overpayPayload, _ := json.Marshal(domain.OverpaymentCreditedPayload{
					DueID:       due.ID.String(),
					PaymentID:   p.ID.String(),
					TenantID:    due.TenantID.String(),
					AmountPaise: amountPaise,
					MatchedBy:   string(matchedBy),
					Reason:      "due_already_closed",
				})
				did := due.ID
				if err := pub.Publish(ctx, domain.Event{
					TenantID:   domain.Ptr(due.TenantID),
					PropertyID: due.PropertyID,
					EventType:  domain.EvtOverpaymentCredited,
					DueID:      &did,
					OccurredAt: at,
					Payload:    overpayPayload,
				}); err != nil {
					return err
				}
				out = p
				return nil
			}
			return ErrDueNotOpen
		}
		at := s.now()
		credit := due.ApplyPayment(amountPaise, at)
		if err := dues.Update(ctx, due); err != nil {
			return err
		}

		var upiTxnPtr, bankRefPtr, cfPayPtr *string
		if matchedBy == domain.MatchedByCashfree && dedup != "" {
			if txnID != nil && strings.TrimSpace(*txnID) != "" {
				v := strings.TrimSpace(*txnID)
				bankRefPtr = &v
			}
			if strings.HasPrefix(dedup, "cashfree:pg:") {
				cfID := strings.TrimPrefix(dedup, "cashfree:pg:")
				if idx := strings.Index(cfID, ":due:"); idx >= 0 {
					cfID = cfID[:idx]
				}
				if cfID != "" {
					cfPayPtr = &cfID
				}
			}
		} else {
			upiTxnPtr = txnID
		}
		p := &domain.Payment{
			PropertyID:    &due.PropertyID,
			DueID:         due.ID,
			TenantID:      due.TenantID,
			UPITxnID:      upiTxnPtr,
			BankReference: bankRefPtr,
			CFPaymentID:   cfPayPtr,
			Amount:        amountPaise,
			MatchedBy:     matchedBy,
			Provider:      providerForMatchedBy(matchedBy),
			RecordedBy:    recordedBy,
			MatchedAt:     at,
			RawNote:       rawNote,
		}
		if err := payments.Create(ctx, p); err != nil {
			return err
		}
		if credit > 0 {
			if err := addTenantCredit(ctx, tenants, due.TenantID, credit); err != nil {
				return err
			}
		}

		matchPayload, _ := json.Marshal(domain.PaymentMatchedPayload{
			DueID:       due.ID.String(),
			PaymentID:   p.ID.String(),
			MatchedBy:   string(matchedBy),
			AmountPaise: amountPaise,
		})
		did := due.ID
		if err := pub.Publish(ctx, domain.Event{
			TenantID:   domain.Ptr(due.TenantID),
			PropertyID: due.PropertyID,
			EventType:  domain.EvtPaymentMatched,
			DueID:      &did,
			OccurredAt: at,
			Payload:    matchPayload,
		}); err != nil {
			return err
		}
		if due.Status == domain.DueStatusPaid {
			if err := publishDuePaid(ctx, pub, due, at, string(matchedBy)); err != nil {
				return err
			}
		}
		out = p
		return nil
	})
	if err == nil {
		if isReplay {
			if out == nil && txnID != nil && *txnID != "" && !(matchedBy == domain.MatchedByCashfree && dedup != "") {
				out, _ = s.payments.GetByUPITxnID(ctx, *txnID)
			}
			return out, nil
		}
		if out == nil && txnID != nil && *txnID != "" {
			out, _ = s.payments.GetByUPITxnID(ctx, *txnID)
		}
		if tx, inTx := postgres.TxFromContext(ctx); inTx {
			pCopy := out
			postgres.AddPostCommit(ctx, tx, func() {
				s.fireSettle(postgres.DetachedPostCommitContext(ctx), pCopy, dueID)
			})
		} else {
			s.fireSettle(ctx, out, dueID)
		}
	}
	return out, err
}

func lockTenantForUpdate(ctx context.Context, tenants TenantRepository, tenantID uuid.UUID) error {
	if locker, ok := tenants.(interface {
		GetByIDForUpdate(context.Context, uuid.UUID) (*domain.Tenant, error)
	}); ok {
		_, err := locker.GetByIDForUpdate(ctx, tenantID)
		return err
	}
	return nil
}

// lockTenantThenDue acquires row locks in universal top-down order (tenants -> dues)
// to prevent AB-BA deadlocks with ClaimInitiatingIntent and SettleGatewayOrder.
func lockTenantThenDue(ctx context.Context, dues DueRepository, tenants TenantRepository, dueID uuid.UUID) (*domain.Due, error) {
	if tenants != nil {
		if pre, err := dues.GetByID(ctx, dueID); err == nil && pre != nil && pre.TenantID != uuid.Nil {
			if lockErr := lockTenantForUpdate(ctx, tenants, pre.TenantID); lockErr != nil {
				return nil, lockErr
			}
		}
	}
	return getDueForUpdate(ctx, dues, dueID)
}

func getDueForUpdate(ctx context.Context, dues DueRepository, id uuid.UUID) (*domain.Due, error) {
	if locker, ok := dues.(interface {
		GetByIDForUpdate(context.Context, uuid.UUID) (*domain.Due, error)
	}); ok {
		return locker.GetByIDForUpdate(ctx, id)
	}
	return dues.GetByID(ctx, id)
}

func addTenantCredit(ctx context.Context, tenants TenantRepository, tenantID uuid.UUID, creditPaise int64) error {
	if creditPaise == 0 {
		return nil
	}
	return tenants.AddCredit(ctx, tenantID, creditPaise)
}

func (s *Service) findDepositDue(ctx context.Context, tenantID uuid.UUID) (*domain.Due, error) {
	list, err := s.dues.ListByTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	var best *domain.Due
	for i := range list {
		d := &list[i]
		if d.Kind != domain.DueKindDeposit || d.Status != domain.DueStatusPaid {
			continue
		}
		if best == nil || d.CreatedAt.After(best.CreatedAt) {
			best = d
		}
	}
	if best == nil {
		return nil, ErrNoDepositDue
	}
	return best, nil
}

func (s *Service) publishMatchFailed(ctx context.Context, propertyID uuid.UUID, txnID string, amountPaise int64, note string, matchErr error) error {
	payload, _ := json.Marshal(map[string]any{
		"upi_txn_id":   txnID,
		"amount_paise": amountPaise,
		"note":         note,
		"error":        matchErr.Error(),
	})
	return s.pub.Publish(ctx, domain.Event{
		TenantID:   nil,
		PropertyID: propertyID,
		EventType:  domain.EvtPaymentMatchFailed,
		OccurredAt: s.now(),
		Payload:    payload,
	})
}

func publishDuePaid(ctx context.Context, pub events.Publisher, due *domain.Due, paidAt time.Time, matchedBy string) error {
	days := daysEarlyOrLate(due.DueDate, paidAt)
	evt := domain.EvtDuePaidOnTime
	if days > 0 {
		evt = domain.EvtDuePaidLate
	}
	payload, _ := json.Marshal(domain.DuePaidPayload{
		DueID:           due.ID.String(),
		DueCode:         due.DueCode,
		AmountPaise:     int64(due.OriginalAmount),
		PaidAt:          paidAt.UTC().Format(time.RFC3339),
		DaysEarlyOrLate: days,
		MatchedBy:       matchedBy,
	})
	did := due.ID
	return pub.Publish(ctx, domain.Event{
		TenantID:   domain.Ptr(due.TenantID),
		PropertyID: due.PropertyID,
		EventType:  evt,
		DueID:      &did,
		OccurredAt: paidAt,
		Payload:    payload,
	})
}

func daysEarlyOrLate(dueDate, paidAt time.Time) int {
	d := dateOnly(dueDate)
	p := dateOnly(paidAt)
	return int(p.Sub(d).Hours() / 24)
}
