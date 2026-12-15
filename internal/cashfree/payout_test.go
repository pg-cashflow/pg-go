package cashfree

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCashfreePayoutClientDoesNotFollowRedirects(t *testing.T) {
	var targetHits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		if got := r.Header.Get("x-client-secret"); got != "" {
			t.Errorf("payout secret leaked to redirect destination: %q", got)
		}
	}))
	defer target.Close()

	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-client-secret") != "test_sec" {
			t.Errorf("expected payout credential at Cashfree origin")
		}
		http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
	}))
	defer source.Close()

	c := NewPayoutClient(PayoutConfig{ClientID: "test_cid", ClientSecret: "test_sec", FundsourceID: "fund_01"})
	c.SetBaseOverride(source.URL)
	_, err := c.CreateBeneficiary(context.Background(), CreateBeneficiaryRequest{BeneficiaryID: "bene_test"})
	if err == nil {
		t.Fatal("expected redirect response to be treated as an error")
	}
	if targetHits != 0 {
		t.Fatalf("redirect target was contacted %d times", targetHits)
	}
}

func TestGetBeneficiaryAuthErrorDoesNotExposeProviderBody(t *testing.T) {
	const privateDetail = "account_number=123456789012; beneficiary_name=Jane Doe; internal_token=secret-value"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/beneficiary" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprintf(w, `{"code":"AUTH_FAILED","message":%q}`, privateDetail)
	}))
	defer srv.Close()

	client := NewPayoutClient(PayoutConfig{ClientID: "test_cid", ClientSecret: "test_sec", FundsourceID: "fund_01"})
	client.SetBaseOverride(srv.URL)
	_, err := client.GetBeneficiary(context.Background(), "bene_test")
	if err == nil {
		t.Fatal("expected authentication rejection")
	}
	if !errors.Is(err, ErrPayoutAuthRejected) {
		t.Fatalf("expected ErrPayoutAuthRejected, got %v", err)
	}
	if strings.Contains(err.Error(), privateDetail) || strings.Contains(err.Error(), "secret-value") {
		t.Fatalf("provider response details leaked through error: %v", err)
	}
}

func TestDeriveBeneficiaryID(t *testing.T) {
	payeeID := uuid.MustParse("12345678-1234-5678-1234-567812345678")
	hashA := "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	hashB := "9999999999999999999999999999999999999999999999999999999999999999"

	beneIDA := DeriveBeneficiaryID(payeeID, hashA)
	beneIDB := DeriveBeneficiaryID(payeeID, hashB)

	// Constraint: Length must be <= 50 characters
	if len(beneIDA) > 50 {
		t.Fatalf("derived beneficiary ID exceeds 50 chars: %d (%s)", len(beneIDA), beneIDA)
	}
	if len(beneIDB) > 50 {
		t.Fatalf("derived beneficiary ID exceeds 50 chars: %d (%s)", len(beneIDB), beneIDB)
	}

	// Cache invalidation invariant: when account hash changes, beneficiary_id MUST change
	if beneIDA == beneIDB {
		t.Fatalf("beneficiary ID must change when account number hash changes: got %s for both", beneIDA)
	}

	expectedPrefix := "bene_12345678123456781234567812345678_"
	if !strings.HasPrefix(beneIDA, expectedPrefix) {
		t.Fatalf("expected prefix %s, got %s", expectedPrefix, beneIDA)
	}
}

