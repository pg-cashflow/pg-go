package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type stubWebhookStatusRepo struct {
	GatewayPaymentRepo
	gotStatus string
	gotReason string
}

func (s *stubWebhookStatusRepo) UpdateWebhookEventStatus(_ context.Context, _ uuid.UUID, status string, reason *string) error {
	s.gotStatus = status
	if reason != nil {
		s.gotReason = *reason
	}
	return nil
}

func TestC4WH02_BlankCFPaymentID_DoesNotCollapseDedup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &stubWebhookStatusRepo{}
	h := &Handlers{
		Deps: Deps{
			Pool:               &pgxpool.Pool{},
			GatewayPaymentRepo: repo,
		},
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", nil)

	evt := &domain.WebhookEvent{ID: uuid.New()}
	h.handlePaymentFailedWebhook(c, cashfree.FailedWebhook{
		OrderID:     "ord_blank_cfid",
		CFPaymentID: "   ",
	}, evt, "")

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK dead_letter ack, got %d: %s", w.Code, w.Body.String())
	}
	if repo.gotStatus != "dead_letter" {
		t.Fatalf("expected webhook status dead_letter, got %q", repo.gotStatus)
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("missing_cf_payment_id")) {
		t.Fatalf("expected missing_cf_payment_id reason in body, got %s", w.Body.String())
	}
}

func TestC5DEP01_OwnerSettleDeparture_RejectsNegativeProratedRent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	depID := uuid.New()
	h := &Handlers{}

	r := gin.New()
	r.POST("/owner/departures/:id/settle", func(c *gin.Context) {
		c.Set(auth.ContextClaimsKey, &auth.Claims{UserID: uuid.New(), Role: domain.RoleOwner, PropertyID: &propID})
		c.Next()
	}, h.OwnerSettleDeparture)

	body := `{"actual_vacate_date":"2026-12-15","prorated_rent_paise":-500}`
	req := httptest.NewRequest(http.MethodPost, "/owner/departures/"+depID.String()+"/settle", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for negative prorated_rent_paise, got %d: %s", w.Code, w.Body.String())
	}
}
