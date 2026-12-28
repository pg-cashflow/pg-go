package jobs

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
)

type stubIntentStale struct {
	list    []domain.PaymentIntent
	paid    uuid.UUID
	cfPaid  string
	touched int
}

func (s *stubIntentStale) ListStaleCreated(context.Context, time.Time) ([]domain.PaymentIntent, error) {
	return s.list, nil
}
func (s *stubIntentStale) MarkPaid(_ context.Context, id uuid.UUID, cfPaymentID string) error {
	s.paid = id
	s.cfPaid = cfPaymentID
	return nil
}
func (s *stubIntentStale) Touch(context.Context, uuid.UUID) error {
	s.touched++
	return nil
}

type stubDueByID map[uuid.UUID]*domain.Due

func (s stubDueByID) GetByID(_ context.Context, id uuid.UUID) (*domain.Due, error) {
	return s[id], nil
}

type stubCFFetch struct {
	ok     bool
	cfID   string
	ref    string
	amount int64
}

func (s stubCFFetch) FetchSuccessfulPayment(context.Context, string) (string, string, int64, bool, error) {
	return s.cfID, s.ref, s.amount, s.ok, nil
}

type stubSettle struct {
	n      int
	dueID  uuid.UUID
	amount int64
	txn    string
	err    error
}

func (s *stubSettle) GatewaySettle(_ context.Context, dueID uuid.UUID, amountPaise int64, txnID string, _ ...string) (*domain.Payment, error) {
	s.n++
	s.dueID = dueID
	s.amount = amountPaise
	s.txn = txnID
	if s.err != nil {
		return nil, s.err
	}
	return &domain.Payment{DueID: dueID, Amount: amountPaise, MatchedBy: domain.MatchedByCashfree}, nil
}

type pollStubOrderSettler struct {
	n       int
	orderID string
	cfID    string
	bankRef string
	amount  int64
	err     error
	intents *stubIntentStale
}

func (s *pollStubOrderSettler) SettleGatewayOrder(
	ctx context.Context,
	orderID string,
	cfPaymentID string,
	bankRef string,
	amountPaise int64,
	_ string,
	intent *domain.PaymentIntent,
	_ []byte,
) (payment.SettlementOutcome, error) {
	s.n++
	s.orderID = orderID
	s.cfID = cfPaymentID
	s.bankRef = bankRef
	s.amount = amountPaise
	if s.err != nil {
		return "", s.err
	}
	if s.intents != nil && intent != nil && cfPaymentID != "" {
		if amountPaise != intent.AmountPaise {
			return payment.OutcomeQuarantined, nil
		}
		_ = s.intents.MarkPaid(ctx, intent.ID, cfPaymentID)
	}
	return payment.OutcomeSettled, nil
}

