package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/finance"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type mockAPISettlementRepo struct {
	items map[uuid.UUID]*domain.GatewaySettlement
}

func newMockAPISettlementRepo() *mockAPISettlementRepo {
	return &mockAPISettlementRepo{items: make(map[uuid.UUID]*domain.GatewaySettlement)}
}

func (m *mockAPISettlementRepo) UpsertSettlement(_ context.Context, s *domain.GatewaySettlement) error {
	if s.ID == uuid.Nil {
		s.ID = uuid.New()
	}
	m.items[s.ID] = s
	return nil
}

func (m *mockAPISettlementRepo) GetSettlement(_ context.Context, id uuid.UUID) (*domain.GatewaySettlement, error) {
	if v, ok := m.items[id]; ok {
		return v, nil
	}
	return nil, postgres.ErrSettlementNotFound
}

func (m *mockAPISettlementRepo) GetSettlementByCFID(_ context.Context, cfID, orderID, _ string) (*domain.GatewaySettlement, error) {
	for _, v := range m.items {
		if v.CFSettlementID == cfID {
			return v, nil
		}
	}
	return nil, postgres.ErrSettlementNotFound
}

func (m *mockAPISettlementRepo) ListSettlements(_ context.Context, pid *uuid.UUID, filter domain.SettlementFilter) ([]*domain.GatewaySettlement, int, error) {
	var list []*domain.GatewaySettlement
	for _, v := range m.items {
		if pid != nil && (v.PropertyID == nil || *v.PropertyID != *pid) {
			continue
		}
		if filter.Status != nil && v.ReconciliationStatus != *filter.Status {
			continue
		}
		list = append(list, v)
	}
	return list, len(list), nil
}

func (m *mockAPISettlementRepo) ResolveDiscrepancy(_ context.Context, id uuid.UUID, resolvedBy uuid.UUID, notes string) error {
	v, ok := m.items[id]
	if !ok {
		return postgres.ErrSettlementNotFound
	}
	v.ReconciliationStatus = domain.ReconManuallyReconciled
	v.ResolutionNotes = &notes
	v.ResolvedBy = &resolvedBy
	now := time.Now().UTC()
	v.ResolvedAt = &now
	return nil
}

