package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

type errIntentStore struct {
	err error
}

func (s *errIntentStore) GetByOrderID(context.Context, string) (*domain.PaymentIntent, error) {
	return nil, s.err
}
func (s *errIntentStore) GetByCFPaymentID(context.Context, string) (*domain.PaymentIntent, error) {
	return nil, s.err
}
func (s *errIntentStore) MarkPaid(context.Context, uuid.UUID, string) error { return nil }
func (s *errIntentStore) GetDuesSnapshot(context.Context, uuid.UUID) ([]domain.PaymentIntentDue, error) {
	return nil, nil
}
func (s *errIntentStore) LatestOpenForDue(context.Context, uuid.UUID) (*domain.PaymentIntent, error) {
	return nil, s.err
}

type stubWebhookIntentLookup struct {
	byOrder map[string]*domain.PaymentIntent
}

func (s *stubWebhookIntentLookup) GetByOrderID(_ context.Context, orderID string) (*domain.PaymentIntent, error) {
	if it, ok := s.byOrder[orderID]; ok {
		return it, nil
	}
	return nil, pgx.ErrNoRows
}

type errDueStore struct {
	err error
}

func (s *errDueStore) GetByID(context.Context, uuid.UUID) (*domain.Due, error) {
	return nil, s.err
}
func (s *errDueStore) List(context.Context, postgres.DueListFilter) ([]domain.Due, error) {
	return nil, s.err
}
func (s *errDueStore) ListByTenant(context.Context, uuid.UUID) ([]domain.Due, error) {
	return nil, s.err
}

type stubWebhookDueLookup struct {
	byID map[uuid.UUID]*domain.Due
}

func (s *stubWebhookDueLookup) GetByID(_ context.Context, id uuid.UUID) (*domain.Due, error) {
	if d, ok := s.byID[id]; ok {
		return d, nil
	}
	return nil, pgx.ErrNoRows
}

type refundCaptureGatewayRepo struct {
	stubGatewayRepo
	paymentsByCF     map[string]*domain.Payment
	refunds          []*domain.GatewayRefund
	unmatchedReasons []string
}

func (r *refundCaptureGatewayRepo) RecordUnmatchedReceipt(ctx context.Context, orderID, cfPaymentID string, intentID *uuid.UUID, amountPaise int64, reason string, rawPayload []byte) error {
	r.unmatchedReasons = append(r.unmatchedReasons, reason)
	return r.stubGatewayRepo.RecordUnmatchedReceipt(ctx, orderID, cfPaymentID, intentID, amountPaise, reason, rawPayload)
}

func (r *refundCaptureGatewayRepo) GetByCFPaymentID(_ context.Context, cfID string) (*domain.Payment, error) {
	if p, ok := r.paymentsByCF[cfID]; ok {
		return p, nil
	}
	return nil, pgx.ErrNoRows
}

func (r *refundCaptureGatewayRepo) CreateOrUpdateRefund(_ context.Context, ref *domain.GatewayRefund) error {
	cp := *ref
	r.refunds = append(r.refunds, &cp)
	return nil
}

func TestCashfreeWebhook_PrefersWebhookIntentLookupOverScopedIntentStore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dueID := uuid.New()
	intent := &domain.PaymentIntent{
		ID:              uuid.New(),
		DueID:           dueID,
		ProviderOrderID: "pg-RLS-1",
		AmountPaise:     1500,
	}
	pay := &stubPay{}
	gw := &refundCaptureGatewayRepo{}

	h := &Handlers{Deps: Deps{
		CashfreeSecret:      "whsec",
		IntentStore:         &errIntentStore{err: pgx.ErrNoRows},
		WebhookIntentLookup: &stubWebhookIntentLookup{byOrder: map[string]*domain.PaymentIntent{"pg-RLS-1": intent}},
		Payments:            pay,
		GatewayPaymentRepo:  gw,
	}}
	r := gin.New()
	r.POST("/webhooks/cashfree", h.CashfreeWebhook)

	body := `{"type":"PAYMENT_SUCCESS_WEBHOOK","data":{"order":{"order_id":"pg-RLS-1"},"payment":{"cf_payment_id":"99","payment_amount":15.0,"payment_status":"SUCCESS","payment_currency":"INR","bank_reference":"UTR99"}}}`
	ts := fmt.Sprintf("%d", time.Now().Unix())
	req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(body))
	req.Header.Set("x-webhook-timestamp", ts)
	req.Header.Set("x-webhook-signature", sign("whsec", ts+body))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if pay.n != 1 || pay.txn != "UTR99" || pay.dedup != "cashfree:pg:99" {
		t.Fatalf("expected payment to settle via WebhookIntentLookup, got pay=%+v", pay)
	}
	if len(gw.unmatchedReasons) != 0 {
		t.Fatalf("expected no unmatched receipts, got %+v", gw.unmatchedReasons)
	}
}

