package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
)

const (
	CashfreePollStale       = 10 * time.Minute
	CashfreeRefundPollStale = 2 * time.Minute
	// CashfreeRefundStuckAfter is the age after which a non-terminal refund is logged as a CRITICAL alert.
	CashfreeRefundStuckAfter      = 72 * time.Hour
	CashfreePollLockName          = "cashfree_poll"
	MissingRefundRefIncidentKey   = "refund_missing_reference:global"
	MissingRefundRefAlertCooldown = 6 * time.Hour
)

type IntentStaleLister interface {
	ListStaleCreated(ctx context.Context, olderThan time.Time) ([]domain.PaymentIntent, error)
	MarkPaid(ctx context.Context, id uuid.UUID, cfPaymentID string) error
	Touch(ctx context.Context, id uuid.UUID) error
}

type DueByID interface {
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Due, error)
}

type CashfreeFetcher interface {
	FetchSuccessfulPayment(ctx context.Context, orderID string) (cfPaymentID, bankRef string, amountPaise int64, ok bool, err error)
}

type GatewaySettler interface {
	GatewaySettle(ctx context.Context, dueID uuid.UUID, amountPaise int64, txnID string, dedupKey ...string) (*domain.Payment, error)
}

type OrderGatewaySettler interface {
	SettleGatewayOrder(
		ctx context.Context,
		orderID string,
		cfPaymentID string,
		txnID string,
		amountPaise int64,
		paymentCurrency string,
		intent *domain.PaymentIntent,
		rawPayload []byte,
	) (payment.SettlementOutcome, error)
}

type RefundStaleRepo interface {
	ListStaleNonTerminalRefunds(ctx context.Context, olderThan time.Time) ([]domain.GatewayRefund, error)
	CreateOrUpdateRefund(ctx context.Context, ref *domain.GatewayRefund) error
}

type RefundReconciler interface {
	ReconcileRefundTransition(ctx context.Context, ref *domain.GatewayRefund, newStatus string) error
}

// RefundNeedsReviewMarker conditionally transitions a refund from 'initiated' to 'needs_review'.
type RefundNeedsReviewMarker interface {
	MarkRefundNeedsReviewIfInitiated(ctx context.Context, refundID uuid.UUID) (bool, error)
}

type RefundDueLister interface {
	GetRefundDueIDs(ctx context.Context, refundID uuid.UUID) ([]uuid.UUID, error)
}

type ReferralClawback interface {
	ReverseFirstRentPayment(ctx context.Context, dueID, paymentID uuid.UUID) error
}

type PaymentOrderResolver interface {
	GetPaymentOrderID(ctx context.Context, paymentID uuid.UUID) (string, error)
}

type RefundStatusFetcher interface {
	FetchRefundStatus(ctx context.Context, orderID, refundID string) (*cashfree.RefundDetails, error)
}

// Deprecated: RefundResubmitter is deprecated. The poller only queries status and never resubmits refunds.
// The payment command worker manages all refund creations idempotently.
type RefundResubmitter interface {
	RefundStatusFetcher
	CreateRefund(ctx context.Context, orderID, refundID string, amountPaise int64, reason, idempotencyKey string) (*cashfree.RefundDetails, error)
}

type UnmatchedReceiptRecorder interface {
	RecordUnmatchedReceipt(ctx context.Context, orderID, cfPaymentID string, matchedPaymentID *uuid.UUID, amountPaise int64, reason string, rawPayload []byte) error
}

// UnmatchedReceiptCurrencyRecorder preserves actual gateway currency on unmatched receipts.
type UnmatchedReceiptCurrencyRecorder interface {
	RecordUnmatchedReceiptWithCurrency(ctx context.Context, orderID, cfPaymentID string, matchedPaymentID *uuid.UUID, amountPaise int64, currency, reason string, rawPayload []byte) error
}

