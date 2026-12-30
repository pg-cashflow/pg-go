package finance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

// LedgerMirrorer defines the interface for double-entry mirror posting.
type LedgerMirrorer interface {
	MirrorDepartureSettlement(
		ctx context.Context,
		propertyID, departureID uuid.UUID,
		depositPaise, unusedRentReversal, damagesPaise, netRefundPaise, outstandingDuesNettedPaise, receivableBalancePaise int64,
		at time.Time,
	) error
	MirrorPaymentAllocations(
		ctx context.Context,
		propertyID uuid.UUID,
		p *domain.Payment,
		allocations []PaymentAllocationItem,
		unappliedPaise int64,
	) error
	MirrorUnappliedPayment(
		ctx context.Context,
		propertyID, paymentID uuid.UUID,
		amountPaise int64,
		at time.Time,
	) error
	MirrorDepositSettlement(
		ctx context.Context,
		propertyID, settlementID, tenantID, dueID uuid.UUID,
		originalDepositPaise, refundedPaise, deductionsPaise int64,
		refundMode string,
		at time.Time,
	) error
	MirrorRefund(
		ctx context.Context,
		propertyID, refundID uuid.UUID,
		amountPaise int64,
		isUnapplied bool,
		dueKind domain.DueKind,
		at time.Time,
	) error
	MirrorRefundAllocations(
		ctx context.Context,
		propertyID, refundID uuid.UUID,
		allocations []RefundAllocationItem,
		at time.Time,
	) error
	MirrorRewardRedeem(
		ctx context.Context,
		propertyID, tenantID, redemptionID uuid.UUID,
		points int,
		amountPaise int64,
	) error
	MirrorPaymentCorrection(
		ctx context.Context,
		propertyID, correctionID, originalPaymentID uuid.UUID,
		amountPaise int64,
		at time.Time,
	) error
	MirrorPayoutReversed(
		ctx context.Context,
		propertyID, payoutItemID uuid.UUID,
		amountPaise int64,
		at time.Time,
	) error
	MirrorPayoutSettled(
		ctx context.Context,
		propertyID, payoutItemID uuid.UUID,
		amountPaise int64,
		at time.Time,
	) error
	MirrorCashRefundDisbursed(
		ctx context.Context,
		propertyID, departureID uuid.UUID,
		amountPaise int64,
		at time.Time,
	) error
}

// LedgerOutboxWorker polls and processes pending ledger outbox events to ensure zero ledger desynchronization.
type LedgerOutboxWorker struct {
	pool             *pgxpool.Pool
	repo             *postgres.LedgerOutboxRepo
	mirrorer         LedgerMirrorer
	alerter          DeadLetterNotifier
	payoutDispatcher PayoutBatchDispatcher
}

func NewLedgerOutboxWorker(pool *pgxpool.Pool, repo *postgres.LedgerOutboxRepo, mirrorer LedgerMirrorer, alerter ...DeadLetterNotifier) *LedgerOutboxWorker {
	var a DeadLetterNotifier
	if len(alerter) > 0 {
		a = alerter[0]
	}
	return &LedgerOutboxWorker{
		pool:     pool,
		repo:     repo,
		mirrorer: mirrorer,
		alerter:  a,
	}
}

// SetPayoutDispatcher sets the dispatcher for payout_batch_transfer events.
func (w *LedgerOutboxWorker) SetPayoutDispatcher(d PayoutBatchDispatcher) {
	w.payoutDispatcher = d
}

// SetAlerter sets or replaces the dead-letter notifier for this worker.
func (w *LedgerOutboxWorker) SetAlerter(a DeadLetterNotifier) {
	w.alerter = a
}

// ProcessBatch processes a batch of eligible pending ledger outbox events.
func (w *LedgerOutboxWorker) ProcessBatch(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 50
	}
	includePayout := w.payoutDispatcher != nil
	ids, err := w.repo.FetchPendingCandidateIDs(ctx, limit, includePayout)
	if err != nil {
		return 0, fmt.Errorf("fetch pending candidate ids: %w", err)
	}

	processedCount := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			return processedCount, ctx.Err()
		}
		if err := w.ProcessSingleEvent(ctx, id); err != nil {
			slog.Error("failed processing ledger outbox event", "event_id", id, "err", err)
		} else {
			processedCount++
		}
	}
	return processedCount, nil
}

