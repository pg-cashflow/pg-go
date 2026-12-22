package finance

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/crypto"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestNewPayoutDispatcher_RequiresAccountHashKey(t *testing.T) {
	client := cashfree.NewPayoutClient(cashfree.PayoutConfig{
		ClientID:     "cid",
		ClientSecret: "csec",
		FundsourceID: "fund_01",
	})

	if _, err := NewPayoutDispatcher(nil, client, "fund_01", nil); err == nil {
		t.Fatal("expected error for nil accountHashKey")
	}
	if _, err := NewPayoutDispatcher(nil, client, "fund_01", []byte{}); err == nil {
		t.Fatal("expected error for empty accountHashKey")
	}

	key := []byte("account-hash-key-32-bytes-secret")
	d, err := NewPayoutDispatcher(nil, client, "fund_01", key)
	if err != nil {
		t.Fatalf("unexpected error with valid accountHashKey: %v", err)
	}
	// Mutating caller slice must not mutate dispatcher's private copy.
	key[0] ^= 0xff
	if d.accountHashKey[0] != 'a' {
		t.Fatal("dispatcher did not copy accountHashKey into private state")
	}
}

func TestDispatchBatch_MissingAccountHashKeyFailsClosed(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := cashfree.NewPayoutClient(cashfree.PayoutConfig{
		ClientID:     "cid",
		ClientSecret: "csec",
		FundsourceID: "fund_01",
	})
	client.SetBaseOverride(srv.URL)

	// Simulate bypassing constructor (zero-value accountHashKey).
	d := &PayoutDispatcher{
		client:       client,
		fundsourceID: "fund_01",
	}
	err := d.DispatchBatch(context.Background(), uuid.New())
	if err == nil || !strings.Contains(err.Error(), "accountHashKey") && !strings.Contains(err.Error(), "repository not configured") {
		t.Fatalf("expected fail-closed error, got: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected zero Cashfree calls, got %d", hits.Load())
	}
}

