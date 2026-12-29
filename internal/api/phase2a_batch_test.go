package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/collector"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/finance"
)

type p2aDueStore struct {
	DueStore
	due *domain.Due
}

func (s *p2aDueStore) GetByID(_ context.Context, _ uuid.UUID) (*domain.Due, error) {
	cp := *s.due
	return &cp, nil
}

type p2aPropStore struct {
	PropertyStore
	prop *domain.Property
}

func (s *p2aPropStore) GetByID(_ context.Context, _ uuid.UUID) (*domain.Property, error) {
	cp := *s.prop
	return &cp, nil
}

type p2aTenantStore struct {
	TenantStore
	tenant *domain.Tenant
}

func (s *p2aTenantStore) GetByID(_ context.Context, _ uuid.UUID) (*domain.Tenant, error) {
	cp := *s.tenant
	return &cp, nil
}

type p2aIntentStore struct {
	open *domain.PaymentIntent
}

func (s *p2aIntentStore) Create(_ context.Context, p *domain.PaymentIntent) error {
	cp := *p
	s.open = &cp
	return nil
}
func (s *p2aIntentStore) LatestOpenForDue(_ context.Context, _ uuid.UUID) (*domain.PaymentIntent, error) {
	if s.open == nil {
		return nil, domain.ErrNotFound
	}
	cp := *s.open
	return &cp, nil
}

type p2aCashfreeOrders struct {
	createCalls int
}

func (c *p2aCashfreeOrders) CreateUPIOrder(_ context.Context, _ string, _ int64, _, _ string, _ ...string) (string, *time.Time, error) {
	c.createCalls++
	exp := time.Now().UTC().Add(time.Hour)
	return "session_created_1", &exp, nil
}
func (c *p2aCashfreeOrders) GetOrder(_ context.Context, orderID string) (*cashfree.OrderDetails, error) {
	return &cashfree.OrderDetails{OrderID: orderID, OrderStatus: "ACTIVE", PaymentSessionID: "session_created_1"}, nil
}

