package kyc_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	kycsvc "github.com/pg-cashflow/pg-go/internal/kyc"
)

type c3FakeRepo struct {
	*fakeRepo
}

func (r *c3FakeRepo) SubmitManualReviewWithCandidatesTx(ctx context.Context, id uuid.UUID, maskedUID, identityHash string, hashKeyVersion int16, candidates []domain.IdentityHashCandidate, ocrData, docURL string, docBytes []byte, docContentType string, actor string, docType string, leaseToken ...uuid.UUID) (*domain.KYCVerification, error) {
	var prevVendorRef string
	var prevCFRef *string
	var prevTenantID uuid.UUID
	var prevMethod domain.KYCMethod
	if r.verification != nil {
		prevVendorRef = r.verification.VendorReferenceID
		prevCFRef = r.verification.CFReferenceID
		prevTenantID = r.verification.TenantID
		prevMethod = r.verification.Method
	}
	v, err := r.fakeRepo.SubmitManualReviewWithCandidatesTx(ctx, id, maskedUID, identityHash, hashKeyVersion, candidates, ocrData, docURL, docBytes, docContentType, actor, docType, leaseToken...)
	if err != nil {
		return nil, err
	}
	if r.verification != nil {
		if r.verification.VendorReferenceID == "" {
			r.verification.VendorReferenceID = prevVendorRef
		}
		if r.verification.CFReferenceID == nil {
			r.verification.CFReferenceID = prevCFRef
		}
		if r.verification.TenantID == uuid.Nil {
			r.verification.TenantID = prevTenantID
		}
		if r.verification.Method == "" {
			r.verification.Method = prevMethod
		}
		cp := *r.verification
		v = &cp
	}
	return v, nil
}

type c3InboxStore struct {
	items        map[int64]*kycsvc.KYCInboxItem
	pendingOrder []int64
	processedIDs []int64
	failedIDs    map[int64]string
	repo         *fakeRepo
}

func newC3InboxStore() *c3InboxStore {
	return &c3InboxStore{
		items:     make(map[int64]*kycsvc.KYCInboxItem),
		failedIDs: make(map[int64]string),
	}
}

func (s *c3InboxStore) enqueue(item *kycsvc.KYCInboxItem) {
	s.items[item.ID] = item
	s.pendingOrder = append(s.pendingOrder, item.ID)
}

