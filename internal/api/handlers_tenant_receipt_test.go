package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/api"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type stubReceiptPaymentStore struct {
	payments map[uuid.UUID]*domain.Payment
	err      error
}

func (s *stubReceiptPaymentStore) ListByProperty(_ context.Context, _ uuid.UUID, _ *domain.MatchedBy) ([]domain.Payment, error) {
	return nil, nil
}

func (s *stubReceiptPaymentStore) ListByTenant(_ context.Context, _ uuid.UUID) ([]domain.Payment, error) {
	return nil, nil
}

func (s *stubReceiptPaymentStore) GetByID(_ context.Context, id uuid.UUID) (*domain.Payment, error) {
	if s.err != nil {
		return nil, s.err
	}
	p, ok := s.payments[id]
	if !ok {
		return nil, errors.New("not found")
	}
	return p, nil
}

func setupTenantReceiptRouter(t *testing.T, store api.PaymentStore, tenant *domain.Tenant) (*gin.Engine, string) {
	gin.SetMode(gin.TestMode)
	r := gin.New()

	jwtSecret := "test_secret_tenant_receipt_123456"

	h := &api.Handlers{
		Deps: api.Deps{
			JWTSecret:    jwtSecret,
			PaymentStore: store,
		},
	}

	r.GET("/api/tenant/payments/:id/receipt", func(c *gin.Context) {
		if tenant != nil {
			c.Set(auth.ContextTenantKey, tenant)
		}
		h.TenantPaymentReceipt(c)
	})

	return r, jwtSecret
}

