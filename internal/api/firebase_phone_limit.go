package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"golang.org/x/time/rate"
)

const (
	firebaseExchangeRPS   = 10.0 / 60.0
	firebaseExchangeBurst = 15.0
)

type rateBucketAllowance interface {
	Allow(ctx context.Context, key string, rps float64, burst float64) (bool, error)
}

type firebaseLimiterEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// firebasePhoneLimiter limits successful /auth/firebase exchanges per normalized phone.
// Bounded capacity with TTL sweep and oldest entry eviction prevents unbounded memory growth.
type firebasePhoneLimiter struct {
	mu         sync.Mutex
	byKey      map[string]*firebaseLimiterEntry
	maxEntries int
	ttl        time.Duration
}

func newFirebasePhoneLimiter() *firebasePhoneLimiter {
	return &firebasePhoneLimiter{
		byKey:      make(map[string]*firebaseLimiterEntry),
		maxEntries: 10000,
		ttl:        10 * time.Minute,
	}
}

func (l *firebasePhoneLimiter) allow(phone string) bool {
	phone = normalizePhoneKey(phone)
	if phone == "" {
		return true
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	e, ok := l.byKey[phone]
	if !ok {
		if len(l.byKey) >= l.maxEntries {
			for k, v := range l.byKey {
				if now.Sub(v.lastSeen) > l.ttl {
					delete(l.byKey, k)
				}
			}
		}
		if len(l.byKey) >= l.maxEntries {
			var oldestKey string
			var oldestTime time.Time
			for k, v := range l.byKey {
				if oldestKey == "" || v.lastSeen.Before(oldestTime) {
					oldestKey = k
					oldestTime = v.lastSeen
				}
			}
			if oldestKey != "" {
				delete(l.byKey, oldestKey)
			}
		}
		e = &firebaseLimiterEntry{
			limiter:  rate.NewLimiter(rate.Limit(10.0/60.0), 15),
			lastSeen: now,
		}
		l.byKey[phone] = e
	} else {
		e.lastSeen = now
	}
	return e.limiter.Allow()
}

// Allow implements auth.PhoneLimiter for the in-memory fallback.
func (l *firebasePhoneLimiter) Allow(_ context.Context, identity string) (bool, error) {
	return l.allow(identity), nil
}

func normalizePhoneKey(phone string) string {
	return strings.ToLower(strings.TrimSpace(phone))
}

type pgFirebasePhoneLimiter struct {
	bucket     rateBucketAllowance
	hmacSecret string
}

// NewFirebasePhoneLimiter returns a PostgreSQL-backed Firebase exchange limiter
// when pool is non-nil, or the bounded in-memory fallback when pool is nil (tests).
func NewFirebasePhoneLimiter(pool *pgxpool.Pool, hmacSecret string) auth.PhoneLimiter {
	if pool == nil {
		return newFirebasePhoneLimiter()
	}
	return &pgFirebasePhoneLimiter{
		bucket:     NewPGRateLimiter(pool),
		hmacSecret: hmacSecret,
	}
}

func (l *pgFirebasePhoneLimiter) bucketKey(identity string) string {
	norm := normalizePhoneKey(identity)
	mac := hmac.New(sha256.New, []byte(l.hmacSecret))
	mac.Write([]byte("firebase_exchange_limit:" + norm))
	return "fb_exch:" + hex.EncodeToString(mac.Sum(nil))
}

func (l *pgFirebasePhoneLimiter) Allow(ctx context.Context, identity string) (bool, error) {
	norm := normalizePhoneKey(identity)
	if norm == "" {
		return true, nil
	}
	return l.bucket.Allow(ctx, l.bucketKey(norm), firebaseExchangeRPS, firebaseExchangeBurst)
}

var defaultFirebasePhoneLimiter = newFirebasePhoneLimiter()

// DefaultFirebasePhoneLimiter is the package-level phone limiter instance for auth flows.
var DefaultFirebasePhoneLimiter = defaultFirebasePhoneLimiter