func TestCreateBeneficiaryV2(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/beneficiary" {
				http.NotFound(w, r)
				return
			}
			if r.Header.Get("x-client-id") != "test_cid" || r.Header.Get("x-api-version") != "2024-01-01" {
				http.Error(w, "bad headers", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(BeneficiaryResponse{
				BeneficiaryID:   "bene_123",
				BeneficiaryName: "Jane Doe",
				Status:          "VERIFIED",
				Instrument: BeneficiaryInstrumentDetails{
					BankAccountNumber: "1234567890",
					BankIFSC:          "HDFC0001234",
				},
			})
		}))
		defer srv.Close()

		client := NewPayoutClient(PayoutConfig{
			ClientID:     "test_cid",
			ClientSecret: "test_sec",
			FundsourceID: "fund_01",
		})
		client.SetBaseOverride(srv.URL)

		resp, err := client.CreateBeneficiary(context.Background(), CreateBeneficiaryRequest{
			BeneficiaryID:   "bene_123",
			BeneficiaryName: "Jane Doe",
			BeneficiaryInstrument: BeneficiaryInstrumentDetails{
				BankAccountNumber: "1234567890",
				BankIFSC:          "HDFC0001234",
			},
		})
		if err != nil {
			t.Fatalf("expected success, got %v", err)
		}
		if resp.BeneficiaryID != "bene_123" || resp.Status != "VERIFIED" {
			t.Fatalf("unexpected response: %+v", resp)
		}
	})

	t.Run("201_initiated_triggers_readback_and_fails_when_still_initiated", func(t *testing.T) {
		getCalls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost && r.URL.Path == "/beneficiary" {
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(BeneficiaryResponse{
					BeneficiaryID: "bene_init",
					Status:        "INITIATED",
					Instrument:    BeneficiaryInstrumentDetails{BankAccountNumber: "1234567890", BankIFSC: "HDFC0001234"},
				})
				return
			}
			if r.Method == http.MethodGet && r.URL.Path == "/beneficiary" {
				getCalls++
				_ = json.NewEncoder(w).Encode(BeneficiaryResponse{
					BeneficiaryID: "bene_init",
					Status:        "INITIATED",
					Instrument:    BeneficiaryInstrumentDetails{BankAccountNumber: "1234567890", BankIFSC: "HDFC0001234"},
				})
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		client := NewPayoutClient(PayoutConfig{ClientID: "test_cid", ClientSecret: "test_sec", FundsourceID: "fund_01"})
		client.SetBaseOverride(srv.URL)
		_, err := client.CreateBeneficiary(context.Background(), CreateBeneficiaryRequest{
			BeneficiaryID:         "bene_init",
			BeneficiaryName:       "Jane Doe",
			BeneficiaryInstrument: BeneficiaryInstrumentDetails{BankAccountNumber: "1234567890", BankIFSC: "HDFC0001234"},
		})
		if err == nil {
			t.Fatal("expected INITIATED beneficiary to be rejected")
		}
		if getCalls != 1 {
			t.Fatalf("expected 1 read-back call for INITIATED beneficiary, got %d", getCalls)
		}
	})

	for _, tc := range []struct {
		name        string
		code        string
		fetched     BeneficiaryResponse
		fetchStatus int
		wantOK      bool
		wantGET     bool
	}{
		{name: "matching_verified", code: "BENEFICIARY_ALREADY_EXISTS", fetched: BeneficiaryResponse{BeneficiaryID: "bene_existing", Status: "VERIFIED", Instrument: BeneficiaryInstrumentDetails{BankAccountNumber: "1234567890", BankIFSC: "HDFC0001234"}}, wantOK: true, wantGET: true},
		{name: "matching_verified_lower_code", code: "beneficiary_already_exists", fetched: BeneficiaryResponse{BeneficiaryID: "bene_existing", Status: "VERIFIED", Instrument: BeneficiaryInstrumentDetails{BankAccountNumber: "1234567890", BankIFSC: "HDFC0001234"}}, wantOK: true, wantGET: true},
		{name: "matching_verified_id_exists_code", code: "beneficiary_id_already_exists", fetched: BeneficiaryResponse{BeneficiaryID: "bene_existing", Status: "VERIFIED", Instrument: BeneficiaryInstrumentDetails{BankAccountNumber: "1234567890", BankIFSC: "HDFC0001234"}}, wantOK: true, wantGET: true},
		{name: "active_not_verified", code: "BENEFICIARY_ALREADY_EXISTS", fetched: BeneficiaryResponse{BeneficiaryID: "bene_existing", Status: "ACTIVE", Instrument: BeneficiaryInstrumentDetails{BankAccountNumber: "1234567890", BankIFSC: "HDFC0001234"}}, wantGET: true},
		{name: "different_bank", code: "BENEFICIARY_ALREADY_EXISTS", fetched: BeneficiaryResponse{BeneficiaryID: "bene_existing", Status: "VERIFIED", Instrument: BeneficiaryInstrumentDetails{BankAccountNumber: "0000000000", BankIFSC: "HDFC0001234"}}, wantGET: true},
		{name: "different_ifsc", code: "BENEFICIARY_ALREADY_EXISTS", fetched: BeneficiaryResponse{BeneficiaryID: "bene_existing", Status: "VERIFIED", Instrument: BeneficiaryInstrumentDetails{BankAccountNumber: "1234567890", BankIFSC: "ICIC0001234"}}, wantGET: true},
		{name: "inactive", code: "BENEFICIARY_ALREADY_EXISTS", fetched: BeneficiaryResponse{BeneficiaryID: "bene_existing", Status: "PENDING", Instrument: BeneficiaryInstrumentDetails{BankAccountNumber: "1234567890", BankIFSC: "HDFC0001234"}}, wantGET: true},
		{name: "id_mismatch", code: "BENEFICIARY_ALREADY_EXISTS", fetched: BeneficiaryResponse{BeneficiaryID: "other", Status: "VERIFIED", Instrument: BeneficiaryInstrumentDetails{BankAccountNumber: "1234567890", BankIFSC: "HDFC0001234"}}, wantGET: true},
		{name: "provider_get_failure", code: "BENEFICIARY_ALREADY_EXISTS", fetchStatus: http.StatusInternalServerError, wantGET: true},
		{name: "unknown_conflict", code: "SOME_OTHER_CONFLICT"},
		{name: "missing_error_code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getCount := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/beneficiary":
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(map[string]string{"code": tc.code, "message": "conflict"})
				case r.Method == http.MethodGet && r.URL.Path == "/beneficiary" && r.URL.Query().Get("beneficiary_id") == "bene_existing":
					getCount++
					if tc.fetchStatus != 0 {
						w.WriteHeader(tc.fetchStatus)
						return
					}
					_ = json.NewEncoder(w).Encode(tc.fetched)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			client := NewPayoutClient(PayoutConfig{ClientID: "test_cid", ClientSecret: "test_sec", FundsourceID: "fund_01"})
			client.SetBaseOverride(srv.URL)
			response, err := client.CreateBeneficiary(context.Background(), CreateBeneficiaryRequest{
				BeneficiaryID: "bene_existing", BeneficiaryName: "Jane Doe",
				BeneficiaryInstrument: BeneficiaryInstrumentDetails{BankAccountNumber: "1234567890", BankIFSC: "HDFC0001234"},
			})
			if tc.wantOK && (err != nil || response == nil || (!strings.EqualFold(response.Status, "ACTIVE") && !strings.EqualFold(response.Status, "VERIFIED"))) {
				t.Fatalf("expected verified beneficiary, response=%+v error=%v", response, err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("expected conflict to fail closed, response=%+v", response)
			}
			if tc.wantGET && getCount != 1 {
				t.Fatalf("expected one readback, got %d", getCount)
			}
			if !tc.wantGET && getCount != 0 {
				t.Fatalf("unknown conflict must not be fetched, got %d", getCount)
			}
		})
	}

}

