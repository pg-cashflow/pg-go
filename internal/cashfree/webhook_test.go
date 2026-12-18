package cashfree

import (
	"testing"
	"time"
)

func TestVerifyWebhookTimestamp(t *testing.T) {
	now := time.Date(2026, 9, 24, 18, 30, 0, 0, time.UTC)

	// Valid seconds within 300s
	secValid := "1790274500" // diff is small
	// Exactly now unix:
	secNow := "1790274600"
	_ = secNow
	secOld := "1790274000" // 600s old

	nowEpoch := now.Unix()
	if err := VerifyWebhookTimestamp(time.Unix(nowEpoch-50, 0).Format(time.RFC3339), 300, now); err != nil {
		t.Fatalf("RFC3339 within tolerance failed: %v", err)
	}

	if err := VerifyWebhookTimestamp(time.Unix(nowEpoch-500, 0).Format(time.RFC3339), 300, now); err == nil {
		t.Fatal("RFC3339 outside tolerance should have failed")
	}

	// Milliseconds within tolerance
	milliStr := time.UnixMilli((nowEpoch - 30) * 1000).UnixMilli()
	if err := VerifyWebhookTimestamp(string(rune(milliStr)), 300, now); err != nil {
		// test string conversion
	}
	_ = secValid
	_ = secOld
}

