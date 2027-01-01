package cashfree

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" // #nosec G505 -- Cashfree X-Cf-Signature mandates RSA-OAEP with SHA-1
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

// IsOrderNotFoundError reports whether err is a Cashfree HTTP 404 response with
// provider error code "order_not_found". Generic 404s, 5xx, 429, and network
// errors intentionally return false so callers keep their normal retry policy.
func IsOrderNotFoundError(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		return false
	}
	if apiErr.StatusCode != http.StatusNotFound {
		return false
	}
	return strings.EqualFold(parseProviderErrorCode([]byte(apiErr.Body)), "order_not_found")
}

type Config struct {
	AppID                      string
	SecretKey                  string
	Env                        string // sandbox | production
	APIVersion                 string // e.g. "2026-01-01"
	OrderExpiryDuration        time.Duration
	WebhookReplayWindowSeconds int // replay window in seconds; defaults to 300 if <= 0
	ReturnURL                  string
	NotifyURL                  string
	KYCAuthMode                string // "ip" (default) | "signature"
	KYCPublicKey               *rsa.PublicKey
	KYCClientID                string
	KYCSecretKey               string
	DefaultRefundSpeed         string // "STANDARD" (default) | "INSTANT"
	Now                        func() time.Time
}

func (c Config) WebhookReplayWindow() int {
	if c.WebhookReplayWindowSeconds <= 0 {
		return 300
	}
	return c.WebhookReplayWindowSeconds
}

func (c Config) Enabled() bool {
	return strings.TrimSpace(c.AppID) != "" && strings.TrimSpace(c.SecretKey) != ""
}

func (c Config) baseURL() string {
	if strings.EqualFold(c.Env, "production") {
		return "https://api.cashfree.com/pg"
	}
	return "https://sandbox.cashfree.com/pg"
}

type Client struct {
	cfg          Config
	http         *http.Client
	kycHTTP      *http.Client
	now          func() time.Time
	baseOverride string
}

func (c *Client) endpoint() string {
	if c.baseOverride != "" {
		return strings.TrimRight(c.baseOverride, "/")
	}
	return c.cfg.baseURL()
}

func (c *Client) kycClient() *http.Client {
	if c.kycHTTP != nil {
		return c.kycHTTP
	}
	return c.http
}

func NewClient(cfg Config) *Client {
	return &Client{
		cfg:     cfg,
		http:    newCashfreeHTTPClient(15 * time.Second),
		kycHTTP: newCashfreeHTTPClient(35 * time.Second),
		now:     time.Now,
	}
}

// newCashfreeHTTPClient never follows redirects. Cashfree requests carry
// x-client-secret (and, for some products, additional credentials); forwarding
// those headers to a redirect target would create an avoidable credential leak.
// A redirect is returned to the caller as a non-success response for explicit
// handling rather than silently followed.
func newCashfreeHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// WithBaseURL overrides the Cashfree API base endpoint (e.g. for local test harness or fake gateway).
func (c *Client) WithBaseURL(override string) *Client {
	c.baseOverride = strings.TrimRight(override, "/")
	return c
}

// IsSandbox reports whether the client operates against Cashfree Sandbox.
func (c *Client) IsSandbox() bool {
	return strings.EqualFold(c.cfg.Env, "sandbox")
}

type createOrderBody struct {
	OrderID         string         `json:"order_id"`
	OrderAmount     json.Number    `json:"order_amount"`
	OrderCurrency   string         `json:"order_currency"`
	OrderExpiryTime string         `json:"order_expiry_time"`
	Customer        map[string]any `json:"customer_details"`
	OrderMeta       map[string]any `json:"order_meta"`
	OrderNote       string         `json:"order_note,omitempty"`
}

type createOrderResp struct {
	PaymentSessionID string `json:"payment_session_id"`
}

// MinOrderAmountPaise is Cashfree's documented ₹1 minimum order amount (100 paise).
const MinOrderAmountPaise int64 = 100

