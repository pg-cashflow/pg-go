package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type mockVerifyDueStore struct {
	dues map[uuid.UUID]*domain.Due
}

func (m *mockVerifyDueStore) GetByID(_ context.Context, id uuid.UUID) (*domain.Due, error) {
	if d, ok := m.dues[id]; ok {
		return d, nil
	}
	return nil, errors.New("due not found")
}

func (m *mockVerifyDueStore) GetByIDForUpdate(_ context.Context, id uuid.UUID) (*domain.Due, error) {
	return m.GetByID(context.Background(), id)
}

func (m *mockVerifyDueStore) Update(_ context.Context, _ *domain.Due) error {
	return nil
}

func (m *mockVerifyDueStore) ListByTenant(_ context.Context, _ uuid.UUID) ([]domain.Due, error) {
	return nil, nil
}

func (m *mockVerifyDueStore) List(_ context.Context, _ postgres.DueListFilter) ([]domain.Due, error) {
	return nil, nil
}

type mockVerifyIntentStore struct {
	intent   *domain.PaymentIntent
	snapshot []domain.PaymentIntentDue
	paidCFID string
}

func (m *mockVerifyIntentStore) GetByOrderID(_ context.Context, _ string) (*domain.PaymentIntent, error) {
	return m.intent, nil
}
func (m *mockVerifyIntentStore) GetByCFPaymentID(_ context.Context, _ string) (*domain.PaymentIntent, error) {
	return m.intent, nil
}
func (m *mockVerifyIntentStore) LatestOpenForDue(_ context.Context, _ uuid.UUID) (*domain.PaymentIntent, error) {
	return m.intent, nil
}
func (m *mockVerifyIntentStore) GetDuesSnapshot(_ context.Context, _ uuid.UUID) ([]domain.PaymentIntentDue, error) {
	return m.snapshot, nil
}
func (m *mockVerifyIntentStore) MarkPaid(_ context.Context, _ uuid.UUID, cfPaymentID string) error {
	m.paidCFID = cfPaymentID
	return nil
}
func (m *mockVerifyIntentStore) Create(_ context.Context, _ *domain.PaymentIntent) error {
	return nil
}

type mockVerifyCFClient struct {
	cfID        string
	bankRef     string
	amount      int64
	ok          bool
	attempts    []cashfree.PaymentAttempt
	order       *cashfree.OrderDetails
	useAttempts bool
}

func (m *mockVerifyCFClient) FetchSuccessfulPayment(_ context.Context, _ string) (string, string, int64, bool, error) {
	return m.cfID, m.bankRef, m.amount, m.ok, nil
}

func (m *mockVerifyCFClient) FetchOrderPayments(_ context.Context, orderID string) ([]cashfree.PaymentAttempt, error) {
	if m.useAttempts {
		return m.attempts, nil
	}
	if m.ok {
		return []cashfree.PaymentAttempt{{
			CFPaymentID:   m.cfID,
			PaymentStatus: "SUCCESS",
			AmountPaise:   m.amount,
			Currency:      "INR",
			BankReference: m.bankRef,
		}}, nil
	}
	return []cashfree.PaymentAttempt{{
		CFPaymentID:   "cf_pend",
		PaymentStatus: "PENDING",
		AmountPaise:   m.amount,
	}}, nil
}

func (m *mockVerifyCFClient) GetOrder(_ context.Context, orderID string) (*cashfree.OrderDetails, error) {
	if m.order != nil {
		return m.order, nil
	}
	return &cashfree.OrderDetails{OrderID: orderID, OrderStatus: "ACTIVE"}, nil
}

func (m *mockVerifyCFClient) CreateRefund(_ context.Context, _, _ string, _ int64, _, _ string) (*cashfree.RefundDetails, error) {
	return nil, nil
}

func (m *mockVerifyCFClient) FetchRefundStatus(_ context.Context, _, _ string) (*cashfree.RefundDetails, error) {
	return nil, nil
}