// ProcessSingleEvent processes a single event under a claim lease without holding an open database transaction during external dispatch.
func (w *LedgerOutboxWorker) ProcessSingleEvent(ctx context.Context, id int64) error {
	// Step 1: Claim event with a 60-second lease (atomic update, zero held transaction)
	evt, leaseToken, err := w.repo.ClaimEvent(ctx, id, 60*time.Second)
	if err != nil {
		return fmt.Errorf("claim outbox event: %w", err)
	}
	if evt == nil {
		return nil // Already processed or actively leased by another worker
	}

	if evt.EventType == "payout_batch_transfer" && w.payoutDispatcher == nil {
		// Worker is not configured with a payout dispatcher (e.g. dev/staging or worker separation).
		// Safely release the lease without burning retry attempts or triggering dead-letter alert emails.
		_ = w.repo.ReleaseLease(ctx, evt.ID, leaseToken)
		return nil
	}

	// Step 2: Dispatch external HTTP / ledger mirror without holding any database transaction or row lock
	dispatchErr := w.dispatch(ctx, evt)
	if dispatchErr == nil {
		if err := w.repo.FinalizeSuccess(ctx, evt.ID, leaseToken); err != nil {
			return fmt.Errorf("finalize outbox success: %w", err)
		}
		return nil
	}
	if errors.Is(dispatchErr, ErrPayoutBatchLeaseBusy) {
		// Another worker holds the batch dispatch lease; reschedule with a short jittered delay
		// without acknowledging success or consuming the retry budget.
		jitteredNextRetry := time.Now().UTC().Add(5*time.Second + time.Duration(evt.ID%5)*time.Second)
		if rErr := w.repo.RescheduleLease(ctx, evt.ID, leaseToken, jitteredNextRetry); rErr != nil {
			return fmt.Errorf("reschedule outbox lease on busy batch: %w", rErr)
		}
		return nil
	}

	// Step 3: Failure handling with exponential backoff and lease release
	newAttempts := evt.AttemptCount + 1
	isDeadLetter := newAttempts >= evt.MaxAttempts
	var nextRetry *time.Time
	if !isDeadLetter {
		backoffSec := math.Pow(2, float64(newAttempts))
		if backoffSec > 3600 {
			backoffSec = 3600
		}
		t := time.Now().UTC().Add(time.Duration(backoffSec) * time.Second)
		nextRetry = &t
	}

	if err := w.repo.FinalizeFailure(ctx, evt.ID, leaseToken, newAttempts, dispatchErr.Error(), nextRetry, isDeadLetter); err != nil {
		return fmt.Errorf("finalize outbox failure: %w", err)
	}

	if isDeadLetter {
		slog.Error("CRITICAL: ledger outbox event exceeded max attempts - financial books desynchronized",
			"event_id", evt.ID,
			"event_type", evt.EventType,
			"source_id", evt.SourceID,
			"property_id", evt.PropertyID,
			"attempts", newAttempts,
			"error", dispatchErr.Error(),
		)
		if w.alerter != nil {
			if alertErr := w.alerter.NotifyDeadLetter(ctx, evt, dispatchErr.Error()); alertErr != nil {
				slog.Error("failed to dispatch dead-letter alert", "event_id", evt.ID, "err", alertErr)
			}
		}
	}

	return dispatchErr
}

