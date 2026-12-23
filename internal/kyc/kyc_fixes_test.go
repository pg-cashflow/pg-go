package kyc_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	kycsvc "github.com/pg-cashflow/pg-go/internal/kyc"
)

func newDurableTestService(repo kycsvc.KYCRepo, cf kycsvc.CashfreeKYCClient) *kycsvc.Service {
	return kycsvc.NewService(repo, cf, kycsvc.Config{
		IdentitySecret:           "test-secret-key",
		HashKeyVersion:           1,
		VerificationValidityDays: 365,
	})
}

// countingCashfree tracks exact call counts to GetDigiLockerStatus and GetDigiLockerAadhaar.
type countingCashfree struct {
	fakeCashfree
	statusCalls atomic.Int32
	docCalls    atomic.Int32
	docDelayFn  func()
}

func (c *countingCashfree) GetDigiLockerStatus(ctx context.Context, verificationID string) (*cashfree.DigiLockerStatusResult, error) {
	c.statusCalls.Add(1)
	return c.fakeCashfree.GetDigiLockerStatus(ctx, verificationID)
}

func (c *countingCashfree) GetDigiLockerAadhaar(ctx context.Context, verificationID string) (*cashfree.DigiLockerAadhaar, error) {
	c.docCalls.Add(1)
	if c.docDelayFn != nil {
		c.docDelayFn()
	}
	return c.fakeCashfree.GetDigiLockerAadhaar(ctx, verificationID)
}

// durableFetchFakeRepo wraps fakeRepo and implements digiLockerDocFetchRepo with mutex-guarded
// atomic one-shot claim semantics mirroring migrations/175_kyc_digilocker_doc_fetch_state.sql.
type durableFetchFakeRepo struct {
	*fakeRepo
	mu               sync.Mutex
	fetchStatus      domain.DigiLockerDocFetchStatus
	claimID          uuid.UUID
	failureCode      string
	claimWins        int
	tenantNameErr    error
	failPersistCount int
	persistAttempts  int
}

func (r *durableFetchFakeRepo) GetTenantName(_ context.Context, _ uuid.UUID) (string, error) {
	if r.tenantNameErr != nil {
		return "", r.tenantNameErr
	}
	return r.tenantName, nil
}

func (r *durableFetchFakeRepo) SubmitManualReviewAndMarkFetchedTx(
	_ context.Context,
	verificationID uuid.UUID,
	claimID uuid.UUID,
	maskedUID, identityHash string,
	hashKeyVersion int16,
	_ []domain.IdentityHashCandidate,
	ocrData string,
	_ []byte,
	_ string,
	_ string,
) (*domain.KYCVerification, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.persistAttempts++
	if r.failPersistCount > 0 {
		r.failPersistCount--
		return nil, errors.New("simulated db write error")
	}
	if r.verification == nil || r.verification.ID != verificationID {
		return nil, domain.ErrVerificationNotFound
	}
	if r.fetchStatus != domain.DocFetchInFlight || r.claimID != claimID {
		return nil, errors.New("kyc: digilocker doc fetch claim mismatch or no longer in_flight")
	}
	r.verification.Status = domain.KYCStatusPendingManualReview
	r.verification.MaskedUID = &maskedUID
	r.verification.IdentityHash = &identityHash
	r.verification.HashKeyVersion = hashKeyVersion
	r.verification.OCRData = &ocrData
	r.fetchStatus = domain.DocFetchFetched
	r.failureCode = ""
	cp := *r.verification
	return &cp, nil
}

func (r *durableFetchFakeRepo) GetVerificationByVendorRefID(_ context.Context, vendorRefID string) (*domain.KYCVerification, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.getByVendorRefErr != nil {
		return nil, r.getByVendorRefErr
	}
	if r.verification == nil || r.verification.VendorReferenceID != vendorRefID {
		return nil, domain.ErrVerificationNotFound
	}
	cp := *r.verification
	return &cp, nil
}

func newDurableFetchFakeRepo(v *domain.KYCVerification) *durableFetchFakeRepo {
	return &durableFetchFakeRepo{
		fakeRepo:    &fakeRepo{tenantName: "Ravi Kumar", verification: v},
		fetchStatus: domain.DocFetchNotStarted,
	}
}