func TestCashfreeRefundWebhook_PrefersWebhookDueLookupOverScopedDueStore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	dueID := uuid.New()
	payID := uuid.New()

	gw := &refundCaptureGatewayRepo{
		paymentsByCF: map[string]*domain.Payment{
			"cf-pay-1": {
				ID:         payID,
				PropertyID: &propID,
				DueID:      dueID,
				Amount:     2500,
			},
		},
	}

	h := &Handlers{Deps: Deps{
		CashfreeSecret:     "whsec",
		DueStore:           &errDueStore{err: errors.New("rls: missing app.current_property_id")},
		WebhookDueLookup:   &stubWebhookDueLookup{byID: map[uuid.UUID]*domain.Due{dueID: {ID: dueID, PropertyID: propID}}},
		GatewayPaymentRepo: gw,
	}}
	r := gin.New()
	r.POST("/webhooks/cashfree", h.CashfreeWebhook)

	body := `{"type":"REFUND_STATUS_WEBHOOK","data":{"refund":{"cf_refund_id":"cf-ref-1","refund_id":"ref-1","order_id":"ord-1","cf_payment_id":1,"refund_status":"SUCCESS","refund_amount":25.00,"refund_currency":"INR"}}}`
	// Use string cf_payment_id matching map key:
	body = `{"type":"REFUND_STATUS_WEBHOOK","data":{"refund":{"cf_refund_id":"cf-ref-1","refund_id":"ref-1","order_id":"ord-1","cf_payment_id":"cf-pay-1","refund_status":"SUCCESS","refund_amount":25.00,"refund_currency":"INR"}}}`
	ts := fmt.Sprintf("%d", time.Now().Unix())
	req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(body))
	req.Header.Set("x-webhook-timestamp", ts)
	req.Header.Set("x-webhook-signature", sign("whsec", ts+body))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if len(gw.refunds) != 1 {
		t.Fatalf("expected 1 refund recorded, got %d", len(gw.refunds))
	}
}

