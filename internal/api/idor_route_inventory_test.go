package api

import (
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestIDORRouteInventory_NoUnclassifiedParameterizedRoutes enforces an explicit
// classification for every parameterized /api/owner, /api/manager, and /api/tenant route:
//   - in_memory_seeded: verified with seeded foreign objects, attacker's own property
//     context, exact 403/404 assertions, state checks, and positive controls.
//   - postgres_live_verified: backed by concrete *postgres.*Repo types and verified
//     against live PostgreSQL 17 integration suites (62 owner, 7 manager, 2 tenant).
func TestIDORRouteInventory_NoUnclassifiedParameterizedRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := NewRouter(Deps{JWTSecret: "idor-inventory-test-secret-32-bytes"})

	inMemorySeeded := map[string]bool{
		// Owner (18 seeded)
		"POST /api/owner/properties/:id/switch":         true,
		"PATCH /api/owner/properties/:id/payment-mode":  true,
		"PATCH /api/owner/tenants/:id":                  true,
		"POST /api/owner/tenants/:id/notice":            true,
		"POST /api/owner/tenants/:id/vacate":            true,
		"POST /api/owner/tenants/:id/attach-phone":      true,
		"POST /api/owner/tenants/:id/prorate":           true,
		"GET /api/owner/tenants/:id/id-photo":           true,
		"POST /api/owner/dues/:id/waive":                true,
		"POST /api/owner/dues/:id/match":                true,
		"POST /api/owner/dues/:id/mark-cash-paid":       true,
		"GET /api/owner/dues/:id/qr":                    true,
		"GET /api/owner/dues/:id/pay":                   true,
		"POST /api/owner/dues/:id/pay":                  true,
		"POST /api/owner/finance/expenses/:id/void":     true,
		"POST /api/owner/finance/expenses/:id/payments": true,
		"GET /api/owner/kyc/:id/document":               true,
		"POST /api/owner/kyc/:id/approve":               true,
		// Manager (2 seeded)
		"POST /api/manager/finance/expenses/:id/void":     true,
		"POST /api/manager/finance/expenses/:id/payments": true,
		// Tenant (7 seeded)
		"GET /api/tenant/payments/:id/receipt":              true,
		"GET /api/tenant/dues/:id/qr":                       true,
		"GET /api/tenant/dues/:id/pay":                      true,
		"POST /api/tenant/dues/:id/pay":                     true,
		"POST /api/tenant/dues/:id/pay/verify":              true,
		"POST /api/tenant/payments/orders/:order_id/verify": true,
		"POST /api/tenant/dues/:id/reports":                 true,
	}

	// postgresLiveVerified tracks routes backed by live PostgreSQL 17 integration
	// IDOR tests in idor_batch1_manager_live_test.go (7 manager),
	// idor_batch2a_tenant_live_test.go (2 tenant),
	// idor_batch2b_payments_live_test.go (20 owner),
	// idor_batch2b_payouts_live_test.go (15 owner),
	// idor_batch3a_kyc_departures_live_test.go (13 owner), and
	// idor_batch3c_ops_live_test.go (14 owner).
	postgresLiveVerified := map[string]bool{
		// Owner (62 live PostgreSQL integration verified)
		"POST /api/owner/slot-invites/:id/revoke":                            true,
		"POST /api/owner/waitlist/:room_id/offer":                            true,
		"POST /api/owner/join-requests/:id/activate":                         true,
		"POST /api/owner/join-requests/:id/reject":                           true,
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
		// Manager (7 live PostgreSQL integration verified)
		"POST /api/manager/slot-invites/:id/revoke":                true,
		"POST /api/manager/inspections/items/:id/resolve":          true,
		"POST /api/manager/hazards/:id/resolve":                    true,
		"POST /api/manager/complaints/:id/resolve":                 true,
		"POST /api/manager/payments/:id/refund/requests":           true,
		"POST /api/manager/payments/:id/refunds/:refund_id/cancel": true,
		"GET /api/manager/payments/:id/refunds":                    true,
		// Tenant (2 live PostgreSQL integration verified)
		"POST /api/tenant/rewards/:id/redeem":            true,
		"POST /api/tenant/inspections/items/:id/dispute": true,
	}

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
		if inMemorySeeded[key] && postgresLiveVerified[key] {
			t.Fatalf("route %q is in both in_memory_seeded and postgres_live_verified", key)
		}
		if !inMemorySeeded[key] && !postgresLiveVerified[key] {
			t.Fatalf("unclassified parameterized route %q", key)
		}
	}

	for key := range inMemorySeeded {
		if !seen[key] {
			t.Fatalf("stale in_memory_seeded route %q is no longer registered", key)
		}
	}
	for key := range postgresLiveVerified {
		if !seen[key] {
			t.Fatalf("stale postgres_live_verified route %q is no longer registered", key)
		}
	}
}
