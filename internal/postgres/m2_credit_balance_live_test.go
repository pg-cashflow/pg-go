package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestM2_LivePG_CreditBalanceIntegrity(t *testing.T) {
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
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
	inviteCode := fmt.Sprintf("M2%s", uuid.New().String()[:8])
	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'M2 Verify PG', '2 Test Rd', '+919999900002', 'm2@upi', 'M2 Owner', 'm2@test.com', $2)`,
		propID, inviteCode,
	); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM tenants WHERE property_id = $1`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM properties WHERE id = $1`, propID)
	}()

	tenantID := uuid.New()
	phone := fmt.Sprintf("+91%010d", time.Now().UnixNano()%10000000000)
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status, credit_balance_paise)
		VALUES ($1, $2, 'M2 Tenant', $3, 1000000, 1, 'active', 0)`,
		tenantID, propID, phone,
	); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}

	repo := NewTenantRepo(pool)
	readBalance := func() int64 {
		t.Helper()
		var bal int64
		if err := pool.QueryRow(ctx, `SELECT credit_balance_paise FROM tenants WHERE id = $1`, tenantID).Scan(&bal); err != nil {
			t.Fatalf("read balance: %v", err)
		}
		return bal
	}

	// 1. AddCredit positive: 0 -> 1000
	if err := repo.AddCredit(ctx, tenantID, 1000); err != nil {
		t.Fatalf("AddCredit +1000: %v", err)
	}
	if got := readBalance(); got != 1000 {
		t.Fatalf("got balance %d, want 1000", got)
	}

	// 2. AddCredit negative within balance: 1000 -> 600
	if err := repo.AddCredit(ctx, tenantID, -400); err != nil {
		t.Fatalf("AddCredit -400: %v", err)
	}
	if got := readBalance(); got != 600 {
		t.Fatalf("got balance %d, want 600", got)
	}

	// 3. AddCredit negative exceeding balance: must return ErrInsufficientCredit and leave balance 600
	if err := repo.AddCredit(ctx, tenantID, -601); !errors.Is(err, domain.ErrInsufficientCredit) {
		t.Fatalf("AddCredit -601: got %v, want ErrInsufficientCredit", err)
	}
	if got := readBalance(); got != 600 {
		t.Fatalf("balance changed on rejected AddCredit: got %d, want 600", got)
	}

	// 4. AddCredit missing tenant: ErrTenantNotFound
	if err := repo.AddCredit(ctx, uuid.New(), 100); !errors.Is(err, domain.ErrTenantNotFound) {
		t.Fatalf("AddCredit missing tenant: got %v, want ErrTenantNotFound", err)
	}

	// 5. DeductCredit zero / negative: ErrInvalidAmount, balance unchanged
	if _, err := repo.DeductCredit(ctx, tenantID, 0); !errors.Is(err, domain.ErrInvalidAmount) {
		t.Fatalf("DeductCredit 0: got %v, want ErrInvalidAmount", err)
	}
	if _, err := repo.DeductCredit(ctx, tenantID, -50); !errors.Is(err, domain.ErrInvalidAmount) {
		t.Fatalf("DeductCredit -50: got %v, want ErrInvalidAmount", err)
	}

	// 6. DeductCredit exceeding balance: ErrInsufficientCredit, balance unchanged (600)
	if _, err := repo.DeductCredit(ctx, tenantID, 601); !errors.Is(err, domain.ErrInsufficientCredit) {
		t.Fatalf("DeductCredit 601: got %v, want ErrInsufficientCredit", err)
	}
	if got := readBalance(); got != 600 {
		t.Fatalf("balance changed on rejected DeductCredit: got %d, want 600", got)
	}

	// 7. DeductCredit missing tenant: ErrTenantNotFound
	if _, err := repo.DeductCredit(ctx, uuid.New(), 100); !errors.Is(err, domain.ErrTenantNotFound) {
		t.Fatalf("DeductCredit missing tenant: got %v, want ErrTenantNotFound", err)
	}

	// 8. DeductCredit exact balance: 600 -> 0
	rem, err := repo.DeductCredit(ctx, tenantID, 600)
	if err != nil || rem != 0 {
		t.Fatalf("DeductCredit exact 600: rem=%d err=%v, want rem=0 nil", rem, err)
	}

	// 9. Concurrent deductions: seed 500, run 5 goroutines each deducting 300.
	// Exactly 1 must succeed (balance 200), 4 must get ErrInsufficientCredit, never negative.
	if err := repo.AddCredit(ctx, tenantID, 500); err != nil {
		t.Fatalf("AddCredit +500 for concurrency test: %v", err)
	}
	var wg sync.WaitGroup
	var succeeded, insufficient atomic.Int32
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			txRepo := NewTenantRepo(pool)
			if _, dErr := txRepo.DeductCredit(ctx, tenantID, 300); dErr == nil {
				succeeded.Add(1)
			} else if errors.Is(dErr, domain.ErrInsufficientCredit) {
				insufficient.Add(1)
			} else {
				t.Errorf("unexpected concurrent DeductCredit err: %v", dErr)
			}
		}()
	}
	wg.Wait()
	finalBal := readBalance()
	if succeeded.Load() != 1 || insufficient.Load() != 4 || finalBal != 200 {
		t.Fatalf("concurrency invariant violated: succeeded=%d insufficient=%d finalBal=%d (want 1, 4, 200)",
			succeeded.Load(), insufficient.Load(), finalBal)
	}
	t.Logf("Concurrency verified: succeeded=%d insufficient=%d finalBal=%d", succeeded.Load(), insufficient.Load(), finalBal)

	// 10. Transaction rollback verification: failed downward AddCredit rolls back prior credit write.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin rollback tx: %v", err)
	}
	txRepo := NewTenantRepo(tx)
	if err := txRepo.AddCredit(ctx, tenantID, 100); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("tx AddCredit +100: %v", err)
	}
	if err := txRepo.AddCredit(ctx, tenantID, -9999); !errors.Is(err, domain.ErrInsufficientCredit) {
		_ = tx.Rollback(ctx)
		t.Fatalf("tx AddCredit -9999: got %v, want ErrInsufficientCredit", err)
	}
	_ = tx.Rollback(ctx)
	if got := readBalance(); got != 200 {
		t.Fatalf("rollback failed to preserve balance: got %d, want 200", got)
	}
	t.Log("Transaction rollback verified: balance preserved at 200")
}
