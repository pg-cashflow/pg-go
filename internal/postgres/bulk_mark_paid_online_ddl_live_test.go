package postgres

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

// TestMigration196To198_ConcurrentOnlineSafety_LivePG covers Verification Matrix #19:
// Applies migrations 196 -> 197 (-- migrate:no-transaction CONCURRENTLY) -> 198 (VALIDATE CONSTRAINT
// under SHARE UPDATE EXCLUSIVE) on a fresh isolated database seeded at migration 195 while
// concurrent OLTP goroutines actively query and insert into payments/dues.
// Asserts zero lock-timeout failures, zero deadlocks, convalidated = true, and indisvalid = true.
func TestMigration196To198_ConcurrentOnlineSafety_LivePG(t *testing.T) {
	baseDSN := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	adminPool, err := pgxpool.New(ctx, baseDSN)
	if err != nil {
		t.Fatalf("connect admin pool: %v", err)
	}
	defer adminPool.Close()

	// Create a disposable sibling database for 001..195 -> concurrent 196..198 verification.
	tmpDB := "pg_test_ddl_" + strings.ReplaceAll(uuid.New().String()[:8], "-", "")
	if _, err := adminPool.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %s`, tmpDB)); err != nil {
		t.Fatalf("CREATE DATABASE %s: %v", tmpDB, err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_, _ = adminPool.Exec(cleanCtx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, tmpDB)
		_, _ = adminPool.Exec(cleanCtx, fmt.Sprintf(`DROP DATABASE IF EXISTS %s`, tmpDB))
	})

	u, err := url.Parse(baseDSN)
	if err != nil {
		t.Fatalf("parse baseDSN: %v", err)
	}
	u.Path = "/" + tmpDB
	tmpDSN := u.String()

	pool, err := pgxpool.New(ctx, tmpDSN)
	if err != nil {
		t.Fatalf("connect tmpDB pool: %v", err)
	}
	defer pool.Close()

	// Copy migrations 001..195 into a temp dir and run Migrate up to 195.
	migDir := "../../migrations"
	entries, err := os.ReadDir(migDir)
	if err != nil {
		t.Fatalf("ReadDir migrations: %v", err)
	}
	pre196Dir := t.TempDir()
	var files196To198 []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		if len(e.Name()) >= 4 && e.Name()[:3] >= "196" && e.Name()[3] == '_' {
			files196To198 = append(files196To198, e.Name())
			continue
		}
		data, err := os.ReadFile(filepath.Join(migDir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		if err := os.WriteFile(filepath.Join(pre196Dir, e.Name()), data, 0o600); err != nil {
			t.Fatalf("write %s: %v", e.Name(), err)
		}
	}
	sort.Strings(files196To198)
	if len(files196To198) != 3 {
		t.Fatalf("expected 3 migration files (196..198), found %v", files196To198)
	}

	if err := Migrate(ctx, pool, pre196Dir); err != nil {
		t.Fatalf("Migrate(001..195): %v", err)
	}

	// Seed baseline OLTP data (property, tenant, dues, payments) before applying 196..198.
	propID := uuid.New()
	tenantID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.properties (id, name, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'OnlineDDLProp', '+917700000001', 'ddl@upi', 'DDLOwner', 'ddl@example.com', 'DDL001')`, propID); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, 'DDLTenant', '+917700000002', '101', 50000, 5, 'active')`, tenantID, propID); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	for i := 0; i < 50; i++ {
		dueID := uuid.New()
		payID := uuid.New()
		pStart := time.Date(2020+(i/12), time.Month((i%12)+1), 1, 0, 0, 0, 0, time.UTC)
		pEnd := pStart.AddDate(0, 1, -1)
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
			VALUES ($1, $2, $3, 'rent', 0, 50000, 'paid', $4, $5, $4, $6)`,
			dueID, propID, tenantID, pStart, pEnd, fmt.Sprintf("DL%04d", i)); err != nil {
			t.Fatalf("seed due %d: %v", i, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.payments (id, property_id, tenant_id, due_id, amount, matched_by, provider, matched_at, created_at)
			VALUES ($1, $2, $3, $4, 50000, 'cash', 'manual', NOW(), NOW())`,
			payID, propID, tenantID, dueID); err != nil {
			t.Fatalf("seed payment %d: %v", i, err)
		}
	}

	// Start concurrent OLTP reader & writer goroutines against payments & dues while applying 196..198.
	stopOLTP := make(chan struct{})
	var oltpReads atomic.Int64
	var oltpWrites atomic.Int64
	var oltpErrs atomic.Int64
	var writeSeq atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopOLTP:
					return
				default:
					var cnt int
					if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE property_id = $1`, propID).Scan(&cnt); err != nil {
						oltpErrs.Add(1)
					} else {
						oltpReads.Add(1)
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
		}()
	}
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopOLTP:
					return
				default:
					seq := writeSeq.Add(1)
					dueID := uuid.New()
					payID := uuid.New()
					pStart := time.Date(2030+int(seq/12), time.Month((seq%12)+1), 1, 0, 0, 0, 0, time.UTC)
					pEnd := pStart.AddDate(0, 1, -1)
					if _, err := pool.Exec(ctx, `
						INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
						VALUES ($1, $2, $3, 'rent', 0, 50000, 'paid', $4, $5, $4, $6)`,
						dueID, propID, tenantID, pStart, pEnd, fmt.Sprintf("W%05d", seq)); err != nil {
						oltpErrs.Add(1)
					} else if _, err := pool.Exec(ctx, `
						INSERT INTO public.payments (id, property_id, tenant_id, due_id, amount, matched_by, provider, matched_at, created_at)
						VALUES ($1, $2, $3, $4, 50000, 'cash', 'manual', NOW(), NOW())`,
						payID, propID, tenantID, dueID); err != nil {
						oltpErrs.Add(1)
					} else {
						oltpWrites.Add(1)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
		}()
	}

	// Apply 196 -> 197 -> 198 live over unpooled connection while OLTP reads & writes run.
	if err := Migrate(ctx, pool, migDir); err != nil {
		close(stopOLTP)
		wg.Wait()
		t.Fatalf("concurrent Migrate(196..198) failed: %v", err)
	}
	close(stopOLTP)
	wg.Wait()

	if oltpErrs.Load() != 0 {
		t.Fatalf("observed %d OLTP errors during concurrent 196..198 migration", oltpErrs.Load())
	}
	if oltpReads.Load() == 0 || oltpWrites.Load() == 0 {
		t.Fatalf("expected concurrent OLTP reads & writes > 0 during migration (reads=%d writes=%d)", oltpReads.Load(), oltpWrites.Load())
	}

	// Verify 197 index is valid and 198 constraints are validated.
	var indValid bool
	if err := pool.QueryRow(ctx, `
		SELECT i.indisvalid
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid
		WHERE c.relname = 'idx_payments_property_batch_ref'`).Scan(&indValid); err != nil || !indValid {
		t.Fatalf("idx_payments_property_batch_ref indisvalid=%v err=%v", indValid, err)
	}
	for _, conName := range []string{"chk_payment_batch_requires_property", "fk_payments_bulk_batch", "chk_bulk_mark_paid_confirmed_fields"} {
		var validated bool
		if err := pool.QueryRow(ctx, `SELECT convalidated FROM pg_constraint WHERE conname = $1`, conName).Scan(&validated); err != nil || !validated {
			t.Fatalf("constraint %s convalidated=%v err=%v", conName, validated, err)
		}
	}
}
