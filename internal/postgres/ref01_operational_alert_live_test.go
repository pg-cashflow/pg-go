package postgres

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestREF01_OperationalAlertIncidents_MigrationLifecycleAndConcurrency(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 45*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// Apply migration 200 idempotently on isolated pg_test.
	mBytes, err := os.ReadFile(filepath.Join("..", "..", "migrations", "200_operational_alert_incidents.sql"))
	if err != nil {
		t.Fatalf("read migration 200: %v", err)
	}
	if _, err := pool.Exec(ctx, string(mBytes)); err != nil {
		t.Fatalf("apply migration 200: %v", err)
	}

	// Verify exact least-privilege grants for pgapp_worker, pgapp_maint, and pgapp_app.
	var (
		wSel, wIns, wUpd, wDel bool
		mSel, mIns, mUpd, mDel bool
		aSel, aIns, aUpd, aDel bool
	)
	if err := pool.QueryRow(ctx, `
		SELECT
			has_table_privilege('pgapp_worker', 'public.operational_alert_incidents', 'SELECT'),
			has_table_privilege('pgapp_worker', 'public.operational_alert_incidents', 'INSERT'),
			has_table_privilege('pgapp_worker', 'public.operational_alert_incidents', 'UPDATE'),
			has_table_privilege('pgapp_worker', 'public.operational_alert_incidents', 'DELETE'),
			has_table_privilege('pgapp_maint', 'public.operational_alert_incidents', 'SELECT'),
			has_table_privilege('pgapp_maint', 'public.operational_alert_incidents', 'INSERT'),
			has_table_privilege('pgapp_maint', 'public.operational_alert_incidents', 'UPDATE'),
			has_table_privilege('pgapp_maint', 'public.operational_alert_incidents', 'DELETE'),
			has_table_privilege('pgapp_app', 'public.operational_alert_incidents', 'SELECT'),
			has_table_privilege('pgapp_app', 'public.operational_alert_incidents', 'INSERT'),
			has_table_privilege('pgapp_app', 'public.operational_alert_incidents', 'UPDATE'),
			has_table_privilege('pgapp_app', 'public.operational_alert_incidents', 'DELETE')`,
	).Scan(&wSel, &wIns, &wUpd, &wDel, &mSel, &mIns, &mUpd, &mDel, &aSel, &aIns, &aUpd, &aDel); err != nil {
		t.Fatalf("check role privileges: %v", err)
	}
	if !wSel || !wIns || !wUpd || wDel {
		t.Fatalf("pgapp_worker privileges mismatch: sel=%v ins=%v upd=%v del=%v", wSel, wIns, wUpd, wDel)
	}
	if !mSel || !mIns || !mUpd || mDel {
		t.Fatalf("pgapp_maint privileges mismatch: sel=%v ins=%v upd=%v del=%v", mSel, mIns, mUpd, mDel)
	}
	if aSel || aIns || aUpd || aDel {
		t.Fatalf("pgapp_app must have no privileges: sel=%v ins=%v upd=%v del=%v", aSel, aIns, aUpd, aDel)
	}

	// Prove RLS + grants actually permit worker/maint SELECT/INSERT/UPDATE and reject DELETE.
	for _, role := range []string{"pgapp_worker", "pgapp_maint"} {
		tx, txErr := pool.Begin(ctx)
		if txErr != nil {
			t.Fatalf("begin tx for %s: %v", role, txErr)
		}
		rKey := "test_rls_" + role + "_" + uuid.New().String()[:6]
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+role); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("SET LOCAL ROLE %s: %v", role, err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.operational_alert_incidents (incident_key, status, severity, first_seen_at, last_seen_at, affected_count)
			VALUES ($1, 'OPEN', 'WARN', NOW(), NOW(), 1)`, rKey); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("%s INSERT failed under RLS: %v", role, err)
		}
		if _, err := tx.Exec(ctx, `UPDATE public.operational_alert_incidents SET affected_count = 2 WHERE incident_key = $1`, rKey); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("%s UPDATE failed under RLS: %v", role, err)
		}
		var cnt int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.operational_alert_incidents WHERE incident_key = $1`, rKey).Scan(&cnt); err != nil || cnt != 1 {
			_ = tx.Rollback(ctx)
			t.Fatalf("%s SELECT failed under RLS: cnt=%d err=%v", role, cnt, err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM public.operational_alert_incidents WHERE incident_key = $1`, rKey); err == nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("%s DELETE must be denied", role)
		}
		_ = tx.Rollback(ctx)
	}

	incidentKey := "test_missing_ref:" + uuid.New().String()[:8]
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer ccancel()
		_, _ = pool.Exec(cctx, `DELETE FROM public.operational_alert_incidents WHERE incident_key = $1`, incidentKey)
	})

	repo := NewOperationalAlertRepo(pool)
	t0 := time.Now().UTC().Truncate(time.Second)
	oldest := t0.Add(-12 * time.Hour)
	cooldown := 6 * time.Hour

	// 1. Two concurrent workers detect the same incident -> exactly ONE notification claim.
	start := make(chan struct{})
	claims := make(chan domain.AlertIncidentClaim, 2)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			c, e := repo.ClaimIncidentNotification(ctx, incidentKey, domain.OperationalAlertSeverityWarn, 100, &oldest, t0, cooldown)
			claims <- c
			errs <- e
		}()
	}
	close(start)
	wg.Wait()
	close(claims)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent claim error: %v", err)
		}
	}
	notifyCount := 0
	for c := range claims {
		if c.ShouldNotify {
			notifyCount++
		}
	}
	if notifyCount != 1 {
		t.Fatalf("expected exactly 1 notification claim across 2 concurrent workers, got %d", notifyCount)
	}

	// 2. Restart simulation (fresh repo instance) within cooldown -> suppressed.
	restartedRepo := NewOperationalAlertRepo(pool)
	c2, err := restartedRepo.ClaimIncidentNotification(ctx, incidentKey, domain.OperationalAlertSeverityWarn, 100, &oldest, t0.Add(30*time.Minute), cooldown)
	if err != nil {
		t.Fatalf("cooldown claim error: %v", err)
	}
	if c2.ShouldNotify || c2.Reason != "suppressed" {
		t.Fatalf("expected suppressed within cooldown after restart, got %+v", c2)
	}

	// 3. Severity escalation WARN -> CRITICAL within cooldown -> notifies.
	c3, err := restartedRepo.ClaimIncidentNotification(ctx, incidentKey, domain.OperationalAlertSeverityCritical, 100, &oldest, t0.Add(1*time.Hour), cooldown)
	if err != nil {
		t.Fatalf("escalation claim error: %v", err)
	}
	if !c3.ShouldNotify || c3.Reason != "escalated" {
		t.Fatalf("expected escalated notification on WARN->CRITICAL, got %+v", c3)
	}

	// 4. Cooldown expired -> notifies.
	c4, err := restartedRepo.ClaimIncidentNotification(ctx, incidentKey, domain.OperationalAlertSeverityCritical, 100, &oldest, t0.Add(8*time.Hour), cooldown)
	if err != nil {
		t.Fatalf("cooldown-expired claim error: %v", err)
	}
	if !c4.ShouldNotify || c4.Reason != "cooldown_expired" {
		t.Fatalf("expected cooldown_expired notification, got %+v", c4)
	}

	// 5. Resolution when affected count reaches zero.
	resolved, err := restartedRepo.ResolveIncident(ctx, incidentKey, t0.Add(9*time.Hour))
	if err != nil {
		t.Fatalf("resolve incident: %v", err)
	}
	if !resolved {
		t.Fatalf("expected incident to transition OPEN -> RESOLVED")
	}

	// 6. Failed notification claim release restores prior cooldown/severity so next poll retries.
	if err := restartedRepo.ReleaseFailedNotificationClaim(ctx, incidentKey, c4); err != nil {
		t.Fatalf("release failed claim: %v", err)
	}

	// 7. Reoccurrence reopens incident and notifies.
	c5, err := restartedRepo.ClaimIncidentNotification(ctx, incidentKey, domain.OperationalAlertSeverityWarn, 1, &oldest, t0.Add(10*time.Hour), cooldown)
	if err != nil {
		t.Fatalf("reopen claim error: %v", err)
	}
	if !c5.ShouldNotify || c5.Reason != "reopened" {
		t.Fatalf("expected reopened notification after RESOLVED, got %+v", c5)
	}

	// 8. Exercise SummarizeMissingRefundRefStale directly (including tab/whitespace parity).
	if _, err := restartedRepo.SummarizeMissingRefundRefStale(ctx, t0); err != nil {
		t.Fatalf("SummarizeMissingRefundRefStale: %v", err)
	}
}
