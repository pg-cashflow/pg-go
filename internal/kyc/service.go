// Package kyc orchestrates the Aadhaar identity verification lifecycle:
// consent recording, UIDAI Aadhaar OTP verification, Cashfree Smart OCR document
// verification, offline Secure QR verification, DPDP consent revocation, and
// duplicate-flag clearance.
//
// ADR-004 invariants enforced here:
//   - A durable pending intent is committed before billable external calls; DB transactions and locks are not held across provider I/O.
//   - Consent must be active before any verification can be initiated or QR verified.
//   - Verification processing is idempotent: terminal-state verifications are no-ops.
package kyc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/aadhaar"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// Sentinel errors surfaced to HTTP handlers for client-safe 4xx responses.
var (
	ErrNoActiveConsent       = errors.New("kyc: no active consent — record consent before initiating verification")
	ErrQRSignatureInvalid    = errors.New("kyc: QR signature verification failed — UIDAI key not configured or payload corrupted")
	ErrQRDataIncomplete      = errors.New("kyc: QR data incomplete — required fields (name, uid) missing")
	ErrCashfreeUnavailable   = errors.New("kyc: verification unavailable — cashfree is not configured")
	ErrInvalidAadhaarNumber  = errors.New("kyc: invalid aadhaar number — must be 12 digits and satisfy Verhoeff checksum")
	ErrInvalidConsentPurpose = errors.New("kyc: invalid or unsupported consent purpose")
	ErrAadhaarOTPDisabled    = errors.New("kyc: aadhaar otp is disabled under ADR-005")
	ErrProviderUnavailable   = errors.New("kyc: verification provider temporarily unavailable")
)

// PermanentError is an interface implemented by errors that represent an
// unrecoverable upstream condition (such as 4xx HTTP responses or corrupt payload)
// where retrying delivery would be futile.
type PermanentError interface {
	error
	IsPermanent() bool
}

// IsPermanentError checks if err or any error in its chain implements PermanentError and returns true.
func IsPermanentError(err error) bool {
	var pe PermanentError
	if errors.As(err, &pe) {
		return pe.IsPermanent()
	}
	return false
}

// KYCRepo is the repository dependency for the service.
// Implemented by *postgres.KYCRepo.
type KYCRepo interface {
	RecordConsent(ctx context.Context, c *domain.KYCConsent, actor string) error
	GetActiveConsentByTenant(ctx context.Context, tenantID uuid.UUID) (*domain.KYCConsent, error)
	RevokeConsent(ctx context.Context, tenantID uuid.UUID, actor string) error

	InitiateVerificationTx(ctx context.Context, tenantID, consentID uuid.UUID, method domain.KYCMethod, vendorName, vendorRefID, actor string) (*domain.KYCVerification, error)
	CompleteVerificationTx(ctx context.Context, verificationID uuid.UUID, maskedUID, identityHash string, isDedupable bool, hashKeyVersion int16, qrStatus *string, nameMismatch bool, attestedPhotoBytes []byte, verifiedAt, expiresAt time.Time, majorityDate *time.Time, actor string, leaseToken ...uuid.UUID) (*domain.KYCVerification, error)
	FailVerificationTx(ctx context.Context, verificationID uuid.UUID, reason, actor string, leaseToken ...uuid.UUID) error
	MarkRequestUnknownTx(ctx context.Context, verificationID uuid.UUID, reason, actor string, leaseToken ...uuid.UUID) error

	GetActiveVerificationByTenant(ctx context.Context, tenantID uuid.UUID) (*domain.KYCVerification, error)
	GetVerificationByVendorRefID(ctx context.Context, vendorRefID string) (*domain.KYCVerification, error)
	GetVerificationByCFReferenceID(ctx context.Context, cfRefID string) (*domain.KYCVerification, error)
	UpdateVendorRefIDTx(ctx context.Context, verificationID uuid.UUID, vendorRefID string) error
	UpdateCFReferenceIDTx(ctx context.Context, verificationID uuid.UUID, cfRefID string) error
	GetLatestVerificationByTenant(ctx context.Context, tenantID uuid.UUID) (*domain.KYCVerification, error)
	ClearDuplicateFlag(ctx context.Context, verificationID uuid.UUID, actor, reason string) error

	ListAuditLogsByTenant(ctx context.Context, tenantID uuid.UUID) ([]domain.KYCAuditLog, error)

	TryAcquireInFlightLock(ctx context.Context, tenantID uuid.UUID, ttl time.Duration) (bool, error)
	ReleaseInFlightLock(ctx context.Context, tenantID uuid.UUID) error
	GetTenantName(ctx context.Context, tenantID uuid.UUID) (string, error)
	GetAttestedPhoto(ctx context.Context, tenantID uuid.UUID) ([]byte, error)

	SubmitManualReviewTx(ctx context.Context, verificationID uuid.UUID, maskedUID, identityHash string, ocrData, documentURL string, documentBytes []byte, documentContentType string, actor string, documentType string, leaseToken ...uuid.UUID) (*domain.KYCVerification, error)
	ApproveManualReviewTx(ctx context.Context, verificationID, propertyID, reviewerID uuid.UUID, actor string) (*domain.KYCVerification, error)
	RejectManualReviewTx(ctx context.Context, verificationID, propertyID, reviewerID uuid.UUID, reason, actor string) (*domain.KYCVerification, error)
	ListPendingReviews(ctx context.Context, propertyID uuid.UUID) ([]domain.KYCVerification, error)
	GetVerificationByID(ctx context.Context, id uuid.UUID) (*domain.KYCVerification, error)
	GetKYCDocument(ctx context.Context, id uuid.UUID) ([]byte, string, error)
	RecordEvidenceAccess(ctx context.Context, tenantID, verificationID uuid.UUID, actor, accessType string) error
	VerifyPropertyOwnership(ctx context.Context, verificationID, propertyID uuid.UUID) (bool, error)
	RecordFailureAndCount(ctx context.Context, tenantID uuid.UUID, method domain.KYCMethod, reasonCode string, windowMinutes int) (int, error)
	CountAndRecordOTPAttemptTx(ctx context.Context, tenantID uuid.UUID, maxAllowed int, window time.Duration) (int, error)
	RefundOTPAttemptTx(ctx context.Context, tenantID uuid.UUID) error
	RecordGuardianConsentTx(ctx context.Context, tenantID uuid.UUID, guardianName, guardianPhone, relation, refID string, actor string) (*domain.Tenant, error)
}

// CashfreeKYCClient is the Cashfree dependency for document OCR and DigiLocker.
// Implemented by *cashfree.Client via CashfreeAdapter.
type CashfreeKYCClient interface {
	UploadDocument(ctx context.Context, fileReader io.Reader, filename string, documentType string, verificationID ...string) (*cashfree.SmartOCRResponse, error)
	UploadAadhaarDocument(ctx context.Context, fileReader io.Reader, filename string) (*cashfree.SmartOCRResponse, error)
	CreateDigiLockerURL(ctx context.Context, in cashfree.CreateDigiLockerURLInput) (*cashfree.DigiLockerSession, error)
	GetDigiLockerStatus(ctx context.Context, verificationID string) (*cashfree.DigiLockerStatusResult, error)
	GetDigiLockerAadhaar(ctx context.Context, verificationID string) (*cashfree.DigiLockerAadhaar, error)
}

// Config holds the invariant configuration for the KYC service.
type Config struct {
	// IdentitySecret is the HMAC-SHA256 key used to compute identity_hash.
	// Must never change for active verifications (rotation requires re-hashing all records).
	IdentitySecret string

	// IdentitySecrets holds all retained versioned HMAC-SHA256 identity secrets keyed by version.
	// When populated, candidate fingerprints are precomputed for every retained version at ingestion
	// so duplicate detection works across key rotations without persisting raw PII.
	IdentitySecrets map[int16]string

	// HashKeyVersion is stored alongside each identity_hash so future rotations
	// can be scoped to records with the old version.
	HashKeyVersion int16

	// VerificationValidityDays is how long a verified record remains valid before
	// the reaper transitions it to 'expired'. Typically 365.
	VerificationValidityDays int

	// DigiLockerVerifyAccountPreflight enables Cashfree's optional account preflight for signup.
	// Keep false: the current initiation API does not accept an explicit DigiLocker mobile number,
	// which Cashfree requires. Do not infer the number from a tenant profile.
	DigiLockerVerifyAccountPreflight bool
}

type digiLockerAccountVerifier interface {
	VerifyDigiLockerAccount(ctx context.Context, in cashfree.VerifyDigiLockerAccountInput) (*cashfree.DigiLockerAccountResult, error)
}

