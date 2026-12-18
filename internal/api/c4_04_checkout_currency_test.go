package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestC404_TenantDuePayVerify_RejectsNonINRAndEmptyCurrencyAttempts(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name            string
		paymentCurrency string
	}{
		{name: "USD capture", paymentCurrency: "USD"},
		{name: "empty currency", paymentCurrency: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dueID := uuid.New()
			tenantID := uuid.New()
			propID := uuid.New()
			orderID := "order_c404_verify_" + uuid.NewString()[:8]

			tenant := &domain.Tenant{ID: tenantID, PropertyID: propID, Status: domain.TenantStatusActive}
			due := &domain.Due{ID: dueID, PropertyID: propID, TenantID: tenantID, Amount: 100000, Status: domain.DueStatusPending}
			intent := &domain.PaymentIntent{
				ID:              uuid.New(),
				DueID:           dueID,
				Provider:        "cashfree",
				ProviderOrderID: orderID,
				AmountPaise:     100000,
				Status:          domain.IntentCreated,
			}

			paySvc := &mockVerifyPayService{}
			cfClient := &mockVerifyCFClient{
				useAttempts: true,
				attempts: []cashfree.PaymentAttempt{
					{
						CFPaymentID:   "cf_c404_" + uuid.NewString()[:6],
						PaymentStatus: "SUCCESS",
						AmountPaise:   100000,
						Currency:      tc.paymentCurrency,
						BankReference: "UTR_C404",
					},
				},
				order: &cashfree.OrderDetails{OrderID: orderID, OrderStatus: "ACTIVE"},
			}

			h := &Handlers{
				Deps: Deps{
					DueStore:       &mockVerifyDueStore{dues: map[uuid.UUID]*domain.Due{dueID: due}},
					IntentStore:    &mockVerifyIntentStore{intent: intent},
					CashfreeClient: cfClient,
					Payments:       paySvc,
				},
			}

			r := gin.New()
			r.POST("/tenant/dues/:id/pay/verify", func(c *gin.Context) {
				c.Set(auth.ContextTenantKey, tenant)
				h.TenantDuePayVerify(c)
			})

			req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/tenant/dues/%s/pay/verify", dueID), nil)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			var resp struct {
				Paid   bool   `json:"paid"`
				Status string `json:"status"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}

			if resp.Paid || resp.Status == "PAID" {
				t.Fatalf("expected non-INR/empty currency (%q) NOT to settle as PAID, got %+v", tc.paymentCurrency, resp)
			}
			if len(paySvc.settledDues) != 0 {
				t.Fatalf("expected 0 settled dues for currency %q, got %v", tc.paymentCurrency, paySvc.settledDues)
			}
		})
	}
}
