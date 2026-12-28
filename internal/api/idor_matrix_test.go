package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/collector"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/finance"
	"github.com/pg-cashflow/pg-go/internal/tenant"
)

type idorTenantRepo struct {
	*isolationTenantRepo
}

func (r *idorTenantRepo) Create(_ context.Context, t *domain.Tenant) error {
	r.tenants[t.ID] = t
	return nil
}

// TestIDORMatrix_CrossPropertyAndCrossTenant proves object-level isolation across
// Owner A/B, Manager A/B, and Tenant A1/A2/B using deterministic fixtures,
// bidirectional negative controls, positive controls, and mutation side-effect checks.
func TestIDORMatrix_CrossPropertyAndCrossTenant(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "idor-matrix-test-secret-key-32-bytes"

	// Deterministic UUIDs for Property A & Property B
	propA := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	propB := uuid.MustParse("22222222-2222-2222-2222-222222222222")

	ownerAID := uuid.MustParse("aaaa0001-0000-0000-0000-000000000001")
	ownerBID := uuid.MustParse("bbbb0001-0000-0000-0000-000000000001")
	mgrAID := uuid.MustParse("aaaa0002-0000-0000-0000-000000000002")
	mgrBID := uuid.MustParse("bbbb0002-0000-0000-0000-000000000002")

	tenantA1ID := uuid.MustParse("aaaa0003-0000-0000-0000-000000000003")
	tenantA2ID := uuid.MustParse("aaaa0004-0000-0000-0000-000000000004")
	tenantBID := uuid.MustParse("bbbb0003-0000-0000-0000-000000000003")

	userA1ID := uuid.MustParse("aaaa0013-0000-0000-0000-000000000013")
	userA2ID := uuid.MustParse("aaaa0014-0000-0000-0000-000000000014")
	userBID := uuid.MustParse("bbbb0013-0000-0000-0000-000000000013")

	ownerA := &domain.User{ID: ownerAID, Role: domain.RoleOwner, PropertyID: &propA, Phone: "+919000000001", TokenVersion: 1}
	ownerB := &domain.User{ID: ownerBID, Role: domain.RoleOwner, PropertyID: &propB, Phone: "+919000000002", TokenVersion: 1}
	mgrA := &domain.User{ID: mgrAID, Role: domain.RoleManager, PropertyID: &propA, Phone: "+919000000003", TokenVersion: 1}
	mgrB := &domain.User{ID: mgrBID, Role: domain.RoleManager, PropertyID: &propB, Phone: "+919000000004", TokenVersion: 1}
	userA1 := &domain.User{ID: userA1ID, Role: domain.RoleTenant, PropertyID: &propA, TenantID: &tenantA1ID, Phone: "+919000000005", TokenVersion: 1}
	userA2 := &domain.User{ID: userA2ID, Role: domain.RoleTenant, PropertyID: &propA, TenantID: &tenantA2ID, Phone: "+919000000006", TokenVersion: 1}
	userB := &domain.User{ID: userBID, Role: domain.RoleTenant, PropertyID: &propB, TenantID: &tenantBID, Phone: "+919000000007", TokenVersion: 1}

	issue := func(u *domain.User) string {
		tok, err := issueTestToken(jwtSecret, u)
		if err != nil {
			t.Fatalf("issue token for %s: %v", u.ID, err)
		}
		return tok
	}
	mgrAFam := uuid.MustParse("aaaa0002-1111-0000-0000-000000000002")
	mgrBFam := uuid.MustParse("bbbb0002-1111-0000-0000-000000000002")
	tokOwnerA := issue(ownerA)
	tokOwnerB := issue(ownerB)
	tokMgrA, err := issueTestToken(jwtSecret, mgrA, &mgrAFam)
	if err != nil {
		t.Fatalf("issue manager A token: %v", err)
	}
	tokMgrB, err := issueTestToken(jwtSecret, mgrB, &mgrBFam)
	if err != nil {
		t.Fatalf("issue manager B token: %v", err)
	}
	tokTenantA1 := issue(userA1)
	tokTenantA2 := issue(userA2)
	tokTenantB := issue(userB)

	strPtr := func(s string) *string { return &s }
	pastAdult := time.Now().UTC().AddDate(-25, 0, 0)
	dueDay := int16(5)
	tA1 := &domain.Tenant{ID: tenantA1ID, PropertyID: propA, Name: "Tenant A1", Phone: strPtr("+919000000005"), RentAmount: 1000000, DueDay: &dueDay, Status: domain.TenantStatusActive, MajorityDate: &pastAdult}
	tA2 := &domain.Tenant{ID: tenantA2ID, PropertyID: propA, Name: "Tenant A2", Phone: strPtr("+919000000006"), RentAmount: 1100000, DueDay: &dueDay, Status: domain.TenantStatusActive, MajorityDate: &pastAdult}
	tB := &domain.Tenant{ID: tenantBID, PropertyID: propB, Name: "Tenant B", Phone: strPtr("+919000000007"), RentAmount: 1200000, DueDay: &dueDay, Status: domain.TenantStatusActive, MajorityDate: &pastAdult}

	now := time.Now().UTC()
	dueA1 := &domain.Due{ID: uuid.MustParse("d0000001-0000-0000-0000-000000000001"), PropertyID: propA, TenantID: tenantA1ID, Kind: domain.DueKindRent, DueCode: "RENT-A1", Amount: 1000000, OriginalAmount: 1000000, Status: domain.DueStatusPending, PeriodStart: now, PeriodEnd: now.AddDate(0, 1, 0), DueDate: now.AddDate(0, 0, 5)}
	dueA2 := &domain.Due{ID: uuid.MustParse("d0000002-0000-0000-0000-000000000002"), PropertyID: propA, TenantID: tenantA2ID, Kind: domain.DueKindRent, DueCode: "RENT-A2", Amount: 1100000, OriginalAmount: 1100000, Status: domain.DueStatusPending, PeriodStart: now, PeriodEnd: now.AddDate(0, 1, 0), DueDate: now.AddDate(0, 0, 5)}
	dueB := &domain.Due{ID: uuid.MustParse("d0000003-0000-0000-0000-000000000003"), PropertyID: propB, TenantID: tenantBID, Kind: domain.DueKindRent, DueCode: "RENT-B", Amount: 1200000, OriginalAmount: 1200000, Status: domain.DueStatusPending, PeriodStart: now, PeriodEnd: now.AddDate(0, 1, 0), DueDate: now.AddDate(0, 0, 5)}

	payA1 := domain.Payment{ID: uuid.MustParse("e0000001-0000-0000-0000-000000000001"), PropertyID: &propA, TenantID: tenantA1ID, DueID: dueA1.ID, Amount: 1000000, MatchedAt: now}
	payA2 := domain.Payment{ID: uuid.MustParse("e0000002-0000-0000-0000-000000000002"), PropertyID: &propA, TenantID: tenantA2ID, DueID: dueA2.ID, Amount: 1100000, MatchedAt: now}
	payB := domain.Payment{ID: uuid.MustParse("e0000003-0000-0000-0000-000000000003"), PropertyID: &propB, TenantID: tenantBID, DueID: dueB.ID, Amount: 1200000, MatchedAt: now}

	propStore := &scopeTestPropertyStore{
		props: map[uuid.UUID]*domain.Property{
			propA: {ID: propA, Name: "Property A", UPIVPA: "a@upi", OwnerName: "Owner A"},
			propB: {ID: propB, Name: "Property B", UPIVPA: "b@upi", OwnerName: "Owner B"},
		},
		owners: map[uuid.UUID]map[uuid.UUID]bool{
			propA: {ownerAID: true},
			propB: {ownerBID: true},
		},
	}
	userStore := &scopeTestUserStore{
		users: map[uuid.UUID]*domain.User{
			ownerAID: ownerA, ownerBID: ownerB,
			mgrAID: mgrA, mgrBID: mgrB,
			userA1ID: userA1, userA2ID: userA2, userBID: userB,
		},
	}
	tenantStore := &idorTenantRepo{
		isolationTenantRepo: &isolationTenantRepo{
			tenants: map[uuid.UUID]*domain.Tenant{
				tenantA1ID: tA1, tenantA2ID: tA2, tenantBID: tB,
			},
		},
	}
	dueStore := &isolationDueStore{
		dues: map[uuid.UUID]*domain.Due{
			dueA1.ID: dueA1, dueA2.ID: dueA2, dueB.ID: dueB,
		},
	}
	paymentStore := &isolationPaymentStore{
		payments: []domain.Payment{payA1, payA2, payB},
	}
	finStore := finance.NewMemoryStore()
	expA := uuid.MustParse("f0000001-0000-0000-0000-000000000001")
	expB := uuid.MustParse("f0000002-0000-0000-0000-000000000002")
	for _, e := range []*domain.Expense{
		{ID: expA, PropertyID: propA, IdempotencyKey: "idor-exp-a", AmountPaise: 50000, Status: domain.ExpenseApproved},
		{ID: expB, PropertyID: propB, IdempotencyKey: "idor-exp-b", AmountPaise: 60000, Status: domain.ExpenseApproved},
	} {
		if err := finStore.InsertExpense(context.Background(), e); err != nil {
			t.Fatalf("seed expense %s: %v", e.ID, err)
		}
	}

	capStore := &capStoreStub{
		grants: map[string]bool{
			propA.String() + "|" + mgrAID.String() + "|expenses.void": true,
			propA.String() + "|" + mgrAID.String() + "|expenses.post": true,
			propB.String() + "|" + mgrBID.String() + "|expenses.void": true,
			propB.String() + "|" + mgrBID.String() + "|expenses.post": true,
		},
	}

	authRepo := &elevatedManagerSessionStore{
		SessionStore: userStore,
		elevated:     map[uuid.UUID]bool{mgrAFam: true, mgrBFam: true},
	}

	router := NewRouter(Deps{
		JWTSecret:          jwtSecret,
		PropertyStore:      propStore,
		AuthUserRepo:       authRepo,
		AuthTenantRepo:     tenantStore,
		UserStore:          userStore,
		TenantStore:        tenantStore,
		Tenants:            tenant.NewService(tenantStore, nil, nil, nil),
		DueStore:           dueStore,
		PaymentStore:       paymentStore,
		GatewayPaymentRepo: &isolationGatewayRepo{},
		Finance:            finance.NewService(finStore, nil),
		FinanceEnabled:     true,
		CapabilityStore:    capStore,
		Collector:          collector.New(nil, nil),
		KYCSvc:             verifiedKYCSvc(),
	})

	doReq := func(method, path, token, propHdr, body string) *httptest.ResponseRecorder {
		var r *strings.Reader
		if body != "" {
			r = strings.NewReader(body)
		} else {
			r = strings.NewReader("")
		}
		req := httptest.NewRequest(method, path, r)
		req.Header.Set("Authorization", "Bearer "+token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if strings.Contains(path, "/finance/expenses/") && strings.HasSuffix(path, "/payments") {
			req.Header.Set("Idempotency-Key", "idor-test-"+uuid.NewString())
		}
		if propHdr != "" {
			req.Header.Set("X-Property-ID", propHdr)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// 1. Owner A <-> Owner B cross-property isolation (both directions + positive controls + mutation checks)
	t.Run("Owner cross-property tenant PATCH is denied and does not mutate", func(t *testing.T) {
		// Owner A -> Tenant B -> denied
		w1 := doReq(http.MethodPatch, "/api/owner/tenants/"+tenantBID.String(), tokOwnerA, "", `{"name":"Hacked B"}`)
		if w1.Code != http.StatusNotFound && w1.Code != http.StatusForbidden {
			t.Fatalf("Owner A patching Tenant B: want 403/404, got %d body=%s", w1.Code, w1.Body.String())
		}
		if got, _ := tenantStore.GetByID(context.Background(), tenantBID); got.Name != "Tenant B" {
			t.Fatalf("Tenant B was mutated by Owner A: got name %q", got.Name)
		}

		// Owner B -> Tenant A1 -> denied
		w2 := doReq(http.MethodPatch, "/api/owner/tenants/"+tenantA1ID.String(), tokOwnerB, "", `{"name":"Hacked A1"}`)
		if w2.Code != http.StatusNotFound && w2.Code != http.StatusForbidden {
			t.Fatalf("Owner B patching Tenant A1: want 403/404, got %d body=%s", w2.Code, w2.Body.String())
		}
		if got, _ := tenantStore.GetByID(context.Background(), tenantA1ID); got.Name != "Tenant A1" {
			t.Fatalf("Tenant A1 was mutated by Owner B: got name %q", got.Name)
		}

		// Positive control: Owner A -> Tenant A1 -> allowed
		wPos := doReq(http.MethodPatch, "/api/owner/tenants/"+tenantA1ID.String(), tokOwnerA, "", `{"name":"Tenant A1 Updated"}`)
		if wPos.Code != http.StatusOK {
			t.Fatalf("Positive control Owner A patching Tenant A1: want 200, got %d body=%s", wPos.Code, wPos.Body.String())
		}
	})

	t.Run("Owner cross-property due waive is denied and does not mutate", func(t *testing.T) {
		w1 := doReq(http.MethodPost, "/api/owner/dues/"+dueB.ID.String()+"/waive", tokOwnerA, "", `{"reason":"cross prop waive"}`)
		if w1.Code != http.StatusNotFound && w1.Code != http.StatusForbidden {
			t.Fatalf("Owner A waiving Due B: want 403/404, got %d body=%s", w1.Code, w1.Body.String())
		}
		if got, _ := dueStore.GetByID(context.Background(), dueB.ID); got.Status != domain.DueStatusPending {
			t.Fatalf("Due B status was mutated by Owner A: got %s", got.Status)
		}

		w2 := doReq(http.MethodPost, "/api/owner/dues/"+dueA1.ID.String()+"/waive", tokOwnerB, "", `{"reason":"cross prop waive"}`)
		if w2.Code != http.StatusNotFound && w2.Code != http.StatusForbidden {
			t.Fatalf("Owner B waiving Due A1: want 403/404, got %d body=%s", w2.Code, w2.Body.String())
		}
		if got, _ := dueStore.GetByID(context.Background(), dueA1.ID); got.Status != domain.DueStatusPending {
			t.Fatalf("Due A1 status was mutated by Owner B: got %s", got.Status)
		}
	})

	t.Run("Owner cross-property X-Property-ID and switch are rejected", func(t *testing.T) {
		w1 := doReq(http.MethodGet, "/api/owner/tenants", tokOwnerA, propB.String(), "")
		if w1.Code != http.StatusForbidden {
			t.Fatalf("Owner A with foreign X-Property-ID=propB: want 403, got %d body=%s", w1.Code, w1.Body.String())
		}
		w2 := doReq(http.MethodPost, "/api/owner/properties/"+propB.String()+"/switch", tokOwnerA, "", "")
		if w2.Code != http.StatusForbidden {
			t.Fatalf("Owner A switching to propB: want 403, got %d body=%s", w2.Code, w2.Body.String())
		}
		wPos := doReq(http.MethodGet, "/api/owner/tenants", tokOwnerA, propA.String(), "")
		if wPos.Code != http.StatusOK {
			t.Fatalf("Positive control Owner A listing own tenants: want 200, got %d body=%s", wPos.Code, wPos.Body.String())
		}
	})

	// 2. Manager A <-> Manager B cross-property isolation
	t.Run("Manager cross-property X-Property-ID and foreign expense void are denied", func(t *testing.T) {
		// Foreign X-Property-ID
		wHdr := doReq(http.MethodPost, "/api/manager/finance/expenses/"+expB.String()+"/void", tokMgrA, propB.String(), `{"reason":"cross prop"}`)
		if wHdr.Code != http.StatusForbidden {
			t.Fatalf("Manager A with X-Property-ID=propB: want 403, got %d body=%s", wHdr.Code, wHdr.Body.String())
		}
		// Manager A (propA) targeting propB expense ID
		w1 := doReq(http.MethodPost, "/api/manager/finance/expenses/"+expB.String()+"/void", tokMgrA, "", `{"reason":"cross prop"}`)
		if w1.Code != http.StatusNotFound && w1.Code != http.StatusForbidden {
			t.Fatalf("Manager A voiding propB expense: want 403/404, got %d body=%s", w1.Code, w1.Body.String())
		}
		// Manager B (propB) targeting propA expense ID
		w2 := doReq(http.MethodPost, "/api/manager/finance/expenses/"+expA.String()+"/void", tokMgrB, "", `{"reason":"cross prop"}`)
		if w2.Code != http.StatusNotFound && w2.Code != http.StatusForbidden {
			t.Fatalf("Manager B voiding propA expense: want 403/404, got %d body=%s", w2.Code, w2.Body.String())
		}
		// Positive control: Manager A reading own property's expenses (must include expA, never expB)
		wPos := doReq(http.MethodGet, "/api/manager/finance/expenses", tokMgrA, "", "")
		if wPos.Code != http.StatusOK {
			t.Fatalf("Positive control Manager A reading propA expenses: want 200, got %d body=%s", wPos.Code, wPos.Body.String())
		}
		if !strings.Contains(wPos.Body.String(), expA.String()) || strings.Contains(wPos.Body.String(), expB.String()) {
			t.Fatalf("Manager A expenses response must contain expA (%s) and never expB (%s), got: %s", expA, expB, wPos.Body.String())
		}
	})

	// 3. Tenant A1 <-> Tenant A2 (same property!) and Tenant A1 <-> Tenant B (cross-property)
	t.Run("Tenant same-property A1 vs A2 and cross-property A1 vs B isolation", func(t *testing.T) {
		// A1 reading A2's receipt (same property) -> 404 even when GatewayPaymentRepo is nil
		nilGwRouter := NewRouter(Deps{
			JWTSecret:      jwtSecret,
			PropertyStore:  propStore,
			AuthUserRepo:   authRepo,
			AuthTenantRepo: tenantStore,
			UserStore:      userStore,
			TenantStore:    tenantStore,
			PaymentStore:   paymentStore,
			KYCSvc:         verifiedKYCSvc(),
		})
		reqNilGw := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/tenant/payments/%s/receipt", payA2.ID), nil)
		reqNilGw.Header.Set("Authorization", "Bearer "+tokTenantA1)
		wNilGw := httptest.NewRecorder()
		nilGwRouter.ServeHTTP(wNilGw, reqNilGw)
		if wNilGw.Code != http.StatusNotFound {
			t.Fatalf("Tenant A1 reading Tenant A2 receipt with nil GatewayPaymentRepo: want 404, got %d body=%s", wNilGw.Code, wNilGw.Body.String())
		}

		// A1 reading A2's receipt (same property) -> 404
		wReceiptA2 := doReq(http.MethodGet, fmt.Sprintf("/api/tenant/payments/%s/receipt", payA2.ID), tokTenantA1, "", "")
		if wReceiptA2.Code != http.StatusNotFound {
			t.Fatalf("Tenant A1 reading Tenant A2 receipt: want 404, got %d body=%s", wReceiptA2.Code, wReceiptA2.Body.String())
		}
		// A1 reading B's receipt (cross property) -> 404
		wReceiptB := doReq(http.MethodGet, fmt.Sprintf("/api/tenant/payments/%s/receipt", payB.ID), tokTenantA1, "", "")
		if wReceiptB.Code != http.StatusNotFound {
			t.Fatalf("Tenant A1 reading Tenant B receipt: want 404, got %d body=%s", wReceiptB.Code, wReceiptB.Body.String())
		}
		// Positive control: A1 reading A1's receipt -> 200
		wReceiptPos := doReq(http.MethodGet, fmt.Sprintf("/api/tenant/payments/%s/receipt", payA1.ID), tokTenantA1, "", "")
		if wReceiptPos.Code != http.StatusOK {
			t.Fatalf("Positive control Tenant A1 reading own receipt: want 200, got %d body=%s", wReceiptPos.Code, wReceiptPos.Body.String())
		}
		var receiptBody map[string]any
		if err := json.Unmarshal(wReceiptPos.Body.Bytes(), &receiptBody); err != nil {
			t.Fatalf("unmarshal receipt: %v", err)
		}

		// A2 reading A1's due pay -> 404; B reading A1's due pay -> 404; A1 reading own -> 200
		if w := doReq(http.MethodGet, fmt.Sprintf("/api/tenant/dues/%s/pay", dueA1.ID), tokTenantA2, "", ""); w.Code != http.StatusNotFound {
			t.Fatalf("Tenant A2 reading Tenant A1 due pay: want 404, got %d", w.Code)
		}
		if w := doReq(http.MethodGet, fmt.Sprintf("/api/tenant/dues/%s/pay", dueA1.ID), tokTenantB, "", ""); w.Code != http.StatusNotFound {
			t.Fatalf("Tenant B reading Tenant A1 due pay: want 404, got %d", w.Code)
		}
		if w := doReq(http.MethodGet, fmt.Sprintf("/api/tenant/dues/%s/pay", dueA1.ID), tokTenantA1, "", ""); w.Code != http.StatusOK {
			t.Fatalf("Positive control Tenant A1 reading own due pay: want 200, got %d body=%s", w.Code, w.Body.String())
		}

		// A2 reading A1's due QR -> 404; B reading A1's due QR -> 404; A1 reading own -> 200
		if w := doReq(http.MethodGet, fmt.Sprintf("/api/tenant/dues/%s/qr", dueA1.ID), tokTenantA2, "", ""); w.Code != http.StatusNotFound {
			t.Fatalf("Tenant A2 reading Tenant A1 due qr: want 404, got %d", w.Code)
		}
		if w := doReq(http.MethodGet, fmt.Sprintf("/api/tenant/dues/%s/qr", dueA1.ID), tokTenantB, "", ""); w.Code != http.StatusNotFound {
			t.Fatalf("Tenant B reading Tenant A1 due qr: want 404, got %d", w.Code)
		}
		if w := doReq(http.MethodGet, fmt.Sprintf("/api/tenant/dues/%s/qr", dueA1.ID), tokTenantA1, "", ""); w.Code != http.StatusOK {
			t.Fatalf("Positive control Tenant A1 reading own due qr: want 200, got %d body=%s", w.Code, w.Body.String())
		}

		// A2/B posting pay on A1's due -> 404
		if w := doReq(http.MethodPost, fmt.Sprintf("/api/tenant/dues/%s/pay", dueA1.ID), tokTenantA2, "", `{}`); w.Code != http.StatusNotFound {
			t.Fatalf("Tenant A2 posting pay on Tenant A1 due: want 404, got %d", w.Code)
		}
		if w := doReq(http.MethodPost, fmt.Sprintf("/api/tenant/dues/%s/pay", dueA1.ID), tokTenantB, "", `{}`); w.Code != http.StatusNotFound {
			t.Fatalf("Tenant B posting pay on Tenant A1 due: want 404, got %d", w.Code)
		}
	})

	// 4. Additional Owner & Manager cross-property object-level IDOR controls
	t.Run("Owner cross-property due QR, due pay, tenant notice, and property payment-mode are denied", func(t *testing.T) {
		if w := doReq(http.MethodGet, "/api/owner/dues/"+dueB.ID.String()+"/qr", tokOwnerA, "", ""); w.Code != http.StatusNotFound && w.Code != http.StatusForbidden {
			t.Fatalf("Owner A reading Due B QR: want 403/404, got %d body=%s", w.Code, w.Body.String())
		}
		if w := doReq(http.MethodGet, "/api/owner/dues/"+dueA1.ID.String()+"/qr", tokOwnerA, "", ""); w.Code != http.StatusOK {
			t.Fatalf("Positive control Owner A reading Due A1 QR: want 200, got %d body=%s", w.Code, w.Body.String())
		}

		if w := doReq(http.MethodGet, "/api/owner/dues/"+dueB.ID.String()+"/pay", tokOwnerA, "", ""); w.Code != http.StatusNotFound && w.Code != http.StatusForbidden {
			t.Fatalf("Owner A reading Due B pay: want 403/404, got %d body=%s", w.Code, w.Body.String())
		}
		if w := doReq(http.MethodGet, "/api/owner/dues/"+dueA1.ID.String()+"/pay", tokOwnerA, "", ""); w.Code != http.StatusOK {
			t.Fatalf("Positive control Owner A reading Due A1 pay: want 200, got %d body=%s", w.Code, w.Body.String())
		}

		if w := doReq(http.MethodPost, "/api/owner/tenants/"+tenantBID.String()+"/notice", tokOwnerA, "", `{"notice_date":"2026-12-31"}`); w.Code != http.StatusNotFound && w.Code != http.StatusForbidden {
			t.Fatalf("Owner A setting notice on Tenant B: want 403/404, got %d body=%s", w.Code, w.Body.String())
		}
		if got, _ := tenantStore.GetByID(context.Background(), tenantBID); got.Status != domain.TenantStatusActive {
			t.Fatalf("Tenant B status mutated by Owner A notice: got %s", got.Status)
		}

		if w := doReq(http.MethodPatch, "/api/owner/properties/"+propB.String()+"/payment-mode", tokOwnerA, "", `{"payment_mode":"upi_only"}`); w.Code != http.StatusForbidden && w.Code != http.StatusNotFound {
			t.Fatalf("Owner A updating Property B payment-mode: want 403/404, got %d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("Owner and Manager cross-property expense void and payment are denied", func(t *testing.T) {
		if w := doReq(http.MethodPost, "/api/owner/finance/expenses/"+expB.String()+"/void", tokOwnerA, "", `{"reason":"cross prop"}`); w.Code != http.StatusNotFound && w.Code != http.StatusForbidden {
			t.Fatalf("Owner A voiding expB: want 403/404, got %d body=%s", w.Code, w.Body.String())
		}
		if w := doReq(http.MethodPost, "/api/owner/finance/expenses/"+expB.String()+"/payments", tokOwnerA, "", `{"amount_paise":1000,"method":"cash"}`); w.Code != http.StatusNotFound && w.Code != http.StatusForbidden {
			t.Fatalf("Owner A paying expB: want 403/404, got %d body=%s", w.Code, w.Body.String())
		}
		if w := doReq(http.MethodPost, "/api/manager/finance/expenses/"+expB.String()+"/payments", tokMgrA, "", `{"amount_paise":1000,"method":"cash"}`); w.Code != http.StatusNotFound && w.Code != http.StatusForbidden {
			t.Fatalf("Manager A paying expB: want 403/404, got %d body=%s", w.Code, w.Body.String())
		}
		if w := doReq(http.MethodPost, "/api/manager/finance/expenses/"+expA.String()+"/payments", tokMgrB, "", `{"amount_paise":1000,"method":"cash"}`); w.Code != http.StatusNotFound && w.Code != http.StatusForbidden {
			t.Fatalf("Manager B paying expA: want 403/404, got %d body=%s", w.Code, w.Body.String())
		}
	})
}