func (r *durableFetchFakeRepo) ClaimDigiLockerDocFetchTx(_ context.Context, verificationID, claimID uuid.UUID) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.verification == nil || r.verification.ID != verificationID {
		return false, nil
	}
	if r.verification.Status != domain.KYCStatusPending || r.verification.Method != domain.KYCMethodDigiLocker {
		return false, nil
	}
	if r.fetchStatus != domain.DocFetchNotStarted {
		return false, nil
	}
	r.fetchStatus = domain.DocFetchInFlight
	r.claimID = claimID
	r.claimWins++
	return true, nil
}

func (r *durableFetchFakeRepo) CompleteDigiLockerDocFetchTx(_ context.Context, verificationID, claimID uuid.UUID, status domain.DigiLockerDocFetchStatus, failureCode string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.verification == nil || r.verification.ID != verificationID || r.claimID != claimID || r.fetchStatus != domain.DocFetchInFlight {
		return nil
	}
	r.fetchStatus = status
	r.failureCode = failureCode
	return nil
}

func (r *durableFetchFakeRepo) state() (domain.DigiLockerDocFetchStatus, string, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fetchStatus, r.failureCode, r.claimWins
}

// KYC-01: Missing consent, non-Aadhaar consent, and eaadhaar=N must issue ZERO document requests.
func TestKYC01_ConsentAndEAadhaarGate_ZeroDocRequests(t *testing.T) {
	tests := []struct {
		name       string
		status     *cashfree.DigiLockerStatusResult
		wantStatus domain.KYCStatus
		wantReason string
	}{
		{
			name: "missing document_consent",
			status: &cashfree.DigiLockerStatusResult{
				Status:          cashfree.DigiLockerAuthenticated,
				EAadhaar:        "Y",
				DocumentConsent: nil,
			},
			wantStatus: domain.KYCStatusFailed,
			wantReason: "AADHAAR_CONSENT_MISSING",
		},
		{
			name: "non-aadhaar document_consent",
			status: &cashfree.DigiLockerStatusResult{
				Status:          cashfree.DigiLockerAuthenticated,
				EAadhaar:        "Y",
				DocumentConsent: []string{"PAN"},
			},
			wantStatus: domain.KYCStatusFailed,
			wantReason: "AADHAAR_CONSENT_MISSING",
		},
		{
			name: "eaadhaar N",
			status: &cashfree.DigiLockerStatusResult{
				Status:          cashfree.DigiLockerAuthenticated,
				EAadhaar:        "N",
				DocumentConsent: []string{"AADHAAR"},
			},
			wantStatus: domain.KYCStatusFailed,
			wantReason: "EAADHAAR_NOT_AVAILABLE",
		},
		{
			name: "still pending",
			status: &cashfree.DigiLockerStatusResult{
				Status: cashfree.DigiLockerPending,
			},
			wantStatus: domain.KYCStatusPending,
			wantReason: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			verifID := uuid.New()
			vendorRef := "cf_dgl_kyc01_" + uuid.NewString()[:8]
			cfRef := "cf_ref_1"
			tt.status.VerificationID = vendorRef
			tt.status.ReferenceID = cfRef

			repo := newDurableFetchFakeRepo(&domain.KYCVerification{
				ID:                verifID,
				TenantID:          uuid.New(),
				VendorReferenceID: vendorRef,
				CFReferenceID:     &cfRef,
				Status:            domain.KYCStatusPending,
				Method:            domain.KYCMethodDigiLocker,
			})
			cf := &countingCashfree{
				fakeCashfree: fakeCashfree{digiLockerStatus: tt.status},
			}
			svc := newDurableTestService(repo, cf)

			v, err := svc.ProcessDigiLockerCallback(context.Background(), vendorRef, cfRef, domain.WebhookEventDigiLockerSuccess, "", "cashfree:webhook")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cf.docCalls.Load() != 0 {
				t.Fatalf("expected ZERO GetDigiLockerAadhaar calls, got %d", cf.docCalls.Load())
			}
			if v.Status != tt.wantStatus {
				t.Fatalf("expected status %s, got %s", tt.wantStatus, v.Status)
			}
			if tt.wantReason != "" {
				if v.FailureReason == nil || *v.FailureReason != tt.wantReason {
					t.Fatalf("expected failure reason %q, got %v", tt.wantReason, v.FailureReason)
				}
			}
		})
	}
}

