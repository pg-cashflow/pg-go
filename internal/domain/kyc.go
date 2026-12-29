package domain

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"
)

type KYCStatus string

const (
	KYCStatusPending             KYCStatus = "pending"
	KYCStatusRequestUnknown      KYCStatus = "request_unknown"
	KYCStatusPendingManualReview KYCStatus = "pending_manual_review"
	KYCStatusVerified            KYCStatus = "verified"
	KYCStatusFailed              KYCStatus = "failed"
	KYCStatusRejected            KYCStatus = "rejected"
	KYCStatusExpired             KYCStatus = "expired"
	KYCStatusRevoked             KYCStatus = "revoked"
)

func (s KYCStatus) IsTerminal() bool {
	switch s {
	case KYCStatusVerified, KYCStatusFailed, KYCStatusRejected, KYCStatusExpired, KYCStatusRevoked:
		return true
	default:
		return false
	}
}

type KYCMethod string

const (
	// KYCMethodDigiLocker is the primary automated identity verification method via Cashfree Secure ID.
	KYCMethodDigiLocker KYCMethod = "digilocker"
	KYCMethodAadhaarOTP KYCMethod = "aadhaar_otp"
	KYCMethodOCR        KYCMethod = "ocr"
	KYCMethodQR         KYCMethod = "qr"
)

// DigiLockerDocFetchStatus represents the durable at-most-once state machine for
// GET /digilocker/document/AADHAAR (KYC-02). No transition returns to not_started
// after a retrieval claim succeeds.
type DigiLockerDocFetchStatus string

const (
	DocFetchNotStarted       DigiLockerDocFetchStatus = "not_started"
	DocFetchInFlight         DigiLockerDocFetchStatus = "in_flight"
	DocFetchFetched          DigiLockerDocFetchStatus = "fetched"
	DocFetchAwaitingProvider DigiLockerDocFetchStatus = "awaiting_provider"
	DocFetchFailed           DigiLockerDocFetchStatus = "failed"
	DocFetchOutcomeUnknown   DigiLockerDocFetchStatus = "outcome_unknown"
)

// Cashfree DigiLocker Webhook Event Types
const (
	WebhookEventDigiLockerSuccess        = "DIGILOCKER_VERIFICATION_SUCCESS"
	WebhookEventDigiLockerLinkExpired    = "DIGILOCKER_VERIFICATION_LINK_EXPIRED"
	WebhookEventDigiLockerConsentDenied  = "DIGILOCKER_VERIFICATION_CONSENT_DENIED"
	WebhookEventDigiLockerConsentExpired = "DIGILOCKER_VERIFICATION_CONSENT_EXPIRED"
	WebhookEventDigiLockerFailure        = "DIGILOCKER_VERIFICATION_FAILURE"
)

type DocumentType string

const (
	DocTypeAadhaar        DocumentType = "aadhaar"
	DocTypePAN            DocumentType = "pan"
	DocTypePassport       DocumentType = "passport"
	DocTypeVoterID        DocumentType = "voter_id"
	DocTypeDrivingLicence DocumentType = "driving_licence"
)

// ParseDocumentType parses and validates a document type string.
// Returns an error for empty or unrecognized values — callers must not silently default to Aadhaar.
// Use this for all new code. The old NormalizeDocumentType is kept for internal pre-validated paths.
func ParseDocumentType(docType string) (DocumentType, error) {
	switch strings.ToLower(strings.TrimSpace(docType)) {
	case "aadhaar", "aadhaar_card":
		return DocTypeAadhaar, nil
	case "pan":
		return DocTypePAN, nil
	case "passport", "passport_front":
		return DocTypePassport, nil
	case "voter_id", "voter":
		return DocTypeVoterID, nil
	case "driving_licence", "driving_license", "dl":
		return DocTypeDrivingLicence, nil
	case "":
		return "", fmt.Errorf("document_type is required")
	default:
		return "", fmt.Errorf("unsupported document_type %q: must be one of aadhaar, pan, passport, voter_id, driving_licence", docType)
	}
}