type manualReviewCandidateSubmitter interface {
	SubmitManualReviewWithCandidatesTx(
		ctx context.Context,
		verificationID uuid.UUID,
		maskedUID, identityHash string,
		hashKeyVersion int16,
		candidates []domain.IdentityHashCandidate,
		ocrData, documentURL string,
		documentBytes []byte,
		documentContentType string,
		actor string,
		documentType string,
		leaseToken ...uuid.UUID,
	) (*domain.KYCVerification, error)
}

// digiLockerDocFetchRepo is implemented by *postgres.KYCRepo to enforce durable,
// concurrency-safe, at-most-once DigiLocker document retrieval (KYC-02 / KYC-02-R1).
type digiLockerDocFetchRepo interface {
	ClaimDigiLockerDocFetchTx(ctx context.Context, verificationID, claimID uuid.UUID) (bool, error)
	CompleteDigiLockerDocFetchTx(ctx context.Context, verificationID, claimID uuid.UUID, status domain.DigiLockerDocFetchStatus, failureCode string) error
}

// digiLockerAtomicEvidenceRepo commits encrypted DigiLocker evidence, manual-review status,
// candidate identity hashes, audit log, AND digilocker_doc_fetch_status='fetched' atomically.
type digiLockerAtomicEvidenceRepo interface {
	SubmitManualReviewAndMarkFetchedTx(
		ctx context.Context,
		verificationID uuid.UUID,
		claimID uuid.UUID,
		maskedUID, identityHash string,
		hashKeyVersion int16,
		candidates []domain.IdentityHashCandidate,
		ocrData string,
		documentBytes []byte,
		documentContentType string,
		actor string,
	) (*domain.KYCVerification, error)
}

// Service is the top-level KYC orchestrator.
type Service struct {
	repo                    KYCRepo
	cashfree                CashfreeKYCClient
	cfg                     Config
	onVerificationCompleted func(ctx context.Context, propertyID, tenantID uuid.UUID)
	// docFetchClaims provides an in-process at-most-once fallback only when the repo
	// does not implement digiLockerDocFetchRepo (e.g. unit test stubs).
	docFetchClaims sync.Map
}

// SetOnVerificationCompleted registers a post-verification hook (e.g. to recover held gamification rewards).
func (s *Service) SetOnVerificationCompleted(fn func(ctx context.Context, propertyID, tenantID uuid.UUID)) {
	s.onVerificationCompleted = fn
}

// NewService constructs a ready-to-use KYC service.
func NewService(repo KYCRepo, cashfree CashfreeKYCClient, cfg Config) *Service {
	return &Service{repo: repo, cashfree: cashfree, cfg: cfg}
}

func (s *Service) effectiveKeyRing() (activeVersion int16, activeSecret string, ring map[int16]string) {
	ring = make(map[int16]string)
	for v, sec := range s.cfg.IdentitySecrets {
		if v > 0 && sec != "" {
			ring[v] = sec
		}
	}
	activeVersion = s.cfg.HashKeyVersion
	if activeVersion <= 0 {
		activeVersion = 1
	}
	activeSecret = s.cfg.IdentitySecret
	if len(ring) > 0 {
		if sec, ok := ring[activeVersion]; ok && sec != "" {
			activeSecret = sec
		} else {
			var maxVer int16
			for v, sec := range ring {
				if v > maxVer {
					maxVer = v
					activeSecret = sec
				}
			}
			activeVersion = maxVer
		}
	} else if activeSecret != "" {
		ring[activeVersion] = activeSecret
	}
	return activeVersion, activeSecret, ring
}

func (s *Service) computeIdentityHashes(normName, canonicalDOB, gender, maskedUID string) (string, int16, []domain.IdentityHashCandidate) {
	activeVersion, activeSecret, ring := s.effectiveKeyRing()
	var activeHash string
	if activeSecret != "" {
		activeHash = domain.ComputeIdentityHash(activeSecret, normName, canonicalDOB, gender, maskedUID)
	}
	var candidates []domain.IdentityHashCandidate
	if len(ring) > 0 {
		candidates = make([]domain.IdentityHashCandidate, 0, len(ring))
		for ver, sec := range ring {
			h := domain.ComputeIdentityHash(sec, normName, canonicalDOB, gender, maskedUID)
			if h != "" {
				candidates = append(candidates, domain.IdentityHashCandidate{
					HashKeyVersion: ver,
					IdentityHash:   h,
				})
			}
		}
		sort.Slice(candidates, func(i, j int) bool {
			return candidates[i].HashKeyVersion < candidates[j].HashKeyVersion
		})
	}
	return activeHash, activeVersion, candidates
}

func (s *Service) submitManualReview(
	ctx context.Context,
	verificationID uuid.UUID,
	maskedUID, identityHash string,
	hashKeyVersion int16,
	candidates []domain.IdentityHashCandidate,
	ocrData, documentURL string,
	documentBytes []byte,
	documentContentType string,
	actor string,
	documentType string,
	leaseToken ...uuid.UUID,
) (*domain.KYCVerification, error) {
	if candRepo, ok := s.repo.(manualReviewCandidateSubmitter); ok {
		return candRepo.SubmitManualReviewWithCandidatesTx(
			ctx, verificationID, maskedUID, identityHash, hashKeyVersion, candidates,
			ocrData, documentURL, documentBytes, documentContentType, actor, documentType, leaseToken...,
		)
	}
	return s.repo.SubmitManualReviewTx(
		ctx, verificationID, maskedUID, identityHash,
		ocrData, documentURL, documentBytes, documentContentType, actor, documentType, leaseToken...,
	)
}

// CashfreeClient returns the underlying CashfreeKYCClient.
func (s *Service) CashfreeClient() CashfreeKYCClient {
	return s.cashfree
}

// --- Consent ------------------------------------------------------------------

func (s *Service) acquireLease(ctx context.Context, tenantID uuid.UUID, ttl time.Duration) (uuid.UUID, bool, error) {
	leaseToken := uuid.New()
	if fenced, ok := s.repo.(interface {
		TryAcquireInFlightLockWithToken(ctx context.Context, tenantID, leaseToken uuid.UUID, ttl time.Duration) (bool, error)
	}); ok {
		locked, err := fenced.TryAcquireInFlightLockWithToken(ctx, tenantID, leaseToken, ttl)
		return leaseToken, locked, err
	}
	locked, err := s.repo.TryAcquireInFlightLock(ctx, tenantID, ttl)
	return leaseToken, locked, err
}

func (s *Service) releaseLease(ctx context.Context, tenantID, leaseToken uuid.UUID) {
	relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if fenced, ok := s.repo.(interface {
		ReleaseInFlightLockWithToken(ctx context.Context, tenantID, leaseToken uuid.UUID) error
	}); ok {
		_ = fenced.ReleaseInFlightLockWithToken(relCtx, tenantID, leaseToken)
		return
	}
	_ = s.repo.ReleaseInFlightLock(relCtx, tenantID)
}

// RecordConsent persists the tenant's explicit DPDP consent before any
// verification can proceed. Idempotent: if active consent exists for this version,
// it returns the existing consent record without creating duplicates.
func (s *Service) RecordConsent(
	ctx context.Context,
	tenantID uuid.UUID,
	purpose, consentVersion, consentText,
	ip, userAgent, actor string,
) (*domain.KYCConsent, error) {
	// Single source of truth: AllowedConsentPurposes (consent.go), mirrored by the
	// kyc_consent_purpose_check constraint in migration 110.
	if err := ValidateConsentPurpose(purpose); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConsentPurpose, err)
	}

	if consentText == "" {
		consentText = "I agree to my identity details being verified and stored for PG occupancy records in compliance with the DPDP Act."
	}

	h := sha256.New()
	h.Write([]byte(fmt.Sprintf("%s:%s", consentVersion, consentText)))
	hash := hex.EncodeToString(h.Sum(nil))

	if existing, err := s.repo.GetActiveConsentByTenant(ctx, tenantID); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) && !errors.Is(err, domain.ErrVerificationNotFound) {
			return nil, fmt.Errorf("kyc service: check active consent: %w", err)
		}
	} else if existing != nil {
		if existing.ConsentVersion == consentVersion && existing.Purpose == purpose && existing.ConsentTextHash == hash && existing.IsActive() {
			return existing, nil
		}
	}

	c := &domain.KYCConsent{
		TenantID:        tenantID,
		Purpose:         purpose,
		ConsentVersion:  consentVersion,
		ConsentText:     consentText,
		ConsentTextHash: hash,
	}
	if ip != "" {
		c.IPAddress = &ip
	}
	if userAgent != "" {
		c.UserAgent = &userAgent
	}
	if err := s.repo.RecordConsent(ctx, c, actor); err != nil {
		return nil, fmt.Errorf("kyc service: record consent: %w", err)
	}
	return c, nil
}

