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

func (s *stubReceiptPaymentStore) ListByTenant(_ context.Context, tenantID uuid.UUID) ([]domain.Payment, error) {
	if s.err != nil {
		return nil, s.err
	}
	var out []domain.Payment
	for _, p := range s.payments {
		if p != nil && p.TenantID == tenantID {
			out = append(out, *p)
		}
	}
	return out, nil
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
			JWTSecret:          jwtSecret,
			PaymentStore:       store,
			GatewayPaymentRepo: &stubReceiptGatewayRepo{},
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
	refunds       map[uuid.UUID][]domain.GatewayRefund
	aggs          map[uuid.UUID]domain.PaymentRefundAggregate
	corrs         map[uuid.UUID]domain.PaymentCorrectionRoles
	openExcs      map[uuid.UUID]bool
	excAvail      *bool
	batchAggCalls int
	err           error
}

func (s *stubReceiptGatewayRepo) ListRefundsByPayment(_ context.Context, paymentID uuid.UUID) ([]domain.GatewayRefund, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.refunds[paymentID], nil
}

func (s *stubReceiptGatewayRepo) GetPaymentRefundAggregatesBatch(_ context.Context, paymentIDs []uuid.UUID) (map[uuid.UUID]domain.PaymentRefundAggregate, error) {
	s.batchAggCalls++
	if s.err != nil {
		return nil, s.err
	}
	out := make(map[uuid.UUID]domain.PaymentRefundAggregate, len(paymentIDs))
	for _, id := range paymentIDs {
		if explicit, ok := s.aggs[id]; ok {
			out[id] = explicit
			continue
		}
		var agg domain.PaymentRefundAggregate
		agg.PaymentID = id
		for i, rf := range s.refunds[id] {
			if i == 0 || rf.AmountPaise < agg.MinAmountPaise {
				agg.MinAmountPaise = rf.AmountPaise
			}
			switch domain.NormalizeRefundStatus(rf.Status) {
			case domain.RefundStatusSucceeded:
				agg.RefundedPaise += rf.AmountPaise
			case domain.RefundStatusInitiated, domain.RefundStatusPending, domain.RefundStatusOnHold, domain.RefundStatusNeedsReview:
				agg.PendingRefundPaise += rf.AmountPaise
			}
		}
		out[id] = agg
	}
	return out, nil
}

func (s *stubReceiptGatewayRepo) GetPaymentCorrectionRolesBatch(_ context.Context, paymentIDs []uuid.UUID) (map[uuid.UUID]domain.PaymentCorrectionRoles, error) {
	if s.err != nil {
		return nil, s.err
	}
	out := make(map[uuid.UUID]domain.PaymentCorrectionRoles, len(paymentIDs))
	for _, id := range paymentIDs {
		if r, ok := s.corrs[id]; ok {
			out[id] = r
		}
	}
	return out, nil
}

