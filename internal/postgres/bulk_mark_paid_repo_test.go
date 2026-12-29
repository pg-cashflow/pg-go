package postgres

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestBulkMarkPaid_PgErrorExpiryTranslation(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		wantIsExp bool
	}{
		{
			name: "matching_constraint_name_and_23514",
			err: &pgconn.PgError{
				Code:           "23514",
				ConstraintName: "chk_bulk_mark_paid_preview_not_expired",
				Message:        "bulk_mark_paid preview expired",
			},
			wantIsExp: true,
		},
		{
			name: "empty_constraint_name_exact_message_fallback",
			err: &pgconn.PgError{
				Code:           "23514",
				ConstraintName: "",
				Message:        "bulk_mark_paid preview expired",
			},
			wantIsExp: true,
		},
		{
			name: "different_named_23514_stays_internal_error",
			err: &pgconn.PgError{
				Code:           "23514",
				ConstraintName: "chk_bulk_mark_paid_confirmed_fields",
				Message:        "bulk_mark_paid preview expired",
			},
			wantIsExp: false,
		},
		{
			name: "empty_constraint_name_different_message_stays_internal_error",
			err: &pgconn.PgError{
				Code:           "23514",
				ConstraintName: "",
				Message:        "some other check violation",
			},
			wantIsExp: false,
		},
		{
			name: "non_23514_sqlstate_stays_original",
			err: &pgconn.PgError{
				Code:           "23505",
				ConstraintName: "chk_bulk_mark_paid_preview_not_expired",
				Message:        "bulk_mark_paid preview expired",
			},
			wantIsExp: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := translateBulkMarkPaidPgErr(tc.err)
			if tc.wantIsExp && !errors.Is(got, ErrBulkPreviewExpired) {
				t.Fatalf("translateBulkMarkPaidPgErr(%v) = %v, want ErrBulkPreviewExpired", tc.err, got)
			}
			if !tc.wantIsExp && errors.Is(got, ErrBulkPreviewExpired) {
				t.Fatalf("translateBulkMarkPaidPgErr(%v) unexpectedly mapped to ErrBulkPreviewExpired", tc.err)
			}
		})
	}
}