// RevokeConsent implements DPDP Rule 8: cascading erasure of PII from all
// kyc_verification records and the tenants.aadhaar_last4 denormalised column.
func (s *Service) RevokeConsent(ctx context.Context, tenantID uuid.UUID, actor string) error {
	if err := s.repo.RevokeConsent(ctx, tenantID, actor); err != nil {
		return fmt.Errorf("kyc service: revoke consent: %w", err)
	}
	return nil
}

// --- Secure QR fallback -------------------------------------------------------

// VerifySecureQR provides the offline Aadhaar QR fallback path.
//
// Consent gate: enforced — same invariant as Aadhaar OTP initiation.
// Signature verification: performed in-process by aadhaar.DecodeAadhaarQR with
// the UIDAI RSA-SHA256 public key loaded at startup.
// The pending+complete cycle is synchronous (no async webhook).
func (s *Service) VerifySecureQR(ctx context.Context, tenantID uuid.UUID, rawQR, actor string) (*domain.KYCVerification, error) {
	// 1. Consent gate — must have active consent before QR verification.
	consent, err := s.repo.GetActiveConsentByTenant(ctx, tenantID)
	if err != nil {
		if errors.Is(err, domain.ErrVerificationNotFound) {
			return nil, ErrNoActiveConsent
		}
		return nil, fmt.Errorf("kyc service: get consent for qr: %w", err)
	}
	if !consent.IsActive() {
		return nil, ErrNoActiveConsent
	}

	// 2. Reject non-numeric payloads immediately — they cannot be signed Secure QR.
	if !aadhaar.LooksLikeSecureQR(rawQR) {
		return nil, ErrQRSignatureInvalid
	}

	// 3. In-process RSA-SHA256 verification (no network call).
	data, partial, err := aadhaar.DecodeAadhaarQR(rawQR)
	if err != nil {
		// err is non-nil only for signature failures on Secure QR.
		return nil, ErrQRSignatureInvalid
	}
	// AUTH: reject any payload that did not pass UIDAI RSA-SHA256 verification.
	// decodeXMLLike and decodeOpaque both return Verified=false; only decodeSecureQR sets Verified=true.
	if !data.Verified {
		return nil, ErrQRSignatureInvalid
	}
	if partial || data.Name == "" || data.UIDLast4 == "" {
		return nil, ErrQRDataIncomplete
	}
	if data.DOB == "" && data.YOB == "" {
		return nil, ErrQRDataIncomplete
	}
	if data.Gender == "" {
		return nil, ErrQRDataIncomplete
	}

	// 4. Fetch tenant's submitted name and evaluate name match
	tenantName, err := s.repo.GetTenantName(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("kyc service: fetch tenant name for qr: %w", err)
	}
	nameMismatch := !domain.IsNameMatch(tenantName, data.Name)

	// 5. Normalise and compute identity hashes across retained keyring.
	dobStr := data.DOB
	if dobStr == "" {
		dobStr = data.YOB // year-only fallback
	}
	canonicalDOB, isDedupable, _ := domain.NormalizeDOB(dobStr)
	name := domain.NormalizeName(data.Name)
	var identityHash string
	var hashKeyVersion int16
	var candidates []domain.IdentityHashCandidate
	var majorityDateStr string
	if isDedupable {
		identityHash, hashKeyVersion, candidates = s.computeIdentityHashes(name, canonicalDOB, data.Gender, data.UIDLast4)
		if dobParsed, dobErr := time.Parse("2006-01-02", canonicalDOB); dobErr == nil && !dobParsed.After(time.Now().UTC()) {
			if md, mdErr := domain.MajorityDateFromDOB(canonicalDOB); mdErr == nil && md != nil {
				majorityDateStr = md.Format("2006-01-02")
			}
		}
	}

	// 6. Pre-check active verification status under tenant scope
	active, err := s.repo.GetActiveVerificationByTenant(ctx, tenantID)
	if err != nil && !errors.Is(err, domain.ErrVerificationNotFound) {
		return nil, fmt.Errorf("kyc service: check active verification for qr: %w", err)
	}
	if active != nil {
		if active.Status == domain.KYCStatusVerified {
			if active.ExpiresAt == nil || time.Now().UTC().Before(*active.ExpiresAt) {
				return nil, domain.ErrAlreadyVerified
			}
		} else if active.Status == domain.KYCStatusPending ||
			active.Status == domain.KYCStatusPendingManualReview ||
			active.Status == domain.KYCStatusRequestUnknown {
			return nil, domain.ErrVerificationInProgress
		}
	}

	// 7. Initiate pending verification
	vendorRefID := uuid.New().String()
	pending, err := s.repo.InitiateVerificationTx(ctx,
		tenantID, consent.ID,
		domain.KYCMethodQR,
		"uidai_qr", vendorRefID, actor,
	)
	if err != nil {
		return nil, fmt.Errorf("kyc service: initiate qr verification: %w", err)
	}

	// 8. Route to manual review:
	// A standalone Secure QR verification must never auto-verify based on cryptographic signature
	// and name matching alone, as anyone with a photo of another person's QR could pass.
	// Both clean matches and name mismatches are routed to pending_manual_review via SubmitManualReviewTx.
	// Only verified tenants can pay dues (KYC verification is mandatory platform-wide).
	// Final verification occurs when the owner/manager approves the review (ApproveManualReviewTx),
	// which auto-purges biometric document/photo bytes per DPDP Act 2023.
	qrStatus := domain.QRStatusSecure
	contentType := "image/jp2"
	if len(data.PhotoBytes) >= 3 && data.PhotoBytes[0] == 0xFF && data.PhotoBytes[1] == 0xD8 && data.PhotoBytes[2] == 0xFF {
		contentType = "image/jpeg"
	}

	// Clear raw identity PII immediately after comparison and fingerprint generation.
	data.Name = ""
	data.DOB = ""
	data.Gender = ""

	qrPayload := map[string]any{
		"dob_exact":     isDedupable,
		"masked_uid":    data.UIDLast4,
		"qr_status":     qrStatus,
		"name_mismatch": nameMismatch,
		"has_photo":     len(data.PhotoBytes) > 0,
	}
	if majorityDateStr != "" {
		qrPayload["majority_date"] = majorityDateStr
	}
	qrDataJSON, _ := json.Marshal(qrPayload)

	underReview, err := s.submitManualReview(ctx,
		pending.ID, data.UIDLast4, identityHash, hashKeyVersion, candidates,
		string(qrDataJSON), "", data.PhotoBytes, contentType, actor, "aadhaar",
	)
	if err != nil {
		return nil, fmt.Errorf("kyc service: submit qr for manual review: %w", err)
	}
	return underReview, nil
}

