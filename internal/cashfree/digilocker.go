package cashfree

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DigiLocker client for Cashfree Secure ID (Verification Suite).
//
// Flow (Cashfree "DigiLocker Integration" guide):
//  1. CreateDigiLockerURL  - POST /digilocker; the tenant opens the returned URL.
//  2. The tenant signs in (or signs up) to DigiLocker and gives consent.
//  3. GetDigiLockerStatus  - GET /digilocker; also delivered by webhook.
//  4. GetDigiLockerAadhaar - GET /digilocker/document/AADHAAR after AUTHENTICATED.
//
// Provider Architecture Note (KYC-CF-01):
// Cashfree's Verify Account endpoint requires an explicit mobile_number or
// aadhaar_number. This integration accepts only an explicitly supplied mobile
// number; it never infers one from a tenant profile or sends Aadhaar for a
// preflight. The application currently does not collect that identifier in its
// DigiLocker initiation flow, so CASHFREE_KYC_DIGILOCKER_VERIFY_ACCOUNT_PREFLIGHT
// must remain disabled until the product flow explicitly supplies one and the
// behavior is verified in the Cashfree sandbox.
//
// Data minimisation: only the fields KYC needs are decoded. Address, care-of and the
// XML file link are never read, so they cannot be stored or logged by mistake.
//
// Contract Verification Gate (KYC-01):
// Cashfree publishes official Secure ID DigiLocker API schemas for
// Create DigiLocker URL (POST /digilocker) and Verify DigiLocker Account
// (POST /digilocker/verify-account) at:
//   - https://www.cashfree.com/docs/api-reference/vrs/v2/digilocker/create-digilocker-url
//   - https://www.cashfree.com/docs/api-reference/vrs/v2/digilocker/verify-digilocker-account
// These request/response shapes are covered by mocked contract tests; live Cashfree
// sandbox verification against the merchant account remains a pre-deployment gate.

const maxDigiLockerResponseBytes = 1 << 20 // 1 MiB

// DigiLockerStatus is the state of a DigiLocker consent session.
type DigiLockerStatus string

const (
	DigiLockerPending       DigiLockerStatus = "PENDING"
	DigiLockerAuthenticated DigiLockerStatus = "AUTHENTICATED"
	DigiLockerExpired       DigiLockerStatus = "EXPIRED"
	DigiLockerConsentDenied DigiLockerStatus = "CONSENT_DENIED"
)

// IsTerminal reports whether the session can no longer change state.
func (s DigiLockerStatus) IsTerminal() bool {
	switch s {
	case DigiLockerAuthenticated, DigiLockerExpired, DigiLockerConsentDenied:
		return true
	default:
		return false
	}
}

// Document-fetch status values (Get Document API).
const (
	DigiLockerDocSuccess       = "SUCCESS"
	DigiLockerAadhaarNotLinked = "AADHAAR_NOT_LINKED"
)

// DigiLocker user flows accepted by Create URL.
const (
	DigiLockerFlowSignIn = "signin"
	DigiLockerFlowSignUp = "signup"
)

// ErrDigiLockerPending means Cashfree has not finished preparing the document (HTTP 202).
// It is transient: retry later.
var ErrDigiLockerPending = errors.New("cashfree digilocker: document not ready yet")

// CreateDigiLockerURLInput is the request for CreateDigiLockerURL.
type CreateDigiLockerURLInput struct {
	// VerificationID is our own unique id for this session. Use the vendor ref id we store.
	VerificationID string
	// RedirectURL is where DigiLocker sends the tenant afterwards. Must be https.
	RedirectURL string
	// UserFlow is optional: "signin", "signup", or empty to let Cashfree decide.
	UserFlow string
}

// VerifyDigiLockerAccountInput is the request for VerifyDigiLockerAccount.
type VerifyDigiLockerAccountInput struct {
	VerificationID string
	MobileNumber   string // required by Cashfree; must be explicitly supplied, never inferred
}