// NormalizeCustomerPhone converts a canonical E.164 phone number into Cashfree's
// expected format at the provider adapter boundary without altering internal identity state.
// Indian (+91) numbers are normalized to 10 digits; supported international E.164 numbers
// are preserved verbatim rather than blindly stripping 3 characters.
func NormalizeCustomerPhone(raw string) (string, error) {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "").Replace(cleaned)
	if cleaned == "" {
		return "", fmt.Errorf("cashfree: customer phone required")
	}
	isDigits := func(s string) bool {
		if s == "" {
			return false
		}
		for i := 0; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		}
		return true
	}
	if strings.HasPrefix(cleaned, "+91") {
		rest := cleaned[3:]
		if len(rest) == 10 && isDigits(rest) {
			return rest, nil
		}
		return "", fmt.Errorf("cashfree: invalid Indian phone number")
	}
	if strings.HasPrefix(cleaned, "91") && len(cleaned) == 12 && isDigits(cleaned[2:]) {
		return cleaned[2:], nil
	}
	if len(cleaned) == 10 && isDigits(cleaned) {
		return cleaned, nil
	}
	if strings.HasPrefix(cleaned, "+") && len(cleaned) >= 9 && len(cleaned) <= 16 && isDigits(cleaned[1:]) {
		return cleaned, nil
	}
	return "", fmt.Errorf("cashfree: invalid customer phone format")
}

// CreateUPIOrder is retained as an alias for CreatePaymentOrder for existing callers.
func (c *Client) CreateUPIOrder(ctx context.Context, orderID string, amountPaise int64, customerPhone, note string, idempotencyKey ...string) (string, *time.Time, error) {
	return c.CreatePaymentOrder(ctx, orderID, amountPaise, customerPhone, note, idempotencyKey...)
}

// CreatePaymentOrder creates a Cashfree PG order for all merchant-enabled payment methods.
func (c *Client) CreatePaymentOrder(ctx context.Context, orderID string, amountPaise int64, customerPhone, note string, idempotencyKey ...string) (string, *time.Time, error) {
	if !c.cfg.Enabled() {
		return "", nil, fmt.Errorf("cashfree: not configured")
	}
	if amountPaise < MinOrderAmountPaise {
		return "", nil, fmt.Errorf("cashfree: order amount %d paise is below minimum %d paise", amountPaise, MinOrderAmountPaise)
	}
	normPhone, phoneErr := NormalizeCustomerPhone(customerPhone)
	if phoneErr != nil {
		return "", nil, phoneErr
	}
	expiryDur := c.cfg.OrderExpiryDuration
	if expiryDur <= 0 {
		expiryDur = 30 * time.Minute
	}
	exp := c.now().Add(expiryDur).UTC()

	orderMeta := map[string]any{}
	if c.cfg.ReturnURL != "" {
		orderMeta["return_url"] = c.cfg.ReturnURL
	}
	if c.cfg.NotifyURL != "" {
		orderMeta["notify_url"] = c.cfg.NotifyURL
	}

	customerID := "cust_" + strings.TrimPrefix(normPhone, "+")

	body := createOrderBody{
		OrderID:         orderID,
		OrderAmount:     json.Number(FormatPaiseToRupees(amountPaise)),
		OrderCurrency:   "INR",
		OrderExpiryTime: exp.Format(time.RFC3339),
		Customer:        map[string]any{"customer_id": customerID, "customer_phone": normPhone},
		OrderMeta:       orderMeta,
		OrderNote:       note,
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint()+"/orders", bytes.NewReader(raw))
	if err != nil {
		return "", nil, err
	}
	c.sign(req)
	req.Header.Set("Content-Type", "application/json")
	orderIdempotencyKey := ""
	if len(idempotencyKey) > 0 && strings.TrimSpace(idempotencyKey[0]) != "" {
		orderIdempotencyKey = strings.TrimSpace(idempotencyKey[0])
	} else {
		orderIdempotencyKey = uuid.NewSHA1(uuid.NameSpaceURL, []byte("cashfree:order:"+orderID)).String()
	}
	req.Header.Set("x-idempotency-key", orderIdempotencyKey)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return "", nil, &APIError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       string(b),
		}
	}
	var out createOrderResp
	if err := json.Unmarshal(b, &out); err != nil {
		return "", nil, err
	}
	if strings.TrimSpace(out.PaymentSessionID) == "" {
		return "", nil, fmt.Errorf("cashfree create order: missing payment_session_id")
	}
	return out.PaymentSessionID, &exp, nil
}

var (
	ErrNonINRCurrency        = errors.New("cashfree: non-INR payment currency rejected")
	ErrAmbiguousMultiCapture = errors.New("cashfree: multiple successful captures on order")
)

