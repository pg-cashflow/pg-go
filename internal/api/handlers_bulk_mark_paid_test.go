package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
)

type stubBulkCashService struct {
	previewFn func(ctx context.Context, req payment.BulkPreviewRequest) (*payment.BulkPreviewResult, error)
	stepUpFn  func(ctx context.Context, req payment.BulkStepUpRequest) (*payment.BulkStepUpResult, error)
	confirmFn func(ctx context.Context, req payment.BulkConfirmRequest) (*payment.BulkConfirmResult, error)

	lastPreviewReq *payment.BulkPreviewRequest
	lastStepUpReq  *payment.BulkStepUpRequest
	lastConfirmReq *payment.BulkConfirmRequest
}

func (s *stubBulkCashService) Preview(ctx context.Context, req payment.BulkPreviewRequest) (*payment.BulkPreviewResult, error) {
	cp := req
	s.lastPreviewReq = &cp
	if s.previewFn != nil {
		return s.previewFn(ctx, req)
	}
	return &payment.BulkPreviewResult{}, nil
}

func (s *stubBulkCashService) StepUp(ctx context.Context, req payment.BulkStepUpRequest) (*payment.BulkStepUpResult, error) {
	cp := req
	s.lastStepUpReq = &cp
	if s.stepUpFn != nil {
		return s.stepUpFn(ctx, req)
	}
	return &payment.BulkStepUpResult{}, nil
}

func (s *stubBulkCashService) Confirm(ctx context.Context, req payment.BulkConfirmRequest) (*payment.BulkConfirmResult, error) {
	cp := req
	s.lastConfirmReq = &cp
	if s.confirmFn != nil {
		return s.confirmFn(ctx, req)
	}
	return &payment.BulkConfirmResult{}, nil
}

type stubBulkUserStore struct {
	UserStore
	users map[uuid.UUID]*domain.User
	err   error
}

func (s *stubBulkUserStore) GetByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.users[id], nil
}
func (s *stubBulkUserStore) GetByPhone(_ context.Context, _ string) (*domain.User, error) {
	return nil, nil
}
func (s *stubBulkUserStore) Create(_ context.Context, _ *domain.User) error { return nil }
func (s *stubBulkUserStore) SetPropertyID(_ context.Context, _, _ uuid.UUID) error {
	return nil
}

func newBulkTestRouter(t *testing.T, jwtSecret string, bulk BulkCashService, userStore UserStore) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := &Handlers{
		Deps: Deps{
			JWTSecret: jwtSecret,
			BulkCash:  bulk,
			UserStore: userStore,
		},
	}
	r := gin.New()
	ownerAuth := r.Group("/api/owner", auth.RequireOwner(jwtSecret, nil))
	ownerAuth.POST("/dues/bulk-mark-paid/preview", h.BulkMarkCashPaidPreview)
	ownerAuth.POST("/dues/bulk-mark-paid/step-up", h.BulkMarkCashPaidStepUp)
	ownerAuth.POST("/dues/bulk-mark-paid/confirm", h.BulkMarkCashPaidConfirm)
	return r
}