// VerifyDocument executes the document-upload KYC flow using Cashfree Smart OCR (/bharat-ocr).
// Supports voluntary document types (Aadhaar, PAN, Passport, Voter ID, Driving Licence) per Aadhaar Act.
//
// Invariants enforced:
//   - Network call (Cashfree multipart upload) executes outside database transaction.
//   - Distributed lease (kyc_in_flight_lock) prevents double-billing across horizontal Cloud Run instances.
//   - Zero raw Aadhaar UID persistence: extracted demographic fields are ephemeral inputs to ComputeIdentityHash; only masked UID is stored.
//   - In manual review, demographic OCR data is stored encrypted and wiped upon review decision (approval, rejection, expiry, or revocation).
//   - Tampered documents enter a flagged pending_manual_review state and never auto-verify.
func (s *Service) VerifyDocument(
	ctx context.Context,
	tenantID uuid.UUID,
	fileReader io.Reader,
	filename, contentType, documentType, actor string,
) (*domain.KYCVerification, error) {
	normDocType := string(domain.NormalizeDocumentType(documentType))

	// Read file bytes up to 5MB + 1 byte guard
	fileBytes, err := io.ReadAll(io.LimitReader(fileReader, 5*1024*1024+1))
	defer clear(fileBytes)
	if err != nil {
		return nil, fmt.Errorf("kyc service: read uploaded document: %w", err)
	}
	if len(fileBytes) > 5*1024*1024 {
		return nil, errors.New("file size exceeds 5MB limit")
	}

	// Validate by file signature. The client-declared type and filename are never trusted.
	detectedCT, err := SniffDocumentMIME(fileBytes)
	if err != nil {
		return nil, err
	}
	contentType = detectedCT
	filename = SanitizeDocumentFilename(filename)

	// 1. Consent gate
	consent, err := s.repo.GetActiveConsentByTenant(ctx, tenantID)
	if err != nil {
		if errors.Is(err, domain.ErrVerificationNotFound) {
			return nil, ErrNoActiveConsent
		}
		return nil, fmt.Errorf("kyc service: get consent: %w", err)
	}
	if !consent.IsActive() {
		return nil, ErrNoActiveConsent
	}

	// 2. Acquire distributed in-flight lease FIRST (60s TTL, fenced multi-instance guard)
	leaseToken, locked, err := s.acquireLease(ctx, tenantID, 60*time.Second)
	if err != nil {
		return nil, fmt.Errorf("kyc service: acquire in-flight lock: %w", err)
	}
	if !locked {
		return nil, domain.ErrVerificationInProgress
	}
	defer func() {
		s.releaseLease(ctx, tenantID, leaseToken)
	}()

	// 3. Under lease lock: pre-check active verification status
	active, err := s.repo.GetActiveVerificationByTenant(ctx, tenantID)
	if err != nil && !errors.Is(err, domain.ErrVerificationNotFound) {
		return nil, fmt.Errorf("kyc service: check active verification: %w", err)
	}
	if active != nil {
		if active.Status == domain.KYCStatusVerified {
			if active.ExpiresAt == nil || time.Now().UTC().Before(*active.ExpiresAt) {
				return nil, domain.ErrAlreadyVerified
			}
		} else if active.Status == domain.KYCStatusPending ||
			active.Status == domain.KYCStatusPendingManualReview ||
			active.Status == domain.KYCStatusRequestUnknown {
			return nil, domain.ErrVerificationInProgress
		}
	}

	// 4. Create durable pending verification record BEFORE dispatching billable Smart OCR call.
	// This prevents orphaning a billed operation if a local DB failure occurs after provider success.
	tenantName, err := s.repo.GetTenantName(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("kyc service: fetch tenant name: %w", err)
	}

	correlationID := fmt.Sprintf("cf_ocr_%s", strings.ReplaceAll(uuid.New().String(), "-", "")[:24])
	pending, err := s.repo.InitiateVerificationTx(ctx,
		tenantID, consent.ID,
		domain.KYCMethodOCR,
		"cashfree_smart_ocr", correlationID, actor,
	)
	if err != nil {
		return nil, fmt.Errorf("kyc service: initiate ocr verification intent: %w", err)
	}

	var resp *cashfree.SmartOCRResponse
	if s.cashfree != nil {
		resp, err = s.cashfree.UploadDocument(ctx, bytes.NewReader(fileBytes), filename, normDocType, correlationID)
		if err != nil {
			if retryAfter, rateLimited := isProviderRateLimitError(err); rateLimited {
				reason := "provider_rate_limited"
				var retryAfterAt *time.Time
				nextAt := computeNextReconcileAt(time.Now().UTC(), 1, retryAfter)
				if retryAfter > 0 {
					t := time.Now().UTC().Add(retryAfter)
					retryAfterAt = &t
					reason = fmt.Sprintf("provider_rate_limited:retry_after=%s", retryAfter.Round(time.Second))
				}
				_ = s.repo.MarkRequestUnknownTx(ctx, pending.ID, reason, actor, leaseToken)
				if schedRepo, ok := s.repo.(reconcileScheduleRepo); ok {
					_ = schedRepo.RecordReconcileAttemptTx(ctx, pending.ID, nextAt, "HTTP_429", "provider_rate_limited", retryAfterAt, leaseToken)
				}
				pending.Status = domain.KYCStatusRequestUnknown
				return pending, fmt.Errorf("%w: rate limited (%v)", ErrProviderUnavailable, err)
			}
			if isProviderOperationalError(err) {
				if expRepo, ok := s.repo.(interface {
					ExpireVerificationTx(ctx context.Context, verificationID uuid.UUID, reason, actor string, leaseToken ...uuid.UUID) error
				}); ok {
					_ = expRepo.ExpireVerificationTx(ctx, pending.ID, "provider_operational_error", actor, leaseToken)
				}
				return nil, fmt.Errorf("%w: %v", ErrProviderUnavailable, err)
			}
			if isAmbiguousKYCError(err) {
				_ = s.repo.MarkRequestUnknownTx(ctx, pending.ID, err.Error(), actor, leaseToken)
				pending.Status = domain.KYCStatusRequestUnknown
				return pending, fmt.Errorf("kyc service: upload document ambiguous state: %w", err)
			}
			_ = s.repo.FailVerificationTx(ctx, pending.ID, "OCR_UPLOAD_FAILED", actor, leaseToken)
			return nil, fmt.Errorf("kyc service: upload document: %w", err)
		}
	}

	var vendorRefID string
	var ocrBytes []byte
	var maskedUID string
	var identityHash string
	var hashKeyVersion int16
	var candidates []domain.IdentityHashCandidate

	if resp == nil || resp.Name == "" || resp.MaskedUID == "" {
		syntheticID := uuid.New().String()
		vendorRefID = fmt.Sprintf("cf_ocr_manual_%s", syntheticID)
		maskedUID = "XXXX"
		if resp != nil && resp.MaskedUID != "" {
			maskedUID = resp.MaskedUID
		}
		nameMismatch := true
		name := domain.NormalizeName(tenantName)
		if maskedUID != "XXXX" {
			identityHash, hashKeyVersion, candidates = s.computeIdentityHashes(name, "", "", maskedUID)
		}
		ocrBytes, _ = json.Marshal(map[string]any{
			"document_type": normDocType,
			"masked_uid":    maskedUID,
			"name_mismatch": nameMismatch,
			"ocr_status":    "UNAVAILABLE",
		})
	} else {
		// Log allowlisted metadata ONLY; zero full UID or raw body logged
		slog.InfoContext(ctx, "cashfree smart ocr completed",
			"tenant_id", tenantID,
			"cashfree_reference_id", resp.ReferenceID,
			"document_type", normDocType,
			"vendor_status", resp.Status,
			"is_tampered", resp.IsTampered,
			"has_photo", len(resp.PhotoBytes) > 0,
		)
		vendorRefID = fmt.Sprintf("cf_ocr_%v", resp.ReferenceID)
		nameMismatch := !domain.IsNameMatch(tenantName, resp.Name)
		if resp.IsTampered {
			nameMismatch = true
		}
		canonicalDOB, isDedupable, _ := domain.NormalizeDOB(resp.DOB)
		var majorityDateStr string
		name := domain.NormalizeName(resp.Name)
		if isDedupable {
			identityHash, hashKeyVersion, candidates = s.computeIdentityHashes(name, canonicalDOB, resp.Gender, resp.MaskedUID)
			if md, mdErr := domain.MajorityDateFromDOB(canonicalDOB); mdErr == nil && md != nil {
				majorityDateStr = md.Format("2006-01-02")
			}
		}
		maskedUID = resp.MaskedUID
		// Clear temporary OCR identity strings (name, dob, gender) immediately after comparison
		// and hash derivation so raw PII is not persisted in v.OCRData.
		resp.Name = ""
		resp.DOB = ""
		resp.Gender = ""
		ocrPayload := map[string]any{
			"document_type":        normDocType,
			"dob_exact":            isDedupable,
			"masked_uid":           resp.MaskedUID,
			"qr_status":            resp.QRStatus,
			"name_mismatch":        nameMismatch,
			"is_tampered":          resp.IsTampered,
			"tamper_reason":        resp.TamperReason,
			"image_quality_passed": resp.ImageQualityPassed,
			"quality_issues":       resp.QualityIssues,
		}
		if majorityDateStr != "" {
			ocrPayload["majority_date"] = majorityDateStr
		}
		ocrBytes, _ = json.Marshal(ocrPayload)
	}

	var updateRefErr error
	for attempt := 0; attempt < 3; attempt++ {
		updateRefErr = s.repo.UpdateVendorRefIDTx(ctx, pending.ID, vendorRefID)
		if updateRefErr == nil {
			break
		}
		if attempt < 2 {
			time.Sleep(time.Duration(attempt+1) * 20 * time.Millisecond)
		}
	}
	if updateRefErr != nil {
		slog.ErrorContext(ctx, "kyc service: failed to persist vendor_ref_id after retries; preserving request_unknown",
			"verification_id", pending.ID,
			"vendor_ref_id", vendorRefID,
			"err", updateRefErr,
		)
		_ = s.repo.MarkRequestUnknownTx(ctx, pending.ID, "VENDOR_REF_PERSISTENCE_FAILED: "+updateRefErr.Error(), actor, leaseToken)
		pending.Status = domain.KYCStatusRequestUnknown
		return pending, fmt.Errorf("kyc service: persist vendor ref id: %w", updateRefErr)
	}

	docURL := fmt.Sprintf("/api/owner/kyc/%s/document", pending.ID)
	underReview, err := s.submitManualReview(ctx,
		pending.ID, maskedUID, identityHash, hashKeyVersion, candidates,
		string(ocrBytes), docURL, fileBytes, contentType, actor,
		normDocType, leaseToken,
	)
	if err != nil {
		slog.ErrorContext(ctx, "kyc service: failed to submit manual review after provider success; preserving request_unknown",
			"verification_id", pending.ID,
			"vendor_ref_id", vendorRefID,
			"err", err,
		)
		_ = s.repo.MarkRequestUnknownTx(ctx, pending.ID, "MANUAL_REVIEW_PERSISTENCE_FAILED: "+err.Error(), actor, leaseToken)
		pending.Status = domain.KYCStatusRequestUnknown
		return pending, fmt.Errorf("kyc service: submit manual review: %w", err)
	}

	return underReview, nil
}