func TestTenantPaymentReceipt(t *testing.T) {
	tenantA := &domain.Tenant{
		ID:         uuid.New(),
		PropertyID: uuid.New(),
		Name:       "Tenant Alpha",
		Status:     domain.TenantStatusActive,
	}
	tenantB := &domain.Tenant{
		ID:         uuid.New(),
		PropertyID: uuid.New(),
		Name:       "Tenant Beta",
		Status:     domain.TenantStatusActive,
	}

	paymentAID := uuid.New()
	dueAID := uuid.New()
	propAID := tenantA.PropertyID
	upiTxn := "UPI1234567890"

	paymentA := &domain.Payment{
		ID:         paymentAID,
		PropertyID: &propAID,
		DueID:      dueAID,
		TenantID:   tenantA.ID,
		UPITxnID:   &upiTxn,
		Amount:     1500000,
		MatchedBy:  domain.MatchedByDueCode,
		MatchedAt:  time.Now().UTC().Truncate(time.Second),
	}

	store := &stubReceiptPaymentStore{
		payments: map[uuid.UUID]*domain.Payment{
			paymentAID: paymentA,
		},
	}

	tests := []struct {
		name           string
		currentTenant  *domain.Tenant
		paymentStore   api.PaymentStore
		pathParam      string
		expectedStatus int
		verifyBody     func(t *testing.T, body []byte)
	}{
		{
			name:           "Tenant can fetch own payment receipt",
			currentTenant:  tenantA,
			paymentStore:   store,
			pathParam:      paymentAID.String(),
			expectedStatus: http.StatusOK,
			verifyBody: func(t *testing.T, body []byte) {
				var res struct {
					Receipt struct {
						PaymentID   string `json:"payment_id"`
						DueID       string `json:"due_id"`
						TenantID    string `json:"tenant_id"`
						AmountPaise int64  `json:"amount_paise"`
						MatchedBy   string `json:"matched_by"`
						UPITxnID    string `json:"upi_txn_id"`
						PropertyID  string `json:"property_id"`
					} `json:"receipt"`
				}
				if err := json.Unmarshal(body, &res); err != nil {
					t.Fatalf("failed to unmarshal receipt json: %v", err)
				}
				if res.Receipt.PaymentID != paymentAID.String() {
					t.Errorf("expected payment_id %s, got %s", paymentAID, res.Receipt.PaymentID)
				}
				if res.Receipt.DueID != dueAID.String() {
					t.Errorf("expected due_id %s, got %s", dueAID, res.Receipt.DueID)
				}
				if res.Receipt.TenantID != tenantA.ID.String() {
					t.Errorf("expected tenant_id %s, got %s", tenantA.ID, res.Receipt.TenantID)
				}
				if res.Receipt.AmountPaise != 1500000 {
					t.Errorf("expected amount_paise 1500000, got %d", res.Receipt.AmountPaise)
				}
				if res.Receipt.UPITxnID != upiTxn {
					t.Errorf("expected upi_txn_id %s, got %s", upiTxn, res.Receipt.UPITxnID)
				}
			},
		},
		{
			name:           "Cross-tenant isolation: Tenant B cannot fetch Tenant A receipt",
			currentTenant:  tenantB,
			paymentStore:   store,
			pathParam:      paymentAID.String(),
			expectedStatus: http.StatusNotFound,
		},
		{
			name:           "Non-existent payment returns 404",
			currentTenant:  tenantA,
			paymentStore:   store,
			pathParam:      uuid.New().String(),
			expectedStatus: http.StatusNotFound,
		},
		{
			name:           "Malformed UUID returns 400",
			currentTenant:  tenantA,
			paymentStore:   store,
			pathParam:      "not-a-valid-uuid",
			expectedStatus: http.StatusBadRequest,
		},
		{
			name:           "Store unavailable returns 503",
			currentTenant:  tenantA,
			paymentStore:   nil,
			pathParam:      paymentAID.String(),
			expectedStatus: http.StatusServiceUnavailable,
		},
	}

	otherPropID := uuid.New()
	crossPropPaymentID := uuid.New()
	nilPropPaymentID := uuid.New()
	store.payments[crossPropPaymentID] = &domain.Payment{
		ID:         crossPropPaymentID,
		PropertyID: &otherPropID,
		DueID:      dueAID,
		TenantID:   tenantA.ID,
		Amount:     1500000,
		MatchedBy:  domain.MatchedByDueCode,
		MatchedAt:  paymentA.MatchedAt,
	}
	store.payments[nilPropPaymentID] = &domain.Payment{
		ID:         nilPropPaymentID,
		PropertyID: nil,
		DueID:      dueAID,
		TenantID:   tenantA.ID,
		Amount:     1500000,
		MatchedBy:  domain.MatchedByDueCode,
		MatchedAt:  paymentA.MatchedAt,
	}

	for _, tc := range []struct {
		name           string
		currentTenant  *domain.Tenant
		paymentStore   api.PaymentStore
		pathParam      string
		expectedStatus int
		verifyBody     func(t *testing.T, body []byte)
	}{} {
		_ = tc
	}
	tests = append(tests,
		struct {
			name           string
			currentTenant  *domain.Tenant
			paymentStore   api.PaymentStore
			pathParam      string
			expectedStatus int
			verifyBody     func(t *testing.T, body []byte)
		}{
			name:           "Cross-property payment for same tenant returns 404",
			currentTenant:  tenantA,
			paymentStore:   store,
			pathParam:      crossPropPaymentID.String(),
			expectedStatus: http.StatusNotFound,
		},
		struct {
			name           string
			currentTenant  *domain.Tenant
			paymentStore   api.PaymentStore
			pathParam      string
			expectedStatus int
			verifyBody     func(t *testing.T, body []byte)
		}{
			name:           "Nil property_id payment fails closed with 404",
			currentTenant:  tenantA,
			paymentStore:   store,
			pathParam:      nilPropPaymentID.String(),
			expectedStatus: http.StatusNotFound,
		},
	)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			router, _ := setupTenantReceiptRouter(t, tc.paymentStore, tc.currentTenant)

			req := httptest.NewRequest(http.MethodGet, "/api/tenant/payments/"+tc.pathParam+"/receipt", nil)
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != tc.expectedStatus {
				t.Fatalf("expected HTTP status %d, got %d. Body: %s", tc.expectedStatus, w.Code, w.Body.String())
			}
			if tc.verifyBody != nil {
				tc.verifyBody(t, w.Body.Bytes())
			}
		})
	}
}

type stubReceiptGatewayRepo struct {
	api.GatewayPaymentRepo
	refunds map[uuid.UUID][]domain.GatewayRefund
	err     error
}

func (s *stubReceiptGatewayRepo) ListRefundsByPayment(_ context.Context, paymentID uuid.UUID) ([]domain.GatewayRefund, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.refunds[paymentID], nil
}

