package finance

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type stubRefundDispatcher struct {
	calledWithID uuid.UUID
	err          error
}

func (s *stubRefundDispatcher) DispatchRefund(ctx context.Context, refundID uuid.UUID) error {
	s.calledWithID = refundID
	return s.err
}

func TestPaymentCommandWorker_ExecuteCommand(t *testing.T) {
	refundID := uuid.New()
	propID := uuid.New()

	payloadBytes, err := json.Marshal(domain.RefundDispatchPayload{
		PropertyID: propID,
		RefundID:   refundID,
	})
	if err != nil {
		t.Fatalf("marshal payload error: %v", err)
	}

	t.Run("successful refund dispatch", func(t *testing.T) {
		dispatcher := &stubRefundDispatcher{}
		w := NewPaymentCommandWorker(nil, nil, dispatcher)

		cmd := &domain.PaymentCommand{
			ID:          1,
			CommandType: domain.PaymentCommandRefundDispatch,
			PropertyID:  propID,
			SourceID:    refundID,
			Payload:     payloadBytes,
		}

		if err := w.executeCommand(context.Background(), cmd); err != nil {
			t.Fatalf("expected nil error, got: %v", err)
		}
		if dispatcher.calledWithID != refundID {
			t.Errorf("expected dispatcher called with refund ID %s, got %s", refundID, dispatcher.calledWithID)
		}
	})

	t.Run("dispatcher error propagates", func(t *testing.T) {
		dispatcher := &stubRefundDispatcher{err: errors.New("gateway network error")}
		w := NewPaymentCommandWorker(nil, nil, dispatcher)

		cmd := &domain.PaymentCommand{
			ID:          2,
			CommandType: domain.PaymentCommandRefundDispatch,
			PropertyID:  propID,
			SourceID:    refundID,
			Payload:     payloadBytes,
		}

		if err := w.executeCommand(context.Background(), cmd); err == nil {
			t.Fatal("expected error from dispatcher, got nil")
		}
	})

	t.Run("unrecognized command type fails", func(t *testing.T) {
		w := NewPaymentCommandWorker(nil, nil, nil)
		cmd := &domain.PaymentCommand{
			ID:          3,
			CommandType: "unknown_command",
		}
		if err := w.executeCommand(context.Background(), cmd); err == nil {
			t.Fatal("expected error for unknown command type, got nil")
		}
	})
}

func TestPaymentCommandWorker_ComputeBackoff(t *testing.T) {
	w := NewPaymentCommandWorker(nil, nil, nil)

	b1 := w.computeBackoff(1)
	if b1 < 5*time.Second || b1 > 7*time.Second {
		t.Errorf("expected 5-6.25s for attempt 1, got %v", b1)
	}

	b2 := w.computeBackoff(2)
	if b2 < 10*time.Second || b2 > 13*time.Second {
		t.Errorf("expected 10-12.5s for attempt 2, got %v", b2)
	}

	b3 := w.computeBackoff(3)
	if b3 < 20*time.Second || b3 > 26*time.Second {
		t.Errorf("expected 20-25s for attempt 3, got %v", b3)
	}

	bMax := w.computeBackoff(15)
	if bMax > 900*time.Second {
		t.Errorf("expected backoff capped at 900s, got %v", bMax)
	}
}

func TestPaymentCommandWorker_RetryAgeAfterRequeue(t *testing.T) {
	recentRequeue := time.Now().Add(-2 * time.Hour)
	staleRequeue := time.Now().Add(-49 * time.Hour)

	requeuedFresh := &domain.PaymentCommand{
		ID:             201,
		AttemptCount:   13,
		MaxAttempts:    17,
		CreatedAt:      time.Now().Add(-72 * time.Hour),
		LastRequeuedAt: &recentRequeue,
	}
	anchor := requeuedFresh.RetryWindowStart()
	isDeadLetter := requeuedFresh.AttemptCount >= requeuedFresh.MaxAttempts || (!anchor.IsZero() && time.Since(anchor) > domain.MaxPaymentCommandRetryAge)
	if isDeadLetter {
		t.Fatalf("expected requeued command within 48h of LastRequeuedAt not to be dead-lettered (anchor=%v)", anchor)
	}

	requeuedExpired := &domain.PaymentCommand{
		ID:             202,
		AttemptCount:   13,
		MaxAttempts:    17,
		CreatedAt:      time.Now().Add(-96 * time.Hour),
		LastRequeuedAt: &staleRequeue,
	}
	expiredAnchor := requeuedExpired.RetryWindowStart()
	isExpiredDeadLetter := requeuedExpired.AttemptCount >= requeuedExpired.MaxAttempts || (!expiredAnchor.IsZero() && time.Since(expiredAnchor) > domain.MaxPaymentCommandRetryAge)
	if !isExpiredDeadLetter {
		t.Fatalf("expected requeued command >48h past LastRequeuedAt to dead-letter (anchor=%v)", expiredAnchor)
	}
}

