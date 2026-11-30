package finance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

// PlatformRefundRecoveryRepo defines persistence operations for dead-letter refund recovery.
type PlatformRefundRecoveryRepo interface {
	ListRefundDeadLetters(ctx context.Context, filter domain.PlatformRefundDeadLetterFilter) ([]domain.PlatformRefundDeadLetterItem, int, error)
	GetRefundDeadLetter(ctx context.Context, commandID int64) (*domain.PlatformRefundDeadLetterDetail, error)
	LoadRefundRecoveryContext(ctx context.Context, commandID int64) (*domain.PlatformRefundRecoveryContext, error)
	ApplyRefundReconcile(ctx context.Context, params domain.ApplyRefundReconcileParams) (*domain.PlatformRefundRecoveryResult, error)
	ApplyRefundRequeue(ctx context.Context, params domain.ApplyRefundRequeueParams) (*domain.PlatformRefundRecoveryResult, error)
	RecordRejectedRecoveryAudit(ctx context.Context, params domain.RecordRejectedAuditParams) (*domain.PlatformRefundRecoveryAuditEntry, error)
}

// PlatformRefundCashfreeClient defines the authoritative read-only Cashfree refund status lookup.
type PlatformRefundCashfreeClient interface {
	FetchRefundStatus(ctx context.Context, orderID, refundID string) (*cashfree.RefundDetails, error)
}

// PlatformRefundRecoveryService enforces Cashfree refund invariants and recovery state transitions
// for dead-lettered cashfree_refund_dispatch payment commands.
type PlatformRefundRecoveryService struct {
	repo   PlatformRefundRecoveryRepo
	client PlatformRefundCashfreeClient
	locker postgres.RefundOperationLocker
}

// NewPlatformRefundRecoveryService constructs a PlatformRefundRecoveryService.
func NewPlatformRefundRecoveryService(
	repo PlatformRefundRecoveryRepo,
	client PlatformRefundCashfreeClient,
	locker ...postgres.RefundOperationLocker,
) *PlatformRefundRecoveryService {
	var l postgres.RefundOperationLocker
	if len(locker) > 0 {
		l = locker[0]
	}
	return &PlatformRefundRecoveryService{
		repo:   repo,
		client: client,
		locker: l,
	}
}

func validateRecoveryReason(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	count := utf8.RuneCountInString(trimmed)
	if count < 3 || count > 500 {
		return "", domain.ErrPlatformRefundReasonInvalid
	}
	return trimmed, nil
}