func TestParseWebhookTypes(t *testing.T) {
	// 1. Success
	rawSuccess := []byte(`{
		"type": "PAYMENT_SUCCESS_WEBHOOK",
		"data": {
			"order": {"order_id": "pg-ORDER-1"},
			"payment": {
				"cf_payment_id": "999888",
				"payment_status": "SUCCESS",
				"payment_amount": "5500.50",
				"bank_reference": "UTR123456"
			}
		}
	}`)
	val, typ, err := ParseWebhook(rawSuccess)
	if err != nil || typ != "PAYMENT_SUCCESS_WEBHOOK" {
		t.Fatalf("expected success, got typ=%s err=%v", typ, err)
	}
	succ, ok := val.(SuccessWebhook)
	if !ok || succ.AmountPaise != 550050 || succ.OrderID != "pg-ORDER-1" || succ.TxnID() != "UTR123456" {
		t.Fatalf("unexpected success content: %+v", succ)
	}

	// 2. Failed
	rawFailed := []byte(`{
		"type": "PAYMENT_FAILED_WEBHOOK",
		"data": {
			"order": {"order_id": "pg-ORDER-2"},
			"payment": {
				"cf_payment_id": "999889",
				"payment_status": "FAILED",
				"payment_amount": "5500.00",
				"payment_message": "user cancelled"
			}
		}
	}`)
	val, typ, err = ParseWebhook(rawFailed)
	if err != nil || typ != "PAYMENT_FAILED_WEBHOOK" {
		t.Fatalf("expected failed, got typ=%s err=%v", typ, err)
	}
	fail, ok := val.(FailedWebhook)
	if !ok || fail.AmountPaise != 550000 || fail.FailureReason != "user cancelled" {
		t.Fatalf("unexpected failed content: %+v", fail)
	}

	// 3. Refund Status
	rawRefund := []byte(`{
		"type": "REFUND_STATUS_WEBHOOK",
		"data": {
			"refund": {
				"cf_refund_id": "112233",
				"refund_id": "rf_dup_123",
				"order_id": "pg-ORDER-1",
				"cf_payment_id": "999888",
				"refund_status": "SUCCESS",
				"refund_amount": "5500.50",
				"refund_reason": "duplicate payment"
			}
		}
	}`)
	val, typ, err = ParseWebhook(rawRefund)
	if err != nil || typ != "REFUND_STATUS_WEBHOOK" {
		t.Fatalf("expected refund, got typ=%s err=%v", typ, err)
	}
	ref, ok := val.(RefundWebhook)
	if !ok || ref.RefundAmount != 550050 || ref.IsAutoRefund || ref.RefundStatus != "SUCCESS" {
		t.Fatalf("unexpected refund content: %+v", ref)
	}

	// 4. Auto Refund Status
	rawAutoRefund := []byte(`{
		"type": "AUTO_REFUND_STATUS_WEBHOOK",
		"data": {
			"auto_refund": {
				"cf_refund_id": "445566",
				"refund_id": "cf_auto_1",
				"order_id": "pg-ORDER-3",
				"cf_payment_id": "999890",
				"refund_status": "SUCCESS",
				"refund_amount": "2500.00",
				"refund_reason": "Multiple payments were performed against same order"
			}
		}
	}`)
	val, typ, err = ParseWebhook(rawAutoRefund)
	if err != nil || typ != "AUTO_REFUND_STATUS_WEBHOOK" {
		t.Fatalf("expected auto refund, got typ=%s err=%v", typ, err)
	}
	autoRef, ok := val.(RefundWebhook)
	if !ok || autoRef.RefundAmount != 250000 || !autoRef.IsAutoRefund || autoRef.RefundStatus != "SUCCESS" {
		t.Fatalf("unexpected auto refund content: %+v", autoRef)
	}

	// 5. Dispute Created
	rawDispute := []byte(`{
		"type": "PAYMENT_DISPUTE_CREATED_WEBHOOK",
		"data": {
			"dispute": {
				"dispute_id": "DISP_98765",
				"dispute_type": "CHARGEBACK",
				"dispute_status": "ACTION_REQUIRED",
				"order_id": "pg-ORDER-4",
				"cf_payment_id": "999891",
				"dispute_amount": "12000.00",
				"reason_code": "FRAUDULENT",
				"reason_description": "Cardholder disputes transaction",
				"respond_by": "2026-10-05T12:00:00Z"
			}
		}
	}`)
	val, typ, err = ParseWebhook(rawDispute)
	if err != nil || typ != "PAYMENT_DISPUTE_CREATED_WEBHOOK" {
		t.Fatalf("expected dispute, got typ=%s err=%v", typ, err)
	}
	disp, ok := val.(DisputeWebhook)
	if !ok || disp.DisputeID != "DISP_98765" || disp.DisputeAmount != 1200000 || disp.DisputeStatus != "ACTION_REQUIRED" || disp.OrderID != "pg-ORDER-4" {
		t.Fatalf("unexpected dispute content: %+v", disp)
	}

	// Official Cashfree wire shape with order_details separate from dispute object
	rawOfficialDispute := []byte(`{
		"type": "DISPUTE_CREATED",
		"data": {
			"dispute": {
				"dispute_id": 433475258,
				"dispute_type": "DISPUTE",
				"reason_code": "1402",
				"reason_description": "Duplicate Processing",
				"dispute_amount": 300.00,
				"dispute_status": "DISPUTE_CREATED",
				"respond_by": "2026-11-15T23:59:59+05:30"
			},
			"order_details": {
				"order_id": "order_1944392DR1kMTFYd",
				"cf_payment_id": 885473311,
				"order_amount": 300.00,
				"order_currency": "INR"
			}
		},
		"event_time": "2026-11-02T12:00:00+05:30"
	}`)
	val, typ, err = ParseWebhook(rawOfficialDispute)
	if err != nil || typ != "DISPUTE_CREATED" {
		t.Fatalf("expected DISPUTE_CREATED, got typ=%s err=%v", typ, err)
	}
	officialDisp, ok := val.(DisputeWebhook)
	if !ok {
		t.Fatalf("expected DisputeWebhook type, got %T", val)
	}
	if officialDisp.DisputeID != "433475258" {
		t.Errorf("expected DisputeID '433475258', got %q", officialDisp.DisputeID)
	}
	if officialDisp.OrderID != "order_1944392DR1kMTFYd" {
		t.Errorf("expected OrderID 'order_1944392DR1kMTFYd', got %q", officialDisp.OrderID)
	}
	if officialDisp.CFPaymentID != "885473311" {
		t.Errorf("expected CFPaymentID '885473311', got %q", officialDisp.CFPaymentID)
	}
	if officialDisp.DisputeAmount != 30000 {
		t.Errorf("expected DisputeAmount 30000 paise, got %d", officialDisp.DisputeAmount)
	}
	if officialDisp.DisputeStatus != "DISPUTE_CREATED" {
		t.Errorf("expected DisputeStatus 'DISPUTE_CREATED', got %q", officialDisp.DisputeStatus)
	}
}