// KYC-02: Two simultaneous webhook deliveries issue exactly ONE document request.
func TestKYC02_ConcurrentWebhooks_OneDocRequest(t *testing.T) {
	verifID := uuid.New()
	vendorRef := "cf_dgl_conc"
	cfRef := "cf_ref_conc"

	repo := newDurableFetchFakeRepo(&domain.KYCVerification{
		ID:                verifID,
		TenantID:          uuid.New(),
		VendorReferenceID: vendorRef,
		CFReferenceID:     &cfRef,
		Status:            domain.KYCStatusPending,
		Method:            domain.KYCMethodDigiLocker,
	})
	cf := &countingCashfree{
		fakeCashfree: fakeCashfree{
			digiLockerStatus: &cashfree.DigiLockerStatusResult{
				VerificationID:  vendorRef,
				ReferenceID:     cfRef,
				Status:          cashfree.DigiLockerAuthenticated,
				EAadhaar:        "Y",
				DocumentConsent: []string{"AADHAAR"},
			},
		},
	}
	svc := newDurableTestService(repo, cf)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _ = svc.ProcessDigiLockerCallback(context.Background(), vendorRef, cfRef, domain.WebhookEventDigiLockerSuccess, "", "cashfree:webhook")
		}()
	}
	close(start)
	wg.Wait()

	if cf.docCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 GetDigiLockerAadhaar call across concurrent webhooks, got %d", cf.docCalls.Load())
	}
	st, _, wins := repo.state()
	if wins != 1 {
		t.Fatalf("expected exactly 1 winning claim, got %d", wins)
	}
	if st != domain.DocFetchFetched {
		t.Fatalf("expected doc fetch state fetched, got %s", st)
	}
}

// KYC-02: Ten simultaneous PollDigiLockerStatus calls and repeated polling issue ZERO document requests.
func TestKYC02_PollDigiLockerStatus_NeverRetrievesDocument(t *testing.T) {
	tenantID := uuid.New()
	verifID := uuid.New()
	vendorRef := "cf_dgl_poll"
	cfRef := "cf_ref_poll"

	repo := newDurableFetchFakeRepo(&domain.KYCVerification{
		ID:                verifID,
		TenantID:          tenantID,
		VendorReferenceID: vendorRef,
		CFReferenceID:     &cfRef,
		Status:            domain.KYCStatusPending,
		Method:            domain.KYCMethodDigiLocker,
	})
	cf := &countingCashfree{
		fakeCashfree: fakeCashfree{
			digiLockerStatus: &cashfree.DigiLockerStatusResult{
				VerificationID:  vendorRef,
				ReferenceID:     cfRef,
				Status:          cashfree.DigiLockerAuthenticated,
				EAadhaar:        "Y",
				DocumentConsent: []string{"AADHAAR"},
			},
		},
	}
	svc := newDurableTestService(repo, cf)

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.PollDigiLockerStatus(context.Background(), tenantID, "tenant:poll"); err != nil {
				t.Errorf("unexpected poll error: %v", err)
			}
		}()
	}
	wg.Wait()

	if cf.docCalls.Load() != 0 {
		t.Fatalf("expected ZERO GetDigiLockerAadhaar calls from PollDigiLockerStatus, got %d", cf.docCalls.Load())
	}
}

// KYC-02: HTTP 202 transitions to awaiting_provider and NEVER triggers a second document request.
func TestKYC02_HTTP202_AwaitingProvider_NoSecondRequest(t *testing.T) {
	verifID := uuid.New()
	vendorRef := "cf_dgl_202"
	cfRef := "cf_ref_202"

	repo := newDurableFetchFakeRepo(&domain.KYCVerification{
		ID:                verifID,
		TenantID:          uuid.New(),
		VendorReferenceID: vendorRef,
		CFReferenceID:     &cfRef,
		Status:            domain.KYCStatusPending,
		Method:            domain.KYCMethodDigiLocker,
	})
	cf := &countingCashfree{
		fakeCashfree: fakeCashfree{
			digiLockerStatus: &cashfree.DigiLockerStatusResult{
				VerificationID:  vendorRef,
				ReferenceID:     cfRef,
				Status:          cashfree.DigiLockerAuthenticated,
				EAadhaar:        "Y",
				DocumentConsent: []string{"AADHAAR"},
			},
			digiLockerErr: nil,
		},
	}
	svc := newDurableTestService(repo, &docErrCashfree{
		countingCashfree: cf,
		docErr:           cashfree.ErrDigiLockerPending,
	})

	if _, err := svc.ProcessDigiLockerCallback(context.Background(), vendorRef, cfRef, domain.WebhookEventDigiLockerSuccess, "", "cashfree:webhook"); err != nil {
		t.Fatalf("unexpected error on 202: %v", err)
	}
	// Second webhook delivery must NOT issue another document request.
	if _, err := svc.ProcessDigiLockerCallback(context.Background(), vendorRef, cfRef, domain.WebhookEventDigiLockerSuccess, "", "cashfree:webhook"); err != nil {
		t.Fatalf("unexpected error on duplicate webhook after 202: %v", err)
	}
	if cf.docCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 document request on HTTP 202 + replay, got %d", cf.docCalls.Load())
	}
	st, code, _ := repo.state()
	if st != domain.DocFetchAwaitingProvider || code != "provider_pending_202" {
		t.Fatalf("expected awaiting_provider / provider_pending_202, got %s / %s", st, code)
	}
}