func TestPayoutDispatcher_VerifyAccountCiphertextAndHash(t *testing.T) {
	encKey := []byte("01234567890123456789012345678901")
	hashKey := []byte("account-hash-key-32-bytes-secret")
	ifsc := "HDFC0001234"
	origAcct := "123456789012"
	otherAcct := "999999999999"

	origEnc, err := crypto.Encrypt(encKey, []byte(origAcct))
	if err != nil {
		t.Fatalf("encrypt origAcct: %v", err)
	}
	otherEnc, err := crypto.Encrypt(encKey, []byte(otherAcct))
	if err != nil {
		t.Fatalf("encrypt otherAcct: %v", err)
	}
	origHash := domain.ComputeAccountHash(hashKey, origAcct)

	var cfCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := cashfree.NewPayoutClient(cashfree.PayoutConfig{
		ClientID:     "cid",
		ClientSecret: "csec",
		FundsourceID: "fund_01",
	})
	client.SetBaseOverride(srv.URL)

	d, err := NewPayoutDispatcher(nil, client, "fund_01", hashKey, encKey)
	if err != nil {
		t.Fatalf("new dispatcher: %v", err)
	}

	t.Run("correct encrypted account and hash passes", func(t *testing.T) {
		payee := &domain.PayoutPayee{
			ID:                     uuid.New(),
			Name:                   "Verified Vendor",
			AccountNumberEncrypted: origEnc,
			AccountNumberHash:      origHash,
			IFSC:                   &ifsc,
			IsVerified:             true,
			VerificationStatus:     domain.PayeeVerificationProviderVerified,
		}
		beneID := cashfree.DeriveBeneficiaryID(payee.ID, payee.AccountNumberHash)
		req, err := d.buildVerifiedBeneficiaryRequest(payee, beneID)
		if err != nil {
			t.Fatalf("expected valid beneficiary request, got: %v", err)
		}
		if req.BeneficiaryInstrument.BankAccountNumber != origAcct {
			t.Fatalf("unexpected bank account number in request")
		}
		if req.BeneficiaryInstrument.BankIFSC != ifsc {
			t.Fatalf("unexpected IFSC in request: %s", req.BeneficiaryInstrument.BankIFSC)
		}
	})

	t.Run("modified ciphertext with unchanged stored hash is rejected", func(t *testing.T) {
		payee := &domain.PayoutPayee{
			ID:                     uuid.New(),
			Name:                   "Tampered Ciphertext Vendor",
			AccountNumberEncrypted: otherEnc, // swapped to attacker account
			AccountNumberHash:      origHash, // hash left unchanged
			IFSC:                   &ifsc,
			IsVerified:             true,
			VerificationStatus:     domain.PayeeVerificationProviderVerified,
		}
		beneID := cashfree.DeriveBeneficiaryID(payee.ID, payee.AccountNumberHash)
		_, err := d.buildVerifiedBeneficiaryRequest(payee, beneID)
		if err == nil || !strings.Contains(err.Error(), "does not match stored account hash") {
			t.Fatalf("expected account hash mismatch error, got: %v", err)
		}
		if strings.Contains(err.Error(), otherAcct) || strings.Contains(err.Error(), origHash) {
			t.Fatalf("error message leaked sensitive account data or hash: %v", err)
		}
	})

	t.Run("modified stored hash is rejected", func(t *testing.T) {
		payee := &domain.PayoutPayee{
			ID:                     uuid.New(),
			Name:                   "Tampered Hash Vendor",
			AccountNumberEncrypted: origEnc,
			AccountNumberHash:      domain.ComputeAccountHash(hashKey, otherAcct),
			IFSC:                   &ifsc,
			IsVerified:             true,
			VerificationStatus:     domain.PayeeVerificationProviderVerified,
		}
		beneID := cashfree.DeriveBeneficiaryID(payee.ID, payee.AccountNumberHash)
		_, err := d.buildVerifiedBeneficiaryRequest(payee, beneID)
		if err == nil || !strings.Contains(err.Error(), "does not match stored account hash") {
			t.Fatalf("expected account hash mismatch error, got: %v", err)
		}
	})

	t.Run("invalid encrypted account is rejected", func(t *testing.T) {
		payee := &domain.PayoutPayee{
			ID:                     uuid.New(),
			Name:                   "Corrupt Ciphertext Vendor",
			AccountNumberEncrypted: []byte("not-valid-ciphertext"),
			AccountNumberHash:      origHash,
			IFSC:                   &ifsc,
			IsVerified:             true,
			VerificationStatus:     domain.PayeeVerificationProviderVerified,
		}
		beneID := cashfree.DeriveBeneficiaryID(payee.ID, payee.AccountNumberHash)
		_, err := d.buildVerifiedBeneficiaryRequest(payee, beneID)
		if err == nil || !strings.Contains(err.Error(), "decrypt account number failed") {
			t.Fatalf("expected decrypt failure, got: %v", err)
		}
	})

	t.Run("missing encrypted account for bank payee is rejected", func(t *testing.T) {
		payee := &domain.PayoutPayee{
			ID:                 uuid.New(),
			Name:               "Missing Ciphertext Vendor",
			AccountNumberHash:  origHash,
			IFSC:               &ifsc,
			IsVerified:         true,
			VerificationStatus: domain.PayeeVerificationProviderVerified,
		}
		beneID := cashfree.DeriveBeneficiaryID(payee.ID, payee.AccountNumberHash)
		_, err := d.buildVerifiedBeneficiaryRequest(payee, beneID)
		if err == nil || !strings.Contains(err.Error(), "neither account number nor upi vpa") {
			t.Fatalf("expected missing instrument error, got: %v", err)
		}
	})

	t.Run("UPI VPA mismatch against stored hash is rejected", func(t *testing.T) {
		vpa := "attacker@upi"
		payee := &domain.PayoutPayee{
			ID:                 uuid.New(),
			Name:               "Tampered UPI Payee",
			AccountNumberHash:  domain.ComputeAccountHash(hashKey, "legit@upi"),
			UPIVPA:             &vpa,
			IsVerified:         true,
			VerificationStatus: domain.PayeeVerificationProviderVerified,
		}
		beneID := cashfree.DeriveBeneficiaryID(payee.ID, payee.AccountNumberHash)
		_, err := d.buildVerifiedBeneficiaryRequest(payee, beneID)
		if err == nil || !strings.Contains(err.Error(), "UPI VPA does not match stored account hash") {
			t.Fatalf("expected UPI hash mismatch error, got: %v", err)
		}
	})

	t.Run("missing verification key on direct struct fails closed", func(t *testing.T) {
		noKey := &PayoutDispatcher{encryptionKey: encKey}
		payee := &domain.PayoutPayee{
			ID:                     uuid.New(),
			Name:                   "No Key Vendor",
			AccountNumberEncrypted: origEnc,
			AccountNumberHash:      origHash,
			IFSC:                   &ifsc,
			IsVerified:             true,
			VerificationStatus:     domain.PayeeVerificationProviderVerified,
		}
		_, err := noKey.buildVerifiedBeneficiaryRequest(payee, "bene_test")
		if err == nil || !strings.Contains(err.Error(), "accountHashKey not configured") {
			t.Fatalf("expected missing key error, got: %v", err)
		}
	})

	if cfCalls.Load() != 0 {
		t.Fatalf("expected zero Cashfree calls across all local verification tests, got %d", cfCalls.Load())
	}
}
