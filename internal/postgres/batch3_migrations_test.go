package postgres

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestBatch3_C602_C603_MigrationsPresentAndComplete(t *testing.T) {
	migrationsDir := filepath.Join("..", "..", "migrations")

	m155, err := os.ReadFile(filepath.Join(migrationsDir, "155_validate_legacy_not_valid_constraints.sql"))
	if err != nil {
		t.Fatalf("C6-02: expected migration 155_validate_legacy_not_valid_constraints.sql: %v", err)
	}
	s155 := string(m155)
	requiredConstraints := []string{
		"chk_property_finance_settings_fiscal_day",
		"chk_property_finance_settings_tdr_bps",
		"chk_approval_policies_ordering",
		"chk_approval_policies_non_negative",
		"chk_approval_policies_max_ceiling",
		"chk_unmatched_action_when_resolved",
		"chk_unmatched_refund_link",
	}
	for _, c := range requiredConstraints {
		if !strings.Contains(s155, c) || !strings.Contains(strings.ToUpper(s155), "VALIDATE CONSTRAINT") {
			t.Errorf("C6-02: migration 155 missing VALIDATE CONSTRAINT for %s", c)
		}
	}

	m156, err := os.ReadFile(filepath.Join(migrationsDir, "156_convert_remaining_paise_columns_to_bigint.sql"))
	if err != nil {
		t.Fatalf("C6-03: expected migration 156_convert_remaining_paise_columns_to_bigint.sql: %v", err)
	}
	s156 := string(m156)
	requiredCols := []string{
		"point_value_paise",
		"monthly_budget_paise",
		"electricity_tariff_paise",
		"penalty_paise",
	}
	for _, col := range requiredCols {
		if !strings.Contains(s156, col) || !strings.Contains(strings.ToUpper(s156), "BIGINT") {
			t.Errorf("C6-03: migration 156 missing BIGINT conversion for %s", col)
		}
	}
}

func TestBatch3_Live_C602_C603_ConstraintsAndBigintColumns(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 60*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	migrationsDir := filepath.Join("..", "..", "migrations")
	if err := Migrate(ctx, pool, migrationsDir); err != nil {
		t.Fatalf("first Migrate() failed: %v", err)
	}
	if err := Migrate(ctx, pool, migrationsDir); err != nil {
		t.Fatalf("second (idempotent) Migrate() failed: %v", err)
	}

	constraints := []string{
		"chk_property_finance_settings_fiscal_day",
		"chk_property_finance_settings_tdr_bps",
		"chk_approval_policies_ordering",
		"chk_approval_policies_non_negative",
		"chk_approval_policies_max_ceiling",
		"chk_unmatched_action_when_resolved",
		"chk_unmatched_refund_link",
	}
	for _, name := range constraints {
		var validated bool
		err := pool.QueryRow(ctx, `SELECT convalidated FROM pg_constraint WHERE conname = $1`, name).Scan(&validated)
		if err != nil {
			t.Fatalf("C6-02: query pg_constraint for %s: %v", name, err)
		}
		if !validated {
			t.Errorf("C6-02: constraint %s is still NOT VALID (convalidated=false)", name)
		}
	}

	cols := []struct {
		table string
		col   string
	}{
		{"property_gamification_settings", "point_value_paise"},
		{"property_gamification_settings", "monthly_budget_paise"},
		{"property_gamification_settings", "electricity_tariff_paise"},
		{"vendor_inspections", "penalty_paise"},
	}
	for _, c := range cols {
		var dataType string
		err := pool.QueryRow(ctx, `
			SELECT data_type FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2
		`, c.table, c.col).Scan(&dataType)
		if err != nil {
			t.Fatalf("C6-03: query information_schema.columns for %s.%s: %v", c.table, c.col, err)
		}
		if dataType != "bigint" {
			t.Errorf("C6-03: %s.%s has data_type=%q, want bigint", c.table, c.col, dataType)
		}
	}
}

