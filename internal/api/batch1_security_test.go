package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/finance"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

type batch1StepUpAuthStub struct {
	AuthService
	capturedPurpose string
	capturedBatchID *uuid.UUID
	verifyErr       error
}

func (s *batch1StepUpAuthStub) VerifyStepUpOTPSpecific(_ context.Context, _, _, purpose string, batchID *uuid.UUID) error {
	s.capturedPurpose = purpose
	s.capturedBatchID = batchID
	if s.verifyErr != nil {
		return s.verifyErr
	}
	return nil
}

type batch1UserStoreStub struct {
	UserStore
	users map[uuid.UUID]*domain.User
}

func (s *batch1UserStoreStub) GetByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	if u, ok := s.users[id]; ok {
		return u, nil
	}
	return nil, errors.New("not found")
}

func (s *batch1UserStoreStub) GetByPropertyAndRole(_ context.Context, _ uuid.UUID, _ domain.Role) ([]domain.User, error) {
	var out []domain.User
	for _, u := range s.users {
		out = append(out, *u)
	}
	return out, nil
}

func (s *batch1UserStoreStub) IncrementTokenVersion(_ context.Context, _ uuid.UUID) error {
	return nil
}

type batch1WorkerHealthStub struct {
	workers map[string]WorkerStatus
}

func (s *batch1WorkerHealthStub) Snapshot() map[string]WorkerStatus {
	return s.workers
}

func TestBatch1_C2A01_StepUpPurposePinnedServerSide(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pid := uuid.New()
	uid := uuid.New()
	owner := &domain.User{ID: uid, Role: domain.RoleOwner, PropertyID: &pid, Phone: "+919876543210"}
	claims := &auth.Claims{UserID: uid, Role: domain.RoleOwner, PropertyID: &pid}

	setupCtx := func(method, target, body string) (*gin.Context, *httptest.ResponseRecorder) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(method, target, strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request = c.Request.WithContext(requestscope.WithPropertyID(c.Request.Context(), pid))
		c.Set(auth.ContextClaimsKey, claims)
		return c, w
	}

	foreignBatch := uuid.New()
	attackerPayload := `{"otp":"123456","purpose":"payout_approval","batch_id":"` + foreignBatch.String() + `","period":"2026-11","reason":"reopen","receipt_ref":"CASH-1","notes":"ok"}`

	t.Run("ReopenFinanceTieOut pins purpose and clears batch_id", func(t *testing.T) {
		authStub := &batch1StepUpAuthStub{verifyErr: auth.ErrInvalidOTP}
		h := &Handlers{Deps: Deps{
			Auth:           authStub,
			UserStore:      &batch1UserStoreStub{users: map[uuid.UUID]*domain.User{uid: owner}},
			FinanceEnabled: true,
			Finance:        finance.NewService(finance.NewMemoryStore(), nil),
		}}
		c, _ := setupCtx(http.MethodPost, "/api/owner/finance/tie-out/reopen", attackerPayload)
		h.ReopenFinanceTieOut(c)
		if authStub.capturedPurpose == "" || authStub.capturedPurpose == "payout_approval" {
			t.Fatalf("expected ReopenFinanceTieOut to pin non-payout purpose, got %q", authStub.capturedPurpose)
		}
		if authStub.capturedBatchID != nil {
			t.Fatalf("expected ReopenFinanceTieOut to clear batch_id, got %v", authStub.capturedBatchID)
		}
	})

	t.Run("OwnerDisburseDepartureCash pins purpose and clears batch_id", func(t *testing.T) {
		authStub := &batch1StepUpAuthStub{verifyErr: auth.ErrInvalidOTP}
		h := &Handlers{Deps: Deps{
			Auth:      authStub,
			UserStore: &batch1UserStoreStub{users: map[uuid.UUID]*domain.User{uid: owner}},
		}}
		c, _ := setupCtx(http.MethodPost, "/api/owner/departures/"+uuid.New().String()+"/disburse-cash", attackerPayload)
		c.Params = gin.Params{{Key: "id", Value: uuid.New().String()}}
		h.OwnerDisburseDepartureCash(c)
		if authStub.capturedPurpose == "" || authStub.capturedPurpose == "payout_approval" {
			t.Fatalf("expected OwnerDisburseDepartureCash to pin non-payout purpose, got %q", authStub.capturedPurpose)
		}
		if authStub.capturedBatchID != nil {
			t.Fatalf("expected OwnerDisburseDepartureCash to clear batch_id, got %v", authStub.capturedBatchID)
		}
	})
}

func TestBatch1_C1004_StepUpErrorDoesNotLogRawPhone(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pid := uuid.New()
	uid := uuid.New()
	rawPhone := "+919876543210"
	owner := &domain.User{ID: uid, Role: domain.RoleOwner, PropertyID: &pid, Phone: rawPhone}

	var logBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	defer slog.SetDefault(prev)

	authStub := &batch1StepUpAuthStub{verifyErr: errors.New("db timeout")}
	h := &Handlers{Deps: Deps{
		Auth:      authStub,
		UserStore: &batch1UserStoreStub{users: map[uuid.UUID]*domain.User{uid: owner}},
	}}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)

	_, ok := h.verifyDualControlOrStepUp(c, pid, uid, nil, StepUpAuthInput{
		OTP:     "123456",
		Purpose: "payout_approval",
	})
	if ok {
		t.Fatal("expected step-up verification to fail")
	}
	if strings.Contains(logBuf.String(), rawPhone) || strings.Contains(logBuf.String(), "9876543210") {
		t.Fatalf("step-up error log must not contain raw phone number, got: %s", logBuf.String())
	}
}

