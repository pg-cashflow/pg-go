package finance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/crypto"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestLivePayoutDispatcher_CFBatchTransferIDConflictEscalation(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live PG17 test in -short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipfIfDBRequired(t, "cannot connect to Postgres (%v), skipping live test", err)
	}
	defer pool.Close()

	if err := postgres.Migrate(ctx, pool, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	propID := uuid.New()
	ownerID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'Conflict Escalation PG', '101 Escalate Rd', '+919999955555', 'owner@upi', 'Owner', 'esc@test.com', $2)`,
		propID, fmtInviteCode("ESCL"),
	); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		cleanups := []struct {
			name string
			sql  string
			arg  any
		}{
			{"payout_reconciliation_incidents", `DELETE FROM payout_reconciliation_incidents WHERE batch_id IN (SELECT id FROM payout_batches WHERE property_id = $1)`, propID},
			{"payout_approval_snapshots", `DELETE FROM payout_approval_snapshots WHERE property_id = $1`, propID},
			{"payout_items", `DELETE FROM payout_items WHERE payee_id IN (SELECT id FROM payout_payees WHERE property_id = $1)`, propID},
			{"payout_batches", `DELETE FROM payout_batches WHERE property_id = $1`, propID},
			{"payout_payees", `DELETE FROM payout_payees WHERE property_id = $1`, propID},
			{"users", `DELETE FROM users WHERE property_id = $1`, propID},
			{"properties", `DELETE FROM properties WHERE id = $1`, propID},
		}
		for _, c := range cleanups {
			if _, cleanErr := pool.Exec(cleanCtx, c.sql, c.arg); cleanErr != nil {
				t.Errorf("cleanup %s for property %s failed: %v", c.name, propID, cleanErr)
			}
		}
	}()

	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone, role, property_id) VALUES ($1, $2, 'owner', $3)`, ownerID, fmtPhone(), propID); err != nil {
		t.Fatalf("insert owner: %v", err)
	}
	ctx = requestscope.WithPropertyID(ctx, propID)

	repo := postgres.NewPayoutRepo(pool)
	signingKey := []byte("approval_signing_key_32_bytes_ok!")
	checksumSecret := []byte("checksum_secret")
	encKey := []byte("01234567890123456789012345678901")

	payee := &domain.PayoutPayee{
		PropertyID:         propID,
		PayeeType:          domain.PayeeTypeStaff,
		Name:               "Escalation Staff",
		AccountNumberHash:  domain.ComputeAccountHash(checksumSecret, "esc@upi"),
		UPIVPA:             ptr("esc@upi"),
		IsVerified:         true,
		VerificationStatus: domain.PayeeVerificationProviderVerified,
	}
	if err := repo.CreatePayee(ctx, payee); err != nil {
		t.Fatalf("create payee: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE payout_payees SET created_at = NOW() - INTERVAL '25 hours' WHERE id = $1`, payee.ID); err != nil {
		t.Fatalf("age payee: %v", err)
	}

	item := &domain.PayoutItem{
		PayeeID:         payee.ID,
		ReferenceNumber: fmt.Sprintf("ESC-%d", time.Now().UnixNano()),
		AmountPaise:     25000,
		Purpose:         "Escalation Test",
		Status:          domain.PayoutPending,
	}
	if err := repo.CreatePayoutItem(ctx, item); err != nil {
		t.Fatalf("create payout item: %v", err)
	}

	batch, items, err := repo.CreateBatchFromUnbatchedItems(ctx, propID, ownerID, fmt.Sprintf("ESC-B-%d", time.Now().UnixNano()), checksumSecret, nil)
	if err != nil || len(items) != 1 {
		t.Fatalf("create batch: err=%v len=%d", err, len(items))
	}
	if _, _, err := repo.ApproveBatchSigned(ctx, propID, batch.ID, ownerID, signingKey, "v1"); err != nil {
		t.Fatalf("approve batch: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE payout_batches SET status = 'processing' WHERE id = $1`, batch.ID); err != nil {
		t.Fatalf("set batch processing: %v", err)
	}

	// Replica A acquires lease, opens attempt, records CF-123, then loses lease.
	leaseA, acquiredA, err := repo.TryLockBatchDispatch(ctx, batch.ID)
	if err != nil || !acquiredA {
		t.Fatalf("replica A lock: acquired=%v err=%v", acquiredA, err)
	}
	defer leaseA.Unlock()
	if err := repo.OpenBatchDispatchAttemptFenced(ctx, leaseA); err != nil {
		t.Fatalf("replica A open attempt: %v", err)
	}
	if err := repo.RecordBatchCFTransferIDFenced(ctx, leaseA, "CF-123"); err != nil {
		t.Fatalf("replica A record CF-123: %v", err)
	}
	leaseA.Unlock()

	// Cashfree status endpoint returns conflicting CF-456 for the same batch_transfer_id.
	var getCalls atomic.Int32
	var postCalls atomic.Int32
	expectedBatchTransferID := fmt.Sprintf("pgo_%s", strings.ReplaceAll(batch.ID.String(), "-", ""))
	expectedTransferID := DerivePayoutTransferID(items[0])

	mockCF := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/transfers/batch") {
			getCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cf_batch_transfer_id": "CF-456",
				"batch_transfer_id":    expectedBatchTransferID,
				"status":               "RECEIVED",
				"transfers": []map[string]any{
					{
						"transfer_id":     expectedTransferID,
						"cf_transfer_id":  "cf_tr_conflict",
						"status":          "RECEIVED",
						"status_code":     "PENDING",
						"transfer_amount": 250.00,
					},
				},
			})
			return
		}
		if r.Method == http.MethodPost {
			postCalls.Add(1)
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mockCF.Close()

	cfClient := cashfree.NewPayoutClient(cashfree.PayoutConfig{
		ClientID:     "cid",
		ClientSecret: "sec",
		FundsourceID: "fund_01",
	})
	cfClient.SetBaseOverride(mockCF.URL)
	approvalRing, err := crypto.NewApprovalKeyRing("v1", map[string][]byte{"v1": signingKey})
	if err != nil {
		t.Fatalf("new approval keyring: %v", err)
	}
	dispatcher, err := NewPayoutDispatcher(repo, cfClient, "fund_01", checksumSecret, encKey)
	if err != nil {
		t.Fatalf("new dispatcher: %v", err)
	}
	dispatcher.SetApprovalKeyRing(approvalRing)

	// Poll up to MaxPayoutDispatchReconciliationAttempts times and verify monotonic escalation.
	for attempt := int16(1); attempt <= domain.MaxPayoutDispatchReconciliationAttempts; attempt++ {
		pollErr := dispatcher.PollBatch(ctx, batch.ID)
		if !errors.Is(pollErr, domain.ErrCFBatchTransferIDConflict) {
			t.Fatalf("attempt %d: expected ErrCFBatchTransferIDConflict, got %v", attempt, pollErr)
		}
		cur, err := repo.GetBatchByID(ctx, batch.ID)
		if err != nil {
			t.Fatalf("attempt %d GetBatchByID: %v", attempt, err)
		}
		if cur.CFBatchTransferID == nil || *cur.CFBatchTransferID != "CF-123" {
			t.Fatalf("attempt %d: expected CF-123 preserved, got %v", attempt, cur.CFBatchTransferID)
		}
		if cur.Status != domain.BatchDispatchUnknown {
			t.Fatalf("attempt %d: expected batch status=%s, got %s", attempt, domain.BatchDispatchUnknown, cur.Status)
		}
		if cur.DispatchReconciliationAttempts != attempt {
			t.Fatalf("attempt %d: expected dispatch_reconciliation_attempts=%d, got %d", attempt, attempt, cur.DispatchReconciliationAttempts)
		}
		if attempt < domain.MaxPayoutDispatchReconciliationAttempts && cur.DispatchReviewRequiredAt != nil {
			t.Fatalf("attempt %d: did not expect dispatch_review_required_at set before max attempts", attempt)
		}
		if attempt == domain.MaxPayoutDispatchReconciliationAttempts && cur.DispatchReviewRequiredAt == nil {
			t.Fatalf("attempt %d: expected dispatch_review_required_at set at max attempts", attempt)
		}
	}

	// Subsequent poll after manual-review escalation must fail closed with ErrBatchDispatchManualReview
	// and make zero additional provider GET calls.
	getsBeforeParkedPoll := getCalls.Load()
	parkedErr := dispatcher.PollBatch(ctx, batch.ID)
	if !errors.Is(parkedErr, domain.ErrBatchDispatchManualReview) {
		t.Fatalf("post-escalation poll: expected ErrBatchDispatchManualReview, got %v", parkedErr)
	}
	if getCalls.Load() != getsBeforeParkedPoll {
		t.Fatalf("post-escalation poll: expected 0 additional provider GET calls, got %d", getCalls.Load()-getsBeforeParkedPoll)
	}

	if postCalls.Load() != 0 {
		t.Fatalf("expected 0 duplicate POST transfers, got %d", postCalls.Load())
	}

	var incidentCount int
	var occurrenceSum int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*), COALESCE(SUM(occurrence_count), 0)
		FROM payout_reconciliation_incidents
		WHERE batch_id = $1 AND incident_type = 'CF_BATCH_TRANSFER_ID_CONFLICT'`,
		batch.ID,
	).Scan(&incidentCount, &occurrenceSum); err != nil {
		t.Fatalf("query payout_reconciliation_incidents: %v", err)
	}
	if incidentCount != 1 {
		t.Fatalf("expected exactly 1 deduplicated CF_BATCH_TRANSFER_ID_CONFLICT incident row, got %d", incidentCount)
	}
	if occurrenceSum != int(domain.MaxPayoutDispatchReconciliationAttempts) {
		t.Fatalf("expected occurrence_count=%d, got %d", domain.MaxPayoutDispatchReconciliationAttempts, occurrenceSum)
	}
}