func TestRequestBatchTransferV2(t *testing.T) {
	t.Run("success_received", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/transfers/batch" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-deprecated-at", "2028-01-01")
			_ = json.NewEncoder(w).Encode(BatchTransferResponse{
				BatchTransferID:   "pgo_batch_123",
				CFBatchTransferID: "cf_batch_999",
				Status:            "RECEIVED",
			})
		}))
		defer srv.Close()

		client := NewPayoutClient(PayoutConfig{
			ClientID:     "test_cid",
			ClientSecret: "test_sec",
			FundsourceID: "fund_01",
		})
		client.SetBaseOverride(srv.URL)

		resp, err := client.RequestBatchTransfer(context.Background(), BatchTransferRequest{
			BatchTransferID: "pgo_batch_123",
			Transfers: []BatchTransferEntry{
				{
					TransferID:     "pgo_item_1",
					TransferAmount: json.Number(FormatPaiseToRupees(150000)), // "1500.00"
					TransferMode:   "banktransfer",
					FundsourceID:   "fund_01",
					BeneficiaryDetails: TransferBeneficiaryDetails{
						BeneficiaryID: "bene_123",
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("expected success, got %v", err)
		}
		if resp.Status != "RECEIVED" || resp.CFBatchTransferID != "cf_batch_999" {
			t.Fatalf("unexpected response: %+v", resp)
		}
	})

	t.Run("5xx_ambiguity_fails_with_ErrDispatchUnknown", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "internal server error on gateway", http.StatusInternalServerError)
		}))
		defer srv.Close()

		client := NewPayoutClient(PayoutConfig{
			ClientID:     "test_cid",
			ClientSecret: "test_sec",
			FundsourceID: "fund_01",
		})
		client.SetBaseOverride(srv.URL)

		_, err := client.RequestBatchTransfer(context.Background(), BatchTransferRequest{
			BatchTransferID: "pgo_batch_500",
			Transfers: []BatchTransferEntry{
				{
					TransferID:     "pgo_item_1",
					TransferAmount: "100.00",
					TransferMode:   "banktransfer",
					FundsourceID:   "fund_01",
				},
			},
		})
		if !errors.Is(err, ErrDispatchUnknown) {
			t.Fatalf("expected ErrDispatchUnknown on 5xx, got %v", err)
		}
	})

	t.Run("beneficiary_not_found_404", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"beneficiary not found"}`))
		}))
		defer srv.Close()

		client := NewPayoutClient(PayoutConfig{
			ClientID:     "test_cid",
			ClientSecret: "test_sec",
			FundsourceID: "fund_01",
		})
		client.SetBaseOverride(srv.URL)

		_, err := client.RequestBatchTransfer(context.Background(), BatchTransferRequest{
			BatchTransferID: "pgo_batch_404",
			Transfers: []BatchTransferEntry{
				{
					TransferID:     "pgo_item_1",
					TransferAmount: "100.00",
					TransferMode:   "banktransfer",
					FundsourceID:   "fund_01",
				},
			},
		})
		if !errors.Is(err, ErrBeneficiaryNotFound) {
			t.Fatalf("expected ErrBeneficiaryNotFound on 404 beneficiary error, got %v", err)
		}
	})
}

func TestGetBatchTransferStatusV2(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/transfers/batch" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("batch_transfer_id") != "pgo_batch_abc" {
			http.Error(w, "unknown batch", http.StatusBadRequest)
			return
		}
		utr := "UTR123456789"
		_ = json.NewEncoder(w).Encode(BatchTransferStatusResponse{
			BatchTransferID:   "pgo_batch_abc",
			CFBatchTransferID: "cf_batch_123",
			Status:            "SUCCESS",
			Transfers: []TransferStatusItem{
				{
					TransferID:   "pgo_item_1",
					CFTransferID: "cf_tr_1",
					Status:       "SUCCESS",
					UTR:          &utr,
				},
			},
		})
	}))
	defer srv.Close()

	client := NewPayoutClient(PayoutConfig{
		ClientID:     "test_cid",
		ClientSecret: "test_sec",
		FundsourceID: "fund_01",
	})
	client.SetBaseOverride(srv.URL)

	st, err := client.GetBatchTransferStatus(context.Background(), "pgo_batch_abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.Status != "SUCCESS" || len(st.Transfers) != 1 || *st.Transfers[0].UTR != "UTR123456789" {
		t.Fatalf("unexpected response: %+v", st)
	}
}

func TestBatchTransferStatusResponse_TransferUTRDecoding(t *testing.T) {
	// Cashfree's production schema uses transfer_utr on batch status transfer responses.
	realCashfreeBatchPayload := []byte(`{
		"batch_transfer_id": "pgo_batch_production_01",
		"cf_batch_transfer_id": "cf_batch_998877",
		"status": "SUCCESS",
		"transfers": [
			{
				"transfer_id": "pgo_item_prod_1",
				"cf_transfer_id": "cf_tr_111",
				"status": "SUCCESS",
				"status_code": "COMPLETED",
				"status_description": "Transfer completed successfully",
				"transfer_utr": "UTR987654321012",
				"acknowledged_at": "2026-11-12T10:00:00Z"
			},
			{
				"transfer_id": "pgo_item_prod_2",
				"cf_transfer_id": "cf_tr_222",
				"status": "SUCCESS",
				"status_code": "COMPLETED",
				"status_description": "Transfer completed with legacy field",
				"utr": "UTR112233445566",
				"acknowledged_at": "2026-11-12T10:05:00Z"
			}
		]
	}`)

	var resp BatchTransferStatusResponse
	if err := json.Unmarshal(realCashfreeBatchPayload, &resp); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}

	if len(resp.Transfers) != 2 {
		t.Fatalf("expected 2 transfers, got %d", len(resp.Transfers))
	}

	// Verify item 1 decoded transfer_utr into both UTR and TransferUTR
	item1 := resp.Transfers[0]
	if item1.UTR == nil || *item1.UTR != "UTR987654321012" {
		t.Fatalf("expected item 1 UTR to be 'UTR987654321012', got %v", item1.UTR)
	}
	if item1.TransferUTR == nil || *item1.TransferUTR != "UTR987654321012" {
		t.Fatalf("expected item 1 TransferUTR to be 'UTR987654321012', got %v", item1.TransferUTR)
	}

	// Verify item 2 decoded legacy utr into both UTR and TransferUTR
	item2 := resp.Transfers[1]
	if item2.UTR == nil || *item2.UTR != "UTR112233445566" {
		t.Fatalf("expected item 2 UTR to be 'UTR112233445566', got %v", item2.UTR)
	}
	if item2.TransferUTR == nil || *item2.TransferUTR != "UTR112233445566" {
		t.Fatalf("expected item 2 TransferUTR to be 'UTR112233445566', got %v", item2.TransferUTR)
	}
}

func TestTransferStatusItem_AmountDecoding(t *testing.T) {
	payload := []byte(`{
		"transfer_id": "pgo_item_1",
		"cf_transfer_id": "cf_tr_1",
		"status": "SUCCESS",
		"transfer_amount": 1500.50
	}`)
	var item TransferStatusItem
	if err := json.Unmarshal(payload, &item); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	paise, err := item.AmountPaise()
	if err != nil {
		t.Fatalf("AmountPaise failed: %v", err)
	}
	if paise != 150050 {
		t.Fatalf("expected 150050 paise, got %d", paise)
	}
}

func TestPayoutSignature_RSAOAEP_SHA1(t *testing.T) {
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}

	fixedTime := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	clientID := "CF_MOCK_CLIENT_ID_123"

	cfg := PayoutConfig{
		ClientID:     clientID,
		ClientSecret: "mock_secret",
		FundsourceID: "fund_01",
		AuthMode:     "signature",
		PublicKey:    &privKey.PublicKey,
		Now:          func() time.Time { return fixedTime },
	}

	client := NewPayoutClient(cfg)

	var capturedSignature string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedSignature = r.Header.Get("X-Cf-Signature")
		if capturedSignature == "" {
			http.Error(w, "missing signature", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(BatchTransferStatusResponse{
			BatchTransferID:   "batch_1",
			CFBatchTransferID: "cf_batch_1",
			Status:            "SUCCESS",
		})
	}))
	defer srv.Close()
	client.SetBaseOverride(srv.URL)

	_, err = client.GetBatchTransferStatus(context.Background(), "batch_1")
	if err != nil {
		t.Fatalf("unexpected error calling with signature: %v", err)
	}

	if capturedSignature == "" {
		t.Fatal("expected X-Cf-Signature header to be set")
	}

	// Verify decryptability using RSA-OAEP with SHA-1
	sigBytes, err := base64.StdEncoding.DecodeString(capturedSignature)
	if err != nil {
		t.Fatalf("signature is not valid base64: %v", err)
	}

	decryptedBytes, err := rsa.DecryptOAEP(sha1.New(), rand.Reader, privKey, sigBytes, nil)
	if err != nil {
		t.Fatalf("failed to decrypt signature with RSA-OAEP SHA-1: %v", err)
	}

	expectedPlaintext := fmt.Sprintf("%s.%d", clientID, fixedTime.Unix())
	if string(decryptedBytes) != expectedPlaintext {
		t.Fatalf("decrypted signature mismatch: got %q, want %q", string(decryptedBytes), expectedPlaintext)
	}
}

func TestPayoutClient_AuthRejected_401_403(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprintf("status_%d", code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{"message": "ip not whitelisted or invalid signature", "code": "ip_validation_failed"}`))
			}))
			defer srv.Close()

			client := NewPayoutClient(PayoutConfig{
				ClientID:     "test_cid",
				ClientSecret: "test_sec",
				FundsourceID: "fund_01",
			})
			client.SetBaseOverride(srv.URL)

			_, err := client.GetBatchTransferStatus(context.Background(), "batch_1")
			if err == nil {
				t.Fatalf("expected error for status %d, got nil", code)
			}
			if !errors.Is(err, ErrPayoutAuthRejected) {
				t.Fatalf("expected ErrPayoutAuthRejected, got %v", err)
			}
			if !strings.Contains(err.Error(), "ip_validation_failed") {
				t.Fatalf("expected response body error code in error message, got %v", err)
			}
		})
	}
}