const (
	DigiLockerAccountExists   = "ACCOUNT_EXISTS"
	DigiLockerAccountNotFound = "ACCOUNT_NOT_FOUND"
)

// DigiLockerAccountResult is the response from POST /digilocker/verify-account.
type DigiLockerAccountResult struct {
	VerificationID string
	ReferenceID    string
	Status         string
}

// VerifyDigiLockerAccount checks DigiLocker account status before creating a consent URL.
func (c *Client) VerifyDigiLockerAccount(ctx context.Context, in VerifyDigiLockerAccountInput) (*DigiLockerAccountResult, error) {
	if !c.cfg.Enabled() {
		return nil, fmt.Errorf("cashfree: not configured")
	}
	in.VerificationID = strings.TrimSpace(in.VerificationID)
	in.MobileNumber = strings.TrimSpace(in.MobileNumber)
	if in.VerificationID == "" {
		return nil, errors.New("cashfree digilocker: verification id is required")
	}
	if in.MobileNumber == "" {
		return nil, errors.New("cashfree digilocker: explicit mobile number is required for verify-account")
	}
	body, err := json.Marshal(struct {
		VerificationID string `json:"verification_id"`
		MobileNumber   string `json:"mobile_number"`
	}{
		VerificationID: in.VerificationID,
		MobileNumber:   in.MobileNumber,
	})
	if err != nil {
		return nil, fmt.Errorf("cashfree digilocker: encode verify account: %w", err)
	}
	raw, _, err := c.digiLockerDo(ctx, http.MethodPost, "/digilocker/verify-account", nil, body)
	if err != nil {
		return nil, err
	}
	var out struct {
		VerificationID string     `json:"verification_id"`
		ReferenceID    ProviderID `json:"reference_id"`
		Status         string     `json:"status"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &CorruptDocumentError{Reason: "digilocker verify account: invalid json"}
	}
	return &DigiLockerAccountResult{
		VerificationID: out.VerificationID,
		ReferenceID:    string(out.ReferenceID),
		Status:         strings.TrimSpace(out.Status),
	}, nil
}

// DigiLockerSession is the result of CreateDigiLockerURL.
type DigiLockerSession struct {
	VerificationID string
	ReferenceID    string
	URL            string
	Status         DigiLockerStatus
}

// DigiLockerStatusResult is the result of GetDigiLockerStatus.
// KYC-01: Includes the minimum consent and availability fields required by Cashfree
// before retrieving the AADHAAR document.
type DigiLockerStatusResult struct {
	VerificationID          string
	ReferenceID             string
	Status                  DigiLockerStatus
	EAadhaar                string
	DocumentConsent         []string
	DocumentConsentValidity string
}

// CanRetrieveAadhaarReason returns "" when the status response satisfies all three
// Cashfree preconditions for retrieving the AADHAAR document:
//  1. status == AUTHENTICATED
//  2. user_details.eaadhaar == Y
//  3. document_consent includes AADHAAR
//
// Otherwise it returns a safe, PII-free reason code.
func (r *DigiLockerStatusResult) CanRetrieveAadhaarReason() string {
	if r == nil {
		return "status_unavailable"
	}
	if r.Status != DigiLockerAuthenticated {
		return "not_authenticated"
	}
	if !strings.EqualFold(strings.TrimSpace(r.EAadhaar), "Y") {
		return "eaadhaar_not_available"
	}
	for _, doc := range r.DocumentConsent {
		if strings.EqualFold(strings.TrimSpace(doc), "AADHAAR") {
			return ""
		}
	}
	return "aadhaar_consent_missing"
}

// CanRetrieveAadhaar reports whether the session is eligible for a single AADHAAR fetch.
func (r *DigiLockerStatusResult) CanRetrieveAadhaar() bool {
	return r.CanRetrieveAadhaarReason() == ""
}

// DigiLockerAadhaar holds the minimum Aadhaar fields KYC needs.
type DigiLockerAadhaar struct {
	VerificationID string
	ReferenceID    string
	// Status is DigiLockerDocSuccess or DigiLockerAadhaarNotLinked.
	Status    string
	MaskedUID string // for example "xxxxxxxx5647"
	Name      string
	DOB       string // Cashfree format DD-MM-YYYY; empty if only YearOfBirth is known
	Gender    string
	// YearOfBirth is set when the full date is not available.
	YearOfBirth int
	PhotoBytes  []byte
}

// CreateDigiLockerURL starts a DigiLocker consent session for an Aadhaar document.
func (c *Client) CreateDigiLockerURL(ctx context.Context, in CreateDigiLockerURLInput) (*DigiLockerSession, error) {
	if !c.cfg.Enabled() {
		return nil, fmt.Errorf("cashfree: not configured")
	}
	in.VerificationID = strings.TrimSpace(in.VerificationID)
	in.RedirectURL = strings.TrimSpace(in.RedirectURL)
	if in.VerificationID == "" {
		return nil, errors.New("cashfree digilocker: verification id is required")
	}
	if !strings.HasPrefix(in.RedirectURL, "https://") {
		return nil, errors.New("cashfree digilocker: redirect url must start with https://")
	}
	switch in.UserFlow {
	case "", DigiLockerFlowSignIn, DigiLockerFlowSignUp:
	default:
		return nil, fmt.Errorf("cashfree digilocker: unsupported user flow %q", in.UserFlow)
	}

	body, err := json.Marshal(struct {
		VerificationID    string   `json:"verification_id"`
		DocumentRequested []string `json:"document_requested"`
		RedirectURL       string   `json:"redirect_url"`
		UserFlow          string   `json:"user_flow,omitempty"`
	}{in.VerificationID, []string{"AADHAAR"}, in.RedirectURL, in.UserFlow})
	if err != nil {
		return nil, fmt.Errorf("cashfree digilocker: encode create url: %w", err)
	}

	raw, _, err := c.digiLockerDo(ctx, http.MethodPost, "/digilocker", nil, body)
	if err != nil {
		return nil, err
	}
	var out struct {
		VerificationID string     `json:"verification_id"`
		ReferenceID    ProviderID `json:"reference_id"`
		URL            string     `json:"url"`
		Status         string     `json:"status"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &CorruptDocumentError{Reason: "digilocker create url: invalid json"}
	}
	if err := validateDigiLockerURL(out.URL); err != nil {
		return nil, err
	}
	return &DigiLockerSession{
		VerificationID: out.VerificationID,
		ReferenceID:    string(out.ReferenceID),
		URL:            out.URL,
		Status:         DigiLockerStatus(out.Status),
	}, nil
}