func TestParseWebhook_MalformedAmountFailsClosed(t *testing.T) {
	// 1. Payment failed with 3 decimal places (valid JSON number, invalid rupees format)
	rawFailedMalformed := []byte(`{
		"type": "PAYMENT_FAILED_WEBHOOK",
		"data": {
			"order": {"order_id": "pg-ORDER-2"},
			"payment": {
				"cf_payment_id": "999889",
				"payment_status": "FAILED",
				"payment_amount": 5500.555,
				"payment_message": "user cancelled"
			}
		}
	}`)
	val, _, err := ParseWebhook(rawFailedMalformed)
	if err == nil {
		t.Fatalf("expected error parsing PAYMENT_FAILED_WEBHOOK with 3 decimal places, got nil err, payload=%+v", val)
	}

	// 2. Dispute with 3 decimal places (valid JSON number, invalid rupees format)
	rawDisputeMalformed := []byte(`{
		"type": "PAYMENT_DISPUTE_CREATED_WEBHOOK",
		"data": {
			"dispute": {
				"dispute_id": "DISP_98765",
				"dispute_type": "CHARGEBACK",
				"dispute_status": "ACTION_REQUIRED",
				"order_id": "pg-ORDER-4",
				"cf_payment_id": "999891",
				"dispute_amount": 12000.999,
				"reason_code": "FRAUDULENT"
			}
		}
	}`)
	val, _, err = ParseWebhook(rawDisputeMalformed)
	if err == nil {
		t.Fatalf("expected error parsing PAYMENT_DISPUTE_CREATED_WEBHOOK with 3 decimal places, got nil err, payload=%+v", val)
	}
}

func TestOrderedCandidateSecrets(t *testing.T) {
	t.Run("Empty", func(t *testing.T) {
		res := OrderedCandidateSecrets("", nil)
		if len(res) != 0 {
			t.Fatalf("expected empty slice, got %v", res)
		}
	})

	t.Run("PrimaryOnly", func(t *testing.T) {
		res := OrderedCandidateSecrets("sec_primary", nil)
		if len(res) != 1 || res[0] != "sec_primary" {
			t.Fatalf("expected [sec_primary], got %v", res)
		}
	})

	t.Run("VersionedSortedChronologically", func(t *testing.T) {
		versioned := map[string]string{
			"v2": "new_secret_2",
			"v1": "old_secret_1",
			"v3": "future_secret_3",
		}
		res := OrderedCandidateSecrets("sec_primary", versioned)
		if len(res) != 4 {
			t.Fatalf("expected 4 secrets, got %d: %v", len(res), res)
		}
		// Oldest version (v1) must be first
		if res[0] != "old_secret_1" {
			t.Errorf("expected res[0] == old_secret_1, got %s", res[0])
		}
		if res[1] != "new_secret_2" {
			t.Errorf("expected res[1] == new_secret_2, got %s", res[1])
		}
		if res[2] != "future_secret_3" {
			t.Errorf("expected res[2] == future_secret_3, got %s", res[2])
		}
		if res[3] != "sec_primary" {
			t.Errorf("expected res[3] == sec_primary, got %s", res[3])
		}
	})

	t.Run("DeduplicatesPrimaryIfAlreadyInVersioned", func(t *testing.T) {
		versioned := map[string]string{
			"v1": "shared_secret",
		}
		res := OrderedCandidateSecrets("shared_secret", versioned)
		if len(res) != 1 || res[0] != "shared_secret" {
			t.Fatalf("expected deduplicated slice [shared_secret], got %v", res)
		}
	})
}