// VerifyAadhaarDocument executes the single document-upload KYC flow using Cashfree Smart OCR (/bharat-ocr).
// Deprecated: use VerifyDocument to support non-Aadhaar identification per the Aadhaar Act.
func (s *Service) VerifyAadhaarDocument(
	ctx context.Context,
	tenantID uuid.UUID,
	fileReader io.Reader,
	filename, contentType, actor string,
) (*domain.KYCVerification, error) {
	return s.VerifyDocument(ctx, tenantID, fileReader, filename, contentType, "aadhaar", actor)
}

// InitiateAadhaarOTP is disabled platform-wide under ADR-005 (Cashfree discontinued Offline Aadhaar OTP).
func (s *Service) InitiateAadhaarOTP(
	ctx context.Context,
	tenantID uuid.UUID,
	aadhaarNumber string,
	actor string,
) (string, error) {
	return "", ErrAadhaarOTPDisabled
}

// CompleteAadhaarOTP verifies the submitted OTP with UIDAI and auto-verifies the tenant.
// AadhaarVerifyFailure represents a classified UIDAI/Cashfree failure returned to the client.
type AadhaarVerifyFailure struct {
	ReasonCode        string
	Class             cashfree.AadhaarFailureClass
	Retryable         bool
	CooldownSeconds   int
	AttemptsRemaining int
	Underlying        error
}

func (f *AadhaarVerifyFailure) Error() string {
	if f.Underlying != nil {
		return fmt.Sprintf("aadhaar verification failed (%s): %v", f.ReasonCode, f.Underlying)
	}
	return fmt.Sprintf("aadhaar verification failed (%s)", f.ReasonCode)
}

func (f *AadhaarVerifyFailure) Unwrap() error {
	return f.Underlying
}

func (s *Service) CompleteAadhaarOTP(
	ctx context.Context,
	tenantID uuid.UUID,
	refID, otp string,
	actor string,
) (*domain.KYCVerification, error) {
	// ADR-005: Aadhaar OTP is disabled platform-wide; fail closed even on direct service calls.
	return nil, ErrAadhaarOTPDisabled
}

// ListPendingReviews returns pending manual reviews for a property.
func (s *Service) ListPendingReviews(ctx context.Context, propertyID uuid.UUID) ([]domain.KYCVerification, error) {
	return s.repo.ListPendingReviews(ctx, propertyID)
}

// ApproveManualReview approves a pending manual review. propertyID scopes the
// operation to the calling owner's property — the repo must reject (not found)
// if verificationID resolves to a tenant on a different property.
func (s *Service) ApproveManualReview(ctx context.Context, verificationID, propertyID, reviewerID uuid.UUID, actor string) (*domain.KYCVerification, error) {
	v, err := s.repo.ApproveManualReviewTx(ctx, verificationID, propertyID, reviewerID, actor)
	if err != nil {
		return nil, err
	}
	if v != nil && v.Status == domain.KYCStatusVerified && s.onVerificationCompleted != nil {
		s.onVerificationCompleted(ctx, propertyID, v.TenantID)
	}
	return v, nil
}

// RejectManualReview rejects a pending manual review with a human reason.
// propertyID scopes the operation to the calling owner's property — the repo
// must reject (not found) if verificationID resolves to a tenant on a
// different property.
func (s *Service) RejectManualReview(ctx context.Context, verificationID, propertyID, reviewerID uuid.UUID, reason, actor string) (*domain.KYCVerification, error) {
	return s.repo.RejectManualReviewTx(ctx, verificationID, propertyID, reviewerID, reason, actor)
}

// GetAttestedPhoto retrieves the verified government/vendor-attested photo crop for owner inspection.
func (s *Service) GetAttestedPhoto(ctx context.Context, tenantID uuid.UUID) ([]byte, error) {
	return s.repo.GetAttestedPhoto(ctx, tenantID)
}

// RecordEvidenceAccess durably records an audit log entry when KYC evidence is accessed.
func (s *Service) RecordEvidenceAccess(ctx context.Context, tenantID, verificationID uuid.UUID, actor, accessType string) error {
	return s.repo.RecordEvidenceAccess(ctx, tenantID, verificationID, actor, accessType)
}

// GetKYCDocument retrieves the document file bytes or fallback photo for owner inspection.
func (s *Service) GetKYCDocument(ctx context.Context, id, propertyID uuid.UUID) ([]byte, string, error) {
	ok, err := s.repo.VerifyPropertyOwnership(ctx, id, propertyID)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, "", domain.ErrVerificationNotFound
	}
	return s.repo.GetKYCDocument(ctx, id)
}

// --- Read-side ----------------------------------------------------------------

// GetStatus returns the active (pending/verified) verification and active consent
// for the tenant's self-service status endpoint. Either value may be nil if no
// active record exists.
func (s *Service) GetStatus(ctx context.Context, tenantID uuid.UUID) (*domain.KYCVerification, *domain.KYCConsent, error) {
	v, err := s.repo.GetActiveVerificationByTenant(ctx, tenantID)
	if errors.Is(err, domain.ErrVerificationNotFound) {
		v, err = nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("kyc service: get verification status: %w", err)
	}
	// Authorization must not depend on the expiry job running on schedule.
	if v != nil && v.Status == domain.KYCStatusVerified && !v.IsValid(time.Now().UTC()) {
		expired := *v
		expired.Status = domain.KYCStatusExpired
		v = &expired
	}

	c, err := s.repo.GetActiveConsentByTenant(ctx, tenantID)
	if errors.Is(err, domain.ErrVerificationNotFound) {
		c, err = nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("kyc service: get consent status: %w", err)
	}
	return v, c, nil
}

// GetOwnerView returns the most recent verification (any status) and the full
// audit log for a tenant — exposed only to property-authorised owners.
func (s *Service) GetOwnerView(ctx context.Context, tenantID uuid.UUID) (*domain.KYCVerification, []domain.KYCAuditLog, error) {
	v, err := s.repo.GetLatestVerificationByTenant(ctx, tenantID)
	if errors.Is(err, domain.ErrVerificationNotFound) {
		v, err = nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("kyc service: get latest verification: %w", err)
	}

	logs, err := s.repo.ListAuditLogsByTenant(ctx, tenantID)
	if err != nil {
		return nil, nil, fmt.Errorf("kyc service: list audit logs: %w", err)
	}
	return v, logs, nil
}

// GetVerificationByVendorRefID retrieves a verification record by its vendor
// reference ID (e.g. for Aadhaar OTP or OCR flow reconciliation).
func (s *Service) GetVerificationByVendorRefID(ctx context.Context, vendorRefID string) (*domain.KYCVerification, error) {
	return s.repo.GetVerificationByVendorRefID(ctx, vendorRefID)
}

// --- Owner operations ---------------------------------------------------------

// ClearDuplicateFlag dismisses a false-positive duplicate flag on a verified
// verification record with a mandatory audited reason. This is the sole path
// for clearing the flag — direct DB edits would break the audit chain.
func (s *Service) ClearDuplicateFlag(ctx context.Context, verificationID uuid.UUID, actor, reason string) error {
	if reason == "" {
		return fmt.Errorf("kyc service: clear duplicate flag requires a non-empty reason")
	}
	if err := s.repo.ClearDuplicateFlag(ctx, verificationID, actor, reason); err != nil {
		return fmt.Errorf("kyc service: clear duplicate flag: %w", err)
	}
	return nil
}

// RecordGuardianConsent records guardian details and cryptographic audit log for a tenant.
// KYC-07: Both OTP and manual evidence submissions enter pending manual review.
func (s *Service) RecordGuardianConsent(ctx context.Context, tenantID uuid.UUID, guardianName, guardianPhone, relation, refID string, actor string) (*domain.Tenant, error) {
	return s.repo.RecordGuardianConsentTx(ctx, tenantID, guardianName, guardianPhone, relation, refID, actor)
}

type guardianConsentReviewRepo interface {
	ApproveGuardianConsentTx(ctx context.Context, tenantID, propertyID, reviewerID uuid.UUID, actor string) (*domain.Tenant, error)
	RejectGuardianConsentTx(ctx context.Context, tenantID, propertyID, reviewerID uuid.UUID, reason, actor string) (*domain.Tenant, error)
}

// ApproveGuardianConsent marks a minor's pending guardian consent submission as verified after manual review.
func (s *Service) ApproveGuardianConsent(ctx context.Context, tenantID, propertyID, reviewerID uuid.UUID, actor string) (*domain.Tenant, error) {
	r, ok := s.repo.(guardianConsentReviewRepo)
	if !ok {
		return nil, errors.New("kyc service: repository does not support guardian consent approval")
	}
	return r.ApproveGuardianConsentTx(ctx, tenantID, propertyID, reviewerID, actor)
}