func TestBulkMarkPaid_AllSentinelErrorMappings_Independent(t *testing.T) {
	jwtSecret := "test_secret_bulk_err_map"
	propID := uuid.New()
	ownerID := uuid.New()
	ownerPhone := "+919900112233"
	owner := &domain.User{ID: ownerID, PropertyID: &propID, Role: domain.RoleOwner, Phone: ownerPhone}
	token, err := issueTestToken(jwtSecret, owner)
	if err != nil {
		t.Fatalf("issueTestToken: %v", err)
	}
	userStore := &stubBulkUserStore{users: map[uuid.UUID]*domain.User{ownerID: owner}}

	cases := []struct {
		name           string
		endpoint       string
		body           string
		idemKey        string
		serviceErr     error
		wantStatus     int
		wantCode       apierr.Code
		wantErrField   string
		wantMsgField   string
		forbidSubstrs  []string
	}{
		// All 11 BulkCashService sentinels tested independently
		{
			name:       "ErrBulkInvalidDueCount -> 422",
			endpoint:   "/api/owner/dues/bulk-mark-paid/preview",
			body:       `{"due_ids":[]}`,
			serviceErr: payment.ErrBulkInvalidDueCount,
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   apierr.CodePaymentBulkInvalidDueCount,
		},
		{
			name:       "ErrBulkInvalidDueID -> 422",
			endpoint:   "/api/owner/dues/bulk-mark-paid/preview",
			body:       `{"due_ids":["not-a-uuid"]}`,
			serviceErr: payment.ErrBulkInvalidDueID,
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   apierr.CodePaymentBulkInvalidDueID,
		},
		{
			name:       "ErrBulkDuplicateDue -> 422",
			endpoint:   "/api/owner/dues/bulk-mark-paid/preview",
			body:       fmt.Sprintf(`{"due_ids":["%s","%s"]}`, uuid.New(), uuid.New()),
			serviceErr: payment.ErrBulkDuplicateDue,
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   apierr.CodePaymentBulkDuplicateDue,
		},
		{
			name:         "ErrBulkInvalidDueSelection -> generic 404 contract",
			endpoint:     "/api/owner/dues/bulk-mark-paid/preview",
			body:         fmt.Sprintf(`{"due_ids":["%s"]}`, uuid.New()),
			serviceErr:   payment.ErrBulkInvalidDueSelection,
			wantStatus:   http.StatusNotFound,
			wantCode:     apierr.CodePaymentBulkInvalidDueSelection,
			wantErrField: "invalid_due_selection",
			wantMsgField: "One or more selected dues are unavailable.",
		},
		{
			name:       "ErrBulkBatchNotFound -> 404",
			endpoint:   "/api/owner/dues/bulk-mark-paid/step-up",
			body:       `{"batch_ref":"bulk_cash_x","payload_hash":"abc"}`,
			serviceErr: payment.ErrBulkBatchNotFound,
			wantStatus: http.StatusNotFound,
			wantCode:   apierr.CodePaymentBulkBatchNotFound,
		},
		{
			name:       "ErrBulkBatchForbidden -> 403",
			endpoint:   "/api/owner/dues/bulk-mark-paid/step-up",
			body:       `{"batch_ref":"bulk_cash_x","payload_hash":"abc"}`,
			serviceErr: payment.ErrBulkBatchForbidden,
			wantStatus: http.StatusForbidden,
			wantCode:   apierr.CodeAuthForbidden,
		},
		{
			name:       "ErrBulkStalePreview -> 409",
			endpoint:   "/api/owner/dues/bulk-mark-paid/confirm",
			body:       `{"batch_ref":"bulk_cash_x","otp":"123456"}`,
			idemKey:    "idem-stale-1",
			serviceErr: payment.ErrBulkStalePreview,
			wantStatus: http.StatusConflict,
			wantCode:   apierr.CodePaymentBulkStalePreview,
		},
		{
			name:       "ErrBulkGatewayIntentInFlight -> 409",
			endpoint:   "/api/owner/dues/bulk-mark-paid/confirm",
			body:       `{"batch_ref":"bulk_cash_x","otp":"123456"}`,
			idemKey:    "idem-intent-1",
			serviceErr: payment.ErrBulkGatewayIntentInFlight,
			wantStatus: http.StatusConflict,
			wantCode:   apierr.CodePaymentBulkGatewayIntentInFlight,
		},
		{
			name:       "ErrBulkIdempotencyConflict -> 409",
			endpoint:   "/api/owner/dues/bulk-mark-paid/confirm",
			body:       `{"batch_ref":"bulk_cash_x","otp":"123456"}`,
			idemKey:    "idem-conflict-1",
			serviceErr: payment.ErrBulkIdempotencyConflict,
			wantStatus: http.StatusConflict,
			wantCode:   apierr.CodePaymentBulkIdempotencyConflict,
		},
		{
			name:       "ErrBulkBatchAlreadyConfirmed -> 409",
			endpoint:   "/api/owner/dues/bulk-mark-paid/confirm",
			body:       `{"batch_ref":"bulk_cash_x","otp":"123456"}`,
			idemKey:    "idem-confirmed-1",
			serviceErr: payment.ErrBulkBatchAlreadyConfirmed,
			wantStatus: http.StatusConflict,
			wantCode:   apierr.CodePaymentBulkBatchAlreadyConfirmed,
		},
		{
			name:       "ErrBulkPreviewExpired -> 410",
			endpoint:   "/api/owner/dues/bulk-mark-paid/confirm",
			body:       `{"batch_ref":"bulk_cash_x","otp":"123456"}`,
			idemKey:    "idem-expired-1",
			serviceErr: payment.ErrBulkPreviewExpired,
			wantStatus: http.StatusGone,
			wantCode:   apierr.CodePaymentBulkPreviewExpired,
		},
		// All 5 auth OTP sentinels tested independently
		{
			name:       "auth.ErrInvalidOTP -> 401",
			endpoint:   "/api/owner/dues/bulk-mark-paid/confirm",
			body:       `{"batch_ref":"bulk_cash_x","otp":"000000"}`,
			idemKey:    "idem-otp-inv",
			serviceErr: auth.ErrInvalidOTP,
			wantStatus: http.StatusUnauthorized,
			wantCode:   apierr.CodeAuthInvalidOtp,
		},
		{
			name:       "auth.ErrOTPExpired -> 401",
			endpoint:   "/api/owner/dues/bulk-mark-paid/confirm",
			body:       `{"batch_ref":"bulk_cash_x","otp":"000000"}`,
			idemKey:    "idem-otp-exp",
			serviceErr: auth.ErrOTPExpired,
			wantStatus: http.StatusUnauthorized,
			wantCode:   apierr.CodeAuthOtpExpired,
		},
		{
			name:       "auth.ErrOTPLocked -> 401",
			endpoint:   "/api/owner/dues/bulk-mark-paid/confirm",
			body:       `{"batch_ref":"bulk_cash_x","otp":"000000"}`,
			idemKey:    "idem-otp-lock",
			serviceErr: auth.ErrOTPLocked,
			wantStatus: http.StatusUnauthorized,
			wantCode:   apierr.CodeAuthOtpLocked,
		},
		{
			name:       "auth.ErrRateLimited -> 429",
			endpoint:   "/api/owner/dues/bulk-mark-paid/step-up",
			body:       `{"batch_ref":"bulk_cash_x","payload_hash":"abc"}`,
			serviceErr: auth.ErrRateLimited,
			wantStatus: http.StatusTooManyRequests,
			wantCode:   apierr.CodeAuthRateLimited,
		},
		{
			name:       "auth.ErrNoDeliveryChannel -> 422",
			endpoint:   "/api/owner/dues/bulk-mark-paid/step-up",
			body:       `{"batch_ref":"bulk_cash_x","payload_hash":"abc"}`,
			serviceErr: auth.ErrNoDeliveryChannel,
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   apierr.CodeAuthNoDeliveryChannel,
		},
		// Unknown / unexpected PostgreSQL errors -> sanitized 500 only
		{
			name:          "unexpected pgconn.PgError -> sanitized 500",
			endpoint:      "/api/owner/dues/bulk-mark-paid/confirm",
			body:          `{"batch_ref":"bulk_cash_x","otp":"123456"}`,
			idemKey:       "idem-pgerr-1",
			serviceErr:    &pgconn.PgError{Code: "23514", Message: "secret constraint detail", ConstraintName: "chk_internal_secret"},
			wantStatus:    http.StatusInternalServerError,
			wantErrField:  "internal error",
			forbidSubstrs: []string{"23514", "secret constraint detail", "chk_internal_secret"},
		},
		{
			name:          "unknown error -> sanitized 500",
			endpoint:      "/api/owner/dues/bulk-mark-paid/preview",
			body:          fmt.Sprintf(`{"due_ids":["%s"]}`, uuid.New()),
			serviceErr:    errors.New("dial tcp 10.0.0.5:5432: connection refused"),
			wantStatus:    http.StatusInternalServerError,
			wantErrField:  "internal error",
			forbidSubstrs: []string{"10.0.0.5", "5432", "connection refused"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubBulkCashService{
				previewFn: func(_ context.Context, _ payment.BulkPreviewRequest) (*payment.BulkPreviewResult, error) {
					return nil, tc.serviceErr
				},
				stepUpFn: func(_ context.Context, _ payment.BulkStepUpRequest) (*payment.BulkStepUpResult, error) {
					return nil, tc.serviceErr
				},
				confirmFn: func(_ context.Context, _ payment.BulkConfirmRequest) (*payment.BulkConfirmResult, error) {
					return nil, tc.serviceErr
				},
			}
			r := newBulkTestRouter(t, jwtSecret, stub, userStore)

			req := httptest.NewRequest(http.MethodPost, tc.endpoint, bytes.NewBufferString(tc.body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			if tc.idemKey != "" {
				req.Header.Set("Idempotency-Key", tc.idemKey)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", w.Code, tc.wantStatus, w.Body.String())
			}

			var env map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
				t.Fatalf("unmarshal response: %v (body=%s)", err, w.Body.String())
			}
			if tc.wantCode != "" {
				if got, _ := env["code"].(string); got != string(tc.wantCode) {
					t.Errorf("code = %q, want %q (body=%s)", got, tc.wantCode, w.Body.String())
				}
			}
			if tc.wantErrField != "" {
				if got, _ := env["error"].(string); got != tc.wantErrField {
					t.Errorf("error = %q, want %q (body=%s)", got, tc.wantErrField, w.Body.String())
				}
			}
			if tc.wantMsgField != "" {
				if got, _ := env["message"].(string); got != tc.wantMsgField {
					t.Errorf("message = %q, want %q (body=%s)", got, tc.wantMsgField, w.Body.String())
				}
			}
			for _, bad := range tc.forbidSubstrs {
				if strings.Contains(w.Body.String(), bad) {
					t.Errorf("response body leaked %q: %s", bad, w.Body.String())
				}
			}
		})
	}
}

func TestBulkMarkPaid_ServerDerivedIdentity_IgnoresSpoofedBodyFields(t *testing.T) {
	jwtSecret := "test_secret_bulk_identity"
	realPropID := uuid.New()
	realOwnerID := uuid.New()
	realPhone := "+919811112222"

	spoofPropID := uuid.New()
	spoofOwnerID := uuid.New()
	spoofPhone := "+919999999999"

	owner := &domain.User{ID: realOwnerID, PropertyID: &realPropID, Role: domain.RoleOwner, Phone: realPhone}
	token, err := issueTestToken(jwtSecret, owner)
	if err != nil {
		t.Fatalf("issueTestToken: %v", err)
	}
	userStore := &stubBulkUserStore{users: map[uuid.UUID]*domain.User{realOwnerID: owner}}

	exp := time.Now().UTC().Add(10 * time.Minute)
	stub := &stubBulkCashService{
		previewFn: func(_ context.Context, _ payment.BulkPreviewRequest) (*payment.BulkPreviewResult, error) {
			return &payment.BulkPreviewResult{BatchRef: "bulk_cash_test", PayloadHash: "hash1", ExpiresAt: &exp, EligibleCount: 1, ExpectedTotalPaise: 50000}, nil
		},
		stepUpFn: func(_ context.Context, _ payment.BulkStepUpRequest) (*payment.BulkStepUpResult, error) {
			return &payment.BulkStepUpResult{BatchRef: "bulk_cash_test", Channel: "sms", ExpiresAt: exp}, nil
		},
		confirmFn: func(_ context.Context, _ payment.BulkConfirmRequest) (*payment.BulkConfirmResult, error) {
			return &payment.BulkConfirmResult{BatchRef: "bulk_cash_test", SettledCount: 1, TotalSettledPaise: 50000, PaymentIDs: []uuid.UUID{uuid.New()}, ConfirmedAt: time.Now().UTC()}, nil
		},
	}
	r := newBulkTestRouter(t, jwtSecret, stub, userStore)

	// 1. Preview with spoofed identity fields
	dueID := uuid.New()
	prevBody := fmt.Sprintf(`{"due_ids":["%s"],"property_id":"%s","actor_user_id":"%s","user_id":"%s"}`, dueID, spoofPropID, spoofOwnerID, spoofOwnerID)
	req := httptest.NewRequest(http.MethodPost, "/api/owner/dues/bulk-mark-paid/preview", bytes.NewBufferString(prevBody))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("preview status = %d: %s", w.Code, w.Body.String())
	}
	if stub.lastPreviewReq == nil || stub.lastPreviewReq.PropertyID != realPropID || stub.lastPreviewReq.ActorUserID != realOwnerID {
		t.Fatalf("preview identity not server-derived: %+v", stub.lastPreviewReq)
	}

	// 2. Step-Up with spoofed identity & phone fields
	stepBody := fmt.Sprintf(`{"batch_ref":"bulk_cash_test","payload_hash":"hash1","property_id":"%s","actor_user_id":"%s","actor_phone":"%s","phone":"%s"}`, spoofPropID, spoofOwnerID, spoofPhone, spoofPhone)
	req = httptest.NewRequest(http.MethodPost, "/api/owner/dues/bulk-mark-paid/step-up", bytes.NewBufferString(stepBody))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("step-up status = %d: %s", w.Code, w.Body.String())
	}
	if stub.lastStepUpReq == nil || stub.lastStepUpReq.PropertyID != realPropID || stub.lastStepUpReq.ActorUserID != realOwnerID || stub.lastStepUpReq.ActorPhone != realPhone {
		t.Fatalf("step-up identity not server-derived: %+v", stub.lastStepUpReq)
	}

	// 3. Confirm with spoofed identity & phone fields
	confBody := fmt.Sprintf(`{"batch_ref":"bulk_cash_test","otp":"123456","note":"cash","property_id":"%s","actor_user_id":"%s","actor_phone":"%s","phone":"%s"}`, spoofPropID, spoofOwnerID, spoofPhone, spoofPhone)
	req = httptest.NewRequest(http.MethodPost, "/api/owner/dues/bulk-mark-paid/confirm", bytes.NewBufferString(confBody))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "idem-real-1")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("confirm status = %d: %s", w.Code, w.Body.String())
	}
	if stub.lastConfirmReq == nil || stub.lastConfirmReq.PropertyID != realPropID || stub.lastConfirmReq.ActorUserID != realOwnerID || stub.lastConfirmReq.ActorPhone != realPhone || stub.lastConfirmReq.IdempotencyKey != "idem-real-1" {
		t.Fatalf("confirm identity not server-derived: %+v", stub.lastConfirmReq)
	}
}

