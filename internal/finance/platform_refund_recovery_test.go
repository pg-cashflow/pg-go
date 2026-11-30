package finance

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type mockRecoveryRepo struct {
	ctxResult    *domain.PlatformRefundRecoveryContext
	ctxErr       error
	reconcileIn  *domain.ApplyRefundReconcileParams
	reconcileRes *domain.PlatformRefundRecoveryResult
	reconcileErr error
	requeueIn    *domain.ApplyRefundRequeueParams
	requeueRes   *domain.PlatformRefundRecoveryResult
	requeueErr   error
	rejectedIn   *domain.RecordRejectedAuditParams
	rejectedErr  error
}

func (m *mockRecoveryRepo) ListRefundDeadLetters(_ context.Context, _ domain.PlatformRefundDeadLetterFilter) ([]domain.PlatformRefundDeadLetterItem, int, error) {
	return nil, 0, nil
}
func (m *mockRecoveryRepo) GetRefundDeadLetter(_ context.Context, _ int64) (*domain.PlatformRefundDeadLetterDetail, error) {
	return nil, nil
}
func (m *mockRecoveryRepo) LoadRefundRecoveryContext(_ context.Context, _ int64) (*domain.PlatformRefundRecoveryContext, error) {
	return m.ctxResult, m.ctxErr
}
func (m *mockRecoveryRepo) ApplyRefundReconcile(_ context.Context, params domain.ApplyRefundReconcileParams) (*domain.PlatformRefundRecoveryResult, error) {
	m.reconcileIn = &params
	return m.reconcileRes, m.reconcileErr
}
func (m *mockRecoveryRepo) ApplyRefundRequeue(_ context.Context, params domain.ApplyRefundRequeueParams) (*domain.PlatformRefundRecoveryResult, error) {
	m.requeueIn = &params
	return m.requeueRes, m.requeueErr
}
func (m *mockRecoveryRepo) RecordRejectedRecoveryAudit(_ context.Context, params domain.RecordRejectedAuditParams) (*domain.PlatformRefundRecoveryAuditEntry, error) {
	m.rejectedIn = &params
	if m.rejectedErr != nil {
		return nil, m.rejectedErr
	}
	return &domain.PlatformRefundRecoveryAuditEntry{ID: 1, Outcome: "rejected"}, nil
}

type mockRecoveryCashfree struct {
	resp *cashfree.RefundDetails
	err  error
}

func (m *mockRecoveryCashfree) FetchRefundStatus(_ context.Context, _, _ string) (*cashfree.RefundDetails, error) {
	return m.resp, m.err
}

func makeTestRecoveryContext() *domain.PlatformRefundRecoveryContext {
	propID := uuid.New()
	refundID := uuid.New()
	paymentID := uuid.New()
	ref := "rfnd_ref_abc"
	return &domain.PlatformRefundRecoveryContext{
		Command: &domain.PaymentCommand{
			ID:          101,
			CommandType: domain.PaymentCommandRefundDispatch,
			PropertyID:  propID,
			SourceID:    refundID,
			Status:      domain.PaymentCommandStatusDeadLetter,
			FenceToken:  4,
			RequeueCount: 0,
		},
		Refund: &domain.GatewayRefund{
			ID:              refundID,
			PropertyID:      propID,
			PaymentID:       paymentID,
			AmountPaise:     250000,
			Status:          domain.RefundStatusInitiated,
			RefundReference: &ref,
		},
		OrderID: "ord_test_1",
	}
}

