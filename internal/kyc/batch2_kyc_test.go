package kyc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type batch2KYCRepoStub struct {
	KYCRepo
	consent           *domain.KYCConsent
	pending           *domain.KYCVerification
	failCalls         int
	markUnknownCalls  int
	expireCalls       int
	manualReviewCalls int
	lastLeaseTokens   []uuid.UUID
	leaseToken        uuid.UUID
}

func (r *batch2KYCRepoStub) GetActiveConsentByTenant(_ context.Context, tenantID uuid.UUID) (*domain.KYCConsent, error) {
	if r.consent != nil {
		return r.consent, nil
	}
	return &domain.KYCConsent{ID: uuid.New(), TenantID: tenantID, Purpose: "aadhaar_kyc"}, nil
}

func (r *batch2KYCRepoStub) GetActiveVerificationByTenant(_ context.Context, _ uuid.UUID) (*domain.KYCVerification, error) {
	return nil, domain.ErrVerificationNotFound
}

func (r *batch2KYCRepoStub) GetTenantName(_ context.Context, _ uuid.UUID) (string, error) {
	return "Test Tenant", nil
}

func (r *batch2KYCRepoStub) TryAcquireInFlightLockWithToken(_ context.Context, _ uuid.UUID, token uuid.UUID, _ time.Duration) (bool, error) {
	r.leaseToken = token
	return true, nil
}

func (r *batch2KYCRepoStub) ReleaseInFlightLockWithToken(_ context.Context, _ uuid.UUID, _ uuid.UUID) error {
	return nil
}

func (r *batch2KYCRepoStub) InitiateVerificationTx(_ context.Context, tenantID, consentID uuid.UUID, method domain.KYCMethod, _, vendorRefID, _ string) (*domain.KYCVerification, error) {
	v := &domain.KYCVerification{
		ID:                uuid.New(),
		TenantID:          tenantID,
		ConsentID:         consentID,
		Method:            method,
		Status:            domain.KYCStatusPending,
		VendorReferenceID: vendorRefID,
		CreatedAt:         time.Now().UTC(),
	}
	r.pending = v
	return v, nil
}

func (r *batch2KYCRepoStub) MarkRequestUnknownTx(_ context.Context, _ uuid.UUID, _ string, _ string, leaseToken ...uuid.UUID) error {
	r.markUnknownCalls++
	if len(leaseToken) > 0 {
		r.lastLeaseTokens = append(r.lastLeaseTokens, leaseToken[0])
	}
	return nil
}

func (r *batch2KYCRepoStub) FailVerificationTx(_ context.Context, _ uuid.UUID, _ string, _ string, leaseToken ...uuid.UUID) error {
	r.failCalls++
	if len(leaseToken) > 0 {
		r.lastLeaseTokens = append(r.lastLeaseTokens, leaseToken[0])
	}
	return nil
}

func (r *batch2KYCRepoStub) ExpireVerificationTx(_ context.Context, _ uuid.UUID, _ string, _ string, leaseToken ...uuid.UUID) error {
	r.expireCalls++
	if len(leaseToken) > 0 {
		r.lastLeaseTokens = append(r.lastLeaseTokens, leaseToken[0])
	}
	return nil
}

func (r *batch2KYCRepoStub) ListRequestUnknownVerifications(_ context.Context, _ int) ([]*domain.KYCVerification, error) {
	return nil, nil
}

func (r *batch2KYCRepoStub) UpdateVerificationPendingManualReviewTx(_ context.Context, _ uuid.UUID, _, _, _, _ string, _ []byte, _ string, _ bool, _ domain.DocumentType, _ string, _ ...uuid.UUID) error {
	r.manualReviewCalls++
	return nil
}

type batch2CashfreeKYCStub struct {
	CashfreeKYCClient
	uploadErr error
	dlErr     error
}

func (c *batch2CashfreeKYCStub) UploadDocument(_ context.Context, _ io.Reader, _, _ string, _ ...string) (*cashfree.SmartOCRResponse, error) {
	return nil, c.uploadErr
}

func (c *batch2CashfreeKYCStub) CreateDigiLockerURL(_ context.Context, _ cashfree.CreateDigiLockerURLInput) (*cashfree.DigiLockerSession, error) {
	return nil, c.dlErr
}

func TestBatch2_C301_AmbiguousOCRDoesNotEscalateToManualReviewWithoutDocument(t *testing.T) {
	repo := &batch2KYCRepoStub{}
	rec := NewKYCReconciler(repo, nil, nil)
	v := &domain.KYCVerification{
		ID:        uuid.New(),
		TenantID:  uuid.New(),
		Method:    domain.KYCMethodOCR,
		Status:    domain.KYCStatusRequestUnknown,
		CreatedAt: time.Now().UTC().Add(-3 * time.Hour),
	}
	if err := rec.reconcileDocumentUpload(context.Background(), v, time.Now().UTC(), "reconciler", uuid.New()); err != nil {
		t.Fatalf("reconcileDocumentUpload error: %v", err)
	}
	if repo.manualReviewCalls > 0 {
		t.Fatalf("C3-01: expected 0 manualReviewCalls when no document evidence was retained, got %d", repo.manualReviewCalls)
	}
	if repo.expireCalls != 1 {
		t.Fatalf("C3-01: expected 1 expireCalls for safe resubmission, got %d", repo.expireCalls)
	}
}

func TestBatch2_C302_ProviderAuthAndRateLimitNotAttributedToApplicant(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			repo := &batch2KYCRepoStub{}
			cf := &batch2CashfreeKYCStub{
				uploadErr: &cashfree.APIError{StatusCode: status},
				dlErr:     &cashfree.APIError{StatusCode: status},
			}
			svc := NewService(repo, cf, Config{})

			jpeg := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, make([]byte, 128)...)
			_, err := svc.VerifyDocument(context.Background(), uuid.New(), bytes.NewReader(jpeg), "aadhaar.jpg", "image/jpeg", "aadhaar", "tenant")
			if err == nil {
				t.Fatal("expected error")
			}
			if repo.failCalls > 0 {
				t.Fatalf("C3-02: provider %d must not call FailVerificationTx (applicant failure), got %d", status, repo.failCalls)
			}
			if !errors.Is(err, ErrProviderUnavailable) {
				t.Fatalf("C3-02: expected ErrProviderUnavailable for provider %d, got %v", status, err)
			}
		})
	}
}

func TestBatch2_C307_OCRFailurePathsPassLeaseToken(t *testing.T) {
	repo := &batch2KYCRepoStub{}
	cf := &batch2CashfreeKYCStub{
		uploadErr: errors.New("connection reset by peer"),
	}
	svc := NewService(repo, cf, Config{})

	jpeg := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, make([]byte, 128)...)
	_, _ = svc.VerifyDocument(context.Background(), uuid.New(), bytes.NewReader(jpeg), "aadhaar.jpg", "image/jpeg", "aadhaar", "tenant")
	if len(repo.lastLeaseTokens) == 0 || repo.lastLeaseTokens[0] == uuid.Nil || repo.lastLeaseTokens[0] != repo.leaseToken {
		t.Fatalf("C3-07: expected MarkRequestUnknownTx to receive lease token %s, got %v", repo.leaseToken, repo.lastLeaseTokens)
	}
}