// KYC-02: Transport timeout transitions to outcome_unknown and NEVER re-fetches automatically.
func TestKYC02_Timeout_OutcomeUnknown_NoRefetch(t *testing.T) {
	verifID := uuid.New()
	vendorRef := "cf_dgl_timeout"
	cfRef := "cf_ref_timeout"

	repo := newDurableFetchFakeRepo(&domain.KYCVerification{
		ID:                verifID,
		TenantID:          uuid.New(),
		VendorReferenceID: vendorRef,
		CFReferenceID:     &cfRef,
		Status:            domain.KYCStatusPending,
		Method:            domain.KYCMethodDigiLocker,
	})
	cf := &countingCashfree{
		fakeCashfree: fakeCashfree{
			digiLockerStatus: &cashfree.DigiLockerStatusResult{
				VerificationID:  vendorRef,
				ReferenceID:     cfRef,
				Status:          cashfree.DigiLockerAuthenticated,
				EAadhaar:        "Y",
				DocumentConsent: []string{"AADHAAR"},
			},
		},
	}
	svc := newDurableTestService(repo, &docErrCashfree{
		countingCashfree: cf,
		docErr:           context.DeadlineExceeded,
	})

	_, err := svc.ProcessDigiLockerCallback(context.Background(), vendorRef, cfRef, domain.WebhookEventDigiLockerSuccess, "", "cashfree:webhook")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	// Re-delivery must NOT issue a second document request.
	_, _ = svc.ProcessDigiLockerCallback(context.Background(), vendorRef, cfRef, domain.WebhookEventDigiLockerSuccess, "", "cashfree:webhook")
	if cf.docCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 document request after timeout + replay, got %d", cf.docCalls.Load())
	}
	st, code, _ := repo.state()
	if st != domain.DocFetchOutcomeUnknown || code != "provider_timeout" {
		t.Fatalf("expected outcome_unknown / provider_timeout, got %s / %s", st, code)
	}
}

type docErrCashfree struct {
	*countingCashfree
	docErr error
}

func (d *docErrCashfree) GetDigiLockerAadhaar(_ context.Context, _ string) (*cashfree.DigiLockerAadhaar, error) {
	d.docCalls.Add(1)
	return nil, d.docErr
}

// KYC-02-R1: Tenant name lookup failure spends ZERO claims and issues ZERO document requests.
func TestKYC02R1_TenantNameFailure_ZeroClaimsZeroDocRequests(t *testing.T) {
	verifID := uuid.New()
	vendorRef := "cf_dgl_name_err"
	cfRef := "cf_ref_name_err"
	repo := newDurableFetchFakeRepo(&domain.KYCVerification{
		ID:                verifID,
		TenantID:          uuid.New(),
		VendorReferenceID: vendorRef,
		CFReferenceID:     &cfRef,
		Status:            domain.KYCStatusPending,
		Method:            domain.KYCMethodDigiLocker,
	})
	repo.tenantNameErr = errors.New("db down")
	cf := &countingCashfree{
		fakeCashfree: fakeCashfree{
			digiLockerStatus: &cashfree.DigiLockerStatusResult{
				VerificationID:  vendorRef,
				ReferenceID:     cfRef,
				Status:          cashfree.DigiLockerAuthenticated,
				EAadhaar:        "Y",
				DocumentConsent: []string{"AADHAAR"},
			},
		},
	}
	svc := newDurableTestService(repo, cf)
	if _, err := svc.ProcessDigiLockerCallback(context.Background(), vendorRef, cfRef, domain.WebhookEventDigiLockerSuccess, "", "cashfree:webhook"); err == nil {
		t.Fatal("expected error when tenant name lookup fails")
	}
	st, _, wins := repo.state()
	if wins != 0 || st != domain.DocFetchNotStarted {
		t.Fatalf("expected 0 claims and not_started, got wins=%d state=%s", wins, st)
	}
	if cf.docCalls.Load() != 0 {
		t.Fatalf("expected 0 document requests, got %d", cf.docCalls.Load())
	}
}

