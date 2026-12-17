package finance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type SettlementStore interface {
	UpsertSettlement(ctx context.Context, s *domain.GatewaySettlement) error
	GetSettlement(ctx context.Context, id uuid.UUID) (*domain.GatewaySettlement, error)
	GetSettlementByCFID(ctx context.Context, cfSettlementID string, orderID string, cfPaymentID string) (*domain.GatewaySettlement, error)
	ListSettlements(ctx context.Context, propertyID *uuid.UUID, filter domain.SettlementFilter) ([]*domain.GatewaySettlement, int, error)
	ResolveDiscrepancy(ctx context.Context, id uuid.UUID, resolvedBy uuid.UUID, notes string) error
}

type IntentLookupStore interface {
	GetByOrderID(ctx context.Context, orderID string) (*domain.PaymentIntent, error)
}

type DueLookupStore interface {
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Due, error)
}

type PaymentLookupStore interface {
	GetByCFPaymentID(ctx context.Context, cfID string) (*domain.Payment, error)
}

type OrderSettlementFetcher interface {
	GetOrderSettlements(ctx context.Context, orderID string) ([]cashfree.OrderSettlementRecord, error)
}

type PendingOrderSettlementLister interface {
	ListUnsettledPaidOrderIDs(ctx context.Context, limit int) ([]string, error)
}

type SettlementReconciler struct {
	Store        SettlementStore
	Intents      IntentLookupStore
	Dues         DueLookupStore
	Payments     PaymentLookupStore
	Finance      *Service
	OrderFetcher OrderSettlementFetcher
	Now          func() time.Time
}

func NewSettlementReconciler(
	store SettlementStore,
	intents IntentLookupStore,
	dues DueLookupStore,
	payments PaymentLookupStore,
	financeSvc *Service,
) *SettlementReconciler {
	return &SettlementReconciler{
		Store:    store,
		Intents:  intents,
		Dues:     dues,
		Payments: payments,
		Finance:  financeSvc,
		Now:      func() time.Time { return time.Now().UTC() },
	}
}

