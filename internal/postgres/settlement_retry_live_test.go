package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestSettlement01_Live_FairQueueSelectionAndWorkerPermissions(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 30*time.Second)
	if pool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	base := time.Now().UnixNano() % 100000000

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'Stlm01 Prop', '10 Stlm Rd', $2, 's01@upi', 'S01 Owner', 's01@test.com', $3)
	`, propID, fmt.Sprintf("+919%09d", base), "S01"+uuid.NewString()[:5]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, status)
		VALUES ($1, $2, 'S01 Tenant', $3, 100000, 'active')
	`, tenantID, propID, fmt.Sprintf("+918%09d", base+1)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO dues (id, due_code, property_id, tenant_id, amount, original_amount, status, due_date, kind, period_start, period_end)
		VALUES ($1, $2, $3, $4, 100000, 100000, 'paid', '2026-11-05', 'rent', '2026-11-01', '2026-11-30')
	`, dueID, "S1"+uuid.NewString()[:6], propID, tenantID); err != nil {
		t.Fatalf("seed due: %v", err)
	}

	// Seed 55 paid Cashfree intents with settlement_next_attempt_at well before any unrelated rows.
	baseNextAt := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	orderIDs := make([]string, 55)
	for i := 0; i < 55; i++ {
		oid := fmt.Sprintf("s01-%s-%02d", uuid.NewString()[:8], i)
		orderIDs[i] = oid
		nextAt := baseNextAt.Add(time.Duration(i) * time.Minute)
		if _, err := pool.Exec(ctx, `
			INSERT INTO payment_intents (id, due_id, provider, provider_order_id, cf_payment_id, amount_paise, status, expires_at, settlement_next_attempt_at)
			VALUES ($1, $2, 'cashfree', $3, $4, 100000, 'paid', NOW() + interval '1 hour', $5)
		`, uuid.New(), dueID, oid, "cfp-"+oid, nextAt); err != nil {
			t.Fatalf("seed intent %d: %v", i, err)
		}
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_intents WHERE due_id = $1`, dueID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM dues WHERE id = $1`, dueID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	repo := NewSettlementRepo(pool)

	// 1. Move first 50 intents into future backoff; verify the remaining 5 newer intents are selected!
	futureAt := time.Now().UTC().Add(30 * time.Minute)
	for i := 0; i < 50; i++ {
		attempts, err := repo.RecordOrderSettlementAttempt(ctx, orderIDs[i], futureAt, "settlement_not_found")
		if err != nil {
			t.Fatalf("RecordOrderSettlementAttempt %d: %v", i, err)
		}
		if attempts != 1 {
			t.Fatalf("expected attempts=1, got %d", attempts)
		}
	}

	candidates, err := repo.ListUnsettledPaidOrderIDs(ctx, 50)
	if err != nil {
		t.Fatalf("ListUnsettledPaidOrderIDs: %v", err)
	}
	seen := map[string]bool{}
	for _, c := range candidates {
		seen[c] = true
	}
	for i := 0; i < 50; i++ {
		if seen[orderIDs[i]] {
			t.Fatalf("backed-off order %s should not be selected before next_attempt_at", orderIDs[i])
		}
	}
	for i := 50; i < 55; i++ {
		if !seen[orderIDs[i]] {
			t.Fatalf("eligible newer order %s was starved", orderIDs[i])
		}
	}

	// 2. Verify pgapp_worker role can execute the retry UPDATE on payment_intents.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin worker tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE pgapp_worker`); err != nil {
		t.Fatalf("SET LOCAL ROLE pgapp_worker: %v", err)
	}
	var workerAttempts int
	if err := tx.QueryRow(ctx, `
		UPDATE payment_intents
		SET settlement_sync_attempts = settlement_sync_attempts + 1,
		    settlement_next_attempt_at = $2,
		    settlement_last_attempt_at = NOW(),
		    settlement_last_error_code = 'worker_probe'
		WHERE provider = 'cashfree' AND provider_order_id = $1
		RETURNING settlement_sync_attempts`,
		orderIDs[50], futureAt,
	).Scan(&workerAttempts); err != nil {
		t.Fatalf("pgapp_worker update payment_intents failed: %v", err)
	}
	if workerAttempts != 1 {
		t.Fatalf("expected workerAttempts=1, got %d", workerAttempts)
	}
}
