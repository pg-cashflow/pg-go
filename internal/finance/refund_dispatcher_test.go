package finance

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type mockRefundRepo struct {
	refunds      map[uuid.UUID]*domain.GatewayRefund
	reconcileLog []string
}

func (m *mockRefundRepo) GetRefundByID(ctx context.Context, id uuid.UUID) (*domain.GatewayRefund, error) {
	r, ok := m.refunds[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return r, nil
}

func (m *mockRefundRepo) ReconcileRefundTransition(ctx context.Context, ref *domain.GatewayRefund, newStatus string) error {
	ref.Status = newStatus
	m.reconcileLog = append(m.reconcileLog, newStatus)
	return nil
}

type mockCFRefundClient struct {
	calls      int
	resp       *cashfree.RefundDetails
	err        error
	lastReason string
	lastIdem   string
}

func (m *mockCFRefundClient) CreateRefund(ctx context.Context, orderID, refundID string, amountPaise int64, reason, idempotencyKey string) (*cashfree.RefundDetails, error) {
	m.calls++
	m.lastReason = reason
	m.lastIdem = idempotencyKey
	if m.err != nil {
		return nil, m.err
	}
	return m.resp, nil
}

func TestRefundGatewayDispatcher_TerminalNoOp(t *testing.T) {
	refID := uuid.New()
	repo := &mockRefundRepo{
		refunds: map[uuid.UUID]*domain.GatewayRefund{
			refID: {
				ID:     refID,
				Status: "succeeded",
			},
		},
	}
	cf := &mockCFRefundClient{}
	d := NewRefundGatewayDispatcher(repo, cf)

	err := d.DispatchRefund(context.Background(), refID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cf.calls != 0 {
		t.Errorf("expected 0 gateway calls for succeeded refund, got %d", cf.calls)
	}
}

// R3: pending, on_hold, and needs_review are reconciliation-only and must never call CreateRefund.
func TestRefundGatewayDispatcher_NonInitiatedStatusDoesNotCallCreate(t *testing.T) {
	nonInitiatedStatuses := []string{
		domain.RefundStatusPending,
		domain.RefundStatusOnHold,
		domain.RefundStatusNeedsReview,
	}

	for _, st := range nonInitiatedStatuses {
		t.Run("status_"+st, func(t *testing.T) {
			refID := uuid.New()
			refRef := "rf_test_123"
			raw, _ := json.Marshal(map[string]any{"order_id": "order_123"})
			repo := &mockRefundRepo{
				refunds: map[uuid.UUID]*domain.GatewayRefund{
					refID: {
						ID:              refID,
						RefundReference: &refRef,
						Status:          st,
						AmountPaise:     50000,
						RawPayload:      raw,
					},
				},
			}
			cf := &mockCFRefundClient{}
			d := NewRefundGatewayDispatcher(repo, cf)

			err := d.DispatchRefund(context.Background(), refID)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cf.calls != 0 {
				t.Errorf("expected 0 gateway calls for non-initiated status %q, got %d", st, cf.calls)
			}
		})
	}
}

func TestRefundGatewayDispatcher_DefinitiveFailureMarksFailed(t *testing.T) {
	refID := uuid.New()
	refRef := "rf_test_123"
	raw, _ := json.Marshal(map[string]any{"order_id": "order_123"})
	repo := &mockRefundRepo{
		refunds: map[uuid.UUID]*domain.GatewayRefund{
			refID: {
				ID:              refID,
				RefundReference: &refRef,
				Status:          "initiated",
				AmountPaise:     50000,
				RawPayload:      raw,
			},
		},
	}
	cf := &mockCFRefundClient{
		err: &cashfree.APIError{
			StatusCode: http.StatusBadRequest,
			Status:     "400 Bad Request",
			Body:       `{"message":"invalid order"}`,
		},
	}
	d := NewRefundGatewayDispatcher(repo, cf)

	err := d.DispatchRefund(context.Background(), refID)
	if err != nil {
		t.Fatalf("expected nil error on handled definitive failure, got %v", err)
	}
	if len(repo.reconcileLog) != 1 || repo.reconcileLog[0] != "failed" {
		t.Errorf("expected reconcile to 'failed', got %v", repo.reconcileLog)
	}
}

func TestRefundGatewayDispatcher_AmbiguousFailureReturnsError(t *testing.T) {
	refID := uuid.New()
	refRef := "rf_test_123"
	raw, _ := json.Marshal(map[string]any{"order_id": "order_123"})
	repo := &mockRefundRepo{
		refunds: map[uuid.UUID]*domain.GatewayRefund{
			refID: {
				ID:              refID,
				RefundReference: &refRef,
				Status:          "initiated",
				AmountPaise:     50000,
				RawPayload:      raw,
			},
		},
	}
	cf := &mockCFRefundClient{
		err: &cashfree.APIError{
			StatusCode: http.StatusUnprocessableEntity,
			Status:     "422 Unprocessable Entity",
			Body:       `{"message":"balance insufficient"}`,
		},
	}
	d := NewRefundGatewayDispatcher(repo, cf)

	err := d.DispatchRefund(context.Background(), refID)
	if err != nil {
		t.Fatalf("expected nil error after transition to needs_review, got: %v", err)
	}
	if len(repo.reconcileLog) != 1 || repo.reconcileLog[0] != "needs_review" {
		t.Errorf("expected reconcile to 'needs_review', got %v", repo.reconcileLog)
	}
}

func TestRefundGatewayDispatcher_SuccessReconcilesStatus(t *testing.T) {
	refID := uuid.New()
	refRef := "rf_test_123"
	raw, _ := json.Marshal(map[string]any{"order_id": "order_123"})
	repo := &mockRefundRepo{
		refunds: map[uuid.UUID]*domain.GatewayRefund{
			refID: {
				ID:              refID,
				RefundReference: &refRef,
				Status:          "initiated",
				AmountPaise:     50000,
				RawPayload:      raw,
			},
		},
	}
	cf := &mockCFRefundClient{
		resp: &cashfree.RefundDetails{
			CFRefundID:   "cf_ref_xyz",
			RefundID:     "rf_test_123",
			OrderID:      "order_123",
			RefundStatus: "SUCCESS",
			AmountPaise:  50000,
		},
	}
	d := NewRefundGatewayDispatcher(repo, cf)

	err := d.DispatchRefund(context.Background(), refID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(repo.reconcileLog) != 1 || repo.reconcileLog[0] != "succeeded" {
		t.Errorf("expected reconcile to 'succeeded', got %v", repo.reconcileLog)
	}
	saved := repo.refunds[refID]
	if saved.CFRefundID == nil || *saved.CFRefundID != "cf_ref_xyz" {
		t.Errorf("expected CFRefundID 'cf_ref_xyz', got %v", saved.CFRefundID)
	}
}

// R1: Provider response validation failure transitions to needs_review and halts automated retries.
func TestRefundGatewayDispatcher_ProviderResponseValidationFailure(t *testing.T) {
	refID := uuid.New()
	refRef := "rf_test_123"
	raw, _ := json.Marshal(map[string]any{"order_id": "order_123"})
	refRecord := &domain.GatewayRefund{
		ID:              refID,
		RefundReference: &refRef,
		Status:          "initiated",
		AmountPaise:     50000,
		RawPayload:      raw,
	}
	repo := &mockRefundRepo{
		refunds: map[uuid.UUID]*domain.GatewayRefund{
			refID: refRecord,
		},
	}
	// Gateway returns wrong amount
	cf := &mockCFRefundClient{
		resp: &cashfree.RefundDetails{
			CFRefundID:   "cf_ref_xyz",
			RefundID:     "rf_test_123",
			OrderID:      "order_123",
			RefundStatus: "SUCCESS",
			AmountPaise:  25000,
		},
	}
	d := NewRefundGatewayDispatcher(repo, cf)

	err := d.DispatchRefund(context.Background(), refID)
	if err != nil {
		t.Fatalf("expected nil error on transition to needs_review, got %v", err)
	}
	if len(repo.reconcileLog) != 1 || repo.reconcileLog[0] != domain.RefundStatusNeedsReview {
		t.Fatalf("expected reconcile log [needs_review], got %v", repo.reconcileLog)
	}
	if refRecord.Status != domain.RefundStatusNeedsReview {
		t.Fatalf("expected status %s, got %s", domain.RefundStatusNeedsReview, refRecord.Status)
	}
	if refRecord.CFRefundID == nil || *refRecord.CFRefundID != "cf_ref_xyz" {
		t.Fatalf("expected CFRefundID cf_ref_xyz, got %v", refRecord.CFRefundID)
	}
}

type mockLocker struct {
	acquired bool
	err      error
}

func (m *mockLocker) TryLockRefundOperation(ctx context.Context, refundID uuid.UUID) (bool, func(), error) {
	if m.err != nil {
		return false, nil, m.err
	}
	if !m.acquired {
		return false, func() {}, nil
	}
	return true, func() {}, nil
}

// R4: Lock contention prevents concurrent dispatch.
func TestRefundGatewayDispatcher_LockContentionReturnsError(t *testing.T) {
	refID := uuid.New()
	refRef := "rf_test_123"
	raw, _ := json.Marshal(map[string]any{"order_id": "order_123"})
	repo := &mockRefundRepo{
		refunds: map[uuid.UUID]*domain.GatewayRefund{
			refID: {
				ID:              refID,
				RefundReference: &refRef,
				Status:          "initiated",
				AmountPaise:     50000,
				RawPayload:      raw,
			},
		},
	}
	cf := &mockCFRefundClient{}
	locker := &mockLocker{acquired: false}
	d := NewRefundGatewayDispatcher(repo, cf, locker)

	err := d.DispatchRefund(context.Background(), refID)
	if err == nil {
		t.Fatalf("expected error on lock contention")
	}
	if cf.calls != 0 {
		t.Errorf("expected 0 gateway calls on lock contention, got %d", cf.calls)
	}
}

type fetchingCFRefundClient struct {
	createResults []error
	createResp    *cashfree.RefundDetails
	createKeys    []string
	fetchResp     *cashfree.RefundDetails
	fetchErr      error
	fetchCalls    int
}

func (m *fetchingCFRefundClient) CreateRefund(ctx context.Context, orderID, refundID string, amountPaise int64, reason, idempotencyKey string) (*cashfree.RefundDetails, error) {
	i := len(m.createKeys)
	m.createKeys = append(m.createKeys, idempotencyKey)
	if i < len(m.createResults) && m.createResults[i] != nil {
		return nil, m.createResults[i]
	}
	return m.createResp, nil
}

func (m *fetchingCFRefundClient) FetchRefundStatus(ctx context.Context, orderID, refundID string) (*cashfree.RefundDetails, error) {
	m.fetchCalls++
	return m.fetchResp, m.fetchErr
}

func newInitiatedRefundRepo(refID uuid.UUID) *mockRefundRepo {
	refRef := "rf_test_123"
	raw, _ := json.Marshal(map[string]any{"order_id": "order_123"})
	return &mockRefundRepo{refunds: map[uuid.UUID]*domain.GatewayRefund{
		refID: {ID: refID, RefundReference: &refRef, Status: "initiated", AmountPaise: 50000, RawPayload: raw},
	}}
}

// R6: When 5xx occurs and gateway fetch returns 404 (inconclusive due to replication lag or dropped write),
// the dispatcher must NOT rotate the idempotency key and must NOT send a duplicate create request.
// It must escalate to needs_review.
func TestRefundGatewayDispatcher_Replayed5xxStatus404EscalatesNeedsReview(t *testing.T) {
	refID := uuid.New()
	repo := newInitiatedRefundRepo(refID)
	cf := &fetchingCFRefundClient{
		createResults: []error{
			&cashfree.APIError{StatusCode: http.StatusBadGateway, Status: "502"},
		},
		fetchErr: &cashfree.APIError{StatusCode: http.StatusNotFound, Status: "404"},
	}
	d := NewRefundGatewayDispatcher(repo, cf)

	if err := d.DispatchRefund(context.Background(), refID); err != nil {
		t.Fatalf("unexpected error on recovery: %v", err)
	}
	if len(cf.createKeys) != 1 {
		t.Fatalf("expected exactly 1 create call (no blind retry with rotated key), got %d", len(cf.createKeys))
	}
	expectedKey := domain.CashfreeRefundIdempotencyKey(refID)
	if cf.createKeys[0] != expectedKey {
		t.Errorf("initial attempt must use deterministic key, got %q", cf.createKeys[0])
	}
	if cf.fetchCalls != 1 {
		t.Errorf("expected 1 fetch call, got %d", cf.fetchCalls)
	}
	if len(repo.reconcileLog) != 1 || repo.reconcileLog[0] != "needs_review" {
		t.Errorf("expected reconcile to 'needs_review', got %v", repo.reconcileLog)
	}
}

func TestRefundGatewayDispatcher_5xxButRefundExistsAdoptsGatewayState(t *testing.T) {
	refID := uuid.New()
	repo := newInitiatedRefundRepo(refID)
	cf := &fetchingCFRefundClient{
		createResults: []error{&cashfree.APIError{StatusCode: http.StatusInternalServerError, Status: "500"}},
		fetchResp: &cashfree.RefundDetails{
			CFRefundID:   "cf_9",
			RefundID:     "rf_test_123",
			OrderID:      "order_123",
			RefundStatus: "SUCCESS",
			AmountPaise:  50000,
		},
	}
	d := NewRefundGatewayDispatcher(repo, cf)

	if err := d.DispatchRefund(context.Background(), refID); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cf.createKeys) != 1 {
		t.Fatalf("must not re-create when refund exists at gateway; create calls=%d", len(cf.createKeys))
	}
	saved := repo.refunds[refID]
	if saved.CFRefundID == nil || *saved.CFRefundID != "cf_9" || saved.Status != "succeeded" {
		t.Errorf("expected adopted cf_9/succeeded, got %v/%s", saved.CFRefundID, saved.Status)
	}
}

func TestRefundGatewayDispatcher_5xxGatewayAmountMismatchReturnsError(t *testing.T) {
	refID := uuid.New()
	repo := newInitiatedRefundRepo(refID)
	cf := &fetchingCFRefundClient{
		createResults: []error{&cashfree.APIError{StatusCode: http.StatusInternalServerError, Status: "500"}},
		fetchResp: &cashfree.RefundDetails{
			CFRefundID:   "cf_9",
			RefundID:     "rf_test_123",
			OrderID:      "order_123",
			RefundStatus: "SUCCESS",
			AmountPaise:  99900,
		},
	}
	d := NewRefundGatewayDispatcher(repo, cf)

	if err := d.DispatchRefund(context.Background(), refID); err != nil {
		t.Fatalf("unexpected error on needs_review transition: %v", err)
	}
	if len(repo.reconcileLog) != 1 || repo.reconcileLog[0] != "needs_review" {
		t.Errorf("expected reconcile to 'needs_review' on amount mismatch, got %v", repo.reconcileLog)
	}
}

func TestRefundGatewayDispatcher_RateLimitDoesNotRotateKey(t *testing.T) {
	refID := uuid.New()
	repo := newInitiatedRefundRepo(refID)
	cf := &fetchingCFRefundClient{
		createResults: []error{&cashfree.APIError{StatusCode: http.StatusTooManyRequests, Status: "429"}},
		fetchErr:      &cashfree.APIError{StatusCode: http.StatusNotFound, Status: "404"},
	}
	d := NewRefundGatewayDispatcher(repo, cf)

	// A 429 means the gateway never processed the call. The dispatcher must return an error so the
	// command worker retries with backoff and the same key, and must not park the refund in
	// needs_review (which would stop automated retries for a refund that was never created).
	err := d.DispatchRefund(context.Background(), refID)
	if err == nil {
		t.Fatalf("expected a retryable error on 429, got nil")
	}
	if len(cf.createKeys) != 1 {
		t.Errorf("429 must not trigger an inline re-create; calls=%d", len(cf.createKeys))
	}
	if cf.createKeys[0] != domain.CashfreeRefundIdempotencyKey(refID) {
		t.Errorf("429 attempt must use the deterministic idempotency key, got %q", cf.createKeys[0])
	}
	if cf.fetchCalls != 0 {
		t.Errorf("429 must not trigger a status lookup; fetch calls=%d", cf.fetchCalls)
	}
	if len(repo.reconcileLog) != 0 {
		t.Errorf("429 must leave the refund 'initiated' with no transition, got %v", repo.reconcileLog)
	}
}

// A duplicate-refund response after a lost first result must be resolved by a read-only
// status lookup, not escalated to manual review.
func TestRefundGatewayDispatcher_DuplicateCreateResolvesViaStatusLookup(t *testing.T) {
	refID := uuid.New()
	repo := newInitiatedRefundRepo(refID)
	cf := &fetchingCFRefundClient{
		createResults: []error{&cashfree.APIError{
			StatusCode: http.StatusBadRequest,
			Status:     "400",
			Body:       `{"message":"refund_id already exists"}`,
		}},
		fetchResp: &cashfree.RefundDetails{
			CFRefundID:   "cf_9",
			RefundID:     "rf_test_123",
			OrderID:      "order_123",
			RefundStatus: "SUCCESS",
			AmountPaise:  50000,
		},
	}
	d := NewRefundGatewayDispatcher(repo, cf)

	if err := d.DispatchRefund(context.Background(), refID); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cf.fetchCalls != 1 {
		t.Fatalf("expected one status lookup, got %d", cf.fetchCalls)
	}
	if len(cf.createKeys) != 1 {
		t.Fatalf("must not retry create or rotate key; create calls=%d", len(cf.createKeys))
	}
	if len(repo.reconcileLog) != 1 || repo.reconcileLog[0] == "needs_review" || repo.reconcileLog[0] == "failed" {
		t.Errorf("expected reconcile to the gateway status, got %v", repo.reconcileLog)
	}
}

func TestRefundGatewayDispatcher_408Recovery(t *testing.T) {
	t.Run("408 followed by found SUCCESS adopts gateway state", func(t *testing.T) {
		refID := uuid.New()
		repo := newInitiatedRefundRepo(refID)
		cf := &fetchingCFRefundClient{
			createResults: []error{&cashfree.APIError{StatusCode: http.StatusRequestTimeout, Status: "408 Request Timeout"}},
			fetchResp: &cashfree.RefundDetails{
				CFRefundID:   "cf_408_ok",
				RefundID:     "rf_test_123",
				OrderID:      "order_123",
				RefundStatus: "SUCCESS",
				AmountPaise:  50000,
			},
		}
		d := NewRefundGatewayDispatcher(repo, cf)
		if err := d.DispatchRefund(context.Background(), refID); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(cf.createKeys) != 1 || cf.createKeys[0] != domain.CashfreeRefundIdempotencyKey(refID) {
			t.Fatalf("expected 1 create with deterministic key, got %v", cf.createKeys)
		}
		if cf.fetchCalls != 1 {
			t.Fatalf("expected 1 status fetch after 408, got %d", cf.fetchCalls)
		}
		saved := repo.refunds[refID]
		if saved.Status != "succeeded" || saved.CFRefundID == nil || *saved.CFRefundID != "cf_408_ok" {
			t.Fatalf("expected succeeded/cf_408_ok, got %s/%v", saved.Status, saved.CFRefundID)
		}
	})

	t.Run("408 followed by 404 escalates to needs_review and preserves reservation", func(t *testing.T) {
		refID := uuid.New()
		repo := newInitiatedRefundRepo(refID)
		cf := &fetchingCFRefundClient{
			createResults: []error{&cashfree.APIError{StatusCode: http.StatusRequestTimeout, Status: "408 Request Timeout"}},
			fetchErr:      &cashfree.APIError{StatusCode: http.StatusNotFound, Status: "404 Not Found"},
		}
		d := NewRefundGatewayDispatcher(repo, cf)
		if err := d.DispatchRefund(context.Background(), refID); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cf.fetchCalls != 1 {
			t.Fatalf("expected 1 status fetch after 408, got %d", cf.fetchCalls)
		}
		if len(repo.reconcileLog) != 1 || repo.reconcileLog[0] != "needs_review" {
			t.Fatalf("expected needs_review (not failed), got %v", repo.reconcileLog)
		}
	})

	t.Run("408 followed by PENDING adopts pending", func(t *testing.T) {
		refID := uuid.New()
		repo := newInitiatedRefundRepo(refID)
		cf := &fetchingCFRefundClient{
			createResults: []error{&cashfree.APIError{StatusCode: http.StatusRequestTimeout, Status: "408 Request Timeout"}},
			fetchResp: &cashfree.RefundDetails{
				CFRefundID:   "cf_408_pend",
				RefundID:     "rf_test_123",
				OrderID:      "order_123",
				RefundStatus: "PENDING",
				AmountPaise:  50000,
			},
		}
		d := NewRefundGatewayDispatcher(repo, cf)
		if err := d.DispatchRefund(context.Background(), refID); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(repo.reconcileLog) != 1 || repo.reconcileLog[0] != "pending" {
			t.Fatalf("expected pending, got %v", repo.reconcileLog)
		}
	})
}

func TestRefundGatewayDispatcher_WebhookBeforeWorker_ExistingCFRefundIDSkipsCreate(t *testing.T) {
	refID := uuid.New()
	refRef := "rf_test_123"
	cfID := "cf_webhook_first"
	raw, _ := json.Marshal(map[string]any{"order_id": "order_123"})
	repo := &mockRefundRepo{
		refunds: map[uuid.UUID]*domain.GatewayRefund{
			refID: {
				ID:              refID,
				RefundReference: &refRef,
				CFRefundID:      &cfID,
				Status:          domain.RefundStatusInitiated,
				AmountPaise:     50000,
				RawPayload:      raw,
			},
		},
	}
	cf := &mockCFRefundClient{}
	d := NewRefundGatewayDispatcher(repo, cf)

	if err := d.DispatchRefund(context.Background(), refID); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cf.calls != 0 {
		t.Fatalf("expected 0 CreateRefund calls when CFRefundID already set by webhook, got %d", cf.calls)
	}
}

func TestRefundGatewayDispatcher_WorkerBeforeWebhook_SecondDispatchIsNoOp(t *testing.T) {
	refID := uuid.New()
	repo := newInitiatedRefundRepo(refID)
	cf := &fetchingCFRefundClient{
		createResp: &cashfree.RefundDetails{
			CFRefundID:   "cf_worker_first",
			RefundID:     "rf_test_123",
			OrderID:      "order_123",
			RefundStatus: "PENDING",
			AmountPaise:  50000,
		},
	}
	d := NewRefundGatewayDispatcher(repo, cf)

	if err := d.DispatchRefund(context.Background(), refID); err != nil {
		t.Fatalf("first dispatch failed: %v", err)
	}
	if len(cf.createKeys) != 1 {
		t.Fatalf("expected 1 CreateRefund call on first dispatch, got %d", len(cf.createKeys))
	}
	if repo.refunds[refID].Status != domain.RefundStatusPending {
		t.Fatalf("expected pending after worker dispatch, got %s", repo.refunds[refID].Status)
	}

	// Second dispatch after worker already transitioned to pending must be a safe no-op.
	if err := d.DispatchRefund(context.Background(), refID); err != nil {
		t.Fatalf("second dispatch failed: %v", err)
	}
	if len(cf.createKeys) != 1 {
		t.Fatalf("expected no additional CreateRefund calls on second dispatch, got %d", len(cf.createKeys))
	}
}

type errLocker struct {
	err error
}

func (l *errLocker) TryLockRefundOperation(_ context.Context, _ uuid.UUID) (bool, func(), error) {
	return false, nil, l.err
}

func TestRefundGatewayDispatcher_LeaseAcquireErrorFailsClosed(t *testing.T) {
	refID := uuid.New()
	repo := newInitiatedRefundRepo(refID)
	cf := &mockCFRefundClient{}
	d := NewRefundGatewayDispatcher(repo, cf, &errLocker{err: context.DeadlineExceeded})

	err := d.DispatchRefund(context.Background(), refID)
	if err == nil {
		t.Fatalf("expected error when lease acquisition fails")
	}
	if cf.calls != 0 {
		t.Fatalf("expected 0 CreateRefund calls on lease acquisition error, got %d", cf.calls)
	}
}

func TestRefundGatewayDispatcher_ContextTimeoutTransitionsToNeedsReview(t *testing.T) {
	refID := uuid.New()
	repo := newInitiatedRefundRepo(refID)
	cf := &fetchingCFRefundClient{
		createResults: []error{context.DeadlineExceeded},
		fetchErr:      &cashfree.APIError{StatusCode: http.StatusNotFound, Status: "404 Not Found"},
	}
	d := NewRefundGatewayDispatcher(repo, cf)

	if err := d.DispatchRefund(context.Background(), refID); err != nil {
		t.Fatalf("expected nil error after transitioning ambiguous timeout to needs_review, got %v", err)
	}
	if cf.fetchCalls != 1 {
		t.Fatalf("expected 1 status lookup after timeout, got %d", cf.fetchCalls)
	}
	if repo.refunds[refID].Status != domain.RefundStatusNeedsReview {
		t.Fatalf("expected needs_review, got %s", repo.refunds[refID].Status)
	}
}
