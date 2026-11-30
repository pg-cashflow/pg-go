package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type mockPlatformRefundRecoveryService struct {
	listItems      []domain.PlatformRefundDeadLetterItem
	listTotal      int
	listErr        error
	lastFilter     domain.PlatformRefundDeadLetterFilter
	detail         *domain.PlatformRefundDeadLetterDetail
	getErr         error
	lastCommandID  int64
	reconcileRes   *domain.PlatformRefundRecoveryResult
	reconcileErr   error
	lastReconcile  domain.PlatformRefundReconcileRequest
	lastActorID    uuid.UUID
	requeueRes     *domain.PlatformRefundRecoveryResult
	requeueErr     error
	lastRequeue    domain.PlatformRefundRequeueRequest
}

func (m *mockPlatformRefundRecoveryService) ListDeadLetters(_ context.Context, filter domain.PlatformRefundDeadLetterFilter) ([]domain.PlatformRefundDeadLetterItem, int, error) {
	m.lastFilter = filter
	return m.listItems, m.listTotal, m.listErr
}

func (m *mockPlatformRefundRecoveryService) GetDeadLetter(_ context.Context, commandID int64) (*domain.PlatformRefundDeadLetterDetail, error) {
	m.lastCommandID = commandID
	return m.detail, m.getErr
}

func (m *mockPlatformRefundRecoveryService) ReconcileDeadLetter(_ context.Context, actorID uuid.UUID, commandID int64, req domain.PlatformRefundReconcileRequest) (*domain.PlatformRefundRecoveryResult, error) {
	m.lastActorID = actorID
	m.lastCommandID = commandID
	m.lastReconcile = req
	return m.reconcileRes, m.reconcileErr
}

func (m *mockPlatformRefundRecoveryService) RequeueDeadLetter(_ context.Context, actorID uuid.UUID, commandID int64, req domain.PlatformRefundRequeueRequest) (*domain.PlatformRefundRecoveryResult, error) {
	m.lastActorID = actorID
	m.lastCommandID = commandID
	m.lastRequeue = req
	return m.requeueRes, m.requeueErr
}

func setupPlatformRefundTestRouter(t *testing.T, svc PlatformRefundRecoveryService) (*gin.Engine, string, *domain.User) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	const secret = "platform-refund-test-secret-32-chars"
	r := NewRouter(Deps{
		JWTSecret:              secret,
		PlatformRefundRecovery: svc,
	})
	ops := &domain.User{
		ID:    uuid.New(),
		Role:  domain.RolePlatformOps,
		Phone: "+919000000099",
	}
	tok, err := auth.IssueAccessToken(secret, ops)
	if err != nil {
		t.Fatalf("issue access token: %v", err)
	}
	return r, tok, ops
}

func TestPlatformRefunds_RBAC(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const secret = "platform-refund-rbac-secret-32-chars"
	svc := &mockPlatformRefundRecoveryService{}
	r := NewRouter(Deps{
		JWTSecret:              secret,
		PlatformRefundRecovery: svc,
	})
	propID := uuid.New()
	tenantID := uuid.New()

	cases := []struct {
		name     string
		user     *domain.User
		wantCode int
	}{
		{"unauthenticated", nil, http.StatusUnauthorized},
		{"owner", &domain.User{ID: uuid.New(), Role: domain.RoleOwner, Phone: "+919000000001", PropertyID: &propID}, http.StatusForbidden},
		{"manager", &domain.User{ID: uuid.New(), Role: domain.RoleManager, Phone: "+919000000002", PropertyID: &propID}, http.StatusForbidden},
		{"tenant", &domain.User{ID: uuid.New(), Role: domain.RoleTenant, Phone: "+919000000003", PropertyID: &propID, TenantID: &tenantID}, http.StatusForbidden},
		{"platform_ops", &domain.User{ID: uuid.New(), Role: domain.RolePlatformOps, Phone: "+919000000004"}, http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/platform/refunds/dead-letters", nil)
			if tc.user != nil {
				tok, err := auth.IssueAccessToken(secret, tc.user)
				if err != nil {
					t.Fatalf("issue token: %v", err)
				}
				req.Header.Set("Authorization", "Bearer "+tok)
			}
			r.ServeHTTP(w, req)
			if w.Code != tc.wantCode {
				t.Fatalf("expected %d, got %d (%s)", tc.wantCode, w.Code, w.Body.String())
			}
		})
	}
}

