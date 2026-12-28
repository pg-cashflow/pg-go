package postgres

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type m1QueryCaptureDB struct {
	lastSQL string
	netPaid int64
}

func (db *m1QueryCaptureDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (db *m1QueryCaptureDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, nil
}

func (db *m1QueryCaptureDB) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	db.lastSQL = sql
	return pgUnitRow{scanFn: func(dest ...any) error {
		*(dest[0].(*int64)) = db.netPaid
		return nil
	}}
}

func assertExcludesCorrectedOriginalPayments(t *testing.T, label, sql string) {
	t.Helper()
	norm := normalizeSQL(sql)
	if !strings.Contains(norm, "from payment_allocations") {
		t.Fatalf("%s: expected query to sum payment_allocations, got: %s", label, sql)
	}
	if !strings.Contains(norm, "where due_id = $1 and not exists") && !strings.Contains(norm, "where due_id = new.due_id and not exists") {
		t.Fatalf("%s: query must guard due_id filter with AND NOT EXISTS (not OR); got:\n%s", label, sql)
	}
	if !strings.Contains(norm, "from financial_corrections fc where fc.original_payment_id = payment_allocations.payment_id") {
		t.Fatalf("%s: query must exclude financial_corrections.original_payment_id from payment_allocations sum; got:\n%s", label, sql)
	}
}

func TestM1_CorrectedPaymentsExcluded(t *testing.T) {
	ctx := context.Background()
	dueID := uuid.New()

	t.Run("GetDueNetPaidPaise excludes original corrected payment", func(t *testing.T) {
		db := &m1QueryCaptureDB{netPaid: 300000}
		repo := &PaymentRepo{db: db}
		got, err := repo.GetDueNetPaidPaise(ctx, dueID)
		if err != nil {
			t.Fatalf("GetDueNetPaidPaise: %v", err)
		}
		if got != 300000 {
			t.Fatalf("got %d, want 300000", got)
		}
		assertExcludesCorrectedOriginalPayments(t, "GetDueNetPaidPaise", db.lastSQL)
	})

	t.Run("GetDueUnreservedPaidPaise excludes original corrected payment", func(t *testing.T) {
		db := &m1QueryCaptureDB{netPaid: 300000}
		repo := &PaymentRepo{db: db}
		got, err := repo.GetDueUnreservedPaidPaise(ctx, dueID)
		if err != nil {
			t.Fatalf("GetDueUnreservedPaidPaise: %v", err)
		}
		if got != 300000 {
			t.Fatalf("got %d, want 300000", got)
		}
		assertExcludesCorrectedOriginalPayments(t, "GetDueUnreservedPaidPaise", db.lastSQL)
	})

	t.Run("SettleDepartureUnderLock netPaid query excludes original corrected payment", func(t *testing.T) {
		src, err := os.ReadFile("payout_repo.go")
		if err != nil {
			t.Fatalf("read payout_repo.go: %v", err)
		}
		text := string(src)
		anchor := "// Calculate net paid on cycleDue"
		idx := strings.Index(text, anchor)
		if idx < 0 {
			t.Fatalf("could not find %q in payout_repo.go", anchor)
		}
		snippet := text[idx:]
		if end := strings.Index(snippet, "proratedRentPaise :="); end > 0 {
			snippet = snippet[:end]
		}
		assertExcludesCorrectedOriginalPayments(t, "SettleDepartureUnderLock", snippet)
	})
}

func TestM1_Migration181Contract(t *testing.T) {
	migPath := filepath.Join("..", "..", "migrations", "181_exclude_corrected_payments_from_due_cap.sql")
	raw, err := os.ReadFile(migPath)
	if err != nil {
		t.Fatalf("expected forward-only migration %s: %v", migPath, err)
	}
	sql := string(raw)
	norm := normalizeSQL(sql)

	if !strings.Contains(norm, "set local lock_timeout = '5s';") {
		t.Fatalf("migration 181 must use SET LOCAL lock_timeout = '5s'; (avoid session-level GUC leak)")
	}
	if !strings.Contains(norm, "create or replace function fn_refund_allocation_due_cap_guard()") {
		t.Fatalf("migration 181 must replace fn_refund_allocation_due_cap_guard()")
	}
	assertExcludesCorrectedOriginalPayments(t, "migrations/181 fn_refund_allocation_due_cap_guard", sql)
	if !strings.Contains(norm, "errcode = '23514'") {
		t.Fatalf("migration 181 must preserve ERRCODE '23514' check_violation guard")
	}
	for _, clause := range []string{
		"returns trigger",
		"if new.due_id is null",
		"from departure_due_adjustments",
		"gr.status not in ('failed', 'cancelled')",
		"ra.id is distinct from new.id",
		"if v_max_refundable < 0",
	} {
		if !strings.Contains(norm, clause) {
			t.Fatalf("migration 181 missing required trigger clause %q", clause)
		}
	}
}