func (m *mockVerifyCFClient) CancelRefund(_ context.Context, _, _, _ string) (*cashfree.RefundDetails, error) {
	return nil, nil
}

func (m *mockVerifyCFClient) IsSandbox() bool {
	return false
}

type mockVerifyPayService struct {
	settledDues []uuid.UUID
	settledTxns []string
	settleErr   error
}

func (m *mockVerifyPayService) GatewaySettle(_ context.Context, dueID uuid.UUID, _ int64, txnID string, _ ...string) (*domain.Payment, error) {
	if m.settleErr != nil {
		return nil, m.settleErr
	}
	m.settledDues = append(m.settledDues, dueID)
	m.settledTxns = append(m.settledTxns, txnID)
	return &domain.Payment{ID: uuid.New(), DueID: dueID}, nil
}

func (m *mockVerifyPayService) VerifyPayment(_ context.Context, _ payment.VerifyPaymentInput) (*domain.Payment, error) {
	return nil, nil
}

func (m *mockVerifyPayService) CorrectPayment(_ context.Context, _ payment.CorrectPaymentInput) (*domain.FinancialCorrection, error) {
	return nil, nil
}

func (m *mockVerifyPayService) MarkCashPaid(context.Context, uuid.UUID, int64, uuid.UUID, string) (*domain.Payment, error) {
	panic("unused")
}
func (m *mockVerifyPayService) SettleDeposit(context.Context, uuid.UUID, int64, string) error {
	panic("unused")
}
func (m *mockVerifyPayService) MatchPayment(context.Context, uuid.UUID, string, int64, time.Time, string) (*domain.Payment, error) {
	panic("unused")
}
func (m *mockVerifyPayService) SuggestMatch(context.Context, uuid.UUID, int64, time.Time, string) (*payment.MatchResult, error) {
	panic("unused")
}
func (m *mockVerifyPayService) ManualMatch(context.Context, uuid.UUID, int64, string, uuid.UUID) (*domain.Payment, error) {
	panic("unused")
}
func (m *mockVerifyPayService) BuildSummary(context.Context, uuid.UUID, string) (*payment.ReconciliationSummary, error) {
	panic("unused")
}

