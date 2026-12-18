package api

import (
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestIDORRouteInventory_NoUnclassifiedParameterizedRoutes verifies that every
// parameterized /api/owner, /api/manager, and /api/tenant route registered on
// the Gin router is explicitly tracked as covered by TestIDORMatrix_CrossPropertyAndCrossTenant
// or TestIDORMatrix_AllRemainingParameterizedRoutes.
func TestIDORRouteInventory_NoUnclassifiedParameterizedRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := NewRouter(Deps{JWTSecret: "idor-inventory-test-secret-32-bytes"})

	// Route key format: "<METHOD> <PATH>"
	covered := map[string]bool{
		// Owner (80 covered)
		"POST /api/owner/properties/:id/switch":                              true,
		"PATCH /api/owner/properties/:id/payment-mode":                       true,
		"PATCH /api/owner/tenants/:id":                                       true,
		"POST /api/owner/tenants/:id/notice":                                 true,
		"POST /api/owner/dues/:id/waive":                                     true,
		"GET /api/owner/dues/:id/qr":                                         true,
		"GET /api/owner/dues/:id/pay":                                        true,
		"POST /api/owner/finance/expenses/:id/void":                          true,
		"POST /api/owner/finance/expenses/:id/payments":                      true,
		"POST /api/owner/slot-invites/:id/revoke":                            true,
		"POST /api/owner/waitlist/:room_id/offer":                            true,
		"POST /api/owner/join-requests/:id/activate":                         true,
		"POST /api/owner/join-requests/:id/reject":                           true,
		"POST /api/owner/tenants/:id/vacate":                                 true,
		"POST /api/owner/tenants/:id/attach-phone":                           true,
		"POST /api/owner/tenants/:id/prorate":                                true,
		"GET /api/owner/tenants/:id/id-photo":                                true,
		"POST /api/owner/dues/:id/match":                                     true,
		"POST /api/owner/dues/:id/mark-cash-paid":                            true,
		"POST /api/owner/dues/:id/pay":                                       true,
		"POST /api/owner/payments/orders/:order_id/verify":                   true,
		"POST /api/owner/dues/:id/token":                                     true,
		"POST /api/owner/payment-reports/:id/confirm":                        true,
		"POST /api/owner/payment-reports/:id/reject":                         true,
		"POST /api/owner/statements/transactions/:id/confirm":                true,
		"POST /api/owner/statements/transactions/:id/refund":                 true,
		"POST /api/owner/statements/transactions/:id/classify":               true,
		"DELETE /api/owner/bank-accounts/:id":                                true,
		"GET /api/owner/payments/unapplied-receipts/:id":                     true,
		"POST /api/owner/payments/unapplied-receipts/:id/credit":             true,
		"POST /api/owner/payments/unapplied-receipts/:id/refund":             true,
		"POST /api/owner/payments/unapplied-receipts/:id/refund/request-otp": true,
		"POST /api/owner/payments/:id/correct":                               true,
		"POST /api/owner/payments/:id/refund":                                true,
		"POST /api/owner/payments/:id/refund/requests":                       true,
		"GET /api/owner/payments/:id/refund/requests":                        true,
		"GET /api/owner/refund-requests/:id":                                 true,
		"POST /api/owner/refund-requests/:id/approve":                        true,
		"POST /api/owner/refund-requests/:id/reject":                         true,
		"GET /api/owner/payments/:id/refunds":                                true,
		"GET /api/owner/payments/:id/refunds/:refund_id/provider-status":     true,
		"POST /api/owner/payments/:id/refund/request-otp":                    true,
		"POST /api/owner/payments/:id/refunds/:refund_id/cancel":             true,
		"POST /api/owner/payments/:id/refunds/:refund_id/resolve-review":     true,
		"PATCH /api/owner/finance/budgets/:id":                               true,
		"POST /api/owner/finance/approvals/:id/:action":                      true,
		"GET /api/owner/leakage/:id":                                         true,
		"POST /api/owner/recommendations/:id/:action":                        true,
		"PUT /api/owner/managers/:id/capabilities":                           true,
		"POST /api/owner/managers/:id/deactivate":                            true,
		"POST /api/owner/managers/:id/reactivate":                            true,
		"POST /api/owner/managers/:id/reset-credentials":                     true,
		"POST /api/owner/managers/:id/repair":                                true,
		"POST /api/owner/managers/:id/mfa-bootstrap":                         true,
		"POST /api/owner/gamification/redemptions/:id/fulfil":                true,
		"GET /api/owner/tenants/:id/kyc":                                     true,
		"GET /api/owner/tenants/:id/kyc/photo":                               true,
		"POST /api/owner/tenants/:id/kyc/clear-duplicate":                    true,
		"POST /api/owner/tenants/:id/kyc/guardian-consent":                   true,
		"POST /api/owner/tenants/:id/kyc/guardian-consent/request-otp":       true,
		"POST /api/owner/tenants/:id/kyc/guardian-consent/approve":           true,
		"POST /api/owner/tenants/:id/kyc/guardian-consent/reject":            true,
		"GET /api/owner/kyc/:id/document":                                    true,
		"POST /api/owner/kyc/:id/approve":                                    true,
		"POST /api/owner/kyc/:id/reject":                                     true,
		"POST /api/owner/tenants/:id/departures":                             true,
		"POST /api/owner/departures/:id/inspect":                             true,
		"POST /api/owner/departures/:id/deductions":                          true,
		"POST /api/owner/departures/:id/settle":                              true,
		"POST /api/owner/departures/:id/disburse-cash":                       true,
		"POST /api/owner/payouts/payees/:id/verify":                          true,
		"POST /api/owner/payouts/payees/:id/verify-provider":                 true,
		"GET /api/owner/payouts/batches/:id":                                 true,
		"POST /api/owner/payouts/batches/:id/approve":                        true,
		"POST /api/owner/payouts/batches/:id/approve/request-otp":            true,
		"GET /api/owner/payouts/batches/:id/export":                          true,
		"POST /api/owner/payouts/batches/:id/dispatch":                       true,
		"GET /api/owner/settlements/:id":                                     true,
		"POST /api/owner/settlements/:id/resolve":                            true,
		"PUT /api/owner/staff/:id/status":                                    true,
		// Manager (9 covered)
		"POST /api/manager/finance/expenses/:id/void":              true,
		"POST /api/manager/finance/expenses/:id/payments":          true,
		"POST /api/manager/slot-invites/:id/revoke":                true,
		"POST /api/manager/inspections/items/:id/resolve":          true,
		"POST /api/manager/hazards/:id/resolve":                    true,
		"POST /api/manager/complaints/:id/resolve":                 true,
		"POST /api/manager/payments/:id/refund/requests":           true,
		"POST /api/manager/payments/:id/refunds/:refund_id/cancel": true,
		"GET /api/manager/payments/:id/refunds":                    true,
		// Tenant (9 covered)
		"GET /api/tenant/payments/:id/receipt":             true,
		"GET /api/tenant/dues/:id/qr":                      true,
		"GET /api/tenant/dues/:id/pay":                     true,
		"POST /api/tenant/dues/:id/pay":                    true,
		"POST /api/tenant/dues/:id/pay/verify":             true,
		"POST /api/tenant/payments/orders/:order_id/verify": true,
		"POST /api/tenant/dues/:id/reports":                true,
		"POST /api/tenant/rewards/:id/redeem":              true,
		"POST /api/tenant/inspections/items/:id/dispute":   true,
	}

	pending := map[string]bool{}

	seen := make(map[string]bool)
	for _, rt := range r.Routes() {
		if !strings.Contains(rt.Path, ":") {
			continue
		}
		if !strings.HasPrefix(rt.Path, "/api/owner/") &&
			!strings.HasPrefix(rt.Path, "/api/manager/") &&
			!strings.HasPrefix(rt.Path, "/api/tenant/") {
			continue
		}
		key := rt.Method + " " + rt.Path
		seen[key] = true
		if covered[key] && pending[key] {
			t.Fatalf("route %q is in both covered and pending maps", key)
		}
		if !covered[key] && !pending[key] {
			t.Fatalf("unclassified parameterized route %q — add it to covered (with TestIDORMatrix test) or pending", key)
		}
	}

	for key := range covered {
		if !seen[key] {
			t.Fatalf("stale covered route %q is no longer registered", key)
		}
	}
	for key := range pending {
		if !seen[key] {
			t.Fatalf("stale pending route %q is no longer registered", key)
		}
	}
}