// TestPlatformRefundRecoveryService_404IsInconclusive verifies that ReconcileDeadLetter
// routes to needs_review on HTTP 404 without completing the command.
func TestPlatformRefundRecoveryService_404IsInconclusive(t *testing.T) {
	rc := makeTestRecoveryContext()
	repo := &mockRecoveryRepo{
		ctxResult:    rc,
		reconcileRes: &domain.PlatformRefundRecoveryResult{Inconclusive: true, Outcome: "inconclusive_404"},
	}
	cf := &mockRecoveryCashfree{
		err: &cashfree.APIError{StatusCode: http.StatusNotFound, Body: "refund not found"},
	}
	svc := NewPlatformRefundRecoveryService(repo, cf)

	res, err := svc.ReconcileDeadLetter(context.Background(), uuid.New(), 101, domain.PlatformRefundReconcileRequest{
		Reason: "Verify status after dead-letter",
	})
	if err != nil {
		t.Fatalf("expected nil error on 404 reconcile, got %v", err)
	}
	if !res.Inconclusive || res.Outcome != "inconclusive_404" {
		t.Fatalf("expected inconclusive_404 result, got %+v", res)
	}
	if repo.reconcileIn == nil {
		t.Fatal("expected ApplyRefundReconcile to be called")
	}
	if repo.reconcileIn.CompleteCommand {
		t.Fatal("404 inconclusive must NOT complete the command")
	}
	if repo.reconcileIn.TargetRefundStatus != domain.RefundStatusNeedsReview {
		t.Fatalf("expected TargetRefundStatus=needs_review, got %q", repo.reconcileIn.TargetRefundStatus)
	}
	wantKey := domain.CashfreeRefundIdempotencyKey(rc.Refund.ID)
	if repo.reconcileIn.XIdempotencyKey != wantKey {
		t.Fatalf("expected original x-idempotency-key %q, got %q", wantKey, repo.reconcileIn.XIdempotencyKey)
	}
}

// TestPlatformRefundRecoveryService_RequeueBlockedWhenExistsAtCashfree verifies that
// RequeueDeadLetter is blocked when Cashfree returns a successful fetch (refund exists).
func TestPlatformRefundRecoveryService_RequeueBlockedWhenExistsAtCashfree(t *testing.T) {
	rc := makeTestRecoveryContext()
	repo := &mockRecoveryRepo{ctxResult: rc}
	cf := &mockRecoveryCashfree{
		resp: &cashfree.RefundDetails{
			CFRefundID:   "cf_rf_999",
			RefundID:     "rfnd_ref_abc",
			OrderID:      "ord_test_1",
			AmountPaise:  250000,
			RefundStatus: "PENDING",
		},
	}
	svc := NewPlatformRefundRecoveryService(repo, cf)

	_, err := svc.RequeueDeadLetter(context.Background(), uuid.New(), 101, domain.PlatformRefundRequeueRequest{
		Reason:  "Attempt requeue",
		Confirm: true,
	})
	if !errors.Is(err, domain.ErrPlatformRefundRequeueBlocked) {
		t.Fatalf("expected ErrPlatformRefundRequeueBlocked, got %v", err)
	}
	if repo.requeueIn != nil {
		t.Fatal("ApplyRefundRequeue must NOT be called when Cashfree already has the refund")
	}
	if repo.rejectedIn == nil {
		t.Fatal("expected RecordRejectedRecoveryAudit to be recorded")
	}
}

