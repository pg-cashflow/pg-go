package cashfree

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestParsePaymentTime_And_FetchSuccessfulPaymentDetails(t *testing.T) {
	t.Run("parses RFC3339 and IST offset timestamps to UTC", func(t *testing.T) {
		got, ok := ParsePaymentTime("2026-01-15T14:30:00+05:30")
		if !ok {
			t.Fatalf("expected timestamp with +05:30 offset to parse")
		}
		want := time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("rejects blank or malformed timestamps", func(t *testing.T) {
		if _, ok := ParsePaymentTime(""); ok {
			t.Fatalf("expected blank timestamp to return ok=false")
		}
		if _, ok := ParsePaymentTime("not-a-timestamp"); ok {
			t.Fatalf("expected malformed timestamp to return ok=false")
		}
	})

	t.Run("FetchSuccessfulPaymentDetails returns PaymentTime from Cashfree response", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{
				"cf_payment_id": 998877,
				"payment_status": "SUCCESS",
				"payment_amount": 5500.00,
				"payment_currency": "INR",
				"bank_reference": "UTR12345",
				"payment_time": "2026-02-01T12:15:30+05:30"
			}]`))
		}))
		defer srv.Close()

		c := NewClient(Config{
			AppID:     "test_app",
			SecretKey: "test_secret",
			Env:       "sandbox",
		})
		c.baseOverride = srv.URL
		att, ok, err := c.FetchSuccessfulPaymentDetails(context.Background(), "ord_123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !ok || att == nil {
			t.Fatalf("expected ok=true and non-nil attempt")
		}
		if att.PaymentTime != "2026-02-01T12:15:30+05:30" {
			t.Fatalf("got PaymentTime=%q, want 2026-02-01T12:15:30+05:30", att.PaymentTime)
		}
	})
}