func TestTenantDuePayVerify_MultiDueBatchSettlement(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tenantID := uuid.New()
	propID := uuid.New()
	due1ID := uuid.New()
	due2ID := uuid.New()
	intentID := uuid.New()

	due1 := &domain.Due{
		ID:         due1ID,
		TenantID:   tenantID,
		PropertyID: propID,
		Amount:     300000,
		Status:     domain.DueStatusPending,
	}
	due2 := &domain.Due{
		ID:         due2ID,
		TenantID:   tenantID,
		PropertyID: propID,
		Amount:     200000,
		Status:     domain.DueStatusPending,
	}

	dueStore := &mockVerifyDueStore{
		dues: map[uuid.UUID]*domain.Due{
			due1ID: due1,
			due2ID: due2,
		},
	}

	intentStore := &mockVerifyIntentStore{
		intent: &domain.PaymentIntent{
			ID:              intentID,
			ProviderOrderID: "order_batch_123",
			AmountPaise:     500000,
			Status:          domain.IntentCreated,
		},
		snapshot: []domain.PaymentIntentDue{
			{DueID: due1ID, AmountPaise: 300000},
			{DueID: due2ID, AmountPaise: 200000},
		},
	}

	cfClient := &mockVerifyCFClient{
		cfID:    "cf_pay_999",
		bankRef: "bank_ref_888",
		amount:  500000,
		ok:      true,
	}

	paySvc := &mockVerifyPayService{}

	h := &Handlers{
		Deps: Deps{
			DueStore:       dueStore,
			IntentStore:    intentStore,
			CashfreeClient: cfClient,
			Payments:       paySvc,
		},
	}

	r := gin.New()
	r.POST("/tenant/dues/:id/pay/verify", func(c *gin.Context) {
		c.Set(auth.ContextTenantKey, &domain.Tenant{
			ID:         tenantID,
			PropertyID: propID,
			Status:     domain.TenantStatusActive,
		})
		h.TenantDuePayVerify(c)
	})

	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/tenant/dues/%s/pay/verify", due1ID), nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if paid, ok := resp["paid"].(bool); !ok || !paid {
		t.Fatalf("expected paid=true, got %v", resp["paid"])
	}
	if status, ok := resp["status"].(string); !ok || status != "PAID" {
		t.Fatalf("expected status=PAID, got %v", resp["status"])
	}

	// Verify both dues were settled
	if len(paySvc.settledDues) != 2 {
		t.Fatalf("expected 2 settled dues, got %d", len(paySvc.settledDues))
	}
	if paySvc.settledDues[0] != due1ID || paySvc.settledDues[1] != due2ID {
		t.Errorf("settled dues mismatch: %v", paySvc.settledDues)
	}

	// Verify distinct transaction IDs were used to prevent idempotency early exit
	if paySvc.settledTxns[0] == paySvc.settledTxns[1] {
		t.Errorf("expected distinct txn IDs for batch dues, got identical: %s", paySvc.settledTxns[0])
	}

	expectedTxn1 := fmt.Sprintf("bank_ref_888:due:%s", due1ID)
	expectedTxn2 := fmt.Sprintf("bank_ref_888:due:%s", due2ID)
	if paySvc.settledTxns[0] != expectedTxn1 || paySvc.settledTxns[1] != expectedTxn2 {
		t.Errorf("unexpected txn IDs: got %v, want [%s, %s]", paySvc.settledTxns, expectedTxn1, expectedTxn2)
	}

	// Verify intent was marked paid
	if intentStore.paidCFID != "cf_pay_999" {
		t.Errorf("expected intent marked paid with cf_pay_999, got %q", intentStore.paidCFID)
	}
}

func TestTenantDuePayVerify_WaivedDue(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tenantID := uuid.New()
	propID := uuid.New()
	dueID := uuid.New()

	dueStore := &mockVerifyDueStore{
		dues: map[uuid.UUID]*domain.Due{
			dueID: {
				ID:         dueID,
				TenantID:   tenantID,
				PropertyID: propID,
				Amount:     0,
				Status:     domain.DueStatusWaived,
			},
		},
	}

	h := &Handlers{
		Deps: Deps{
			DueStore: dueStore,
		},
	}

	r := gin.New()
	r.POST("/tenant/dues/:id/pay/verify", func(c *gin.Context) {
		c.Set(auth.ContextTenantKey, &domain.Tenant{
			ID:         tenantID,
			PropertyID: propID,
			Status:     domain.TenantStatusActive,
		})
		h.TenantDuePayVerify(c)
	})

	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/tenant/dues/%s/pay/verify", dueID), nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if paid, ok := resp["paid"].(bool); !ok || paid {
		t.Fatalf("expected paid=false for waived due, got %v", resp["paid"])
	}
	if status, ok := resp["status"].(string); !ok || status != "WAIVED" {
		t.Fatalf("expected status=WAIVED for waived due, got %v", resp["status"])
	}
}

