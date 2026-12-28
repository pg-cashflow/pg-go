package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

type c1StubMirrorer struct {
	settlementCalls int
	cashCalls       int
}

func (m *c1StubMirrorer) MirrorDepartureSettlement(_ context.Context, _, _ uuid.UUID, _, _, _, _, _, _ int64, _ time.Time) error {
	m.settlementCalls++
	return nil
}

func (m *c1StubMirrorer) MirrorCashRefundDisbursed(_ context.Context, _, _ uuid.UUID, _ int64, _ time.Time) error {
	m.cashCalls++
	return nil
}

func TestC1_LivePG_FinanceAndPayoutTxRLS(t *testing.T) {
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect to Postgres (%v)", err))
	}
	defer pool.Close()

	var dbName, dbUser, pgVersion string
	if err := pool.QueryRow(ctx, `SELECT current_database(), current_user, version()`).Scan(&dbName, &dbUser, &pgVersion); err != nil {
		t.Fatalf("query target metadata: %v", err)
	}
	t.Logf("Target verified: db=%s user=%s version=%s", dbName, dbUser, pgVersion)
	if dbName != "pg_test" {
		t.Fatalf("unexpected database %q; expected pg_test", dbName)
	}
	if err := Migrate(ctx, pool, "../../migrations"); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	// Seed two isolated properties and an owner user.
	propA := uuid.New()
	propB := uuid.New()
	ownerID := uuid.New()
	managerID := uuid.New()
	suffix := uuid.New().String()[:8]

	ownerPhone := fmt.Sprintf("+91995%07d", time.Now().UnixNano()%10000000)
	mgrPhone := fmt.Sprintf("+91996%07d", time.Now().UnixNano()%10000000)
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, token_version)
		VALUES ($1, $2, 'owner', 1)`,
		ownerID, ownerPhone,
	); err != nil {
		t.Fatalf("insert owner user: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, token_version)
		VALUES ($1, $2, 'manager', 1)`,
		managerID, mgrPhone,
	); err != nil {
		t.Fatalf("insert manager user: %v", err)
	}

	for idx, pid := range []uuid.UUID{propA, propB} {
		code := fmt.Sprintf("C1%d%s", idx, suffix[:5])
		if _, err := pool.Exec(ctx, `
			INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
			VALUES ($1, $2, '1 Test Rd', '+919999900011', 'c1@upi', 'C1 Owner', $3, $4)`,
			pid, fmt.Sprintf("C1 PG %d", idx), fmt.Sprintf("c1-%d-%s@test.com", idx, suffix), code,
		); err != nil {
			t.Fatalf("insert property %d: %v", idx, err)
		}
	}

	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanCancel()
		for _, pid := range []uuid.UUID{propA, propB} {
			_, _ = pool.Exec(cleanCtx, `DELETE FROM resource_leases WHERE resource_type = 'payout_batch' AND resource_id IN (SELECT id::text FROM payout_batches WHERE property_id = $1)`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM ledger_outbox_events WHERE property_id = $1`, pid)
			if tx, err := pool.Begin(cleanCtx); err == nil {
				_, _ = tx.Exec(cleanCtx, `SET LOCAL app.ledger_maintenance = 'on'`)
				_, _ = tx.Exec(cleanCtx, `DELETE FROM financial_journal_entries WHERE property_id = $1`, pid)
				_ = tx.Commit(cleanCtx)
			}
			_, _ = pool.Exec(cleanCtx, `DELETE FROM payout_items WHERE payee_id IN (SELECT id FROM payout_payees WHERE property_id = $1)`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM payout_batches WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM payout_payees WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM tenant_departures WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM manager_reimbursements WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM manager_advances WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM expense_payments WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM approval_requests WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM expenses WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM capital_transactions WHERE property_id = $1`, pid)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, pid)
		}
		_, _ = pool.Exec(cleanCtx, `DELETE FROM users WHERE id IN ($1, $2)`, ownerID, managerID)
	}()

	ctxA := requestscope.WithPropertyID(ctx, propA)
	ctxB := requestscope.WithPropertyID(ctx, propB)
	now := time.Now().UTC().Truncate(time.Second)

	mirrorer := &c1StubMirrorer{}
	financeRepo := NewFinanceRepo(pool, NewScopedDB(pool))
	payoutRepo := NewPayoutRepo(pool, NewScopedDB(pool), mirrorer)
	maintPayoutRepo := NewPayoutRepo(pool).WithTxRole(DBRoleMaint)

	// ── 1. FinanceRepo under pgapp_app FORCE RLS ─────────────────────────────
	t.Run("FinanceRepo_InsertCapital_Expense_Payment_Void_Approval_Reimbursement", func(t *testing.T) {
		// 1a. InsertCapitalAtomic: backfill (no ctx property) succeeds under pgapp_app RLS.
		capID := uuid.New()
		capRec := &domain.CapitalTransaction{
			ID:             capID,
			PropertyID:     propA,
			OwnerUserID:    ownerID,
			Kind:           domain.CapitalAdditional,
			AmountPaise:    50000,
			Purpose:        "C1 seed capital",
			IdempotencyKey: "c1-cap-" + suffix,
			OccurredAt:     now,
		}
		capLines := []domain.JournalLine{
			{ID: uuid.New(), PropertyID: propA, AccountCode: domain.AcctCash, DebitPaise: 50000, SourceType: "capital", SourceID: capID, LineKind: "cash_in", OccurredAt: now},
			{ID: uuid.New(), PropertyID: propA, AccountCode: domain.AcctOwnerCapital, CreditPaise: 50000, SourceType: "capital", SourceID: capID, LineKind: "capital_in", OccurredAt: now},
		}
		if err := financeRepo.InsertCapitalAtomic(ctx, capRec, capLines); err != nil {
			t.Fatalf("InsertCapitalAtomic backfill under pgapp_app failed: %v", err)
		}
		// Mismatched ctx must fail closed before tx.
		if err := financeRepo.InsertCapitalAtomic(ctxB, capRec, nil); !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("InsertCapitalAtomic mismatch: got %v, want ErrPropertyScopeMismatch", err)
		}

		// 1b. InsertExpenseAtomic (approved) + RecordExpensePaymentAtomic + VoidExpenseAtomic.
		expID := uuid.New()
		exp := &domain.Expense{
			ID:             expID,
			PropertyID:     propA,
			CategoryCode:   "repairs",
			VendorName:     "C1 Vendor",
			Description:    "C1 Expense",
			AmountPaise:    10000,
			Status:         domain.ExpenseApproved,
			CreatedBy:      ownerID,
			CreatedByRole:  string(domain.RoleOwner),
			IdempotencyKey: "c1-exp-" + suffix,
			OccurredAt:     now,
		}
		expLines := []domain.JournalLine{
			{ID: uuid.New(), PropertyID: propA, AccountCode: domain.AcctOperatingExpense, DebitPaise: 10000, SourceType: "expense", SourceID: expID, LineKind: "expense_dr", OccurredAt: now},
			{ID: uuid.New(), PropertyID: propA, AccountCode: domain.AcctAccountsPayable, CreditPaise: 10000, SourceType: "expense", SourceID: expID, LineKind: "payable_cr", OccurredAt: now},
		}
		if err := financeRepo.InsertExpenseAtomic(ctxB, exp, expLines, nil); !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("InsertExpenseAtomic mismatch: got %v, want ErrPropertyScopeMismatch", err)
		}
		if err := financeRepo.InsertExpenseAtomic(ctxA, exp, expLines, nil); err != nil {
			t.Fatalf("InsertExpenseAtomic under pgapp_app failed: %v", err)
		}

		payID := uuid.New()
		advID := uuid.New()
		ep := &domain.ExpensePayment{
			ID:             payID,
			ExpenseID:      expID,
			PropertyID:     propA,
			AmountPaise:    10000,
			PayerRole:      domain.PayerOwner,
			PayerUserID:    ownerID,
			Method:         "cash",
			IdempotencyKey: "c1-ep-" + suffix,
			OccurredAt:     now,
		}
		epLines := []domain.JournalLine{
			{ID: uuid.New(), PropertyID: propA, AccountCode: domain.AcctAccountsPayable, DebitPaise: 10000, SourceType: "expense_payment", SourceID: payID, LineKind: "payable_dr", OccurredAt: now},
			{ID: uuid.New(), PropertyID: propA, AccountCode: domain.AcctCash, CreditPaise: 10000, SourceType: "expense_payment", SourceID: payID, LineKind: "cash_cr", OccurredAt: now},
		}
		if _, err := financeRepo.RecordExpensePaymentAtomic(ctxB, ep, epLines, nil); !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("RecordExpensePaymentAtomic mismatch: got %v, want ErrPropertyScopeMismatch", err)
		}
		updatedExp, err := financeRepo.RecordExpensePaymentAtomic(ctx, ep, epLines, nil)
		if err != nil {
			t.Fatalf("RecordExpensePaymentAtomic backfill under pgapp_app failed: %v", err)
		}
		if updatedExp.Status != domain.ExpensePaid {
			t.Fatalf("expected expense status paid, got %s", updatedExp.Status)
		}

		// Seed a manager advance row so InsertReimbursementAtomic has positive outstanding balance.
		if _, err := pool.Exec(ctx, `
			INSERT INTO manager_advances (id, property_id, manager_user_id, expense_payment_id, amount_paise, idempotency_key, occurred_at)
			VALUES ($1, $2, $3, $4, 10000, $5, $6)`,
			advID, propA, managerID, payID, "c1-adv-"+suffix, now,
		); err != nil {
			t.Fatalf("seed manager_advance: %v", err)
		}

		// 1c. InsertReimbursementAtomic under pgapp_app.
		rmID := uuid.New()
		rm := &domain.ManagerReimbursement{
			ID:             rmID,
			PropertyID:     propA,
			ManagerUserID:  managerID,
			AmountPaise:    4000,
			RecordedBy:     ownerID,
			IdempotencyKey: "c1-rm-" + suffix,
			OccurredAt:     now,
		}
		rmLines := []domain.JournalLine{
			{ID: uuid.New(), PropertyID: propA, AccountCode: domain.AcctManagerAdvancePayable, DebitPaise: 4000, SourceType: "reimbursement", SourceID: rmID, LineKind: "adv_dr", OccurredAt: now},
			{ID: uuid.New(), PropertyID: propA, AccountCode: domain.AcctCash, CreditPaise: 4000, SourceType: "reimbursement", SourceID: rmID, LineKind: "cash_cr", OccurredAt: now},
		}
		if err := financeRepo.InsertReimbursementAtomic(ctxB, rm, rmLines); !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("InsertReimbursementAtomic mismatch: got %v, want ErrPropertyScopeMismatch", err)
		}
		if err := financeRepo.InsertReimbursementAtomic(ctx, rm, rmLines); err != nil {
			t.Fatalf("InsertReimbursementAtomic backfill under pgapp_app failed: %v", err)
		}

		// 1d. VoidExpenseAtomic: cross-property ctxB must NOT see propA's expense (RLS -> ErrNotFound).
		pendingExpID := uuid.New()
		appID := uuid.New()
		pendingExp := &domain.Expense{
			ID:             pendingExpID,
			PropertyID:     propA,
			CategoryCode:   "repairs",
			VendorName:     "C1 Vendor 2",
			Description:    "C1 Pending",
			AmountPaise:    5000,
			Status:         domain.ExpensePendingApproval,
			CreatedBy:      ownerID,
			CreatedByRole:  string(domain.RoleOwner),
			IdempotencyKey: "c1-exp2-" + suffix,
			OccurredAt:     now,
		}
		approval := &domain.ApprovalRequest{
			ID:          appID,
			PropertyID:  propA,
			Kind:        "expense",
			SubjectID:   pendingExpID,
			RequestedBy: ownerID,
			AmountPaise: 5000,
			Status:      "pending",
			CreatedAt:   now,
		}
		if err := financeRepo.InsertExpenseAtomic(ctxA, pendingExp, nil, approval); err != nil {
			t.Fatalf("InsertExpenseAtomic (pending) failed: %v", err)
		}

		// DecideApprovalAtomic under pgapp_app.
		approvedStatus := domain.ExpenseApproved
		decidedAt := now
		approval.Status = "approved"
		approval.DecidedBy = &ownerID
		approval.DecidedAt = &decidedAt
		appLines := []domain.JournalLine{
			{ID: uuid.New(), PropertyID: propA, AccountCode: domain.AcctOperatingExpense, DebitPaise: 5000, SourceType: "expense", SourceID: pendingExpID, LineKind: "expense_dr", OccurredAt: now},
			{ID: uuid.New(), PropertyID: propA, AccountCode: domain.AcctAccountsPayable, CreditPaise: 5000, SourceType: "expense", SourceID: pendingExpID, LineKind: "payable_cr", OccurredAt: now},
		}
		if err := financeRepo.DecideApprovalAtomic(ctxB, approval, &approvedStatus, appLines); !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("DecideApprovalAtomic mismatch: got %v, want ErrPropertyScopeMismatch", err)
		}
		if err := financeRepo.DecideApprovalAtomic(ctxA, approval, &approvedStatus, appLines); err != nil {
			t.Fatalf("DecideApprovalAtomic under pgapp_app failed: %v", err)
		}

		// VoidExpenseAtomic: cross-property ctxB -> ErrNotFound; missing ctx -> ErrPropertyScopeMissing; ctxA -> succeeds.
		voidRec := domain.ExpenseVoid{
			VoidedBy:  ownerID,
			ActorRole: string(domain.RoleOwner),
			Reason:    "C1 void test",
			VoidedAt:  now,
		}
		if err := financeRepo.VoidExpenseAtomic(ctx, pendingExpID, domain.ExpenseApproved, nil, voidRec); !errors.Is(err, ErrPropertyScopeMissing) {
			t.Fatalf("VoidExpenseAtomic missing scope: got %v, want ErrPropertyScopeMissing", err)
		}
		if err := financeRepo.VoidExpenseAtomic(ctxB, pendingExpID, domain.ExpenseApproved, nil, voidRec); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("VoidExpenseAtomic cross-property: got %v, want ErrNotFound", err)
		}
		voidLines := []domain.JournalLine{
			{ID: uuid.New(), PropertyID: propA, AccountCode: domain.AcctAccountsPayable, DebitPaise: 5000, SourceType: "expense_void", SourceID: pendingExpID, LineKind: "void_payable_dr", OccurredAt: now},
			{ID: uuid.New(), PropertyID: propA, AccountCode: domain.AcctOperatingExpense, CreditPaise: 5000, SourceType: "expense_void", SourceID: pendingExpID, LineKind: "void_expense_cr", OccurredAt: now},
		}
		if err := financeRepo.VoidExpenseAtomic(ctxA, pendingExpID, domain.ExpenseApproved, voidLines, voidRec); err != nil {
			t.Fatalf("VoidExpenseAtomic under pgapp_app failed: %v", err)
		}
	})

	// ── 2. PayoutRepo & TryLockBatchDispatch under pgapp_app & pgapp_maint ───
	// Seed verified payee + pending payout item in propA.
	payeeID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO payout_payees (id, property_id, payee_type, name, phone, account_number_encrypted, account_number_last4, account_number_hash, ifsc, is_verified, verification_status, created_at, verified_at)
		VALUES ($1, $2, 'vendor', 'C1 Payee', '+919999900022', 'enc-c1-1234', '9012', $3, 'HDFC0000123', TRUE, 'provider_verified', NOW() - INTERVAL '48 hours', NOW() - INTERVAL '48 hours')`,
		payeeID, propA, "hash-c1-"+suffix,
	); err != nil {
		t.Fatalf("insert payout_payee: %v", err)
	}
	itemID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO payout_items (id, payee_id, reference_number, amount_paise, purpose, status)
		VALUES ($1, $2, $3, 25000, 'vendor_payment', 'pending')`,
		itemID, payeeID, "C1REF-"+suffix,
	); err != nil {
		t.Fatalf("insert payout_item: %v", err)
	}

	var batchID uuid.UUID
	t.Run("PayoutRepo_List_CreateBatch_InitiateTransfer_Reconcile", func(t *testing.T) {
		// ListUnbatchedPendingPayoutItemsPaginated: backfill succeeds for propA, 0 for propB.
		itemsA, totalA, err := payoutRepo.ListUnbatchedPendingPayoutItemsPaginated(ctx, propA, 10, nil, nil)
		if err != nil {
			t.Fatalf("ListUnbatchedPendingPayoutItemsPaginated propA: %v", err)
		}
		if totalA != 1 || len(itemsA) != 1 || itemsA[0].ID != itemID {
			t.Fatalf("propA unbatched items: got total=%d len=%d, want 1", totalA, len(itemsA))
		}
		itemsB, totalB, err := payoutRepo.ListUnbatchedPendingPayoutItemsPaginated(ctx, propB, 10, nil, nil)
		if err != nil {
			t.Fatalf("ListUnbatchedPendingPayoutItemsPaginated propB: %v", err)
		}
		if totalB != 0 || len(itemsB) != 0 {
			t.Fatalf("propB should see 0 items, got total=%d len=%d", totalB, len(itemsB))
		}

		// CreateBatchFromUnbatchedItems under pgapp_app.
		batch, items, err := payoutRepo.CreateBatchFromUnbatchedItems(ctx, propA, ownerID, "C1-BATCH-"+suffix, []byte("test-secret-key"), nil)
		if err != nil {
			t.Fatalf("CreateBatchFromUnbatchedItems under pgapp_app failed: %v", err)
		}
		if len(items) != 1 || batch.ID == uuid.Nil {
			t.Fatalf("unexpected batch=%v items=%d", batch, len(items))
		}
		batchID = batch.ID

		// Move batch to 'approved' for InitiateBatchTransferTx.
		if _, err := pool.Exec(ctx, `UPDATE payout_batches SET status = 'approved' WHERE id = $1`, batchID); err != nil {
			t.Fatalf("approve batch: %v", err)
		}

		// InitiateBatchTransferTx: cross-property ctxB -> ErrNotFound (RLS blocks!).
		if _, _, err := payoutRepo.InitiateBatchTransferTx(ctxB, batchID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("InitiateBatchTransferTx cross-property: got %v, want ErrNotFound", err)
		}
		// InitiateBatchTransferTx: owning ctxA -> succeeds under pgapp_app!
		updBatch, updItems, err := payoutRepo.InitiateBatchTransferTx(ctxA, batchID)
		if err != nil {
			t.Fatalf("InitiateBatchTransferTx under pgapp_app failed: %v", err)
		}
		if updBatch.Status != domain.BatchProcessing || len(updItems) != 1 {
			t.Fatalf("unexpected batch status=%s items=%d", updBatch.Status, len(updItems))
		}

		// ReconcilePayoutItemWithOutbox under pgapp_app (with backfill).
		utr := "UTR-C1-" + suffix
		cfID := "CF-C1-" + suffix
		if err := payoutRepo.ReconcilePayoutItemWithOutbox(ctx, propA, itemID, 25000, domain.PayoutSucceeded, &cfID, &utr, &now, nil); err != nil {
			t.Fatalf("ReconcilePayoutItemWithOutbox under pgapp_app failed: %v", err)
		}

		// Exercise DBRoleMaint write paths (InitiateBatchTransferTx + ReconcilePayoutItemWithOutbox)
		// on a fresh approved batch & pending item so no-op transitions are not triggered.
		maintBatchID := uuid.New()
		maintItemID := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO payout_batches (id, property_id, batch_number, format_type, status, total_amount_paise, item_count, created_by)
			VALUES ($1, $2, $3, 'cashfree_bulk', 'approved', 15000, 1, $4)`,
			maintBatchID, propA, "C1-MBATCH-"+suffix, ownerID,
		); err != nil {
			t.Fatalf("seed maint batch: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO payout_items (id, batch_id, payee_id, reference_number, amount_paise, purpose, status)
			VALUES ($1, $2, $3, $4, 15000, 'vendor_payment', 'pending')`,
			maintItemID, maintBatchID, payeeID, "C1MREF-"+suffix,
		); err != nil {
			t.Fatalf("seed maint item: %v", err)
		}
		mBatch, mItems, err := maintPayoutRepo.InitiateBatchTransferTx(ctx, maintBatchID)
		if err != nil {
			t.Fatalf("InitiateBatchTransferTx under DBRoleMaint failed: %v", err)
		}
		if mBatch.Status != domain.BatchProcessing || len(mItems) != 1 {
			t.Fatalf("maint InitiateBatchTransferTx: status=%s items=%d", mBatch.Status, len(mItems))
		}
		mUTR := "UTR-C1M-" + suffix
		mCFID := "CF-C1M-" + suffix
		if err := maintPayoutRepo.ReconcilePayoutItemWithOutbox(ctx, propA, maintItemID, 15000, domain.PayoutSucceeded, &mCFID, &mUTR, &now, nil); err != nil {
			t.Fatalf("ReconcilePayoutItemWithOutbox under DBRoleMaint failed: %v", err)
		}
		var mItemStatus, mBatchStatus string
		if err := pool.QueryRow(ctx, `SELECT status FROM payout_items WHERE id = $1`, maintItemID).Scan(&mItemStatus); err != nil {
			t.Fatalf("verify maint item status: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT status FROM payout_batches WHERE id = $1`, maintBatchID).Scan(&mBatchStatus); err != nil {
			t.Fatalf("verify maint batch status: %v", err)
		}
		if mItemStatus != string(domain.PayoutSucceeded) || mBatchStatus != string(domain.BatchCompleted) {
			t.Fatalf("maint reconcile state mismatch: item=%s batch=%s, want succeeded/completed", mItemStatus, mBatchStatus)
		}
	})

	// ── 3. TryLockBatchDispatch: fence, heartbeat, unlock, cross-property, concurrency ──
	t.Run("TryLockBatchDispatch_RLS_Heartbeat_Unlock_Concurrency", func(t *testing.T) {
		if batchID == uuid.Nil {
			t.Fatal("batchID not initialized")
		}
		appDispRepo := NewPayoutRepo(pool, NewScopedDB(pool))
		appDispRepo.SetDispatchLeaseTimings(2*time.Second, 150*time.Millisecond)

		// 3a. Cross-property acquisition (ctxB) fails with ErrNotFound under RLS AND releases lease.
		if _, _, err := appDispRepo.TryLockBatchDispatch(ctxB, batchID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("cross-property TryLockBatchDispatch: got %v, want ErrNotFound", err)
		}

		// 3b. Correct-property acquisition (ctxA) succeeds under pgapp_app.
		lease, acquired, err := appDispRepo.TryLockBatchDispatch(ctxA, batchID)
		if err != nil || !acquired || lease == nil {
			t.Fatalf("TryLockBatchDispatch ctxA: lease=%v acquired=%v err=%v", lease, acquired, err)
		}
		if lease.Generation < 1 {
			t.Fatalf("expected generation >= 1, got %d", lease.Generation)
		}

		// 3c. Concurrent dispatch attempt while held:
		// - Same-property caller sees acquired == false.
		// - Cross-property caller still gets ErrNotFound (no lease-contention leak across properties!).
		_, secondAcquired, secondErr := appDispRepo.TryLockBatchDispatch(ctxA, batchID)
		if secondErr != nil || secondAcquired {
			t.Fatalf("concurrent TryLockBatchDispatch: acquired=%v err=%v, want false/nil", secondAcquired, secondErr)
		}
		if _, _, crossHeldErr := appDispRepo.TryLockBatchDispatch(ctxB, batchID); !errors.Is(crossHeldErr, domain.ErrNotFound) {
			t.Fatalf("cross-property TryLockBatchDispatch while held: got %v, want ErrNotFound", crossHeldErr)
		}

		// 3d. Heartbeat ownership check stays alive across >2 ticks under pgapp_app RLS.
		time.Sleep(400 * time.Millisecond)
		if lease.Ctx.Err() != nil {
			t.Fatalf("lease context cancelled unexpectedly during valid heartbeat: %v", lease.Ctx.Err())
		}

		// 3e. Token-matched unlock() clears dispatch_lease_token = NULL under pgapp_app RLS.
		lease.Unlock()
		var tokenAfterUnlock *uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT dispatch_lease_token FROM payout_batches WHERE id = $1`, batchID).Scan(&tokenAfterUnlock); err != nil {
			t.Fatalf("query dispatch_lease_token after unlock: %v", err)
		}
		if tokenAfterUnlock != nil {
			t.Fatalf("expected dispatch_lease_token = NULL after unlock, got %v", *tokenAfterUnlock)
		}

		// 3f. Stale-token heartbeat cancellation & stale-token unlock rejection.
		lease2, acquired2, err := appDispRepo.TryLockBatchDispatch(ctxA, batchID)
		if err != nil || !acquired2 {
			t.Fatalf("second TryLockBatchDispatch: acquired=%v err=%v", acquired2, err)
		}
		newOwnerToken := uuid.New()
		if _, err := pool.Exec(ctx, `
			UPDATE payout_batches
			SET dispatch_fence_generation = dispatch_fence_generation + 1,
			    dispatch_lease_token = $2
			WHERE id = $1`, batchID, newOwnerToken,
		); err != nil {
			t.Fatalf("simulate takeover: %v", err)
		}
		// Wait for heartbeat to detect ownership loss and cancel lease2.Ctx.
		select {
		case <-lease2.Ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("expected heartbeat to cancel lease2.Ctx after takeover")
		}
		// Calling stale lease2.Unlock() must NOT clear newOwnerToken!
		lease2.Unlock()
		var tokenAfterStaleUnlock *uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT dispatch_lease_token FROM payout_batches WHERE id = $1`, batchID).Scan(&tokenAfterStaleUnlock); err != nil {
			t.Fatalf("query dispatch_lease_token after stale unlock: %v", err)
		}
		if tokenAfterStaleUnlock == nil || *tokenAfterStaleUnlock != newOwnerToken {
			t.Fatalf("stale unlock clobbered newer token: got %v, want %v", tokenAfterStaleUnlock, newOwnerToken)
		}

		// 3g. Parent context cancellation propagates to lease.Ctx and Unlock cleans up cleanly.
		parentCtx, parentCancel := context.WithCancel(ctxA)
		leaseCancelTest, acqCancel, errCancel := appDispRepo.TryLockBatchDispatch(parentCtx, batchID)
		if errCancel != nil || !acqCancel || leaseCancelTest == nil {
			t.Fatalf("cancel test TryLockBatchDispatch: acq=%v err=%v", acqCancel, errCancel)
		}
		parentCancel()
		select {
		case <-leaseCancelTest.Ctx.Done():
		case <-time.After(1 * time.Second):
			t.Fatal("expected parent context cancellation to cancel lease.Ctx")
		}
		leaseCancelTest.Unlock()
		var tokenAfterCancel *uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT dispatch_lease_token FROM payout_batches WHERE id = $1`, batchID).Scan(&tokenAfterCancel); err != nil {
			t.Fatalf("query dispatch_lease_token after cancel unlock: %v", err)
		}
		if tokenAfterCancel != nil {
			t.Fatalf("expected dispatch_lease_token = NULL after cancel unlock, got %v", *tokenAfterCancel)
		}

		// 3h. DBRoleMaint acquisition, heartbeat, and unlock succeed without requestscope.
		maintDispRepo := maintPayoutRepo
		maintDispRepo.SetDispatchLeaseTimings(2*time.Second, 150*time.Millisecond)
		mLease, mAcq, mErr := maintDispRepo.TryLockBatchDispatch(ctx, batchID)
		if mErr != nil || !mAcq || mLease == nil {
			t.Fatalf("maint TryLockBatchDispatch: lease=%v acq=%v err=%v", mLease, mAcq, mErr)
		}
		time.Sleep(250 * time.Millisecond)
		if mLease.Ctx.Err() != nil {
			t.Fatalf("maint lease cancelled unexpectedly: %v", mLease.Ctx.Err())
		}
		mLease.Unlock()
		var tokenAfterMaint *uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT dispatch_lease_token FROM payout_batches WHERE id = $1`, batchID).Scan(&tokenAfterMaint); err != nil {
			t.Fatalf("query dispatch_lease_token after maint unlock: %v", err)
		}
		if tokenAfterMaint != nil {
			t.Fatalf("expected dispatch_lease_token = NULL after maint unlock, got %v", *tokenAfterMaint)
		}
	})

	// ── 4. DisburseDepartureCashUnderLock under pgapp_app RLS ────────────────
	t.Run("PayoutRepo_DisburseDepartureCashUnderLock_RLS", func(t *testing.T) {
		tenantID := uuid.New()
		phone := fmt.Sprintf("+91%010d", time.Now().UnixNano()%10000000000)
		if _, err := pool.Exec(ctx, `
			INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status)
			VALUES ($1, $2, 'C1 Tenant', $3, 1000000, 1, 'active')`,
			tenantID, propA, phone,
		); err != nil {
			t.Fatalf("insert tenant: %v", err)
		}
		depID := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO tenant_departures (
				id, tenant_id, property_id, notice_given_at, planned_vacate_date,
				deposit_amount_paise, net_refund_paise, status, settlement_mode
			) VALUES ($1, $2, $3, $4, $5, 100000, 80000, 'approved', 'offline_cash')`,
			depID, tenantID, propA, now, now.Format("2006-01-02"),
		); err != nil {
			t.Fatalf("insert tenant_departure: %v", err)
		}

		// Cross-property ctxB must fail closed before tx.
		_, err := payoutRepo.DisburseDepartureCashUnderLock(ctxB, DisburseCashParams{
			DepartureID: depID,
			PropertyID:  propA,
			DisbursedBy: ownerID,
			ReceiptRef:  "CASH-C1-1",
		})
		if !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("DisburseDepartureCashUnderLock mismatch: got %v, want ErrPropertyScopeMismatch", err)
		}

		// Owning ctxA succeeds under pgapp_app RLS and enqueues ledger_outbox.
		dep, err := payoutRepo.DisburseDepartureCashUnderLock(ctxA, DisburseCashParams{
			DepartureID: depID,
			PropertyID:  propA,
			DisbursedBy: ownerID,
			ReceiptRef:  "CASH-C1-1",
		})
		if err != nil {
			t.Fatalf("DisburseDepartureCashUnderLock under pgapp_app failed: %v", err)
		}
		if dep.Status != domain.DepartureRefunded {
			t.Fatalf("expected status refunded, got %s", dep.Status)
		}

		// Verify post-commit mirrorer ran AND ledger_outbox_events.processed_at was updated under pgapp_app FORCE RLS!
		if mirrorer.cashCalls != 1 {
			t.Fatalf("expected 1 post-commit cash mirror call, got %d", mirrorer.cashCalls)
		}
		var processedCount int
		if err := WithinTx(ctxA, pool, func(tx pgx.Tx) error {
			return tx.QueryRow(ctxA, `SELECT COUNT(*) FROM ledger_outbox_events WHERE property_id = $1 AND source_id = $2 AND processed_at IS NOT NULL`, propA, depID).Scan(&processedCount)
		}); err != nil {
			t.Fatalf("verify ledger_outbox_events processed_at: %v", err)
		}
		if processedCount != 1 {
			t.Fatalf("expected 1 processed ledger_outbox_events row under pgapp_app RLS, got %d", processedCount)
		}
	})
}