// ReconcileOrderSettlement processes an individual order settlement record from Cashfree.
func (r *SettlementReconciler) ReconcileOrderSettlement(
	ctx context.Context,
	rec cashfree.OrderSettlementRecord,
	source domain.IngestionSource,
) (*domain.GatewaySettlement, error) {
	if r.Store == nil {
		return nil, errors.New("finance: settlement store not configured")
	}

	rawPayload := rec.RawPayload
	if len(rawPayload) == 0 {
		b, _ := json.Marshal(rec)
		rawPayload = b
	}

	stlm := &domain.GatewaySettlement{
		CFSettlementID:     rec.CFSettlementID,
		OrderID:            &rec.OrderID,
		IngestionSource:    source,
		UTR:                rec.UTR,
		Currency:           "INR",
		GrossAmountPaise:   rec.GrossAmountPaise,
		ServiceChargePaise: rec.ServiceChargePaise,
		ServiceTaxPaise:    rec.ServiceTaxPaise,
		AdjustmentPaise:    rec.AdjustmentPaise,
		NetAmountPaise:     rec.NetAmountPaise,
		SettlementStatus:   rec.Status,
		RawPayload:         rawPayload,
	}
	if rec.CFPaymentID != "" {
		stlm.CFPaymentID = &rec.CFPaymentID
	}
	if !rec.TransferTime.IsZero() {
		stlm.TransferTime = &rec.TransferTime
	}

	// 1. Assert Conservation Invariant: Gross == Net + Fee + Tax + Adj
	expectedGross := rec.NetAmountPaise + rec.ServiceChargePaise + rec.ServiceTaxPaise + rec.AdjustmentPaise
	if rec.GrossAmountPaise != expectedGross {
		reason := fmt.Sprintf("arithmetic imbalance: gross %d != net %d + fee %d + tax %d + adj %d",
			rec.GrossAmountPaise, rec.NetAmountPaise, rec.ServiceChargePaise, rec.ServiceTaxPaise, rec.AdjustmentPaise)
		stlm.ReconciliationStatus = domain.ReconDiscrepancy
		stlm.DiscrepancyReason = &reason
		if err := r.Store.UpsertSettlement(ctx, stlm); err != nil {
			return nil, fmt.Errorf("upsert discrepancy settlement: %w", err)
		}
		return stlm, nil
	}

	// 2. Lookup Payment Intent
	var intent *domain.PaymentIntent
	if rec.OrderID != "" && r.Intents != nil {
		var err error
		intent, err = r.Intents.GetByOrderID(ctx, rec.OrderID)
		if err != nil {
			return nil, fmt.Errorf("lookup payment intent: %w", err)
		}
	}

	if intent == nil {
		reason := fmt.Sprintf("payment intent not found for order_id %q", rec.OrderID)
		stlm.ReconciliationStatus = domain.ReconUnmatched
		stlm.DiscrepancyReason = &reason
		if err := r.Store.UpsertSettlement(ctx, stlm); err != nil {
			return nil, fmt.Errorf("upsert unmatched settlement: %w", err)
		}
		return stlm, nil
	}

	stlm.PaymentIntentID = &intent.ID

	// Resolve Property ID from intent.PropertyID and cross-check single-due property consistency.
	propertyID := intent.PropertyID
	if r.Dues != nil && intent.DueID != uuid.Nil {
		due, err := r.Dues.GetByID(ctx, intent.DueID)
		if err != nil {
			return nil, fmt.Errorf("lookup due: %w", err)
		}
		if due == nil {
			reason := fmt.Sprintf("linked due %s not found for intent %s", intent.DueID, intent.ID)
			stlm.ReconciliationStatus = domain.ReconDiscrepancy
			stlm.DiscrepancyReason = &reason
			if err := r.Store.UpsertSettlement(ctx, stlm); err != nil {
				return nil, fmt.Errorf("upsert missing due discrepancy settlement: %w", err)
			}
			return stlm, nil
		}
		if propertyID == uuid.Nil || due.PropertyID != propertyID {
			reason := fmt.Sprintf("property mismatch: intent property %s != due property %s", propertyID, due.PropertyID)
			stlm.ReconciliationStatus = domain.ReconDiscrepancy
			stlm.DiscrepancyReason = &reason
			if err := r.Store.UpsertSettlement(ctx, stlm); err != nil {
				return nil, fmt.Errorf("upsert property mismatch discrepancy settlement: %w", err)
			}
			return stlm, nil
		}
	}
	if propertyID == uuid.Nil {
		reason := fmt.Sprintf("missing property_id on payment intent %s", intent.ID)
		stlm.ReconciliationStatus = domain.ReconDiscrepancy
		stlm.DiscrepancyReason = &reason
		if err := r.Store.UpsertSettlement(ctx, stlm); err != nil {
			return nil, fmt.Errorf("upsert missing property discrepancy settlement: %w", err)
		}
		return stlm, nil
	}
	stlm.PropertyID = &propertyID

	// 3. Assert Intent Amount Equality
	if rec.GrossAmountPaise != int64(intent.AmountPaise) {
		reason := fmt.Sprintf("intent amount mismatch: settlement gross %d != intent %d",
			rec.GrossAmountPaise, intent.AmountPaise)
		stlm.ReconciliationStatus = domain.ReconDiscrepancy
		stlm.DiscrepancyReason = &reason
		if err := r.Store.UpsertSettlement(ctx, stlm); err != nil {
			return nil, fmt.Errorf("upsert discrepancy settlement: %w", err)
		}
		return stlm, nil
	}

	// 4. Lookup associated internal payment record
	if rec.CFPaymentID != "" && r.Payments != nil {
		p, err := r.Payments.GetByCFPaymentID(ctx, rec.CFPaymentID)
		if err != nil {
			return nil, fmt.Errorf("lookup payment: %w", err)
		}
		if p != nil {
			stlm.PaymentID = &p.ID
		}
	}

	// 5. Post to Double-Entry Ledger via pure ProcessSettlement (fail closed if finance is unconfigured)
	if r.Finance == nil {
		reason := "finance service not configured"
		stlm.ReconciliationStatus = domain.ReconDiscrepancy
		stlm.DiscrepancyReason = &reason
		if upErr := r.Store.UpsertSettlement(ctx, stlm); upErr != nil {
			return nil, fmt.Errorf("upsert missing finance discrepancy settlement: %w", upErr)
		}
		return stlm, nil
	}
	financeRec := SettlementRecord{
		SettlementID:     rec.CFSettlementID,
		OrderID:          rec.OrderID,
		TransferUTR:      rec.UTR,
		TransferTime:     rec.TransferTime,
		GrossAmountPaise: rec.GrossAmountPaise,
		NetAmountPaise:   rec.NetAmountPaise,
		ServiceFeePaise:  rec.ServiceChargePaise,
		ServiceTaxPaise:  rec.ServiceTaxPaise,
		AdjustmentPaise:  rec.AdjustmentPaise,
	}
	if err := r.Finance.ProcessSettlement(ctx, propertyID, financeRec); err != nil && !errors.Is(err, ErrDuplicateSettlement) {
		reason := fmt.Sprintf("ledger posting error: %v", err)
		stlm.ReconciliationStatus = domain.ReconDiscrepancy
		stlm.DiscrepancyReason = &reason
		if upErr := r.Store.UpsertSettlement(ctx, stlm); upErr != nil {
			return nil, fmt.Errorf("upsert ledger discrepancy settlement: %w", upErr)
		}
		return stlm, nil
	}

	// Deterministic primary journal entry UUID (line 0: settlement_bank_dr)
	entryID := SettlementJournalEntryID(rec.CFSettlementID, rec.OrderID)
	stlm.JournalEntryID = &entryID

	stlm.ReconciliationStatus = domain.ReconMatched
	stlm.DiscrepancyReason = nil
	if err := r.Store.UpsertSettlement(ctx, stlm); err != nil {
		return nil, fmt.Errorf("upsert reconciled settlement: %w", err)
	}

	return stlm, nil
}