func TestCashfreePollSettlesOpenDue(t *testing.T) {
	dueID := uuid.New()
	intentID := uuid.New()
	intents := &stubIntentStale{list: []domain.PaymentIntent{{
		ID: intentID, DueID: dueID, ProviderOrderID: "pg-X-1", Status: domain.IntentCreated, AmountPaise: 5000,
	}}}
	settler := &pollStubOrderSettler{intents: intents}
	job := &CashfreePollJob{
		Intents:      intents,
		Dues:         stubDueByID{dueID: &domain.Due{ID: dueID, Status: domain.DueStatusPending}},
		Client:       stubCFFetch{ok: true, cfID: "cf1", ref: "UTR1", amount: 5000},
		OrderSettler: settler,
		Now:          func() time.Time { return time.Now().UTC() },
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if settler.n != 1 || settler.bankRef != "UTR1" || settler.cfID != "cf1" || intents.cfPaid != "cf1" {
		t.Fatalf("settler=%+v paid=%s", settler, intents.cfPaid)
	}
	if intents.touched != 1 {
		t.Fatalf("touch=%d", intents.touched)
	}
}

func TestCashfreePollJob_SettlesAfterWebhookRejected(t *testing.T) {
	// Scenario: An inbound Cashfree webhook arrived with an anomaly (e.g. malformed currency or empty status),
	// causing the webhook handler to reject the payload and refuse immediate settlement.
	// The payment intent remains in 'created' status in the database.
	// When the reconciliation poll job runs, it detects the stale intent, contacts Cashfree directly,
	// confirms successful payment upstream, and settles the pending due.
	dueID := uuid.New()
	intentID := uuid.New()
	orderID := "pg-order-webhook-rejected-101"

	intents := &stubIntentStale{list: []domain.PaymentIntent{{
		ID:              intentID,
		DueID:           dueID,
		ProviderOrderID: orderID,
		Status:          domain.IntentCreated,
		AmountPaise:     750000,
	}}}
	settler := &pollStubOrderSettler{intents: intents}
	job := &CashfreePollJob{
		Intents:      intents,
		Dues:         stubDueByID{dueID: &domain.Due{ID: dueID, Status: domain.DueStatusPending}},
		Client:       stubCFFetch{ok: true, cfID: "cf_pay_998877", ref: "UTR_BANK_RECON_88", amount: 750000},
		OrderSettler: settler,
		Now:          func() time.Time { return time.Now().UTC() },
	}

	if err := job.Run(context.Background()); err != nil {
		t.Fatalf("job.Run failed: %v", err)
	}

	if settler.n != 1 {
		t.Fatalf("expected exactly 1 settlement invocation, got %d", settler.n)
	}
	if settler.orderID != orderID {
		t.Fatalf("expected settled orderID=%s, got %s", orderID, settler.orderID)
	}
	if settler.amount != 750000 {
		t.Fatalf("expected settled amount=750000, got %d", settler.amount)
	}
	if settler.bankRef != "UTR_BANK_RECON_88" {
		t.Fatalf("expected bankRef='UTR_BANK_RECON_88', got '%s'", settler.bankRef)
	}
	if intents.cfPaid != "cf_pay_998877" {
		t.Fatalf("expected intent marked paid with cf_pay_998877, got '%s'", intents.cfPaid)
	}
	if intents.touched != 1 {
		t.Fatalf("expected intent touched count=1, got %d", intents.touched)
	}
}

func TestCashfreePollRoutesMatchingCaptureForPaidDue(t *testing.T) {
	dueID := uuid.New()
	intents := &stubIntentStale{list: []domain.PaymentIntent{{
		ID: uuid.New(), DueID: dueID, ProviderOrderID: "pg-X-1", AmountPaise: 5000,
	}}}
	settler := &pollStubOrderSettler{intents: intents}
	job := &CashfreePollJob{
		Intents:      intents,
		Dues:         stubDueByID{dueID: &domain.Due{ID: dueID, Status: domain.DueStatusPaid}},
		Client:       stubCFFetch{ok: true, cfID: "cf1", amount: 5000},
		OrderSettler: settler,
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if settler.n != 1 {
		t.Fatalf("expected OrderSettler to handle paid due capture, n=%d", settler.n)
	}
	if settler.orderID != "pg-X-1" || settler.cfID != "cf1" || settler.amount != 5000 {
		t.Fatalf("unexpected settler args: %+v", settler)
	}
}

func TestCashfreePollNoopWithoutClient(t *testing.T) {
	job := &CashfreePollJob{Intents: &stubIntentStale{list: []domain.PaymentIntent{{ID: uuid.New()}}}}
	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestCashfreePollSkipsMarkPaidOnDueNotOpen(t *testing.T) {
	dueID := uuid.New()
	intents := &stubIntentStale{list: []domain.PaymentIntent{{
		ID: uuid.New(), DueID: dueID, ProviderOrderID: "pg-X-1", AmountPaise: 5000,
	}}}
	settler := &pollStubOrderSettler{err: payment.ErrDueNotOpen, intents: intents}
	job := &CashfreePollJob{
		Intents:      intents,
		Dues:         stubDueByID{dueID: &domain.Due{ID: dueID, Status: domain.DueStatusPending}},
		Client:       stubCFFetch{ok: true, cfID: "cf1", ref: "UTR1", amount: 5000},
		OrderSettler: settler,
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if intents.cfPaid != "" {
		t.Fatalf("must not MarkPaid when settlement errors, paid=%s", intents.cfPaid)
	}
	if intents.touched != 1 {
		t.Fatalf("touch=%d", intents.touched)
	}
}

func TestCashfreePollFailsClosedWithoutOrderSettler(t *testing.T) {
	dueID := uuid.New()
	intents := &stubIntentStale{list: []domain.PaymentIntent{{
		ID: uuid.New(), DueID: dueID, ProviderOrderID: "pg-X-1", AmountPaise: 5000,
	}}}
	settle := &stubSettle{}
	job := &CashfreePollJob{
		Intents: intents,
		Dues:    stubDueByID{dueID: &domain.Due{ID: dueID, Status: domain.DueStatusPending}},
		Client:  stubCFFetch{ok: true, cfID: "cf1", ref: "UTR1", amount: 5000},
		Settle:  settle,
	}
	if err := job.Run(context.Background()); err == nil {
		t.Fatal("expected error when OrderSettler is nil")
	}
	if settle.n != 0 || intents.cfPaid != "" {
		t.Fatalf("legacy Settle/MarkPaid must not run when OrderSettler is nil, settle=%d paid=%s", settle.n, intents.cfPaid)
	}
}

func TestCashfreePoll_DoesNotFallbackBankRefToCFPaymentID(t *testing.T) {
	dueID := uuid.New()
	intents := &stubIntentStale{list: []domain.PaymentIntent{{
		ID: uuid.New(), DueID: dueID, ProviderOrderID: "pg-X-2", AmountPaise: 5000,
	}}}
	settler := &pollStubOrderSettler{intents: intents}
	job := &CashfreePollJob{
		Intents:      intents,
		Dues:         stubDueByID{dueID: &domain.Due{ID: dueID, Status: domain.DueStatusPending}},
		Client:       stubCFFetch{ok: true, cfID: "cf_only_99", ref: "", amount: 5000},
		OrderSettler: settler,
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if settler.bankRef != "" {
		t.Fatalf("expected empty bankRef when bank_reference absent, got %q", settler.bankRef)
	}
	if settler.cfID != "cf_only_99" {
		t.Fatalf("expected cfID cf_only_99, got %q", settler.cfID)
	}
}

type stubRefundStale struct {
	list    []domain.GatewayRefund
	updated *domain.GatewayRefund
}

func (s *stubRefundStale) ListStaleNonTerminalRefunds(context.Context, time.Time) ([]domain.GatewayRefund, error) {
	return s.list, nil
}

func (s *stubRefundStale) CreateOrUpdateRefund(_ context.Context, ref *domain.GatewayRefund) error {
	s.updated = ref
	return nil
}

type stubRefundFetch struct {
	details *cashfree.RefundDetails
	err     error
}

func (s stubRefundFetch) FetchRefundStatus(_ context.Context, orderID, refundID string) (*cashfree.RefundDetails, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.details != nil && s.details.OrderID == "" {
		s.details.OrderID = orderID
	}
	return s.details, nil
}

func TestCashfreePollReconcilesStuckRefund(t *testing.T) {
	cfRefID := "cf_rf_99"
	refRef := "rf_dup_1"
	staleRef := domain.GatewayRefund{
		ID:              uuid.New(),
		CFRefundID:      &cfRefID,
		RefundReference: &refRef,
		RawPayload:      []byte(`{"order_id": "order_stuck_1"}`),
		Status:          "pending", // stuck!
		AmountPaise:     550000,
	}
	refundRepo := &stubRefundStale{list: []domain.GatewayRefund{staleRef}}
	refundClient := stubRefundFetch{
		details: &cashfree.RefundDetails{
			CFRefundID:   cfRefID,
			RefundID:     refRef,
			RefundStatus: "SUCCESS",
			AmountPaise:  550000,
		},
	}

	job := &CashfreePollJob{
		Refunds:      refundRepo,
		RefundClient: refundClient,
		RefundLocker: &c5SpyRefundLocker{},
		Now:          func() time.Time { return time.Now().UTC() },
	}

	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	if refundRepo.updated == nil || refundRepo.updated.Status != "succeeded" {
		t.Fatalf("expected stuck refund to transition to succeeded: %+v", refundRepo.updated)
	}
}

func TestCashfreePollReconcilesOnHoldRefund(t *testing.T) {
	cfRefID := "cf_rf_hold_1"
	refRef := "rf_dup_hold"
	staleRef := domain.GatewayRefund{
		ID:              uuid.New(),
		CFRefundID:      &cfRefID,
		RefundReference: &refRef,
		RawPayload:      []byte(`{"order_id": "order_hold_1"}`),
		Status:          "initiated",
		AmountPaise:     550000,
	}
	refundRepo := &stubRefundStale{list: []domain.GatewayRefund{staleRef}}
	refundClient := stubRefundFetch{
		details: &cashfree.RefundDetails{
			CFRefundID:   cfRefID,
			RefundID:     refRef,
			RefundStatus: "ONHOLD",
			AmountPaise:  550000,
		},
	}

	job := &CashfreePollJob{
		Refunds:      refundRepo,
		RefundClient: refundClient,
		RefundLocker: &c5SpyRefundLocker{},
		Now:          func() time.Time { return time.Now().UTC() },
	}

	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	if refundRepo.updated == nil || refundRepo.updated.Status != domain.RefundStatusOnHold {
		t.Fatalf("expected ONHOLD refund to transition to %s, got: %+v", domain.RefundStatusOnHold, refundRepo.updated)
	}
}

func TestCashfreePollSkipsAmountMismatch(t *testing.T) {
	dueID := uuid.New()
	intents := &stubIntentStale{list: []domain.PaymentIntent{{
		ID: uuid.New(), DueID: dueID, ProviderOrderID: "pg-X-1", AmountPaise: 5000,
	}}}
	settler := &pollStubOrderSettler{intents: intents}
	job := &CashfreePollJob{
		Intents:      intents,
		Dues:         stubDueByID{dueID: &domain.Due{ID: dueID, Status: domain.DueStatusPending}},
		Client:       stubCFFetch{ok: true, cfID: "cf1", amount: 9999},
		OrderSettler: settler,
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if settler.n != 1 || intents.cfPaid != "" {
		t.Fatalf("mismatch must delegate to OrderSettler without marking paid: n=%d paid=%s", settler.n, intents.cfPaid)
	}
}

type stubRefundReconciler struct {
	stubRefundStale
	reconciledID     uuid.UUID
	reconciledStatus string
}

func (s *stubRefundReconciler) ReconcileRefundTransition(_ context.Context, ref *domain.GatewayRefund, newStatus string) error {
	s.reconciledID = ref.ID
	s.reconciledStatus = newStatus
	ref.Status = newStatus
	s.updated = ref
	return nil
}

func (s *stubRefundReconciler) MarkRefundNeedsReviewIfInitiated(_ context.Context, refundID uuid.UUID) (bool, error) {
	for i := range s.list {
		if s.list[i].ID == refundID {
			if s.list[i].Status != domain.RefundStatusInitiated {
				return false, nil
			}
			s.list[i].Status = domain.RefundStatusNeedsReview
			s.reconciledID = refundID
			s.reconciledStatus = domain.RefundStatusNeedsReview
			return true, nil
		}
	}
	return false, nil
}

func (s *stubRefundReconciler) GetRefundDueIDs(_ context.Context, refundID uuid.UUID) ([]uuid.UUID, error) {
	return []uuid.UUID{uuid.MustParse("00000000-0000-0000-0000-000000000010")}, nil
}

type stubReferralClawback struct {
	reversedDueID     uuid.UUID
	reversedPaymentID uuid.UUID
}

func (s *stubReferralClawback) ReverseFirstRentPayment(_ context.Context, dueID, paymentID uuid.UUID) error {
	s.reversedDueID = dueID
	s.reversedPaymentID = paymentID
	return nil
}

func TestCashfreePollReconcilesStuckRefundWithReconciler(t *testing.T) {
	cfRefID := "cf_rf_rec_1"
	refRef := "rf_rec_1"
	refID := uuid.New()
	staleRef := domain.GatewayRefund{
		ID:              refID,
		CFRefundID:      &cfRefID,
		RefundReference: &refRef,
		RawPayload:      []byte(`{"order_id": "order_rec_1"}`),
		Status:          "pending",
		AmountPaise:     550000,
	}
	refundRepo := &stubRefundReconciler{
		stubRefundStale: stubRefundStale{list: []domain.GatewayRefund{staleRef}},
	}
	refundClient := stubRefundFetch{
		details: &cashfree.RefundDetails{
			CFRefundID:   cfRefID,
			RefundID:     refRef,
			RefundStatus: "SUCCESS",
			AmountPaise:  550000,
		},
	}

	job := &CashfreePollJob{
		Refunds:      refundRepo,
		RefundClient: refundClient,
		RefundLocker: &c5SpyRefundLocker{},
		Now:          func() time.Time { return time.Now().UTC() },
	}

	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	if refundRepo.reconciledID != refID || refundRepo.reconciledStatus != "succeeded" {
		t.Fatalf("expected ReconcileRefundTransition to be called with succeeded for %s, got id=%s status=%s", refID, refundRepo.reconciledID, refundRepo.reconciledStatus)
	}
}

func TestCashfreePollReconcilesStuckRefundClawsBackReferral(t *testing.T) {
	cfRefID := "cf_rf_rec_2"
	refRef := "rf_rec_2"
	refID := uuid.New()
	paymentID := uuid.New()
	expectedDueID := uuid.MustParse("00000000-0000-0000-0000-000000000010")
	staleRef := domain.GatewayRefund{
		ID:              refID,
		PaymentID:       paymentID,
		CFRefundID:      &cfRefID,
		RefundReference: &refRef,
		RawPayload:      []byte(`{"order_id": "order_rec_2"}`),
		Status:          "pending",
		AmountPaise:     550000,
	}
	refundRepo := &stubRefundReconciler{
		stubRefundStale: stubRefundStale{list: []domain.GatewayRefund{staleRef}},
	}
	refundClient := stubRefundFetch{
		details: &cashfree.RefundDetails{
			CFRefundID:   cfRefID,
			RefundID:     refRef,
			RefundStatus: "SUCCESS",
			AmountPaise:  550000,
		},
	}
	referralTracker := &stubReferralClawback{}

	job := &CashfreePollJob{
		Refunds:      refundRepo,
		RefundClient: refundClient,
		RefundLocker: &c5SpyRefundLocker{},
		Referrals:    referralTracker,
		Now:          func() time.Time { return time.Now().UTC() },
	}

	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	if referralTracker.reversedDueID != expectedDueID || referralTracker.reversedPaymentID != paymentID {
		t.Fatalf("expected referral reversal for due %s payment %s, got due=%s payment=%s",
			expectedDueID, paymentID, referralTracker.reversedDueID, referralTracker.reversedPaymentID)
	}
}

func TestCashfreePollReconcilesStuckInitiatedRefundToOnHoldOn404(t *testing.T) {
	refRef := "rf_orphan_1"
	refID := uuid.New()
	staleCreatedAt := time.Now().UTC().Add(-45 * time.Minute)
	staleRef := domain.GatewayRefund{
		ID:              refID,
		RefundReference: &refRef,
		RawPayload:      []byte(`{"order_id": "order_orphan_1"}`),
		Status:          "initiated",
		AmountPaise:     200000,
		CreatedAt:       staleCreatedAt,
	}
	refundRepo := &stubRefundReconciler{
		stubRefundStale: stubRefundStale{list: []domain.GatewayRefund{staleRef}},
	}
	refundClient := stubRefundFetch{
		err: &cashfree.APIError{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: "refund not found"},
	}

	job := &CashfreePollJob{
		Refunds:      refundRepo,
		RefundClient: refundClient,
		RefundLocker: &c5SpyRefundLocker{},
		Now:          func() time.Time { return time.Now().UTC() },
	}

	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	if refundRepo.reconciledID != refID || refundRepo.reconciledStatus != domain.RefundStatusNeedsReview {
		t.Fatalf("expected orphan initiated refund to reconcile to needs_review, got id=%s status=%s",
			refundRepo.reconciledID, refundRepo.reconciledStatus)
	}
}

func TestCashfreePollIgnores500With404InBody(t *testing.T) {
	refRef := "rf_server_err_1"
	refID := uuid.New()
	staleCreatedAt := time.Now().UTC().Add(-45 * time.Minute)
	staleRef := domain.GatewayRefund{
		ID:              refID,
		RefundReference: &refRef,
		RawPayload:      []byte(`{"order_id": "order_err_1"}`),
		Status:          "initiated",
		AmountPaise:     200000,
		CreatedAt:       staleCreatedAt,
	}
	refundRepo := &stubRefundReconciler{
		stubRefundStale: stubRefundStale{list: []domain.GatewayRefund{staleRef}},
	}
	// Gateway returns 500 error containing "404" in error body text
	refundClient := stubRefundFetch{
		err: &cashfree.APIError{
			StatusCode: http.StatusInternalServerError,
			Status:     "500 Internal Server Error",
			Body:       "upstream database error: entity 404 query failed",
		},
	}

	job := &CashfreePollJob{
		Refunds:      refundRepo,
		RefundClient: refundClient,
		RefundLocker: &c5SpyRefundLocker{},
		Now:          func() time.Time { return time.Now().UTC() },
	}

	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	if refundRepo.reconciledID != uuid.Nil || refundRepo.reconciledStatus != "" {
		t.Fatalf("500 with 404 in body must not reconcile refund to failed, got id=%s status=%s",
			refundRepo.reconciledID, refundRepo.reconciledStatus)
	}
}

func TestCashfreePollLeavesInitiatedRefundWhenOrderIDEmpty(t *testing.T) {
	refRef := "rf_no_order_1"
	refID := uuid.New()
	staleCreatedAt := time.Now().UTC().Add(-45 * time.Minute)
	staleRef := domain.GatewayRefund{
		ID:              refID,
		RefundReference: &refRef,
		Status:          "initiated",
		AmountPaise:     200000,
		CreatedAt:       staleCreatedAt,
	}
	refundRepo := &stubRefundReconciler{
		stubRefundStale: stubRefundStale{list: []domain.GatewayRefund{staleRef}},
	}
	refundClient := stubRefundFetch{
		err: &cashfree.APIError{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: "not found"},
	}

	job := &CashfreePollJob{
		Refunds:      refundRepo,
		RefundClient: refundClient,
		RefundLocker: &c5SpyRefundLocker{},
		Now:          func() time.Time { return time.Now().UTC() },
	}

	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	if refundRepo.reconciledID != uuid.Nil || refundRepo.reconciledStatus != "" {
		t.Fatalf("refund with empty orderID must not be marked failed, got id=%s status=%s",
			refundRepo.reconciledID, refundRepo.reconciledStatus)
	}
}

type stubRefundResubmitClient struct {
	fetchDetails *cashfree.RefundDetails
	fetchErr     error
	createCalls  int
	lastOrderID  string
	lastRefundID string
	lastAmount   int64
	lastReason   string
	lastIdempKey string
	createdResp  *cashfree.RefundDetails
	createErr    error
}

func (s *stubRefundResubmitClient) FetchRefundStatus(context.Context, string, string) (*cashfree.RefundDetails, error) {
	if s.createCalls > 0 && s.fetchDetails != nil {
		return s.fetchDetails, nil
	}
	return s.fetchDetails, s.fetchErr
}

func (s *stubRefundResubmitClient) CreateRefund(_ context.Context, orderID, refundID string, amountPaise int64, reason, idempotencyKey string) (*cashfree.RefundDetails, error) {
	s.createCalls++
	s.lastOrderID = orderID
	s.lastRefundID = refundID
	s.lastAmount = amountPaise
	s.lastReason = reason
	s.lastIdempKey = idempotencyKey
	return s.createdResp, s.createErr
}

func TestCashfreePollInitiated404WithinGraceWindowDoesNotReconcile(t *testing.T) {
	refRef := "rf_resubmit_1"
	refID := uuid.New()
	cfRefID := "cf_rf_resubmitted_999"
	staleCreatedAt := time.Now().UTC().Add(-5 * time.Minute)
	staleRef := domain.GatewayRefund{
		ID:              refID,
		RefundReference: &refRef,
		RawPayload:      []byte(`{"order_id": "order_resubmit_1"}`),
		Status:          "initiated",
		AmountPaise:     150000,
		Reason:          "Tenant early deposit return",
		CreatedAt:       staleCreatedAt,
	}
	refundRepo := &stubRefundReconciler{
		stubRefundStale: stubRefundStale{list: []domain.GatewayRefund{staleRef}},
	}
	resubmitClient := &stubRefundResubmitClient{
		fetchErr: &cashfree.APIError{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: "refund not found"},
		createdResp: &cashfree.RefundDetails{
			CFRefundID:   cfRefID,
			OrderID:      "order_resubmit_1",
			RefundID:     refRef,
			RefundStatus: "SUCCESS",
			AmountPaise:  150000,
		},
	}

	job := &CashfreePollJob{
		Refunds:      refundRepo,
		RefundClient: resubmitClient,
		RefundLocker: &c5SpyRefundLocker{},
		Now:          func() time.Time { return time.Now().UTC() },
	}

	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	if resubmitClient.createCalls != 0 {
		t.Fatalf("expected 0 CreateRefund calls from poller, got %d", resubmitClient.createCalls)
	}
	if refundRepo.reconciledID != uuid.Nil || refundRepo.reconciledStatus != "" {
		t.Fatalf("expected refund within grace window to remain unchanged, got id=%s status=%s",
			refundRepo.reconciledID, refundRepo.reconciledStatus)
	}
}

type stubRefundAlerter struct {
	calls []struct {
		refundID    string
		orderID     string
		amountPaise int64
		reason      string
		age         time.Duration
	}
}

func (s *stubRefundAlerter) NotifyRefundStuck(ctx context.Context, refundID, orderID string, amountPaise int64, reason string, age time.Duration) error {
	s.calls = append(s.calls, struct {
		refundID    string
		orderID     string
		amountPaise int64
		reason      string
		age         time.Duration
	}{refundID: refundID, orderID: orderID, amountPaise: amountPaise, reason: reason, age: age})
	return nil
}

func TestCashfreePollInitiated404BeyondGracePeriodReconcilesToNeedsReview(t *testing.T) {
	refRef := "rf_resubmit_2"
	refID := uuid.New()
	staleCreatedAt := time.Now().UTC().Add(-20 * time.Minute)
	staleRef := domain.GatewayRefund{
		ID:              refID,
		RefundReference: &refRef,
		RawPayload:      []byte(`{"order_id": "order_resubmit_2"}`),
		Status:          "initiated",
		AmountPaise:     150000,
		Reason:          "Tenant early deposit return",
		CreatedAt:       staleCreatedAt,
	}
	refundRepo := &stubRefundReconciler{
		stubRefundStale: stubRefundStale{list: []domain.GatewayRefund{staleRef}},
	}
	resubmitClient := &stubRefundResubmitClient{
		fetchErr: &cashfree.APIError{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: "refund not found"},
	}

	alerter := &stubRefundAlerter{}
	job := &CashfreePollJob{
		Refunds:       refundRepo,
		RefundClient:  resubmitClient,
		RefundLocker:  &c5SpyRefundLocker{},
		RefundAlerter: alerter,
		Now:           func() time.Time { return time.Now().UTC() },
	}

	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	if resubmitClient.createCalls != 0 {
		t.Fatalf("expected 0 CreateRefund calls from poller, got %d", resubmitClient.createCalls)
	}
	if refundRepo.reconciledID != refID || refundRepo.reconciledStatus != domain.RefundStatusNeedsReview {
		t.Fatalf("expected refund beyond 15m grace window to reconcile to needs_review, got id=%s status=%s",
			refundRepo.reconciledID, refundRepo.reconciledStatus)
	}
	if len(alerter.calls) != 1 || alerter.calls[0].refundID != refRef {
		t.Fatalf("expected 1 stuck alert for %s, got %d calls", refRef, len(alerter.calls))
	}
}

func TestCashfreePollReconcilesRejectedRefundToFailed(t *testing.T) {
	refRef := "rf_rejected_1"
	refID := uuid.New()
	cfRefID := "cf_rf_rejected_1"
	staleCreatedAt := time.Now().UTC().Add(-5 * time.Minute)
	staleRef := domain.GatewayRefund{
		ID:              refID,
		RefundReference: &refRef,
		RawPayload:      []byte(`{"order_id": "order_rej_1"}`),
		Status:          "pending",
		AmountPaise:     200000,
		Reason:          "Deposit return",
		CreatedAt:       staleCreatedAt,
	}
	refundRepo := &stubRefundReconciler{
		stubRefundStale: stubRefundStale{list: []domain.GatewayRefund{staleRef}},
	}
	client := &stubRefundFetch{
		details: &cashfree.RefundDetails{
			CFRefundID:   cfRefID,
			RefundID:     refRef,
			RefundStatus: "REJECTED",
			AmountPaise:  200000,
		},
	}

	job := &CashfreePollJob{
		Refunds:      refundRepo,
		RefundClient: client,
		RefundLocker: &c5SpyRefundLocker{},
		Now:          func() time.Time { return time.Now().UTC() },
	}

	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	if refundRepo.reconciledID != refID || refundRepo.reconciledStatus != "failed" {
		t.Fatalf("expected rejected refund to reconcile to failed, got id=%s status=%s",
			refundRepo.reconciledID, refundRepo.reconciledStatus)
	}
}

type stubCounting429Client struct {
	calls int
}

func (s *stubCounting429Client) FetchRefundStatus(context.Context, string, string) (*cashfree.RefundDetails, error) {
	s.calls++
	return nil, &cashfree.APIError{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests"}
}

func TestCashfreePollStopsOn429RateLimit(t *testing.T) {
	refRef1 := "rf_429_1"
	ref1 := domain.GatewayRefund{
		ID:              uuid.New(),
		RefundReference: &refRef1,
		RawPayload:      []byte(`{"order_id": "order_429_1"}`),
		Status:          "pending",
		AmountPaise:     10000,
	}
	refRef2 := "rf_429_2"
	ref2 := domain.GatewayRefund{
		ID:              uuid.New(),
		RefundReference: &refRef2,
		RawPayload:      []byte(`{"order_id": "order_429_2"}`),
		Status:          "pending",
		AmountPaise:     20000,
	}

	countingClient := &stubCounting429Client{}
	refundRepo := &stubRefundReconciler{
		stubRefundStale: stubRefundStale{list: []domain.GatewayRefund{ref1, ref2}},
	}

	job := &CashfreePollJob{
		Refunds:      refundRepo,
		RefundClient: countingClient,
		RefundLocker: &c5SpyRefundLocker{},
		Now:          func() time.Time { return time.Now().UTC() },
	}

	if err := job.Run(context.Background()); err != nil {
		t.Fatalf("expected nil on 429 rate limit backoff, got: %v", err)
	}

	if countingClient.calls != 1 {
		t.Fatalf("expected exactly 1 call before rate limit abort, got: %d", countingClient.calls)
	}
}

func TestCashfreePoll_RejectsOrderIDMismatch(t *testing.T) {
	refRef := "rf_test_oid_mismatch"
	ref := domain.GatewayRefund{
		ID:              uuid.New(),
		RefundReference: &refRef,
		RawPayload:      []byte(`{"order_id": "order_expected_123"}`),
		Status:          "initiated",
		AmountPaise:     50000,
	}
	refundRepo := &stubRefundReconciler{
		stubRefundStale: stubRefundStale{list: []domain.GatewayRefund{ref}},
	}
	refundClient := stubRefundFetch{
		details: &cashfree.RefundDetails{
			OrderID:      "order_different_999",
			RefundID:     refRef,
			CFRefundID:   "cf_rf_mismatch_1",
			RefundStatus: "SUCCESS",
			AmountPaise:  50000,
		},
	}
	job := &CashfreePollJob{
		Refunds:      refundRepo,
		RefundClient: refundClient,
		RefundLocker: &c5SpyRefundLocker{},
		Now:          func() time.Time { return time.Now().UTC() },
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if refundRepo.reconciledStatus != "" || refundRepo.updated != nil {
		t.Fatalf("expected no refund mutation on order_id mismatch, got status=%q updated=%+v", refundRepo.reconciledStatus, refundRepo.updated)
	}
}

func TestCashfreePoll_RejectsRefundIDMismatch(t *testing.T) {
	refRef := "rf_test_ref_expected"
	ref := domain.GatewayRefund{
		ID:              uuid.New(),
		RefundReference: &refRef,
		RawPayload:      []byte(`{"order_id": "order_123"}`),
		Status:          "initiated",
		AmountPaise:     50000,
	}
	refundRepo := &stubRefundReconciler{
		stubRefundStale: stubRefundStale{list: []domain.GatewayRefund{ref}},
	}
	refundClient := stubRefundFetch{
		details: &cashfree.RefundDetails{
			OrderID:      "order_123",
			RefundID:     "rf_different_456",
			CFRefundID:   "cf_rf_mismatch_2",
			RefundStatus: "SUCCESS",
			AmountPaise:  50000,
		},
	}
	job := &CashfreePollJob{
		Refunds:      refundRepo,
		RefundClient: refundClient,
		RefundLocker: &c5SpyRefundLocker{},
		Now:          func() time.Time { return time.Now().UTC() },
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if refundRepo.reconciledStatus != "" || refundRepo.updated != nil {
		t.Fatalf("expected no refund mutation on refund_id mismatch, got status=%q updated=%+v", refundRepo.reconciledStatus, refundRepo.updated)
	}
}

func TestCashfreePoll_RejectsAmountMismatch(t *testing.T) {
	refRef := "rf_test_amt_mismatch"
	ref := domain.GatewayRefund{
		ID:              uuid.New(),
		RefundReference: &refRef,
		RawPayload:      []byte(`{"order_id": "order_123"}`),
		Status:          "initiated",
		AmountPaise:     50000,
	}
	refundRepo := &stubRefundReconciler{
		stubRefundStale: stubRefundStale{list: []domain.GatewayRefund{ref}},
	}
	refundClient := stubRefundFetch{
		details: &cashfree.RefundDetails{
			OrderID:      "order_123",
			RefundID:     refRef,
			CFRefundID:   "cf_rf_mismatch_3",
			RefundStatus: "SUCCESS",
			AmountPaise:  40000, // mismatch!
		},
	}
	job := &CashfreePollJob{
		Refunds:      refundRepo,
		RefundClient: refundClient,
		RefundLocker: &c5SpyRefundLocker{},
		Now:          func() time.Time { return time.Now().UTC() },
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if refundRepo.reconciledStatus != "" || refundRepo.updated != nil {
		t.Fatalf("expected no refund mutation on amount mismatch, got status=%q updated=%+v", refundRepo.reconciledStatus, refundRepo.updated)
	}
}

func TestCashfreePoll_RejectsCFRefundIDMismatch(t *testing.T) {
	refRef := "rf_test_cfid_mismatch"
	storedCFID := "cf_existing_111"
	ref := domain.GatewayRefund{
		ID:              uuid.New(),
		RefundReference: &refRef,
		CFRefundID:      &storedCFID,
		RawPayload:      []byte(`{"order_id": "order_123"}`),
		Status:          "initiated",
		AmountPaise:     50000,
	}
	refundRepo := &stubRefundReconciler{
		stubRefundStale: stubRefundStale{list: []domain.GatewayRefund{ref}},
	}
	refundClient := stubRefundFetch{
		details: &cashfree.RefundDetails{
			OrderID:      "order_123",
			RefundID:     refRef,
			CFRefundID:   "cf_different_222", // mismatch against stored!
			RefundStatus: "SUCCESS",
			AmountPaise:  50000,
		},
	}
	job := &CashfreePollJob{
		Refunds:      refundRepo,
		RefundClient: refundClient,
		RefundLocker: &c5SpyRefundLocker{},
		Now:          func() time.Time { return time.Now().UTC() },
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if refundRepo.reconciledStatus != "" || refundRepo.updated != nil {
		t.Fatalf("expected no refund mutation on cf_refund_id mismatch, got status=%q updated=%+v", refundRepo.reconciledStatus, refundRepo.updated)
	}
}

func TestCashfreePoll_PersistsDiscoveredCFRefundIDWhenStatusUnchanged(t *testing.T) {
	refRef := "rf_test_discover_cfid"
	ref := domain.GatewayRefund{
		ID:              uuid.New(),
		RefundReference: &refRef,
		CFRefundID:      nil, // not yet populated locally
		RawPayload:      []byte(`{"order_id": "order_123"}`),
		Status:          "pending",
		AmountPaise:     50000,
	}
	refundRepo := &stubRefundStale{list: []domain.GatewayRefund{ref}}
	refundClient := stubRefundFetch{
		details: &cashfree.RefundDetails{
			OrderID:      "order_123",
			RefundID:     refRef,
			CFRefundID:   "cf_discovered_777",
			RefundStatus: "PENDING", // status is unchanged ("pending" == "pending")
			AmountPaise:  50000,
		},
	}
	job := &CashfreePollJob{
		Refunds:      refundRepo,
		RefundClient: refundClient,
		RefundLocker: &c5SpyRefundLocker{},
		Now:          func() time.Time { return time.Now().UTC() },
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if refundRepo.updated == nil {
		t.Fatalf("expected refund to be persisted with newly discovered cf_refund_id")
	}
	if refundRepo.updated.CFRefundID == nil || *refundRepo.updated.CFRefundID != "cf_discovered_777" {
		t.Fatalf("expected cf_refund_id to be cf_discovered_777, got: %v", refundRepo.updated.CFRefundID)
	}
}

func TestCashfreePollStuckBeyond72HoursAlertsOperator(t *testing.T) {
	refRef := "rf_stuck_72h"
	refID := uuid.New()
	staleCreatedAt := time.Now().UTC().Add(-75 * time.Hour)
	staleRef := domain.GatewayRefund{
		ID:              refID,
		RefundReference: &refRef,
		RawPayload:      []byte(`{"order_id": "order_stuck_72h"}`),
		Status:          "pending",
		AmountPaise:     200000,
		Reason:          "Deposit return",
		CreatedAt:       staleCreatedAt,
	}
	refundRepo := &stubRefundStale{list: []domain.GatewayRefund{staleRef}}
	refundClient := stubRefundFetch{
		details: &cashfree.RefundDetails{
			OrderID:      "order_stuck_72h",
			RefundID:     refRef,
			CFRefundID:   "cf_stuck_72h",
			RefundStatus: "PENDING",
			AmountPaise:  200000,
		},
	}
	alerter := &stubRefundAlerter{}
	job := &CashfreePollJob{
		Refunds:       refundRepo,
		RefundClient:  refundClient,
		RefundLocker:  &c5SpyRefundLocker{},
		RefundAlerter: alerter,
		Now:           func() time.Time { return time.Now().UTC() },
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(alerter.calls) != 1 || alerter.calls[0].refundID != refRef {
		t.Fatalf("expected 1 critical alert for stuck refund, got %d", len(alerter.calls))
	}
}

var _ GatewaySettler = (*payment.Service)(nil)

type c5ConcurrentRefundRepo struct {
	mu      sync.Mutex
	refund  domain.GatewayRefund
	history []string
}

func (r *c5ConcurrentRefundRepo) ListStaleNonTerminalRefunds(_ context.Context, _ time.Time) ([]domain.GatewayRefund, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return []domain.GatewayRefund{r.refund}, nil
}

func (r *c5ConcurrentRefundRepo) CreateOrUpdateRefund(_ context.Context, ref *domain.GatewayRefund) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	merged := domain.MergeRefundStatus(r.refund.Status, ref.Status)
	r.refund.Status = merged
	ref.Status = merged
	r.history = append(r.history, merged)
	return nil
}

func (r *c5ConcurrentRefundRepo) ReconcileRefundTransition(_ context.Context, ref *domain.GatewayRefund, newStatus string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Mirrors PaymentRepo.CreateOrUpdateRefund / domain.MergeRefundStatus:
	// terminal statuses are protected, but non-terminal statuses accept incoming values.
	merged := domain.MergeRefundStatus(r.refund.Status, newStatus)
	r.refund.Status = merged
	if ref.CFRefundID != nil {
		idCopy := *ref.CFRefundID
		r.refund.CFRefundID = &idCopy
	}
	ref.Status = merged
	r.history = append(r.history, merged)
	return nil
}

func (r *c5ConcurrentRefundRepo) status() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.refund.Status
}

func (r *c5ConcurrentRefundRepo) MarkRefundNeedsReviewIfInitiated(_ context.Context, refundID uuid.UUID) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refund.ID != refundID || r.refund.Status != domain.RefundStatusInitiated {
		return false, nil
	}
	r.refund.Status = domain.RefundStatusNeedsReview
	r.history = append(r.history, domain.RefundStatusNeedsReview)
	return true, nil
}

type c5SpyRefundLocker struct {
	mu    sync.Mutex
	held  bool
	calls int
}

func (l *c5SpyRefundLocker) TryLockRefundOperation(_ context.Context, _ uuid.UUID) (bool, func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	if l.held {
		return false, func() {}, nil
	}
	l.held = true
	return true, func() {
		l.mu.Lock()
		l.held = false
		l.mu.Unlock()
	}, nil
}

type c5Barrier404Client struct {
	observed404   chan struct{}
	allowContinue chan struct{}
}

func (c *c5Barrier404Client) FetchRefundStatus(_ context.Context, _, _ string) (*cashfree.RefundDetails, error) {
	close(c.observed404)
	<-c.allowContinue
	return nil, &cashfree.APIError{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: "refund not found"}
}

func TestCashfreePoll_ConcurrentDispatchPreventsStaleNeedsReviewOverwrite(t *testing.T) {
	refID := uuid.New()
	refRef := "rf_c5_2"
	now := time.Now().UTC()

	repo := &c5ConcurrentRefundRepo{
		refund: domain.GatewayRefund{
			ID:              refID,
			RefundReference: &refRef,
			RawPayload:      []byte(`{"order_id":"order_c5_2"}`),
			Status:          domain.RefundStatusInitiated,
			AmountPaise:     200000,
			CreatedAt:       now.Add(-45 * time.Minute),
		},
	}
	locker := &c5SpyRefundLocker{}
	client := &c5Barrier404Client{
		observed404:   make(chan struct{}),
		allowContinue: make(chan struct{}),
	}

	job := &CashfreePollJob{
		Refunds:      repo,
		RefundClient: client,
		RefundLocker: locker,
		Now:          func() time.Time { return now },
	}

	pollDone := make(chan error, 1)
	go func() {
		pollDone <- job.Run(context.Background())
	}()

	// Deterministic barrier: wait until poller has observed the stale 404 from Cashfree.
	<-client.observed404

	// Dispatcher or webhook completes and transitions the refund to 'pending' with a CFRefundID.
	cfID := "cf_refund_accepted_1"
	if err := repo.ReconcileRefundTransition(context.Background(), &domain.GatewayRefund{
		ID:         refID,
		CFRefundID: &cfID,
	}, domain.RefundStatusPending); err != nil {
		t.Fatalf("webhook/dispatcher reconcile failed: %v", err)
	}

	// Release poller to attempt its stale needs_review transition.
	close(client.allowContinue)

	if err := <-pollDone; err != nil {
		t.Fatalf("poll job returned error: %v", err)
	}

	locker.mu.Lock()
	lockCalls := locker.calls
	locker.mu.Unlock()
	if lockCalls == 0 {
		t.Errorf("C5-2: CashfreePollJob.pollSingleRefund never called RefundLocker.TryLockRefundOperation")
	}

	if got := repo.status(); got != domain.RefundStatusPending {
		t.Fatalf("C5-2: stale 404 poller overwrote newer %q state with %q (history=%v)",
			domain.RefundStatusPending, got, repo.history)
	}
}

type c5CountingFetchClient struct {
	calls int
}

func (c *c5CountingFetchClient) FetchRefundStatus(_ context.Context, _, _ string) (*cashfree.RefundDetails, error) {
	c.calls++
	return nil, &cashfree.APIError{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: "refund not found"}
}

func TestCashfreePoll_SkipsRefundWhenLeaseHeld(t *testing.T) {
	refID := uuid.New()
	refRef := "rf_c5_2_lease_held"
	now := time.Now().UTC()

	repo := &c5ConcurrentRefundRepo{
		refund: domain.GatewayRefund{
			ID:              refID,
			RefundReference: &refRef,
			RawPayload:      []byte(`{"order_id":"order_c5_2_lease"}`),
			Status:          domain.RefundStatusInitiated,
			AmountPaise:     200000,
			CreatedAt:       now.Add(-45 * time.Minute),
		},
	}
	locker := &c5SpyRefundLocker{held: true}
	client := &c5CountingFetchClient{}

	job := &CashfreePollJob{
		Refunds:      repo,
		RefundClient: client,
		RefundLocker: locker,
		Now:          func() time.Time { return now },
	}

	if err := job.Run(context.Background()); err != nil {
		t.Fatalf("poll job returned error: %v", err)
	}

	locker.mu.Lock()
	lockCalls := locker.calls
	locker.mu.Unlock()
	if lockCalls != 1 {
		t.Errorf("C5-2: expected 1 TryLockRefundOperation call, got %d", lockCalls)
	}
	if client.calls != 0 {
		t.Errorf("C5-2: expected 0 Cashfree FetchRefundStatus calls when lease is held, got %d", client.calls)
	}
	if got := repo.status(); got != domain.RefundStatusInitiated {
		t.Fatalf("C5-2: expected refund status to remain %q when lease is held, got %q (history=%v)",
			domain.RefundStatusInitiated, got, repo.history)
	}
}

func TestCashfreePoll_AllowsNeedsReviewToPendingFromProviderConfirmation(t *testing.T) {
	refID := uuid.New()
	refRef := "rf_c5_2_recover"
	now := time.Now().UTC()

	repo := &c5ConcurrentRefundRepo{
		refund: domain.GatewayRefund{
			ID:              refID,
			RefundReference: &refRef,
			RawPayload:      []byte(`{"order_id":"order_c5_2_recover"}`),
			Status:          domain.RefundStatusNeedsReview,
			AmountPaise:     200000,
			CreatedAt:       now.Add(-45 * time.Minute),
		},
	}
	locker := &c5SpyRefundLocker{}
	client := stubRefundFetch{
		details: &cashfree.RefundDetails{
			OrderID:      "order_c5_2_recover",
			RefundID:     refRef,
			CFRefundID:   "cf_recover_1",
			RefundStatus: "PENDING",
			AmountPaise:  200000,
		},
	}

	job := &CashfreePollJob{
		Refunds:      repo,
		RefundClient: client,
		RefundLocker: locker,
		Now:          func() time.Time { return now },
	}

	if err := job.Run(context.Background()); err != nil {
		t.Fatalf("poll job returned error: %v", err)
	}
	if got := repo.status(); got != domain.RefundStatusPending {
		t.Fatalf("C5-2: expected needs_review -> pending from provider confirmation, got %q", got)
	}
}

func TestCashfreePoll_FailsClosedWhenRefundLockerMissing(t *testing.T) {
	refID := uuid.New()
	refRef := "rf_c5_2_no_locker"
	now := time.Now().UTC()

	repo := &c5ConcurrentRefundRepo{
		refund: domain.GatewayRefund{
			ID:              refID,
			RefundReference: &refRef,
			RawPayload:      []byte(`{"order_id":"order_c5_2_no_locker"}`),
			Status:          domain.RefundStatusInitiated,
			AmountPaise:     200000,
			CreatedAt:       now.Add(-45 * time.Minute),
		},
	}
	client := &c5CountingFetchClient{}

	job := &CashfreePollJob{
		Refunds:      repo,
		RefundClient: client,
		RefundLocker: nil,
		Now:          func() time.Time { return now },
	}

	err := job.Run(context.Background())
	if err == nil {
		t.Fatal("C5-2-A: expected error when RefundLocker is nil")
	}
	if client.calls != 0 {
		t.Fatalf("C5-2-A: expected 0 Cashfree FetchRefundStatus calls when RefundLocker is nil, got %d", client.calls)
	}
	if got := repo.status(); got != domain.RefundStatusInitiated {
		t.Fatalf("C5-2-A: expected status to remain %q, got %q", domain.RefundStatusInitiated, got)
	}
}

type c5RepoWithoutMarker struct {
	list           []domain.GatewayRefund
	reconcileCalls int
}

func (r *c5RepoWithoutMarker) ListStaleNonTerminalRefunds(_ context.Context, _ time.Time) ([]domain.GatewayRefund, error) {
	return r.list, nil
}

func (r *c5RepoWithoutMarker) CreateOrUpdateRefund(_ context.Context, _ *domain.GatewayRefund) error {
	r.reconcileCalls++
	return nil
}

func (r *c5RepoWithoutMarker) ReconcileRefundTransition(_ context.Context, _ *domain.GatewayRefund, _ string) error {
	r.reconcileCalls++
	return nil
}

func TestCashfreePoll_FailsClosedWhenNeedsReviewMarkerMissing(t *testing.T) {
	refID := uuid.New()
	refRef := "rf_c5_2_no_marker"
	now := time.Now().UTC()

	repo := &c5RepoWithoutMarker{
		list: []domain.GatewayRefund{
			{
				ID:              refID,
				RefundReference: &refRef,
				RawPayload:      []byte(`{"order_id":"order_c5_2_no_marker"}`),
				Status:          domain.RefundStatusInitiated,
				AmountPaise:     200000,
				CreatedAt:       now.Add(-45 * time.Minute),
			},
		},
	}
	locker := &c5SpyRefundLocker{}
	client := &c5CountingFetchClient{}

	job := &CashfreePollJob{
		Refunds:      repo,
		RefundClient: client,
		RefundLocker: locker,
		Now:          func() time.Time { return now },
	}

	err := job.Run(context.Background())
	if err == nil {
		t.Fatal("C5-2-B: expected error when refund store does not implement RefundNeedsReviewMarker")
	}
	if repo.reconcileCalls != 0 {
		t.Fatalf("C5-2-B: expected 0 fallback ReconcileRefundTransition/CreateOrUpdateRefund calls, got %d", repo.reconcileCalls)
	}
}

type c5ErroringRefundLocker struct {
	errByID map[uuid.UUID]error
}

func (l *c5ErroringRefundLocker) TryLockRefundOperation(_ context.Context, refundID uuid.UUID) (bool, func(), error) {
	if err, ok := l.errByID[refundID]; ok {
		return false, nil, err
	}
	return true, func() {}, nil
}

func TestCashfreePoll_ReturnsErrorOnLockerDatabaseError(t *testing.T) {
	refID := uuid.New()
	refRef := "rf_c5_2c_lock_err"
	now := time.Now().UTC()

	repo := &c5ConcurrentRefundRepo{
		refund: domain.GatewayRefund{
			ID:              refID,
			RefundReference: &refRef,
			RawPayload:      []byte(`{"order_id":"order_c5_2c"}`),
			Status:          domain.RefundStatusInitiated,
			AmountPaise:     200000,
			CreatedAt:       now.Add(-45 * time.Minute),
		},
	}
	dbErr := errors.New("db connection refused")
	locker := &c5ErroringRefundLocker{errByID: map[uuid.UUID]error{refID: dbErr}}
	client := &c5CountingFetchClient{}

	job := &CashfreePollJob{
		Refunds:      repo,
		RefundClient: client,
		RefundLocker: locker,
		Now:          func() time.Time { return now },
	}

	err := job.Run(context.Background())
	if !errors.Is(err, dbErr) {
		t.Fatalf("C5-2-C: expected error wrapping %v, got %v", dbErr, err)
	}
	if client.calls != 0 {
		t.Fatalf("C5-2-C: expected 0 Cashfree FetchRefundStatus calls on locker DB error, got %d", client.calls)
	}
}

type c5MarkerErrorRepo struct {
	list      []domain.GatewayRefund
	markerErr error
}

func (r *c5MarkerErrorRepo) ListStaleNonTerminalRefunds(_ context.Context, _ time.Time) ([]domain.GatewayRefund, error) {
	return r.list, nil
}

func (r *c5MarkerErrorRepo) CreateOrUpdateRefund(_ context.Context, _ *domain.GatewayRefund) error {
	return nil
}

func (r *c5MarkerErrorRepo) MarkRefundNeedsReviewIfInitiated(_ context.Context, _ uuid.UUID) (bool, error) {
	return false, r.markerErr
}

func TestCashfreePoll_MarkerDatabaseErrorDoesNotAlert(t *testing.T) {
	refID := uuid.New()
	refRef := "rf_c5_2c_marker_err"
	now := time.Now().UTC()

	markerErr := errors.New("marker update failed")
	repo := &c5MarkerErrorRepo{
		list: []domain.GatewayRefund{
			{
				ID:              refID,
				RefundReference: &refRef,
				RawPayload:      []byte(`{"order_id":"order_c5_2c_m"}`),
				Status:          domain.RefundStatusInitiated,
				AmountPaise:     200000,
				CreatedAt:       now.Add(-45 * time.Minute),
			},
		},
		markerErr: markerErr,
	}
	locker := &c5SpyRefundLocker{}
	client := &c5CountingFetchClient{}
	alerter := &stubRefundAlerter{}

	job := &CashfreePollJob{
		Refunds:       repo,
		RefundClient:  client,
		RefundLocker:  locker,
		RefundAlerter: alerter,
		Now:           func() time.Time { return now },
	}

	err := job.Run(context.Background())
	if !errors.Is(err, markerErr) {
		t.Fatalf("C5-2: expected error wrapping %v, got %v", markerErr, err)
	}
	if len(alerter.calls) != 0 {
		t.Fatalf("C5-2: expected 0 stuck-refund alerts on marker DB error, got %d", len(alerter.calls))
	}
}

type c5MultiRefundRepo struct {
	list         []domain.GatewayRefund
	reconciledID uuid.UUID
	reconciledTo string
}

func (r *c5MultiRefundRepo) ListStaleNonTerminalRefunds(_ context.Context, _ time.Time) ([]domain.GatewayRefund, error) {
	return r.list, nil
}

func (r *c5MultiRefundRepo) CreateOrUpdateRefund(_ context.Context, _ *domain.GatewayRefund) error {
	return nil
}

func (r *c5MultiRefundRepo) ReconcileRefundTransition(_ context.Context, ref *domain.GatewayRefund, newStatus string) error {
	r.reconciledID = ref.ID
	r.reconciledTo = newStatus
	return nil
}

func (r *c5MultiRefundRepo) MarkRefundNeedsReviewIfInitiated(_ context.Context, _ uuid.UUID) (bool, error) {
	return true, nil
}

func TestCashfreePoll_FirstRefundErrorDoesNotStarveSecondRefund(t *testing.T) {
	firstID := uuid.New()
	secondID := uuid.New()
	firstRef := "rf_c5_2d_first"
	secondRef := "rf_c5_2d_second"
	now := time.Now().UTC()

	repo := &c5MultiRefundRepo{
		list: []domain.GatewayRefund{
			{
				ID:              firstID,
				RefundReference: &firstRef,
				RawPayload:      []byte(`{"order_id":"order_first"}`),
				Status:          domain.RefundStatusInitiated,
				AmountPaise:     100000,
				CreatedAt:       now.Add(-45 * time.Minute),
			},
			{
				ID:              secondID,
				RefundReference: &secondRef,
				RawPayload:      []byte(`{"order_id":"order_second"}`),
				Status:          domain.RefundStatusPending,
				AmountPaise:     200000,
				CreatedAt:       now.Add(-45 * time.Minute),
			},
		},
	}
	firstErr := errors.New("lease query timeout for first refund")
	locker := &c5ErroringRefundLocker{errByID: map[uuid.UUID]error{firstID: firstErr}}
	client := stubRefundFetch{
		details: &cashfree.RefundDetails{
			OrderID:      "order_second",
			RefundID:     secondRef,
			CFRefundID:   "cf_second_ok",
			RefundStatus: "SUCCESS",
			AmountPaise:  200000,
		},
	}

	job := &CashfreePollJob{
		Refunds:      repo,
		RefundClient: client,
		RefundLocker: locker,
		Now:          func() time.Time { return now },
	}

	err := job.Run(context.Background())
	if !errors.Is(err, firstErr) {
		t.Fatalf("C5-2-D: expected joined error containing %v, got %v", firstErr, err)
	}
	if repo.reconciledID != secondID || repo.reconciledTo != domain.RefundStatusSucceeded {
		t.Fatalf("C5-2-D: expected second refund %s to reconcile to %q despite first refund error, got id=%s status=%q",
			secondID, domain.RefundStatusSucceeded, repo.reconciledID, repo.reconciledTo)
	}
}

type stubActiveRefundCmdChecker struct {
	activeByID map[uuid.UUID]bool
	err        error
	calls      int
}

func (s *stubActiveRefundCmdChecker) HasActiveRefundDispatchCommand(_ context.Context, refundID uuid.UUID) (bool, error) {
	s.calls++
	if s.err != nil {
		return false, s.err
	}
	return s.activeByID[refundID], nil
}

// C5-11: A refund older than 15 minutes with a 404 lookup must remain 'initiated' while a
// pending or processing cashfree_refund_dispatch command exists, so the command worker's
// retry window is not cut short by the poller.
func TestCashfreePoll_404After15m_SkipsNeedsReviewWhileCommandActive(t *testing.T) {
	now := time.Now().UTC()

	t.Run("active command keeps refund initiated", func(t *testing.T) {
		refRef := "rf_c5_11_active"
		refID := uuid.New()
		refundRepo := &stubRefundReconciler{
			stubRefundStale: stubRefundStale{list: []domain.GatewayRefund{{
				ID:              refID,
				RefundReference: &refRef,
				RawPayload:      []byte(`{"order_id": "order_c5_11_active"}`),
				Status:          domain.RefundStatusInitiated,
				AmountPaise:     200000,
				CreatedAt:       now.Add(-45 * time.Minute),
			}}},
		}
		cmdChecker := &stubActiveRefundCmdChecker{activeByID: map[uuid.UUID]bool{refID: true}}
		job := &CashfreePollJob{
			Refunds:        refundRepo,
			RefundClient:   stubRefundFetch{err: &cashfree.APIError{StatusCode: http.StatusNotFound, Status: "404 Not Found"}},
			RefundLocker:   &c5SpyRefundLocker{},
			RefundCommands: cmdChecker,
			Now:            func() time.Time { return now },
		}
		if err := job.Run(context.Background()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cmdChecker.calls != 1 {
			t.Fatalf("expected 1 active-command check, got %d", cmdChecker.calls)
		}
		if refundRepo.reconciledStatus != "" {
			t.Fatalf("expected refund to remain 'initiated' while command is active, got transition to %q", refundRepo.reconciledStatus)
		}
	})

	t.Run("no active command still transitions to needs_review", func(t *testing.T) {
		refRef := "rf_c5_11_inactive"
		refID := uuid.New()
		refundRepo := &stubRefundReconciler{
			stubRefundStale: stubRefundStale{list: []domain.GatewayRefund{{
				ID:              refID,
				RefundReference: &refRef,
				RawPayload:      []byte(`{"order_id": "order_c5_11_inactive"}`),
				Status:          domain.RefundStatusInitiated,
				AmountPaise:     200000,
				CreatedAt:       now.Add(-45 * time.Minute),
			}}},
		}
		cmdChecker := &stubActiveRefundCmdChecker{activeByID: map[uuid.UUID]bool{}}
		job := &CashfreePollJob{
			Refunds:        refundRepo,
			RefundClient:   stubRefundFetch{err: &cashfree.APIError{StatusCode: http.StatusNotFound, Status: "404 Not Found"}},
			RefundLocker:   &c5SpyRefundLocker{},
			RefundCommands: cmdChecker,
			Now:            func() time.Time { return now },
		}
		if err := job.Run(context.Background()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if refundRepo.reconciledID != refID || refundRepo.reconciledStatus != domain.RefundStatusNeedsReview {
			t.Fatalf("expected refund without active command to move to needs_review, got id=%s status=%s", refundRepo.reconciledID, refundRepo.reconciledStatus)
		}
	})
}

type stubRefundSweepRepo struct {
	stubRefundReconciler
	sweepCalls  []int
	sweepCounts []int
	sweepErr    error
}

func (s *stubRefundSweepRepo) ReconcileUncapturedRefundCorrectionExceptions(_ context.Context, limit int) (int, error) {
	s.sweepCalls = append(s.sweepCalls, limit)
	if s.sweepErr != nil {
		return 0, s.sweepErr
	}
	idx := len(s.sweepCalls) - 1
	if idx < len(s.sweepCounts) {
		return s.sweepCounts[idx], nil
	}
	return 0, nil
}

func TestCashfreePollJob_RunsRefundCorrectionExceptionSweep(t *testing.T) {
	t.Run("Run invokes bounded sweep even when RefundClient is nil and is idempotent on repeat", func(t *testing.T) {
		repo := &stubRefundSweepRepo{sweepCounts: []int{2, 0}}
		job := &CashfreePollJob{
			Refunds: repo,
		}
		if err := job.Run(context.Background()); err != nil {
			t.Fatalf("first Run failed: %v", err)
		}
		if err := job.Run(context.Background()); err != nil {
			t.Fatalf("second Run failed: %v", err)
		}
		if len(repo.sweepCalls) != 2 || repo.sweepCalls[0] != 50 || repo.sweepCalls[1] != 50 {
			t.Fatalf("expected two bounded sweep calls with limit=50, got %v", repo.sweepCalls)
		}
	})

	t.Run("RunRefundsOnly invokes sweep and propagates sweep error", func(t *testing.T) {
		repo := &stubRefundSweepRepo{sweepErr: errors.New("sweep db error")}
		job := &CashfreePollJob{
			Refunds: repo,
		}
		if err := job.RunRefundsOnly(context.Background()); err == nil {
			t.Fatal("expected RunRefundsOnly to propagate sweep error")
		}
		if len(repo.sweepCalls) != 1 || repo.sweepCalls[0] != 50 {
			t.Fatalf("expected 1 sweep call with limit=50, got %v", repo.sweepCalls)
		}
	})
}
