package kyc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// KYCReconcilerStore defines persistence operations required for KYC reconciliation.
type KYCReconcilerStore interface {
	ListRequestUnknownVerifications(ctx context.Context, limit int) ([]*domain.KYCVerification, error)
	ExpireVerificationTx(ctx context.Context, verificationID uuid.UUID, reason, actor string, leaseToken ...uuid.UUID) error
	FailVerificationTx(ctx context.Context, verificationID uuid.UUID, reason, actor string, leaseToken ...uuid.UUID) error
	UpdateVerificationPendingManualReviewTx(
		ctx context.Context,
		verificationID uuid.UUID,
		maskedUID, identityHash, ocrToStore, documentURL string,
		encDocBytes []byte,
		documentContentType string,
		isDedupable bool,
		docType domain.DocumentType,
		actor string,
		leaseToken ...uuid.UUID,
	) error
	TryAcquireInFlightLockWithToken(ctx context.Context, tenantID, leaseToken uuid.UUID, ttl time.Duration) (bool, error)
	ReleaseInFlightLockWithToken(ctx context.Context, tenantID, leaseToken uuid.UUID) error
}

// KYCReconciler handles durable background reconciliation of request_unknown verifications.
type KYCReconciler struct {
	repo      KYCReconcilerStore
	cashfree  CashfreeKYCClient
	processor KYCCallbackProcessor
	nowFn     func() time.Time
}

// NewKYCReconciler constructs a new KYCReconciler instance.
func NewKYCReconciler(repo KYCReconcilerStore, cashfree CashfreeKYCClient, processor KYCCallbackProcessor) *KYCReconciler {
	return &KYCReconciler{
		repo:      repo,
		cashfree:  cashfree,
		processor: processor,
		nowFn:     time.Now,
	}
}

// reconcileScheduleRepo is implemented by KYCRepo to persist durable retry and
// reconciliation scheduling metadata (C3-RETRY-02 / C3-REC-02).
type reconcileScheduleRepo interface {
	RecordReconcileAttemptTx(ctx context.Context, verificationID uuid.UUID, nextAttemptAt time.Time, providerStatus, failureCode string, retryAfter *time.Time, leaseToken ...uuid.UUID) error
}

const maxReconcileAttempts = 12

// computeNextReconcileAt returns max(exponentialBackoff, providerRetryAfter).
// Backoff starts at 1 minute and caps at 30 minutes.
func computeNextReconcileAt(now time.Time, attempt int, retryAfter time.Duration) time.Time {
	if attempt < 1 {
		attempt = 1
	}
	shift := attempt - 1
	if shift > 5 {
		shift = 5
	}
	backoff := time.Minute * time.Duration(1<<shift)
	if backoff > 30*time.Minute {
		backoff = 30 * time.Minute
	}
	if retryAfter > backoff {
		backoff = retryAfter
	}
	return now.UTC().Add(backoff)
}

// ErrInFlightLockContention indicates a verification is currently leased by another worker or active tenant session.
var ErrInFlightLockContention = errors.New("kyc reconciler: verification locked by active lease")

// Start runs the reconciler periodically in the background until the context is canceled.
func (r *KYCReconciler) Start(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 60 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := r.ReconcileBatch(ctx, 50); err != nil {
				slog.ErrorContext(ctx, "kyc reconciler: batch execution failed", "err", err)
			}
		}
	}
}

// ReconcileBatch processes up to limit verifications currently in request_unknown status,
// plus stale pending DigiLocker sessions whose webhooks may have been lost (C3-REC-01).
func (r *KYCReconciler) ReconcileBatch(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 50
	}
	items, err := r.repo.ListRequestUnknownVerifications(ctx, limit)
	if err != nil {
		return 0, fmt.Errorf("kyc reconciler: list request_unknown: %w", err)
	}

	remaining := limit - len(items)
	if remaining > 0 {
		if staleRepo, ok := r.repo.(interface {
			ListStalePendingVerifications(ctx context.Context, olderThan time.Time, limit int) ([]*domain.KYCVerification, error)
		}); ok {
			cutoff := r.nowFn().UTC().Add(-2 * time.Minute)
			staleItems, staleErr := staleRepo.ListStalePendingVerifications(ctx, cutoff, remaining)
			if staleErr != nil {
				slog.WarnContext(ctx, "kyc reconciler: list stale pending failed", "err", staleErr)
			} else {
				items = append(items, staleItems...)
			}
		}
	}

	reconciled := 0
	for _, v := range items {
		if v == nil || (v.Status != domain.KYCStatusRequestUnknown && v.Status != domain.KYCStatusPending) {
			continue
		}
		if err := r.reconcileSingle(ctx, v); err != nil {
			if errors.Is(err, ErrInFlightLockContention) {
				continue
			}
			slog.WarnContext(ctx, "kyc reconciler: failed to reconcile verification",
				"verification_id", v.ID,
				"method", v.Method,
				"err", err,
			)
			continue
		}
		reconciled++
	}

	return reconciled, nil
}

