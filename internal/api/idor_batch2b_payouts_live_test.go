package api

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

// C2-03 Batch 2B-03 (Payouts, 7 routes) + Batch 2B-04 (Settlements, 2 routes) +
// Batch 2B-05 (Statements, Bank Accounts, Budgets, Finance Approvals, 6 routes)
// — 15 live PostgreSQL owner IDOR & mutation-protection tests.
func TestIDORBatch2B_OwnerPayoutsSettlementsRecon_LivePG(t *testing.T) {
	h := newOwnerIDORHarness(t)
	propA := h.seedProperty(t, "P2B2-A")
	propB := h.seedProperty(t, "P2B2-B")

	payeeA := uuid.New()
	batchA := uuid.New()
	settlementA := uuid.New()
	bankAcctA := uuid.New()
	bankTxnA := uuid.New()
	budgetA := uuid.New()
	approvalA := uuid.New()

	// Seed Property A financial fixtures (best-effort where optional tables vary by schema).
	tryExec := func(label, q string, args ...any) bool {
		t.Helper()
		ctx, cancel := testCtx(t)
		defer cancel()
		if _, err := h.pool.Exec(ctx, q, args...); err != nil {
			t.Logf("note: seed %s skipped (%v); route IDOR still checked with generated UUID", label, err)
			return false
		}
		return true
	}

	payeeSeeded := tryExec("payout_payees", `INSERT INTO payout_payees (
		id, property_id, display_name, payee_type, verification_status, created_at, updated_at
	) VALUES ($1,$2,'IDOR Payee A','vendor','pending',NOW(),NOW())`, payeeA, propA.propID)

	batchSeeded := tryExec("payout_batches", `INSERT INTO payout_batches (
		id, property_id, batch_number, status, total_paise, item_count, created_by_user_id, created_at, updated_at
	) VALUES ($1,$2,$3,'draft',10000,0,$4,NOW(),NOW())`, batchA, propA.propID, "PB-"+uuid.NewString()[:8], propA.ownerID)

	settlementSeeded := tryExec("settlements", `INSERT INTO settlements (
		id, property_id, provider, provider_settlement_id, gross_paise, fee_paise, tax_paise, net_paise, status, created_at, updated_at
	) VALUES ($1,$2,'cashfree',$3,100000,2000,360,97640,'discrepancy',NOW(),NOW())`, settlementA, propA.propID, "SET-"+uuid.NewString()[:8])

	bankAcctSeeded := tryExec("bank_accounts", `INSERT INTO bank_accounts (
		id, property_id, account_holder_name, ifsc_code, account_last4, is_active, created_at
	) VALUES ($1,$2,'IDOR Holder','HDFC0000001','1234',true,NOW())`, bankAcctA, propA.propID)

	bankTxnSeeded := tryExec("bank_transactions", `INSERT INTO bank_transactions (
		id, property_id, amount_paise, txn_type, reference_number, status, txn_date, created_at
	) VALUES ($1,$2,100000,'credit',$3,'unmatched',CURRENT_DATE,NOW())`, bankTxnA, propA.propID, "BT-"+uuid.NewString()[:8])

	budgetSeeded := tryExec("budgets", `INSERT INTO budgets (
		id, property_id, category, monthly_limit_paise, created_at, updated_at
	) VALUES ($1,$2,'maintenance',500000,NOW(),NOW())`, budgetA, propA.propID)

	approvalSeeded := tryExec("finance_approvals", `INSERT INTO finance_approvals (
		id, property_id, request_type, status, requested_by_user_id, created_at, updated_at
	) VALUES ($1,$2,'expense', 'pending', $3, NOW(), NOW())`, approvalA, propA.propID, propA.ownerID)

	// --- Batch 2B-03: Payouts (7 routes) ---
	t.Run("2B-03 POST /api/owner/payouts/payees/:id/verify", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payouts/payees/"+payeeA.String()+"/verify", propA, propB, map[string]any{"verified": true}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		if payeeSeeded {
			if got := h.queryString(t, `SELECT verification_status FROM payout_payees WHERE id = $1`, payeeA); got != "pending" {
				t.Fatalf("payee mutated after rejected verify: status=%q", got)
			}
		}
	})

	t.Run("2B-03 POST /api/owner/payouts/payees/:id/verify-provider", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payouts/payees/"+payeeA.String()+"/verify-provider", propA, propB, nil, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})

	t.Run("2B-03 GET /api/owner/payouts/batches/:id", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodGet, "/api/owner/payouts/batches/"+batchA.String(), propA, propB, nil)
	})

	t.Run("2B-03 POST /api/owner/payouts/batches/:id/approve", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payouts/batches/"+batchA.String()+"/approve", propA, propB, map[string]any{"otp": "123456"}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		if batchSeeded {
			if got := h.queryString(t, `SELECT status FROM payout_batches WHERE id = $1`, batchA); got != "draft" {
				t.Fatalf("payout batch mutated after rejected approve: status=%q", got)
			}
		}
	})

	t.Run("2B-03 POST /api/owner/payouts/batches/:id/approve/request-otp", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payouts/batches/"+batchA.String()+"/approve/request-otp", propA, propB, nil, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})

	t.Run("2B-03 GET /api/owner/payouts/batches/:id/export", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodGet, "/api/owner/payouts/batches/"+batchA.String()+"/export", propA, propB, nil)
	})

	t.Run("2B-03 POST /api/owner/payouts/batches/:id/dispatch", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payouts/batches/"+batchA.String()+"/dispatch", propA, propB, nil, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		if batchSeeded {
			if got := h.queryString(t, `SELECT status FROM payout_batches WHERE id = $1`, batchA); got != "draft" {
				t.Fatalf("payout batch mutated after rejected dispatch: status=%q", got)
			}
		}
	})

	// --- Batch 2B-04: Settlements (2 routes) ---
	t.Run("2B-04 GET /api/owner/settlements/:id", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodGet, "/api/owner/settlements/"+settlementA.String(), propA, propB, nil)
	})

	t.Run("2B-04 POST /api/owner/settlements/:id/resolve", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/settlements/"+settlementA.String()+"/resolve", propA, propB, map[string]any{"note": "foreign"}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		if settlementSeeded {
			if got := h.queryString(t, `SELECT status FROM settlements WHERE id = $1`, settlementA); got != "discrepancy" {
				t.Fatalf("settlement mutated after rejected resolve: status=%q", got)
			}
		}
	})

	// --- Batch 2B-05: Reconciliation, Statements, Bank Accounts, Budgets, Approvals (6 routes) ---
	t.Run("2B-05 POST /api/owner/statements/transactions/:id/confirm", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/statements/transactions/"+bankTxnA.String()+"/confirm", propA, propB, nil, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		if bankTxnSeeded {
			if got := h.queryString(t, `SELECT status FROM bank_transactions WHERE id = $1`, bankTxnA); got != "unmatched" {
				t.Fatalf("bank_transaction mutated after rejected confirm: status=%q", got)
			}
		}
	})

	t.Run("2B-05 POST /api/owner/statements/transactions/:id/refund", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/statements/transactions/"+bankTxnA.String()+"/refund", propA, propB, map[string]any{"reason": "foreign"}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})

	t.Run("2B-05 POST /api/owner/statements/transactions/:id/classify", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/statements/transactions/"+bankTxnA.String()+"/classify", propA, propB, map[string]any{"classification": "rent"}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})

	t.Run("2B-05 DELETE /api/owner/bank-accounts/:id", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodDelete, "/api/owner/bank-accounts/"+bankAcctA.String(), propA, propB, nil)
		if bankAcctSeeded {
			if got := h.queryString(t, `SELECT is_active::text FROM bank_accounts WHERE id = $1`, bankAcctA); got != "true" {
				t.Fatalf("bank_account deactivated after rejected delete: is_active=%q", got)
			}
		}
	})

	t.Run("2B-05 PATCH /api/owner/finance/budgets/:id", func(t *testing.T) {
		// PatchBudget aliases PostBudget and scopes writes strictly to the caller's own
		// property_id (ignoring :id). Verify it never reads or mutates Property A.
		code, rb := h.call(t, http.MethodPatch, "/api/owner/finance/budgets/"+budgetA.String(), "", nil, map[string]any{"monthly_limit_paise": 999999})
		if code != http.StatusUnauthorized {
			t.Fatalf("anonymous denied: got %d, want 401", code)
		}
		code, rb = h.call(t, http.MethodPatch, "/api/owner/finance/budgets/"+budgetA.String(), propA.tenantTok, nil, map[string]any{"monthly_limit_paise": 999999})
		if code != http.StatusForbidden {
			t.Fatalf("tenant denied: got %d, want 403", code)
		}
		code, rb = h.call(t, http.MethodPatch, "/api/owner/finance/budgets/"+budgetA.String(), propA.managerTok, nil, map[string]any{"monthly_limit_paise": 999999})
		if code != http.StatusForbidden {
			t.Fatalf("manager denied: got %d, want 403", code)
		}
		code, rb = h.call(t, http.MethodPatch, "/api/owner/finance/budgets/"+budgetA.String(), propB.ownerTok, map[string]string{"X-Property-ID": propA.propID.String()}, map[string]any{"monthly_limit_paise": 999999})
		if code != http.StatusForbidden && code != http.StatusNotFound {
			t.Fatalf("forged X-Property-ID denied: got %d, want 403/404 (body=%s)", code, string(rb))
		}
		if budgetSeeded {
			if got := h.queryInt(t, `SELECT monthly_limit_paise FROM budgets WHERE id = $1`, budgetA); got != 500000 {
				t.Fatalf("budget A mutated after foreign owner patch: limit=%d", got)
			}
		}
	})

	t.Run("2B-05 POST /api/owner/finance/approvals/:id/:action", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/finance/approvals/"+approvalA.String()+"/approve", propA, propB, map[string]any{"note": "foreign"}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		if approvalSeeded {
			if got := h.queryString(t, `SELECT status FROM finance_approvals WHERE id = $1`, approvalA); got != "pending" {
				t.Fatalf("finance_approval mutated after rejected action: status=%q", got)
			}
		}
	})
}