func TestPlatformRefunds_ListAndGet(t *testing.T) {
	propID := uuid.New()
	refundID := uuid.New()
	paymentID := uuid.New()
	ref := "rfnd_ref_001"
	idemKey := domain.CashfreeRefundIdempotencyKey(refundID)

	svc := &mockPlatformRefundRecoveryService{
		listItems: []domain.PlatformRefundDeadLetterItem{
			{
				CommandID:       42,
				CommandType:     domain.PaymentCommandRefundDispatch,
				CommandStatus:   domain.PaymentCommandStatusDeadLetter,
				PropertyID:      propID,
				RefundID:        refundID,
				PaymentID:       paymentID,
				OrderID:         "ord_123",
				RefundReference: &ref,
				XIdempotencyKey: idemKey,
				AmountPaise:     150000,
				RefundStatus:    domain.RefundStatusInitiated,
				AttemptCount:    12,
				MaxAttempts:     12,
				FenceToken:      3,
				CreatedAt:       time.Now().UTC(),
			},
		},
		listTotal: 1,
		detail: &domain.PlatformRefundDeadLetterDetail{
			Item: domain.PlatformRefundDeadLetterItem{
				CommandID:       42,
				CommandType:     domain.PaymentCommandRefundDispatch,
				CommandStatus:   domain.PaymentCommandStatusDeadLetter,
				PropertyID:      propID,
				RefundID:        refundID,
				PaymentID:       paymentID,
				XIdempotencyKey: idemKey,
			},
			AuditHistory: []domain.PlatformRefundRecoveryAuditEntry{},
		},
	}

	r, tok, _ := setupPlatformRefundTestRouter(t, svc)

	// List with valid filters
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/platform/refunds/dead-letters?status=dead_letter&limit=25&offset=0&property_id="+propID.String(), nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list: expected 200, got %d (%s)", w.Code, w.Body.String())
	}
	if svc.lastFilter.Limit != 25 || svc.lastFilter.Status != "dead_letter" || svc.lastFilter.PropertyID == nil || *svc.lastFilter.PropertyID != propID {
		t.Fatalf("unexpected filter forwarded: %+v", svc.lastFilter)
	}

	// List invalid status -> 400
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/platform/refunds/dead-letters?status=bogus", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid status: expected 400, got %d", w.Code)
	}

	// Get detail -> 200
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/platform/refunds/dead-letters/42", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("get: expected 200, got %d (%s)", w.Code, w.Body.String())
	}
	if svc.lastCommandID != 42 {
		t.Fatalf("expected commandID=42, got %d", svc.lastCommandID)
	}

	// Invalid ID -> 400
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/platform/refunds/dead-letters/not-a-number", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid id: expected 400, got %d", w.Code)
	}
}

func TestPlatformRefunds_ReconcileAndRequeue(t *testing.T) {
	refundID := uuid.New()
	svc := &mockPlatformRefundRecoveryService{
		reconcileRes: &domain.PlatformRefundRecoveryResult{
			Inconclusive: true,
			Outcome:      "inconclusive_404",
			Item: domain.PlatformRefundDeadLetterItem{
				CommandID:       42,
				CommandStatus:   domain.PaymentCommandStatusDeadLetter,
				RefundID:        refundID,
				RefundStatus:    domain.RefundStatusNeedsReview,
				XIdempotencyKey: domain.CashfreeRefundIdempotencyKey(refundID),
			},
		},
		requeueRes: &domain.PlatformRefundRecoveryResult{
			Inconclusive: false,
			Outcome:      "requeued",
			Item: domain.PlatformRefundDeadLetterItem{
				CommandID:       42,
				CommandStatus:   domain.PaymentCommandStatusPending,
				RefundID:        refundID,
				RefundStatus:    domain.RefundStatusInitiated,
				XIdempotencyKey: domain.CashfreeRefundIdempotencyKey(refundID),
			},
		},
	}

	r, tok, ops := setupPlatformRefundTestRouter(t, svc)

	// Reconcile succeeds (200)
	body, _ := json.Marshal(map[string]any{"reason": "Checking Cashfree status after timeout", "expected_fence_token": 3})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/platform/refunds/dead-letters/42/reconcile", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("reconcile: expected 200, got %d (%s)", w.Code, w.Body.String())
	}
	if svc.lastActorID != ops.ID || svc.lastCommandID != 42 {
		t.Fatalf("unexpected actor/command: actor=%s cmd=%d", svc.lastActorID, svc.lastCommandID)
	}

	// Requeue succeeds (200)
	body, _ = json.Marshal(map[string]any{"reason": "Cashfree returned 404; safe controlled requeue", "confirm": true})
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/platform/refunds/dead-letters/42/requeue", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("requeue: expected 200, got %d (%s)", w.Code, w.Body.String())
	}

	// Error mapping checks: blocked requeue -> 409, validation failed -> 422, provider unavailable -> 502
	svc.requeueErr = domain.ErrPlatformRefundRequeueBlocked
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/platform/refunds/dead-letters/42/requeue", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("requeue blocked: expected 409, got %d", w.Code)
	}

	svc.reconcileErr = domain.ErrPlatformRefundValidationFailed
	body, _ = json.Marshal(map[string]any{"reason": "Verify provider status"})
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/platform/refunds/dead-letters/42/reconcile", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("validation failed: expected 422, got %d", w.Code)
	}

	svc.reconcileErr = domain.ErrPlatformRefundProviderFetchFailed
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/platform/refunds/dead-letters/42/reconcile", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("provider failed: expected 502, got %d", w.Code)
	}
}
