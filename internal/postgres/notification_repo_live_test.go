package postgres

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestLiveWhatsAppOutbox_ClaimFencingAndStatusConstraints(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 60*time.Second)
	if pool == nil {
		return
	}
	ctx := context.Background()
	repo := NewNotificationRepo(pool)

	propID := uuid.New()
	recipientID := uuid.New()
	notifID1 := uuid.New()
	notifID2 := uuid.New()
	delivID1 := uuid.New()
	delivID2 := uuid.New()

	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM notification_deliveries WHERE id IN ($1, $2)`, delivID1, delivID2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM notifications WHERE id IN ($1, $2)`, notifID1, notifID2)
	})

	for _, nid := range []uuid.UUID{notifID1, notifID2} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO notifications (id, recipient_id, property_id, type, title, deep_link)
			VALUES ($1, $2, $3, 'due_paid', 'Live test notification', '/home')`,
			nid, recipientID, propID,
		); err != nil {
			t.Fatalf("insert notification: %v", err)
		}
	}
	for i, nid := range []uuid.UUID{notifID1, notifID2} {
		did := delivID1
		if i == 1 {
			did = delivID2
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO notification_deliveries (id, notification_id, channel, status, attempt_count)
			VALUES ($1, $2, 'whatsapp', 'pending', 0)`,
			did, nid,
		); err != nil {
			t.Fatalf("insert delivery: %v", err)
		}
	}

	// 1. Concurrent ClaimPendingWhatsApp via FOR UPDATE SKIP LOCKED: two workers claiming limit=1
	//    must claim disjoint rows without blocking or double-claiming.
	var wg sync.WaitGroup
	wg.Add(2)
	results := make([][]uuid.UUID, 2)
	tokens := make([]uuid.UUID, 2)
	for i := 0; i < 2; i++ {
		go func(idx int) {
			defer wg.Done()
			jobs, err := repo.ClaimPendingWhatsApp(ctx, "live-worker-"+string(rune('A'+idx)), 1, 5, 2*time.Minute)
			if err != nil {
				t.Errorf("worker %d ClaimPendingWhatsApp failed: %v", idx, err)
				return
			}
			for _, j := range jobs {
				results[idx] = append(results[idx], j.DeliveryID)
				tokens[idx] = j.ClaimToken
			}
		}(i)
	}
	wg.Wait()

	if len(results[0]) != 1 || len(results[1]) != 1 || results[0][0] == results[1][0] {
		t.Fatalf("expected two disjoint claims, got w0=%v w1=%v", results[0], results[1])
	}

	// 2. Simulate lease expiry on delivID1; stale token must NOT update status, and same-worker
	//    reclaim must issue a brand new ClaimToken.
	targetID := results[0][0]
	staleToken := tokens[0]
	if _, err := pool.Exec(ctx, `UPDATE notification_deliveries SET claimed_until = now() - interval '10 seconds' WHERE id = $1`, targetID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if err := repo.MarkWhatsAppSent(ctx, targetID, staleToken); err != nil {
		t.Fatalf("MarkWhatsAppSent with expired token errored: %v", err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM notification_deliveries WHERE id = $1`, targetID).Scan(&status); err != nil {
		t.Fatalf("query status: %v", err)
	}
	if status != "pending" {
		t.Fatalf("expired token updated status to %q; want pending", status)
	}

	reclaimed, err := repo.ClaimPendingWhatsApp(ctx, "live-worker-A", 1, 5, 2*time.Minute)
	if err != nil || len(reclaimed) != 1 || reclaimed[0].DeliveryID != targetID {
		t.Fatalf("expected same-worker reclaim of %s, got %+v (err=%v)", targetID, reclaimed, err)
	}
	if reclaimed[0].ClaimToken == staleToken {
		t.Fatal("expected same-worker reclaim to generate a new ClaimToken")
	}

	// 3. Stale token cannot overwrite active claim, while current token marks skipped_no_contact.
	if err := repo.MarkWhatsAppFailed(ctx, targetID, staleToken, "stale", nil); err != nil {
		t.Fatalf("MarkWhatsAppFailed stale errored: %v", err)
	}
	if err := repo.MarkWhatsAppSkippedNoContact(ctx, targetID, reclaimed[0].ClaimToken); err != nil {
		t.Fatalf("MarkWhatsAppSkippedNoContact failed: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM notification_deliveries WHERE id = $1`, targetID).Scan(&status); err != nil {
		t.Fatalf("query status: %v", err)
	}
	if status != "skipped_no_contact" {
		t.Fatalf("expected status=skipped_no_contact, got %q", status)
	}

	// 4. Verify skipped_pref also satisfies the updated CHECK constraint on the second row.
	if err := repo.MarkWhatsAppSkippedPref(ctx, results[1][0], tokens[1]); err != nil {
		t.Fatalf("MarkWhatsAppSkippedPref failed: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM notification_deliveries WHERE id = $1`, results[1][0]).Scan(&status); err != nil {
		t.Fatalf("query status 2: %v", err)
	}
	if status != "skipped_pref" {
		t.Fatalf("expected status=skipped_pref, got %q", status)
	}
}