func TestCashfreeRefundWebhook_NormalizesBlankOptionalRefundIDsToNil(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	payID := uuid.New()

	gw := &refundCaptureGatewayRepo{
		paymentsByCF: map[string]*domain.Payment{
			"cf-pay-2": {
				ID:         payID,
				PropertyID: &propID,
				DueID:      uuid.Nil,
				Amount:     5000,
			},
		},
	}

	h := &Handlers{Deps: Deps{
		CashfreeSecret:     "whsec",
		GatewayPaymentRepo: gw,
	}}
	r := gin.New()
	r.POST("/webhooks/cashfree", h.CashfreeWebhook)

	cases := []struct {
		name      string
		body      string
		wantCF    *string
		wantRefID *string
	}{
		{
			name:      "blank refund_id",
			body:      `{"type":"REFUND_STATUS_WEBHOOK","data":{"refund":{"cf_refund_id":"cf-ref-only-1","refund_id":"","order_id":"ord-2","cf_payment_id":"cf-pay-2","refund_status":"SUCCESS","refund_amount":10.00,"refund_currency":"INR"}}}`,
			wantCF:    strPtr("cf-ref-only-1"),
			wantRefID: nil,
		},
		{
			name:      "blank cf_refund_id",
			body:      `{"type":"REFUND_STATUS_WEBHOOK","data":{"refund":{"cf_refund_id":"","refund_id":"ref-only-2","order_id":"ord-2","cf_payment_id":"cf-pay-2","refund_status":"SUCCESS","refund_amount":10.00,"refund_currency":"INR"}}}`,
			wantCF:    nil,
			wantRefID: strPtr("ref-only-2"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := fmt.Sprintf("%d", time.Now().Unix())
			req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(tc.body))
			req.Header.Set("x-webhook-timestamp", ts)
			req.Header.Set("x-webhook-signature", sign("whsec", ts+tc.body))
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}

	if len(gw.refunds) != 2 {
		t.Fatalf("expected 2 refunds, got %d", len(gw.refunds))
	}
	if gw.refunds[0].RefundReference != nil {
		t.Fatalf("expected nil RefundReference when refund_id is blank, got %q", *gw.refunds[0].RefundReference)
	}
	if gw.refunds[0].CFRefundID == nil || *gw.refunds[0].CFRefundID != "cf-ref-only-1" {
		t.Fatalf("unexpected CFRefundID: %+v", gw.refunds[0].CFRefundID)
	}
	if gw.refunds[1].CFRefundID != nil {
		t.Fatalf("expected nil CFRefundID when cf_refund_id is blank, got %q", *gw.refunds[1].CFRefundID)
	}
	if gw.refunds[1].RefundReference == nil || *gw.refunds[1].RefundReference != "ref-only-2" {
		t.Fatalf("unexpected RefundReference: %+v", gw.refunds[1].RefundReference)
	}
}

func strPtr(s string) *string { return &s }

func TestCashfreeWebhook_LiveRLS_SuccessRefundAndBlankOptionalIDs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live database test in short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	maintPool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect to Postgres: %v", err))
	}
	defer maintPool.Close()

	scopedDB := postgres.NewScopedDB(maintPool)
	scopedIntentRepo := postgres.NewPaymentIntentRepo(scopedDB)
	scopedDueRepo := postgres.NewDueRepo(scopedDB)
	maintIntentRepo := postgres.NewPaymentIntentRepo(maintPool)
	maintDueRepo := postgres.NewDueRepo(maintPool)
	maintPayRepo := postgres.NewPaymentRepo(maintPool)
	maintTenantRepo := postgres.NewTenantRepo(maintPool)

	ownerID := uuid.New()
	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	intentID := uuid.New()
	orderID := "pg-rls-" + uuid.New().String()[:8]
	whSecret := "whsec_live_rls_32_bytes_secret!!"

	_, err = maintPool.Exec(ctx, `INSERT INTO users (id, phone, role, token_version) VALUES ($1, $2, 'owner', 1)`,
		ownerID, "+919900"+uuid.New().String()[:6])
	if err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	_, err = maintPool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'RLS Test PG', '123 Test St', '+919900000011', 'test@upi', 'RLS Owner', 'rls@test.com', $2)`,
		propID, uuid.NewString()[:8])
	if err != nil {
		t.Fatalf("seed property: %v", err)
	}
	_, err = maintPool.Exec(ctx, `INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status) VALUES ($1, $2, 'RLS Tenant', $3, 10000, 5, 'active')`,
		tenantID, propID, "+919800"+uuid.New().String()[:6])
	if err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	_, err = maintPool.Exec(ctx, `
		INSERT INTO dues (id, due_code, property_id, tenant_id, amount, original_amount, status, due_date, kind, period_start, period_end)
		VALUES ($1, $2, $3, $4, 10000, 10000, 'pending', '2026-12-05', 'rent', '2026-12-01', '2026-12-31')`,
		dueID, "RL"+uuid.NewString()[:6], propID, tenantID)
	if err != nil {
		t.Fatalf("seed due: %v", err)
	}
	_, err = maintPool.Exec(ctx, `INSERT INTO payment_intents (id, due_id, provider, provider_order_id, amount_paise, status, expires_at) VALUES ($1, $2, 'cashfree', $3, 10000, 'created', NOW() + interval '1 hour')`,
		intentID, dueID, orderID)
	if err != nil {
		t.Fatalf("seed payment_intent: %v", err)
	}

	paySvc := payment.NewService(maintDueRepo, maintPayRepo, maintTenantRepo, nil, nil)
	orderSettler := payment.NewOrderSettlementService(payment.OrderSettlementConfig{
		Pool:               maintPool,
		GatewayPaymentRepo: maintPayRepo,
		IntentStore:        maintIntentRepo,
		LedgerOutboxRepo:   postgres.NewLedgerOutboxRepo(maintPool),
		FinanceEnabled:     true,
		Payments:           paySvc,
	})

	router := NewRouter(Deps{
		JWTSecret:           "live-rls-jwt-secret-32-bytes-long!!",
		CashfreeSecret:      whSecret,
		Payments:            paySvc,
		DueStore:            scopedDueRepo,
		IntentStore:         scopedIntentRepo,
		WebhookIntentLookup: maintIntentRepo,
		WebhookDueLookup:    maintDueRepo,
		GatewayPaymentRepo:  maintPayRepo,
		OrderSettler:        orderSettler,
		Pool:                maintPool,
	})

	// 1. Signed PAYMENT_SUCCESS_WEBHOOK without any property context in HTTP request.
	cfPayID := fmt.Sprintf("%d", 10000000+time.Now().UnixNano()%90000000)
	payBody := fmt.Sprintf(`{"type":"PAYMENT_SUCCESS_WEBHOOK","data":{"order":{"order_id":%q},"payment":{"cf_payment_id":%q,"payment_amount":100.0,"payment_status":"SUCCESS","payment_currency":"INR","bank_reference":"UTR-LIVE-1"}}}`, orderID, cfPayID)
	ts := fmt.Sprintf("%d", time.Now().Unix())
	req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(payBody))
	req.Header.Set("x-webhook-timestamp", ts)
	req.Header.Set("x-webhook-signature", sign(whSecret, ts+payBody))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("payment webhook status=%d body=%s", w.Code, w.Body.String())
	}

	updatedIntent, err := maintIntentRepo.GetByOrderID(ctx, orderID)
	if err != nil || updatedIntent.Status != domain.IntentPaid {
		t.Fatalf("expected intent to be paid via WebhookIntentLookup under RLS, got status=%v err=%v", updatedIntent, err)
	}

	// PAY-01 assertions: webhook event must be classified as 'processed' (not 'unmatched'),
	// replay must not create a second payment, and ledger_outbox_events must have exactly 1 row.
	var processingStatus string
	if err := maintPool.QueryRow(ctx, `
		SELECT processing_status FROM webhook_events
		WHERE provider = 'cashfree' AND payload::text LIKE '%' || $1 || '%'
		ORDER BY received_at DESC LIMIT 1`, cfPayID).Scan(&processingStatus); err != nil {
		t.Fatalf("load webhook_events row for %s: %v", cfPayID, err)
	}
	if processingStatus != "processed" {
		t.Fatalf("PAY-01 regression: expected webhook processing_status='processed', got %q", processingStatus)
	}

	// Replay identical PAYMENT_SUCCESS_WEBHOOK with a fresh timestamp.
	tsReplay := fmt.Sprintf("%d", time.Now().Unix())
	reqReplay := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(payBody))
	reqReplay.Header.Set("x-webhook-timestamp", tsReplay)
	reqReplay.Header.Set("x-webhook-signature", sign(whSecret, tsReplay+payBody))
	wReplay := httptest.NewRecorder()
	router.ServeHTTP(wReplay, reqReplay)
	if wReplay.Code != http.StatusOK {
		t.Fatalf("replay payment webhook status=%d body=%s", wReplay.Code, wReplay.Body.String())
	}

	var paymentCount int
	if err := maintPool.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE cf_payment_id = $1`, cfPayID).Scan(&paymentCount); err != nil {
		t.Fatalf("count payments for %s: %v", cfPayID, err)
	}
	if paymentCount != 1 {
		t.Fatalf("expected exactly 1 payment after webhook replay, got %d", paymentCount)
	}

	var paymentID uuid.UUID
	if err := maintPool.QueryRow(ctx, `SELECT id FROM payments WHERE cf_payment_id = $1 LIMIT 1`, cfPayID).Scan(&paymentID); err != nil {
		t.Fatalf("load payment id for %s: %v", cfPayID, err)
	}

	var outboxCount int
	if err := maintPool.QueryRow(ctx, `SELECT COUNT(*) FROM ledger_outbox_events WHERE event_type = 'payment_mirror' AND source_id = $1`, paymentID).Scan(&outboxCount); err != nil {
		t.Fatalf("count ledger_outbox_events for payment %s: %v", paymentID, err)
	}
	if outboxCount != 1 {
		t.Fatalf("expected exactly 1 ledger outbox event for payment %s, got %d", paymentID, outboxCount)
	}

	// 2. Two distinct REFUND_STATUS_WEBHOOK events with missing optional refund_id.
	for i := 1; i <= 2; i++ {
		cfRefID := fmt.Sprintf("cf-live-ref-%d-%s", i, uuid.New().String()[:6])
		refBody := fmt.Sprintf(`{"type":"REFUND_STATUS_WEBHOOK","data":{"refund":{"cf_refund_id":%q,"refund_id":"","order_id":%q,"cf_payment_id":%q,"refund_status":"SUCCESS","refund_amount":10.00,"refund_currency":"INR"}}}`, cfRefID, orderID, cfPayID)
		tsRef := fmt.Sprintf("%d", time.Now().Unix())
		reqRef := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(refBody))
		reqRef.Header.Set("x-webhook-timestamp", tsRef)
		reqRef.Header.Set("x-webhook-signature", sign(whSecret, tsRef+refBody))
		wRef := httptest.NewRecorder()
		router.ServeHTTP(wRef, reqRef)
		if wRef.Code != http.StatusOK {
			t.Fatalf("refund webhook %d status=%d body=%s", i, wRef.Code, wRef.Body.String())
		}
	}
}