func TestPaymentCommandWorker_RefundLeaseContentionDoesNotConsumeRetryBudget(t *testing.T) {
	refundID := uuid.New()
	propID := uuid.New()

	payloadBytes, err := json.Marshal(domain.RefundDispatchPayload{
		PropertyID: propID,
		RefundID:   refundID,
	})
	if err != nil {
		t.Fatalf("marshal payload error: %v", err)
	}

	rawOrder, _ := json.Marshal(map[string]any{"order_id": "order_c5_1"})
	refRef := "rf_c5_1"
	repo := &mockRefundRepo{
		refunds: map[uuid.UUID]*domain.GatewayRefund{
			refundID: {
				ID:              refundID,
				RefundReference: &refRef,
				Status:          domain.RefundStatusInitiated,
				AmountPaise:     50000,
				RawPayload:      rawOrder,
			},
		},
	}
	cf := &mockCFRefundClient{}
	locker := &mockLocker{acquired: false}
	dispatcher := NewRefundGatewayDispatcher(repo, cf, locker)
	w := NewPaymentCommandWorker(nil, nil, dispatcher)

	cmd := &domain.PaymentCommand{
		ID:          301,
		CommandType: domain.PaymentCommandRefundDispatch,
		PropertyID:  propID,
		SourceID:    refundID,
		Payload:     payloadBytes,
		MaxAttempts: 5,
	}

	execErr := w.executeCommand(context.Background(), cmd)
	if execErr == nil {
		t.Fatal("expected non-nil deferral error when refund operation lease is held by another worker")
	}
	if cf.calls != 0 {
		t.Fatalf("expected 0 Cashfree calls under lock contention, got %d", cf.calls)
	}

	// PaymentCommandWorker.ProcessSingleCommand treats any ordinary error as a failure that
	// increments attempt_count and dead-letters at max_attempts (5). Only a typed lease-busy
	// deferral can be rescheduled without consuming the retry budget.
	if !errors.Is(execErr, ErrRefundLeaseBusy) {
		t.Fatalf("C5-1: refund lock contention returned ordinary failure (%v), want ErrRefundLeaseBusy", execErr)
	}
}

type fakePaymentCommandStore struct {
	cmd              *domain.PaymentCommand
	markCompletedHit int
	recordFailureHit int
}

func (s *fakePaymentCommandStore) ListPendingCommandIDs(_ context.Context, _ int) ([]int64, error) {
	if s.cmd == nil || s.cmd.Status != domain.PaymentCommandStatusPending {
		return nil, nil
	}
	return []int64{s.cmd.ID}, nil
}

func (s *fakePaymentCommandStore) ClaimCommand(_ context.Context, id int64, leaseDuration time.Duration) (*domain.PaymentCommand, error) {
	if s.cmd == nil || s.cmd.ID != id || s.cmd.Status != domain.PaymentCommandStatusPending {
		return nil, nil
	}
	// Mirrors PaymentCommandRepo.LockAndClaimCommandTx: increments attempt_count and fence_token at claim time.
	s.cmd.AttemptCount++
	s.cmd.FenceToken++
	s.cmd.Status = domain.PaymentCommandStatusProcessing
	leaseEnd := time.Now().UTC().Add(leaseDuration)
	s.cmd.LockedUntil = &leaseEnd

	copyCmd := *s.cmd
	return &copyCmd, nil
}

func (s *fakePaymentCommandStore) MarkCompleted(_ context.Context, id int64, fenceToken int64) error {
	if s.cmd == nil || s.cmd.ID != id || s.cmd.FenceToken != fenceToken || s.cmd.Status != domain.PaymentCommandStatusProcessing {
		return domain.ErrPaymentCommandLeaseLost
	}
	s.markCompletedHit++
	s.cmd.Status = domain.PaymentCommandStatusCompleted
	s.cmd.LockedUntil = nil
	now := time.Now().UTC()
	s.cmd.ProcessedAt = &now
	return nil
}

