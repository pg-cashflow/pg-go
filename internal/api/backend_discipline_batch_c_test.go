package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type batchCIdempotencyStore struct {
	claimState    postgres.WebhookClaimState
	claimStatus   int
	claimCalls    int
	lastKey       string
	completed     bool
	released      bool
	releaseReason string
}

func (s *batchCIdempotencyStore) Claim(_ context.Context, _, key, _ string, _ time.Duration) (postgres.WebhookClaimResult, error) {
	s.claimCalls++
	s.lastKey = key
	return postgres.WebhookClaimResult{
		State:          s.claimState,
		FenceToken:     uuid.New(),
		ResponseStatus: s.claimStatus,
	}, nil
}

func (s *batchCIdempotencyStore) Complete(_ context.Context, _, _ string, _ uuid.UUID, _ int) error {
	s.completed = true
	return nil
}

func (s *batchCIdempotencyStore) ReleaseFailed(_ context.Context, _, _ string, _ uuid.UUID, reason string) error {
	s.released = true
	s.releaseReason = reason
	return nil
}

func signCashfreeTestWebhook(secret, ts string, raw []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write(raw)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func TestCashfreeSettlementWebhook_UsesAtomicWebhookIdempotencyClaim(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "test-settlement-secret"
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	raw, _ := json.Marshal(map[string]any{
		"type": "SETTLEMENT_SUCCESS",
		"data": map[string]any{
			"settlement": map[string]any{
				"settlement_id":  "CF_SETTLE_123",
				"status":         "SUCCESS",
				"payment_amount": 1000.0,
				"amount_settled": 980.0,
			},
		},
	})
	sig := signCashfreeTestWebhook(secret, ts, raw)

	t.Run("in-flight duplicate returns 503 via atomic claim", func(t *testing.T) {
		idem := &batchCIdempotencyStore{claimState: postgres.WebhookClaimInFlight}
		h := &Handlers{
			Deps: Deps{
				CashfreeSecret:     secret,
				WebhookIdempotency: idem,
			},
		}
		r := gin.New()
		r.POST("/webhooks/cashfree/settlement", h.CashfreeSettlementWebhook)

		req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree/settlement", bytes.NewReader(raw))
		req.Header.Set("x-webhook-timestamp", ts)
		req.Header.Set("x-webhook-signature", sig)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if idem.claimCalls != 1 {
			t.Fatalf("expected WebhookIdempotency.Claim to be called once, got %d", idem.claimCalls)
		}
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 for in-flight duplicate claim, got %d: %s", w.Code, w.Body.String())
		}
	})

	t.Run("completed duplicate returns 200 via atomic claim", func(t *testing.T) {
		idem := &batchCIdempotencyStore{claimState: postgres.WebhookClaimCompleted, claimStatus: http.StatusOK}
		h := &Handlers{
			Deps: Deps{
				CashfreeSecret:     secret,
				WebhookIdempotency: idem,
			},
		}
		r := gin.New()
		r.POST("/webhooks/cashfree/settlement", h.CashfreeSettlementWebhook)

		req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree/settlement", bytes.NewReader(raw))
		req.Header.Set("x-webhook-timestamp", ts)
		req.Header.Set("x-webhook-signature", sig)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if idem.claimCalls != 1 {
			t.Fatalf("expected WebhookIdempotency.Claim to be called once, got %d", idem.claimCalls)
		}
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 for completed duplicate claim, got %d: %s", w.Code, w.Body.String())
		}
	})
}

func TestCashfreePayoutWebhook_UsesAtomicWebhookIdempotencyClaim(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "test-payout-secret"
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	raw, _ := json.Marshal(map[string]any{
		"type": "LOW_BALANCE_ALERT",
		"data": map[string]any{
			"status":            "LOW",
			"statusDescription": "balance below threshold",
		},
	})
	sig := signCashfreeTestWebhook(secret, ts, raw)

	idem := &batchCIdempotencyStore{claimState: postgres.WebhookClaimConflict}
	h := &Handlers{
		Deps: Deps{
			CashfreePayoutWebhookSecret: secret,
			WebhookIdempotency:          idem,
		},
	}
	r := gin.New()
	r.POST("/webhooks/cashfree/payout", h.CashfreePayoutWebhook)

	req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree/payout", bytes.NewReader(raw))
	req.Header.Set("x-webhook-timestamp", ts)
	req.Header.Set("x-webhook-signature", sig)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if idem.claimCalls != 1 {
		t.Fatalf("expected WebhookIdempotency.Claim to be called once, got %d", idem.claimCalls)
	}
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 for conflicting duplicate claim, got %d: %s", w.Code, w.Body.String())
	}
}

func TestClaimWebhookIdempotency_UnwrittenPanicReleasesFailed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	idem := &batchCIdempotencyStore{claimState: postgres.WebhookClaimAcquired}
	h := &Handlers{
		Deps: Deps{
			WebhookIdempotency: idem,
		},
	}

	r := gin.New()
	r.Use(gin.Recovery())
	r.POST("/webhooks/panic", func(c *gin.Context) {
		cleanup, handled := h.claimWebhookIdempotency(c, "cashfree_payout", "panic-key-1", []byte(`{"x":1}`))
		if handled {
			return
		}
		if cleanup != nil {
			defer cleanup()
		}
		panic("simulated handler panic before writing response")
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/webhooks/panic", nil))

	if idem.completed {
		t.Fatal("expected panicked unwritten handler NOT to call Complete(200)")
	}
	if !idem.released || idem.releaseReason != "unwritten_or_panic" {
		t.Fatalf("expected ReleaseFailed(unwritten_or_panic), got released=%v reason=%q", idem.released, idem.releaseReason)
	}
}