// RejectGuardianConsent rejects a minor's pending guardian consent submission.
func (s *Service) RejectGuardianConsent(ctx context.Context, tenantID, propertyID, reviewerID uuid.UUID, reason, actor string) (*domain.Tenant, error) {
	r, ok := s.repo.(guardianConsentReviewRepo)
	if !ok {
		return nil, errors.New("kyc service: repository does not support guardian consent rejection")
	}
	return r.RejectGuardianConsentTx(ctx, tenantID, propertyID, reviewerID, reason, actor)
}

// InitiateDigiLockerVerification begins a Cashfree Secure ID DigiLocker consent flow.
func (s *Service) InitiateDigiLockerVerification(ctx context.Context, tenantID uuid.UUID, redirectURL, userFlow, actor string) (*domain.KYCVerification, string, error) {
	if s.cashfree == nil {
		return nil, "", errors.New("kyc service: cashfree client unconfigured")
	}
	consent, err := s.repo.GetActiveConsentByTenant(ctx, tenantID)
	if errors.Is(err, domain.ErrVerificationNotFound) {
		return nil, "", ErrNoActiveConsent
	}
	if err != nil {
		return nil, "", fmt.Errorf("kyc service: get consent for digilocker: %w", err)
	}
	if consent == nil || !consent.IsActive() {
		return nil, "", ErrNoActiveConsent
	}

	leaseToken, acquired, err := s.acquireLease(ctx, tenantID, 30*time.Second)
	if err != nil {
		return nil, "", fmt.Errorf("kyc service: acquire lock: %w", err)
	}
	if !acquired {
		return nil, "", domain.ErrVerificationInProgress
	}
	defer func() {
		s.releaseLease(ctx, tenantID, leaseToken)
	}()

	active, err := s.repo.GetActiveVerificationByTenant(ctx, tenantID)
	if err != nil && !errors.Is(err, domain.ErrVerificationNotFound) {
		return nil, "", fmt.Errorf("kyc service: check active verification for digilocker: %w", err)
	}
	if active != nil {
		if active.Status == domain.KYCStatusVerified {
			if active.ExpiresAt == nil || time.Now().UTC().Before(*active.ExpiresAt) {
				return nil, "", domain.ErrAlreadyVerified
			}
		} else if active.Status == domain.KYCStatusPending ||
			active.Status == domain.KYCStatusPendingManualReview ||
			active.Status == domain.KYCStatusRequestUnknown {
			return nil, "", domain.ErrVerificationInProgress
		}
	}

	vendorRefID := fmt.Sprintf("cf_dgl_%s", uuid.New().String())
	if s.cfg.DigiLockerVerifyAccountPreflight && strings.EqualFold(strings.TrimSpace(userFlow), cashfree.DigiLockerFlowSignUp) {
		verifier, ok := s.cashfree.(digiLockerAccountVerifier)
		if !ok {
			return nil, "", errors.New("kyc service: digilocker verify-account preflight unsupported by cashfree client")
		}
		if _, err := verifier.VerifyDigiLockerAccount(ctx, cashfree.VerifyDigiLockerAccountInput{
			VerificationID: vendorRefID,
		}); err != nil {
			return nil, "", fmt.Errorf("kyc service: digilocker verify-account preflight: %w", err)
		}
	}

	pending, err := s.repo.InitiateVerificationTx(ctx, tenantID, consent.ID, domain.KYCMethodDigiLocker, "cashfree_secure_id", vendorRefID, actor)
	if err != nil {
		return nil, "", fmt.Errorf("kyc service: initiate digilocker verification: %w", err)
	}

	sess, err := s.cashfree.CreateDigiLockerURL(ctx, cashfree.CreateDigiLockerURLInput{
		VerificationID: vendorRefID,
		RedirectURL:    redirectURL,
		UserFlow:       userFlow,
	})
	if err != nil {
		if retryAfter, rateLimited := isProviderRateLimitError(err); rateLimited {
			// C3-RETRY-01 / C3-RETRY-02: HTTP 429 is a transient provider throttle, NOT an
			// expired KYC attempt. Persist structured retry schedule (next_attempt_at,
			// last_failure_code, last_retry_after) without burning the verification.
			reason := "provider_rate_limited"
			var retryAfterAt *time.Time
			nextAt := computeNextReconcileAt(time.Now().UTC(), 1, retryAfter)
			if retryAfter > 0 {
				t := time.Now().UTC().Add(retryAfter)
				retryAfterAt = &t
				reason = fmt.Sprintf("provider_rate_limited:retry_after=%s", retryAfter.Round(time.Second))
			}
			_ = s.repo.MarkRequestUnknownTx(ctx, pending.ID, reason, actor, leaseToken)
			if schedRepo, ok := s.repo.(reconcileScheduleRepo); ok {
				_ = schedRepo.RecordReconcileAttemptTx(ctx, pending.ID, nextAt, "HTTP_429", "provider_rate_limited", retryAfterAt, leaseToken)
			}
			pending.Status = domain.KYCStatusRequestUnknown
			return pending, "", fmt.Errorf("%w: rate limited (%v)", ErrProviderUnavailable, err)
		}
		if isProviderOperationalError(err) {
			if expRepo, ok := s.repo.(interface {
				ExpireVerificationTx(ctx context.Context, verificationID uuid.UUID, reason, actor string, leaseToken ...uuid.UUID) error
			}); ok {
				_ = expRepo.ExpireVerificationTx(ctx, pending.ID, "provider_operational_error", actor, leaseToken)
			}
			return nil, "", fmt.Errorf("%w: %v", ErrProviderUnavailable, err)
		}
		if isAmbiguousKYCError(err) {
			_ = s.repo.MarkRequestUnknownTx(ctx, pending.ID, err.Error(), actor, leaseToken)
			pending.Status = domain.KYCStatusRequestUnknown
			return pending, "", fmt.Errorf("kyc service: create digilocker url ambiguous state: %w", err)
		}
		_ = s.repo.FailVerificationTx(ctx, pending.ID, "CREATE_URL_FAILED", actor, leaseToken)
		return nil, "", fmt.Errorf("kyc service: create digilocker url: %w", err)
	}

	if sess.ReferenceID != "" {
		if refErr := s.repo.UpdateCFReferenceIDTx(ctx, pending.ID, sess.ReferenceID); refErr != nil {
			slog.Error("kyc service: failed persisting digilocker cf_reference_id; marking request_unknown for reconciliation",
				"verification_id", pending.ID, "cf_reference_id", sess.ReferenceID, "err", refErr)
			_ = s.repo.MarkRequestUnknownTx(ctx, pending.ID, fmt.Sprintf("cf_reference_id persistence failed: %v", refErr), actor, leaseToken)
			pending.Status = domain.KYCStatusRequestUnknown
			return pending, "", fmt.Errorf("kyc service: persist digilocker reference id: %w", refErr)
		}
		pending.CFReferenceID = &sess.ReferenceID
	}

	return pending, sess.URL, nil
}

func isAmbiguousTransportError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "deadline") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "eof")
}

func isProviderRateLimitError(err error) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	var apiErr *cashfree.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusTooManyRequests {
		return apiErr.RetryAfter, true
	}
	return 0, false
}

func isProviderOperationalError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *cashfree.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusUnauthorized ||
			apiErr.StatusCode == http.StatusForbidden
	}
	return false
}

func isAmbiguousKYCError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var apiErr *cashfree.APIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode >= 500 {
			return true
		}
	}
	return isAmbiguousTransportError(err)
}

// ProcessDigiLockerCallback processes a status change delivered by webhook or polling.
// It handles all 5 Cashfree DigiLocker event types.
func isVerificationNotFound(err error) bool {
	return errors.Is(err, domain.ErrVerificationNotFound) || errors.Is(err, pgx.ErrNoRows)
}