// NormalizeDocumentType canonicalizes incoming document type strings.
// Deprecated: use ParseDocumentType which rejects unknown types instead of silently defaulting.
// Kept for internal paths that have already validated the type.
func NormalizeDocumentType(docType string) DocumentType {
	dt, err := ParseDocumentType(docType)
	if err != nil {
		return DocTypeAadhaar // legacy fallback — only internal callers that pre-validate should reach this
	}
	return dt
}

// AadhaarOTPMaxAttempts defines the unified retry and burst budget for Aadhaar OTP verification.
// Used concurrently by the API rate-limiter burst capacity and the KYC service retry counter
// to prevent divergence between HTTP 429 rate limiting and logical attempts remaining.
const AadhaarOTPMaxAttempts = 3

// MaxDailyAadhaarOTPRequests defines the daily quota for initiating Aadhaar OTPs per tenant
// to prevent billed-call abuse.
const MaxDailyAadhaarOTPRequests = 5

var (
	ErrAlreadyVerified        = errors.New("kyc: tenant is already verified")
	ErrVerificationNotFound   = errors.New("kyc: verification record not found")
	ErrConsentRevoked         = errors.New("kyc: consent revoked")
	ErrVerificationNotPending = errors.New("kyc: verification is not in pending status")
	ErrVerificationInProgress = errors.New("kyc: verification already in progress")
	ErrDailyOTPLimitExceeded  = errors.New("kyc: daily aadhaar otp request limit exceeded")
	ErrOCRDecryptionFailed    = errors.New("kyc: encrypted ocr data cannot be decrypted")
)

const (
	QRStatusSecure        = "SECURE"
	QRStatusPrimitive     = "PRIMITIVE"
	QRStatusNotPresent    = "NOT_PRESENT"
	QRStatusUnprocessable = "UNPROCESSABLE"
)

type KYCConsent struct {
	ID              uuid.UUID  `json:"id"`
	TenantID        uuid.UUID  `json:"tenant_id"`
	Purpose         string     `json:"purpose"`
	ConsentVersion  string     `json:"consent_version"`
	ConsentText     string     `json:"consent_text"`
	ConsentTextHash string     `json:"consent_text_hash"`
	ConsentGivenAt  time.Time  `json:"consent_given_at"`
	IPAddress       *string    `json:"ip_address,omitempty"`
	UserAgent       *string    `json:"user_agent,omitempty"`
	RevokedAt       *time.Time `json:"revoked_at,omitempty"`
}

func (c *KYCConsent) IsActive() bool {
	return c.RevokedAt == nil
}

type KYCVerification struct {
	ID                 uuid.UUID    `json:"id"`
	TenantID           uuid.UUID    `json:"tenant_id"`
	ConsentID          uuid.UUID    `json:"consent_id"`
	VendorName         string       `json:"vendor_name"`
	VendorReferenceID  string       `json:"vendor_reference_id"`
	CFReferenceID      *string      `json:"cf_reference_id,omitempty"`
	MaskedUID          *string      `json:"masked_uid,omitempty"`
	IdentityHash       *string      `json:"identity_hash,omitempty"`
	HashKeyVersion     int16        `json:"hash_key_version"`
	IsDedupable        bool         `json:"is_dedupable"`
	DuplicateDetected  bool         `json:"duplicate_detected"`
	Method             KYCMethod    `json:"method"`
	DocumentType       DocumentType `json:"document_type,omitempty"`
	Status             KYCStatus    `json:"status"`
	FailureReason      *string      `json:"failure_reason,omitempty"`
	QRStatus           *string      `json:"qr_status,omitempty"`
	NameMismatch       bool         `json:"name_mismatch"`
	VerifiedLegalName  *string      `json:"verified_legal_name,omitempty"`
	AttestedPhotoBytes []byte       `json:"-"`
	PhotoStored        bool         `json:"photo_stored"`
	ReviewedBy         *uuid.UUID   `json:"reviewed_by,omitempty"`
	ReviewedAt         *time.Time   `json:"reviewed_at,omitempty"`
	RejectionReason    *string      `json:"rejection_reason,omitempty"`
	OCRData            *string      `json:"ocr_data,omitempty"`
	DocumentURL        *string      `json:"document_url,omitempty"`
	VerifiedAt         *time.Time   `json:"verified_at,omitempty"`
	ExpiresAt          *time.Time   `json:"expires_at,omitempty"`
	CreatedAt          time.Time    `json:"created_at"`
	UpdatedAt          time.Time    `json:"updated_at"`
}