func TestBulkMarkPaid_RBAC_RejectsManagerAndTenant(t *testing.T) {
	jwtSecret := "test_secret_bulk_rbac"
	propID := uuid.New()
	stub := &stubBulkCashService{}
	r := newBulkTestRouter(t, jwtSecret, stub, &stubBulkUserStore{})

	roles := []domain.Role{domain.RoleManager, domain.RoleTenant}
	endpoints := []string{
		"/api/owner/dues/bulk-mark-paid/preview",
		"/api/owner/dues/bulk-mark-paid/step-up",
		"/api/owner/dues/bulk-mark-paid/confirm",
	}
	for _, role := range roles {
		u := &domain.User{ID: uuid.New(), PropertyID: &propID, Role: role}
		tok, err := issueTestToken(jwtSecret, u)
		if err != nil {
			t.Fatalf("issueTestToken(%s): %v", role, err)
		}
		for _, ep := range endpoints {
			req := httptest.NewRequest(http.MethodPost, ep, bytes.NewBufferString(`{}`))
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Errorf("role=%s endpoint=%s: status=%d, want 403", role, ep, w.Code)
			}
		}
	}
}

func TestBulkMarkPaid_RequestValidation_400(t *testing.T) {
	jwtSecret := "test_secret_bulk_400"
	propID := uuid.New()
	ownerID := uuid.New()
	owner := &domain.User{ID: ownerID, PropertyID: &propID, Role: domain.RoleOwner, Phone: "+919800001111"}
	token, _ := issueTestToken(jwtSecret, owner)
	stub := &stubBulkCashService{}
	r := newBulkTestRouter(t, jwtSecret, stub, &stubBulkUserStore{users: map[uuid.UUID]*domain.User{ownerID: owner}})

	cases := []struct {
		name     string
		endpoint string
		body     string
		idemKey  string
	}{
		{name: "preview missing due_ids field", endpoint: "/api/owner/dues/bulk-mark-paid/preview", body: `{}`},
		{name: "preview malformed json", endpoint: "/api/owner/dues/bulk-mark-paid/preview", body: `{bad`},
		{name: "step-up missing batch_ref", endpoint: "/api/owner/dues/bulk-mark-paid/step-up", body: `{"payload_hash":"h"}`},
		{name: "step-up missing payload_hash", endpoint: "/api/owner/dues/bulk-mark-paid/step-up", body: `{"batch_ref":"b"}`},
		{name: "confirm missing Idempotency-Key header", endpoint: "/api/owner/dues/bulk-mark-paid/confirm", body: `{"batch_ref":"b","otp":"123456"}`},
		{name: "confirm overlong Idempotency-Key header (>128)", endpoint: "/api/owner/dues/bulk-mark-paid/confirm", body: `{"batch_ref":"b","otp":"123456"}`, idemKey: strings.Repeat("k", 129)},
		{name: "confirm missing otp", endpoint: "/api/owner/dues/bulk-mark-paid/confirm", body: `{"batch_ref":"b"}`, idemKey: "k1"},
		{name: "confirm missing batch_ref", endpoint: "/api/owner/dues/bulk-mark-paid/confirm", body: `{"otp":"123456"}`, idemKey: "k2"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.endpoint, bytes.NewBufferString(tc.body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			if tc.idemKey != "" {
				req.Header.Set("Idempotency-Key", tc.idemKey)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body = %s", w.Code, w.Body.String())
			}
			var env apierr.ErrorEnvelope
			if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if env.Code != apierr.CodePaymentBulkInvalidRequest {
				t.Errorf("code = %q, want %q", env.Code, apierr.CodePaymentBulkInvalidRequest)
			}
		})
	}
}