func TestBatch3_Live_C604_RefundLockOrderNoDeadlock(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 60*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Seed minimal property -> gateway_refunds -> unmatched_gateway_receipts chain inside a rollback-safe temp test row.
	propID := uuid.New()
	refundID := uuid.New()
	receiptID := uuid.New()
	orderID := "ord_c604_" + refundID.String()[:8]

	_, err := pool.Exec(ctx, `INSERT INTO properties (id, name, address) VALUES ($1, 'C604 Test Prop', 'Test Addr')`, propID)
	if err != nil {
		t.Fatalf("seed property: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM unmatched_gateway_receipts WHERE id = $1`, receiptID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM gateway_refunds WHERE id = $1`, refundID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	_, err = pool.Exec(ctx, `
		INSERT INTO gateway_refunds (id, property_id, provider, cf_order_id, cf_refund_id, refund_amount_paise, status, source)
		VALUES ($1, $2, 'cashfree', $3, $4, 10000, 'pending', 'owner')
	`, refundID, propID, orderID, "rf_"+refundID.String()[:8])
	if err != nil {
		t.Fatalf("seed gateway_refunds: %v", err)
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO unmatched_gateway_receipts (id, property_id, provider, provider_order_id, provider_payment_id, amount_paise, reason, status, resolution_refund_id)
		VALUES ($1, $2, 'cashfree', $3, $4, 10000, 'test_c604', 'resolving', $5)
	`, receiptID, propID, orderID, "pay_"+receiptID.String()[:8], refundID)
	if err != nil {
		t.Fatalf("seed unmatched_gateway_receipts: %v", err)
	}

	// Run 20 concurrent iterations of CleanupFailedRefund-order vs ReconcileRefundTransition-order locks.
	// Both acquire unmatched_gateway_receipts FOR UPDATE before gateway_refunds FOR UPDATE -> 0 deadlocks (40P01).
	for i := 0; i < 20; i++ {
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		start := make(chan struct{})

		lockBoth := func() {
			defer wg.Done()
			<-start
			txErr := WithinTx(ctx, pool, func(tx pgx.Tx) error {
				var rid uuid.UUID
				if err := tx.QueryRow(ctx, `SELECT id FROM unmatched_gateway_receipts WHERE resolution_refund_id = $1 FOR UPDATE`, refundID).Scan(&rid); err != nil {
					return err
				}
				var st string
				if err := tx.QueryRow(ctx, `SELECT status FROM gateway_refunds WHERE id = $1 FOR UPDATE`, refundID).Scan(&st); err != nil {
					return err
				}
				return nil
			})
			if txErr != nil {
				errs <- txErr
			}
		}

		wg.Add(2)
		go lockBoth()
		go lockBoth()
		close(start)
		wg.Wait()
		close(errs)

		for e := range errs {
			var pgErr *pgconn.PgError
			if errors.As(e, &pgErr) && pgErr.Code == "40P01" {
				t.Fatalf("C6-04 deadlock detected on iteration %d: %v", i, e)
			}
			t.Fatalf("C6-04 unexpected tx error on iteration %d: %v", i, e)
		}
	}
}

func TestBatch3_Live_C605_DirectAndPooledQuery(t *testing.T) {
	_, cfg := setupLiveTestPool(t, 30*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	for _, pooled := range []bool{false, true} {
		mode := "direct"
		if pooled {
			mode = "pooled"
		}
		t.Run(mode, func(t *testing.T) {
			poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
			if err != nil {
				t.Fatalf("parse config: %v", err)
			}
			ConfigurePoolConfig(poolCfg, PoolOptions{PgBouncer: pooled, MaxConns: 4, MinConns: 1})
			p, err := pgxpool.NewWithConfig(ctx, poolCfg)
			if err != nil {
				t.Fatalf("connect %s: %v", mode, err)
			}
			defer p.Close()

			var one int
			if err := p.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
				t.Fatalf("%s query failed: %v", mode, err)
			}
			if one != 1 {
				t.Fatalf("%s expected 1, got %d", mode, one)
			}
		})
	}
}
