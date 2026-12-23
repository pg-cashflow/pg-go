package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/magiclink"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/push"
)

type mockPushService struct {
	subscribedTenantID uuid.UUID
	endpoint           string
	p256dh             string
	auth               string
	err                error
}

func (m *mockPushService) Subscribe(ctx context.Context, tenantID uuid.UUID, endpoint, p256dh, auth string) error {
	m.subscribedTenantID = tenantID
	m.endpoint = endpoint
	m.p256dh = p256dh
	m.auth = auth
	return m.err
}

type mockMagicLinkService struct {
	view *magiclink.DueView
	err  error
}

func (m *mockMagicLinkService) CreatePaymentToken(ctx context.Context, dueID uuid.UUID) (string, error) {
	return "", nil
}

func (m *mockMagicLinkService) ResolveToken(ctx context.Context, token string) (*magiclink.DueView, error) {
	return m.view, m.err
}

func TestTenantPushSubscribe(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tenantID := uuid.New()
	ten := &domain.Tenant{ID: tenantID, PropertyID: uuid.New()}
	mockPush := &mockPushService{}
	h := &Handlers{Deps: Deps{Push: mockPush}}

	r := gin.New()
	r.POST("/tenant/push/subscribe", func(c *gin.Context) {
		c.Set(auth.ContextTenantKey, ten)
		h.TenantPushSubscribe(c)
	})

	body := map[string]any{
		"endpoint": "https://fcm.googleapis.com/fcm/send/test-endpoint",
		"keys": map[string]string{
			"p256dh": "BNcRdreALRFXTkOOUHK18WK25ypqDPY",
			"auth":   "tBHItJAhVoNL",
		},
	}
	raw, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPost, "/tenant/push/subscribe", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
	}
	if mockPush.subscribedTenantID != tenantID {
		t.Fatalf("expected tenantID %v, got %v", tenantID, mockPush.subscribedTenantID)
	}
	if mockPush.endpoint != "https://fcm.googleapis.com/fcm/send/test-endpoint" {
		t.Fatalf("expected endpoint saved, got %s", mockPush.endpoint)
	}
}

func TestTenantPushSubscribe_MapsErrorCodes(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name       string
		subErr     error
		wantStatus int
		wantCode   apierr.Code
	}{
		{
			name:       "invalid push endpoint returns 400 push.endpointInvalid",
			subErr:     push.ErrInvalidPushEndpoint,
			wantStatus: http.StatusBadRequest,
			wantCode:   apierr.Code("push.endpointInvalid"),
		},
		{
			name:       "conflicting push endpoint returns 409 push.endpointConflict",
			subErr:     postgres.ErrPushEndpointOwned,
			wantStatus: http.StatusConflict,
			wantCode:   apierr.Code("push.endpointConflict"),
		},
		{
			name:       "unexpected error returns 500 without leaking detail",
			subErr:     errors.New("db down"),
			wantStatus: http.StatusInternalServerError,
			wantCode:   "",
		},
	}

	raw, _ := json.Marshal(map[string]any{
		"endpoint": "https://fcm.googleapis.com/fcm/send/test-endpoint",
		"keys": map[string]string{
			"p256dh": "BNcRdreALRFXTkOOUHK18WK25ypqDPY",
			"auth":   "tBHItJAhVoNL",
		},
	})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ten := &domain.Tenant{ID: uuid.New(), PropertyID: uuid.New()}
			h := &Handlers{Deps: Deps{Push: &mockPushService{err: tc.subErr}}}

			r := gin.New()
			r.POST("/tenant/push/subscribe", func(c *gin.Context) {
				c.Set(auth.ContextTenantKey, ten)
				h.TenantPushSubscribe(c)
			})

			req := httptest.NewRequest(http.MethodPost, "/tenant/push/subscribe", bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", w.Code, tc.wantStatus, w.Body.String())
			}
			var env apierr.ErrorEnvelope
			if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			if env.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q", env.Code, tc.wantCode)
			}
		})
	}
}
