package payment

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type p1RecordingGatewayRepo struct {
	recordedPayloads [][]byte
	recordedReasons  []string
}

func (r *p1RecordingGatewayRepo) RecordUnmatchedReceipt(_ context.Context, _, _ string, _ *uuid.UUID, _ int64, reason string, payload []byte) error {
	r.recordedReasons = append(r.recordedReasons, reason)
	r.recordedPayloads = append(r.recordedPayloads, payload)
	return nil
}

func (r *p1RecordingGatewayRepo) RecordUnmatchedReceiptWithCurrency(_ context.Context, _, _ string, _ *uuid.UUID, _ int64, _, reason string, payload []byte) error {
	r.recordedReasons = append(r.recordedReasons, reason)
	r.recordedPayloads = append(r.recordedPayloads, payload)
	return nil
}

func (r *p1RecordingGatewayRepo) RecordProcessedEvent(_ context.Context, _, _, _, _ string) (bool, error) {
	return true, nil
}

func (r *p1RecordingGatewayRepo) Create(_ context.Context, _ *domain.Payment) error {
	return nil
}

func (r *p1RecordingGatewayRepo) CreateAllocation(_ context.Context, _, _ uuid.UUID, _ int64) error {
	return nil
}

func TestP1_EnsureSettlementRawPayload(t *testing.T) {
	t.Run("nil_synthesizes_valid_fallback_json", func(t *testing.T) {
		got := ensureSettlementRawPayload(nil, "ord_p1", "cf_p1", 125000, "INR")
		if !postgres.IsValidPGJSONB(got) {
			t.Fatalf("expected valid PG JSONB, got %q", string(got))
		}
		var parsed map[string]any
		if err := json.Unmarshal(got, &parsed); err != nil {
			t.Fatalf("unmarshal fallback: %v", err)
		}
		if parsed["order_id"] != "ord_p1" || parsed["cf_payment_id"] != "cf_p1" || parsed["currency"] != "INR" {
			t.Fatalf("unexpected fallback fields: %v", parsed)
		}
	})

	t.Run("valid_json_preserved_verbatim", func(t *testing.T) {
		in := []byte(`{"webhook":"ok"}`)
		got := ensureSettlementRawPayload(in, "ord_p1", "cf_p1", 125000, "INR")
		if string(got) != `{"webhook":"ok"}` {
			t.Fatalf("got %q, want verbatim JSON", string(got))
		}
	})

	t.Run("malformed_nul_utf8_surrogate_normalized_to_valid_pg_jsonb", func(t *testing.T) {
		for _, bad := range [][]byte{
			[]byte("{truncated"),
			[]byte(`{"a":"b\u0000c"}`),
			[]byte("{\"a\":\"\xff\"}"),
			[]byte(`{"a":"\uD800"}`),
		} {
			got := ensureSettlementRawPayload(bad, "ord_p1", "cf_p1", 125000, "INR")
			if !postgres.IsValidPGJSONB(got) {
				t.Fatalf("input %q produced invalid PG JSONB: %q", string(bad), string(got))
			}
		}
	})
}

// TestP1_SettleGatewayOrder_NormalizesNilAndMalformedPayloads verifies end-to-end through
// SettleGatewayOrder that nil and malformed payloads passed by polling/quarantine/checkout
// callers never reach RecordUnmatchedReceipt / RecordUnmatchedReceiptWithCurrency as nil or invalid JSONB.
func TestP1_SettleGatewayOrder_NormalizesNilAndMalformedPayloads(t *testing.T) {
	cases := []struct {
		name     string
		currency string
		payload  []byte
	}{
		{name: "nil_payload_non_inr_quarantine", currency: "USD", payload: nil},
		{name: "malformed_payload_non_inr_quarantine", currency: "USD", payload: []byte("<html>502")},
		{name: "nul_escape_non_inr_quarantine", currency: "USD", payload: []byte(`{"x":"\u0000"}`)},
		{name: "lone_surrogate_non_inr_quarantine", currency: "USD", payload: []byte(`{"x":"\uD800"}`)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &p1RecordingGatewayRepo{}
			svc := NewOrderSettlementService(OrderSettlementConfig{GatewayPaymentRepo: rec})
			intent := &domain.PaymentIntent{
				ID:              uuid.New(),
				PropertyID:      uuid.New(),
				ProviderOrderID: "ord_p1_e2e",
				AmountPaise:     100000,
				Status:          domain.IntentCreated,
			}
			outcome, err := svc.SettleGatewayOrder(context.Background(), "ord_p1_e2e", "cf_p1_e2e", "txn_1", 100000, tc.currency, intent, tc.payload)
			if err != nil {
				t.Fatalf("SettleGatewayOrder(%s) returned error: %v", tc.name, err)
			}
			if outcome != OutcomeQuarantined {
				t.Fatalf("outcome=%s, want %s", outcome, OutcomeQuarantined)
			}
			if len(rec.recordedPayloads) != 1 {
				t.Fatalf("expected 1 recorded payload, got %d", len(rec.recordedPayloads))
			}
			got := rec.recordedPayloads[0]
			if len(got) == 0 || !postgres.IsValidPGJSONB(got) {
				t.Fatalf("recorded payload for %s is not valid PG JSONB: %q", tc.name, string(got))
			}
		})
	}
}