func (r *KYCReconciler) reconcileSingle(ctx context.Context, v *domain.KYCVerification) error {
	now := r.nowFn().UTC()
	const actor = "kyc:reconciler"
	leaseToken := uuid.New()

	if r.repo != nil {
		locked, err := r.repo.TryAcquireInFlightLockWithToken(ctx, v.TenantID, leaseToken, 5*time.Minute)
		if err != nil {
			return fmt.Errorf("kyc reconciler: lock tenant: %w", err)
		}
		if !locked {
			slog.InfoContext(ctx, "kyc reconciler: skipping verification with active in-flight lease", "tenant_id", v.TenantID, "verification_id", v.ID)
			return ErrInFlightLockContention
		}
		defer func() {
			_ = r.repo.ReleaseInFlightLockWithToken(ctx, v.TenantID, leaseToken)
		}()
	}

	switch v.Method {
	case domain.KYCMethodDigiLocker:
		return r.reconcileDigiLocker(ctx, v, now, actor, leaseToken)

	case domain.KYCMethodAadhaarOTP:
		return r.reconcileAadhaarOTP(ctx, v, now, actor, leaseToken)

	case domain.KYCMethodOCR:
		return r.reconcileDocumentUpload(ctx, v, now, actor, leaseToken)

	default:
		// For unhandled or legacy methods, expire if older than 24 hours
		if now.Sub(v.CreatedAt) > 24*time.Hour {
			return r.repo.ExpireVerificationTx(ctx, v.ID, "unhandled method ambiguity window expired", actor, leaseToken)
		}
		return nil
	}
}

// DigiLockerLinkValidity matches Cashfree's 10-minute DigiLocker URL expiry (KYC-03-R1).
// Both the 60-second KYCReconciler and the 5-minute expiry job enforce this same deadline.
const DigiLockerLinkValidity = 10 * time.Minute

func (r *KYCReconciler) reconcileDigiLocker(ctx context.Context, v *domain.KYCVerification, now time.Time, actor string, leaseToken uuid.UUID) error {
	// KYC-03-R1: Enforce the 10-minute deadline BEFORE issuing any Cashfree status request.
	if !v.CreatedAt.IsZero() && now.Sub(v.CreatedAt) >= DigiLockerLinkValidity {
		return r.repo.ExpireVerificationTx(ctx, v.ID, "DIGILOCKER_SESSION_EXPIRED", actor, leaseToken)
	}

	if r.cashfree == nil || v.VendorReferenceID == "" {
		return nil
	}

	statusRes, err := r.cashfree.GetDigiLockerStatus(ctx, v.VendorReferenceID)
	if err != nil {
		// If gateway returns 404 or definitively not found, fail closed immediately.
		var apiErr *cashfree.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == 404 {
			return r.repo.FailVerificationTx(ctx, v.ID, "DIGILOCKER_SESSION_NOT_FOUND", actor, leaseToken)
		}
		if r.nowFn().UTC().Sub(v.CreatedAt) >= DigiLockerLinkValidity && !v.CreatedAt.IsZero() {
			return r.repo.ExpireVerificationTx(ctx, v.ID, "DIGILOCKER_SESSION_EXPIRED", actor, leaseToken)
		}
		if errors.As(err, &apiErr) && apiErr.StatusCode == 429 {
			if schedRepo, ok := r.repo.(reconcileScheduleRepo); ok {
				var retryAfterAt *time.Time
				if apiErr.RetryAfter > 0 {
					t := now.Add(apiErr.RetryAfter)
					retryAfterAt = &t
				}
				nextAt := computeNextReconcileAt(now, 1, apiErr.RetryAfter)
				_ = schedRepo.RecordReconcileAttemptTx(ctx, v.ID, nextAt, "HTTP_429", "provider_rate_limited", retryAfterAt, leaseToken)
			}
			return fmt.Errorf("query digilocker status rate limited: %w", err)
		}
		if schedRepo, ok := r.repo.(reconcileScheduleRepo); ok {
			nextAt := computeNextReconcileAt(now, 2, 0)
			_ = schedRepo.RecordReconcileAttemptTx(ctx, v.ID, nextAt, "ERROR", "reconcile_error", nil, leaseToken)
		}
		return fmt.Errorf("query digilocker status: %w", err)
	}

	if statusRes == nil {
		return nil
	}

	// KYC-03-R1: Re-check the 10-minute deadline AFTER provider I/O returns so a slow
	// response arriving past expiry can never trigger ProcessDigiLockerCallback.
	afterIO := r.nowFn().UTC()
	if !v.CreatedAt.IsZero() && afterIO.Sub(v.CreatedAt) >= DigiLockerLinkValidity {
		return r.repo.ExpireVerificationTx(ctx, v.ID, "DIGILOCKER_SESSION_EXPIRED", actor, leaseToken)
	}

	st := strings.ToUpper(strings.TrimSpace(string(statusRes.Status)))
	switch st {
	case "AUTHENTICATED", "SUCCESS":
		if r.processor != nil {
			cfRefID := ""
			if v.CFReferenceID != nil {
				cfRefID = *v.CFReferenceID
			}
			_, procErr := r.processor.ProcessDigiLockerCallback(ctx, v.VendorReferenceID, cfRefID, "DIGILOCKER_VERIFICATION_SUCCESS", st, actor)
			return procErr
		}
		return nil

	case "EXPIRED":
		return r.repo.ExpireVerificationTx(ctx, v.ID, "DIGILOCKER_SESSION_EXPIRED", actor, leaseToken)

	case "FAILED", "REJECTED":
		return r.repo.FailVerificationTx(ctx, v.ID, "DIGILOCKER_VERIFICATION_FAILED", actor, leaseToken)

	default:
		// Still in progress at provider. Never extend the 10-minute link deadline.
		if schedRepo, ok := r.repo.(reconcileScheduleRepo); ok {
			nextAt := computeNextReconcileAt(afterIO, 2, 0)
			_ = schedRepo.RecordReconcileAttemptTx(ctx, v.ID, nextAt, st, "provider_pending", nil, leaseToken)
		}
		return nil
	}
}