// NonINRCurrencyError preserves actual gateway capture metadata when a non-INR
// (or empty-currency) capture is rejected.
type NonINRCurrencyError struct {
	OrderID     string
	CFPaymentID string
	AmountPaise int64
	Currency    string
}

func (e *NonINRCurrencyError) Error() string {
	return fmt.Sprintf("%s: order %q payment %q has currency %q", ErrNonINRCurrency, e.OrderID, e.CFPaymentID, e.Currency)
}

func (e *NonINRCurrencyError) Unwrap() error { return ErrNonINRCurrency }

// AmbiguousMultiCaptureError preserves all distinct successful captures on an
// order so callers can persist individual held receipts for manual review.
type AmbiguousMultiCaptureError struct {
	OrderID  string
	Captures []PaymentAttempt
}

func (e *AmbiguousMultiCaptureError) Error() string {
	return fmt.Sprintf("%s: order %q has %d distinct successful payments; ambiguous captures rejected for manual review", ErrAmbiguousMultiCapture, e.OrderID, len(e.Captures))
}

func (e *AmbiguousMultiCaptureError) Unwrap() error { return ErrAmbiguousMultiCapture }

type rawPaymentItem struct {
	CFPaymentID     json.Number `json:"cf_payment_id"`
	PaymentStatus   string      `json:"payment_status"`
	PaymentAmount   json.Number `json:"payment_amount"`
	PaymentCurrency string      `json:"payment_currency"`
	BankReference   string      `json:"bank_reference"`
	PaymentTime     string      `json:"payment_time"`
}

type fetchPaymentsResp struct {
	Payments []rawPaymentItem `json:"payments"`
}

// PaymentAttempt represents a single payment attempt returned by GET /orders/{order_id}/payments.
type PaymentAttempt struct {
	CFPaymentID   string
	PaymentStatus string
	AmountPaise   int64
	Currency      string
	BankReference string
	PaymentTime   string
}

