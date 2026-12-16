package api

import (
	"encoding/base64"

	"github.com/google/uuid"
)

// resourceBoundOTPPurpose encodes a 2-character operation prefix and a 16-byte
// UUID into a 24-character URL-safe string that fits otp_requests.purpose VARCHAR(32).
func resourceBoundOTPPurpose(prefix string, id uuid.UUID) string {
	return prefix + base64.RawURLEncoding.EncodeToString(id[:])
}

func paymentRefundPurpose(id uuid.UUID) string          { return resourceBoundOTPPurpose("rf", id) }
func unappliedReceiptRefundPurpose(id uuid.UUID) string { return resourceBoundOTPPurpose("ur", id) }
func departureCashPurpose(id uuid.UUID) string          { return resourceBoundOTPPurpose("dc", id) }
func resolveSettlementPurpose(id uuid.UUID) string      { return resourceBoundOTPPurpose("rs", id) }
func unappliedCreditPurpose(id uuid.UUID) string        { return resourceBoundOTPPurpose("uc", id) }
func waiveDuePurpose(id uuid.UUID) string               { return resourceBoundOTPPurpose("wd", id) }
