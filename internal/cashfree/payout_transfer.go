package cashfree

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
)

// TransferBeneficiaryDetails specifies the target beneficiary ID.
type TransferBeneficiaryDetails struct {
	BeneficiaryID string `json:"beneficiary_id"`
}

// BatchTransferEntry specifies an individual payout item inside a batch transfer request.
type BatchTransferEntry struct {
	TransferID         string                     `json:"transfer_id"`
	TransferAmount     json.Number                `json:"transfer_amount"` // Exact 2-decimal INR numeric value via FormatPaiseToRupees
	TransferMode       string                     `json:"transfer_mode"`   // "banktransfer" | "upi"
	FundsourceID       string                     `json:"fundsource_id"`
	TransferRemarks    string                     `json:"transfer_remarks,omitempty"` // max 70 chars
	BeneficiaryDetails TransferBeneficiaryDetails `json:"beneficiary_details"`
}

// BatchTransferRequest represents the payload for POST /payout/transfers/batch.
type BatchTransferRequest struct {
	BatchTransferID string               `json:"batch_transfer_id"`
	Transfers       []BatchTransferEntry `json:"transfers"`
}

// BatchTransferResponse represents the immediate response from POST /payout/transfers/batch.
type BatchTransferResponse struct {
	BatchTransferID   string `json:"batch_transfer_id"`
	CFBatchTransferID string `json:"cf_batch_transfer_id"`
	Status            string `json:"status"` // Usually "RECEIVED"
}

// TransferStatusItem holds the reconciliation details for a single transfer.
// Cashfree batch transfer schema sends 'transfer_utr', while some endpoints send 'utr'.
// Both fields are supported with seamless fallback.
type TransferStatusItem struct {
	TransferID        string      `json:"transfer_id"`
	CFTransferID      string      `json:"cf_transfer_id"`
	Status            string      `json:"status"`      // "SUCCESS", "PENDING", "FAILED", "APPROVAL_PENDING", "REVERSED", "REJECTED"
	StatusCode        string      `json:"status_code"` // e.g. "WAIT_TIME_EXCEEDED", "BENE_BANK_DECLINED"
	StatusDescription string      `json:"status_description"`
	TransferAmount    json.Number `json:"transfer_amount"`
	UTR               *string     `json:"utr,omitempty"`
	TransferUTR       *string     `json:"transfer_utr,omitempty"`
	AcknowledgedAt    *string     `json:"acknowledged_at,omitempty"`
}