// RefundOperationLocker abstracts mutual exclusion for refund operations.
type RefundOperationLocker interface {
	TryLockRefundOperation(ctx context.Context, refundID uuid.UUID) (acquired bool, unlock func(), err error)
}

// OrderSettlementSyncer reconciles unsettled paid Cashfree orders into gateway_settlements and the ledger.
type OrderSettlementSyncer interface {
	SyncPendingOrderSettlements(ctx context.Context, source domain.IngestionSource, limit int) (int, error)
}

// RefundStuckAlerter notifies operators when a refund is stuck or transitions to needs_review.
type RefundStuckAlerter interface {
	NotifyRefundStuck(ctx context.Context, refundID, orderID string, amountPaise int64, reason string, age time.Duration) error
}

// ActiveRefundCommandChecker reports whether a refund still has a pending or processing
// cashfree_refund_dispatch command so the poller does not cut short the retry window.
type ActiveRefundCommandChecker interface {
	HasActiveRefundDispatchCommand(ctx context.Context, refundID uuid.UUID) (bool, error)
}

// RefundCorrectionExceptionSweeper sweeps succeeded refunds overlapping financial corrections
// that lack a payment_reconciliation_exceptions row.
type RefundCorrectionExceptionSweeper interface {
	ReconcileUncapturedRefundCorrectionExceptions(ctx context.Context, limit int) (int, error)
}

// MissingRefundRefAlertStore provides DB-backed summary and durable incident deduplication
// for stale non-terminal refunds that lack a usable merchant refund_reference.
type MissingRefundRefAlertStore interface {
	SummarizeMissingRefundRefStale(ctx context.Context, olderThan time.Time) (domain.MissingRefundRefSummary, error)
	ClaimIncidentNotification(ctx context.Context, incidentKey, severity string, affectedCount int, oldestAffectedAt *time.Time, now time.Time, cooldown time.Duration) (domain.AlertIncidentClaim, error)
	ReleaseFailedNotificationClaim(ctx context.Context, incidentKey string, claim domain.AlertIncidentClaim) error
	ResolveIncident(ctx context.Context, incidentKey string, now time.Time) (bool, error)
}

// CashfreePollJob settles created intents whose webhook was missed, and reconciles stuck refunds.
type CashfreePollJob struct {
	Intents          IntentStaleLister
	Dues             DueByID
	Client           CashfreeFetcher
	Settle           GatewaySettler
	OrderSettler     OrderGatewaySettler
	Refunds          RefundStaleRepo
	RefundClient     RefundStatusFetcher
	RefundLocker     RefundOperationLocker
	MissingRefAlerts MissingRefundRefAlertStore
	Referrals        ReferralClawback
	RefundAlerter    RefundStuckAlerter
	RefundCommands   ActiveRefundCommandChecker
	SettlementSyncer  OrderSettlementSyncer
	UnmatchedReceipts UnmatchedReceiptRecorder
	StaleAfter        time.Duration
	RefundStaleAfter time.Duration
	Now              func() time.Time
	Log              *slog.Logger
}

func (j *CashfreePollJob) Run(ctx context.Context) error {
	if j.Client != nil && j.Intents != nil {
		if err := j.runPaymentIntents(ctx); err != nil {
			return err
		}
	}
	if j.Refunds != nil {
		if j.RefundClient != nil {
			if err := j.runRefunds(ctx); err != nil {
				return err
			}
		}
		if err := j.runRefundCorrectionExceptionSweep(ctx); err != nil {
			return err
		}
	}
	if j.SettlementSyncer != nil {
		if _, err := j.SettlementSyncer.SyncPendingOrderSettlements(ctx, domain.IngestionOrderFetch, 50); err != nil {
			return err
		}
	}
	return nil
}