func TestPhase2A_F_P2_34_GetDueQRIsReadOnlyAndNeverCreatesCashfreeOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pid := uuid.New()
	uid := uuid.New()
	tid := uuid.New()
	dueID := uuid.New()
	phone := "+919999999999"

	intentStore := &p2aIntentStore{}
	cfOrders := &p2aCashfreeOrders{}
	coll := collector.New(intentStore, cfOrders)

	h := &Handlers{Deps: Deps{
		DueStore: &p2aDueStore{due: &domain.Due{
			ID: dueID, PropertyID: pid, TenantID: tid, DueCode: "QR1234", Amount: 50_000, OriginalAmount: 50_000, Status: domain.DueStatusPending,
		}},
		PropertyStore: &p2aPropStore{prop: &domain.Property{
			ID: pid, Name: "Test PG", UPIVPA: "pg@upi", OwnerName: "Owner", PaymentMode: domain.PaymentModeCashfree,
		}},
		TenantStore: &p2aTenantStore{tenant: &domain.Tenant{ID: tid, PropertyID: pid, Phone: &phone}},
		Collector:   coll,
	}}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(auth.ContextClaimsKey, &auth.Claims{UserID: uid, PropertyID: &pid, Role: domain.RoleOwner})
		c.Set(auth.ContextTenantKey, &domain.Tenant{ID: tid, PropertyID: pid, Phone: &phone})
		c.Next()
	})
	r.GET("/owner/dues/:id/qr", h.DueQR)
	r.POST("/owner/dues/:id/qr", h.CreateDueQR)
	r.GET("/tenant/dues/:id/qr", h.TenantDueQR)
	r.POST("/tenant/dues/:id/qr", h.TenantCreateDueQR)

	// 1. Repeated GET requests (owner and tenant) when no active Cashfree session exists must return
	//    static UPI QR PNG and create ZERO external Cashfree orders.
	for _, path := range []string{"/owner/dues/" + dueID.String() + "/qr", "/tenant/dues/" + dueID.String() + "/qr"} {
		for i := 0; i < 2; i++ {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("GET %s #%d expected 200 static UPI QR PNG, got %d body=%s", path, i+1, w.Code, w.Body.String())
			}
			if cfOrders.createCalls != 0 {
				t.Fatalf("GET %s #%d must NEVER create Cashfree order, got createCalls=%d", path, i+1, cfOrders.createCalls)
			}
		}
	}

	// 2. When an active Cashfree intent already exists, GET (owner and tenant) returns it
	//    without calling Cashfree or requiring the mutating atomic intent manager.
	exp := time.Now().UTC().Add(time.Hour)
	existingSess := "existing_sess_99"
	intentStore.open = &domain.PaymentIntent{
		ID: uuid.New(), PropertyID: pid, DueID: dueID, AmountPaise: 50_000,
		Status: domain.IntentCreated, PaymentSessionID: &existingSess, ExpiresAt: &exp,
	}
	for _, path := range []string{"/owner/dues/" + dueID.String() + "/qr", "/tenant/dues/" + dueID.String() + "/qr"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		r.ServeHTTP(w, req)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "existing_sess_99") {
			t.Fatalf("GET %s expected 409 with existing_sess_99, got %d %s", path, w.Code, w.Body.String())
		}
		if cfOrders.createCalls != 0 {
			t.Fatalf("GET %s with active session must not create duplicate Cashfree order, got %d", path, cfOrders.createCalls)
		}
	}

	// 3. POST (owner and tenant) invokes the mutating PayIntent path (requiring atomic intent manager
	//    and never silently falling back to static read-only QR).
	for _, path := range []string{"/owner/dues/" + dueID.String() + "/qr", "/tenant/dues/" + dueID.String() + "/qr"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, nil)
		r.ServeHTTP(w, req)
		if w.Code == http.StatusOK {
			t.Fatalf("POST %s must invoke mutating PayIntent path, not static read-only QR", path)
		}
	}
}

func TestPhase2A_F_P2_32_FinanceActionAndBudgetIDValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pid := uuid.New()
	uid := uuid.New()
	fMem := finance.NewMemoryStore()
	fSvc := finance.NewService(fMem, nil)
	h := &Handlers{Deps: Deps{Finance: fSvc, FinanceEnabled: true}}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(auth.ContextClaimsKey, &auth.Claims{UserID: uid, PropertyID: &pid, Role: domain.RoleOwner})
		c.Next()
	})
	r.POST("/finance/approvals/:id/:action", h.DecideFinanceApproval)
	r.POST("/finance/recommendations/:id/:action", h.RecommendationAction)
	r.PATCH("/finance/budgets/:id", h.PatchBudget)

	// 1. DecideFinanceApproval rejects invalid :action with 400 (never silently treats as reject).
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/finance/approvals/"+uuid.New().String()+"/typo_action", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("DecideFinanceApproval invalid action: want 400, got %d %s", w.Code, w.Body.String())
	}

	// 1b. RecommendationAction rejects invalid :action with 400 before DB lookup.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/finance/recommendations/"+uuid.New().String()+"/bogus_action", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("RecommendationAction invalid action: want 400, got %d %s", w.Code, w.Body.String())
	}

	// 2. PatchBudget rejects invalid UUID :id and rejects body ID mismatch.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/finance/budgets/not-a-uuid", bytes.NewBufferString(`{"category_code":"food","period_month":"2026-09","amount_paise":1000}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("PatchBudget invalid uuid: want 400, got %d %s", w.Code, w.Body.String())
	}

	bid := uuid.New()
	otherID := uuid.New()
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/finance/budgets/"+bid.String(), bytes.NewBufferString(`{"id":"`+otherID.String()+`","category_code":"food","period_month":"2026-09","amount_paise":1000}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("PatchBudget id mismatch: want 400, got %d %s", w.Code, w.Body.String())
	}
}