// validateDigiLockerURL fails closed: the URL is shown to the tenant's browser, so a tampered
// or malformed response must never be passed on. Cashfree serves it from *.cashfree.com.
func validateDigiLockerURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return &CorruptDocumentError{Reason: "digilocker create url: response url is not https"}
	}
	host := strings.ToLower(u.Hostname())
	if host != "cashfree.com" && !strings.HasSuffix(host, ".cashfree.com") {
		return &CorruptDocumentError{Reason: "digilocker create url: response host is not a cashfree domain"}
	}
	return nil
}

// GetDigiLockerStatus returns the current state of a consent session.
func (c *Client) GetDigiLockerStatus(ctx context.Context, verificationID string) (*DigiLockerStatusResult, error) {
	if !c.cfg.Enabled() {
		return nil, fmt.Errorf("cashfree: not configured")
	}
	verificationID = strings.TrimSpace(verificationID)
	if verificationID == "" {
		return nil, errors.New("cashfree digilocker: verification id is required")
	}
	raw, _, err := c.digiLockerDo(ctx, http.MethodGet, "/digilocker",
		url.Values{"verification_id": {verificationID}}, nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		VerificationID string     `json:"verification_id"`
		ReferenceID    ProviderID `json:"reference_id"`
		Status         string     `json:"status"`
		UserDetails    *struct {
			EAadhaar string `json:"eaadhaar"`
		} `json:"user_details"`
		DocumentConsent         []string `json:"document_consent"`
		DocumentConsentValidity string   `json:"document_consent_validity"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &CorruptDocumentError{Reason: "digilocker status: invalid json"}
	}
	if out.Status == "" {
		return nil, &CorruptDocumentError{Reason: "digilocker status: missing status"}
	}
	res := &DigiLockerStatusResult{
		VerificationID:          out.VerificationID,
		ReferenceID:             string(out.ReferenceID),
		Status:                  DigiLockerStatus(out.Status),
		DocumentConsent:         out.DocumentConsent,
		DocumentConsentValidity: strings.TrimSpace(out.DocumentConsentValidity),
	}
	if out.UserDetails != nil {
		res.EAadhaar = strings.TrimSpace(out.UserDetails.EAadhaar)
	}
	return res, nil
}

// isMaskedAadhaarBytes verifies that a JSON string token containing an Aadhaar number is
// properly masked (e.g. XXXXXXXX1234, XXXX-XXXX-1234, or ********1234) without converting
// an unmasked 12-digit number into an immutable Go string.
func isMaskedAadhaarBytes(raw []byte) bool {
	s := bytes.TrimSpace(raw)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	s = bytes.TrimSpace(s)
	var clean [12]byte
	n := 0
	for _, b := range s {
		if b == '-' || b == ' ' {
			continue
		}
		if n >= 12 {
			return false
		}
		clean[n] = b
		n++
	}
	if n != 12 {
		return false
	}
	for i := 0; i < 8; i++ {
		c := clean[i]
		if c != 'x' && c != 'X' && c != '*' {
			return false
		}
	}
	for i := 8; i < 12; i++ {
		c := clean[i]
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func parseRetryAfter(val string) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(val); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// isMaskedAadhaar verifies that an Aadhaar number is properly masked (e.g. XXXXXXXX1234,
// XXXX-XXXX-1234, or ********1234). It strictly rejects unmasked 12-digit Aadhaar numbers
// to comply with UIDAI guidelines and DPDP Section 8(5).
func isMaskedAadhaar(s string) bool {
	return isMaskedAadhaarBytes([]byte(s))
}

// GetDigiLockerAadhaar fetches the Aadhaar details after the session is AUTHENTICATED.
//
// It returns ErrDigiLockerPending for HTTP 202. A successful call with
// Status == DigiLockerAadhaarNotLinked is not an error: the tenant has no Aadhaar in DigiLocker.
func (c *Client) GetDigiLockerAadhaar(ctx context.Context, verificationID string) (*DigiLockerAadhaar, error) {
	if !c.cfg.Enabled() {
		return nil, fmt.Errorf("cashfree: not configured")
	}
	verificationID = strings.TrimSpace(verificationID)
	if verificationID == "" {
		return nil, errors.New("cashfree digilocker: verification id is required")
	}
	raw, status, err := c.digiLockerDo(ctx, http.MethodGet, "/digilocker/document/AADHAAR",
		url.Values{"verification_id": {verificationID}}, nil)
	if err != nil {
		return nil, err
	}
	// C3-DATA-01: Clear mutable HTTP response buffer before returning.
	defer zeroBytes(raw)
	if status == http.StatusAccepted {
		return nil, ErrDigiLockerPending
	}
	var out struct {
		VerificationID string          `json:"verification_id"`
		ReferenceID    ProviderID      `json:"reference_id"`
		Status         string          `json:"status"`
		UID            json.RawMessage `json:"uid"`
		AadhaarNumber  json.RawMessage `json:"aadhaar_number"`
		Name           string          `json:"name"`
		DOB            string          `json:"dob"`
		Gender         string          `json:"gender"`
		YearOfBirth    int             `json:"year_of_birth"`
		PhotoLink      string          `json:"photo_link"`
	}
	defer func() {
		zeroBytes(out.UID)
		zeroBytes(out.AadhaarNumber)
	}()
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &CorruptDocumentError{Reason: "digilocker aadhaar: invalid json"}
	}
	res := &DigiLockerAadhaar{
		VerificationID: out.VerificationID,
		ReferenceID:    string(out.ReferenceID),
		Status:         out.Status,
	}
	switch out.Status {
	case DigiLockerAadhaarNotLinked:
		return res, nil
	case DigiLockerDocSuccess:
	default:
		return nil, &CorruptDocumentError{Reason: "digilocker aadhaar: unexpected status " + out.Status}
	}

	rawUID := bytes.TrimSpace(out.UID)
	if len(rawUID) == 0 || bytes.Equal(rawUID, []byte("null")) || bytes.Equal(rawUID, []byte(`""`)) {
		rawUID = bytes.TrimSpace(out.AadhaarNumber)
	}

	// A "SUCCESS" without identity fields must never reach the verification pipeline.
	if strings.TrimSpace(out.Name) == "" || len(rawUID) == 0 || bytes.Equal(rawUID, []byte("null")) || bytes.Equal(rawUID, []byte(`""`)) ||
		(strings.TrimSpace(out.DOB) == "" && out.YearOfBirth == 0) {
		return nil, &CorruptDocumentError{Reason: "digilocker aadhaar: success response is missing identity fields"}
	}
	// C3-DATA-01: Validate masking on the mutable byte slice BEFORE creating a Go string.
	if !isMaskedAadhaarBytes(rawUID) {
		return nil, &CorruptDocumentError{Reason: "digilocker aadhaar: UID/aadhaar_number is not properly masked"}
	}
	var maskedUID string
	if err := json.Unmarshal(rawUID, &maskedUID); err != nil {
		return nil, &CorruptDocumentError{Reason: "digilocker aadhaar: invalid masked uid format"}
	}
	res.MaskedUID = strings.TrimSpace(maskedUID)
	res.Name = strings.TrimSpace(out.Name)
	res.DOB = strings.TrimSpace(out.DOB)
	res.Gender = strings.TrimSpace(out.Gender)
	res.YearOfBirth = out.YearOfBirth
	if out.PhotoLink != "" {
		// photo_link is a Base64 image. A bad photo must not block KYC; the photo is optional.
		if b, decErr := base64.StdEncoding.DecodeString(out.PhotoLink); decErr == nil {
			res.PhotoBytes = b
		}
	}
	return res, nil
}

// DigiLockerErrorCode extracts Cashfree's machine code (for example "consent_not_granted",
// "url_expired", "session_expired") from an APIError body. It returns "" for other errors.
func DigiLockerErrorCode(err error) string {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return ""
	}
	var body struct {
		Code string `json:"code"`
	}
	if json.Unmarshal([]byte(apiErr.Body), &body) != nil {
		return ""
	}
	return body.Code
}

// digiLockerDo sends one signed Secure ID request. It returns the body and status for 2xx
// (including 202) and an *APIError for everything else. The body size is capped.
func (c *Client) digiLockerDo(ctx context.Context, method, path string, query url.Values, body []byte) ([]byte, int, error) {
	endpoint := c.verificationEndpoint() + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, rdr)
	if err != nil {
		return nil, 0, err
	}
	if err := c.signKYC(req); err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.kycClient().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, readErr := io.ReadAll(io.LimitReader(resp.Body, maxDigiLockerResponseBytes+1))
	if readErr != nil {
		return nil, 0, fmt.Errorf("cashfree digilocker: read response body: %w", readErr)
	}
	if len(b) > maxDigiLockerResponseBytes {
		zeroBytes(b)
		return nil, 0, &CorruptDocumentError{Reason: "digilocker response exceeds maximum size of 1 MiB"}
	}
	if resp.StatusCode >= 300 {
		bodyStr := string(b)
		zeroBytes(b)
		return nil, resp.StatusCode, &APIError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       bodyStr,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}
	return b, resp.StatusCode, nil
}

// KYCFraudChecks holds document fraud indicators reported by Cashfree Smart OCR.
type KYCFraudChecks struct {
	IsForged        bool `json:"is_forged"`
	IsScreenshot    bool `json:"is_screenshot"`
	IsPhotoOfScreen bool `json:"is_photo_of_screen"`
}

// NormalizedKYCWebhook is the canonical, provider-normalized KYC webhook event.
type NormalizedKYCWebhook struct {
	Version        string
	EventType      string
	EventTime      string
	VerificationID string
	ReferenceID    string
	Status         string
	DocumentType   string
	IsDigiLocker   bool
	FraudChecks    KYCFraudChecks
}

type digiLockerWebhookV1Data struct {
	VerificationID string     `json:"verification_id"`
	ReferenceID    ProviderID `json:"reference_id"`
	Status         string     `json:"status"`
}

type kycWebhookEnvelopeDTO struct {
	Version        string          `json:"version"`
	Event          string          `json:"event"`
	EventType      string          `json:"event_type"`
	Type           string          `json:"type"`
	EventTime      string          `json:"event_time"`
	Data           json.RawMessage `json:"data"`
	VerificationID string          `json:"verification_id"`
	ReferenceID    ProviderID      `json:"reference_id"`
	Status         string          `json:"status"`
	DocumentType   string          `json:"document_type"`
	FraudChecks    KYCFraudChecks  `json:"fraud_checks"`
}

// ParseKYCWebhook decodes and normalizes Cashfree DigiLocker (v1 nested data envelope)
// and legacy flat Smart OCR webhook payloads without retaining raw identity PII.
func ParseKYCWebhook(raw []byte) (*NormalizedKYCWebhook, error) {
	var env kycWebhookEnvelopeDTO
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("cashfree kyc webhook: invalid json: %w", err)
	}

	version := strings.ToLower(strings.TrimSpace(env.Version))
	if version != "" && version != "v1" {
		return nil, fmt.Errorf("cashfree kyc webhook: unsupported version %q", env.Version)
	}

	eventType := strings.TrimSpace(env.Event)
	if eventType == "" {
		eventType = strings.TrimSpace(env.EventType)
	}
	if eventType == "" {
		eventType = strings.TrimSpace(env.Type)
	}

	out := &NormalizedKYCWebhook{
		Version:      version,
		EventType:    eventType,
		EventTime:    strings.TrimSpace(env.EventTime),
		DocumentType: strings.TrimSpace(env.DocumentType),
		FraudChecks:  env.FraudChecks,
	}

	trimmedData := bytes.TrimSpace(env.Data)
	hasData := len(trimmedData) > 0 && !bytes.Equal(trimmedData, []byte("null"))
	if hasData {
		var v1 digiLockerWebhookV1Data
		if err := json.Unmarshal(trimmedData, &v1); err != nil {
			return nil, fmt.Errorf("cashfree kyc webhook: malformed v1 data envelope: %w", err)
		}
		out.VerificationID = strings.TrimSpace(v1.VerificationID)
		out.ReferenceID = strings.TrimSpace(string(v1.ReferenceID))
		out.Status = strings.TrimSpace(v1.Status)
		out.IsDigiLocker = true
	} else {
		if version == "v1" {
			return nil, errors.New("cashfree kyc webhook: v1 envelope missing data object")
		}
		out.VerificationID = strings.TrimSpace(env.VerificationID)
		out.ReferenceID = strings.TrimSpace(string(env.ReferenceID))
		out.Status = strings.TrimSpace(env.Status)
		out.IsDigiLocker = strings.HasPrefix(out.VerificationID, "cf_dgl_") ||
			strings.HasPrefix(out.ReferenceID, "cf_dgl_") ||
			strings.HasPrefix(out.EventType, "DIGILOCKER_")
	}

	if out.VerificationID == "" && out.ReferenceID == "" {
		return nil, errors.New("cashfree kyc webhook: missing verification_id and reference_id")
	}

	return out, nil
}