func TestPayoutClient_GetBeneficiaryAuthErrorDoesNotLeakBody(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprintf("status_%d", code), func(t *testing.T) {
			const secretMarker = "private-beneficiary-account-123456"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/beneficiary" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{"code":"ip_validation_failed","message":"invalid credentials","account":"` + secretMarker + `"}`))
			}))
			defer srv.Close()

			client := NewPayoutClient(PayoutConfig{
				ClientID: "test_cid", ClientSecret: "test_sec", FundsourceID: "fund_01",
			})
			client.SetBaseOverride(srv.URL)

			_, err := client.GetBeneficiary(context.Background(), "beneficiary_1")
			if err == nil {
				t.Fatal("expected authentication error")
			}
			if !errors.Is(err, ErrPayoutAuthRejected) {
				t.Fatalf("expected ErrPayoutAuthRejected, got %v", err)
			}
			if strings.Contains(err.Error(), secretMarker) || strings.Contains(err.Error(), "invalid credentials") {
				t.Fatalf("provider response body leaked through error: %v", err)
			}
			if !strings.Contains(err.Error(), "ip_validation_failed") {
				t.Fatalf("expected safe provider error code in error, got %v", err)
			}
		})
	}
}

func TestPayoutSignature_FailClosedWhenSigningFails(t *testing.T) {
	// 1. AuthMode is signature, but PublicKey is nil -> Must fail closed immediately
	cfgMissingKey := PayoutConfig{
		ClientID:     "CF_CLIENT_123",
		ClientSecret: "mock_secret",
		FundsourceID: "fund_01",
		AuthMode:     "signature",
		PublicKey:    nil,
	}
	client := NewPayoutClient(cfgMissingKey)
	serverReached := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverReached = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	client.SetBaseOverride(srv.URL)

	_, err := client.GetBatchTransferStatus(context.Background(), "batch_fail")
	if err == nil {
		t.Fatal("expected error when public key is nil in signature mode, got nil")
	}
	if serverReached {
		t.Fatal("expected request NOT to be dispatched when signature generation fails")
	}
}