// ReconcileWebhookSettlement processes an aggregate batch settlement from a webhook.
func (r *SettlementReconciler) ReconcileWebhookSettlement(
	ctx context.Context,
	rec *cashfree.SettlementWebhookRecord,
) (*domain.GatewaySettlement, error) {
	if r.Store == nil || rec == nil {
		return nil, errors.New("finance: invalid webhook reconciliation call")
	}

	stlm := &domain.GatewaySettlement{
		CFSettlementID:        rec.CFSettlementID,
		IngestionSource:       domain.IngestionWebhook,
		UTR:                   rec.UTR,
		Currency:              "INR",
		GrossAmountPaise:      rec.GrossAmountPaise,
		ServiceChargePaise:    rec.ServiceChargePaise,
		ServiceTaxPaise:       rec.ServiceTaxPaise,
		AdjustmentPaise:       rec.AdjustmentPaise,
		NetAmountPaise:        rec.NetAmountPaise,
		SettlementStatus:      rec.Status,
		SettledOn:             rec.SettledOn,
		SettlementInitiatedOn: rec.SettlementInitiatedOn,
		RawPayload:            rec.RawPayload,
	}

	// 1. Assert Conservation Invariant: Gross == Net + Fee + Tax + Adj
	expectedGross := rec.NetAmountPaise + rec.ServiceChargePaise + rec.ServiceTaxPaise + rec.AdjustmentPaise
	if rec.GrossAmountPaise != expectedGross {
		reason := fmt.Sprintf("arithmetic imbalance: gross %d != net %d + fee %d + tax %d + adj %d",
			rec.GrossAmountPaise, rec.NetAmountPaise, rec.ServiceChargePaise, rec.ServiceTaxPaise, rec.AdjustmentPaise)
		stlm.ReconciliationStatus = domain.ReconDiscrepancy
		stlm.DiscrepancyReason = &reason
		if err := r.Store.UpsertSettlement(ctx, stlm); err != nil {
			return nil, fmt.Errorf("upsert discrepancy settlement: %w", err)
		}
		return stlm, nil
	}

	stlm.ReconciliationStatus = domain.ReconMatched
	if err := r.Store.UpsertSettlement(ctx, stlm); err != nil {
		return nil, fmt.Errorf("upsert batch settlement: %w", err)
	}

	return stlm, nil
}

// OrderSettlementRetryStore persists durable exponential backoff state for unsettled paid orders.
type OrderSettlementRetryStore interface {
	RecordOrderSettlementAttempt(ctx context.Context, orderID string, errCode string, manualReview bool) (int, error)
}

// SyncPendingOrderSettlements fetches order-level settlement records from Cashfree for paid
// payment_intents that have not yet been posted to the general ledger and reconciles each one.
func (r *SettlementReconciler) SyncPendingOrderSettlements(
	ctx context.Context,
	source domain.IngestionSource,
	limit int,
) (int, error) {
	if r == nil || r.Store == nil || r.OrderFetcher == nil {
		return 0, nil
	}
	lister, ok := r.Store.(PendingOrderSettlementLister)
	if !ok || lister == nil {
		return 0, nil
	}
	retryStore, _ := r.Store.(OrderSettlementRetryStore)
	if limit <= 0 {
		limit = 50
	}
	orderIDs, err := lister.ListUnsettledPaidOrderIDs(ctx, limit)
	if err != nil {
		return 0, fmt.Errorf("list unsettled paid order ids: %w", err)
	}
	var synced int
	var firstErr error
	recordErr := func(e error) {
		if e != nil && firstErr == nil {
			firstErr = e
		}
	}
	scheduleRetry := func(orderID, errCode string, manualReview bool) {
		if retryStore == nil {
			return
		}
		if _, rErr := retryStore.RecordOrderSettlementAttempt(ctx, orderID, errCode, manualReview); rErr != nil {
			recordErr(fmt.Errorf("record settlement retry for %s: %w", orderID, rErr))
		}
	}

	for _, orderID := range orderIDs {
		recs, fetchErr := r.OrderFetcher.GetOrderSettlements(ctx, orderID)
		if fetchErr != nil {
			if errors.Is(fetchErr, cashfree.ErrSettlementNotFound) {
				scheduleRetry(orderID, "settlement_not_found", false)
				continue
			}
			scheduleRetry(orderID, "provider_fetch_error", false)
			recordErr(fmt.Errorf("fetch order settlements for %s: %w", orderID, fetchErr))
			continue
		}
		if len(recs) == 0 {
			scheduleRetry(orderID, "empty_settlement_response", false)
			continue
		}
		for _, rec := range recs {
			stlm, recErr := r.ReconcileOrderSettlement(ctx, rec, source)
			if recErr != nil {
				scheduleRetry(orderID, "reconciliation_db_error", false)
				recordErr(recErr)
				continue
			}
			if stlm != nil && (stlm.ReconciliationStatus == domain.ReconDiscrepancy || stlm.ReconciliationStatus == domain.ReconUnmatched) {
				scheduleRetry(orderID, "discrepancy_manual_review", true)
				continue
			}
			synced++
		}
	}
	return synced, firstErr
}