func TestBatch1_C2D01_MetricsAllowOpenDeniedInStagingAndProduction(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("METRICS_ALLOW_OPEN", "true")

	for _, env := range []string{"staging", "production"} {
		t.Run(env, func(t *testing.T) {
			r := gin.New()
			h := &Handlers{}
			r.GET("/metrics", metricsAuthForEnv(env, ""), h.Metrics)
			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("env=%s path=/metrics: expected 401 when METRICS_ALLOW_OPEN=true and METRICS_SECRET empty, got %d", env, w.Code)
			}
		})
	}
}

func TestBatch1_C2D02_RefreshCookieSecureStagingUntrustedProxy(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("staging with https FrontendURL forces Secure even when X-Forwarded-Proto is http", func(t *testing.T) {
		h := &Handlers{Deps: Deps{
			AppEnv:      "staging",
			FrontendURL: "https://staging.pgcashflow.in",
		}}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/auth/refresh", nil)
		c.Request.RemoteAddr = "203.0.113.50:12345"
		c.Request.Header.Set("X-Forwarded-Proto", "http")
		if !h.refreshCookieSecure(c) {
			t.Fatal("expected refreshCookieSecure=true for HTTPS staging even with X-Forwarded-Proto: http")
		}
	})

	t.Run("untrusted peer X-Forwarded-Proto https is ignored", func(t *testing.T) {
		h := &Handlers{Deps: Deps{
			AppEnv:         "development",
			TrustedProxies: []string{"10.0.0.1"},
		}}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/auth/refresh", nil)
		c.Request.RemoteAddr = "203.0.113.50:12345"
		c.Request.Header.Set("X-Forwarded-Proto", "https")
		if h.refreshCookieSecure(c) {
			t.Fatal("expected refreshCookieSecure=false for untrusted peer spoofing X-Forwarded-Proto: https")
		}
	})
}

func TestBatch1_C1003_WorkerHealthRedactsLastErrorPublicly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "batch1-test-jwt-secret-32-bytes!!"
	platUser := &domain.User{ID: uuid.New(), Role: domain.RolePlatformOps, TokenVersion: 1}
	ownerUser := &domain.User{ID: uuid.New(), Role: domain.RoleOwner, TokenVersion: 1}
	userStore := &batch1UserStoreStub{
		users: map[uuid.UUID]*domain.User{
			platUser.ID:  platUser,
			ownerUser.ID: ownerUser,
		},
	}
	platTok, _ := auth.IssueAccessToken(jwtSecret, platUser)
	ownerTok, _ := auth.IssueAccessToken(jwtSecret, ownerUser)

	reporter := &batch1WorkerHealthStub{
		workers: map[string]WorkerStatus{
			"payment_command_worker": {
				Healthy:   false,
				LastError: "pq: password authentication failed for user pgapp_worker",
			},
		},
	}

	r := NewRouter(Deps{
		JWTSecret:    jwtSecret,
		AuthUserRepo: userStore,
		WorkerHealth: reporter,
	})

	// Public /healthz remains available
	wHealthz := httptest.NewRecorder()
	r.ServeHTTP(wHealthz, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if wHealthz.Code != http.StatusOK {
		t.Fatalf("/healthz: expected 200, got %d", wHealthz.Code)
	}

	// A-03: Public worker-health endpoints must be removed (404 or 401) and never leak worker names/errors
	for _, path := range []string{"/healthz/workers", "/api/healthz/workers"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusNotFound && w.Code != http.StatusUnauthorized {
			t.Fatalf("%s: expected 404 or 401, got %d (%s)", path, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "pgapp_worker") || strings.Contains(w.Body.String(), "last_error") || strings.Contains(w.Body.String(), "billing_cycle") {
			t.Fatalf("%s: leaked worker diagnostics: %s", path, w.Body.String())
		}
	}

	// Platform ops endpoint should return full diagnostics
	reqPlat := httptest.NewRequest(http.MethodGet, "/api/platform/workers/health", nil)
	reqPlat.Header.Set("Authorization", "Bearer "+platTok)
	wPlat := httptest.NewRecorder()
	r.ServeHTTP(wPlat, reqPlat)
	if wPlat.Code != http.StatusServiceUnavailable && wPlat.Code != http.StatusOK {
		t.Fatalf("platform worker health: expected 200 or 503, got %d (%s)", wPlat.Code, wPlat.Body.String())
	}
	var platBody map[string]any
	if err := json.Unmarshal(wPlat.Body.Bytes(), &platBody); err != nil {
		t.Fatalf("unmarshal platform worker health: %v", err)
	}
	if !strings.Contains(wPlat.Body.String(), "pgapp_worker") {
		t.Fatalf("expected platform worker health to include diagnostic last_error, got %s", wPlat.Body.String())
	}

	// Owner must be forbidden from platform worker health
	reqOwner := httptest.NewRequest(http.MethodGet, "/api/platform/workers/health", nil)
	reqOwner.Header.Set("Authorization", "Bearer "+ownerTok)
	wOwner := httptest.NewRecorder()
	r.ServeHTTP(wOwner, reqOwner)
	if wOwner.Code != http.StatusForbidden {
		t.Fatalf("owner on /api/platform/workers/health: expected 403, got %d", wOwner.Code)
	}
}