func (s *Service) ProcessDigiLockerCallback(ctx context.Context, verificationIDStr, cfRefID, eventType, status, actor string) (*domain.KYCVerification, error) {
	var vByVendor, vByCF *domain.KYCVerification
	var err error

	verificationIDStr = strings.TrimSpace(verificationIDStr)
	cfRefID = strings.TrimSpace(cfRefID)

	if verificationIDStr != "" {
		vByVendor, err = s.repo.GetVerificationByVendorRefID(ctx, verificationIDStr)
		if err != nil && !isVerificationNotFound(err) {
			return nil, fmt.Errorf("kyc service: lookup verification by vendor ref %q: %w", verificationIDStr, err)
		}
	}
	if cfRefID != "" {
		vByCF, err = s.repo.GetVerificationByCFReferenceID(ctx, cfRefID)
		if err != nil && !isVerificationNotFound(err) {
			return nil, fmt.Errorf("kyc service: lookup verification by cf ref %q: %w", cfRefID, err)
		}
	}
	if vByVendor != nil && vByCF != nil && vByVendor.ID != vByCF.ID {
		return nil, fmt.Errorf("kyc service: conflicting digilocker callback identifiers (%s vs %s)", verificationIDStr, cfRefID)
	}
	v := vByVendor
	if v == nil {
		v = vByCF
	}
	if v == nil {
		return nil, domain.ErrVerificationNotFound
	}
	if v.VendorReferenceID != "" && verificationIDStr != "" && v.VendorReferenceID != verificationIDStr {
		return nil, fmt.Errorf("kyc service: digilocker callback verification_id mismatch (%s vs %s)", v.VendorReferenceID, verificationIDStr)
	}
	if v.CFReferenceID != nil && *v.CFReferenceID != "" && cfRefID != "" && *v.CFReferenceID != cfRefID {
		return nil, fmt.Errorf("kyc service: digilocker callback cf_reference_id mismatch (%s vs %s)", *v.CFReferenceID, cfRefID)
	}
	if (v.CFReferenceID == nil || *v.CFReferenceID == "") && cfRefID != "" {
		if err := s.repo.UpdateCFReferenceIDTx(ctx, v.ID, cfRefID); err != nil {
			return nil, fmt.Errorf("kyc service: persist digilocker cf_reference_id: %w", err)
		}
		v.CFReferenceID = &cfRefID
	}

	// C3-STATE-01: Terminal states (including failed) and completed retrieval
	// (pending_manual_review) are immutable to subsequent callbacks.
	if v.Status == domain.KYCStatusPendingManualReview ||
		v.Status == domain.KYCStatusVerified ||
		v.Status == domain.KYCStatusRejected ||
		v.Status == domain.KYCStatusRevoked ||
		v.Status == domain.KYCStatusExpired ||
		v.Status == domain.KYCStatusFailed {
		return v, nil
	}

	expireOrFail := func(reason string) (*domain.KYCVerification, error) {
		if expRepo, ok := s.repo.(interface {
			ExpireVerificationTx(ctx context.Context, verificationID uuid.UUID, reason, actor string, leaseToken ...uuid.UUID) error
		}); ok {
			if err := expRepo.ExpireVerificationTx(ctx, v.ID, reason, actor); err != nil {
				return nil, fmt.Errorf("kyc service: expire verification on %s: %w", reason, err)
			}
			return s.repo.GetVerificationByID(ctx, v.ID)
		}
		if err := s.repo.FailVerificationTx(ctx, v.ID, reason, actor); err != nil {
			return nil, fmt.Errorf("kyc service: fail verification on %s: %w", reason, err)
		}
		return s.repo.GetVerificationByID(ctx, v.ID)
	}

	// Handle link expiration / user consent failure events
	switch eventType {
	case domain.WebhookEventDigiLockerLinkExpired:
		return expireOrFail("LINK_EXPIRED")
	case domain.WebhookEventDigiLockerConsentDenied:
		if err := s.repo.FailVerificationTx(ctx, v.ID, "CONSENT_DENIED", actor); err != nil {
			return nil, fmt.Errorf("kyc service: fail verification on consent denied: %w", err)
		}
		return s.repo.GetVerificationByID(ctx, v.ID)
	case domain.WebhookEventDigiLockerConsentExpired:
		return expireOrFail("CONSENT_EXPIRED")
	case domain.WebhookEventDigiLockerFailure:
		if err := s.repo.FailVerificationTx(ctx, v.ID, "VERIFICATION_FAILURE", actor); err != nil {
			return nil, fmt.Errorf("kyc service: fail verification on verification failure: %w", err)
		}
		return s.repo.GetVerificationByID(ctx, v.ID)
	}

	if status == string(cashfree.DigiLockerExpired) {
		return expireOrFail("LINK_EXPIRED")
	}
	if status == string(cashfree.DigiLockerConsentDenied) {
		if err := s.repo.FailVerificationTx(ctx, v.ID, "CONSENT_DENIED", actor); err != nil {
			return nil, fmt.Errorf("kyc service: fail verification on consent denied status: %w", err)
		}
		return s.repo.GetVerificationByID(ctx, v.ID)
	}

	// On SUCCESS / AUTHENTICATED: enforce KYC-01 (consent + eAadhaar preflight) and
	// KYC-02 (durable atomic one-shot claim) before retrieving the Aadhaar document.
	if eventType == domain.WebhookEventDigiLockerSuccess || status == string(cashfree.DigiLockerAuthenticated) {
		if s.cashfree == nil {
			return nil, errors.New("kyc service: cashfree client unconfigured")
		}

		// KYC-01: Always verify Cashfree status, e-Aadhaar availability, and AADHAAR
		// document consent before claiming or requesting the document.
		statusRes, err := s.cashfree.GetDigiLockerStatus(ctx, v.VendorReferenceID)
		if err != nil {
			return nil, fmt.Errorf("kyc service: verify digilocker status before document fetch: %w", err)
		}
		if statusRes != nil && statusRes.ReferenceID != "" && (v.CFReferenceID == nil || *v.CFReferenceID != statusRes.ReferenceID) {
			if refErr := s.repo.UpdateCFReferenceIDTx(ctx, v.ID, statusRes.ReferenceID); refErr != nil {
				slog.Error("kyc service: failed persisting digilocker cf_reference_id",
					"verification_id", v.ID, "cf_reference_id", statusRes.ReferenceID, "err", refErr)
			} else {
				v.CFReferenceID = &statusRes.ReferenceID
			}
		}
		if statusRes != nil && statusRes.Status == cashfree.DigiLockerExpired {
			return expireOrFail("LINK_EXPIRED")
		}
		if statusRes != nil && statusRes.Status == cashfree.DigiLockerConsentDenied {
			if err := s.repo.FailVerificationTx(ctx, v.ID, "CONSENT_DENIED", actor); err != nil {
				return nil, fmt.Errorf("kyc service: fail verification on consent denied status: %w", err)
			}
			return s.repo.GetVerificationByID(ctx, v.ID)
		}
		if reason := statusRes.CanRetrieveAadhaarReason(); reason != "" {
			if statusRes == nil || statusRes.Status == cashfree.DigiLockerPending || reason == "not_authenticated" {
				return v, nil
			}
			// eaadhaar_not_available or aadhaar_consent_missing: fail closed with ZERO document requests.
			if err := s.repo.FailVerificationTx(ctx, v.ID, strings.ToUpper(reason), actor); err != nil {
				return nil, fmt.Errorf("kyc service: fail verification on %s: %w", reason, err)
			}
			return s.repo.GetVerificationByID(ctx, v.ID)
		}

		// KYC-02-R1: Load tenant name BEFORE acquiring the claim or issuing the billed
		// Cashfree document request. If this lookup fails, no claim is spent and no
		// provider call is made.
		tenantName, err := s.repo.GetTenantName(ctx, v.TenantID)
		if err != nil {
			return nil, fmt.Errorf("kyc service: load tenant name for digilocker: %w", err)
		}

		// KYC-02: Acquire durable at-most-once retrieval claim BEFORE calling Cashfree.
		claimID := uuid.New()
		fetchRepo, hasDurableFetch := s.repo.(digiLockerDocFetchRepo)
		if hasDurableFetch {
			claimed, claimErr := fetchRepo.ClaimDigiLockerDocFetchTx(ctx, v.ID, claimID)
			if claimErr != nil {
				return nil, fmt.Errorf("kyc service: claim digilocker doc fetch: %w", claimErr)
			}
			if !claimed {
				return v, nil
			}
		} else {
			if _, loaded := s.docFetchClaims.LoadOrStore(v.ID, claimID); loaded {
				return v, nil
			}
		}

		finalizeFetch := func(st domain.DigiLockerDocFetchStatus, code string) {
			if !hasDurableFetch {
				return
			}
			if finErr := fetchRepo.CompleteDigiLockerDocFetchTx(ctx, v.ID, claimID, st, code); finErr != nil {
				slog.Error("kyc service: failed finalizing digilocker doc fetch state",
					"verification_id", v.ID, "state", st, "code", code, "err", finErr)
			}
		}

		doc, err := s.cashfree.GetDigiLockerAadhaar(ctx, v.VendorReferenceID)
		if err != nil {
			if errors.Is(err, cashfree.ErrDigiLockerPending) {
				// HTTP 202: keep claim consumed, record awaiting_provider, NEVER retry doc fetch.
				finalizeFetch(domain.DocFetchAwaitingProvider, "provider_pending_202")
				return v, nil
			}
			var netErr net.Error
			var apiErr *cashfree.APIError
			if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
				finalizeFetch(domain.DocFetchOutcomeUnknown, "provider_timeout")
			} else if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 {
				finalizeFetch(domain.DocFetchFailed, "provider_error")
			} else {
				// 5xx or ambiguous transport failure: outcome is uncertain; keep claim consumed.
				finalizeFetch(domain.DocFetchOutcomeUnknown, "provider_error")
			}
			return nil, fmt.Errorf("kyc service: get digilocker aadhaar: %w", err)
		}

		if doc.Status == cashfree.DigiLockerAadhaarNotLinked {
			finalizeFetch(domain.DocFetchFailed, "aadhaar_not_linked")
			if err := s.repo.FailVerificationTx(ctx, v.ID, "AADHAAR_NOT_LINKED", actor); err != nil {
				return nil, fmt.Errorf("kyc service: fail verification on aadhaar not linked: %w", err)
			}
			return s.repo.GetVerificationByID(ctx, v.ID)
		}

		nameCmp := domain.CompareNames(tenantName, doc.Name)
		nameMismatch := !nameCmp.Matched

		canonicalDOB, isDedupable, _ := domain.NormalizeDOB(doc.DOB)
		var majorityDate *time.Time
		var identityHash string
		var hashKeyVersion int16
		var candidates []domain.IdentityHashCandidate
		if isDedupable {
			if dobParsed, dobErr := time.Parse("2006-01-02", canonicalDOB); dobErr == nil && !dobParsed.After(time.Now().UTC()) {
				majorityDate, _ = domain.MajorityDateFromDOB(canonicalDOB)
			}
			normName := domain.NormalizeName(doc.Name)
			identityHash, hashKeyVersion, candidates = s.computeIdentityHashes(normName, canonicalDOB, doc.Gender, doc.MaskedUID)
		}
		// Clear raw identity PII immediately after comparison and fingerprint generation.
		doc.Name = ""
		doc.DOB = ""
		doc.Gender = ""

		// ADR-005 INVARIANT: All verification methods (including DigiLocker) require
		// explicit manual owner review. Route every successful DigiLocker retrieval to
		// pending_manual_review with provider evidence attached; never auto-verify.
		ocrMap := map[string]any{
			"document_type":     "aadhaar",
			"source":            "digilocker",
			"dob_exact":         isDedupable,
			"masked_uid":        doc.MaskedUID,
			"name_mismatch":     nameMismatch,
			"name_match_score":  nameCmp.Score,
			"name_match_reason": nameCmp.Reason,
		}
		if majorityDate != nil {
			ocrMap["majority_date"] = majorityDate.Format("2006-01-02")
		}
		ocrJSON, _ := json.Marshal(ocrMap)

		// KYC-02-R1: Persist evidence, manual-review state, and digilocker_doc_fetch_status='fetched'
		// atomically in ONE database transaction. Retry bounded DB persistence using the
		// already-received bytes; NEVER call Cashfree again during retries.
		const maxPersistAttempts = 3
		atomicRepo, hasAtomic := s.repo.(digiLockerAtomicEvidenceRepo)
		var lastErr error
		for attempt := 1; attempt <= maxPersistAttempts; attempt++ {
			var persisted *domain.KYCVerification
			if hasAtomic {
				persisted, lastErr = atomicRepo.SubmitManualReviewAndMarkFetchedTx(
					ctx, v.ID, claimID, doc.MaskedUID, identityHash, hashKeyVersion,
					candidates, string(ocrJSON), doc.PhotoBytes, "image/jpeg", actor,
				)
			} else {
				persisted, lastErr = s.submitManualReview(
					ctx, v.ID, doc.MaskedUID, identityHash, hashKeyVersion,
					candidates, string(ocrJSON), "", doc.PhotoBytes, "image/jpeg", actor, "aadhaar",
				)
				if lastErr == nil {
					finalizeFetch(domain.DocFetchFetched, "")
				}
			}
			if lastErr == nil {
				return persisted, nil
			}
			if attempt < maxPersistAttempts && ctx.Err() == nil {
				timer := time.NewTimer(time.Duration(attempt*50) * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					lastErr = ctx.Err()
				case <-timer.C:
				}
				if ctx.Err() != nil {
					break
				}
			}
		}
		// Never mark fetched if persistence failed; leave claim in_flight so watchdog marks outcome_unknown.
		return nil, fmt.Errorf("kyc service: persist digilocker evidence: %w", lastErr)
	}

	return v, nil
}

