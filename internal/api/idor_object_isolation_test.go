package api

import (
	"context"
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

// TestIDORMatrix_AllRemainingParameterizedRoutes exercises cross-property,
// cross-tenant, foreign-object, and unauthorized-role isolation across all 83
// parameterized /api/owner, /api/manager, and /api/tenant routes beyond the
// core 15 routes in TestIDORMatrix_CrossPropertyAndCrossTenant.
func TestIDORMatrix_AllRemainingParameterizedRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "idor-all-remaining-routes-secret-32b"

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
			t.Fatalf("issue token: %v", err)
		}
		return tok
	}
	tokOwnerA := issue(ownerA)
	tokOwnerB := issue(ownerB)
	tokMgrA := issue(mgrA)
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
	dueB := &domain.Due{ID: uuid.MustParse("d0000003-0000-0000-0000-000000000003"), PropertyID: propB, TenantID: tenantBID, Kind: domain.DueKindRent, DueCode: "RENT-B", Amount: 1200000, OriginalAmount: 1200000, Status: domain.DueStatusPending, PeriodStart: now, PeriodEnd: now.AddDate(0, 1, 0), DueDate: now.AddDate(0, 0, 5)}

	payA1 := domain.Payment{ID: uuid.MustParse("e0000001-0000-0000-0000-000000000001"), PropertyID: &propA, TenantID: tenantA1ID, DueID: dueA1.ID, Amount: 1000000}
	payB := domain.Payment{ID: uuid.MustParse("e0000003-0000-0000-0000-000000000003"), PropertyID: &propB, TenantID: tenantBID, DueID: dueB.ID, Amount: 1200000}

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
			tenants: map[uuid.UUID]*domain.Tenant{tenantA1ID: tA1, tenantA2ID: tA2, tenantBID: tB},
		},
	}
	dueStore := &isolationDueStore{
		dues: map[uuid.UUID]*domain.Due{dueA1.ID: dueA1, dueB.ID: dueB},
	}
	paymentStore := &isolationPaymentStore{
		payments: []domain.Payment{payA1, payB},
	}
	finStore := finance.NewMemoryStore()

	allCaps := []string{
		"slot_invites.create", "tenants.view", "dues.view", "attendance.mark",
		"inspections.write", "meters.write", "kitchen.headcount", "complaints.respond",
		"expenses.post", "expenses.void", "refunds.request",
	}
	grants := make(map[string]bool)
	for _, c := range allCaps {
		grants[propA.String()+"|"+mgrAID.String()+"|"+c] = true
		grants[propB.String()+"|"+mgrBID.String()+"|"+c] = true
	}
	capStore := &capStoreStub{grants: grants}

	kycAID := uuid.MustParse("f0000001-0000-0000-0000-000000000001")
	kycBID := uuid.MustParse("f0000002-0000-0000-0000-000000000002")
	kycStore := newSeededIDORKYCSvc(map[uuid.UUID]*seededKYCRecord{
		kycAID: {
			verification: &domain.KYCVerification{ID: kycAID, TenantID: tenantA1ID, Status: domain.KYCStatusPendingManualReview},
			propertyID:   propA,
			docBytes:     []byte("%PDF-1.4\nkyc-doc-a"),
			contentType:  "application/pdf",
		},
		kycBID: {
			verification: &domain.KYCVerification{ID: kycBID, TenantID: tenantBID, Status: domain.KYCStatusPendingManualReview},
			propertyID:   propB,
			docBytes:     []byte("%PDF-1.4\nkyc-doc-b"),
			contentType:  "application/pdf",
		},
	})

	router := NewRouter(Deps{
		JWTSecret:      jwtSecret,
		PropertyStore:  propStore,
		AuthUserRepo:   userStore,
		AuthTenantRepo: tenantStore,
		UserStore:      userStore,
		TenantStore:    tenantStore,
		Tenants:        tenant.NewService(tenantStore, nil, nil, nil),
		DueStore:       dueStore,
		PaymentStore:   paymentStore,
		Payments:       &mockVerifyPayService{},
		IntentStore: &mockVerifyIntentStore{
			intent: &domain.PaymentIntent{
				ID:              uuid.New(),
				ProviderOrderID: "ord_foreign_a1",
				DueID:           dueA1.ID,
				PropertyID:      propA,
			},
		},
		CashfreeClient:  &mockVerifyCFClient{ok: true},
		Finance:         finance.NewService(finStore, nil),
		FinanceEnabled:  true,
		CapabilityStore: capStore,
		Collector:       collector.New(nil, nil),
		KYCSvc:          kycStore,
	})

	doReq := func(method, path, token, propHdr, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if propHdr != "" {
			req.Header.Set("X-Property-ID", propHdr)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	foreignID := uuid.MustParse("99999999-9999-9999-9999-999999999999").String()
	foreignSubID := uuid.MustParse("88888888-8888-8888-8888-888888888888").String()

	ownerRoutes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/owner/slot-invites/" + foreignID + "/revoke", "{}"},
		{http.MethodPost, "/api/owner/waitlist/" + foreignID + "/offer", "{}"},
		{http.MethodPost, "/api/owner/join-requests/" + foreignID + "/activate", "{}"},
		{http.MethodPost, "/api/owner/join-requests/" + foreignID + "/reject", "{}"},
		{http.MethodPost, "/api/owner/tenants/" + tenantBID.String() + "/vacate", "{}"},
		{http.MethodPost, "/api/owner/tenants/" + tenantBID.String() + "/attach-phone", `{"phone":"+919111111111"}`},
		{http.MethodPost, "/api/owner/tenants/" + tenantBID.String() + "/prorate", `{"rent_amount":500000}`},
		{http.MethodGet, "/api/owner/tenants/" + tenantBID.String() + "/id-photo", ""},
		{http.MethodPost, "/api/owner/dues/" + dueB.ID.String() + "/match", `{"amount":1000}`},
		{http.MethodPost, "/api/owner/dues/" + dueB.ID.String() + "/mark-cash-paid", `{"amount":1000}`},
		{http.MethodPost, "/api/owner/dues/" + dueB.ID.String() + "/pay", `{}`},
		{http.MethodPost, "/api/owner/payments/orders/order_foreign_b/verify", `{}`},
		{http.MethodPost, "/api/owner/dues/" + dueB.ID.String() + "/token", `{}`},
		{http.MethodPost, "/api/owner/payment-reports/" + foreignID + "/confirm", `{}`},
		{http.MethodPost, "/api/owner/payment-reports/" + foreignID + "/reject", `{}`},
		{http.MethodPost, "/api/owner/statements/transactions/" + foreignID + "/confirm", `{}`},
		{http.MethodPost, "/api/owner/statements/transactions/" + foreignID + "/refund", `{}`},
		{http.MethodPost, "/api/owner/statements/transactions/" + foreignID + "/classify", `{}`},
		{http.MethodDelete, "/api/owner/bank-accounts/" + foreignID, ""},
		{http.MethodGet, "/api/owner/payments/unapplied-receipts/" + foreignID, ""},
		{http.MethodPost, "/api/owner/payments/unapplied-receipts/" + foreignID + "/credit", `{}`},
		{http.MethodPost, "/api/owner/payments/unapplied-receipts/" + foreignID + "/refund", `{}`},
		{http.MethodPost, "/api/owner/payments/unapplied-receipts/" + foreignID + "/refund/request-otp", `{}`},
		{http.MethodPost, "/api/owner/payments/" + payB.ID.String() + "/correct", `{}`},
		{http.MethodPost, "/api/owner/payments/" + payB.ID.String() + "/refund", `{}`},
		{http.MethodPost, "/api/owner/payments/" + payB.ID.String() + "/refund/requests", `{}`},
		{http.MethodGet, "/api/owner/payments/" + payB.ID.String() + "/refund/requests", ""},
		{http.MethodGet, "/api/owner/refund-requests/" + foreignID, ""},
		{http.MethodPost, "/api/owner/refund-requests/" + foreignID + "/approve", `{}`},
		{http.MethodPost, "/api/owner/refund-requests/" + foreignID + "/reject", `{}`},
		{http.MethodGet, "/api/owner/payments/" + payB.ID.String() + "/refunds", ""},
		{http.MethodGet, "/api/owner/payments/" + payB.ID.String() + "/refunds/" + foreignSubID + "/provider-status", ""},
		{http.MethodPost, "/api/owner/payments/" + payB.ID.String() + "/refund/request-otp", `{}`},
		{http.MethodPost, "/api/owner/payments/" + payB.ID.String() + "/refunds/" + foreignSubID + "/cancel", `{}`},
		{http.MethodPost, "/api/owner/payments/" + payB.ID.String() + "/refunds/" + foreignSubID + "/resolve-review", `{}`},
		{http.MethodPatch, "/api/owner/finance/budgets/" + foreignID, `{}`},
		{http.MethodPost, "/api/owner/finance/approvals/" + foreignID + "/approve", `{}`},
		{http.MethodGet, "/api/owner/leakage/" + foreignID, ""},
		{http.MethodPost, "/api/owner/recommendations/" + foreignID + "/dismiss", `{}`},
		{http.MethodPut, "/api/owner/managers/" + mgrBID.String() + "/capabilities", `{}`},
		{http.MethodPost, "/api/owner/managers/" + mgrBID.String() + "/deactivate", `{}`},
		{http.MethodPost, "/api/owner/managers/" + mgrBID.String() + "/reactivate", `{}`},
		{http.MethodPost, "/api/owner/managers/" + mgrBID.String() + "/reset-credentials", `{}`},
		{http.MethodPost, "/api/owner/managers/" + mgrBID.String() + "/repair", `{}`},
		{http.MethodPost, "/api/owner/managers/" + mgrBID.String() + "/mfa-bootstrap", `{}`},
		{http.MethodPost, "/api/owner/gamification/redemptions/" + foreignID + "/fulfil", `{}`},
		{http.MethodGet, "/api/owner/tenants/" + tenantBID.String() + "/kyc", ""},
		{http.MethodGet, "/api/owner/tenants/" + tenantBID.String() + "/kyc/photo", ""},
		{http.MethodPost, "/api/owner/tenants/" + tenantBID.String() + "/kyc/clear-duplicate", `{}`},
		{http.MethodPost, "/api/owner/tenants/" + tenantBID.String() + "/kyc/guardian-consent", `{}`},
		{http.MethodPost, "/api/owner/tenants/" + tenantBID.String() + "/kyc/guardian-consent/request-otp", `{}`},
		{http.MethodPost, "/api/owner/tenants/" + tenantBID.String() + "/kyc/guardian-consent/approve", `{}`},
		{http.MethodPost, "/api/owner/tenants/" + tenantBID.String() + "/kyc/guardian-consent/reject", `{}`},
		{http.MethodGet, "/api/owner/kyc/" + kycBID.String() + "/document", ""},
		{http.MethodPost, "/api/owner/kyc/" + kycBID.String() + "/approve", `{}`},
		{http.MethodPost, "/api/owner/kyc/" + foreignID + "/reject", `{}`},
		{http.MethodPost, "/api/owner/tenants/" + tenantBID.String() + "/departures", `{}`},
		{http.MethodPost, "/api/owner/departures/" + foreignID + "/inspect", `{}`},
		{http.MethodPost, "/api/owner/departures/" + foreignID + "/deductions", `{}`},
		{http.MethodPost, "/api/owner/departures/" + foreignID + "/settle", `{}`},
		{http.MethodPost, "/api/owner/departures/" + foreignID + "/disburse-cash", `{}`},
		{http.MethodPost, "/api/owner/payouts/payees/" + foreignID + "/verify", `{}`},
		{http.MethodPost, "/api/owner/payouts/payees/" + foreignID + "/verify-provider", `{}`},
		{http.MethodGet, "/api/owner/payouts/batches/" + foreignID, ""},
		{http.MethodPost, "/api/owner/payouts/batches/" + foreignID + "/approve", `{}`},
		{http.MethodPost, "/api/owner/payouts/batches/" + foreignID + "/approve/request-otp", `{}`},
		{http.MethodGet, "/api/owner/payouts/batches/" + foreignID + "/export", ""},
		{http.MethodPost, "/api/owner/payouts/batches/" + foreignID + "/dispatch", `{}`},
		{http.MethodGet, "/api/owner/settlements/" + foreignID, ""},
		{http.MethodPost, "/api/owner/settlements/" + foreignID + "/resolve", `{}`},
		{http.MethodPut, "/api/owner/staff/" + foreignID + "/status", `{}`},
	}

	// Seeded object-level isolation checks under Owner A's legitimate propA context
	// targeting seeded propB resources (must return exact 403 or 404, never 500 or 2xx).
	seededOwnerForeignCases := []struct {
		method     string
		path       string
		body       string
		wantStatus int
	}{
		{http.MethodPost, "/api/owner/tenants/" + tenantBID.String() + "/vacate", "{}", 0},
		{http.MethodPost, "/api/owner/tenants/" + tenantBID.String() + "/attach-phone", `{"phone":"+919111111111"}`, 0},
		{http.MethodPost, "/api/owner/tenants/" + tenantBID.String() + "/prorate", `{"rent_amount":500000}`, 0},
		{http.MethodGet, "/api/owner/tenants/" + tenantBID.String() + "/id-photo", "", 0},
		{http.MethodPost, "/api/owner/dues/" + dueB.ID.String() + "/match", `{"amount":1000}`, 0},
		{http.MethodPost, "/api/owner/dues/" + dueB.ID.String() + "/mark-cash-paid", `{"amount":1000}`, 0},
		{http.MethodPost, "/api/owner/dues/" + dueB.ID.String() + "/pay", `{}`, 0},
		{http.MethodGet, "/api/owner/kyc/" + kycBID.String() + "/document", "", http.StatusNotFound},
		{http.MethodPost, "/api/owner/kyc/" + kycBID.String() + "/approve", `{}`, http.StatusNotFound},
	}
	for _, tc := range seededOwnerForeignCases {
		t.Run("seeded_owner_foreign "+tc.method+" "+tc.path, func(t *testing.T) {
			w := doReq(tc.method, tc.path, tokOwnerA, propA.String(), tc.body)
			if tc.wantStatus != 0 {
				if w.Code != tc.wantStatus {
					t.Fatalf("expected exact %d for foreign resource under propA, got %d body=%s", tc.wantStatus, w.Code, w.Body.String())
				}
				return
			}
			if w.Code != http.StatusNotFound && w.Code != http.StatusForbidden {
				t.Fatalf("expected 403/404 for foreign resource under propA, got %d body=%s", w.Code, w.Body.String())
			}
		})
	}

	// Verify Tenant B and Due B were never mutated by any owner route call above.
	if got, _ := tenantStore.GetByID(context.Background(), tenantBID); got.Status != domain.TenantStatusActive || got.RentAmount != 1200000 {
		t.Fatalf("Tenant B was mutated by cross-property owner tests: %+v", got)
	}
	if got, _ := dueStore.GetByID(context.Background(), dueB.ID); got.Status != domain.DueStatusPending {
		t.Fatalf("Due B was mutated by cross-property owner tests: %+v", got)
	}
	if got := kycStore.records[kycBID].verification.Status; got != domain.KYCStatusPendingManualReview {
		t.Fatalf("KYC B was mutated by cross-property owner tests: got status=%s", got)
	}

	// Positive controls for seeded owner KYC routes (propA -> kycA, propB -> kycB).
	if w := doReq(http.MethodGet, "/api/owner/kyc/"+kycAID.String()+"/document", tokOwnerA, propA.String(), ""); w.Code != http.StatusOK {
		t.Fatalf("Owner A reading own KYC-A document: want 200, got %d body=%s", w.Code, w.Body.String())
	}
	if w := doReq(http.MethodGet, "/api/owner/kyc/"+kycBID.String()+"/document", tokOwnerB, propB.String(), ""); w.Code != http.StatusOK {
		t.Fatalf("Owner B reading own KYC-B document: want 200, got %d body=%s", w.Code, w.Body.String())
	}
	if w := doReq(http.MethodPost, "/api/owner/kyc/"+kycAID.String()+"/approve", tokOwnerA, propA.String(), `{}`); w.Code != http.StatusOK {
		t.Fatalf("Owner A approving own KYC-A: want 200, got %d body=%s", w.Code, w.Body.String())
	}
	if got := kycStore.records[kycAID].verification.Status; got != domain.KYCStatusVerified {
		t.Fatalf("expected KYC-A status=verified after Owner A approval, got %s", got)
	}
	if got := kycStore.records[kycBID].verification.Status; got != domain.KYCStatusPendingManualReview {
		t.Fatalf("expected KYC-B status to remain manual_review, got %s", got)
	}

	// Role-gate checks on remaining concrete-repo owner routes (pending live PostgreSQL IDOR).
	for _, rt := range ownerRoutes {
		t.Run("role_gate "+rt.method+" "+rt.path, func(t *testing.T) {
			if w := doReq(rt.method, rt.path, tokOwnerA, propB.String(), rt.body); w.Code != http.StatusForbidden {
				t.Fatalf("cross-property X-Property-ID: want 403, got %d body=%s", w.Code, w.Body.String())
			}
			if w := doReq(rt.method, rt.path, tokMgrA, "", rt.body); w.Code != http.StatusForbidden {
				t.Fatalf("manager on owner-only route: want 403, got %d body=%s", w.Code, w.Body.String())
			}
			if w := doReq(rt.method, rt.path, tokTenantA1, "", rt.body); w.Code != http.StatusForbidden {
				t.Fatalf("tenant on owner-only route: want 403, got %d body=%s", w.Code, w.Body.String())
			}
		})
	}

	managerRoutes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/manager/slot-invites/" + foreignID + "/revoke", `{}`},
		{http.MethodPost, "/api/manager/inspections/items/" + foreignID + "/resolve", `{}`},
		{http.MethodPost, "/api/manager/hazards/" + foreignID + "/resolve", `{}`},
		{http.MethodPost, "/api/manager/complaints/" + foreignID + "/resolve", `{}`},
		{http.MethodPost, "/api/manager/payments/" + payB.ID.String() + "/refund/requests", `{}`},
		{http.MethodPost, "/api/manager/payments/" + payB.ID.String() + "/refunds/" + foreignSubID + "/cancel", `{}`},
		{http.MethodGet, "/api/manager/payments/" + payB.ID.String() + "/refunds", ""},
	}

	for _, rt := range managerRoutes {
		t.Run("manager "+rt.method+" "+rt.path, func(t *testing.T) {
			if w := doReq(rt.method, rt.path, tokOwnerA, propB.String(), rt.body); w.Code != http.StatusForbidden {
				t.Fatalf("owner with foreign X-Property-ID on manager route: want 403, got %d body=%s", w.Code, w.Body.String())
			}
			if w := doReq(rt.method, rt.path, tokTenantA1, "", rt.body); w.Code != http.StatusForbidden {
				t.Fatalf("tenant on manager route: want 403, got %d body=%s", w.Code, w.Body.String())
			}
		})
	}

	tenantRoutes := []struct {
		method string
		path   string
		body   string
		seeded bool
	}{
		{http.MethodPost, "/api/tenant/dues/" + dueA1.ID.String() + "/pay/verify", `{"order_id":"ord_1","payment_id":"pay_1","signature":"sig"}`, true},
		{http.MethodPost, "/api/tenant/payments/orders/ord_foreign_a1/verify", `{}`, true},
		{http.MethodPost, "/api/tenant/dues/" + dueA1.ID.String() + "/reports", `{"amount":1000,"utr":"UTR123456"}`, true},
		{http.MethodPost, "/api/tenant/rewards/" + foreignID + "/redeem", `{}`, false},
		{http.MethodPost, "/api/tenant/inspections/items/" + foreignID + "/dispute", `{}`, false},
	}

	for _, rt := range tenantRoutes {
		t.Run("tenant "+rt.method+" "+rt.path, func(t *testing.T) {
			if w := doReq(rt.method, rt.path, tokOwnerA, "", rt.body); w.Code != http.StatusForbidden {
				t.Fatalf("owner on tenant route: want 403, got %d body=%s", w.Code, w.Body.String())
			}
			if w := doReq(rt.method, rt.path, tokMgrA, "", rt.body); w.Code != http.StatusForbidden {
				t.Fatalf("manager on tenant route: want 403, got %d body=%s", w.Code, w.Body.String())
			}
			if rt.seeded {
				for _, tok := range []string{tokTenantA2, tokTenantB} {
					w := doReq(rt.method, rt.path, tok, "", rt.body)
					if w.Code != http.StatusForbidden && w.Code != http.StatusNotFound {
						t.Fatalf("seeded foreign tenant access: want 403/404, got %d body=%s", w.Code, w.Body.String())
					}
				}
			}
		})
	}
}