// KYC-02-R1: Persistent DB write failure never marks fetched; retries reuse original bytes without re-calling Cashfree.
func TestKYC02R1_PersistenceFailure_NeverMarksFetched_NoExtraProviderCall(t *testing.T) {
	verifID := uuid.New()
	vendorRef := "cf_dgl_persist_fail"
	cfRef := "cf_ref_persist_fail"
	repo := newDurableFetchFakeRepo(&domain.KYCVerification{
		ID:                verifID,
		TenantID:          uuid.New(),
		VendorReferenceID: vendorRef,
		CFReferenceID:     &cfRef,
		Status:            domain.KYCStatusPending,
		Method:            domain.KYCMethodDigiLocker,
	})
	repo.failPersistCount = 5 // fail all 3 bounded attempts
	cf := &countingCashfree{
		fakeCashfree: fakeCashfree{
			digiLockerStatus: &cashfree.DigiLockerStatusResult{
				VerificationID:  vendorRef,
				ReferenceID:     cfRef,
				Status:          cashfree.DigiLockerAuthenticated,
				EAadhaar:        "Y",
				DocumentConsent: []string{"AADHAAR"},
			},
		},
	}
	svc := newDurableTestService(repo, cf)
	if _, err := svc.ProcessDigiLockerCallback(context.Background(), vendorRef, cfRef, domain.WebhookEventDigiLockerSuccess, "", "cashfree:webhook"); err == nil {
		t.Fatal("expected persistence error")
	}
	st, _, _ := repo.state()
	if st == domain.DocFetchFetched {
		t.Fatal("CRITICAL: doc fetch state MUST NOT be marked fetched when evidence persistence failed")
	}
	if cf.docCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 provider call across retries, got %d", cf.docCalls.Load())
	}
	if repo.persistAttempts != 3 {
		t.Fatalf("expected 3 bounded persistence attempts, got %d", repo.persistAttempts)
	}
}

// KYC-02-R1: Transient DB write failure succeeds on retry using original bytes with 1 provider call.
func TestKYC02R1_TransientPersistenceFailure_SucceedsOnRetry(t *testing.T) {
	verifID := uuid.New()
	vendorRef := "cf_dgl_persist_retry"
	cfRef := "cf_ref_persist_retry"
	repo := newDurableFetchFakeRepo(&domain.KYCVerification{
		ID:                verifID,
		TenantID:          uuid.New(),
		VendorReferenceID: vendorRef,
		CFReferenceID:     &cfRef,
		Status:            domain.KYCStatusPending,
		Method:            domain.KYCMethodDigiLocker,
	})
	repo.failPersistCount = 1 // fail once, succeed on retry
	cf := &countingCashfree{
		fakeCashfree: fakeCashfree{
			digiLockerStatus: &cashfree.DigiLockerStatusResult{
				VerificationID:  vendorRef,
				ReferenceID:     cfRef,
				Status:          cashfree.DigiLockerAuthenticated,
				EAadhaar:        "Y",
				DocumentConsent: []string{"AADHAAR"},
			},
		},
	}
	svc := newDurableTestService(repo, cf)
	v, err := svc.ProcessDigiLockerCallback(context.Background(), vendorRef, cfRef, domain.WebhookEventDigiLockerSuccess, "", "cashfree:webhook")
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	if v.Status != domain.KYCStatusPendingManualReview {
		t.Fatalf("expected pending_manual_review, got %s", v.Status)
	}
	st, _, _ := repo.state()
	if st != domain.DocFetchFetched {
		t.Fatalf("expected fetched after atomic commit, got %s", st)
	}
	if cf.docCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 provider call, got %d", cf.docCalls.Load())
	}
	if repo.persistAttempts != 2 {
		t.Fatalf("expected 2 persistence attempts, got %d", repo.persistAttempts)
	}
}