// RunRefundsOnly executes the refund polling and reconciliation cycle for ambiguous non-terminal refunds.
func (j *CashfreePollJob) RunRefundsOnly(ctx context.Context) error {
	var errs []error
	if j.Refunds != nil && j.RefundClient != nil {
		if err := j.runRefunds(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if err := j.runRefundCorrectionExceptionSweep(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (j *CashfreePollJob) runRefundCorrectionExceptionSweep(ctx context.Context) error {
	if j.Refunds == nil {
		return nil
	}
	sweeper, ok := j.Refunds.(RefundCorrectionExceptionSweeper)
	if !ok {
		return nil
	}
	n, err := sweeper.ReconcileUncapturedRefundCorrectionExceptions(ctx, 50)
	if err != nil {
		return err
	}
	if n > 0 {
		log := j.Log
		if log == nil {
			log = slog.Default()
		}
		log.Error("CRITICAL: cashfree poll sweep captured unrecorded refund-after-correction exceptions", "count", n)
	}
	return nil
}

func (j *CashfreePollJob) runPaymentIntents(ctx context.Context) error {
	if j.OrderSettler == nil {
		return errors.New("cashfree poll: OrderSettler is required")
	}
	log := j.Log
	if log == nil {
		log = slog.Default()
	}
	staleAfter := j.StaleAfter
	if staleAfter <= 0 {
		staleAfter = CashfreePollStale
	}
	now := time.Now().UTC()
	if j.Now != nil {
		now = j.Now()
	}
	stale, err := j.Intents.ListStaleCreated(ctx, now.Add(-staleAfter))
	if err != nil {
		return err
	}
	const maxStaleIntentsPerRun = 100
	if len(stale) > maxStaleIntentsPerRun {
		stale = stale[:maxStaleIntentsPerRun]
	}
	for i, intent := range stale {
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
		var cfID, bankRef, paymentCurrency string
		var amount int64
		var ok bool
		var err error
		settleCtx := ctx
		if detailFetcher, hasDetails := j.Client.(interface {
			FetchSuccessfulPaymentDetails(ctx context.Context, orderID string) (*cashfree.PaymentAttempt, bool, error)
		}); hasDetails {
			var det *cashfree.PaymentAttempt
			det, ok, err = detailFetcher.FetchSuccessfulPaymentDetails(ctx, intent.ProviderOrderID)
			if err == nil && ok && det != nil {
				cfID = det.CFPaymentID
				bankRef = det.BankReference
				amount = det.AmountPaise
				paymentCurrency = det.Currency
				if pt, ptOK := cashfree.ParsePaymentTime(det.PaymentTime); ptOK {
					settleCtx = payment.WithProviderPaymentAt(settleCtx, pt)
				}
			}
		} else {
			cfID, bankRef, amount, ok, err = j.Client.FetchSuccessfulPayment(ctx, intent.ProviderOrderID)
			if err == nil && ok {
				paymentCurrency = "INR"
			}
		}
		if err != nil {
			log.Error("cashfree poll fetch", "order", intent.ProviderOrderID, "err", err)
			var multiErr *cashfree.AmbiguousMultiCaptureError
			var currErr *cashfree.NonINRCurrencyError
			intentCopy := intent
			switch {
			case errors.As(err, &multiErr):
				quarantiner, ok := j.OrderSettler.(interface {
					QuarantineUnmatchedCapture(ctx context.Context, orderID, cfPaymentID string, amountPaise int64, paymentCurrency string, intent *domain.PaymentIntent, rawPayload []byte) (payment.SettlementOutcome, error)
				})
				if !ok {
					log.Error("cashfree poll multi-capture quarantine unavailable", "order", intent.ProviderOrderID)
					continue
				}
				allPersisted := true
				for _, cap := range multiErr.Captures {
					raw, _ := json.Marshal(map[string]any{
						"source":        "cashfree_poll",
						"order_id":      intent.ProviderOrderID,
						"cf_payment_id": cap.CFPaymentID,
						"amount_paise":  cap.AmountPaise,
						"currency":      cap.Currency,
						"reason":        "poll_multiple_successful_captures",
					})
					if _, qErr := quarantiner.QuarantineUnmatchedCapture(settleCtx, intent.ProviderOrderID, cap.CFPaymentID, cap.AmountPaise, cap.Currency, &intentCopy, raw); qErr != nil {
						log.Error("cashfree poll quarantine multi-capture failed", "order", intent.ProviderOrderID, "cf_payment_id", cap.CFPaymentID, "err", qErr)
						allPersisted = false
					}
				}
				if len(multiErr.Captures) > 0 && allPersisted {
					if tErr := j.Intents.Touch(ctx, intent.ID); tErr != nil {
						log.Error("cashfree poll touch intent", "order", intent.ProviderOrderID, "err", tErr)
					}
				}
			case errors.As(err, &currErr):
				raw, _ := json.Marshal(map[string]any{
					"source":        "cashfree_poll",
					"order_id":      intent.ProviderOrderID,
					"cf_payment_id": currErr.CFPaymentID,
					"amount_paise":  currErr.AmountPaise,
					"currency":      currErr.Currency,
					"reason":        "poll_non_inr_currency",
				})
				if _, sErr := j.OrderSettler.SettleGatewayOrder(settleCtx, intent.ProviderOrderID, currErr.CFPaymentID, "", currErr.AmountPaise, currErr.Currency, &intentCopy, raw); sErr != nil {
					log.Error("cashfree poll quarantine non-inr failed", "order", intent.ProviderOrderID, "cf_payment_id", currErr.CFPaymentID, "err", sErr)
					continue
				}
				if tErr := j.Intents.Touch(ctx, intent.ID); tErr != nil {
					log.Error("cashfree poll touch intent", "order", intent.ProviderOrderID, "err", tErr)
				}
			}
			continue
		}
		if !ok {
			// If not paid, and intent is in initiating or dispatch_unknown, reconcile order status with gateway
			if intent.Status == domain.IntentInitiating || intent.Status == domain.IntentDispatchUnknown {
				if orderFetcher, fOk := j.Client.(interface {
					GetOrder(ctx context.Context, orderID string) (*cashfree.OrderDetails, error)
				}); fOk {
					if order, oErr := orderFetcher.GetOrder(ctx, intent.ProviderOrderID); oErr == nil && order != nil {
						if trans, tOk := j.Intents.(interface {
							TransitionCreated(ctx context.Context, intentID uuid.UUID, sessionID string, expiresAt *time.Time) error
							TransitionFailed(ctx context.Context, intentID uuid.UUID) error
						}); tOk {
							if order.OrderStatus == "ACTIVE" && order.PaymentSessionID != "" {
								if tErr := trans.TransitionCreated(ctx, intent.ID, order.PaymentSessionID, order.ExpiresAt); tErr != nil {
									log.Error("cashfree poll transition created", "order", intent.ProviderOrderID, "err", tErr)
								}
							} else if order.OrderStatus == "EXPIRED" || order.OrderStatus == "TERMINATED" {
								if tErr := trans.TransitionFailed(ctx, intent.ID); tErr != nil {
									log.Error("cashfree poll transition failed", "order", intent.ProviderOrderID, "err", tErr)
								}
							}
						}
					}
				}
			}
			if tErr := j.Intents.Touch(ctx, intent.ID); tErr != nil {
				log.Error("cashfree poll touch intent", "order", intent.ProviderOrderID, "err", tErr)
			}
			continue
		}
		if amount != intent.AmountPaise {
			log.Error("cashfree poll amount mismatch", "order", intent.ProviderOrderID, "got", amount, "want", intent.AmountPaise)
		}
		bankRefTrimmed := strings.TrimSpace(bankRef)
		intentCopy := intent
		if _, err := j.OrderSettler.SettleGatewayOrder(settleCtx, intent.ProviderOrderID, cfID, bankRefTrimmed, amount, paymentCurrency, &intentCopy, nil); err != nil {
			log.Error("cashfree poll settle order", "order", intent.ProviderOrderID, "err", err)
			// F-P1-19: Never call Intents.Touch after a transient settlement failure
			// so the intent remains immediately eligible for retry. Only touch on
			// terminal ErrDueNotOpen (preserved by TestCashfreePollSkipsMarkPaidOnDueNotOpen).
			if !errors.Is(err, payment.ErrDueNotOpen) {
				continue
			}
		}
		if tErr := j.Intents.Touch(ctx, intent.ID); tErr != nil {
			log.Error("cashfree poll touch intent", "order", intent.ProviderOrderID, "err", tErr)
		}
	}
	return nil
}

var errPollRateLimited = errors.New("cashfree poll rate limited")

func (j *CashfreePollJob) runRefunds(ctx context.Context) error {
	log := j.Log
	if log == nil {
		log = slog.Default()
	}
	if j.RefundLocker == nil {
		return errors.New("cashfree poll: refund locker is required")
	}
	staleAfter := j.RefundStaleAfter
	if staleAfter <= 0 {
		staleAfter = CashfreeRefundPollStale
	}
	now := time.Now().UTC()
	if j.Now != nil {
		now = j.Now()
	}
	staleRefunds, err := j.Refunds.ListStaleNonTerminalRefunds(ctx, now.Add(-staleAfter))
	if err != nil {
		return err
	}
	var errs []error
	// Observability/alert errors are logged and isolated so they never block financial
	// refund reconciliation, correction sweeps, or order-settlement sync.
	_ = j.observeMissingRefundRefIncident(ctx, now, staleAfter, log)
	for _, ref := range staleRefunds {
		if err := j.pollSingleRefund(ctx, now, ref, log); err != nil {
			if errors.Is(err, errPollRateLimited) {
				return errors.Join(errs...)
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (j *CashfreePollJob) observeMissingRefundRefIncident(ctx context.Context, now time.Time, staleAfter time.Duration, log *slog.Logger) error {
	if j.MissingRefAlerts == nil {
		return nil
	}
	summary, err := j.MissingRefAlerts.SummarizeMissingRefundRefStale(ctx, now.Add(-staleAfter))
	if err != nil {
		log.Error("cashfree poll: failed to summarize stale refunds missing refund_reference; skipping resolve", "err", err)
		return fmt.Errorf("cashfree poll: summarize missing refund_reference: %w", err)
	}
	if summary.Count == 0 {
		resolved, resErr := j.MissingRefAlerts.ResolveIncident(ctx, MissingRefundRefIncidentKey, now)
		if resErr != nil {
			log.Error("cashfree poll: failed to resolve missing refund_reference incident", "incident_key", MissingRefundRefIncidentKey, "err", resErr)
			return fmt.Errorf("cashfree poll: resolve missing refund_reference incident: %w", resErr)
		}
		if resolved {
			log.Info("cashfree poll: resolved missing refund_reference incident", "incident_key", MissingRefundRefIncidentKey)
		}
		return nil
	}

	var oldestAge time.Duration
	if summary.OldestAffectedAt != nil {
		oldestAge = now.Sub(*summary.OldestAffectedAt)
		if oldestAge < 0 {
			oldestAge = 0
		}
	}
	severity := domain.OperationalAlertSeverityWarn
	if oldestAge >= CashfreeRefundStuckAfter {
		severity = domain.OperationalAlertSeverityCritical
	}

	log.Warn("cashfree poll: stale non-terminal refunds missing refund_reference excluded from automated polling; manual review required",
		"incident_key", MissingRefundRefIncidentKey,
		"severity", severity,
		"affected_count", summary.Count,
		"oldest_age_hours", int(oldestAge.Hours()),
		"initiated", summary.Initiated,
		"pending", summary.Pending,
		"on_hold", summary.OnHold,
		"needs_review", summary.NeedsReview,
	)

	if j.RefundAlerter == nil {
		return nil
	}

	claim, err := j.MissingRefAlerts.ClaimIncidentNotification(
		ctx,
		MissingRefundRefIncidentKey,
		severity,
		summary.Count,
		summary.OldestAffectedAt,
		now,
		MissingRefundRefAlertCooldown,
	)
	if err != nil {
		log.Error("cashfree poll: failed to claim missing refund_reference incident notification", "incident_key", MissingRefundRefIncidentKey, "err", err)
		return fmt.Errorf("cashfree poll: claim missing refund_reference incident: %w", err)
	}
	if claim.ShouldNotify {
		reason := fmt.Sprintf(
			"missing refund_reference incident (%s): count=%d initiated=%d pending=%d on_hold=%d needs_review=%d oldest_age_hours=%d; inspect GET /owner/refunds",
			claim.Reason, summary.Count, summary.Initiated, summary.Pending, summary.OnHold, summary.NeedsReview, int(oldestAge.Hours()),
		)
		if err := j.RefundAlerter.NotifyRefundStuck(ctx, MissingRefundRefIncidentKey, "missing_refund_reference", 0, reason, oldestAge); err != nil {
			log.Error("cashfree poll: failed to send missing refund_reference incident alert; releasing claim for retry", "incident_key", MissingRefundRefIncidentKey, "reason", claim.Reason, "err", err)
			if relErr := j.MissingRefAlerts.ReleaseFailedNotificationClaim(ctx, MissingRefundRefIncidentKey, claim); relErr != nil {
				log.Error("cashfree poll: failed to release notification claim", "incident_key", MissingRefundRefIncidentKey, "err", relErr)
			}
			return fmt.Errorf("cashfree poll: notify missing refund_reference incident: %w", err)
		}
	}
	return nil
}

func (j *CashfreePollJob) pollSingleRefund(ctx context.Context, now time.Time, ref domain.GatewayRefund, log *slog.Logger) error {
	if ref.RefundReference == nil || *ref.RefundReference == "" {
		var cfRefundID any
		if ref.CFRefundID != nil {
			cfRefundID = *ref.CFRefundID
		}
		log.Error("cashfree poll refund missing merchant refund_reference; cannot verify gateway status, manual review required",
			"payment_id", ref.PaymentID, "cf_refund_id", cfRefundID)
		return nil
	}
	refundID := *ref.RefundReference
	if j.RefundLocker == nil {
		return errors.New("cashfree poll: refund locker is required")
	}
	acquired, unlock, lockErr := j.RefundLocker.TryLockRefundOperation(ctx, ref.ID)
	if lockErr != nil {
		log.Warn("cashfree poll refund failed to acquire operation lease",
			"refund_id", refundID, "err", lockErr)
		return fmt.Errorf("cashfree poll: acquire refund operation lease for %s: %w", refundID, lockErr)
	}
	if !acquired {
		log.Debug("cashfree poll refund lease held by another worker; skipping",
			"refund_id", refundID)
		return nil
	}
	defer unlock()

	orderID := ""
	hasVerifiedOrderID := false
	if len(ref.RawPayload) > 0 {
		var rawMap map[string]any
		if err := json.Unmarshal(ref.RawPayload, &rawMap); err == nil {
			if oid, ok := rawMap["order_id"].(string); ok && strings.TrimSpace(oid) != "" {
				orderID = strings.TrimSpace(oid)
				hasVerifiedOrderID = true
			} else if data, ok := rawMap["data"].(map[string]any); ok {
				if rdata, ok := data["refund"].(map[string]any); ok {
					if oid, ok := rdata["order_id"].(string); ok && strings.TrimSpace(oid) != "" {
						orderID = strings.TrimSpace(oid)
						hasVerifiedOrderID = true
					}
				}
				if orderID == "" {
					if adata, ok := data["auto_refund"].(map[string]any); ok {
						if oid, ok := adata["order_id"].(string); ok && strings.TrimSpace(oid) != "" {
							orderID = strings.TrimSpace(oid)
							hasVerifiedOrderID = true
						}
					}
				}
			}
		}
	}
	var resolveErr error
	if orderID == "" {
		if resolver, ok := j.Refunds.(PaymentOrderResolver); ok {
			oid, err := resolver.GetPaymentOrderID(ctx, ref.PaymentID)
			if err != nil {
				resolveErr = err
			} else if strings.TrimSpace(oid) != "" {
				orderID = strings.TrimSpace(oid)
				hasVerifiedOrderID = true
			}
		}
	}
	if orderID == "" {
		if resolveErr != nil {
			log.Error("cashfree poll refund failed to resolve order_id; cannot verify gateway status",
				"refund_id", refundID, "payment_id", ref.PaymentID, "status", ref.Status, "resolve_err", resolveErr)
			return fmt.Errorf("cashfree poll: resolve order_id for refund %s (payment %s): %w", refundID, ref.PaymentID, resolveErr)
		}
		log.Error("cashfree poll refund missing order_id; cannot verify gateway status",
			"refund_id", refundID, "payment_id", ref.PaymentID, "status", ref.Status)
		return nil
	}
	if now.Sub(ref.CreatedAt) > CashfreeRefundStuckAfter {
		log.Error("CRITICAL: refund non-terminal beyond stuck threshold; dues remain reserved, investigate at gateway",
			"refund_id", refundID, "payment_id", ref.PaymentID, "status", ref.Status, "age_hours", int(now.Sub(ref.CreatedAt).Hours()))
		if j.RefundAlerter != nil {
			_ = j.RefundAlerter.NotifyRefundStuck(ctx, refundID, orderID, ref.AmountPaise, fmt.Sprintf("non-terminal status %s beyond 72h stuck threshold", ref.Status), now.Sub(ref.CreatedAt))
		}
	}
	details, err := j.RefundClient.FetchRefundStatus(ctx, orderID, refundID)
	if err != nil {
		var apiErr *cashfree.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusTooManyRequests {
			// Rate limited: stop this run; the next scheduled run continues. Avoids hammering the gateway.
			log.Warn("cashfree poll refund rate limited; deferring remaining refunds to next run", "refund_id", refundID)
			return errPollRateLimited
		}
		isNotFound := errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
		if isNotFound && ref.Status == "initiated" && hasVerifiedOrderID {
			// A 404 lookup does not prove the refund never dispatched.
			// Do not attempt gateway re-creation here. The poller only reconciles status.
			// If older than 15 minutes without visibility, transition to needs_review.
			refundAge := now.Sub(ref.CreatedAt)
			if refundAge > 15*time.Minute {
				if j.RefundCommands != nil {
					active, chkErr := j.RefundCommands.HasActiveRefundDispatchCommand(ctx, ref.ID)
					if chkErr != nil {
						log.Error("cashfree poll: failed to check active refund dispatch command; leaving initiated",
							"order_id", orderID, "refund_id", refundID, "err", chkErr)
						return chkErr
					}
					if active {
						log.Info("cashfree poll: refund dispatch command still active; skipping premature needs_review",
							"order_id", orderID, "refund_id", refundID, "age_min", int(refundAge.Minutes()))
						return nil
					}
				}
				marker, ok := j.Refunds.(RefundNeedsReviewMarker)
				if !ok {
					log.Error("cashfree poll: refund store does not implement RefundNeedsReviewMarker; refusing unsafe needs_review transition",
						"order_id", orderID, "refund_id", refundID)
					return errors.New("cashfree poll: refund store must implement RefundNeedsReviewMarker")
				}
				marked, recErr := marker.MarkRefundNeedsReviewIfInitiated(ctx, ref.ID)
				if recErr != nil {
					log.Error("cashfree poll mark needs_review refund error", "refund_id", refundID, "err", recErr)
					return recErr
				}
				if !marked {
					log.Info("cashfree poll: refund moved out of initiated concurrently; skipping stale needs_review",
						"order_id", orderID, "refund_id", refundID)
					return nil
				}
				log.Warn("cashfree poll refund not found at gateway after grace period; marking needs_review for manual review",
					"order_id", orderID, "refund_id", refundID, "created_at", ref.CreatedAt, "age_min", int(refundAge.Minutes()))
				if j.RefundAlerter != nil {
					_ = j.RefundAlerter.NotifyRefundStuck(ctx, refundID, orderID, ref.AmountPaise, "refund not found at gateway after 15m grace window; transitioned to needs_review", refundAge)
				}
				return nil
			}
			log.Info("cashfree poll: refund not yet visible at gateway; waiting for grace window",
				"order_id", orderID, "refund_id", refundID, "age_min", int(refundAge.Minutes()))
			return nil
		} else {
			log.Error("cashfree poll refund fetch", "order_id", orderID, "refund_id", refundID, "has_verified_order_id", hasVerifiedOrderID, "err", err)
			return nil
		}
	}
	if details == nil {
		return nil
	}
	if err := cashfree.ValidateRefundResponse(orderID, refundID, ref.AmountPaise, details); err != nil {
		log.Error("cashfree poll refund response failed strict validation; leaving initiated for manual investigation",
			"order_id", orderID, "refund_id", refundID, "err", err)
		return nil
	}
	if ref.CFRefundID != nil && *ref.CFRefundID != "" && *ref.CFRefundID != details.CFRefundID {
		log.Error("CRITICAL: cashfree poll cf_refund_id mismatch against stored record; manual investigation required",
			"stored", *ref.CFRefundID, "received", details.CFRefundID, "refund_id", refundID)
		return nil
	}
	discoveredCFID := false
	if details.CFRefundID != "" && (ref.CFRefundID == nil || *ref.CFRefundID == "") {
		ref.CFRefundID = &details.CFRefundID
		ref.ProviderRefundID = &details.CFRefundID
		discoveredCFID = true
	}
	newStatus := domain.NormalizeRefundStatus(details.RefundStatus)
	if newStatus == domain.RefundStatusOnHold {
		log.Warn("cashfree refund is ONHOLD at gateway; merchant account requires balance top-up",
			"order_id", orderID, "refund_id", refundID, "amount_paise", ref.AmountPaise)
	}
	var reconcileErr error
	if newStatus != ref.Status {
		if reconciler, ok := j.Refunds.(RefundReconciler); ok {
			if err := reconciler.ReconcileRefundTransition(ctx, &ref, newStatus); err != nil {
				reconcileErr = err
				log.Error("cashfree poll reconcile refund failed", "refund_id", refundID, "status", newStatus, "err", err)
			}
		} else {
			ref.Status = newStatus
			ref.UpdatedAt = time.Now().UTC()
			if err := j.Refunds.CreateOrUpdateRefund(ctx, &ref); err != nil {
				reconcileErr = err
				log.Error("cashfree poll update refund failed", "refund_id", refundID, "status", newStatus, "err", err)
			}
		}
	} else if discoveredCFID {
		ref.UpdatedAt = time.Now().UTC()
		if err := j.Refunds.CreateOrUpdateRefund(ctx, &ref); err != nil {
			reconcileErr = err
			log.Error("cashfree poll persist discovered cf_refund_id failed", "refund_id", refundID, "cf_refund_id", details.CFRefundID, "err", err)
		}
	}
	if reconcileErr == nil && (newStatus == "succeeded" || ref.Status == "succeeded") && j.Referrals != nil {
		if dueLister, ok := j.Refunds.(RefundDueLister); ok {
			if dueIDs, err := dueLister.GetRefundDueIDs(ctx, ref.ID); err == nil {
				for _, dueID := range dueIDs {
					if dueID != uuid.Nil {
						if err := j.Referrals.ReverseFirstRentPayment(ctx, dueID, ref.PaymentID); err != nil {
							log.Warn("cashfree poll referral reverse failed", "due_id", dueID, "payment_id", ref.PaymentID, "err", err)
						}
					}
				}
			}
		}
	}
	return reconcileErr
}