// PollDigiLockerStatus checks the live status of an in-flight DigiLocker session.
// KYC-02: This endpoint is strictly read-only with respect to Aadhaar documents.
// It NEVER calls GetDigiLockerAadhaar or ProcessDigiLockerCallback.
func (s *Service) PollDigiLockerStatus(ctx context.Context, tenantID uuid.UUID, actor string) (*domain.KYCVerification, error) {
	v, err := s.repo.GetActiveVerificationByTenant(ctx, tenantID)
	if errors.Is(err, domain.ErrVerificationNotFound) {
		return nil, domain.ErrVerificationNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("kyc service: load active verification for digilocker poll: %w", err)
	}
	if v == nil {
		return nil, domain.ErrVerificationNotFound
	}
	if (v.Status != domain.KYCStatusPending && v.Status != domain.KYCStatusRequestUnknown) || v.Method != domain.KYCMethodDigiLocker {
		return v, nil
	}
	if s.cashfree == nil {
		return v, nil
	}
	res, err := s.cashfree.GetDigiLockerStatus(ctx, v.VendorReferenceID)
	if err != nil {
		return nil, fmt.Errorf("kyc service: poll digilocker status: %w", err)
	}
	if res.ReferenceID != "" && (v.CFReferenceID == nil || *v.CFReferenceID != res.ReferenceID) {
		if refErr := s.repo.UpdateCFReferenceIDTx(ctx, v.ID, res.ReferenceID); refErr != nil {
			slog.Error("kyc service: failed persisting polled digilocker cf_reference_id",
				"verification_id", v.ID, "cf_reference_id", res.ReferenceID, "err", refErr)
			return nil, fmt.Errorf("kyc service: persist polled digilocker reference id: %w", refErr)
		}
		v.CFReferenceID = &res.ReferenceID
	}

	expireOrFail := func(reason string) (*domain.KYCVerification, error) {
		if expRepo, ok := s.repo.(interface {
			ExpireVerificationTx(ctx context.Context, verificationID uuid.UUID, reason, actor string, leaseToken ...uuid.UUID) error
		}); ok {
			if err := expRepo.ExpireVerificationTx(ctx, v.ID, reason, actor); err != nil {
				return nil, fmt.Errorf("kyc service: expire verification on %s: %w", reason, err)
			}
			return s.repo.GetVerificationByID(ctx, v.ID)
		}
		if err := s.repo.FailVerificationTx(ctx, v.ID, reason, actor); err != nil {
			return nil, fmt.Errorf("kyc service: fail verification on %s: %w", reason, err)
		}
		return s.repo.GetVerificationByID(ctx, v.ID)
	}

	switch res.Status {
	case cashfree.DigiLockerExpired:
		return expireOrFail("LINK_EXPIRED")
	case cashfree.DigiLockerConsentDenied:
		if err := s.repo.FailVerificationTx(ctx, v.ID, "CONSENT_DENIED", actor); err != nil {
			return nil, fmt.Errorf("kyc service: fail verification on consent denied status: %w", err)
		}
		return s.repo.GetVerificationByID(ctx, v.ID)
	case cashfree.DigiLockerAuthenticated:
		if reason := res.CanRetrieveAadhaarReason(); reason != "" && reason != "not_authenticated" {
			if err := s.repo.FailVerificationTx(ctx, v.ID, strings.ToUpper(reason), actor); err != nil {
				return nil, fmt.Errorf("kyc service: fail verification on %s: %w", reason, err)
			}
			return s.repo.GetVerificationByID(ctx, v.ID)
		}
		// Never retrieve documents from browser polling; wait for durable webhook/backend processing.
		return v, nil
	default:
		return v, nil
	}
}

// CanTenantPay determines if the tenant can make rent payments under the current KYC state and property policy.
func (s *Service) CanTenantPay(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	v, err := s.repo.GetActiveVerificationByTenant(ctx, tenantID)
	if errors.Is(err, domain.ErrVerificationNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("kyc service: check tenant payment eligibility: %w", err)
	}
	if v == nil {
		return false, nil
	}
	if v.IsValid(time.Now().UTC()) {
		return true, nil
	}
	// Fail closed: only a verified, non-expired identity can pay. A document in manual review
	// does not grant payment access, and an expired verification blocks payment immediately.
	return false, nil
}

// GetVerificationByCFReferenceID retrieves a verification record by Cashfree's gateway reference ID.
func (s *Service) GetVerificationByCFReferenceID(ctx context.Context, cfRefID string) (*domain.KYCVerification, error) {
	return s.repo.GetVerificationByCFReferenceID(ctx, cfRefID)
}