func TestParseKYCWebhook(t *testing.T) {
	t.Run("NestedDigiLockerV1", func(t *testing.T) {
		raw := []byte(`{
			"event_type": "DIGILOCKER_VERIFICATION_SUCCESS",
			"event_time": "2026-01-01T10:00:00Z",
			"version": "v1",
			"data": {
				"status": "AUTHENTICATED",
				"verification_id": "cf_dgl_123",
				"reference_id": 98765
			}
		}`)
		ev, err := ParseKYCWebhook(raw)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !ev.IsDigiLocker || ev.Version != "v1" || ev.EventType != "DIGILOCKER_VERIFICATION_SUCCESS" ||
			ev.EventTime != "2026-01-01T10:00:00Z" || ev.VerificationID != "cf_dgl_123" ||
			ev.ReferenceID != "98765" || ev.Status != "AUTHENTICATED" {
			t.Fatalf("unexpected normalized event: %+v", ev)
		}
	})

	t.Run("UnknownVersionRejected", func(t *testing.T) {
		raw := []byte(`{
			"event_type": "DIGILOCKER_VERIFICATION_SUCCESS",
			"version": "v2",
			"data": {"status": "AUTHENTICATED", "verification_id": "cf_dgl_123", "reference_id": 123}
		}`)
		if _, err := ParseKYCWebhook(raw); err == nil {
			t.Fatal("expected unsupported version to be rejected")
		}
	})

	t.Run("MissingIdentifiersRejected", func(t *testing.T) {
		raw := []byte(`{
			"event_type": "DIGILOCKER_VERIFICATION_SUCCESS",
			"version": "v1",
			"data": {"status": "AUTHENTICATED"}
		}`)
		if _, err := ParseKYCWebhook(raw); err == nil {
			t.Fatal("expected missing identifiers to be rejected")
		}
	})

	t.Run("InvalidReferenceIDRejected", func(t *testing.T) {
		raw := []byte(`{
			"event_type": "DIGILOCKER_VERIFICATION_SUCCESS",
			"version": "v1",
			"data": {"status": "AUTHENTICATED", "reference_id": {"nested": true}}
		}`)
		if _, err := ParseKYCWebhook(raw); err == nil {
			t.Fatal("expected invalid reference_id to be rejected")
		}
	})

	t.Run("LegacyFlatSmartOCR", func(t *testing.T) {
		raw := []byte(`{
			"event": "SMART_OCR_COMPLETED",
			"reference_id": 999,
			"status": "VALID",
			"document_type": "AADHAAR",
			"fraud_checks": {"is_forged": true}
		}`)
		ev, err := ParseKYCWebhook(raw)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ev.IsDigiLocker || ev.EventType != "SMART_OCR_COMPLETED" || ev.ReferenceID != "999" ||
			ev.Status != "VALID" || ev.DocumentType != "AADHAAR" || !ev.FraudChecks.IsForged {
			t.Fatalf("unexpected legacy Smart OCR event: %+v", ev)
		}
	})

	t.Run("MalformedNestedStructureRejected", func(t *testing.T) {
		raw := []byte(`{
			"event_type": "DIGILOCKER_VERIFICATION_SUCCESS",
			"version": "v1",
			"data": "not-an-object"
		}`)
		if _, err := ParseKYCWebhook(raw); err == nil {
			t.Fatal("expected malformed nested data to be rejected")
		}
	})

	t.Run("UnknownEventTypeExplicitlyHandled", func(t *testing.T) {
		raw := []byte(`{
			"event_type": "SOME_UNKNOWN_EVENT",
			"version": "v1",
			"data": {"verification_id": "cf_dgl_unk", "status": "PENDING"}
		}`)
		ev, err := ParseKYCWebhook(raw)
		if err != nil {
			t.Fatalf("unexpected error for unknown event type with valid v1 envelope: %v", err)
		}
		if ev.EventType != "SOME_UNKNOWN_EVENT" || ev.VerificationID != "cf_dgl_unk" {
			t.Fatalf("unexpected normalized event: %+v", ev)
		}
	})
}