func (s *c3InboxStore) ListPendingInboxIDs(_ context.Context, limit int) ([]int64, error) {
	now := time.Now().UTC()
	var out []int64
	for _, id := range s.pendingOrder {
		it := s.items[id]
		if it == nil {
			continue
		}
		eligible := (it.ProcessingStatus == "received" || it.ProcessingStatus == "failed") &&
			(it.NextRetryAt == nil || !it.NextRetryAt.After(now))
		if eligible {
			out = append(out, id)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

// LockAndClaimInboxTx mirrors the production claim predicate in
// internal/postgres/kyc_inbox_repo.go:71-81:
// only 'received'/'failed' with due next_retry_at, or 'processing' with an
// expired lease may be claimed. Terminal states ('processed', 'duplicate',
// 'dead_letter') are never reclaimable.
func (s *c3InboxStore) LockAndClaimInboxTx(_ context.Context, _ pgx.Tx, id int64, lease time.Duration) (*kycsvc.KYCInboxItem, error) {
	it, ok := s.items[id]
	if !ok {
		return nil, nil
	}
	now := time.Now().UTC()
	eligibleStatus := (it.ProcessingStatus == "received" || it.ProcessingStatus == "failed") &&
		(it.NextRetryAt == nil || !it.NextRetryAt.After(now))
	expiredLease := it.ProcessingStatus == "processing" &&
		it.LeaseExpiresAt != nil && !it.LeaseExpiresAt.After(now)
	if !eligibleStatus && !expiredLease {
		return nil, nil
	}
	it.Attempts++
	it.ProcessingStatus = "processing"
	tok := uuid.New().String()
	it.ClaimToken = &tok
	exp := now.Add(lease)
	it.LeaseExpiresAt = &exp
	cp := *it
	return &cp, nil
}

func (s *c3InboxStore) MarkInboxProcessedTx(_ context.Context, _ pgx.Tx, id int64, claimToken string) error {
	it, ok := s.items[id]
	if !ok || it.ProcessingStatus != "processing" || it.ClaimToken == nil || *it.ClaimToken != claimToken {
		return kycsvc.ErrLeaseLost
	}
	it.ProcessingStatus = "processed"
	it.ClaimToken = nil
	it.LeaseExpiresAt = nil
	now := time.Now().UTC()
	it.ProcessedAt = &now
	s.processedIDs = append(s.processedIDs, id)
	return nil
}

func (s *c3InboxStore) MarkInboxFailedTx(_ context.Context, _ pgx.Tx, id int64, claimToken string, errStr string, nextRetry time.Time) error {
	it, ok := s.items[id]
	if !ok || it.ProcessingStatus != "processing" || it.ClaimToken == nil || *it.ClaimToken != claimToken {
		return kycsvc.ErrLeaseLost
	}
	it.ProcessingStatus = "failed"
	it.ErrorMessage = &errStr
	it.NextRetryAt = &nextRetry
	it.ClaimToken = nil
	it.LeaseExpiresAt = nil
	s.failedIDs[id] = errStr
	return nil
}

func (s *c3InboxStore) MarkInboxDeadLetterTx(_ context.Context, _ pgx.Tx, id int64, claimToken string, errStr string) error {
	it, ok := s.items[id]
	if !ok || it.ProcessingStatus != "processing" || it.ClaimToken == nil || *it.ClaimToken != claimToken {
		return kycsvc.ErrLeaseLost
	}
	it.ProcessingStatus = "dead_letter"
	it.ErrorMessage = &errStr
	it.ClaimToken = nil
	it.LeaseExpiresAt = nil
	now := time.Now().UTC()
	it.ProcessedAt = &now
	return nil
}

func (s *c3InboxStore) GetVerificationForUpdate(_ context.Context, _ pgx.Tx, verificationID, refID string) (*domain.KYCVerification, error) {
	if s.repo == nil || s.repo.verification == nil {
		return nil, nil
	}
	v := s.repo.verification
	if (verificationID != "" && v.VendorReferenceID == verificationID) ||
		(refID != "" && v.CFReferenceID != nil && *v.CFReferenceID == refID) {
		return v, nil
	}
	return nil, nil
}

func (s *c3InboxStore) ApplyVerificationWebhookTx(_ context.Context, _ pgx.Tx, _ *domain.KYCVerification, _ string) error {
	return nil
}

type countingC3Cashfree struct {
	*fakeCashfree
	docFetchCalls int
	statusCalls   int
}

func (c *countingC3Cashfree) GetDigiLockerStatus(ctx context.Context, verificationID string) (*cashfree.DigiLockerStatusResult, error) {
	c.statusCalls++
	return c.fakeCashfree.GetDigiLockerStatus(ctx, verificationID)
}

func (c *countingC3Cashfree) GetDigiLockerAadhaar(ctx context.Context, verificationID string) (*cashfree.DigiLockerAadhaar, error) {
	c.docFetchCalls++
	return c.fakeCashfree.GetDigiLockerAadhaar(ctx, verificationID)
}

func signC3Webhook(secret, ts, raw string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write([]byte(raw))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func hashC3Event(ts, raw string) string {
	h := sha256.New()
	h.Write([]byte(ts))
	h.Write([]byte{':'})
	h.Write([]byte(raw))
	return hex.EncodeToString(h.Sum(nil))
}

// TestC3TEST01_RealServiceAndInboxWorker_DifferentTimestampsIdempotent exercises
// the real kyc.Service and real kyc.KYCInboxWorker together across two valid
// signed webhook deliveries of the same logical event with distinct timestamps
// (producing distinct transport event hashes), plus an explicit worker retry.
func TestC3TEST01_RealServiceAndInboxWorker_DifferentTimestampsIdempotent(t *testing.T) {
	const webhookSecret = "c3_test01_kyc_webhook_secret"
	tenantID := uuid.New()
	verifID := uuid.New()
	vendorRef := "cf_dgl_c3test01"
	cfRef := "cf_ref_c3test01"

	repo := &c3FakeRepo{
		fakeRepo: &fakeRepo{
			tenantName: "Ravi Kumar",
			verification: &domain.KYCVerification{
				ID:                verifID,
				TenantID:          tenantID,
				VendorReferenceID: vendorRef,
				CFReferenceID:     &cfRef,
				Status:            domain.KYCStatusPending,
				Method:            domain.KYCMethodDigiLocker,
			},
		},
	}
	cf := &countingC3Cashfree{
		fakeCashfree: &fakeCashfree{
			digiLockerStatus: &cashfree.DigiLockerStatusResult{
				VerificationID:  vendorRef,
				ReferenceID:     cfRef,
				Status:          cashfree.DigiLockerAuthenticated,
				EAadhaar:        "Y",
				DocumentConsent: []string{"AADHAAR"},
			},
			digiLockerDoc: &cashfree.DigiLockerAadhaar{
				VerificationID: vendorRef,
				ReferenceID:    cfRef,
				Status:         cashfree.DigiLockerDocSuccess,
				Name:           "Ravi Kumar",
				DOB:            "12-05-1996",
				Gender:         "M",
				MaskedUID:      "xxxxxxxx8888",
			},
		},
	}

	realSvc := kycsvc.NewService(repo, cf, kycsvc.Config{
		IdentitySecret:           "test-secret-key",
		HashKeyVersion:           1,
		VerificationValidityDays: 365,
	})
	inbox := newC3InboxStore()
	inbox.repo = repo.fakeRepo
	worker := kycsvc.NewKYCInboxWorker(nil, inbox, realSvc)

	rawPayload := fmt.Sprintf(`{"type":%q,"data":{"verification_id":%q,"reference_id":%q,"status":"AUTHENTICATED"}}`,
		domain.WebhookEventDigiLockerSuccess, vendorRef, cfRef)
	now := time.Now().UTC()
	ts1 := fmt.Sprintf("%d", now.Add(-15*time.Second).Unix())
	ts2 := fmt.Sprintf("%d", now.Unix())

	// Both deliveries MUST pass Cashfree HMAC and 300s timestamp verification.
	for i, ts := range []string{ts1, ts2} {
		sig := signC3Webhook(webhookSecret, ts, rawPayload)
		if !cashfree.VerifyWebhookHMAC(webhookSecret, ts, rawPayload, sig) {
			t.Fatalf("delivery %d HMAC verification failed", i+1)
		}
		if err := cashfree.VerifyWebhookTimestamp(ts, 300, now); err != nil {
			t.Fatalf("delivery %d timestamp verification failed: %v", i+1, err)
		}
	}

	h1 := hashC3Event(ts1, rawPayload)
	h2 := hashC3Event(ts2, rawPayload)
	if h1 == h2 {
		t.Fatal("expected distinct transport event hashes for different webhook timestamps")
	}

	evType := domain.WebhookEventDigiLockerSuccess
	status := "AUTHENTICATED"
	opPayload, _ := json.Marshal(map[string]any{
		"verification_id": vendorRef,
		"reference_id":    cfRef,
		"event":           evType,
		"status":          status,
	})
	inbox.enqueue(&kycsvc.KYCInboxItem{
		ID:               1,
		Provider:         "cashfree",
		EventHash:        h1,
		EventTimestamp:   ts1,
		VerificationID:   &vendorRef,
		ReferenceID:      &cfRef,
		EventType:        &evType,
		Status:           &status,
		Payload:          opPayload,
		ProcessingStatus: "received",
		MaxAttempts:      5,
		ReceivedAt:       now.Add(-15 * time.Second),
	})
	inbox.enqueue(&kycsvc.KYCInboxItem{
		ID:               2,
		Provider:         "cashfree",
		EventHash:        h2,
		EventTimestamp:   ts2,
		VerificationID:   &vendorRef,
		ReferenceID:      &cfRef,
		EventType:        &evType,
		Status:           &status,
		Payload:          opPayload,
		ProcessingStatus: "received",
		MaxAttempts:      5,
		ReceivedAt:       now,
	})

	processed, err := worker.ProcessBatch(context.Background(), 10)
	if err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}
	if processed != 2 {
		t.Fatalf("expected both inbox items handled safely, got processed=%d", processed)
	}
	if inbox.items[1].ProcessingStatus != "processed" || inbox.items[2].ProcessingStatus != "processed" {
		t.Fatalf("expected both inbox items processed, got %q and %q",
			inbox.items[1].ProcessingStatus, inbox.items[2].ProcessingStatus)
	}

	// Already-processed item 2 MUST NOT be reclaimable (matches production WHERE clause).
	attemptsBefore := inbox.items[2].Attempts
	if err := worker.ProcessSingleItem(context.Background(), 2); err != nil {
		t.Fatalf("ProcessSingleItem(processed 2): %v", err)
	}
	if inbox.items[2].Attempts != attemptsBefore {
		t.Fatalf("processed item 2 must not be reclaimed: attempts %d -> %d", attemptsBefore, inbox.items[2].Attempts)
	}

	// Failed-item retry scenario: an eligible 'failed' delivery with an expired next_retry_at
	// IS reclaimed by the worker and processed idempotently through real kyc.Service.
	retryAt := now.Add(-1 * time.Second)
	ts3 := fmt.Sprintf("%d", now.Add(-5*time.Second).Unix())
	inbox.enqueue(&kycsvc.KYCInboxItem{
		ID:               3,
		Provider:         "cashfree",
		EventHash:        hashC3Event(ts3, rawPayload),
		EventTimestamp:   ts3,
		VerificationID:   &vendorRef,
		ReferenceID:      &cfRef,
		EventType:        &evType,
		Status:           &status,
		Payload:          opPayload,
		ProcessingStatus: "failed",
		Attempts:         1,
		MaxAttempts:      5,
		NextRetryAt:      &retryAt,
		ReceivedAt:       now.Add(-5 * time.Second),
	})
	if err := worker.ProcessSingleItem(context.Background(), 3); err != nil {
		t.Fatalf("retry failed item 3: %v", err)
	}
	if inbox.items[3].ProcessingStatus != "processed" {
		t.Fatalf("expected failed retry item 3 to finish processed, got %q", inbox.items[3].ProcessingStatus)
	}
	if inbox.items[3].Attempts != 2 {
		t.Fatalf("expected failed retry item 3 attempts=2, got %d", inbox.items[3].Attempts)
	}

	if repo.verification.Status != domain.KYCStatusPendingManualReview {
		t.Fatalf("expected final status %s, got %s", domain.KYCStatusPendingManualReview, repo.verification.Status)
	}
	if cf.docFetchCalls != 1 {
		t.Fatalf("expected exactly 1 Cashfree document retrieval, got %d", cf.docFetchCalls)
	}
	if repo.submitManualReviewCalls != 1 {
		t.Fatalf("expected exactly 1 manual review submission, got %d", repo.submitManualReviewCalls)
	}
	if len(inbox.failedIDs) != 0 {
		t.Fatalf("expected 0 failed inbox items, got %v", inbox.failedIDs)
	}
}
