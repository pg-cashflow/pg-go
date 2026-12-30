package api

import (
	"bytes"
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
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

// TestBulkMarkPaid_ProductionRouterChainAndPhoneMasking_LivePG closes both
// observations carried forward from T5 source review:
//  1. Exercises Preview -> StepUp -> Confirm -> Replay through the full production
//     api.NewRouter(Deps{...}) middleware chain (RequireAuthoritativeAuth, RequireOwner,
//     ResolveOwnerPropertyScope, rate limiter, request ID, recovery).
//  2. Explicitly asserts that NO unmasked owner phone number (full E.164 or 10-digit
//     national number) appears anywhere in the Step-Up HTTP response body.
func TestBulkMarkPaid_ProductionRouterChainAndPhoneMasking_LivePG(t *testing.T) {
	pool := openBulkAPILivePool(t)
	ctx := context.Background()
	gin.SetMode(gin.TestMode)

	runSuffix := strings.ReplaceAll(uuid.New().String()[:8], "-", "")
	propID := uuid.New()
	ownerID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	n := time.Now().UnixNano() % 1000000
	ownerPhone := fmt.Sprintf("+9178%08d", n%100000000)
	ownerDigits10 := ownerPhone[len(ownerPhone)-10:]
	tenantPhone := fmt.Sprintf("+9179%08d", (n+1)%100000000)

	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM public.property_owners WHERE property_id = $1`, propID)
		cleanupBulkAPILiveFixtures(t, pool, []uuid.UUID{propID}, []uuid.UUID{ownerID})
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO public.properties (id, name, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, $2, $3, 'prod@upi', 'ProdOwner', $4, $5)`,
		propID, "ProdRouterProp "+runSuffix, ownerPhone, "pr_"+runSuffix+"@example.com", "PR"+runSuffix[:6]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.users (id, phone, role, property_id, token_version)
		VALUES ($1, $2, 'owner', $3, 1)`, ownerID, ownerPhone, propID); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.property_owners (property_id, user_id)
		VALUES ($1, $2)`, propID, ownerID); err != nil {
		t.Fatalf("seed property_owners: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, 'ProdRouterTenant', $3, '601', 85000, 5, 'active')`,
		tenantID, propID, tenantPhone); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	pStart := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	pEnd := pStart.AddDate(0, 1, -1)
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
		VALUES ($1, $2, $3, 'rent', 85000, 85000, 'pending', $4, $5, $4, $6)`,
		dueID, propID, tenantID, pStart, pEnd, "PR"+runSuffix[:6]); err != nil {
		t.Fatalf("seed due: %v", err)
	}

	sms := &captureBulkAPISMS{}
	jwtSecret := "t7_prod_router_jwt_secret_123456"
	otpSecret := "t7_prod_router_otp_secret_123456"
	userRepo := postgres.NewUserRepo(pool)
	propRepo := postgres.NewPropertyRepo(pool).WithTxRole(postgres.DBRoleMaint)
	authSvc := auth.NewService(
		postgres.NewOTPRepo(pool),
		userRepo,
		postgres.NewTenantRepo(pool),
		propRepo,
		sms,
		jwtSecret,
		otpSecret,
	)
	bulkSvc := payment.NewBulkCashService(payment.BulkCashConfig{
		Pool:       pool,
		BulkRepo:   postgres.NewBulkMarkPaidRepo(pool),
		DueRepo:    postgres.NewDueRepo(pool),
		TenantRepo: postgres.NewTenantRepo(pool),
		PayRepo:    postgres.NewPaymentRepo(pool),
		EventRepo:  postgres.NewEventRepo(pool),
		OutboxRepo: postgres.NewOutboxRepo(pool),
		OTP:        authSvc,
	})

	router := NewRouter(Deps{
		JWTSecret:     jwtSecret,
		Auth:          authSvc,
		AuthUserRepo:  userRepo,
		UserStore:     userRepo,
		PropertyStore: propRepo,
		BulkCash:      bulkSvc,
		Pool:          pool,
		AppPool:       pool,
	})

	owner := &domain.User{
		ID:           ownerID,
		PropertyID:   &propID,
		Role:         domain.RoleOwner,
		Phone:        ownerPhone,
		TokenVersion: 1,
	}
	tok, err := issueTestToken(jwtSecret, owner)
	if err != nil {
		t.Fatalf("issueTestToken: %v", err)
	}

	post := func(path, body, idemKey string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		if idemKey != "" {
			req.Header.Set("Idempotency-Key", idemKey)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// 1. Unauthenticated request fails closed through production middleware.
	unauthReq := httptest.NewRequest(http.MethodPost, "/api/owner/dues/bulk-mark-paid/preview", bytes.NewBufferString(fmt.Sprintf(`{"due_ids":["%s"]}`, dueID)))
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthW := httptest.NewRecorder()
	router.ServeHTTP(unauthW, unauthReq)
	if unauthW.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated preview: got %d %s, want 401", unauthW.Code, unauthW.Body.String())
	}

	// 2. Preview through production router chain.
	wPrev := post("/api/owner/dues/bulk-mark-paid/preview", fmt.Sprintf(`{"due_ids":["%s"]}`, dueID), "")
	if wPrev.Code != http.StatusOK {
		t.Fatalf("preview: got %d %s", wPrev.Code, wPrev.Body.String())
	}
	var prev payment.BulkPreviewResult
	if err := json.Unmarshal(wPrev.Body.Bytes(), &prev); err != nil {
		t.Fatalf("unmarshal preview: %v", err)
	}
	if prev.BatchRef == "" || prev.PayloadHash == "" || prev.EligibleCount != 1 {
		t.Fatalf("unexpected preview: %+v", prev)
	}

	// 3. Step-Up through production router chain — assert NO unmasked phone number leaks.
	wStep := post("/api/owner/dues/bulk-mark-paid/step-up", fmt.Sprintf(`{"batch_ref":%q,"payload_hash":%q}`, prev.BatchRef, prev.PayloadHash), "")
	if wStep.Code != http.StatusOK || sms.lastCode == "" {
		t.Fatalf("step-up: got %d %s (otp=%q)", wStep.Code, wStep.Body.String(), sms.lastCode)
	}
	stepBody := wStep.Body.String()
	if strings.Contains(stepBody, ownerPhone) || strings.Contains(stepBody, ownerDigits10) {
		t.Fatalf("SECURITY: unmasked owner phone leaked in step-up response body: %s", stepBody)
	}

	// 4. Confirm + idempotent replay through production router chain.
	idemKey := "t7-prod-router-" + runSuffix
	confBody := fmt.Sprintf(`{"batch_ref":%q,"otp":%q,"note":"prod router e2e"}`, prev.BatchRef, sms.lastCode)
	wConf := post("/api/owner/dues/bulk-mark-paid/confirm", confBody, idemKey)
	if wConf.Code != http.StatusOK {
		t.Fatalf("confirm: got %d %s", wConf.Code, wConf.Body.String())
	}
	var conf payment.BulkConfirmResult
	if err := json.Unmarshal(wConf.Body.Bytes(), &conf); err != nil {
		t.Fatalf("unmarshal confirm: %v", err)
	}
	if conf.SettledCount != 1 || conf.TotalSettledPaise != 85000 || len(conf.PaymentIDs) != 1 {
		t.Fatalf("unexpected confirm: %+v", conf)
	}
	wReplay := post("/api/owner/dues/bulk-mark-paid/confirm", confBody, idemKey)
	if wReplay.Code != http.StatusOK {
		t.Fatalf("replay: got %d %s", wReplay.Code, wReplay.Body.String())
	}
}