func TestTenantOrderPayVerify_SuccessAndOwnership(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tenantID := uuid.New()
	otherTenantID := uuid.New()
	propID := uuid.New()
	dueID := uuid.New()
	orderID := "order_test_tenant_verify_123"

	dueStore := &mockVerifyDueStore{
		dues: map[uuid.UUID]*domain.Due{
			dueID: {
				ID:         dueID,
				TenantID:   tenantID,
				PropertyID: propID,
				Amount:     500000,
				Status:     domain.DueStatusPending,
			},
		},
	}

	intentStore := &mockVerifyIntentStore{
		intent: &domain.PaymentIntent{
			ID:              uuid.New(),
			DueID:           dueID,
			ProviderOrderID: orderID,
			AmountPaise:     500000,
			Status:          domain.IntentCreated,
		},
	}

	cfClient := &mockVerifyCFClient{
		cfID:    "cf_pay_111",
		bankRef: "bank_ref_222",
		amount:  500000,
		ok:      true,
	}

	paySvc := &mockVerifyPayService{}

	h := &Handlers{
		Deps: Deps{
			DueStore:       dueStore,
			IntentStore:    intentStore,
			CashfreeClient: cfClient,
			Payments:       paySvc,
		},
	}

	r := gin.New()
	r.POST("/tenant/payments/orders/:order_id/verify", func(c *gin.Context) {
		// Mock authenticated tenant
		tClaim := &domain.Tenant{
			ID:         tenantID,
			PropertyID: propID,
			Status:     domain.TenantStatusActive,
		}
		if c.GetHeader("X-Test-Other-Tenant") == "true" {
			tClaim.ID = otherTenantID
		}
		c.Set(auth.ContextTenantKey, tClaim)
		h.TenantOrderPayVerify(c)
	})

	// 1. Success verification for correct tenant
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/tenant/payments/orders/%s/verify", orderID), nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if paid, ok := resp["paid"].(bool); !ok || !paid {
		t.Fatalf("expected paid=true, got %v", resp["paid"])
	}
	if status, ok := resp["status"].(string); !ok || status != "PAID" {
		t.Fatalf("expected status=PAID, got %v", resp["status"])
	}

	// 2. Cross-tenant order verification must fail closed (404)
	reqOther := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/tenant/payments/orders/%s/verify", orderID), nil)
	reqOther.Header.Set("X-Test-Other-Tenant", "true")
	recOther := httptest.NewRecorder()
	r.ServeHTTP(recOther, reqOther)

	if recOther.Code != http.StatusNotFound {
		t.Fatalf("expected 404 NotFound for cross-tenant order verification, got %d", recOther.Code)
	}
}

func TestTenantDuePay_ReadOnlyGET(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()

	prop := &domain.Property{
		ID:          propID,
		PaymentMode: domain.PaymentModeCashfree,
	}
	pastMajority := time.Now().Add(-20 * 365 * 24 * time.Hour)
	tenant := &domain.Tenant{
		ID:           tenantID,
		PropertyID:   propID,
		Status:       domain.TenantStatusActive,
		MajorityDate: &pastMajority,
	}
	due := &domain.Due{
		ID:         dueID,
		PropertyID: propID,
		TenantID:   tenantID,
		DueCode:    "DUE-TEST-001",
		Amount:     1200000,
		Status:     domain.DueStatusPending,
	}

	h := &Handlers{
		Deps: Deps{
			PropertyStore: &payTestPropertyStore{prop: prop},
			TenantStore:   &mockRefundTenantStore{t: tenant},
			DueStore:      &mockVerifyDueStore{dues: map[uuid.UUID]*domain.Due{dueID: due}},
			IntentStore:   &mockVerifyIntentStore{},
			Collector:     nil, // Nil collector proves GET is read-only and does not invoke collector/gateway
			KYCSvc:        verifiedKYCSvc(),
		},
	}

	r := gin.New()
	r.GET("/tenant/dues/:id/pay", func(c *gin.Context) {
		c.Set(auth.ContextTenantKey, tenant)
		h.TenantDuePay(c)
	})

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/tenant/dues/%s/pay", dueID), nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on GET, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp domain.PayIntent
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}

	if resp.Mode != domain.PaymentModeCashfree {
		t.Errorf("expected mode cashfree, got %s", resp.Mode)
	}
	if !resp.Payable {
		t.Errorf("expected payable=true, got %v", resp.Payable)
	}
	if resp.PaymentSessionID != "" {
		t.Errorf("expected empty payment_session_id on GET without prior intent, got %s", resp.PaymentSessionID)
	}
}