// FetchOrderPayments retrieves all payment attempts for a Cashfree order.
func (c *Client) FetchOrderPayments(ctx context.Context, orderID string) ([]PaymentAttempt, error) {
	if !c.cfg.Enabled() {
		return nil, fmt.Errorf("cashfree: not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint()+"/orders/"+url.PathEscape(orderID)+"/payments", nil)
	if err != nil {
		return nil, err
	}
	c.sign(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return nil, fmt.Errorf("cashfree fetch read response: %w", readErr)
	}
	if resp.StatusCode >= 300 {
		return nil, &APIError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       string(b),
		}
	}
	var out fetchPaymentsResp
	if err := json.Unmarshal(b, &out); err != nil {
		var arr []rawPaymentItem
		if err2 := json.Unmarshal(b, &arr); err2 != nil {
			return nil, err
		}
		out.Payments = arr
	}
	attempts := make([]PaymentAttempt, 0, len(out.Payments))
	for _, p := range out.Payments {
		var parsedPaise int64
		if strings.TrimSpace(p.PaymentAmount.String()) != "" {
			var pErr error
			parsedPaise, pErr = ParseRupeesToPaise(p.PaymentAmount.String())
			if pErr != nil {
				return nil, fmt.Errorf("cashfree fetch parse amount: %w", pErr)
			}
		}
		attempts = append(attempts, PaymentAttempt{
			CFPaymentID:   strings.TrimSpace(p.CFPaymentID.String()),
			PaymentStatus: strings.ToUpper(strings.TrimSpace(p.PaymentStatus)),
			AmountPaise:   parsedPaise,
			Currency:      strings.ToUpper(strings.TrimSpace(p.PaymentCurrency)),
			BankReference: strings.TrimSpace(p.BankReference),
			PaymentTime:   strings.TrimSpace(p.PaymentTime),
		})
	}
	return attempts, nil
}

func (c *Client) FetchSuccessfulPaymentDetails(ctx context.Context, orderID string) (*PaymentAttempt, bool, error) {
	attempts, err := c.FetchOrderPayments(ctx, orderID)
	if err != nil {
		return nil, false, err
	}
	var successes []PaymentAttempt
	seen := make(map[string]struct{})
	for _, p := range attempts {
		if p.PaymentStatus == "SUCCESS" {
			if p.CFPaymentID == "" {
				return nil, false, fmt.Errorf("cashfree fetch: order %q has SUCCESS payment with missing or blank cf_payment_id", orderID)
			}
			if _, dup := seen[p.CFPaymentID]; !dup {
				seen[p.CFPaymentID] = struct{}{}
				successes = append(successes, p)
			}
		}
	}
	if len(successes) == 0 {
		return nil, false, nil
	}
	if len(successes) > 1 {
		return nil, false, &AmbiguousMultiCaptureError{
			OrderID:  orderID,
			Captures: successes,
		}
	}
	s := successes[0]
	return &s, true, nil
}

func (c *Client) FetchSuccessfulPayment(ctx context.Context, orderID string) (cfPaymentID, bankRef string, amountPaise int64, ok bool, err error) {
	s, ok, err := c.FetchSuccessfulPaymentDetails(ctx, orderID)
	if err != nil || !ok || s == nil {
		return "", "", 0, ok, err
	}
	if !strings.EqualFold(strings.TrimSpace(s.Currency), "INR") {
		return "", "", 0, false, &NonINRCurrencyError{
			OrderID:     orderID,
			CFPaymentID: s.CFPaymentID,
			AmountPaise: s.AmountPaise,
			Currency:    s.Currency,
		}
	}
	return s.CFPaymentID, s.BankReference, s.AmountPaise, true, nil
}

// TerminateOrder asks Cashfree to terminate an order, then reads the order
// again. A successful PATCH response may only mean TERMINATION_REQUESTED; the
// returned state is always taken from the subsequent GET.
func (c *Client) TerminateOrder(ctx context.Context, orderID string) (*OrderDetails, error) {
	if !c.cfg.Enabled() {
		return nil, fmt.Errorf("cashfree: not configured")
	}
	if strings.TrimSpace(orderID) == "" {
		return nil, errors.New("cashfree: order_id is required for termination")
	}
	body, err := json.Marshal(map[string]string{"order_status": "TERMINATED"})
	if err != nil {
		return nil, fmt.Errorf("cashfree terminate order marshal: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, c.endpoint()+"/orders/"+url.PathEscape(orderID), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.sign(req)
	resp, patchErr := c.http.Do(req)
	if patchErr == nil {
		defer resp.Body.Close()
		responseBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode >= 300 {
			patchErr = &APIError{StatusCode: resp.StatusCode, Status: resp.Status, Body: string(responseBody)}
		}
	}

	// The GET is authoritative even when the PATCH response is ambiguous. If
	// Cashfree confirms PAID/EXPIRED/TERMINATED, callers can act on that state.
	order, getErr := c.GetOrder(ctx, orderID)
	if getErr != nil {
		if patchErr != nil {
			return nil, errors.Join(fmt.Errorf("cashfree terminate order: %w", patchErr), fmt.Errorf("cashfree verify termination: %w", getErr))
		}
		return nil, fmt.Errorf("cashfree verify termination: %w", getErr)
	}
	if order != nil && (order.OrderStatus == "PAID" || order.OrderStatus == "EXPIRED" || order.OrderStatus == "TERMINATED") {
		return order, nil
	}
	if patchErr != nil {
		return order, fmt.Errorf("cashfree terminate order request: %w", patchErr)
	}
	return order, nil
}

type OrderDetails struct {
	CFOrderID        string
	OrderID          string
	OrderStatus      string
	PaymentSessionID string
	OrderAmountPaise int64
	ExpiresAt        *time.Time
}

// GetOrder fetches order details and current status from Cashfree by order ID.
func (c *Client) GetOrder(ctx context.Context, orderID string) (*OrderDetails, error) {
	if !c.cfg.Enabled() {
		return nil, fmt.Errorf("cashfree: not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint()+"/orders/"+url.PathEscape(orderID), nil)
	if err != nil {
		return nil, err
	}
	c.sign(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return nil, &APIError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       string(b),
		}
	}
	var raw struct {
		CFOrderID        json.Number `json:"cf_order_id"`
		OrderID          string      `json:"order_id"`
		OrderStatus      string      `json:"order_status"`
		PaymentSessionID string      `json:"payment_session_id"`
		OrderAmount      json.Number `json:"order_amount"`
		OrderExpiryTime  string      `json:"order_expiry_time"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("cashfree get order json: %w", err)
	}
	parsedAmount, err := ParseRupeesToPaise(raw.OrderAmount.String())
	if err != nil {
		return nil, fmt.Errorf("cashfree parse order amount: %w", err)
	}
	var exp *time.Time
	if strings.TrimSpace(raw.OrderExpiryTime) != "" {
		if t, tErr := time.Parse(time.RFC3339, raw.OrderExpiryTime); tErr == nil {
			exp = &t
		}
	}
	return &OrderDetails{
		CFOrderID:        raw.CFOrderID.String(),
		OrderID:          raw.OrderID,
		OrderStatus:      strings.ToUpper(strings.TrimSpace(raw.OrderStatus)),
		PaymentSessionID: strings.TrimSpace(raw.PaymentSessionID),
		OrderAmountPaise: parsedAmount,
		ExpiresAt:        exp,
	}, nil
}

type RefundDetails struct {
	CFRefundID   string
	RefundID     string
	OrderID      string
	CFPaymentID  string
	RefundStatus string
	AmountPaise  int64
	RefundType   string
	RefundReason string
}

func (c *Client) FetchRefundStatus(ctx context.Context, orderID, refundID string) (*RefundDetails, error) {
	if !c.cfg.Enabled() {
		return nil, fmt.Errorf("cashfree: not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint()+"/orders/"+url.PathEscape(orderID)+"/refunds/"+url.PathEscape(refundID), nil)
	if err != nil {
		return nil, err
	}
	c.sign(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return nil, &APIError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       string(b),
		}
	}
	var raw struct {
		CFRefundID   ProviderID  `json:"cf_refund_id"`
		RefundID     string      `json:"refund_id"`
		OrderID      string      `json:"order_id"`
		CFPaymentID  ProviderID  `json:"cf_payment_id"`
		RefundStatus string      `json:"refund_status"`
		RefundAmount json.Number `json:"refund_amount"`
		RefundType   string      `json:"refund_type"`
		RefundReason string      `json:"refund_reason"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("cashfree fetch refund json: %w", err)
	}
	parsedAmount, err := ParseRupeesToPaise(raw.RefundAmount.String())
	if err != nil {
		return nil, fmt.Errorf("cashfree parse refund amount: %w", err)
	}
	return &RefundDetails{
		CFRefundID:   raw.CFRefundID.String(),
		RefundID:     raw.RefundID,
		OrderID:      raw.OrderID,
		CFPaymentID:  raw.CFPaymentID.String(),
		RefundStatus: strings.ToUpper(strings.TrimSpace(raw.RefundStatus)),
		AmountPaise:  parsedAmount,
		RefundType:   raw.RefundType,
		RefundReason: raw.RefundReason,
	}, nil
}

var ErrRefundCancellationUnsupported = errors.New("cashfree: refund cancellation endpoint is unverified and disabled")

// CancelRefund is disabled until Cashfree confirms an official refund cancellation endpoint
// and eligible states for the merchant account. It never issues an outbound HTTP request.
func (c *Client) CancelRefund(_ context.Context, _, _, _ string) (*RefundDetails, error) {
	return nil, ErrRefundCancellationUnsupported
}

type CreateRefundRequest struct {
	RefundAmount json.Number `json:"refund_amount"`
	RefundID     string      `json:"refund_id"`
	RefundNote   string      `json:"refund_note,omitempty"`
	RefundSpeed  string      `json:"refund_speed,omitempty"`
}

func (c *Client) CreateRefund(ctx context.Context, orderID, refundID string, amountPaise int64, reason, idempotencyKey string) (*RefundDetails, error) {
	if !c.cfg.Enabled() {
		return nil, fmt.Errorf("cashfree: not configured")
	}
	speed := strings.ToUpper(strings.TrimSpace(c.cfg.DefaultRefundSpeed))
	if speed == "" {
		speed = "STANDARD"
	}
	body := CreateRefundRequest{
		RefundAmount: json.Number(FormatPaiseToRupees(amountPaise)),
		RefundID:     refundID,
		RefundNote:   reason,
		RefundSpeed:  speed,
	}
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("cashfree marshal refund: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint()+"/orders/"+url.PathEscape(orderID)+"/refunds", bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.sign(req)
	if idempotencyKey != "" {
		req.Header.Set("x-idempotency-key", idempotencyKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return nil, &APIError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       string(b),
		}
	}
	type refundRaw struct {
		CFRefundID   ProviderID  `json:"cf_refund_id"`
		RefundID     string      `json:"refund_id"`
		OrderID      string      `json:"order_id"`
		CFPaymentID  ProviderID  `json:"cf_payment_id"`
		RefundStatus string      `json:"refund_status"`
		RefundAmount json.Number `json:"refund_amount"`
		RefundType   string      `json:"refund_type"`
		RefundReason string      `json:"refund_reason"`
	}
	var raw refundRaw
	if err := json.Unmarshal(b, &raw); err != nil {
		var rawList []refundRaw
		if errList := json.Unmarshal(b, &rawList); errList == nil && len(rawList) > 0 {
			raw = rawList[0]
		} else {
			return nil, fmt.Errorf("cashfree create refund json: %w", err)
		}
	}
	parsedAmount, err := ParseRupeesToPaise(raw.RefundAmount.String())
	if err != nil {
		return nil, fmt.Errorf("cashfree parse refund amount: %w", err)
	}
	return &RefundDetails{
		CFRefundID:   raw.CFRefundID.String(),
		RefundID:     raw.RefundID,
		OrderID:      raw.OrderID,
		CFPaymentID:  raw.CFPaymentID.String(),
		RefundStatus: strings.ToUpper(strings.TrimSpace(raw.RefundStatus)),
		AmountPaise:  parsedAmount,
		RefundType:   raw.RefundType,
		RefundReason: raw.RefundReason,
	}, nil
}

func (c *Client) sign(req *http.Request) {
	req.Header.Set("x-client-id", c.cfg.AppID)
	req.Header.Set("x-client-secret", c.cfg.SecretKey)
	ver := c.cfg.APIVersion
	if ver == "" {
		ver = "2026-01-01"
	}
	req.Header.Set("x-api-version", ver)
}

// GenerateKYCSignature creates the Cashfree X-Cf-Signature header value for KYC / Secure ID endpoints.
// It formats "${clientID}.${unixTimestamp}" and encrypts it using RSA-OAEP with SHA-1,
// matching Cashfree's signature verification specification. The resulting ciphertext is Base64 encoded.
func GenerateKYCSignature(clientID string, pubKey *rsa.PublicKey, now time.Time) (string, error) {
	if strings.TrimSpace(clientID) == "" {
		return "", errors.New("cashfree kyc: client_id required for signature generation")
	}
	if pubKey == nil {
		return "", errors.New("cashfree kyc: public key required for signature generation")
	}
	plainText := fmt.Sprintf("%s.%d", clientID, now.Unix())
	cipherBytes, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, pubKey, []byte(plainText), nil) // #nosec G401 -- Cashfree X-Cf-Signature mandates RSA-OAEP with SHA-1
	if err != nil {
		return "", fmt.Errorf("cashfree kyc: encrypt signature: %w", err)
	}
	return base64.StdEncoding.EncodeToString(cipherBytes), nil
}

func (c *Client) signKYC(req *http.Request) error {
	clientID := c.cfg.KYCClientID
	if clientID == "" {
		clientID = c.cfg.AppID
	}
	secretKey := c.cfg.KYCSecretKey
	if secretKey == "" {
		secretKey = c.cfg.SecretKey
	}
	if clientID == "" || secretKey == "" {
		return errors.New("cashfree kyc: secure id credentials not configured")
	}
	req.Header.Set("x-client-id", clientID)
	req.Header.Set("x-client-secret", secretKey)

	if strings.EqualFold(c.cfg.KYCAuthMode, "signature") {
		if c.cfg.KYCPublicKey == nil {
			return errors.New("cashfree kyc: auth_mode signature requires kyc public key")
		}
		now := time.Now().UTC()
		if c.cfg.Now != nil {
			now = c.cfg.Now()
		} else if c.now != nil {
			now = c.now()
		}
		sig, err := GenerateKYCSignature(clientID, c.cfg.KYCPublicKey, now)
		if err != nil {
			slog.Error("cashfree kyc: failed to generate X-Cf-Signature", "err", err)
			return fmt.Errorf("cashfree kyc: generate signature: %w", err)
		}
		req.Header.Set("X-Cf-Signature", sig)
	}
	return nil
}

// VerifyWebhookHMAC checks x-webhook-signature = Base64(HMAC-SHA256(timestamp+rawBody, secret)).
// Fails closed if secret or signature is empty.
func VerifyWebhookHMAC(secret, timestamp, rawBody, signature string) bool {
	if secret == "" || signature == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(timestamp + rawBody))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(signature))
}