func TestPayout_Malformed2xxFailClosed(t *testing.T) {
	cfg := PayoutConfig{
		ClientID:     "CF_CLIENT_123",
		ClientSecret: "mock_secret",
		FundsourceID: "fund_01",
		AuthMode:     "bearer",
	}

	t.Run("GetBatchTransferStatus_MissingCFBatchTransferID", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"batch_transfer_id": "batch_abc",
				"status":            "SUCCESS",
			})
		}))
		defer srv.Close()

		client := NewPayoutClient(cfg)
		client.SetBaseOverride(srv.URL)

		_, err := client.GetBatchTransferStatus(context.Background(), "batch_abc")
		if err == nil {
			t.Fatal("expected error for malformed 2xx status response, got nil")
		}
		if !errors.Is(err, ErrDispatchUnknown) {
			t.Fatalf("expected ErrDispatchUnknown, got: %v", err)
		}
	})

	t.Run("GetBatchTransferStatus_MismatchedBatchTransferID", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"batch_transfer_id":    "batch_different",
				"cf_batch_transfer_id": "cf_123",
				"status":               "SUCCESS",
			})
		}))
		defer srv.Close()

		client := NewPayoutClient(cfg)
		client.SetBaseOverride(srv.URL)

		_, err := client.GetBatchTransferStatus(context.Background(), "batch_expected")
		if err == nil {
			t.Fatal("expected error for mismatched batch transfer id, got nil")
		}
		if !errors.Is(err, ErrDispatchUnknown) {
			t.Fatalf("expected ErrDispatchUnknown, got: %v", err)
		}
	})

	t.Run("RequestBatchTransfer_MissingCFBatchTransferID", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"batch_transfer_id": "batch_xyz",
				"status":            "RECEIVED",
			})
		}))
		defer srv.Close()

		client := NewPayoutClient(cfg)
		client.SetBaseOverride(srv.URL)

		_, err := client.RequestBatchTransfer(context.Background(), BatchTransferRequest{
			BatchTransferID: "batch_xyz",
			Transfers: []BatchTransferEntry{
				{TransferID: "tr_1", TransferAmount: "100.00", TransferMode: "banktransfer"},
			},
		})
		if err == nil {
			t.Fatal("expected error for malformed 2xx request batch transfer response, got nil")
		}
		if !errors.Is(err, ErrDispatchUnknown) {
			t.Fatalf("expected ErrDispatchUnknown, got: %v", err)
		}
	})
}

