package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestPaymentIntentRepo_ClaimInitiatingIntent_DueNotPayableSentinel_LivePG(t *testing.T) {
	dsn := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dsn)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := Migrate(ctx, pool, "../../migrations"); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	runSuffix := strings.ReplaceAll(uuid.New().String()[:8], "-", "")
	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	n := time.Now().UnixNano() % 1000000
	tPhone := fmt.Sprintf("+9161%08d", n%100000000)

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.dues WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.tenants WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.properties WHERE id = $1`, propID)
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO public.properties (id, name, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, $2, $3, 'np@upi', 'NPOwner', $4, $5)`,
		propID, "NPProp "+runSuffix, fmt.Sprintf("+9160%08d", n%100000000), "np_"+runSuffix+"@example.com", "NP"+runSuffix[:6]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, 'NPTenant', $3, '101', 50000, 5, 'active')`, tenantID, propID, tPhone); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	pDate := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
		VALUES ($1, $2, $3, 'rent', 0, 50000, 'paid', $4, $4, $4, $5)`,
		dueID, propID, tenantID, pDate, "NP"+runSuffix[:6]); err != nil {
		t.Fatalf("seed paid due: %v", err)
	}

	repo := NewPaymentIntentRepo(pool)
	scoped := requestscope.WithPropertyID(ctx, propID)
	claimed, isReused, isInFlight, err := repo.ClaimInitiatingIntent(
		scoped, tenantID, []uuid.UUID{dueID}, []int64{50000}, 50000, "cf_np_"+runSuffix, 15*time.Minute,
	)
	if claimed != nil || isReused || isInFlight {
		t.Fatalf("expected nil/false/false on paid due, got claimed=%v isReused=%v isInFlight=%v", claimed, isReused, isInFlight)
	}
	if !errors.Is(err, ErrPaymentIntentDueNotPayable) {
		t.Fatalf("expected errors.Is(err, ErrPaymentIntentDueNotPayable), got: %v", err)
	}
	if !strings.Contains(err.Error(), dueID.String()) || !strings.Contains(err.Error(), string(domain.DueStatusPaid)) {
		t.Fatalf("expected due ID (%s) and status (%q) preserved in error, got: %v", dueID, domain.DueStatusPaid, err)
	}
}
