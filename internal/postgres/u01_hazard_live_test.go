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