// TestPlatformRefundRecoveryService_404BlocksRequeue verifies that RequeueDeadLetter
// returns ErrPlatformRefundRequeueBlocked and routes to needs_review on HTTP 404.
// A 404 from Cashfree is inconclusive and must never authorize requeue.
func TestPlatformRefundRecoveryService_404BlocksRequeue(t *testing.T) {
	rc := makeTestRecoveryContext()
	repo := &mockRecoveryRepo{
		ctxResult:    rc,
		// ApplyRefundReconcile is used to route to needs_review atomically.
		reconcileRes: &domain.PlatformRefundRecoveryResult{Inconclusive: true, Outcome: "inconclusive_404_requeue_blocked"},
	}
	cf := &mockRecoveryCashfree{
		err: &cashfree.APIError{StatusCode: http.StatusNotFound, Body: "not found"},
	}
	svc := NewPlatformRefundRecoveryService(repo, cf)

	_, err := svc.RequeueDeadLetter(context.Background(), uuid.New(), 101, domain.PlatformRefundRequeueRequest{
		Reason:  "Provider 404 — attempting requeue",
		Confirm: true,
	})

	// Must be blocked.
	if !errors.Is(err, domain.ErrPlatformRefundRequeueBlocked) {
		t.Fatalf("expected ErrPlatformRefundRequeueBlocked on 404, got %v", err)
	}
	// Must NOT call ApplyRefundRequeue.
	if repo.requeueIn != nil {
		t.Fatal("ApplyRefundRequeue must NOT be called on 404 (inconclusive)")
	}
	// Must call ApplyRefundReconcile to atomically route refund to needs_review.
	if repo.reconcileIn == nil {
		t.Fatal("expected ApplyRefundReconcile to be called (needs_review routing)")
	}
	if repo.reconcileIn.CompleteCommand {
		t.Fatal("command must remain in dead_letter — CompleteCommand must be false")
	}
	if repo.reconcileIn.TargetRefundStatus != domain.RefundStatusNeedsReview {
		t.Fatalf("expected TargetRefundStatus=needs_review, got %q", repo.reconcileIn.TargetRefundStatus)
	}
	// Original idempotency key must be preserved.
	wantKey := domain.CashfreeRefundIdempotencyKey(rc.Refund.ID)
	if repo.reconcileIn.XIdempotencyKey != wantKey {
		t.Fatalf("expected original x-idempotency-key %q, got %q", wantKey, repo.reconcileIn.XIdempotencyKey)
	}
}

// TestPlatformRefundRecoveryService_RequeueBlockedWhenAlreadyRequeued verifies that
// a command with requeue_count > 0 is permanently blocked from a second requeue.
func TestPlatformRefundRecoveryService_RequeueBlockedWhenAlreadyRequeued(t *testing.T) {
	rc := makeTestRecoveryContext()
	rc.Command.RequeueCount = 1 // already requeued once

	repo := &mockRecoveryRepo{ctxResult: rc}
	cf := &mockRecoveryCashfree{} // should never be called
	svc := NewPlatformRefundRecoveryService(repo, cf)

	_, err := svc.RequeueDeadLetter(context.Background(), uuid.New(), 101, domain.PlatformRefundRequeueRequest{
		Reason:  "Attempt second requeue",
		Confirm: true,
	})

	if !errors.Is(err, domain.ErrPlatformRefundRequeueAlreadyUsed) {
		t.Fatalf("expected ErrPlatformRefundRequeueAlreadyUsed, got %v", err)
	}
	// Must not touch Cashfree or the DB.
	if repo.requeueIn != nil {
		t.Fatal("ApplyRefundRequeue must NOT be called for already-requeued command")
	}
	if repo.reconcileIn != nil {
		t.Fatal("ApplyRefundReconcile must NOT be called for already-requeued command")
	}
}

// TestPlatformRefundRecoveryService_AuditFailureFailsClosed verifies that an audit write
// failure during requeue blocks the operation (fail closed).
func TestPlatformRefundRecoveryService_AuditFailureFailsClosed(t *testing.T) {
	rc := makeTestRecoveryContext()
	repo := &mockRecoveryRepo{
		ctxResult:   rc,
		rejectedErr: errors.New("db connection lost"),
	}
	cf := &mockRecoveryCashfree{
		resp: &cashfree.RefundDetails{
			CFRefundID:   "cf_rf_777",
			RefundID:     "rfnd_ref_abc",
			OrderID:      "ord_test_1",
			AmountPaise:  250000,
			RefundStatus: "PENDING",
		},
	}
	svc := NewPlatformRefundRecoveryService(repo, cf)

	_, err := svc.RequeueDeadLetter(context.Background(), uuid.New(), 101, domain.PlatformRefundRequeueRequest{
		Reason:  "Requeue attempt",
		Confirm: true,
	})

	if !errors.Is(err, domain.ErrPlatformRefundAuditFailed) {
		t.Fatalf("expected ErrPlatformRefundAuditFailed when audit write fails, got %v", err)
	}
	// Requeue must not proceed.
	if repo.requeueIn != nil {
		t.Fatal("ApplyRefundRequeue must NOT be called when audit fails")
	}
}