type IdentityHashCandidate struct {
	HashKeyVersion int16  `json:"-"`
	IdentityHash   string `json:"-"`
}

func (v *KYCVerification) IsValid(now time.Time) bool {
	if v.Status != KYCStatusVerified {
		return false
	}
	if v.ExpiresAt != nil && !now.Before(*v.ExpiresAt) {
		return false
	}
	return true
}

func (v *KYCVerification) IsTerminal() bool {
	return v != nil && v.Status.IsTerminal()
}

func (v *KYCVerification) TrustTier() string {
	if v.Status != KYCStatusVerified {
		return "unverified"
	}
	if v.Method == KYCMethodDigiLocker {
		return "digilocker_verified"
	}
	if v.Method == KYCMethodAadhaarOTP {
		return "aadhaar_otp_verified"
	}
	qr := ""
	if v.QRStatus != nil {
		qr = *v.QRStatus
	}
	if v.Method == KYCMethodQR || qr == QRStatusSecure {
		return "document_secure_qr"
	}
	switch qr {
	case QRStatusPrimitive:
		return "document_legacy_qr"
	case QRStatusUnprocessable:
		return "document_degraded_qr"
	default:
		return "document_ocr_only"
	}
}

// NameComparisonResult holds structured comparison output between profile and attested names.
type NameComparisonResult struct {
	Matched      bool    `json:"matched"`
	Score        float64 `json:"score"`
	Reason       string  `json:"reason"`
	ProfileNorm  string  `json:"profile_norm"`
	AttestedNorm string  `json:"attested_norm"`
}

// CompareNames performs a symmetric token-level comparison after normalization.
// A match requires exact normalized equality OR >= 2/3 token overlap on BOTH sides
// (handling single-character initials only when remaining full tokens match).
func CompareNames(profileName, attestedName string) NameComparisonResult {
	normProfile := NormalizeName(profileName)
	normAttested := NormalizeName(attestedName)
	res := NameComparisonResult{
		ProfileNorm:  normProfile,
		AttestedNorm: normAttested,
	}
	if normProfile == "" || normAttested == "" {
		res.Reason = "empty_name"
		return res
	}
	if normProfile == normAttested {
		res.Matched = true
		res.Score = 1.0
		res.Reason = "exact_normalized_match"
		return res
	}
	pTokens := strings.Fields(normProfile)
	aTokens := strings.Fields(normAttested)
	if len(pTokens) == 0 || len(aTokens) == 0 {
		res.Reason = "empty_tokens"
		return res
	}

	tokenMatch := func(t1, t2 string) bool {
		return t1 == t2 || (len(t1) == 1 && strings.HasPrefix(t2, t1)) || (len(t2) == 1 && strings.HasPrefix(t1, t2))
	}

	pMatched := 0
	for _, pt := range pTokens {
		for _, at := range aTokens {
			if tokenMatch(pt, at) {
				pMatched++
				break
			}
		}
	}
	aMatched := 0
	for _, at := range aTokens {
		for _, pt := range pTokens {
			if tokenMatch(at, pt) {
				aMatched++
				break
			}
		}
	}

	pRatio := float64(pMatched) / float64(len(pTokens))
	aRatio := float64(aMatched) / float64(len(aTokens))
	if pRatio < aRatio {
		res.Score = pRatio
	} else {
		res.Score = aRatio
	}

	// Symmetric threshold: both sides must have >= 2/3 token coverage (prevents 1-of-2 false matches).
	if pMatched > 0 && aMatched > 0 && pRatio >= 0.66 && aRatio >= 0.66 {
		res.Matched = true
		res.Reason = "symmetric_token_match"
		return res
	}
	res.Reason = "token_mismatch"
	return res
}