func TestTenantDuePayVerify_RetryAfterFailedAttempt(t *testing.T) {
	gin.SetMode(gin.TestMode)

	dueID := uuid.New()
	tenantID := uuid.New()
	propID := uuid.New()
	orderID := "order_test_retry_success"
	cfPaymentID := "cf_pay_retry_succ_99"
	bankRef := "UTR_RETRY_99"
	amountPaise := int64(150000)

	tenant := &domain.Tenant{
		ID:         tenantID,
		PropertyID: propID,
		Status:     domain.TenantStatusActive,
	}
	due := &domain.Due{
		ID:         dueID,
		PropertyID: propID,
		TenantID:   tenantID,
		Amount:     amountPaise,
		Status:     domain.DueStatusPending,
	}

	// Because PAYMENT_FAILED_WEBHOOK leaves intent status untouched (e.g. 'created' or 'initiating')
	// instead of marking the whole order intent 'failed', LatestOpenForDue correctly finds the intent.
	intent := &domain.PaymentIntent{
		ID:              uuid.New(),
		DueID:           dueID,
		Provider:        "cashfree",
		ProviderOrderID: orderID,
		AmountPaise:     amountPaise,
		Status:          domain.IntentCreated,
	}

	dueStore := &mockVerifyDueStore{
		dues: map[uuid.UUID]*domain.Due{dueID: due},
	}
	intentStore := &mockVerifyIntentStore{
		intent: intent,
		snapshot: []domain.PaymentIntentDue{
			{DueID: dueID, AmountPaise: amountPaise},
		},
	}
	cfClient := &mockVerifyCFClient{
		cfID:    cfPaymentID,
		bankRef: bankRef,
		amount:  amountPaise,
		ok:      true,
	}
	paySvc := &mockVerifyPayService{}

	h := &Handlers{
		Deps: Deps{
			DueStore:       dueStore,
			IntentStore:    intentStore,
			CashfreeClient: cfClient,
			Payments:       paySvc,
		},
	}

	r := gin.New()
	r.POST("/tenant/dues/:id/pay/verify", func(c *gin.Context) {
		c.Set(auth.ContextTenantKey, tenant)
		h.TenantDuePayVerify(c)
	})

	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/tenant/dues/%s/pay/verify", dueID), nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Paid   bool   `json:"paid"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}

	if !resp.Paid || resp.Status != "PAID" {
		t.Fatalf("expected paid=true, status=PAID, got %+v", resp)
	}

	if len(paySvc.settledDues) != 1 || paySvc.settledDues[0] != dueID {
		t.Fatalf("expected due %s to be settled, got %v", dueID, paySvc.settledDues)
	}
}