func (w *LedgerOutboxWorker) dispatch(ctx context.Context, evt *domain.LedgerOutboxEvent) error {
	// Always bind downstream pgapp_app repository transactions (e.g., FinanceRepo.InsertJournal)
	// strictly to the event's owning property (clearing any inherited parent scope when uuid.Nil)
	// so FORCE ROW LEVEL SECURITY never leaks cross-property context or rejects valid mirrors with 42501.
	ctx = requestscope.WithPropertyID(ctx, evt.PropertyID)
	switch evt.EventType {
	case "departure_settlement_mirror":
		var p domain.DepartureSettlementMirrorPayload
		if err := json.Unmarshal(evt.Payload, &p); err != nil {
			return fmt.Errorf("unmarshal departure settlement mirror payload: %w", err)
		}
		if w.mirrorer == nil {
			return fmt.Errorf("mirrorer not configured")
		}
		return w.mirrorer.MirrorDepartureSettlement(
			ctx,
			p.PropertyID,
			p.DepartureID,
			p.DepositAmountPaise,
			p.UnusedRentRefundPaise,
			p.TotalDeductions,
			p.NetRefundPaise,
			p.OutstandingDuesNettedPaise,
			p.ReceivableBalancePaise,
			p.OccurredAt,
		)
	case "payout_batch_transfer":
		if w.payoutDispatcher == nil {
			return fmt.Errorf("payout batch dispatcher not configured")
		}
		batchID, err := UnmarshalPayoutBatchPayload(evt.Payload)
		if err != nil {
			return fmt.Errorf("unmarshal payout batch transfer payload: %w", err)
		}
		pctx := ctx
		if evt.PropertyID != uuid.Nil {
			pctx = requestscope.WithPropertyID(ctx, evt.PropertyID)
		}
		return w.payoutDispatcher.DispatchBatch(pctx, batchID)
	case "payment_mirror":
		var p domain.PaymentMirrorPayload
		if err := json.Unmarshal(evt.Payload, &p); err != nil {
			return fmt.Errorf("unmarshal payment mirror payload: %w", err)
		}
		if w.mirrorer == nil {
			return fmt.Errorf("mirrorer not configured")
		}
		if p.IsUnapplied {
			return w.mirrorer.MirrorUnappliedPayment(ctx, p.PropertyID, p.PaymentID, p.AmountPaise, p.MatchedAt)
		}
		allocs := make([]PaymentAllocationItem, 0, len(p.Allocations))
		for _, a := range p.Allocations {
			allocs = append(allocs, PaymentAllocationItem{
				AmountPaise: a.AmountPaise,
				DueKind:     domain.DueKind(a.DueKind),
			})
		}
		paymentObj := &domain.Payment{
			ID:        p.PaymentID,
			Amount:    p.AmountPaise,
			MatchedBy: p.MatchedBy,
			MatchedAt: p.MatchedAt,
		}
		return w.mirrorer.MirrorPaymentAllocations(ctx, p.PropertyID, paymentObj, allocs, p.UnappliedPaise)
	case "deposit_settlement_mirror":
		var p domain.DepositSettlementMirrorPayload
		if err := json.Unmarshal(evt.Payload, &p); err != nil {
			return fmt.Errorf("unmarshal deposit settlement mirror payload: %w", err)
		}
		if w.mirrorer == nil {
			return fmt.Errorf("mirrorer not configured")
		}
		return w.mirrorer.MirrorDepositSettlement(
			ctx,
			p.PropertyID,
			p.SettlementID,
			p.TenantID,
			p.DepositDueID,
			p.OriginalDepositPaise,
			p.RefundedPaise,
			p.DeductionsPaise,
			p.RefundMode,
			p.OccurredAt,
		)
	case "refund_mirror":
		var p domain.RefundMirrorPayload
		if err := json.Unmarshal(evt.Payload, &p); err != nil {
			return fmt.Errorf("unmarshal refund mirror payload: %w", err)
		}
		if w.mirrorer == nil {
			return fmt.Errorf("mirrorer not configured")
		}
		if p.IsUnapplied {
			return w.mirrorer.MirrorRefund(ctx, p.PropertyID, p.RefundID, p.AmountPaise, true, domain.DueKind(p.DueKind), p.OccurredAt)
		}
		items := make([]RefundAllocationItem, 0, len(p.Allocations))
		for _, a := range p.Allocations {
			items = append(items, RefundAllocationItem{
				AmountPaise: a.AmountPaise,
				DueKind:     domain.DueKind(a.DueKind),
			})
		}
		return w.mirrorer.MirrorRefundAllocations(ctx, p.PropertyID, p.RefundID, items, p.OccurredAt)
	case "reward_redeem_mirror":
		var p domain.RewardRedeemMirrorPayload
		if err := json.Unmarshal(evt.Payload, &p); err != nil {
			return fmt.Errorf("unmarshal reward redeem mirror payload: %w", err)
		}
		if w.mirrorer == nil {
			return fmt.Errorf("mirrorer not configured")
		}
		return w.mirrorer.MirrorRewardRedeem(ctx, p.PropertyID, p.TenantID, p.RedemptionID, p.PointsSpent, p.AmountPaise)
	case "correction_mirror":
		var p domain.CorrectionMirrorPayload
		if err := json.Unmarshal(evt.Payload, &p); err != nil {
			return fmt.Errorf("unmarshal correction mirror payload: %w", err)
		}
		if w.mirrorer == nil {
			return fmt.Errorf("mirrorer not configured")
		}
		if detailed, ok := w.mirrorer.(interface {
			MirrorPaymentCorrectionDetailed(
				ctx context.Context,
				propertyID, correctionID, originalPaymentID uuid.UUID,
				amountPaise int64,
				matchedBy domain.MatchedBy,
				allocations []PaymentAllocationItem,
				isUnapplied bool,
				at time.Time,
			) error
		}); ok && (p.MatchedBy != "" || len(p.Allocations) > 0 || p.IsUnapplied) {
			allocs := make([]PaymentAllocationItem, 0, len(p.Allocations))
			for _, a := range p.Allocations {
				allocs = append(allocs, PaymentAllocationItem{
					AmountPaise: a.AmountPaise,
					DueKind:     domain.DueKind(a.DueKind),
				})
			}
			return detailed.MirrorPaymentCorrectionDetailed(
				ctx, p.PropertyID, p.CorrectionID, p.OriginalPaymentID,
				p.AmountPaise, domain.MatchedBy(p.MatchedBy), allocs, p.IsUnapplied, p.OccurredAt,
			)
		}
		return w.mirrorer.MirrorPaymentCorrection(ctx, p.PropertyID, p.CorrectionID, p.OriginalPaymentID, p.AmountPaise, p.OccurredAt)
	case domain.LedgerOutboxPayoutReversal:
		var p domain.PayoutReversalMirrorPayload
		if err := json.Unmarshal(evt.Payload, &p); err != nil {
			return fmt.Errorf("unmarshal payout reversal mirror payload: %w", err)
		}
		if w.mirrorer == nil {
			return fmt.Errorf("mirrorer not configured")
		}
		if w.pool != nil {
			var exists bool
			err := w.pool.QueryRow(ctx, `
				SELECT EXISTS(
					SELECT 1 FROM financial_journal_entries 
					WHERE source_type = 'payout_settlement' AND source_id = $1
				)`, p.PayoutItemID).Scan(&exists)
			if err != nil {
				return fmt.Errorf("check payout settlement prerequisite: %w", err)
			}
			if !exists {
				return fmt.Errorf("settlement journal prerequisite not found for payout item %s", p.PayoutItemID)
			}
		}
		return w.mirrorer.MirrorPayoutReversed(ctx, p.PropertyID, p.PayoutItemID, p.AmountPaise, p.OccurredAt)
	case domain.LedgerOutboxPayoutSettlement:
		var p domain.PayoutSettlementMirrorPayload
		if err := json.Unmarshal(evt.Payload, &p); err != nil {
			return fmt.Errorf("unmarshal payout settlement mirror payload: %w", err)
		}
		if w.mirrorer == nil {
			return fmt.Errorf("mirrorer not configured")
		}
		return w.mirrorer.MirrorPayoutSettled(ctx, p.PropertyID, p.PayoutItemID, p.AmountPaise, p.OccurredAt)
	case domain.LedgerOutboxCashRefundDisbursed:
		var p domain.CashRefundDisbursedMirrorPayload
		if err := json.Unmarshal(evt.Payload, &p); err != nil {
			return fmt.Errorf("unmarshal cash refund disbursed payload: %w", err)
		}
		if w.mirrorer == nil {
			return fmt.Errorf("mirrorer not configured")
		}
		return w.mirrorer.MirrorCashRefundDisbursed(ctx, p.PropertyID, p.DepartureID, p.AmountPaise, p.OccurredAt)
	default:
		return fmt.Errorf("unrecognized ledger outbox event type '%s'", evt.EventType)
	}
}
