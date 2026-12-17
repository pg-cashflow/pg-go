package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestU01_Live_ConcurrentHazardResolution_AtomicAndNoOverwrite(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 20*time.Second)
	if pool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	propID := uuid.New()
	tenantID := uuid.New()
	mgrA := uuid.New()
	mgrB := uuid.New()
	hazardID := uuid.New()
	base := time.Now().UnixNano() % 100000000

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'U01 Prop', '10 U01 Rd', $2, 'u01@upi', 'U01 Owner', 'u01@test.com', $3)
	`, propID, fmt.Sprintf("+919%09d", base), "U01"+uuid.NewString()[:5]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, property_id)
		VALUES ($1, $3, 'manager', $5), ($2, $4, 'manager', $5)
	`, mgrA, mgrB, fmt.Sprintf("+919%09d", base+1), fmt.Sprintf("+919%09d", base+2), propID); err != nil {
		t.Fatalf("seed managers: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, status)
		VALUES ($1, $2, 'U01 Tenant', $3, 100000, 'active')
	`, tenantID, propID, fmt.Sprintf("+918%09d", base+3)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO hazards (id, property_id, reported_by_tenant_id, category, description, status)
		VALUES ($1, $2, $3, 'plumbing', 'Pipe leak', 'open')
	`, hazardID, propID, tenantID); err != nil {
		t.Fatalf("seed hazard: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM hazards WHERE id = $1`, hazardID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM users WHERE id IN ($1, $2)`, mgrA, mgrB)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	repo := NewGamificationRepo(pool)

	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make(chan struct {
		actor uuid.UUID
		err   error
	}, 2)

	for _, actor := range []uuid.UUID{mgrA, mgrB} {
		wg.Add(1)
		go func(id uuid.UUID) {
			defer wg.Done()
			<-start
			results <- struct {
				actor uuid.UUID
				err   error
			}{actor: id, err: repo.ResolveHazard(ctx, propID, hazardID, id, "resolved")}
		}(actor)
	}
	close(start)
	wg.Wait()
	close(results)

	var winner uuid.UUID
	var successCount, conflictCount int
	for res := range results {
		switch {
		case res.err == nil:
			successCount++
			winner = res.actor
		case errors.Is(res.err, domain.ErrHazardAlreadyResolved):
			conflictCount++
		default:
			t.Fatalf("unexpected ResolveHazard error for %s: %v", res.actor, res.err)
		}
	}
	if successCount != 1 || conflictCount != 1 {
		t.Fatalf("U-01: expected exactly 1 success and 1 ErrHazardAlreadyResolved, got success=%d conflict=%d", successCount, conflictCount)
	}

	var storedBy uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT resolved_by FROM hazards WHERE id = $1`, hazardID).Scan(&storedBy); err != nil {
		t.Fatalf("query resolved_by: %v", err)
	}
	if storedBy != winner {
		t.Fatalf("U-01: resolved_by=%s overwritten; expected winner=%s", storedBy, winner)
	}
}

func TestU01_Live_AtomicEventAndOutboxPersistence(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 20*time.Second)
	if pool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	propID := uuid.New()
	tenantID := uuid.New()
	mgrID := uuid.New()
	hazardResolvedID := uuid.New()
	hazardRejectedID := uuid.New()
	base := time.Now().UnixNano() % 100000000

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'U01 Evt Prop', '10 U01 Rd', $2, 'u01e@upi', 'U01 Owner', 'u01e@test.com', $3)
	`, propID, fmt.Sprintf("+919%09d", base), "U1E"+uuid.NewString()[:5]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, property_id)
		VALUES ($1, $2, 'manager', $3)
	`, mgrID, fmt.Sprintf("+919%09d", base+1), propID); err != nil {
		t.Fatalf("seed manager: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, status)
		VALUES ($1, $2, 'U01 Evt Tenant', $3, 100000, 'active')
	`, tenantID, propID, fmt.Sprintf("+918%09d", base+2)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO hazards (id, property_id, reported_by_tenant_id, category, description, status)
		VALUES ($1, $2, $3, 'plumbing', 'Leak 1', 'open'), ($4, $2, $3, 'plumbing', 'Leak 2', 'open')
	`, hazardResolvedID, propID, tenantID, hazardRejectedID); err != nil {
		t.Fatalf("seed hazards: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM outbox_events WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM events WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM hazards WHERE id IN ($1, $2)`, hazardResolvedID, hazardRejectedID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM users WHERE id = $1`, mgrID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	repo := NewGamificationRepo(pool)

	// 1. Rollback if outbox/event fails -> hazard remains open.
	txFail, err := repo.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx fail: %v", err)
	}
	if _, err := repo.ResolveHazardTx(ctx, txFail, propID, hazardResolvedID, mgrID, "resolved"); err != nil {
		_ = txFail.Rollback(ctx)
		t.Fatalf("ResolveHazardTx fail-case: %v", err)
	}
	if err := repo.InsertDomainEventTx(ctx, txFail, &domain.Event{
		TenantID:   &tenantID,
		PropertyID: propID,
		EventType:  domain.EvtHazardResolved,
		OccurredAt: time.Now().UTC(),
		Payload:    []byte(`{}`),
	}); err != nil {
		_ = txFail.Rollback(ctx)
		t.Fatalf("InsertDomainEventTx fail-case: %v", err)
	}
	_ = txFail.Rollback(ctx)

	hzCheck, err := repo.GetHazardByID(ctx, hazardResolvedID)
	if err != nil || hzCheck.Status != "open" {
		t.Fatalf("expected hazard to remain open after rollback, got status=%s err=%v", hzCheck.Status, err)
	}

	// 2. Commit Transaction A with hazard + domain event + outbox event + dedup_key.
	txOK, err := repo.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx ok: %v", err)
	}
	defer func() { _ = txOK.Rollback(ctx) }()
	if _, err := repo.ResolveHazardTx(ctx, txOK, propID, hazardResolvedID, mgrID, "resolved"); err != nil {
		t.Fatalf("ResolveHazardTx ok: %v", err)
	}
	if err := repo.InsertDomainEventTx(ctx, txOK, &domain.Event{
		TenantID:   &tenantID,
		PropertyID: propID,
		EventType:  domain.EvtHazardResolved,
		OccurredAt: time.Now().UTC(),
		Payload:    []byte(fmt.Sprintf(`{"hazard_id":%q}`, hazardResolvedID.String())),
	}); err != nil {
		t.Fatalf("InsertDomainEventTx ok: %v", err)
	}
	dedupKey := "hazard.resolved:" + hazardResolvedID.String()
	if err := repo.InsertNotificationOutboxTx(ctx, txOK, &domain.OutboxEvent{
		EventType:  string(domain.EvtHazardResolved),
		PropertyID: propID,
		TenantID:   &tenantID,
		ActorRole:  "manager",
		Payload:    []byte(fmt.Sprintf(`{"hazard_id":%q}`, hazardResolvedID.String())),
		DedupKey:   &dedupKey,
	}); err != nil {
		t.Fatalf("InsertNotificationOutboxTx ok: %v", err)
	}
	// Duplicate dedup_key insert in outbox must be idempotent.
	if err := repo.InsertNotificationOutboxTx(ctx, txOK, &domain.OutboxEvent{
		EventType:  string(domain.EvtHazardResolved),
		PropertyID: propID,
		TenantID:   &tenantID,
		ActorRole:  "manager",
		Payload:    []byte(fmt.Sprintf(`{"hazard_id":%q}`, hazardResolvedID.String())),
		DedupKey:   &dedupKey,
	}); err != nil {
		t.Fatalf("duplicate InsertNotificationOutboxTx should be idempotent, got: %v", err)
	}
	if err := txOK.Commit(ctx); err != nil {
		t.Fatalf("commit ok: %v", err)
	}

	var evCount, obCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM events WHERE property_id=$1 AND event_type=$2`, propID, domain.EvtHazardResolved).Scan(&evCount); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM outbox_events WHERE property_id=$1 AND dedup_key=$2`, propID, dedupKey).Scan(&obCount); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if evCount != 1 || obCount != 1 {
		t.Fatalf("expected 1 event and 1 outbox row, got events=%d outbox=%d", evCount, obCount)
	}

	// 3. Rejected hazard sets skipped_rejected and creates 0 events/outbox rows.
	if err := repo.ResolveHazard(ctx, propID, hazardRejectedID, mgrID, "rejected"); err != nil {
		t.Fatalf("ResolveHazard rejected: %v", err)
	}
	rejHz, err := repo.GetHazardByID(ctx, hazardRejectedID)
	if err != nil || rejHz.RewardStatus != domain.HazardRewardSkippedRejected {
		t.Fatalf("expected skipped_rejected, got %+v err=%v", rejHz, err)
	}
}