type seededKYCRecord struct {
	verification *domain.KYCVerification
	propertyID   uuid.UUID
	docBytes     []byte
	contentType  string
}

type seededIDORKYCSvc struct {
	KYCService
	records map[uuid.UUID]*seededKYCRecord
}

func newSeededIDORKYCSvc(records map[uuid.UUID]*seededKYCRecord) *seededIDORKYCSvc {
	return &seededIDORKYCSvc{
		KYCService: verifiedKYCSvc(),
		records:    records,
	}
}

func (k *seededIDORKYCSvc) GetKYCDocument(_ context.Context, id, propertyID uuid.UUID) ([]byte, string, error) {
	rec, ok := k.records[id]
	if !ok || rec.propertyID != propertyID {
		return nil, "", domain.ErrVerificationNotFound
	}
	return rec.docBytes, rec.contentType, nil
}

func (k *seededIDORKYCSvc) ApproveManualReview(_ context.Context, verificationID, propertyID, _ uuid.UUID, _ string) (*domain.KYCVerification, error) {
	rec, ok := k.records[verificationID]
	if !ok || rec.propertyID != propertyID {
		return nil, domain.ErrVerificationNotFound
	}
	rec.verification.Status = domain.KYCStatusVerified
	cp := *rec.verification
	return &cp, nil
}