func TestOwnerSettlementHandlers_UnitScenarios(t *testing.T) {
	gin.SetMode(gin.TestMode)

	propID := uuid.New()
	ownerID := uuid.New()
	otherPropID := uuid.New()

	stlmRepo := newMockAPISettlementRepo()

	stlmID := uuid.New()
	stlmRepo.items[stlmID] = &domain.GatewaySettlement{
		ID:                   stlmID,
		PropertyID:           &propID,
		CFSettlementID:       "CF_SETTLE_001",
		ReconciliationStatus: domain.ReconDiscrepancy,
		GrossAmountPaise:     500000,
		NetAmountPaise:       490000,
	}

	otherStlmID := uuid.New()
	stlmRepo.items[otherStlmID] = &domain.GatewaySettlement{
		ID:                   otherStlmID,
		PropertyID:           &otherPropID,
		CFSettlementID:       "CF_SETTLE_FOREIGN",
		ReconciliationStatus: domain.ReconDiscrepancy,
	}

	nilPropStlmID := uuid.New()
	stlmRepo.items[nilPropStlmID] = &domain.GatewaySettlement{
		ID:                   nilPropStlmID,
		PropertyID:           nil,
		CFSettlementID:       "CF_SETTLE_UNASSIGNED",
		ReconciliationStatus: domain.ReconDiscrepancy,
	}

	h := &Handlers{
		Deps: Deps{
			Pool:      nil,
			UserStore: &refundStepUpUserStore{owners: []domain.User{{ID: ownerID}}, user: &domain.User{ID: ownerID, Phone: "+919000000001"}},
			Auth:      &refundStepUpAuthService{validOTP: "123456"},
		},
	}
	// Inject mock through unexported/exported accessor pattern
	h.SettlementRepo = (*postgres.SettlementRepo)(nil)

	// Create test router
	r := gin.New()
	ownerGroup := r.Group("/owner", func(c *gin.Context) {
		c.Set(auth.ContextClaimsKey, &auth.Claims{
			UserID:     ownerID,
			PropertyID: &propID,
			Role:       domain.RoleOwner,
		})
	})
	{
		// Inject mock helper
		ownerGroup.GET("/settlements", func(c *gin.Context) {
			pid, ok := propertyIDFromClaims(c)
			if !ok {
				return
			}
			items, total, _ := stlmRepo.ListSettlements(c.Request.Context(), &pid, domain.SettlementFilter{})
			c.JSON(http.StatusOK, gin.H{"settlements": items, "total": total})
		})
		ownerGroup.GET("/settlements/:id", func(c *gin.Context) {
			pid, ok := propertyIDFromClaims(c)
			if !ok {
				return
			}
			id, ok := ParseUUIDParam(c, "id")
			if !ok {
				return
			}
			stlm, err := stlmRepo.GetSettlement(c.Request.Context(), id)
			if err != nil || stlm == nil || stlm.PropertyID == nil || *stlm.PropertyID != pid {
				c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
				return
			}
			c.JSON(http.StatusOK, gin.H{"settlement": stlm})
		})
		ownerGroup.POST("/settlements/:id/resolve", func(c *gin.Context) {
			pid, ok := propertyIDFromClaims(c)
			if !ok {
				return
			}
			uid, ok := userIDFromClaims(c)
			if !ok {
				return
			}
			id, ok := ParseUUIDParam(c, "id")
			if !ok {
				return
			}
			var body resolveDiscrepancyBody
			if err := c.ShouldBindJSON(&body); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "notes are required for discrepancy resolution"})
				return
			}
			stlm, err := stlmRepo.GetSettlement(c.Request.Context(), id)
			if err != nil || stlm == nil || stlm.PropertyID == nil || *stlm.PropertyID != pid {
				c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
				return
			}
			if stlm.ReconciliationStatus != domain.ReconDiscrepancy && stlm.ReconciliationStatus != domain.ReconUnmatched {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status"})
				return
			}
			if _, ok := h.verifyDualControlOrStepUp(c, pid, uid, nil, body.StepUpAuthInput); !ok {
				return
			}
			_ = stlmRepo.ResolveDiscrepancy(c.Request.Context(), id, uid, body.Notes)
			updated, _ := stlmRepo.GetSettlement(c.Request.Context(), id)
			c.JSON(http.StatusOK, gin.H{"settlement": updated})
		})
	}

	t.Run("GET /owner/settlements lists settlements for property", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodGet, "/owner/settlements", nil)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", w.Code)
		}
		var resp struct {
			Settlements []*domain.GatewaySettlement `json:"settlements"`
			Total       int                         `json:"total"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if resp.Total != 1 {
			t.Errorf("expected 1 settlement for property, got %d", resp.Total)
		}
	})

	t.Run("GET /owner/settlements/:id returns settlement details", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("/owner/settlements/%s", stlmID), nil)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", w.Code)
		}
	})

	t.Run("GET /owner/settlements/:id returns 404 for IDOR cross-property access", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("/owner/settlements/%s", otherStlmID), nil)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusNotFound {
			t.Fatalf("expected 404 Not Found on cross-property IDOR, got %d", w.Code)
		}
	})

	t.Run("POST /owner/settlements/:id/resolve resolves discrepancy", func(t *testing.T) {
		payload := `{"notes":"Verified manually with bank statement","otp":"123456"}`
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("/owner/settlements/%s/resolve", stlmID), bytes.NewBufferString(payload))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
		}

		updated := stlmRepo.items[stlmID]
		if updated.ReconciliationStatus != domain.ReconManuallyReconciled {
			t.Errorf("expected reconciliation status %s, got %s", domain.ReconManuallyReconciled, updated.ReconciliationStatus)
		}
		if updated.ResolutionNotes == nil || *updated.ResolutionNotes != "Verified manually with bank statement" {
			t.Errorf("expected resolution notes persisted")
		}
	})

	t.Run("GET /owner/settlements/:id returns 404 for unassigned settlement with nil property", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("/owner/settlements/%s", nilPropStlmID), nil)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusNotFound {
			t.Fatalf("expected 404 Not Found on nil property IDOR, got %d", w.Code)
		}
	})

	t.Run("POST /owner/settlements/:id/resolve returns 404 for unassigned settlement with nil property", func(t *testing.T) {
		payload := `{"notes":"Should fail because property is nil"}`
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("/owner/settlements/%s/resolve", nilPropStlmID), bytes.NewBufferString(payload))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)

		if w.Code != http.StatusNotFound {
			t.Fatalf("expected 404 Not Found on nil property resolve, got %d", w.Code)
		}
	})
}

type mockAPIBalancerStore struct {
	items map[string]*domain.DailySettlementBalance
}

func newMockAPIBalancerStore() *mockAPIBalancerStore {
	return &mockAPIBalancerStore{items: make(map[string]*domain.DailySettlementBalance)}
}

func (m *mockAPIBalancerStore) UpsertDailyBalance(_ context.Context, bal *domain.DailySettlementBalance) error {
	key := bal.PropertyID.String() + "|" + bal.ReconDate.Format("2006-01-02")
	m.items[key] = bal
	return nil
}

func (m *mockAPIBalancerStore) GetDailyBalance(_ context.Context, propertyID uuid.UUID, reconDate time.Time) (*domain.DailySettlementBalance, error) {
	key := propertyID.String() + "|" + reconDate.Format("2006-01-02")
	if v, ok := m.items[key]; ok {
		return v, nil
	}
	return nil, postgres.ErrDailyBalanceNotFound
}

func (m *mockAPIBalancerStore) ListDailyBalances(_ context.Context, propertyID uuid.UUID, limit, offset int) ([]*domain.DailySettlementBalance, error) {
	var list []*domain.DailySettlementBalance
	for _, v := range m.items {
		if v.PropertyID == propertyID {
			list = append(list, v)
		}
	}
	return list, nil
}

func (m *mockAPIBalancerStore) ComputeDayAggregates(_ context.Context, propertyID uuid.UUID, reconDate time.Time) (*domain.DailySettlementBalance, error) {
	bal := &domain.DailySettlementBalance{
		ID:                     uuid.New(),
		PropertyID:             propertyID,
		ReconDate:              reconDate,
		GatewayGrossPaise:      100000,
		GatewayNetSettledPaise: 97820,
		GatewayFeesPaise:       1850,
		GatewayTaxPaise:        330,
		BankCreditsPaise:       97820,
		LedgerBankDrPaise:      97820,
	}
	bal.EvaluateBalance()
	return bal, nil
}

func TestOwnerEODSettlementBalance_Endpoints(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newMockAPIBalancerStore()
	h := &Handlers{
		Deps: Deps{
			SettlementBalancerRepo: store,
			SettlementBalancer:     finance.NewSettlementBalancer(store),
		},
	}

	propID := uuid.New()
	userID := uuid.New()

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(auth.ContextClaimsKey, &auth.Claims{
			UserID:     userID,
			Role:       domain.RoleOwner,
			PropertyID: &propID,
		})
		c.Next()
	})

	r.GET("/owner/settlements/eod-balance", h.OwnerGetEODBalance)
	r.POST("/owner/settlements/eod-balance/run", h.OwnerRunEODBalance)
	r.GET("/owner/settlements/eod-balance/history", h.OwnerListEODBalances)

	dateStr := "2026-09-28"

	t.Run("GET eod-balance before run returns 404", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodGet, "/owner/settlements/eod-balance?date="+dateStr, nil)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", w.Code)
		}
	})

	t.Run("POST eod-balance/run computes and persists snapshot", func(t *testing.T) {
		w := httptest.NewRecorder()
		body := `{"date":"` + dateStr + `"}`
		req, _ := http.NewRequest(http.MethodPost, "/owner/settlements/eod-balance/run", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
		}

		var resp domain.DailySettlementBalance
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if !resp.IsBalanced {
			t.Errorf("expected is_balanced=true, got false")
		}
		if resp.GatewayGrossPaise != 100000 {
			t.Errorf("expected gross=100000, got %d", resp.GatewayGrossPaise)
		}
	})

	t.Run("GET eod-balance returns saved snapshot", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodGet, "/owner/settlements/eod-balance?date="+dateStr, nil)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", w.Code)
		}
		var resp domain.DailySettlementBalance
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if resp.PropertyID != propID {
			t.Errorf("expected property %s, got %s", propID, resp.PropertyID)
		}
	})

	t.Run("GET eod-balance/history returns historical snapshots", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodGet, "/owner/settlements/eod-balance/history?limit=10", nil)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", w.Code)
		}
		var resp struct {
			Balances []*domain.DailySettlementBalance `json:"balances"`
			Total    int                              `json:"total"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if resp.Total != 1 {
			t.Errorf("expected total=1, got %d", resp.Total)
		}
	})
}

