package api

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// TestCashfreeKYCWebhook_DifferentTimestampSemanticIdempotency verifies that
// two valid signed deliveries of the same logical DigiLocker event with
// different x-webhook-timestamp headers (thus different transport event_hash
// values) both pass signature/timestamp validation, and that once the
// verification reaches a non-pending terminal/review state, the second logical
// delivery is a safe no-op without re-applying the transition.
func TestCashfreeKYCWebhook_DifferentTimestampSemanticIdempotency(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const secret = "test_c3_semantic_idem_secret"
	var state = domain.KYCStatusPending
	var transitions int
	var processedCalls int

	svc := &fakeKYCSvc{
		processDigiLockerFn: func(_ context.Context, verificationIDStr, cfRefID, eventType, status, actor string) (*domain.KYCVerification, error) {
			processedCalls++
			// Mirror kyc.Service.ProcessDigiLockerCallback C3-STATE-01 guard:
			// terminal / pending_manual_review states are immutable to duplicate callbacks.
			if state == domain.KYCStatusPendingManualReview ||
				state == domain.KYCStatusVerified ||
				state == domain.KYCStatusRejected ||
				state == domain.KYCStatusRevoked ||
				state == domain.KYCStatusExpired ||
				state == domain.KYCStatusFailed {
				return &domain.KYCVerification{
					ID:                uuid.New(),
					VendorReferenceID: verificationIDStr,
					Status:            state,
					Method:            domain.KYCMethodDigiLocker,
				}, nil
			}
			state = domain.KYCStatusPendingManualReview
			transitions++
			return &domain.KYCVerification{
				ID:                uuid.New(),
				VendorReferenceID: verificationIDStr,
				Status:            state,
				Method:            domain.KYCMethodDigiLocker,
			}, nil
		},
	}

	r := kycTestTenantRouter(svc, secret)
	payload := `{"type":"DIGILOCKER_VERIFICATION_SUCCESS","data":{"verification_id":"cf_dgl_idem_1","reference_id":"99001","status":"AUTHENTICATED"}}`

	now := time.Now().UTC()
	ts1 := fmt.Sprintf("%d", now.Add(-10*time.Second).Unix())
	ts2 := fmt.Sprintf("%d", now.Unix()) // different timestamp -> different sha256(ts:raw)

	for i, ts := range []string{ts1, ts2} {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree/kyc", bytes.NewBufferString(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-webhook-timestamp", ts)
		req.Header.Set("x-webhook-signature", signTestHMAC(secret, ts+payload))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("delivery %d (ts=%s): got %d, want 200 (body=%s)", i+1, ts, w.Code, w.Body.String())
		}
	}

	if processedCalls != 2 {
		t.Fatalf("expected 2 callback deliveries with distinct timestamps, got %d", processedCalls)
	}
	if transitions != 1 {
		t.Fatalf("expected exactly 1 logical state transition across duplicate deliveries with different timestamps, got %d", transitions)
	}
	if state != domain.KYCStatusPendingManualReview {
		t.Fatalf("expected final state %s, got %s", domain.KYCStatusPendingManualReview, state)
	}
}