func TestGetTransferStatus_Contract(t *testing.T) {
	cfg := PayoutConfig{
		ClientID:     "test_cid",
		ClientSecret: "test_sec",
		FundsourceID: "fund_01",
	}

	t.Run("exact method, path, query parameter, and response decoding", func(t *testing.T) {
		const targetTransferID = "tr_123/abc?x=1"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Fatalf("expected GET method, got %s", r.Method)
			}
			if r.URL.Path != "/transfers" {
				t.Fatalf("expected path /transfers, got %s", r.URL.Path)
			}
			if got := r.URL.Query().Get("transfer_id"); got != targetTransferID {
				t.Fatalf("expected transfer_id=%q, got %q (raw query: %s)", targetTransferID, got, r.URL.RawQuery)
			}
			if r.Header.Get("x-client-id") != "test_cid" || r.Header.Get("x-api-version") != "2024-01-01" {
				http.Error(w, "bad auth headers", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{
				"transfer_id": %q,
				"cf_transfer_id": "cf_tr_999",
				"status": "SUCCESS",
				"status_code": "COMPLETED",
				"status_description": "Transfer completed",
				"transfer_amount": 12345.67,
				"transfer_utr": "UTR987654321",
				"acknowledged_at": "2026-11-25T10:00:00Z"
			}`, targetTransferID)
		}))
		defer srv.Close()

		client := NewPayoutClient(cfg)
		client.SetBaseOverride(srv.URL)

		item, err := client.GetTransferStatus(context.Background(), targetTransferID)
		if err != nil {
			t.Fatalf("GetTransferStatus returned error: %v", err)
		}
		if item.TransferID != targetTransferID {
			t.Fatalf("expected transfer_id %q, got %q", targetTransferID, item.TransferID)
		}
		if item.CFTransferID != "cf_tr_999" {
			t.Fatalf("expected cf_transfer_id cf_tr_999, got %q", item.CFTransferID)
		}
		if item.Status != "SUCCESS" || item.StatusCode != "COMPLETED" {
			t.Fatalf("unexpected status: %s / %s", item.Status, item.StatusCode)
		}
		if item.UTR == nil || *item.UTR != "UTR987654321" {
			t.Fatalf("expected UTR UTR987654321, got %v", item.UTR)
		}
		paise, err := item.AmountPaise()
		if err != nil {
			t.Fatalf("AmountPaise returned error: %v", err)
		}
		if paise != 1234567 {
			t.Fatalf("expected 1234567 paise, got %d", paise)
		}
	})

	t.Run("AmountPaise uses exact decimal arithmetic without float drift", func(t *testing.T) {
		item := TransferStatusItem{TransferAmount: json.Number("90071992547409.93")}
		paise, err := item.AmountPaise()
		if err != nil {
			t.Fatalf("AmountPaise failed: %v", err)
		}
		if paise != 9007199254740993 {
			t.Fatalf("expected exact 9007199254740993, got %d", paise)
		}
	})
}

func TestRequestBatchTransferV2_InternalSafetyCaps(t *testing.T) {
	makeTransfers := func(n int) []BatchTransferEntry {
		items := make([]BatchTransferEntry, n)
		for i := range items {
			items[i] = BatchTransferEntry{
				TransferID:     fmt.Sprintf("tr_%d", i),
				TransferAmount: json.Number("100.00"),
				TransferMode:   "banktransfer",
				FundsourceID:   "fund_01",
				BeneficiaryDetails: TransferBeneficiaryDetails{
					BeneficiaryID: "bene_1",
				},
			}
		}
		return items
	}

	cases := []struct {
		name          string
		env           string
		batchMaxItems int
		count         int
		wantRejected  bool
	}{
		{name: "sandbox_at_default_1000_allowed", env: "sandbox", count: 1000, wantRejected: false},
		{name: "sandbox_over_default_1001_rejected", env: "sandbox", count: 1001, wantRejected: true},
		{name: "production_at_default_5000_allowed", env: "production", count: 5000, wantRejected: false},
		{name: "production_over_default_5001_rejected", env: "production", count: 5001, wantRejected: true},
		{name: "configured_override_at_limit_allowed", env: "sandbox", batchMaxItems: 2, count: 2, wantRejected: false},
		{name: "configured_override_over_limit_rejected", env: "sandbox", batchMaxItems: 2, count: 3, wantRejected: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"batch_transfer_id":"batch_1","cf_batch_transfer_id":"cf_b1","status":"RECEIVED"}`))
			}))
			defer srv.Close()

			client := NewPayoutClient(PayoutConfig{
				ClientID:      "test_cid",
				ClientSecret:  "test_sec",
				FundsourceID:  "fund_01",
				Env:           tc.env,
				BatchMaxItems: tc.batchMaxItems,
			})
			client.SetBaseOverride(srv.URL)

			_, err := client.RequestBatchTransfer(context.Background(), BatchTransferRequest{
				BatchTransferID: "batch_1",
				Transfers:       makeTransfers(tc.count),
			})
			if tc.wantRejected {
				if err == nil {
					t.Fatalf("expected error for count %d", tc.count)
				}
				if called {
					t.Fatalf("provider should not be called when internal safety limit is exceeded")
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error for count %d: %v", tc.count, err)
				}
				if !called {
					t.Fatalf("expected provider to be called for count %d", tc.count)
				}
			}
		})
	}
}