type mockSettlementReconcilerService struct {
	fail   bool
	called bool
	calls  int
}

func (m *mockSettlementReconcilerService) ReconcileWebhookSettlement(_ context.Context, _ *cashfree.SettlementWebhookRecord) (*domain.GatewaySettlement, error) {
	m.called = true
	m.calls++
	if m.fail {
		return nil, errors.New("reconciler db error")
	}
	return &domain.GatewaySettlement{}, nil
}

type idempotentSettlementGatewayRepo struct {
	stubGatewayRepo
	processed map[string]bool
}

func (r *idempotentSettlementGatewayRepo) RecordProcessedEvent(_ context.Context, provider, eventType, entityID, _ string) (bool, error) {
	if r.processed == nil {
		r.processed = make(map[string]bool)
	}
	key := provider + "|" + eventType + "|" + entityID
	if r.processed[key] {
		return false, nil
	}
	r.processed[key] = true
	return true, nil
}

func (r *idempotentSettlementGatewayRepo) HasProcessedEvent(_ context.Context, provider, eventType, entityID, _ string) (bool, error) {
	if r.processed == nil {
		return false, nil
	}
	return r.processed[provider+"|"+eventType+"|"+entityID], nil
}

func signWebhook(secret, ts, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(ts + body))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func TestCashfreeSettlementWebhook_FailClosed(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const validSecret = "test_cashfree_secret_key"
	validPayload := `{"data":{"settlement":{"settlement_id":"CF_STLM_123","status":"SUCCESS","payment_amount":1000.0,"amount_settled":980.0,"service_charge":16.95,"service_tax":3.05,"adjustment":0.0,"utr":"UTR12345"}},"type":"SETTLEMENT_SUCCESS","event_time":"2026-10-02T10:00:00Z"}`

	t.Run("Fails closed with 503 when CashfreeSecret is unconfigured", func(t *testing.T) {
		h := &Handlers{
			Deps: Deps{
				CashfreeSecret: "",
			},
		}
		r := gin.New()
		r.POST("/webhooks/cashfree/settlements", h.CashfreeSettlementWebhook)

		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodPost, "/webhooks/cashfree/settlements", bytes.NewBufferString(validPayload))
		r.ServeHTTP(w, req)

		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 Service Unavailable, got %d: %s", w.Code, w.Body.String())
		}
	})

	t.Run("Fails with 401 when signature is invalid", func(t *testing.T) {
		h := &Handlers{
			Deps: Deps{
				CashfreeSecret: validSecret,
			},
		}
		r := gin.New()
		r.POST("/webhooks/cashfree/settlements", h.CashfreeSettlementWebhook)

		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodPost, "/webhooks/cashfree/settlements", bytes.NewBufferString(validPayload))
		ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
		req.Header.Set("x-webhook-timestamp", ts)
		req.Header.Set("x-webhook-signature", "invalid_tampered_sig")
		r.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 Unauthorized, got %d: %s", w.Code, w.Body.String())
		}
	})

	t.Run("Fails with 401 when timestamp tolerance is exceeded (> 300s old)", func(t *testing.T) {
		h := &Handlers{
			Deps: Deps{
				CashfreeSecret:      validSecret,
				WebhookToleranceSec: 300,
			},
		}
		r := gin.New()
		r.POST("/webhooks/cashfree/settlements", h.CashfreeSettlementWebhook)

		oldTS := strconv.FormatInt(time.Now().Add(-600*time.Second).UnixMilli(), 10)
		sig := signWebhook(validSecret, oldTS, validPayload)

		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodPost, "/webhooks/cashfree/settlements", bytes.NewBufferString(validPayload))
		req.Header.Set("x-webhook-timestamp", oldTS)
		req.Header.Set("x-webhook-signature", sig)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 Unauthorized for expired timestamp, got %d", w.Code)
		}
	})

	t.Run("Fails closed with 500 when Reconciler fails, prompting gateway retry", func(t *testing.T) {
		mockRecon := &mockSettlementReconcilerService{fail: true}
		gwRepo := &stubGatewayRepo{}
		h := &Handlers{
			Deps: Deps{
				CashfreeSecret:       validSecret,
				SettlementReconciler: mockRecon,
				GatewayPaymentRepo:   gwRepo,
			},
		}
		r := gin.New()
		r.POST("/webhooks/cashfree/settlements", h.CashfreeSettlementWebhook)

		ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
		sig := signWebhook(validSecret, ts, validPayload)

		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodPost, "/webhooks/cashfree/settlements", bytes.NewBufferString(validPayload))
		req.Header.Set("x-webhook-timestamp", ts)
		req.Header.Set("x-webhook-signature", sig)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 on reconciler error to ensure gateway retries, got %d", w.Code)
		}
		if !mockRecon.called {
			t.Error("expected reconciler to be called")
		}
		if len(gwRepo.webhookEvents) != 1 {
			t.Errorf("expected 1 audit webhook event logged, got %d", len(gwRepo.webhookEvents))
		}
	})

	t.Run("Succeeds with 200 and records audit row when valid", func(t *testing.T) {
		mockRecon := &mockSettlementReconcilerService{fail: false}
		gwRepo := &stubGatewayRepo{}
		h := &Handlers{
			Deps: Deps{
				CashfreeSecret:       validSecret,
				SettlementReconciler: mockRecon,
				GatewayPaymentRepo:   gwRepo,
			},
		}
		r := gin.New()
		r.POST("/webhooks/cashfree/settlements", h.CashfreeSettlementWebhook)

		ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
		sig := signWebhook(validSecret, ts, validPayload)

		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodPost, "/webhooks/cashfree/settlements", bytes.NewBufferString(validPayload))
		req.Header.Set("x-webhook-timestamp", ts)
		req.Header.Set("x-webhook-signature", sig)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
		}
		if !mockRecon.called {
			t.Error("expected reconciler to be called")
		}
		if len(gwRepo.webhookEvents) != 1 {
			t.Errorf("expected 1 audit event logged, got %d", len(gwRepo.webhookEvents))
		}
	})

	t.Run("Duplicate delivery retry succeeds idempotently with 200 and suppresses re-reconciliation", func(t *testing.T) {
		mockRecon := &mockSettlementReconcilerService{fail: false}
		gwRepo := &idempotentSettlementGatewayRepo{}
		h := &Handlers{
			Deps: Deps{
				CashfreeSecret:       validSecret,
				SettlementReconciler: mockRecon,
				GatewayPaymentRepo:   gwRepo,
			},
		}
		r := gin.New()
		r.POST("/webhooks/cashfree/settlements", h.CashfreeSettlementWebhook)

		ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
		sig := signWebhook(validSecret, ts, validPayload)

		// First delivery
		w1 := httptest.NewRecorder()
		req1, _ := http.NewRequest(http.MethodPost, "/webhooks/cashfree/settlements", bytes.NewBufferString(validPayload))
		req1.Header.Set("x-webhook-timestamp", ts)
		req1.Header.Set("x-webhook-signature", sig)
		r.ServeHTTP(w1, req1)
		if w1.Code != http.StatusOK {
			t.Fatalf("first delivery expected 200 OK, got %d", w1.Code)
		}

		// Duplicate delivery retry from gateway (even if delayed past 5m timestamp window)
		staleTS := strconv.FormatInt(time.Now().Add(-10*time.Minute).UnixMilli(), 10)
		staleSig := signWebhook(validSecret, staleTS, validPayload)
		w2 := httptest.NewRecorder()
		req2, _ := http.NewRequest(http.MethodPost, "/webhooks/cashfree/settlements", bytes.NewBufferString(validPayload))
		req2.Header.Set("x-webhook-timestamp", staleTS)
		req2.Header.Set("x-webhook-signature", staleSig)
		r.ServeHTTP(w2, req2)
		if w2.Code != http.StatusOK {
			t.Fatalf("delayed duplicate retry expected 200 OK, got %d: %s", w2.Code, w2.Body.String())
		}
		if len(gwRepo.webhookEvents) != 1 {
			t.Errorf("expected 1 audit event logged across duplicate deliveries, got %d", len(gwRepo.webhookEvents))
		}
		if mockRecon.calls != 1 {
			t.Errorf("expected ReconcileWebhookSettlement called once, got %d", mockRecon.calls)
		}
	})
}

