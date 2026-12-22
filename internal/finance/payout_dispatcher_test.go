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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/crypto"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestLivePayoutDispatcher(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live test in -short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipfIfDBRequired(t, "cannot connect to Postgres (%v), skipping live test", err)
	}
	defer pool.Close()

	_ = postgres.Migrate(ctx, pool, filepath.Join("..", "..", "migrations"))

	propID := uuid.New()
	inviteCode := fmtInviteCode("DISP")
	_, err = pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'Dispatcher Test PG', '456 Test St', '+919999966666', 'owner@upi', 'Owner', 'owner@test.com', $2)`,
		propID, inviteCode,
	)
	if err != nil {
		t.Fatalf("insert property: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM properties WHERE id = $1`, propID)
	}()

	ownerID := uuid.New()
	ownerPhone := fmtPhone()
	_, err = pool.Exec(ctx, `INSERT INTO users (id, phone, role, property_id) VALUES ($1, $2, 'owner', $3)`, ownerID, ownerPhone, propID)
	if err != nil {
		t.Fatalf("insert owner: %v", err)
	}

	payoutRepo := postgres.NewPayoutRepo(pool)

	encKey := []byte("01234567890123456789012345678901")
	accountHashKey := []byte("test-payout-account-hash-key-32b")
	encAccount, err := crypto.Encrypt(encKey, []byte("111222333444"))
	if err != nil {
		t.Fatalf("encrypt account: %v", err)
	}

	// Create Payee 1 (Bank) and Payee 2 (UPI)
	payee1 := &domain.PayoutPayee{
		PropertyID:             propID,
		PayeeType:              domain.PayeeTypeVendor,
		Name:                   "Vendor One",
		AccountNumberEncrypted: encAccount,
		AccountNumberHash:      domain.ComputeAccountHash(accountHashKey, "111222333444"),
		IFSC:                   ptr("HDFC0001234"),
		IsVerified:             true,
		VerificationStatus:     domain.PayeeVerificationProviderVerified,
	}
	if err := payoutRepo.CreatePayee(ctx, payee1); err != nil {
		t.Fatalf("create payee 1: %v", err)
	}

	payee2 := &domain.PayoutPayee{
		PropertyID:         propID,
		PayeeType:          domain.PayeeTypeStaff,
		Name:               "Staff Two",
		AccountNumberHash:  domain.ComputeAccountHash(accountHashKey, "staff@upi"),
		UPIVPA:             ptr("staff@upi"),
		IsVerified:         true,
		VerificationStatus: domain.PayeeVerificationProviderVerified,
	}
	if err := payoutRepo.CreatePayee(ctx, payee2); err != nil {
		t.Fatalf("create payee 2: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE payout_payees SET created_at = NOW() - INTERVAL '25 hours' WHERE id IN ($1, $2)`, payee1.ID, payee2.ID); err != nil {
		t.Fatalf("age payees: %v", err)
	}

	// Create 2 unbatched items
	item1 := &domain.PayoutItem{
		PayeeID:         payee1.ID,
		ReferenceNumber: "REF-001",
		AmountPaise:     500000, // Rs 5000.00
		Purpose:         "Vendor Bill",
		Status:          domain.PayoutPending,
	}
	if err := payoutRepo.CreatePayoutItem(ctx, item1); err != nil {
		t.Fatalf("create item 1: %v", err)
	}

	item2 := &domain.PayoutItem{
		PayeeID:         payee2.ID,
		ReferenceNumber: "REF-002",
		AmountPaise:     250000, // Rs 2500.00
		Purpose:         "Staff Salary",
		Status:          domain.PayoutPending,
	}
	if err := payoutRepo.CreatePayoutItem(ctx, item2); err != nil {
		t.Fatalf("create item 2: %v", err)
	}

	// Create and approve batch
	signingKey := []byte("secret-key-that-is-at-least-32-bytes-long-for-hmac")
	approvalKeys := map[string][]byte{"v1": signingKey}
	batchNum := fmt.Sprintf("BATCH-DISP-%s", uuid.New().String()[:8])
	batch, _, err := payoutRepo.CreateBatchFromUnbatchedItems(ctx, propID, ownerID, batchNum, []byte("secret"), nil)
	if err != nil {
		t.Fatalf("create batch: %v", err)
	}
	batch, _, err = payoutRepo.ApproveBatchSigned(ctx, propID, batch.ID, ownerID, signingKey, "v1")
	if err != nil {
		t.Fatalf("approve batch: %v", err)
	}

	// Transitions to processing
	batch, _, err = payoutRepo.InitiateBatchTransferTx(ctx, batch.ID)
	if err != nil {
		t.Fatalf("initiate batch transfer: %v", err)
	}

	newProcessingBatch := func(t *testing.T, prefix string) *domain.PayoutBatch {
		t.Helper()
		it := &domain.PayoutItem{
			PayeeID: payee1.ID, ReferenceNumber: prefix + "-" + uuid.NewString()[:8],
			AmountPaise: 10000, Purpose: "Dispatch reconciliation test", Status: domain.PayoutPending,
		}
		if err := payoutRepo.CreatePayoutItem(ctx, it); err != nil {
			t.Fatalf("create %s item: %v", prefix, err)
		}
		b, _, err := payoutRepo.CreateBatchFromUnbatchedItems(ctx, propID, ownerID, prefix+"-"+uuid.NewString()[:8], []byte("secret"), nil)
		if err != nil {
			t.Fatalf("create %s batch: %v", prefix, err)
		}
		if _, _, err := payoutRepo.ApproveBatchSigned(ctx, propID, b.ID, ownerID, signingKey, "v1"); err != nil {
			t.Fatalf("approve %s batch: %v", prefix, err)
		}
		b, _, err = payoutRepo.InitiateBatchTransferTx(ctx, b.ID)
		if err != nil {
			t.Fatalf("initiate %s batch: %v", prefix, err)
		}
		return b
	}

	t.Run("DispatchBatch_Success", func(t *testing.T) {
		var receivedTransfers []cashfree.BatchTransferEntry
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/beneficiary" {
				var req cashfree.CreateBeneficiaryRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				_ = json.NewEncoder(w).Encode(cashfree.BeneficiaryResponse{
					BeneficiaryID: req.BeneficiaryID,
					Status:        "VERIFIED",
					Instrument:    req.BeneficiaryInstrument,
				})
				return
			}
			if r.URL.Path == "/transfers/batch" {
				if r.Method == http.MethodGet {
					http.NotFound(w, r)
					return
				}
				var req cashfree.BatchTransferRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				receivedTransfers = req.Transfers
				_ = json.NewEncoder(w).Encode(cashfree.BatchTransferResponse{
					BatchTransferID:   req.BatchTransferID,
					CFBatchTransferID: "cf_mock_batch_123",
					Status:            "RECEIVED",
				})
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		client := cashfree.NewPayoutClient(cashfree.PayoutConfig{
			ClientID:     "cid",
			ClientSecret: "csec",
			FundsourceID: "fund_01",
		})
		client.SetBaseOverride(srv.URL)

		approvalRing, _ := crypto.NewApprovalKeyRing("v1", approvalKeys)
		dispatcher, err := NewPayoutDispatcher(payoutRepo, client, "fund_01", accountHashKey, encKey)
		if err != nil {
			t.Fatalf("new dispatcher: %v", err)
		}
		dispatcher.SetApprovalKeyRing(approvalRing)
		if err := dispatcher.DispatchBatch(ctx, batch.ID); err != nil {
			t.Fatalf("dispatch batch: %v", err)
		}

		if len(receivedTransfers) != 2 {
			t.Fatalf("expected 2 transfers sent to cashfree, got %d", len(receivedTransfers))
		}
		reloaded, err := payoutRepo.GetBatchByID(ctx, batch.ID)
		if err != nil {
			t.Fatalf("reload successful dispatch batch: %v", err)
		}
		if reloaded.DispatchAttemptOpenedAt == nil || reloaded.DispatchAttemptCount != 1 {
			t.Fatalf("expected durable pre-dispatch marker before POST, got opened_at=%v count=%d", reloaded.DispatchAttemptOpenedAt, reloaded.DispatchAttemptCount)
		}
		amountMap := make(map[string]string)
		for _, tr := range receivedTransfers {
			amountMap[tr.TransferID] = tr.TransferAmount.String()
		}
		if amountMap[fmt.Sprintf("pgo_%s", strings.ReplaceAll(item1.ID.String(), "-", ""))] != "5000.00" {
			t.Errorf("expected 5000.00 for item 1, got %s", amountMap[fmt.Sprintf("pgo_%s", strings.ReplaceAll(item1.ID.String(), "-", ""))])
		}
		if amountMap[fmt.Sprintf("pgo_%s", strings.ReplaceAll(item2.ID.String(), "-", ""))] != "2500.00" {
			t.Errorf("expected 2500.00 for item 2, got %s", amountMap[fmt.Sprintf("pgo_%s", strings.ReplaceAll(item2.ID.String(), "-", ""))])
		}
	})

	t.Run("DispatchBatch_5xx_Transitions_To_dispatch_unknown", func(t *testing.T) {
		ambiguousBatch := newProcessingBatch(t, "BATCH-5XX")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/beneficiary" {
				var req cashfree.CreateBeneficiaryRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				_ = json.NewEncoder(w).Encode(cashfree.BeneficiaryResponse{
					BeneficiaryID: req.BeneficiaryID,
					Status:        "VERIFIED",
					Instrument:    req.BeneficiaryInstrument,
				})
				return
			}
			if r.URL.Path == "/transfers/batch" {
				if r.Method == http.MethodGet {
					http.NotFound(w, r)
					return
				}
				http.Error(w, "server error", http.StatusInternalServerError)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		client := cashfree.NewPayoutClient(cashfree.PayoutConfig{
			ClientID:     "cid",
			ClientSecret: "csec",
			FundsourceID: "fund_01",
		})
		client.SetBaseOverride(srv.URL)

		approvalRing, _ := crypto.NewApprovalKeyRing("v1", approvalKeys)
		dispatcher, err := NewPayoutDispatcher(payoutRepo, client, "fund_01", accountHashKey, encKey)
		if err != nil {
			t.Fatalf("new dispatcher: %v", err)
		}
		dispatcher.SetApprovalKeyRing(approvalRing)
		err = dispatcher.DispatchBatch(ctx, ambiguousBatch.ID)
		if err == nil {
			t.Fatal("expected error on 5xx, got nil")
		}

		reloadedBatch, err := payoutRepo.GetBatchByID(ctx, ambiguousBatch.ID)
		if err != nil {
			t.Fatalf("get batch: %v", err)
		}
		if reloadedBatch.Status != domain.BatchDispatchUnknown {
			t.Fatalf("expected batch status 'dispatch_unknown', got '%s'", reloadedBatch.Status)
		}
		if reloadedBatch.DispatchAttemptOpenedAt == nil || reloadedBatch.DispatchAttemptCount != 1 {
			t.Fatalf("expected open pre-dispatch marker after ambiguous POST, got opened_at=%v count=%d", reloadedBatch.DispatchAttemptOpenedAt, reloadedBatch.DispatchAttemptCount)
		}
	})

	t.Run("DispatchAuthRejected_ClearsOpenAttemptForSafeRetry", func(t *testing.T) {
		authBatch := newProcessingBatch(t, "BATCH-AUTH-REJECT")
		var postCount int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/beneficiary" {
				var req cashfree.CreateBeneficiaryRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				_ = json.NewEncoder(w).Encode(cashfree.BeneficiaryResponse{BeneficiaryID: req.BeneficiaryID, Status: "VERIFIED", Instrument: req.BeneficiaryInstrument})
				return
			}
			if r.URL.Path == "/transfers/batch" && r.Method == http.MethodPost {
				postCount++
				http.Error(w, `{"code":"AUTHENTICATION_FAILED"}`, http.StatusUnauthorized)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()
		client := cashfree.NewPayoutClient(cashfree.PayoutConfig{ClientID: "cid", ClientSecret: "csec", FundsourceID: "fund_01"})
		client.SetBaseOverride(srv.URL)
		dispatcher, _ := NewPayoutDispatcher(payoutRepo, client, "fund_01", accountHashKey, encKey)
		approvalRing, _ := crypto.NewApprovalKeyRing("v1", approvalKeys)
		dispatcher.SetApprovalKeyRing(approvalRing)
		if err := dispatcher.DispatchBatch(ctx, authBatch.ID); err == nil {
			t.Fatal("expected provider authentication rejection")
		}
		reloaded, err := payoutRepo.GetBatchByID(ctx, authBatch.ID)
		if err != nil {
			t.Fatalf("reload auth-rejected batch: %v", err)
		}
		if reloaded.Status != domain.BatchProcessing || reloaded.DispatchAttemptOpenedAt != nil || reloaded.DispatchAttemptCount != 1 {
			t.Fatalf("expected known rejection to clear only the open marker, got status=%s opened_at=%v count=%d", reloaded.Status, reloaded.DispatchAttemptOpenedAt, reloaded.DispatchAttemptCount)
		}
		if postCount != 1 {
			t.Fatalf("expected one auth-rejected POST, got %d", postCount)
		}
	})

	t.Run("DispatchUnknown_404_DoesNotResubmit", func(t *testing.T) {
		// Use a separate batch so this test can reproduce the ambiguous-write
		// sequence without changing the fixture used by the other subtests.
		unknownItem := &domain.PayoutItem{
			PayeeID:         payee1.ID,
			ReferenceNumber: "REF-UNKNOWN-" + uuid.New().String()[:8],
			AmountPaise:     10000,
			Purpose:         "Ambiguous dispatch test",
			Status:          domain.PayoutPending,
		}
		if err := payoutRepo.CreatePayoutItem(ctx, unknownItem); err != nil {
			t.Fatalf("create unknown-state payout item: %v", err)
		}
		unknownBatch, _, err := payoutRepo.CreateBatchFromUnbatchedItems(ctx, propID, ownerID, "BATCH-UNKNOWN-"+uuid.New().String()[:8], []byte("secret"), nil)
		if err != nil {
			t.Fatalf("create unknown-state batch: %v", err)
		}
		if _, _, err := payoutRepo.ApproveBatchSigned(ctx, propID, unknownBatch.ID, ownerID, signingKey, "v1"); err != nil {
			t.Fatalf("approve unknown-state batch: %v", err)
		}
		if _, _, err := payoutRepo.InitiateBatchTransferTx(ctx, unknownBatch.ID); err != nil {
			t.Fatalf("initiate unknown-state batch: %v", err)
		}

		var postCount int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/beneficiary" {
				var req cashfree.CreateBeneficiaryRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				_ = json.NewEncoder(w).Encode(cashfree.BeneficiaryResponse{
					BeneficiaryID: req.BeneficiaryID,
					Status:        "VERIFIED",
					Instrument:    req.BeneficiaryInstrument,
				})
				return
			}
			if r.URL.Path == "/transfers/batch" {
				if r.Method == http.MethodGet {
					http.NotFound(w, r)
					return
				}
				postCount++
				http.Error(w, "server error", http.StatusInternalServerError)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		client := cashfree.NewPayoutClient(cashfree.PayoutConfig{
			ClientID: "cid", ClientSecret: "csec", FundsourceID: "fund_01",
		})
		client.SetBaseOverride(srv.URL)
		dispatcher, _ := NewPayoutDispatcher(payoutRepo, client, "fund_01", accountHashKey, encKey)
		approvalRing, _ := crypto.NewApprovalKeyRing("v1", approvalKeys)
		dispatcher.SetApprovalKeyRing(approvalRing)

		if err := dispatcher.DispatchBatch(ctx, unknownBatch.ID); err == nil {
			t.Fatal("expected first dispatch to become ambiguous after provider 5xx")
		}
		reloaded, err := payoutRepo.GetBatchByID(ctx, unknownBatch.ID)
		if err != nil {
			t.Fatalf("reload ambiguous batch: %v", err)
		}
		if reloaded.Status != domain.BatchDispatchUnknown {
			t.Fatalf("expected dispatch_unknown after ambiguous provider response, got %q", reloaded.Status)
		}

		if err := dispatcher.DispatchBatch(ctx, unknownBatch.ID); err == nil {
			t.Fatal("expected unresolved batch to remain blocked after provider status 404")
		}
		if postCount != 1 {
			t.Fatalf("ambiguous batch was submitted %d times; expected exactly one POST", postCount)
		}
	})

	t.Run("PreDispatchMarker_CrashWindow404NeverResubmits_ThenEscalates", func(t *testing.T) {
		crashBatch := newProcessingBatch(t, "BATCH-CRASH-WINDOW")
		lease, acquired, err := payoutRepo.TryLockBatchDispatch(ctx, crashBatch.ID)
		if err != nil || !acquired {
			t.Fatalf("acquire batch lease: acquired=%v err=%v", acquired, err)
		}
		if err := payoutRepo.OpenBatchDispatchAttemptFenced(lease.Ctx, lease); err != nil {
			lease.Unlock()
			t.Fatalf("persist pre-dispatch marker: %v", err)
		}
		lease.Unlock() // Simulates process death after marker commit and before the POST.

		var getCount, postCount int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/transfers/batch" {
				http.NotFound(w, r)
				return
			}
			if r.Method == http.MethodGet {
				getCount++
				http.NotFound(w, r) // Eventual-consistency window: cannot prove the POST was not accepted.
				return
			}
			postCount++
			http.Error(w, "unexpected duplicate submission", http.StatusInternalServerError)
		}))
		defer srv.Close()
		client := cashfree.NewPayoutClient(cashfree.PayoutConfig{ClientID: "cid", ClientSecret: "csec", FundsourceID: "fund_01"})
		client.SetBaseOverride(srv.URL)
		dispatcher, _ := NewPayoutDispatcher(payoutRepo, client, "fund_01", accountHashKey, encKey)
		approvalRing, _ := crypto.NewApprovalKeyRing("v1", approvalKeys)
		dispatcher.SetApprovalKeyRing(approvalRing)

		for i := int16(0); i < domain.MaxPayoutDispatchReconciliationAttempts; i++ {
			if err := dispatcher.DispatchBatch(ctx, crashBatch.ID); err == nil {
				t.Fatalf("expected unresolved status lookup failure on attempt %d", i+1)
			}
		}
		reloaded, err := payoutRepo.GetBatchByID(ctx, crashBatch.ID)
		if err != nil {
			t.Fatalf("reload crash-window batch: %v", err)
		}
		if reloaded.Status != domain.BatchDispatchUnknown {
			t.Fatalf("expected dispatch_unknown, got %q", reloaded.Status)
		}
		if reloaded.DispatchAttemptOpenedAt == nil || reloaded.DispatchAttemptCount != 1 {
			t.Fatalf("expected one durable open attempt, got opened_at=%v count=%d", reloaded.DispatchAttemptOpenedAt, reloaded.DispatchAttemptCount)
		}
		if reloaded.DispatchReconciliationAttempts != domain.MaxPayoutDispatchReconciliationAttempts || reloaded.DispatchReviewRequiredAt == nil {
			t.Fatalf("expected bounded attempts and manual-review marker, got attempts=%d review_at=%v", reloaded.DispatchReconciliationAttempts, reloaded.DispatchReviewRequiredAt)
		}
		if err := dispatcher.PollBatch(ctx, crashBatch.ID); !errors.Is(err, domain.ErrBatchDispatchManualReview) {
			t.Fatalf("expected poller to refuse a manual-review batch, got %v", err)
		}
		if err := dispatcher.DispatchBatch(ctx, crashBatch.ID); err != nil {
			t.Fatalf("manual-review batch should be acknowledged without automatic work: %v", err)
		}
		if getCount != int(domain.MaxPayoutDispatchReconciliationAttempts) {
			t.Fatalf("expected exactly %d status lookups, got %d", domain.MaxPayoutDispatchReconciliationAttempts, getCount)
		}
		if postCount != 0 {
			t.Fatalf("crash-window recovery sent %d duplicate POSTs; expected zero", postCount)
		}
	})

	t.Run("DispatchBatch blocks unverified payee", func(t *testing.T) {
		// Mark payee1 unverified
		if _, err := pool.Exec(ctx, `UPDATE payout_payees SET is_verified = false WHERE id = $1`, payee1.ID); err != nil {
			t.Fatalf("unverify payee: %v", err)
		}
		defer func() {
			_, _ = pool.Exec(ctx, `UPDATE payout_payees SET is_verified = true, verification_status = 'provider_verified' WHERE id = $1`, payee1.ID)
		}()

		client := cashfree.NewPayoutClient(cashfree.PayoutConfig{
			ClientID:     "cid",
			ClientSecret: "csec",
			FundsourceID: "fund_01",
		})
		approvalRing, _ := crypto.NewApprovalKeyRing("v1", approvalKeys)
		dispatcher, err := NewPayoutDispatcher(payoutRepo, client, "fund_01", accountHashKey, encKey)
		if err != nil {
			t.Fatalf("new dispatcher: %v", err)
		}
		dispatcher.SetApprovalKeyRing(approvalRing)
		err = dispatcher.DispatchBatch(ctx, batch.ID)
		if err == nil || !strings.Contains(err.Error(), "requires provider verification") {
			t.Fatalf("expected error containing 'requires provider verification', got: %v", err)
		}
	})

	t.Run("DispatchBatch blocks owner_attested payee from automatic dispatch", func(t *testing.T) {
		// Mark payee1 as owner_attested
		if _, err := pool.Exec(ctx, `UPDATE payout_payees SET is_verified = true, verification_status = 'owner_attested' WHERE id = $1`, payee1.ID); err != nil {
			t.Fatalf("set payee owner_attested: %v", err)
		}
		defer func() {
			_, _ = pool.Exec(ctx, `UPDATE payout_payees SET is_verified = true, verification_status = 'provider_verified' WHERE id = $1`, payee1.ID)
		}()

		client := cashfree.NewPayoutClient(cashfree.PayoutConfig{
			ClientID:     "cid",
			ClientSecret: "csec",
			FundsourceID: "fund_01",
		})
		approvalRing, _ := crypto.NewApprovalKeyRing("v1", approvalKeys)
		dispatcher, err := NewPayoutDispatcher(payoutRepo, client, "fund_01", accountHashKey, encKey)
		if err != nil {
			t.Fatalf("new dispatcher: %v", err)
		}
		dispatcher.SetApprovalKeyRing(approvalRing)
		err = dispatcher.DispatchBatch(ctx, batch.ID)
		if err == nil || !strings.Contains(err.Error(), "requires provider verification") {
			t.Fatalf("expected error containing 'requires provider verification', got: %v", err)
		}
	})

	t.Run("DispatchBatch_NoApprovalKeys_FailsClosed", func(t *testing.T) {
		client := cashfree.NewPayoutClient(cashfree.PayoutConfig{
			ClientID:     "cid",
			ClientSecret: "csec",
			FundsourceID: "fund_01",
		})
		dispatcher, _ := NewPayoutDispatcher(payoutRepo, client, "fund_01", accountHashKey, encKey)
		// deliberately omit SetApprovalSigningKeys
		err := dispatcher.DispatchBatch(ctx, batch.ID)
		if err == nil || !strings.Contains(err.Error(), "approval signing keys not configured") {
			t.Fatalf("expected error containing 'approval signing keys not configured', got: %v", err)
		}
	})

	t.Run("DispatchBatch_ApprovalIntegrity_And_TOCTOU", func(t *testing.T) {
		signingKey := []byte("this-is-a-valid-signing-key-32ch-min")
		approvalKeys := map[string][]byte{"v1": signingKey}

		itemA := &domain.PayoutItem{
			PayeeID:         payee1.ID,
			ReferenceNumber: "REF-SNAP-01",
			AmountPaise:     300000,
			Purpose:         "Vendor Snapshot Bill",
			Status:          domain.PayoutPending,
		}
		if err := payoutRepo.CreatePayoutItem(ctx, itemA); err != nil {
			t.Fatalf("create itemA: %v", err)
		}
		itemB := &domain.PayoutItem{
			PayeeID:         payee2.ID,
			ReferenceNumber: "REF-SNAP-02",
			AmountPaise:     150000,
			Purpose:         "Staff Snapshot Salary",
			Status:          domain.PayoutPending,
		}
		if err := payoutRepo.CreatePayoutItem(ctx, itemB); err != nil {
			t.Fatalf("create itemB: %v", err)
		}

		batchNum2 := fmt.Sprintf("BATCH-SNAP-%s", uuid.New().String()[:8])
		batch2, _, err := payoutRepo.CreateBatchFromUnbatchedItems(ctx, propID, ownerID, batchNum2, []byte("secret"), nil)
		if err != nil {
			t.Fatalf("create batch2: %v", err)
		}

		// Approve batch using signed transactional approval with snapshot creation
		approvedBatch2, snapshot2, err := payoutRepo.ApproveBatchSigned(ctx, propID, batch2.ID, ownerID, signingKey, "v1")
		if err != nil {
			t.Fatalf("approve signed batch: %v", err)
		}
		if approvedBatch2.Status != domain.BatchApproved {
			t.Fatalf("expected approved status, got: %s", approvedBatch2.Status)
		}
		if snapshot2 == nil || len(snapshot2.Items) != 2 {
			t.Fatalf("expected snapshot with 2 items, got: %+v", snapshot2)
		}

		// Verify that VerifyBatchApproval succeeds
		verifiedSnapshot, err := payoutRepo.VerifyBatchApproval(ctx, batch2.ID, approvalKeys)
		if err != nil {
			t.Fatalf("VerifyBatchApproval failed: %v", err)
		}
		if verifiedSnapshot.BatchID != batch2.ID || verifiedSnapshot.TotalAmount != 450000 {
			t.Fatalf("snapshot verification mismatch: %+v", verifiedSnapshot)
		}

		// Transition batch to processing
		batch2, _, err = payoutRepo.InitiateBatchTransferTx(ctx, batch2.ID)
		if err != nil {
			t.Fatalf("initiate transfer tx: %v", err)
		}

		// Setup mock server
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/beneficiary" {
				var req cashfree.CreateBeneficiaryRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				_ = json.NewEncoder(w).Encode(cashfree.BeneficiaryResponse{
					BeneficiaryID: req.BeneficiaryID,
					Status:        "VERIFIED",
					Instrument:    req.BeneficiaryInstrument,
				})
				return
			}
			if r.URL.Path == "/transfers/batch" {
				if r.Method == http.MethodGet {
					http.NotFound(w, r)
					return
				}
				var req cashfree.BatchTransferRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				_ = json.NewEncoder(w).Encode(cashfree.BatchTransferResponse{
					BatchTransferID:   req.BatchTransferID,
					CFBatchTransferID: "cf_mock_batch_snap",
					Status:            "RECEIVED",
				})
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		client := cashfree.NewPayoutClient(cashfree.PayoutConfig{
			ClientID:     "cid",
			ClientSecret: "csec",
			FundsourceID: "fund_01",
		})
		client.SetBaseOverride(srv.URL)

		// Case 1: Tampered snapshot signature fails closed
		if _, err := pool.Exec(ctx, `UPDATE payout_approval_snapshots SET signature = 'tampered_signature_hex' WHERE batch_id = $1`, batch2.ID); err != nil {
			t.Fatalf("tamper signature: %v", err)
		}
		approvalRing, _ := crypto.NewApprovalKeyRing("v1", approvalKeys)
		dispatcher, err := NewPayoutDispatcher(payoutRepo, client, "fund_01", accountHashKey, encKey)
		if err != nil {
			t.Fatalf("new dispatcher: %v", err)
		}
		dispatcher.SetApprovalKeyRing(approvalRing)
		err = dispatcher.DispatchBatch(ctx, batch2.ID)
		if err == nil || !strings.Contains(err.Error(), "signature verification failed") {
			t.Fatalf("expected signature verification failure, got: %v", err)
		}

		// Case 2: Unknown key ID fails closed
		origSig, err := domain.SignApprovalSnapshot(signingKey, snapshot2)
		if err != nil {
			t.Fatalf("sign snapshot: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE payout_approval_snapshots SET signature = $1, key_id = 'v99' WHERE batch_id = $2`, origSig, batch2.ID); err != nil {
			t.Fatalf("update key_id: %v", err)
		}
		err = dispatcher.DispatchBatch(ctx, batch2.ID)
		if err == nil || !strings.Contains(err.Error(), "unknown or invalid approval signing key_id") {
			t.Fatalf("expected unknown key ID error, got: %v", err)
		}

		// Restore key_id
		if _, err := pool.Exec(ctx, `UPDATE payout_approval_snapshots SET key_id = 'v1' WHERE batch_id = $1`, batch2.ID); err != nil {
			t.Fatalf("restore key_id: %v", err)
		}

		// Case 3: TOCTOU detected - Payee bank account hash changed since approval
		origHash := payee1.AccountNumberHash
		if _, err := pool.Exec(ctx, `UPDATE payout_payees SET account_number_hash = 'tampered_hash_after_approval' WHERE id = $1`, payee1.ID); err != nil {
			t.Fatalf("alter payee hash: %v", err)
		}
		err = dispatcher.DispatchBatch(ctx, batch2.ID)
		if err == nil || !strings.Contains(err.Error(), "TOCTOU detected: payee") || !strings.Contains(err.Error(), "account hash changed") {
			t.Fatalf("expected TOCTOU account hash failure, got: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE payout_payees SET account_number_hash = $1 WHERE id = $2`, origHash, payee1.ID); err != nil {
			t.Fatalf("restore payee hash: %v", err)
		}

		// Case 4: TOCTOU detected - Payee IFSC changed since approval
		origIFSC := payee1.IFSC
		if _, err := pool.Exec(ctx, `UPDATE payout_payees SET ifsc = 'SBIN0009999' WHERE id = $1`, payee1.ID); err != nil {
			t.Fatalf("alter payee ifsc: %v", err)
		}
		err = dispatcher.DispatchBatch(ctx, batch2.ID)
		if err == nil || !strings.Contains(err.Error(), "TOCTOU detected: payee") || !strings.Contains(err.Error(), "IFSC changed") {
			t.Fatalf("expected TOCTOU IFSC failure, got: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE payout_payees SET ifsc = $1 WHERE id = $2`, origIFSC, payee1.ID); err != nil {
			t.Fatalf("restore payee ifsc: %v", err)
		}

		// Case 5: TOCTOU detected - Payee UPI VPA changed since approval
		origVPA := payee2.UPIVPA
		if _, err := pool.Exec(ctx, `UPDATE payout_payees SET upi_vpa = 'attacker@upi' WHERE id = $1`, payee2.ID); err != nil {
			t.Fatalf("alter payee vpa: %v", err)
		}
		err = dispatcher.DispatchBatch(ctx, batch2.ID)
		if err == nil || !strings.Contains(err.Error(), "TOCTOU detected: payee") || !strings.Contains(err.Error(), "UPI VPA changed") {
			t.Fatalf("expected TOCTOU UPI VPA failure, got: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE payout_payees SET upi_vpa = $1 WHERE id = $2`, origVPA, payee2.ID); err != nil {
			t.Fatalf("restore payee vpa: %v", err)
		}

		// Case 6: Legitimate signed batch with verified instruments dispatches cleanly
		err = dispatcher.DispatchBatch(ctx, batch2.ID)
		if err != nil {
			t.Fatalf("expected clean dispatch of signed batch, got error: %v", err)
		}
	})
}

func fmtInviteCode(prefix string) string {
	return prefix + uuid.New().String()[:6]
}

func fmtPhone() string {
	return "+91" + uuid.New().String()[:10]
}

func ptr(s string) *string {
	return &s
}

func TestSanitizePayoutRemarks(t *testing.T) {
	cases := []struct {
		name     string
		purpose  string
		refNum   string
		expected string
	}{
		{
			name:     "tenant deposit with underscores",
			purpose:  "tenant_deposit_refund",
			refNum:   "dep_6fa8087c53e04e43b174094e9f50ca6f",
			expected: "tenant deposit refund dep 6fa8087c53e04e43b174094e9f50ca6f",
		},
		{
			name:     "salary with hyphen and staff name",
			purpose:  "Salary 2026-10 - Divakar",
			refNum:   "SAL-202610-abcd1234",
			expected: "Salary 2026 10 Divakar SAL 202610 abcd1234",
		},
		{
			name:     "punctuation and special characters stripped",
			purpose:  "Rent refund: #123 (Room @404)!",
			refNum:   "REF/2026.01",
			expected: "Rent refund 123 Room 404 REF 2026 01",
		},
		{
			name:     "empty purpose and ref",
			purpose:  "",
			refNum:   "",
			expected: "Payout",
		},
		{
			name:     "truncation to 70 characters without rune corruption",
			purpose:  "VeryLongPurposeWithLotsOfCharactersThatExceedsTheSeventyCharacterLimitCompletely",
			refNum:   "ref12345",
			expected: "VeryLongPurposeWithLotsOfCharactersThatExceedsTheSeventyCharacterLimit",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizePayoutRemarks(tc.purpose, tc.refNum)
			if got != tc.expected {
				t.Errorf("SanitizePayoutRemarks(%q, %q) = %q, want %q", tc.purpose, tc.refNum, got, tc.expected)
			}
			if len([]rune(got)) > 70 {
				t.Errorf("result exceeds 70 runes: %d", len([]rune(got)))
			}
			for _, r := range got {
				if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == ' ') {
					t.Errorf("disallowed character %q in result %q", r, got)
				}
			}
		})
	}
}

func TestCleanBeneficiaryPhone(t *testing.T) {
	cases := []struct {
		input    string
		expected string
	}{
		{"+91 98765 43210", "9876543210"},
		{"+919876543210", "9876543210"},
		{"09876543210", "9876543210"},
		{"919876543210", "9876543210"},
		{"9876543210", "9876543210"},
		{" 98765-43210 ", "9876543210"},
		{"12345", ""},
		{"", ""},
	}
	for _, tc := range cases {
		got := CleanBeneficiaryPhone(tc.input)
		if got != tc.expected {
			t.Errorf("CleanBeneficiaryPhone(%q) = %q, want %q", tc.input, got, tc.expected)
		}
	}
}

func TestPayoutDispatcher_NilRepoReturnsError(t *testing.T) {
	client := cashfree.NewPayoutClient(cashfree.PayoutConfig{
		ClientID:     "cid",
		ClientSecret: "sec",
		FundsourceID: "fund_01",
	})
	d, err := NewPayoutDispatcher(nil, client, "fund_01", []byte("test-hash-key"))
	if err != nil {
		t.Fatalf("new dispatcher: %v", err)
	}
	err = d.DispatchBatch(context.Background(), uuid.New())
	if err == nil || !strings.Contains(err.Error(), "repository not configured") {
		t.Fatalf("expected repository not configured error, got %v", err)
	}
}