func TestTenantPaymentReceipt_EligibilityAndRefunds(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	tenant := &domain.Tenant{ID: uuid.New(), PropertyID: propID, Status: domain.TenantStatusActive}
	now := time.Now().UTC().Truncate(time.Second)

	unappliedID := uuid.New()
	zeroMatchedID := uuid.New()
	pendingOnlyID := uuid.New()
	partialID := uuid.New()
	fullID := uuid.New()
	overRefundID := uuid.New()

	pStore := &stubReceiptPaymentStore{payments: map[uuid.UUID]*domain.Payment{
		unappliedID:   {ID: unappliedID, PropertyID: &propID, TenantID: tenant.ID, Amount: 100000, MatchedAt: now, IsUnapplied: true},
		zeroMatchedID: {ID: zeroMatchedID, PropertyID: &propID, TenantID: tenant.ID, Amount: 100000, IsUnapplied: false},
		pendingOnlyID: {ID: pendingOnlyID, PropertyID: &propID, TenantID: tenant.ID, Amount: 100000, MatchedAt: now},
		partialID:     {ID: partialID, PropertyID: &propID, TenantID: tenant.ID, Amount: 100000, MatchedAt: now},
		fullID:        {ID: fullID, PropertyID: &propID, TenantID: tenant.ID, Amount: 100000, MatchedAt: now},
		overRefundID:  {ID: overRefundID, PropertyID: &propID, TenantID: tenant.ID, Amount: 100000, MatchedAt: now},
	}}
	gRepo := &stubReceiptGatewayRepo{refunds: map[uuid.UUID][]domain.GatewayRefund{
		pendingOnlyID: {
			{AmountPaise: 40000, Status: domain.RefundStatusPending},
			{AmountPaise: 10000, Status: domain.RefundStatusFailed},
			{AmountPaise: 5000, Status: domain.RefundStatusCancelled},
		},
		partialID: {
			{AmountPaise: 30000, Status: domain.RefundStatusSucceeded},
			{AmountPaise: 10000, Status: domain.RefundStatusPending},
		},
		fullID: {
			{AmountPaise: 100000, Status: domain.RefundStatusSucceeded},
		},
		overRefundID: {
			{AmountPaise: 120000, Status: domain.RefundStatusSucceeded},
		},
	}}

	h := &api.Handlers{Deps: api.Deps{PaymentStore: pStore, GatewayPaymentRepo: gRepo}}
	r := gin.New()
	r.GET("/api/tenant/payments/:id/receipt", func(c *gin.Context) {
		c.Set(auth.ContextTenantKey, tenant)
		h.TenantPaymentReceipt(c)
	})

	call := func(id uuid.UUID) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/tenant/payments/"+id.String()+"/receipt", nil))
		return w
	}

	if w := call(unappliedID); w.Code != http.StatusNotFound {
		t.Fatalf("unapplied payment must return 404, got %d", w.Code)
	}
	if w := call(zeroMatchedID); w.Code != http.StatusNotFound {
		t.Fatalf("zero matched_at must return 404, got %d", w.Code)
	}
	if w := call(overRefundID); w.Code != http.StatusInternalServerError {
		t.Fatalf("over-refund must return 500 integrity error, got %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Receipt struct {
			Status             string `json:"receipt_status"`
			AmountPaise        int64  `json:"amount_paise"`
			RefundedPaise      int64  `json:"refunded_amount_paise"`
			PendingRefundPaise int64  `json:"pending_refund_amount_paise"`
			NetPaise           int64  `json:"net_amount_paise"`
		} `json:"receipt"`
	}

	wPend := call(pendingOnlyID)
	_ = json.Unmarshal(wPend.Body.Bytes(), &resp)
	if wPend.Code != http.StatusOK || resp.Receipt.Status != "paid" || resp.Receipt.RefundedPaise != 0 || resp.Receipt.NetPaise != 100000 || resp.Receipt.PendingRefundPaise != 40000 {
		t.Fatalf("pending-only refund mismatch: code=%d body=%s", wPend.Code, wPend.Body.String())
	}

	wPart := call(partialID)
	resp.Receipt = struct {
		Status             string `json:"receipt_status"`
		AmountPaise        int64  `json:"amount_paise"`
		RefundedPaise      int64  `json:"refunded_amount_paise"`
		PendingRefundPaise int64  `json:"pending_refund_amount_paise"`
		NetPaise           int64  `json:"net_amount_paise"`
	}{}
	_ = json.Unmarshal(wPart.Body.Bytes(), &resp)
	if wPart.Code != http.StatusOK || resp.Receipt.Status != "partially_refunded" || resp.Receipt.RefundedPaise != 30000 || resp.Receipt.NetPaise != 70000 || resp.Receipt.PendingRefundPaise != 10000 {
		t.Fatalf("partial refund mismatch: code=%d body=%s", wPart.Code, wPart.Body.String())
	}

	wFull := call(fullID)
	_ = json.Unmarshal(wFull.Body.Bytes(), &resp)
	if wFull.Code != http.StatusOK || resp.Receipt.Status != "refunded" || resp.Receipt.RefundedPaise != 100000 || resp.Receipt.NetPaise != 0 {
		t.Fatalf("full refund mismatch: code=%d body=%s", wFull.Code, wFull.Body.String())
	}
}
