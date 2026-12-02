package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pg-cashflow/pg-go/internal/auth"
)

func TestFirebasePhoneLimiter_AllowAndRateLimit(t *testing.T) {
	limiter := newFirebasePhoneLimiter()
	phone := "+919876543210"
	ctx := context.Background()

	// 15 burst allowed
	for i := 0; i < 15; i++ {
		allowed, err := limiter.Allow(ctx, phone)
		if err != nil || !allowed {
			t.Fatalf("request %d should have been allowed (allowed=%v, err=%v)", i+1, allowed, err)
		}
	}

	// 16th should be rejected immediately due to burst limit
	allowed, err := limiter.Allow(ctx, phone)
	if err != nil || allowed {
		t.Fatalf("request 16 should have been rejected (allowed=%v, err=%v)", allowed, err)
	}
}

func TestFirebasePhoneLimiter_EvictionOnCapacity(t *testing.T) {
	limiter := &firebasePhoneLimiter{
		byKey:      make(map[string]*firebaseLimiterEntry),
		maxEntries: 3,
		ttl:        50 * time.Millisecond,
	}
	ctx := context.Background()

	// Insert 3 entries
	_, _ = limiter.Allow(ctx, "+919000000001")
	_, _ = limiter.Allow(ctx, "+919000000002")
	_, _ = limiter.Allow(ctx, "+919000000003")

	if len(limiter.byKey) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(limiter.byKey))
	}

	// Wait for TTL to expire
	time.Sleep(60 * time.Millisecond)

	// Adding a 4th entry should trigger sweep and purge expired entries
	_, _ = limiter.Allow(ctx, "+919000000004")

	limiter.mu.Lock()
	count := len(limiter.byKey)
	limiter.mu.Unlock()

	// Expired entries should have been swept
	if count > 2 {
		t.Errorf("expected <= 2 entries after TTL sweep, got %d", count)
	}
}

func TestFirebasePhoneLimiter_OldestEvictionWhenFull(t *testing.T) {
	limiter := &firebasePhoneLimiter{
		byKey:      make(map[string]*firebaseLimiterEntry),
		maxEntries: 2,
		ttl:        1 * time.Hour, // Long TTL so sweep won't delete by age
	}
	ctx := context.Background()

	_, _ = limiter.Allow(ctx, "+919000000001")
	time.Sleep(10 * time.Millisecond)
	_, _ = limiter.Allow(ctx, "+919000000002")

	// Now insert 3rd; capacity is 2 and none expired, so oldest (+919000000001) must be evicted
	time.Sleep(10 * time.Millisecond)
	_, _ = limiter.Allow(ctx, "+919000000003")

	limiter.mu.Lock()
	defer limiter.mu.Unlock()

	if len(limiter.byKey) > 2 {
		t.Errorf("expected map bounded to 2 entries, got %d", len(limiter.byKey))
	}
	if _, found := limiter.byKey["+919000000001"]; found {
		t.Errorf("expected oldest key +919000000001 to be evicted")
	}
	if _, found := limiter.byKey["+919000000003"]; !found {
		t.Errorf("expected newest key +919000000003 to be present")
	}
}

type sharedFakeBucketStore struct {
	mu      sync.Mutex
	counts  map[string]int
	keys    []string
	err     error
	lastRPS float64
}

func (s *sharedFakeBucketStore) Allow(_ context.Context, key string, rps float64, burst float64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastRPS = rps
	s.keys = append(s.keys, key)
	if s.err != nil {
		return false, s.err
	}
	if s.counts == nil {
		s.counts = make(map[string]int)
	}
	if float64(s.counts[key]) >= burst {
		return false, nil
	}
	s.counts[key]++
	return true, nil
}

func TestPGFirebasePhoneLimiter_SharedAcrossInstancesAndHashesIdentity(t *testing.T) {
	store := &sharedFakeBucketStore{}
	secret := "otp-hmac-secret-at-least-32-characters"
	instA := &pgFirebasePhoneLimiter{bucket: store, hmacSecret: secret}
	instB := &pgFirebasePhoneLimiter{bucket: store, hmacSecret: secret}
	ctx := context.Background()

	phone := "phone:+919876543210"
	email := "email:user@example.com"

	// 15 requests split across two instances share one authoritative bucket.
	for i := 0; i < 15; i++ {
		inst := instA
		if i%2 == 1 {
			inst = instB
		}
		allowed, err := inst.Allow(ctx, phone)
		if err != nil || !allowed {
			t.Fatalf("request %d should pass across instances (allowed=%v, err=%v)", i+1, allowed, err)
		}
	}

	// 16th fails on both instances.
	if allowed, err := instA.Allow(ctx, phone); err != nil || allowed {
		t.Fatalf("16th request on instA should be rejected (allowed=%v, err=%v)", allowed, err)
	}
	if allowed, err := instB.Allow(ctx, phone); err != nil || allowed {
		t.Fatalf("16th request on instB should be rejected (allowed=%v, err=%v)", allowed, err)
	}

	// Email bucket is independent from phone bucket.
	if allowed, err := instA.Allow(ctx, email); err != nil || !allowed {
		t.Fatalf("email bucket should be independent (allowed=%v, err=%v)", allowed, err)
	}

	// Keys must never contain raw phone or email.
	for _, k := range store.keys {
		if strings.Contains(k, "9876543210") || strings.Contains(k, "user@example.com") {
			t.Fatalf("bucket key leaked raw PII: %s", k)
		}
		if !strings.HasPrefix(k, "fb_exch:") {
			t.Fatalf("expected fb_exch: prefix, got %s", k)
		}
	}
	if store.lastRPS != firebaseExchangeRPS {
		t.Fatalf("expected RPS %v, got %v", firebaseExchangeRPS, store.lastRPS)
	}
}

func TestNewFirebasePhoneLimiter_NilPoolUsesFallback(t *testing.T) {
	limiter := NewFirebasePhoneLimiter(nil, "secret")
	if _, ok := limiter.(*firebasePhoneLimiter); !ok {
		t.Fatalf("expected *firebasePhoneLimiter for nil pool, got %T", limiter)
	}
}

type stubFirebaseVerifierForLimiter struct {
	ident auth.FirebaseIdentity
}

func (s stubFirebaseVerifierForLimiter) IdentityFromIDToken(_ context.Context, _ string) (auth.FirebaseIdentity, error) {
	return s.ident, nil
}

func TestFirebaseAuth_LimiterDBFailureReturns503Not429(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &sharedFakeBucketStore{err: errors.New("postgres unavailable")}
	limiter := &pgFirebasePhoneLimiter{bucket: store, hmacSecret: "secret-32-chars-minimum-length-ok"}

	svc := auth.NewService(nil, nil, nil, nil, nil, "hmac-secret-32-chars-minimum-len", "jwt-secret-32-chars-minimum-len!")
	svc.SetFirebaseVerifier(stubFirebaseVerifierForLimiter{
		ident: auth.FirebaseIdentity{UID: "fb-uid-1", Phone: "+919876543210"},
	})
	svc.SetPhoneLimiter(limiter)

	h := &Handlers{Deps: Deps{Auth: svc}}
	r := gin.New()
	r.POST("/auth/firebase", h.FirebaseAuth)

	req := httptest.NewRequest(http.MethodPost, "/auth/firebase", bytes.NewBufferString(`{"id_token":"tok"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on limiter DB error, got %d body=%s", w.Code, w.Body.String())
	}
}