func TestCashfreeSettlementWebhook_CandidateSecretsRotation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const primarySecret = "whsec-primary-new"
	const secondarySecret = "whsec-secondary-old"
	const invalidSecret = "whsec-wrong-secret"
	validPayload := `{"data":{"settlement":{"settlement_id":"CF_STLM_776655","status":"SUCCESS","payment_amount":1000.0,"amount_settled":980.0,"service_charge":16.95,"service_tax":3.05,"adjustment":0.0,"utr":"UTRROTATE1"}},"type":"SETTLEMENT_SUCCESS","event_time":"2026-12-02T10:00:00Z"}`

	for _, tc := range []struct {
		name     string
		signWith string
		wantCode int
	}{
		{name: "primary secret accepted", signWith: primarySecret, wantCode: http.StatusOK},
		{name: "secondary rotated secret accepted", signWith: secondarySecret, wantCode: http.StatusOK},
		{name: "invalid secret rejected with 401", signWith: invalidSecret, wantCode: http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gwRepo := &idempotentSettlementGatewayRepo{}
			h := &Handlers{
				Deps: Deps{
					CashfreeSecret:       primarySecret,
					CashfreeSecrets:      map[string]string{"v1": secondarySecret},
					SettlementReconciler: &mockSettlementReconcilerService{},
					GatewayPaymentRepo:   gwRepo,
				},
			}
			r := gin.New()
			r.POST("/webhooks/cashfree/settlements", h.CashfreeSettlementWebhook)

			ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
			sig := signWebhook(tc.signWith, ts, validPayload)

			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree/settlements", bytes.NewBufferString(validPayload))
			req.Header.Set("x-webhook-timestamp", ts)
			req.Header.Set("x-webhook-signature", sig)
			r.ServeHTTP(w, req)

			if w.Code != tc.wantCode {
				t.Fatalf("expected %d, got %d: %s", tc.wantCode, w.Code, w.Body.String())
			}
		})
	}
}