func TestTenantDuePayVerify_AttemptClassification(t *testing.T) {
	gin.SetMode(gin.TestMode)

	dueID := uuid.New()
	tenantID := uuid.New()
	propID := uuid.New()
	tenant := &domain.Tenant{ID: tenantID, PropertyID: propID, Status: domain.TenantStatusActive}
	due := &domain.Due{ID: dueID, PropertyID: propID, TenantID: tenantID, Amount: 100000, Status: domain.DueStatusPending}

	runVerify := func(orderID string, attempts []cashfree.PaymentAttempt, orderStatus string) (bool, string) {
		intent := &domain.PaymentIntent{
			ID: uuid.New(), DueID: dueID, Provider: "cashfree", ProviderOrderID: orderID, AmountPaise: 100000, Status: domain.IntentCreated,
		}
		h := &Handlers{
			Deps: Deps{
				DueStore:    &mockVerifyDueStore{dues: map[uuid.UUID]*domain.Due{dueID: due}},
				IntentStore: &mockVerifyIntentStore{intent: intent},
				CashfreeClient: &mockVerifyCFClient{
					useAttempts: true,
					attempts:    attempts,
					order:       &cashfree.OrderDetails{OrderID: orderID, OrderStatus: orderStatus},
				},
				Payments: &mockVerifyPayService{},
			},
		}
		r := gin.New()
		r.POST("/tenant/dues/:id/pay/verify", func(c *gin.Context) {
			c.Set(auth.ContextTenantKey, tenant)
			h.TenantDuePayVerify(c)
		})
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/tenant/dues/%s/pay/verify", dueID), nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		var resp struct {
			Paid   bool   `json:"paid"`
			Status string `json:"status"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return resp.Paid, resp.Status
	}

	// 1. PENDING attempt must return PENDING (never RETRYABLE)
	paid, status := runVerify("ord_classify_pending_"+uuid.New().String(), []cashfree.PaymentAttempt{
		{CFPaymentID: "1", PaymentStatus: "FAILED", AmountPaise: 100000},
		{CFPaymentID: "2", PaymentStatus: "PENDING", AmountPaise: 100000},
	}, "ACTIVE")
	if paid || status != "PENDING" {
		t.Fatalf("expected paid=false status=PENDING when any attempt is PENDING, got paid=%v status=%s", paid, status)
	}

	// 2. All attempts terminal FAILED/USER_DROPPED on ACTIVE order -> RETRYABLE
	paid, status = runVerify("ord_classify_retry_"+uuid.New().String(), []cashfree.PaymentAttempt{
		{CFPaymentID: "1", PaymentStatus: "USER_DROPPED", AmountPaise: 100000},
		{CFPaymentID: "2", PaymentStatus: "FAILED", AmountPaise: 100000},
	}, "ACTIVE")
	if paid || status != "RETRYABLE" {
		t.Fatalf("expected paid=false status=RETRYABLE when all attempts terminal and order ACTIVE, got paid=%v status=%s", paid, status)
	}

	// 3. EXPIRED order -> EXPIRED
	paid, status = runVerify("ord_classify_exp_"+uuid.New().String(), []cashfree.PaymentAttempt{
		{CFPaymentID: "1", PaymentStatus: "FAILED", AmountPaise: 100000},
	}, "EXPIRED")
	if paid || status != "EXPIRED" {
		t.Fatalf("expected paid=false status=EXPIRED, got paid=%v status=%s", paid, status)
	}
}

func TestTenantDuePay_TypedAvailabilityStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	dueID := uuid.New()

	// Unknown DOB -> AGE_VERIFICATION_REQUIRED
	tUnknown := &domain.Tenant{ID: uuid.New(), PropertyID: propID, Status: domain.TenantStatusActive}
	h := &Handlers{Deps: Deps{KYCSvc: &fakeKYCSvc{}}}
	r := gin.New()
	r.GET("/tenant/dues/:id/pay", func(c *gin.Context) {
		c.Set(auth.ContextTenantKey, tUnknown)
		h.TenantDuePay(c)
	})
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/tenant/dues/%s/pay", dueID), nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	var resp domain.PayIntent
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Payable || resp.AvailabilityStatus != "AGE_VERIFICATION_REQUIRED" {
		t.Fatalf("expected Payable=false AvailabilityStatus=AGE_VERIFICATION_REQUIRED, got %+v", resp)
	}
}

func TestTenantDuePay_KYCRepositoryFailureReturnsRetryableServiceError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pastMajority := time.Now().UTC().Add(-365 * 24 * time.Hour)
	tenant := &domain.Tenant{ID: uuid.New(), PropertyID: uuid.New(), Status: domain.TenantStatusActive, MajorityDate: &pastMajority}
	h := &Handlers{Deps: Deps{KYCSvc: &fakeKYCSvc{statusFn: func(context.Context, uuid.UUID) (*domain.KYCVerification, *domain.KYCConsent, error) {
		return nil, nil, errors.New("database unavailable")
	}}}}
	r := gin.New()
	r.GET("/tenant/dues/:id/pay", func(c *gin.Context) {
		c.Set(auth.ContextTenantKey, tenant)
		h.TenantDuePay(c)
	})
	req := httptest.NewRequest(http.MethodGet, "/tenant/dues/"+uuid.NewString()+"/pay", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected HTTP 503 for KYC repository failure, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") != "3" {
		t.Fatalf("expected Retry-After 3, got %q", rec.Header().Get("Retry-After"))
	}
}