// IsNameMatch compares two names using structured symmetric token comparison.
func IsNameMatch(profileName, attestedName string) bool {
	return CompareNames(profileName, attestedName).Matched
}

type KYCAuditLog struct {
	ID         int64     `json:"id"`
	TenantID   uuid.UUID `json:"tenant_id"`
	Actor      string    `json:"actor"`
	Action     string    `json:"action"`
	DetailHash *string   `json:"detail_hash,omitempty"`
	PrevHash   *string   `json:"prev_hash,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// NormalizeName applies Unicode NFC normalization, converts to lowercase,
// and collapses multiple whitespace characters into single spaces.
func NormalizeName(name string) string {
	normalized := norm.NFC.String(name)
	fields := strings.Fields(strings.ToLower(normalized))
	return strings.Join(fields, " ")
}

// NormalizeDOB parses common UIDAI date formats into canonical ISO YYYY-MM-DD.
// If only a year is available (YYYY), it normalizes to YYYY-01-01 and returns isDedupable=false.
func NormalizeDOB(dobStr string) (canonicalDOB string, isDedupable bool, err error) {
	trimmed := strings.TrimSpace(dobStr)
	if len(trimmed) == 4 {
		// Year-only format
		var y int
		if _, err := fmt.Sscanf(trimmed, "%d", &y); err == nil && y >= 1900 && y <= 2100 {
			return fmt.Sprintf("%04d-01-01", y), false, nil
		}
	}

	layouts := []string{"2006-01-02", "02-01-2006", "02/01/2006", "2006/01/02"}
	for _, l := range layouts {
		if t, err := time.Parse(l, trimmed); err == nil {
			return t.Format("2006-01-02"), true, nil
		}
	}

	return "", false, fmt.Errorf("kyc: unparseable DOB format %q", dobStr)
}

// ComputeIdentityHash generates an irreversible HMAC-SHA256 signature for deduplication.
func ComputeIdentityHash(secret string, name, dob, gender, maskedUID string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	payload := fmt.Sprintf("%s|%s|%s|%s", NormalizeName(name), dob, strings.ToUpper(strings.TrimSpace(gender)), strings.TrimSpace(maskedUID))
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

// ComputeAuditHash computes the SHA-256 hash for an audit log entry.
func ComputeAuditHash(prevHash string, tenantID uuid.UUID, actor, action, detail string, createdAt time.Time) string {
	h := sha256.New()
	entry := fmt.Sprintf("%s|%s|%s|%s|%s|%s", prevHash, tenantID.String(), actor, action, detail, createdAt.UTC().Format(time.RFC3339Nano))
	h.Write([]byte(entry))
	return hex.EncodeToString(h.Sum(nil))
}

// MajorityDateFromDOB computes the 18th birthday from a canonical YYYY-MM-DD string.
func MajorityDateFromDOB(canonicalDOB string) (*time.Time, error) {
	if canonicalDOB == "" {
		return nil, errors.New("kyc: empty dob")
	}
	dob, err := time.Parse("2006-01-02", canonicalDOB)
	if err != nil {
		return nil, fmt.Errorf("kyc: parse canonical dob %q: %w", canonicalDOB, err)
	}
	majority := dob.AddDate(18, 0, 0)
	return &majority, nil
}