func (s *fakePaymentCommandStore) Reschedule(_ context.Context, cmd *domain.PaymentCommand, retryDelay time.Duration) error {
	if s.cmd == nil || s.cmd.ID != cmd.ID || s.cmd.FenceToken != cmd.FenceToken || s.cmd.Status != domain.PaymentCommandStatusProcessing {
		return domain.ErrPaymentCommandLeaseLost
	}
	if s.cmd.AttemptCount > 0 {
		s.cmd.AttemptCount--
	}
	s.cmd.Status = domain.PaymentCommandStatusPending
	s.cmd.LockedUntil = nil
	s.cmd.NextRetryAt = time.Now().UTC().Add(retryDelay)
	return nil
}

func (s *fakePaymentCommandStore) RecordFailure(_ context.Context, cmd *domain.PaymentCommand, errorMsg string, retryDelay time.Duration) error {
	if s.cmd == nil || s.cmd.ID != cmd.ID || s.cmd.FenceToken != cmd.FenceToken || s.cmd.Status != domain.PaymentCommandStatusProcessing {
		return domain.ErrPaymentCommandLeaseLost
	}
	s.recordFailureHit++
	s.cmd.LastError = &errorMsg
	s.cmd.LockedUntil = nil
	retryAnchor := cmd.RetryWindowStart()
	if cmd.AttemptCount >= cmd.MaxAttempts || (!retryAnchor.IsZero() && time.Since(retryAnchor) > domain.MaxPaymentCommandRetryAge) {
		s.cmd.Status = domain.PaymentCommandStatusDeadLetter
		now := time.Now().UTC()
		s.cmd.FailedAt = &now
		return nil
	}
	s.cmd.Status = domain.PaymentCommandStatusPending
	s.cmd.NextRetryAt = time.Now().UTC().Add(retryDelay)
	return nil
}

type stubPaymentCommandAlerter struct {
	calls int
}

func (a *stubPaymentCommandAlerter) NotifyPaymentCommandDeadLetter(_ context.Context, _ *domain.PaymentCommand, _ string) error {
	a.calls++
	return nil
}

func TestPaymentCommandWorker_ProcessSingleCommand_RefundLeaseContentionPreservesRetryBudget(t *testing.T) {
	refundID := uuid.New()
	propID := uuid.New()

	payloadBytes, err := json.Marshal(domain.RefundDispatchPayload{
		PropertyID: propID,
		RefundID:   refundID,
	})
	if err != nil {
		t.Fatalf("marshal payload error: %v", err)
	}

	rawOrder, _ := json.Marshal(map[string]any{"order_id": "order_c5_1_full"})
	refRef := "rf_c5_1_full"
	refundRepo := &mockRefundRepo{
		refunds: map[uuid.UUID]*domain.GatewayRefund{
			refundID: {
				ID:              refundID,
				RefundReference: &refRef,
				Status:          domain.RefundStatusInitiated,
				AmountPaise:     50000,
				RawPayload:      rawOrder,
			},
		},
	}
	cf := &mockCFRefundClient{}
	locker := &mockLocker{acquired: false}
	dispatcher := NewRefundGatewayDispatcher(refundRepo, cf, locker)

	const initialAttempts = 4
	const initialFence = int64(1)
	store := &fakePaymentCommandStore{
		cmd: &domain.PaymentCommand{
			ID:           302,
			CommandType:  domain.PaymentCommandRefundDispatch,
			PropertyID:   propID,
			SourceID:     refundID,
			Payload:      payloadBytes,
			Status:       domain.PaymentCommandStatusPending,
			AttemptCount: initialAttempts,
			MaxAttempts:  5,
			FenceToken:   initialFence,
			CreatedAt:    time.Now().UTC(),
		},
	}
	alerter := &stubPaymentCommandAlerter{}
	w := newPaymentCommandWorkerWithStore(store, dispatcher, alerter)

	before := time.Now().UTC()
	procErr := w.ProcessSingleCommand(context.Background(), store.cmd.ID)
	if procErr != nil {
		t.Errorf("C5-1: ProcessSingleCommand returned error %v; lease contention should reschedule cleanly with nil", procErr)
	}

	if cf.calls != 0 {
		t.Fatalf("expected 0 Cashfree calls under lock contention, got %d", cf.calls)
	}
	if alerter.calls != 0 {
		t.Errorf("C5-1: expected 0 dead-letter alerts on lease contention, got %d", alerter.calls)
	}
	if store.cmd.Status != domain.PaymentCommandStatusPending {
		t.Errorf("C5-1: expected command status %q after lease contention, got %q", domain.PaymentCommandStatusPending, store.cmd.Status)
	}
	if store.cmd.AttemptCount != initialAttempts {
		t.Errorf("C5-1: expected attempt_count to remain %d after lease contention, got %d", initialAttempts, store.cmd.AttemptCount)
	}
	if store.cmd.LockedUntil != nil {
		t.Errorf("C5-1: expected locked_until to be nil, got %v", store.cmd.LockedUntil)
	}
	if !store.cmd.NextRetryAt.After(before) {
		t.Errorf("C5-1: expected next_retry_at (%v) to advance after %v", store.cmd.NextRetryAt, before)
	}
	if store.cmd.FenceToken != initialFence+1 {
		t.Errorf("C5-1: expected valid incremented fence_token %d, got %d", initialFence+1, store.cmd.FenceToken)
	}
}