func (t *TransferStatusItem) UnmarshalJSON(data []byte) error {
	type alias TransferStatusItem
	var aux struct {
		alias
		TransferUTR *string     `json:"transfer_utr,omitempty"`
		Amount      json.Number `json:"amount,omitempty"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*t = TransferStatusItem(aux.alias)
	if t.TransferAmount == "" && aux.Amount != "" {
		t.TransferAmount = aux.Amount
	}
	if (t.UTR == nil || *t.UTR == "") && aux.TransferUTR != nil && *aux.TransferUTR != "" {
		t.UTR = aux.TransferUTR
	}
	if t.TransferUTR == nil && t.UTR != nil {
		t.TransferUTR = t.UTR
	}
	return nil
}

// AmountPaise parses TransferAmount into integer paise using exact decimal arithmetic.
func (t *TransferStatusItem) AmountPaise() (int64, error) {
	if strings.TrimSpace(t.TransferAmount.String()) == "" {
		return 0, errors.New("cashfree: transfer_amount is missing")
	}
	paise, err := ParseRupeesToPaise(t.TransferAmount.String())
	if err != nil {
		return 0, fmt.Errorf("cashfree: invalid transfer_amount %q: %w", t.TransferAmount, err)
	}
	return paise, nil
}

// BatchTransferStatusResponse represents the response from GET /payout/transfers/batch.
type BatchTransferStatusResponse struct {
	BatchTransferID   string               `json:"batch_transfer_id"`
	CFBatchTransferID string               `json:"cf_batch_transfer_id"`
	Status            string               `json:"status"` // "RECEIVED", "PENDING", "PROCESSED", "SUCCESS", "PARTIALLY_FAILED", "FAILED"
	Transfers         []TransferStatusItem `json:"transfers"`
}

func sanitizeProviderErrorCode(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			b.WriteRune(r)
			if b.Len() >= 64 {
				break
			}
		}
	}
	return b.String()
}

func parseProviderErrorCode(body []byte) string {
	var s struct {
		Code    string `json:"code"`
		Subcode string `json:"subcode"`
	}
	_ = json.Unmarshal(body, &s)
	if c := sanitizeProviderErrorCode(s.Code); c != "" {
		return c
	}
	return sanitizeProviderErrorCode(s.Subcode)
}

// RequestBatchTransfer dispatches a batch of payouts via POST /payout/transfers/batch.
//
// Invariant (5xx / Timeout Ambiguity):
// Per Cashfree documentation, on 5xx or transport-level errors, DO NOT initiate another transaction.
// When an ambiguous error occurs, RequestBatchTransfer returns ErrDispatchUnknown, directing the caller
// to transition the batch into 'dispatch_unknown' and mandate a GetBatchTransferStatus query.
func (c *PayoutClient) RequestBatchTransfer(ctx context.Context, req BatchTransferRequest) (*BatchTransferResponse, error) {
	if !c.cfg.Enabled() {
		return nil, ErrPayoutNotConfigured
	}
	if req.BatchTransferID == "" {
		return nil, fmt.Errorf("cashfree payout: batch_transfer_id required")
	}
	if len(req.Transfers) == 0 {
		return nil, fmt.Errorf("cashfree payout: transfers array cannot be empty")
	}

	// Internal safety cap on batch transfer items (not a verified Cashfree API ceiling;
	// obtain written Cashfree confirmation before production deployment).
	// Defaults to 1,000 for sandbox and 5,000 for production when BatchMaxItems <= 0.
	limit := c.cfg.BatchMaxItems
	if limit <= 0 {
		limit = 1000
		if strings.EqualFold(c.cfg.Env, "production") {
			limit = 5000
		}
	}
	if len(req.Transfers) > limit {
		return nil, fmt.Errorf("cashfree payout: batch transfers count %d exceeds internal safety limit %d", len(req.Transfers), limit)
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("cashfree payout: marshal batch transfer: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint()+"/transfers/batch", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("cashfree payout: create batch transfer request: %w", err)
	}
	if err := c.sign(httpReq); err != nil {
		return nil, err
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		// Transport failure (network drop, connection reset, timeout) -> Ambiguous!
		return nil, fmt.Errorf("%w: network transport failure: %v", ErrDispatchUnknown, err)
	}
	defer resp.Body.Close()
	c.checkDeprecation(resp)

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: failed reading response body: %v", ErrDispatchUnknown, err)
	}

	errCode := parseProviderErrorCode(bodyBytes)

	// 5xx response from Cashfree -> Ambiguous!
	if resp.StatusCode >= 500 {
		if errCode != "" {
			return nil, fmt.Errorf("%w: Cashfree server returned HTTP %d (code: %s)", ErrDispatchUnknown, resp.StatusCode, errCode)
		}
		return nil, fmt.Errorf("%w: Cashfree server returned HTTP %d", ErrDispatchUnknown, resp.StatusCode)
	}

	if resp.StatusCode == http.StatusNotFound && strings.Contains(strings.ToLower(string(bodyBytes)), "beneficiary") {
		return nil, fmt.Errorf("%w: beneficiary not found", ErrBeneficiaryNotFound)
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		slog.Error("CASHFREE PAYOUT AUTHENTICATION REJECTED - CONFIGURATION ERROR",
			"status", resp.StatusCode,
			"path", resp.Request.URL.Path,
			"code", errCode,
		)
		if errCode != "" {
			return nil, fmt.Errorf("%w: HTTP %d: %s", ErrPayoutAuthRejected, resp.StatusCode, errCode)
		}
		return nil, fmt.Errorf("%w: HTTP %d", ErrPayoutAuthRejected, resp.StatusCode)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if errCode != "" {
			return nil, fmt.Errorf("cashfree payout: batch transfer failed (HTTP %d, code: %s)", resp.StatusCode, errCode)
		}
		return nil, fmt.Errorf("cashfree payout: batch transfer failed (HTTP %d)", resp.StatusCode)
	}

	var out BatchTransferResponse
	if err := json.Unmarshal(bodyBytes, &out); err != nil {
		return nil, fmt.Errorf("%w: unmarshal batch transfer response: %v", ErrDispatchUnknown, err)
	}
	if strings.TrimSpace(out.CFBatchTransferID) == "" || strings.TrimSpace(out.BatchTransferID) == "" {
		return nil, fmt.Errorf("%w: malformed batch transfer response: missing required identifiers (cf_batch_transfer_id or batch_transfer_id)", ErrDispatchUnknown)
	}
	if out.BatchTransferID != req.BatchTransferID {
		return nil, fmt.Errorf("%w: batch transfer response id mismatch: expected %s, got %s", ErrDispatchUnknown, req.BatchTransferID, out.BatchTransferID)
	}
	return &out, nil
}

// GetBatchTransferStatus queries Cashfree for batch transfer status via GET /payout/transfers/batch.
func (c *PayoutClient) GetBatchTransferStatus(ctx context.Context, batchTransferID string) (*BatchTransferStatusResponse, error) {
	if !c.cfg.Enabled() {
		return nil, ErrPayoutNotConfigured
	}
	if strings.TrimSpace(batchTransferID) == "" {
		return nil, fmt.Errorf("cashfree payout: batch_transfer_id required")
	}

	reqURL := fmt.Sprintf("%s/transfers/batch?batch_transfer_id=%s", c.endpoint(), url.QueryEscape(batchTransferID))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("cashfree payout: create batch status request: %w", err)
	}
	if err := c.sign(httpReq); err != nil {
		return nil, err
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("cashfree payout: do batch status request: %w", err)
	}
	defer resp.Body.Close()
	c.checkDeprecation(resp)

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("cashfree payout: read batch status response: %w", err)
	}

	errCode := parseProviderErrorCode(bodyBytes)

	if resp.StatusCode == http.StatusNotFound {
		if errCode != "" {
			return nil, fmt.Errorf("%w: HTTP 404 (code: %s)", ErrBatchNotFound, errCode)
		}
		return nil, fmt.Errorf("%w: HTTP 404", ErrBatchNotFound)
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		slog.Error("CASHFREE PAYOUT AUTHENTICATION REJECTED - CONFIGURATION ERROR",
			"status", resp.StatusCode,
			"path", resp.Request.URL.Path,
			"code", errCode,
		)
		if errCode != "" {
			return nil, fmt.Errorf("%w: HTTP %d: %s", ErrPayoutAuthRejected, resp.StatusCode, errCode)
		}
		return nil, fmt.Errorf("%w: HTTP %d", ErrPayoutAuthRejected, resp.StatusCode)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if errCode != "" {
			return nil, fmt.Errorf("cashfree payout: get batch status failed (HTTP %d, code: %s)", resp.StatusCode, errCode)
		}
		return nil, fmt.Errorf("cashfree payout: get batch status failed (HTTP %d)", resp.StatusCode)
	}

	var out BatchTransferStatusResponse
	if err := json.Unmarshal(bodyBytes, &out); err != nil {
		return nil, fmt.Errorf("%w: unmarshal batch status response: %v", ErrDispatchUnknown, err)
	}
	if strings.TrimSpace(out.CFBatchTransferID) == "" || strings.TrimSpace(out.BatchTransferID) == "" {
		return nil, fmt.Errorf("%w: malformed batch status response: missing required identifiers (cf_batch_transfer_id or batch_transfer_id)", ErrDispatchUnknown)
	}
	if out.BatchTransferID != batchTransferID {
		return nil, fmt.Errorf("%w: batch status response id mismatch: expected %s, got %s", ErrDispatchUnknown, batchTransferID, out.BatchTransferID)
	}
	return &out, nil
}

// GetTransferStatus queries status for an individual transfer via GET /transfers?transfer_id=...
func (c *PayoutClient) GetTransferStatus(ctx context.Context, transferID string) (*TransferStatusItem, error) {
	if !c.cfg.Enabled() {
		return nil, ErrPayoutNotConfigured
	}
	if strings.TrimSpace(transferID) == "" {
		return nil, fmt.Errorf("cashfree payout: transfer_id required")
	}

	reqURL := fmt.Sprintf("%s/transfers?transfer_id=%s", c.endpoint(), url.QueryEscape(transferID))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("cashfree payout: create transfer status request: %w", err)
	}
	if err := c.sign(httpReq); err != nil {
		return nil, err
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("cashfree payout: do transfer status request: %w", err)
	}
	defer resp.Body.Close()
	c.checkDeprecation(resp)

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("cashfree payout: read transfer status response: %w", err)
	}

	errCode := parseProviderErrorCode(bodyBytes)

	if resp.StatusCode == http.StatusNotFound {
		if errCode != "" {
			return nil, fmt.Errorf("cashfree payout: transfer not found: HTTP 404 (code: %s)", errCode)
		}
		return nil, fmt.Errorf("cashfree payout: transfer not found: HTTP 404")
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		slog.Error("CASHFREE PAYOUT AUTHENTICATION REJECTED - CONFIGURATION ERROR",
			"status", resp.StatusCode,
			"path", resp.Request.URL.Path,
			"code", errCode,
		)
		if errCode != "" {
			return nil, fmt.Errorf("%w: HTTP %d: %s", ErrPayoutAuthRejected, resp.StatusCode, errCode)
		}
		return nil, fmt.Errorf("%w: HTTP %d", ErrPayoutAuthRejected, resp.StatusCode)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if errCode != "" {
			return nil, fmt.Errorf("cashfree payout: get transfer status failed (HTTP %d, code: %s)", resp.StatusCode, errCode)
		}
		return nil, fmt.Errorf("cashfree payout: get transfer status failed (HTTP %d)", resp.StatusCode)
	}

	var out TransferStatusItem
	if err := json.Unmarshal(bodyBytes, &out); err != nil {
		return nil, fmt.Errorf("cashfree payout: unmarshal transfer status response: %w", err)
	}
	return &out, nil
}
