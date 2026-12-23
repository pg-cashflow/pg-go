package postgres

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestLiveWebhookIdempotencyRepo_PG17ConcurrencyAndFencing(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 30*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	repo := NewWebhookIdempotencyRepo(pool)
	key := "live_test_" + uuid.New().String()
	hashA := "sha256_a_" + uuid.New().String()
	hashB := "sha256_b_" + uuid.New().String()

	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM webhook_idempotency_claims WHERE provider = 'cashfree' AND idempotency_key = $1", key)
	})

	// 1. 10 concurrent claims across independent connections -> exactly 1 acquired.
	const concurrency = 10
	var acquired, inFlight int64
	var winnerFence uuid.UUID
	var fenceMu sync.Mutex
	var wg sync.WaitGroup
	wg.Add(concurrency)
	for i := 0; i < concurrency; i++ {
		go func() {
			defer wg.Done()
			res, err := repo.Claim(ctx, "cashfree", key, hashA, 2*time.Minute)
			if err != nil {
				t.Errorf("concurrent Claim error: %v", err)
				return
			}
			switch res.State {
			case WebhookClaimAcquired:
				atomic.AddInt64(&acquired, 1)
				fenceMu.Lock()
				winnerFence = res.FenceToken
				fenceMu.Unlock()
			case WebhookClaimInFlight:
				atomic.AddInt64(&inFlight, 1)
			default:
				t.Errorf("unexpected claim state: %s", res.State)
			}
		}()
	}
	wg.Wait()
	if acquired != 1 || inFlight != concurrency-1 {
		t.Fatalf("expected acquired=1 inFlight=%d, got acquired=%d inFlight=%d", concurrency-1, acquired, inFlight)
	}

	// 2. Payload hash conflict returns WebhookClaimConflict without mutating the row.
	conflict, err := repo.Claim(ctx, "cashfree", key, hashB, 2*time.Minute)
	if err != nil || conflict.State != WebhookClaimConflict || conflict.StoredHash != hashA || conflict.IncomingHash != hashB {
		t.Fatalf("expected conflict preserving hashA, got %+v err=%v", conflict, err)
	}

	// 3. Complete with wrong fence token fails with ErrStaleWebhookClaim.
	if err := repo.Complete(ctx, "cashfree", key, uuid.New(), 200); !errors.Is(err, ErrStaleWebhookClaim) {
		t.Fatalf("expected ErrStaleWebhookClaim for wrong fence token, got %v", err)
	}

	// 4. ReleaseFailed allows immediate retry with a new fence token.
	if err := repo.ReleaseFailed(ctx, "cashfree", key, winnerFence, "transient"); err != nil {
		t.Fatalf("ReleaseFailed: %v", err)
	}
	retried, err := repo.Claim(ctx, "cashfree", key, hashA, 1*time.Millisecond)
	if err != nil || retried.State != WebhookClaimAcquired || retried.FenceToken == winnerFence {
		t.Fatalf("expected retry acquisition with new fence, got %+v err=%v", retried, err)
	}

	// 5. Expired lease takeover rejects stale worker completion.
	time.Sleep(15 * time.Millisecond)
	takeover, err := repo.Claim(ctx, "cashfree", key, hashA, time.Minute)
	if err != nil || takeover.State != WebhookClaimAcquired || takeover.FenceToken == retried.FenceToken {
		t.Fatalf("expected lease takeover, got %+v err=%v", takeover, err)
	}
	if err := repo.Complete(ctx, "cashfree", key, retried.FenceToken, 200); !errors.Is(err, ErrStaleWebhookClaim) {
		t.Fatalf("expected ErrStaleWebhookClaim after lease takeover, got %v", err)
	}

	// 6. Active worker completes cleanly; subsequent duplicate returns WebhookClaimCompleted.
	if err := repo.Complete(ctx, "cashfree", key, takeover.FenceToken, 200); err != nil {
		t.Fatalf("Complete active worker: %v", err)
	}
	dup, err := repo.Claim(ctx, "cashfree", key, hashA, time.Minute)
	if err != nil || dup.State != WebhookClaimCompleted || dup.ResponseStatus != 200 {
		t.Fatalf("expected WebhookClaimCompleted(200), got %+v err=%v", dup, err)
	}
}
