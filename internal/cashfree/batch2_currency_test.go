package cashfree

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBatch2_C401_FetchOrderPaymentsPreservesCurrencyAndRejectsNonINR(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"payments": [
				{
					"cf_payment_id": 999001,
					"payment_status": "SUCCESS",
					"payment_amount": 100.00,
					"payment_currency": "USD",
					"bank_reference": "UTR123"
				}
			]
		}`))
	}))
	defer srv.Close()

	c := NewClient(Config{AppID: "app", SecretKey: "sec", Env: "sandbox"})
	c.baseOverride = srv.URL
	attempts, err := c.FetchOrderPayments(context.Background(), "ord_usd_1")
	if err != nil {
		t.Fatalf("FetchOrderPayments error: %v", err)
	}
	if len(attempts) != 1 || attempts[0].Currency != "USD" {
		t.Fatalf("C4-01: expected Currency=USD on PaymentAttempt, got %+v", attempts)
	}

	_, _, _, _, err = c.FetchSuccessfulPayment(context.Background(), "ord_usd_1")
	if !errors.Is(err, ErrNonINRCurrency) {
		t.Fatalf("C4-01: expected ErrNonINRCurrency for USD capture, got %v", err)
	}
	var nonINR *NonINRCurrencyError
	if !errors.As(err, &nonINR) {
		t.Fatalf("C4-01: expected *NonINRCurrencyError, got %T", err)
	}
	if nonINR.CFPaymentID != "999001" || nonINR.AmountPaise != 10000 || nonINR.Currency != "USD" {
		t.Fatalf("C4-01: unexpected NonINRCurrencyError fields: %+v", nonINR)
	}
}

func TestC401_FetchSuccessfulPayment_RejectsEmptyCurrency(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"payments": [
				{
					"cf_payment_id": 999002,
					"payment_status": "SUCCESS",
					"payment_amount": 100.00,
					"payment_currency": "",
					"bank_reference": "UTR124"
				}
			]
		}`))
	}))
	defer srv.Close()

	c := NewClient(Config{AppID: "app", SecretKey: "sec", Env: "sandbox"})
	c.baseOverride = srv.URL

	_, _, _, _, err := c.FetchSuccessfulPayment(context.Background(), "ord_empty_curr")
	if !errors.Is(err, ErrNonINRCurrency) {
		t.Fatalf("C4-01: expected ErrNonINRCurrency for empty payment_currency, got %v", err)
	}
}