func (s *stubReceiptGatewayRepo) GetOpenReconciliationExceptionsBatch(_ context.Context, paymentIDs []uuid.UUID) (map[uuid.UUID]bool, bool, error) {
	if s.err != nil {
		return nil, false, s.err
	}
	avail := true
	if s.excAvail != nil {
		avail = *s.excAvail
	}
	if !avail {
		return nil, false, nil
	}
	out := make(map[uuid.UUID]bool)
	for _, id := range paymentIDs {
		if s.openExcs[id] {
			out[id] = true
		}
	}
	return out, true, nil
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

func TestTenantReceiptAndPassbookParity_T7ToT13(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	tenant := &domain.Tenant{ID: uuid.New(), PropertyID: propID, Status: domain.TenantStatusActive}
	now := time.Now().UTC().Truncate(time.Second)

	over100ID := uuid.New()
	corrOrigClearID := uuid.New()
	corrOrigPendingID := uuid.New()
	reversalRowID := uuid.New()
	corrReplID := uuid.New()
	unappliedID := uuid.New()
	zeroMatchedID := uuid.New()
	negRefundID := uuid.New()

	// Build 125 succeeded refunds of 100 paise each = 12,500 paise (exceeds LIMIT 100)
	over100Refunds := make([]domain.GatewayRefund, 125)
	for i := range over100Refunds {
		over100Refunds[i] = domain.GatewayRefund{AmountPaise: 100, Status: domain.RefundStatusSucceeded}
	}

	pStore := &stubReceiptPaymentStore{payments: map[uuid.UUID]*domain.Payment{
		over100ID:         {ID: over100ID, PropertyID: &propID, TenantID: tenant.ID, Amount: 20000, MatchedAt: now},
		corrOrigClearID:   {ID: corrOrigClearID, PropertyID: &propID, TenantID: tenant.ID, Amount: 50000, MatchedAt: now, Provider: "cashfree"},
		corrOrigPendingID: {ID: corrOrigPendingID, PropertyID: &propID, TenantID: tenant.ID, Amount: 50000, MatchedAt: now, Provider: "cashfree"},
		reversalRowID:     {ID: reversalRowID, PropertyID: &propID, TenantID: tenant.ID, Amount: -50000, MatchedAt: now, Provider: "correction"},
		corrReplID:        {ID: corrReplID, PropertyID: &propID, TenantID: tenant.ID, Amount: 45000, MatchedAt: now, Provider: "manual"},
		unappliedID:       {ID: unappliedID, PropertyID: &propID, TenantID: tenant.ID, Amount: 10000, MatchedAt: now, IsUnapplied: true},
		zeroMatchedID:     {ID: zeroMatchedID, PropertyID: &propID, TenantID: tenant.ID, Amount: 10000, IsUnapplied: false},
	}}

	gRepo := &stubReceiptGatewayRepo{
		refunds: map[uuid.UUID][]domain.GatewayRefund{
			over100ID:         over100Refunds,
			corrOrigPendingID: {{AmountPaise: 50000, Status: domain.RefundStatusSucceeded}},
		},
		corrs: map[uuid.UUID]domain.PaymentCorrectionRoles{
			corrOrigClearID:   {IsOriginal: true},
			corrOrigPendingID: {IsOriginal: true},
			reversalRowID:     {IsReversal: true},
			corrReplID:        {IsCorrected: true},
		},
		openExcs: map[uuid.UUID]bool{
			corrOrigPendingID: true,
		},
	}

	h := &api.Handlers{Deps: api.Deps{PaymentStore: pStore, GatewayPaymentRepo: gRepo}}
	r := gin.New()
	r.GET("/api/tenant/payments", func(c *gin.Context) {
		c.Set(auth.ContextTenantKey, tenant)
		h.TenantPayments(c)
	})
	r.GET("/api/tenant/payments/:id/receipt", func(c *gin.Context) {
		c.Set(auth.ContextTenantKey, tenant)
		h.TenantPaymentReceipt(c)
	})

	getReceipt := func(id uuid.UUID) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/tenant/payments/"+id.String()+"/receipt", nil))
		return w
	}

	type rcptPayload struct {
		Receipt struct {
			ReceiptStatus        string `json:"receipt_status"`
			ReconciliationStatus string `json:"reconciliation_status"`
			RefundedPaise        int64  `json:"refunded_amount_paise"`
			PendingRefundPaise   int64  `json:"pending_refund_amount_paise"`
			NetPaise             int64  `json:"net_amount_paise"`
		} `json:"receipt"`
	}

	// T7: >100 refund rows must not be truncated by LIMIT 100
	wT7 := getReceipt(over100ID)
	var p7 rcptPayload
	if err := json.Unmarshal(wT7.Body.Bytes(), &p7); err != nil {
		t.Fatalf("T7 unmarshal failed: %v", err)
	}
	if wT7.Code != http.StatusOK || p7.Receipt.RefundedPaise != 12500 || p7.Receipt.NetPaise != 7500 || p7.Receipt.ReceiptStatus != domain.ReceiptStatusPartiallyRefunded || p7.Receipt.ReconciliationStatus != domain.ReconciliationStatusClear {
		t.Fatalf("T7 failed: code=%d body=%s", wT7.Code, wT7.Body.String())
	}

	// T8: corrected original (no open exception) -> reversed + clear
	wT8 := getReceipt(corrOrigClearID)
	var p8 rcptPayload
	_ = json.Unmarshal(wT8.Body.Bytes(), &p8)
	if wT8.Code != http.StatusOK || p8.Receipt.ReceiptStatus != domain.ReceiptStatusReversed || p8.Receipt.ReconciliationStatus != domain.ReconciliationStatusClear {
		t.Fatalf("T8 failed: code=%d body=%s", wT8.Code, wT8.Body.String())
	}

	// T9: corrected original with open exception -> reversed + pending
	wT9 := getReceipt(corrOrigPendingID)
	var p9 rcptPayload
	_ = json.Unmarshal(wT9.Body.Bytes(), &p9)
	if wT9.Code != http.StatusOK || p9.Receipt.ReceiptStatus != domain.ReceiptStatusReversed || p9.Receipt.ReconciliationStatus != domain.ReconciliationStatusPending {
		t.Fatalf("T9 failed: code=%d body=%s", wT9.Code, wT9.Body.String())
	}

	// T10: negative reversal row, unapplied row, zero matched_at -> 404
	for label, id := range map[string]uuid.UUID{"reversal": reversalRowID, "unapplied": unappliedID, "zero_matched": zeroMatchedID} {
		if w := getReceipt(id); w.Code != http.StatusNotFound {
			t.Fatalf("T10 (%s) expected 404, got %d: %s", label, w.Code, w.Body.String())
		}
	}

	// T11: corrected replacement retains independent receipt eligibility -> paid + clear
	wT11 := getReceipt(corrReplID)
	var p11 rcptPayload
	_ = json.Unmarshal(wT11.Body.Bytes(), &p11)
	if wT11.Code != http.StatusOK || p11.Receipt.ReceiptStatus != domain.ReceiptStatusPaid || p11.Receipt.ReconciliationStatus != domain.ReconciliationStatusClear {
		t.Fatalf("T11 failed: code=%d body=%s", wT11.Code, wT11.Body.String())
	}

	// T13: Passbook batched parity (1 batch aggregate call, zero N+1)
	gRepo.batchAggCalls = 0
	wList := httptest.NewRecorder()
	r.ServeHTTP(wList, httptest.NewRequest(http.MethodGet, "/api/tenant/payments", nil))
	if wList.Code != http.StatusOK {
		t.Fatalf("T13 list expected 200, got %d: %s", wList.Code, wList.Body.String())
	}
	if gRepo.batchAggCalls != 1 {
		t.Fatalf("T13 expected exactly 1 batched aggregate query, got %d", gRepo.batchAggCalls)
	}
	var listResp struct {
		Payments []struct {
			ID                   uuid.UUID `json:"id"`
			UIStatus             string    `json:"ui_status"`
			ReceiptStatus        string    `json:"receipt_status"`
			ReconciliationStatus string    `json:"reconciliation_status"`
			RefundedPaise        int64     `json:"refunded_amount_paise"`
			NetPaise             int64     `json:"net_amount_paise"`
		} `json:"payments"`
	}
	if err := json.Unmarshal(wList.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("T13 unmarshal failed: %v", err)
	}
	byID := make(map[uuid.UUID]struct {
		UIStatus, ReceiptStatus, ReconStatus string
		Refunded, Net                        int64
	})
	for _, it := range listResp.Payments {
		byID[it.ID] = struct {
			UIStatus, ReceiptStatus, ReconStatus string
			Refunded, Net                        int64
		}{it.UIStatus, it.ReceiptStatus, it.ReconciliationStatus, it.RefundedPaise, it.NetPaise}
	}
	if got := byID[over100ID]; got.ReceiptStatus != p7.Receipt.ReceiptStatus || got.ReconStatus != p7.Receipt.ReconciliationStatus || got.Refunded != p7.Receipt.RefundedPaise || got.Net != p7.Receipt.NetPaise {
		t.Fatalf("T13 parity mismatch over100: %+v vs %+v", got, p7.Receipt)
	}
	if got := byID[corrOrigPendingID]; got.ReceiptStatus != domain.ReceiptStatusReversed || got.ReconStatus != domain.ReconciliationStatusPending {
		t.Fatalf("T13 corrOrigPending mismatch: %+v", got)
	}
	if got := byID[reversalRowID]; got.ReceiptStatus != domain.ReceiptStatusReversalEntry {
		t.Fatalf("T13 reversalRow mismatch: %+v", got)
	}
	if got := byID[unappliedID]; got.UIStatus != "HELD_UNAPPLIED" || got.ReceiptStatus != "" {
		t.Fatalf("T13 unapplied mismatch: %+v", got)
	}

	// T12a: negative refund amount -> 500 integrity error
	pStore.payments[negRefundID] = &domain.Payment{ID: negRefundID, PropertyID: &propID, TenantID: tenant.ID, Amount: 10000, MatchedAt: now}
	gRepo.aggs = map[uuid.UUID]domain.PaymentRefundAggregate{
		negRefundID: {PaymentID: negRefundID, RefundedPaise: 0, MinAmountPaise: -500},
	}
	if w := getReceipt(negRefundID); w.Code != http.StatusInternalServerError {
		t.Fatalf("T12 negative refund expected 500, got %d: %s", w.Code, w.Body.String())
	}

	// T12b: GatewayPaymentRepo == nil -> 503 Service Unavailable
	hNil := &api.Handlers{Deps: api.Deps{PaymentStore: pStore, GatewayPaymentRepo: nil}}
	rNil := gin.New()
	rNil.GET("/api/tenant/payments/:id/receipt", func(c *gin.Context) {
		c.Set(auth.ContextTenantKey, tenant)
		hNil.TenantPaymentReceipt(c)
	})
	wNil := httptest.NewRecorder()
	rNil.ServeHTTP(wNil, httptest.NewRequest(http.MethodGet, "/api/tenant/payments/"+corrReplID.String()+"/receipt", nil))
	if wNil.Code != http.StatusServiceUnavailable {
		t.Fatalf("T12 nil GatewayPaymentRepo expected 503, got %d: %s", wNil.Code, wNil.Body.String())
	}
}