type orderingProbeCommandStore struct {
	cmd       *domain.PaymentCommand
	events    *[]string
	claimOpen bool
}

func (s *orderingProbeCommandStore) ListPendingCommandIDs(context.Context, int) ([]int64, error) {
	return []int64{s.cmd.ID}, nil
}

func (s *orderingProbeCommandStore) ClaimCommand(_ context.Context, _ int64, _ time.Duration) (*domain.PaymentCommand, error) {
	s.claimOpen = true
	*s.events = append(*s.events, "claim.begin")
	cp := *s.cmd
	// Simulate ClaimCommand committing its row lock transaction before returning.
	s.claimOpen = false
	*s.events = append(*s.events, "claim.commit")
	return &cp, nil
}

func (s *orderingProbeCommandStore) MarkCompleted(_ context.Context, _ int64, _ int64) error {
	*s.events = append(*s.events, "mark.completed")
	return nil
}

func (s *orderingProbeCommandStore) Reschedule(_ context.Context, _ *domain.PaymentCommand, _ time.Duration) error {
	*s.events = append(*s.events, "reschedule")
	return nil
}

func (s *orderingProbeCommandStore) RecordFailure(_ context.Context, _ *domain.PaymentCommand, _ string, _ time.Duration) error {
	*s.events = append(*s.events, "record.failure")
	return nil
}

type orderingProbeDispatcher struct {
	store  *orderingProbeCommandStore
	events *[]string
	sawTx  bool
}

func (d *orderingProbeDispatcher) DispatchRefund(_ context.Context, _ uuid.UUID) error {
	if d.store.claimOpen {
		d.sawTx = true
	}
	*d.events = append(*d.events, "network.dispatch")
	return nil
}

// TestPaymentCommandWorker_ClaimCommittedBeforeNetworkDispatch is a runtime
// assertion verifying that ProcessSingleCommand commits its claim before
// invoking DispatchRefund and only records completion after dispatch returns.
func TestPaymentCommandWorker_ClaimCommittedBeforeNetworkDispatch(t *testing.T) {
	refundID := uuid.New()
	propID := uuid.New()
	payloadBytes, err := json.Marshal(domain.RefundDispatchPayload{
		PropertyID: propID,
		RefundID:   refundID,
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	var events []string
	store := &orderingProbeCommandStore{
		cmd: &domain.PaymentCommand{
			ID:          77,
			CommandType: domain.PaymentCommandRefundDispatch,
			PropertyID:  propID,
			SourceID:    refundID,
			Payload:     payloadBytes,
			Status:      domain.PaymentCommandStatusPending,
			MaxAttempts: 5,
			FenceToken:  1,
			CreatedAt:   time.Now().UTC(),
		},
		events: &events,
	}
	disp := &orderingProbeDispatcher{store: store, events: &events}
	w := newPaymentCommandWorkerWithStore(store, disp)

	if err := w.ProcessSingleCommand(context.Background(), store.cmd.ID); err != nil {
		t.Fatalf("ProcessSingleCommand: %v", err)
	}
	if disp.sawTx {
		t.Fatal("network dispatch ran while claim transaction was still open")
	}
	want := []string{"claim.begin", "claim.commit", "network.dispatch", "mark.completed"}
	if len(events) != len(want) {
		t.Fatalf("event order = %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("event[%d] = %q, want %q (full=%v)", i, events[i], want[i], events)
		}
	}
}
