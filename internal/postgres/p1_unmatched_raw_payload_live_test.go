package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestP1_LivePG_UnmatchedReceiptRawPayloadNormalization(t *testing.T) {
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect to Postgres (%v)", err))
	}
	defer pool.Close()

	var dbName, dbUser, pgVersion string
	if err := pool.QueryRow(ctx, `SELECT current_database(), current_user, version()`).Scan(&dbName, &dbUser, &pgVersion); err != nil {
		t.Fatalf("query target metadata: %v", err)
	}
	t.Logf("Target verified: db=%s user=%s version=%s", dbName, dbUser, pgVersion)
	if dbName != "pg_test" {
		t.Fatalf("unexpected database %q; expected pg_test", dbName)
	}

	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	intentID := uuid.New()
	suffix := uuid.New().String()[:8]
	orderID := "ord_p1_" + suffix

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'P1 PG', '1 P1 Rd', '+919999900055', 'p1@upi', 'P1 Owner', $2, $3)`,
		propID, fmt.Sprintf("p1-%s@test.com", suffix), fmt.Sprintf("P1%s", suffix[:6]),
	); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM unmatched_gateway_receipts WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_intents WHERE id = $1`, intentID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM dues WHERE id = $1`, dueID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	}()

	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status)
		VALUES ($1, $2, 'P1 Tenant', $3, 100000, 1, 'active')`,
		tenantID, propID, fmt.Sprintf("+91985%07d", time.Now().UnixNano()%10000000),
	); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO dues (id, due_code, tenant_id, property_id, kind, amount, original_amount, period_start, period_end, due_date, status)
		VALUES ($1, $2, $3, $4, 'rent', 100000, 100000, '2026-12-01', '2026-12-31', '2026-12-05', 'unpaid')`,
		dueID, fmt.Sprintf("P1%s", suffix[:5]), tenantID, propID,
	); err != nil {
		t.Fatalf("seed due: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_intents (id, property_id, due_id, provider, provider_order_id, amount_paise, status)
		VALUES ($1, $2, $3, 'cashfree', $4, 100000, 'created')`,
		intentID, propID, dueID, orderID,
	); err != nil {
		t.Fatalf("seed payment_intent: %v", err)
	}

	ctxProp := requestscope.WithPropertyID(ctx, propID)
	repo := NewPaymentRepo(NewScopedDB(pool)) // pgapp_app

	cases := []struct {
		name      string
		cfPayID   string
		payload   []byte
		wantExact string
	}{
		{
			name:      "nil_payload",
			cfPayID:   "cf_p1_nil_" + suffix,
			payload:   nil,
			wantExact: `{}`,
		},
		{
			name:      "whitespace_payload",
			cfPayID:   "cf_p1_ws_" + suffix,
			payload:   []byte("   \n\t  "),
			wantExact: `{}`,
		},
		{
			name:      "valid_json_preserved",
			cfPayID:   "cf_p1_ok_" + suffix,
			payload:   []byte(`{"event":"PAYMENT_SUCCESS","amount":100000}`),
			wantExact: `{"event": "PAYMENT_SUCCESS", "amount": 100000}`,
		},
		{
			name:      "escaped_backslash_u0000_preserved",
			cfPayID:   "cf_p1_esc_" + suffix,
			payload:   []byte(`{"path":"c:\\u0000\\file"}`),
			wantExact: `{"path": "c:\\u0000\\file"}`,
		},
		{
			name:    "malformed_html_wrapped",
			cfPayID: "cf_p1_bad_" + suffix,
			payload: []byte(`<html>502 Bad Gateway`),
		},
		{
			name:    "nul_escape_sanitized_for_jsonb",
			cfPayID: "cf_p1_nul_" + suffix,
			payload: []byte(`{"note":"bad\u0000byte"}`),
		},
		{
			name:    "invalid_utf8_wrapped_for_jsonb",
			cfPayID: "cf_p1_utf8_" + suffix,
			payload: []byte("{\"note\":\"\xff\"}"),
		},
		{
			name:    "lone_surrogate_wrapped_for_jsonb",
			cfPayID: "cf_p1_surr_" + suffix,
			payload: []byte(`{"note":"\uD800"}`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := repo.RecordUnmatchedReceiptWithCurrency(ctxProp, orderID, tc.cfPayID, &intentID, 100000, "INR", "due_already_settled", tc.payload); err != nil {
				t.Fatalf("RecordUnmatchedReceiptWithCurrency(%s) failed: %v", tc.name, err)
			}
			var stored []byte
			if err := pool.QueryRow(ctx, `SELECT raw_payload FROM unmatched_gateway_receipts WHERE provider = 'cashfree' AND provider_payment_id = $1`, tc.cfPayID).Scan(&stored); err != nil {
				t.Fatalf("read stored raw_payload(%s): %v", tc.name, err)
			}
			if !IsValidPGJSONB(stored) {
				t.Fatalf("stored raw_payload(%s) is not valid PG JSONB: %q", tc.name, string(stored))
			}
			if tc.wantExact != "" {
				if string(stored) != tc.wantExact {
					t.Fatalf("stored raw_payload(%s) = %q, want %q", tc.name, string(stored), tc.wantExact)
				}
			} else {
				var parsed map[string]any
				if err := json.Unmarshal(stored, &parsed); err != nil {
					t.Fatalf("unmarshal wrapped(%s): %v", tc.name, err)
				}
				if _, ok := parsed["_malformed_raw_payload"]; !ok {
					t.Fatalf("expected _malformed_raw_payload key for %s, got %q", tc.name, string(stored))
				}
			}
		})
	}
}
