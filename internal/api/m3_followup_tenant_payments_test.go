package api

import (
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

// M-3 follow-up #2: GET /tenant/payments must show APPLIED_AS_CREDIT only for an
// unapplied payment whose receipt is resolved with applied_as_credit and matches
// tenant+property; otherwise the existing HELD_UNAPPLIED behavior is preserved.
func TestM3Followup_TenantPayments_CreditedStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	otherProp := uuid.New()
	tenantID := uuid.New()
	credit := domain.ReceiptActionCredit
	refund := "refunded"

	type tc struct {
		name       string
		status     string
		action     *string
		receiptPrp *uuid.UUID
		wantStatus string
		wantMsg    string
	}
	cases := []tc{
		{"resolved applied_as_credit", domain.ReceiptStatusResolved, &credit, &propID, "APPLIED_AS_CREDIT", "Added to advance credit balance."},
		{"still held", domain.ReceiptStatusHeld, nil, &propID, "HELD_UNAPPLIED", domain.TenantUIStatusHeld},
		{"resolved with different action", domain.ReceiptStatusResolved, &refund, &propID, "HELD_UNAPPLIED", domain.TenantUIStatusHeld},
		{"resolved credit but cross-property receipt", domain.ReceiptStatusResolved, &credit, &otherProp, "HELD_UNAPPLIED", domain.TenantUIStatusHeld},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			payID := uuid.New()
			receiptID := uuid.New()
			store := newMockUnappliedStore()
			store.receipts[receiptID] = &domain.UnmatchedGatewayReceipt{
				ID:               receiptID,
				PropertyID:       c.receiptPrp,
				TenantID:         &tenantID,
				PaymentID:        &payID,
				Provider:         "cashfree",
				AmountPaise:      150000,
				Currency:         "INR",
				Status:           c.status,
				ResolutionAction: c.action,
				CreatedAt:        time.Now(),
				UpdatedAt:        time.Now(),
			}
			payStore := &mockTenantPaymentStore{payments: []domain.Payment{{
				ID: payID, TenantID: tenantID, PropertyID: &propID, Amount: 150000,
				Provider: "cashfree", IsUnapplied: true, MatchedAt: time.Now(), CreatedAt: time.Now(),
			}}}
			h := &Handlers{Deps: Deps{
				PaymentStore:      payStore,
				UnmatchedReceipts: store,
				TenantStore:       &mockRefundTenantStore{t: &domain.Tenant{ID: tenantID, PropertyID: propID}},
			}}
			r := gin.New()
			r.Use(func(ctx *gin.Context) {
				ctx.Set("claims", &auth.Claims{UserID: tenantID, PropertyID: &propID, Role: domain.RoleTenant})
				ctx.Set("tenant", &domain.Tenant{ID: tenantID, PropertyID: propID})
				ctx.Next()
			})
			r.GET("/api/tenant/payments", h.TenantPayments)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tenant/payments", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			var resp struct {
				Payments []struct {
					ID            uuid.UUID `json:"id"`
					UIStatus      string    `json:"ui_status"`
					StatusMessage string    `json:"status_message"`
				} `json:"payments"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			var found bool
			for _, p := range resp.Payments {
				if p.ID == payID {
					found = true
					if p.UIStatus != c.wantStatus || p.StatusMessage != c.wantMsg {
						t.Fatalf("got ui_status=%q msg=%q, want %q / %q", p.UIStatus, p.StatusMessage, c.wantStatus, c.wantMsg)
					}
				}
			}
			if !found {
				t.Fatalf("payment %s not in response", payID)
			}
		})
	}
}