func isCashfreeNotFoundError(err error) bool {
	var apiErr *cashfree.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

func resolveRecoveryGatewayRefs(rc *domain.PlatformRefundRecoveryContext) (orderID, refundRef string) {
	if rc == nil || rc.Refund == nil {
		return "", ""
	}
	orderID = strings.TrimSpace(rc.OrderID)
	if orderID == "" && len(rc.Refund.RawPayload) > 0 {
		var p struct {
			OrderID string `json:"order_id"`
		}
		if err := json.Unmarshal(rc.Refund.RawPayload, &p); err == nil {
			orderID = strings.TrimSpace(p.OrderID)
		}
	}
	if rc.Refund.RefundReference != nil {
		refundRef = strings.TrimSpace(*rc.Refund.RefundReference)
	}
	return orderID, refundRef
}

// ListDeadLetters returns dead-lettered (or filtered) cashfree_refund_dispatch commands.
func (s *PlatformRefundRecoveryService) ListDeadLetters(ctx context.Context, filter domain.PlatformRefundDeadLetterFilter) ([]domain.PlatformRefundDeadLetterItem, int, error) {
	if s == nil || s.repo == nil {
		return nil, 0, errors.New("platform refund recovery: repository not configured")
	}
	return s.repo.ListRefundDeadLetters(ctx, filter)
}

// GetDeadLetter returns full inspection context and audit history for a refund command.
func (s *PlatformRefundRecoveryService) GetDeadLetter(ctx context.Context, commandID int64) (*domain.PlatformRefundDeadLetterDetail, error) {
	if s == nil || s.repo == nil {
		return nil, errors.New("platform refund recovery: repository not configured")
	}
	return s.repo.GetRefundDeadLetter(ctx, commandID)
}

// ReconcileDeadLetter fetches and validates Cashfree refund status first, then reconciles
// local refund/command state while preserving original refund identity and x-idempotency-key.
// HTTP 404 is treated as inconclusive (transitions initiated/pending refund to needs_review,
// leaves command in dead_letter, never marks succeeded).
func (s *PlatformRefundRecoveryService) ReconcileDeadLetter(
	ctx context.Context,
	actorID uuid.UUID,
	commandID int64,
	req domain.PlatformRefundReconcileRequest,
) (*domain.PlatformRefundRecoveryResult, error) {
	reason, err := validateRecoveryReason(req.Reason)
	if err != nil {
		return nil, err
	}
	if s == nil || s.repo == nil {
		return nil, errors.New("platform refund recovery: repository not configured")
	}
	if s.client == nil {
		return nil, domain.ErrPlatformRefundProviderUnavailable
	}

	rc, err := s.repo.LoadRefundRecoveryContext(ctx, commandID)
	if err != nil {
		return nil, err
	}
	if req.ExpectedFenceToken != nil && rc.Command.FenceToken != *req.ExpectedFenceToken {
		return nil, domain.ErrPlatformRefundFenceMismatch
	}

	if s.locker != nil {
		acquired, unlock, lockErr := s.locker.TryLockRefundOperation(ctx, rc.Refund.ID)
		if lockErr != nil {
			return nil, fmt.Errorf("platform refund recovery: acquire lock: %w", lockErr)
		}
		if !acquired {
			return nil, domain.ErrPlatformRefundOperationInFlight
		}
		defer unlock()
	}

	orderID, refundRef := resolveRecoveryGatewayRefs(rc)
	if orderID == "" || refundRef == "" {
		return nil, domain.ErrPlatformRefundGatewayRefsMissing
	}

	xIdempotencyKey := domain.CashfreeRefundIdempotencyKey(rc.Refund.ID)
	cfResp, fetchErr := s.client.FetchRefundStatus(ctx, orderID, refundRef)
	if fetchErr != nil {
		if isCashfreeNotFoundError(fetchErr) {
			provStatus := "NOT_FOUND_404"
			normLocal := domain.NormalizeRefundStatus(rc.Refund.Status)
			targetStatus := ""
			if normLocal == domain.RefundStatusInitiated || normLocal == domain.RefundStatusPending {
				targetStatus = domain.RefundStatusNeedsReview
			}
			ev, _ := json.Marshal(map[string]any{
				"http_status":       http.StatusNotFound,
				"order_id":          orderID,
				"refund_reference":  refundRef,
				"x_idempotency_key": xIdempotencyKey,
				"inconclusive":      true,
			})
			// ApplyRefundReconcile is transactional: audit + state in one tx (fail closed).
			return s.repo.ApplyRefundReconcile(ctx, domain.ApplyRefundReconcileParams{
				CommandID:          commandID,
				ActorID:            actorID,
				Reason:             reason,
				ExpectedFenceToken: req.ExpectedFenceToken,
				TargetRefundStatus: targetStatus,
				CompleteCommand:    false,
				Outcome:            "inconclusive_404",
				ProviderStatus:     &provStatus,
				XIdempotencyKey:    xIdempotencyKey,
				EvidencePayload:    ev,
			})
		}
		return nil, fmt.Errorf("%w: %v", domain.ErrPlatformRefundProviderFetchFailed, fetchErr)
	}

	valErr := cashfree.ValidateRefundResponse(orderID, refundRef, rc.Refund.AmountPaise, cfResp)
	if valErr == nil && rc.Refund.CFRefundID != nil && strings.TrimSpace(*rc.Refund.CFRefundID) != "" {
		if strings.TrimSpace(cfResp.CFRefundID) != strings.TrimSpace(*rc.Refund.CFRefundID) {
			valErr = fmt.Errorf("cf_refund_id mismatch: existing %q, provider %q", *rc.Refund.CFRefundID, cfResp.CFRefundID)
		}
	}
	if valErr != nil {
		var provStatusPtr *string
		if cfResp != nil && strings.TrimSpace(cfResp.RefundStatus) != "" {
			ps := strings.ToUpper(strings.TrimSpace(cfResp.RefundStatus))
			provStatusPtr = &ps
		}
		normLocal := domain.NormalizeRefundStatus(rc.Refund.Status)
		targetStatus := ""
		if normLocal == domain.RefundStatusInitiated || normLocal == domain.RefundStatusPending {
			targetStatus = domain.RefundStatusNeedsReview
		}
		ev, _ := json.Marshal(map[string]any{
			"validation_error": valErr.Error(),
			"order_id":         orderID,
			"refund_reference": refundRef,
			"provider_payload": cfResp,
		})
		// Fail closed: propagate reconcile error rather than discarding it.
		if _, reconErr := s.repo.ApplyRefundReconcile(ctx, domain.ApplyRefundReconcileParams{
			CommandID:          commandID,
			ActorID:            actorID,
			Reason:             reason,
			ExpectedFenceToken: req.ExpectedFenceToken,
			TargetRefundStatus: targetStatus,
			CompleteCommand:    false,
			Outcome:            "needs_review",
			ProviderStatus:     provStatusPtr,
			XIdempotencyKey:    xIdempotencyKey,
			EvidencePayload:    ev,
		}); reconErr != nil {
			return nil, reconErr
		}
		return nil, fmt.Errorf("%w: %v", domain.ErrPlatformRefundValidationFailed, valErr)
	}

	normStatus := domain.NormalizeRefundStatus(cfResp.RefundStatus)
	completeCmd := domain.IsTerminalRefundStatus(normStatus)
	provStatus := strings.ToUpper(strings.TrimSpace(cfResp.RefundStatus))
	cfRefundID := strings.TrimSpace(cfResp.CFRefundID)
	ev, _ := json.Marshal(cfResp)

	return s.repo.ApplyRefundReconcile(ctx, domain.ApplyRefundReconcileParams{
		CommandID:          commandID,
		ActorID:            actorID,
		Reason:             reason,
		ExpectedFenceToken: req.ExpectedFenceToken,
		TargetRefundStatus: normStatus,
		CompleteCommand:    completeCmd,
		Outcome:            normStatus,
		ProviderStatus:     &provStatus,
		ProviderCFRefundID: &cfRefundID,
		XIdempotencyKey:    xIdempotencyKey,
		EvidencePayload:    ev,
	})
}

// RequeueDeadLetter performs a controlled requeue of a dead-lettered cashfree_refund_dispatch
// command, preserving the original refund_reference and deterministic x-idempotency-key.
//
// SAFETY INVARIANTS:
//   - HTTP 404 from Cashfree is INCONCLUSIVE: it does NOT authorize requeue.
//     The refund is instead routed to needs_review and the command stays in dead_letter.
//     Use ReconcileDeadLetter to process subsequent authoritative provider responses.
//   - Requeue is one-time only. A command with requeue_count > 0 is permanently blocked.
//   - Refund must already exist at Cashfree (non-404 fetch success) to block requeue.
//   - Audit failures are propagated, never silently discarded (fail closed).
func (s *PlatformRefundRecoveryService) RequeueDeadLetter(
	ctx context.Context,
	actorID uuid.UUID,
	commandID int64,
	req domain.PlatformRefundRequeueRequest,
) (*domain.PlatformRefundRecoveryResult, error) {
	reason, err := validateRecoveryReason(req.Reason)
	if err != nil {
		return nil, err
	}
	if !req.Confirm {
		return nil, domain.ErrPlatformRefundConfirmationRequired
	}
	if s == nil || s.repo == nil {
		return nil, errors.New("platform refund recovery: repository not configured")
	}
	if s.client == nil {
		return nil, domain.ErrPlatformRefundProviderUnavailable
	}

	rc, err := s.repo.LoadRefundRecoveryContext(ctx, commandID)
	if err != nil {
		return nil, err
	}
	if req.ExpectedFenceToken != nil && rc.Command.FenceToken != *req.ExpectedFenceToken {
		return nil, domain.ErrPlatformRefundFenceMismatch
	}

	// FINDING 2 — One-time requeue enforcement: service-layer guard before any DB write.
	if rc.Command.RequeueCount > 0 {
		return nil, fmt.Errorf("%w: requeue_count=%d", domain.ErrPlatformRefundRequeueAlreadyUsed, rc.Command.RequeueCount)
	}

	if s.locker != nil {
		acquired, unlock, lockErr := s.locker.TryLockRefundOperation(ctx, rc.Refund.ID)
		if lockErr != nil {
			return nil, fmt.Errorf("platform refund recovery: acquire lock: %w", lockErr)
		}
		if !acquired {
			return nil, domain.ErrPlatformRefundOperationInFlight
		}
		defer unlock()
	}

	orderID, refundRef := resolveRecoveryGatewayRefs(rc)
	if orderID == "" || refundRef == "" {
		return nil, domain.ErrPlatformRefundGatewayRefsMissing
	}

	xIdempotencyKey := domain.CashfreeRefundIdempotencyKey(rc.Refund.ID)
	cfResp, fetchErr := s.client.FetchRefundStatus(ctx, orderID, refundRef)
	if fetchErr == nil {
		// Refund already exists at Cashfree (any status): block requeue and record audit (fail closed).
		provStatus := "UNKNOWN"
		var cfIDPtr *string
		if cfResp != nil {
			if strings.TrimSpace(cfResp.RefundStatus) != "" {
				provStatus = strings.ToUpper(strings.TrimSpace(cfResp.RefundStatus))
			}
			if strings.TrimSpace(cfResp.CFRefundID) != "" {
				v := strings.TrimSpace(cfResp.CFRefundID)
				cfIDPtr = &v
			}
		}
		ev, _ := json.Marshal(map[string]any{
			"blocked_reason":   "refund_exists_at_provider",
			"order_id":         orderID,
			"refund_reference": refundRef,
			"provider_payload": cfResp,
		})
		// FINDING 4 — Audit failures fail closed.
		if _, auditErr := s.repo.RecordRejectedRecoveryAudit(ctx, domain.RecordRejectedAuditParams{
			CommandID:       commandID,
			PropertyID:      rc.Command.PropertyID,
			RefundID:        rc.Refund.ID,
			ActorID:         actorID,
			Action:          "requeue",
			Reason:          reason,
			CommandStatus:   string(rc.Command.Status),
			RefundStatus:    rc.Refund.Status,
			FenceToken:      rc.Command.FenceToken,
			ProviderStatus:  &provStatus,
			CFRefundID:      cfIDPtr,
			RefundReference: rc.Refund.RefundReference,
			XIdempotencyKey: xIdempotencyKey,
			EvidencePayload: ev,
		}); auditErr != nil {
			return nil, fmt.Errorf("%w: %v", domain.ErrPlatformRefundAuditFailed, auditErr)
		}
		return nil, fmt.Errorf("%w: provider status is %s", domain.ErrPlatformRefundRequeueBlocked, provStatus)
	}

	if !isCashfreeNotFoundError(fetchErr) {
		// Non-404 fetch error (timeout, 5xx, network): preserve dead_letter, return error.
		return nil, fmt.Errorf("%w: %v", domain.ErrPlatformRefundProviderFetchFailed, fetchErr)
	}

	// FINDING 1 — HTTP 404 is INCONCLUSIVE. Cashfree may or may not have created the refund.
	// We MUST NOT requeue. Route refund to needs_review; keep command in dead_letter.
	// Use ApplyRefundReconcile (transactional) so the state change and audit are atomic.
	provStatus404 := "NOT_FOUND_404"
	inconclusiveEv, _ := json.Marshal(map[string]any{
		"blocked_reason":    "cashfree_404_inconclusive_requeue_blocked",
		"http_status":       http.StatusNotFound,
		"order_id":          orderID,
		"refund_reference":  refundRef,
		"x_idempotency_key": xIdempotencyKey,
		"local_status":      rc.Refund.Status,
		"policy":            "HTTP 404 does not authorize requeue; refund routed to needs_review",
	})

	normLocal := domain.NormalizeRefundStatus(rc.Refund.Status)
	targetStatus := ""
	if normLocal == domain.RefundStatusInitiated || normLocal == domain.RefundStatusPending {
		targetStatus = domain.RefundStatusNeedsReview
	}

	// Atomic: state change + audit in one transaction (fail closed via ApplyRefundReconcile).
	_, reconcileErr := s.repo.ApplyRefundReconcile(ctx, domain.ApplyRefundReconcileParams{
		CommandID:          commandID,
		ActorID:            actorID,
		Reason:             reason + " [requeue blocked: Cashfree 404 inconclusive — routed to needs_review]",
		ExpectedFenceToken: req.ExpectedFenceToken,
		TargetRefundStatus: targetStatus,
		CompleteCommand:    false, // keep command in dead_letter
		Outcome:            "inconclusive_404_requeue_blocked",
		ProviderStatus:     &provStatus404,
		XIdempotencyKey:    xIdempotencyKey,
		EvidencePayload:    inconclusiveEv,
	})
	if reconcileErr != nil {
		// Route-to-needs_review failed; record a secondary rejected audit (fail closed).
		fallbackEv, _ := json.Marshal(map[string]any{
			"reconcile_err": reconcileErr.Error(),
			"order_id":      orderID,
		})
		if _, auditErr := s.repo.RecordRejectedRecoveryAudit(ctx, domain.RecordRejectedAuditParams{
			CommandID:       commandID,
			PropertyID:      rc.Command.PropertyID,
			RefundID:        rc.Refund.ID,
			ActorID:         actorID,
			Action:          "requeue",
			Reason:          reason,
			CommandStatus:   string(rc.Command.Status),
			RefundStatus:    rc.Refund.Status,
			FenceToken:      rc.Command.FenceToken,
			ProviderStatus:  &provStatus404,
			CFRefundID:      rc.Refund.CFRefundID,
			RefundReference: rc.Refund.RefundReference,
			XIdempotencyKey: xIdempotencyKey,
			EvidencePayload: fallbackEv,
		}); auditErr != nil {
			return nil, fmt.Errorf("%w: %v", domain.ErrPlatformRefundAuditFailed, auditErr)
		}
		return nil, fmt.Errorf("platform refund requeue: 404 inconclusive needs_review routing failed: %w", reconcileErr)
	}

	// Requeue did NOT happen. Return blocked error so the caller is informed.
	return nil, fmt.Errorf("%w: Cashfree returned HTTP 404 (inconclusive); refund routed to needs_review; use reconcile to resolve", domain.ErrPlatformRefundRequeueBlocked)
}
