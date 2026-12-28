package postgres

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type p1CaptureDB struct {
	lastSQL  string
	lastArgs []any
}

func (db *p1CaptureDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	db.lastSQL = sql
	db.lastArgs = args
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (db *p1CaptureDB) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	return nil, nil
}

func (db *p1CaptureDB) QueryRow(_ context.Context, _ string, _ ...any) pgx.Row {
	return nil
}

func TestP1_NormalizeUnmatchedRawPayload(t *testing.T) {
	t.Run("nil_becomes_empty_object", func(t *testing.T) {
		got := normalizeUnmatchedRawPayload(nil)
		if string(got) != "{}" {
			t.Fatalf("got %q, want {}", string(got))
		}
	})

	t.Run("empty_and_whitespace_become_empty_object", func(t *testing.T) {
		for _, in := range [][]byte{{}, []byte("   \t\n  ")} {
			got := normalizeUnmatchedRawPayload(in)
			if string(got) != "{}" {
				t.Fatalf("input %q: got %q, want {}", string(in), string(got))
			}
		}
	})

	t.Run("valid_json_preserved_verbatim", func(t *testing.T) {
		in := []byte(`  {"event":"PAYMENT_SUCCESS","amount":10000}  `)
		got := normalizeUnmatchedRawPayload(in)
		want := `{"event":"PAYMENT_SUCCESS","amount":10000}`
		if string(got) != want {
			t.Fatalf("got %q, want %q", string(got), want)
		}
	})

	t.Run("malformed_json_wrapped_as_valid_json", func(t *testing.T) {
		in := []byte(`<html>502 Bad Gateway`)
		got := normalizeUnmatchedRawPayload(in)
		if !json.Valid(got) {
			t.Fatalf("wrapped payload is not valid JSON: %q", string(got))
		}
		var parsed map[string]any
		if err := json.Unmarshal(got, &parsed); err != nil {
			t.Fatalf("unmarshal wrapped payload: %v", err)
		}
		if parsed["_malformed_raw_payload"] != string(in) {
			t.Fatalf("got %v, want %q", parsed["_malformed_raw_payload"], string(in))
		}
	})

	t.Run("nul_unicode_escape_sanitized_for_pg_jsonb", func(t *testing.T) {
		in := []byte(`{"note":"hello\u0000world"}`)
		got := normalizeUnmatchedRawPayload(in)
		if !IsValidPGJSONB(got) {
			t.Fatalf("sanitized payload is not valid PG JSONB: %q", string(got))
		}
		var parsed map[string]any
		if err := json.Unmarshal(got, &parsed); err != nil {
			t.Fatalf("unmarshal sanitized payload: %v", err)
		}
		if _, ok := parsed["_malformed_raw_payload"]; !ok {
			t.Fatalf("expected _malformed_raw_payload wrapper, got %v", parsed)
		}
	})

	t.Run("escaped_backslash_u0000_preserved_verbatim", func(t *testing.T) {
		in := []byte(`{"path":"c:\\u0000\\file"}`)
		got := normalizeUnmatchedRawPayload(in)
		if string(got) != string(in) {
			t.Fatalf("escaped \\\\u0000 should be preserved verbatim: got %q, want %q", string(got), string(in))
		}
		if !IsValidPGJSONB(got) {
			t.Fatalf("expected valid PG JSONB for %q", string(got))
		}
	})

	t.Run("invalid_utf8_in_json_wrapped", func(t *testing.T) {
		in := []byte("{\"note\":\"\xff\"}")
		got := normalizeUnmatchedRawPayload(in)
		if !IsValidPGJSONB(got) {
			t.Fatalf("wrapped invalid-UTF8 payload is not valid PG JSONB: %q", string(got))
		}
	})

	t.Run("unpaired_utf16_surrogates_wrapped_and_valid_pair_preserved", func(t *testing.T) {
		for _, bad := range [][]byte{
			[]byte(`{"s":"\uD800"}`),
			[]byte(`{"s":"\uDC00"}`),
			[]byte(`{"s":"\uD800\u0041"}`),
		} {
			got := normalizeUnmatchedRawPayload(bad)
			if !IsValidPGJSONB(got) {
				t.Fatalf("lone surrogate %q not wrapped into valid PG JSONB: %q", string(bad), string(got))
			}
		}
		validPair := []byte(`{"emoji":"\uD83D\uDE00"}`)
		if got := normalizeUnmatchedRawPayload(validPair); string(got) != string(validPair) {
			t.Fatalf("valid surrogate pair mutated: got %q, want %q", string(got), string(validPair))
		}
	})

	t.Run("oversized_malformed_payload_truncated", func(t *testing.T) {
		in := []byte(strings.Repeat("X", 70*1024))
		got := normalizeUnmatchedRawPayload(in)
		if !json.Valid(got) {
			t.Fatalf("truncated payload is not valid JSON")
		}
		var parsed map[string]any
		if err := json.Unmarshal(got, &parsed); err != nil {
			t.Fatalf("unmarshal truncated payload: %v", err)
		}
		if parsed["_truncated"] != true {
			t.Fatalf("expected _truncated=true, got %v", parsed["_truncated"])
		}
	})
}

func TestP1_RecordUnmatchedReceiptWithCurrency_NormalizesNilPayload(t *testing.T) {
	db := &p1CaptureDB{}
	repo := NewPaymentRepo(db)

	if err := repo.RecordUnmatchedReceipt(context.Background(), "ord_1", "cf_1", nil, 50000, "unknown_order", nil); err != nil {
		t.Fatalf("RecordUnmatchedReceipt failed: %v", err)
	}
	if len(db.lastArgs) < 7 {
		t.Fatalf("expected 7 args, got %d", len(db.lastArgs))
	}
	raw, ok := db.lastArgs[6].([]byte)
	if !ok {
		t.Fatalf("arg[6] type=%T, want []byte", db.lastArgs[6])
	}
	if string(raw) != "{}" {
		t.Fatalf("arg[6]=%q, want {}", string(raw))
	}
}