func (r *KYCReconciler) reconcileAadhaarOTP(ctx context.Context, v *domain.KYCVerification, now time.Time, actor string, leaseToken uuid.UUID) error {
	// UIDAI Aadhaar OTP validity is 10 minutes.
	// If 15 minutes have elapsed since creation, the OTP session is definitively expired at UIDAI/Cashfree.
	// Safely transition request_unknown to expired, allowing the tenant to initiate a fresh attempt.
	if now.Sub(v.CreatedAt) >= 15*time.Minute {
		return r.repo.ExpireVerificationTx(ctx, v.ID, "aadhaar otp session expired after ambiguity window", actor, leaseToken)
	}
	return nil
}

func (r *KYCReconciler) reconcileDocumentUpload(ctx context.Context, v *domain.KYCVerification, now time.Time, actor string, leaseToken uuid.UUID) error {
	// If an OCR request is in request_unknown and no webhook callback has arrived within 2 hours:
	// - If no document evidence was persisted before the ambiguous failure, expire so the tenant can safely resubmit.
	// - If document evidence exists, escalate to pending_manual_review for owner inspection.
	if now.Sub(v.CreatedAt) >= 2*time.Hour {
		if v.DocumentURL == nil || *v.DocumentURL == "" {
			return r.repo.ExpireVerificationTx(ctx, v.ID, "ocr upload ambiguous and no document evidence retained; safe resubmission required", actor, leaseToken)
		}
		maskedUID := "XXXX"
		if v.MaskedUID != nil && *v.MaskedUID != "" {
			maskedUID = *v.MaskedUID
		}
		identityHash := ""
		if v.IdentityHash != nil {
			identityHash = *v.IdentityHash
		}
		ocrToStore := `{"ocr_status":"RECONCILER_ESCALATED_MANUAL_REVIEW","reason":"provider outcome unresolved after ambiguity window"}`
		docURL := fmt.Sprintf("/api/owner/kyc/%s/document", v.ID)
		docType := domain.DocTypeAadhaar
		if v.DocumentType != "" {
			docType = v.DocumentType
		}

		return r.repo.UpdateVerificationPendingManualReviewTx(
			ctx,
			v.ID,
			maskedUID,
			identityHash,
			ocrToStore,
			docURL,
			nil, // document bytes already in store or storage
			"application/octet-stream",
			false,
			docType,
			actor,
			leaseToken,
		)
	}
	return nil
}
