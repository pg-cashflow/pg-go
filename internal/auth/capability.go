package auth

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// CapabilityChecker reads active manager grants.
type CapabilityChecker interface {
	HasActive(ctx context.Context, propertyID, userID uuid.UUID, capability string) (bool, error)
}

type capHit struct {
	ok bool
	at time.Time
}

const (
	capabilityCacheTTL        = 30 * time.Second
	maxCapabilityCacheEntries = 1024
)

// IsSensitiveCapability returns true for sensitive capabilities that must bypass
// replica-local in-memory caching to ensure immediate revocation propagation.
//
// The 5 sensitive capabilities are:
//   - refunds.request
//   - refunds.issue
//   - expenses.post
//   - expenses.void
//   - kyc.documents.review
func IsSensitiveCapability(cap string) bool {
	switch cap {
	case "refunds.request", "refunds.issue", "expenses.post", "expenses.void", "kyc.documents.review":
		return true
	default:
		return false
	}
}

// RequireAnyCapability allows the owner. A manager must hold at least one of the named grants.
// A nil checker fails closed with HTTP 503 for managers. cmd/server always sets a checker.
// Database errors fail closed with HTTP 503. Low-risk grants are cached in process-local
// memory for up to 30 seconds (single-instance launch assumption; horizontal scaling
// requires shared invalidation such as Redis Pub/Sub or PostgreSQL LISTEN/NOTIFY, or
// authoritative database reads).
// All 5 sensitive capabilities ("refunds.request", "refunds.issue", "expenses.post",
// "expenses.void", "kyc.documents.review") always bypass caching.
func RequireAnyCapability(checker CapabilityChecker, caps ...string) gin.HandlerFunc {
	return requireCapabilityInternal(checker, false, caps...)
}

// RequireFreshCapability enforces fresh authorization directly against the capability store
// without consulting or populating any replica-local memory cache.
func RequireFreshCapability(checker CapabilityChecker, caps ...string) gin.HandlerFunc {
	return requireCapabilityInternal(checker, true, caps...)
}

func requireCapabilityInternal(checker CapabilityChecker, forceFresh bool, caps ...string) gin.HandlerFunc {
	var mu sync.Mutex
	cache := make(map[string]capHit)
	return func(c *gin.Context) {
		claims, ok := ClaimsFromContext(c)
		if !ok {
			apierr.Abort(c, http.StatusUnauthorized, "unauthorized", apierr.CodeAuthUnauthorized)
			return
		}
		if claims.Role == domain.RoleOwner {
			c.Next()
			return
		}
		if claims.Role != domain.RoleManager || claims.PropertyID == nil {
			apierr.Abort(c, http.StatusForbidden, "forbidden", apierr.CodeAuthForbidden)
			return
		}
		if checker == nil {
			apierr.Abort(c, http.StatusServiceUnavailable, "capability store unavailable", apierr.CodeAuthForbidden)
			return
		}

		now := time.Now()
		var allowed bool
		for _, cap := range caps {
			isFresh := forceFresh || IsSensitiveCapability(cap) || ArePositiveAuthCachesDisabled()
			key := claims.PropertyID.String() + "|" + claims.UserID.String() + "|" + cap

			if !isFresh {
				mu.Lock()
				hit, found := cache[key]
				if found && now.Sub(hit.at) < capabilityCacheTTL {
					mu.Unlock()
					if hit.ok {
						allowed = true
						break
					}
					continue
				}
				mu.Unlock()
			}

			hasCap, err := checker.HasActive(c.Request.Context(), *claims.PropertyID, claims.UserID, cap)
			if err != nil {
				apierr.Abort(c, http.StatusServiceUnavailable, "capability lookup failed", apierr.CodeAuthForbidden)
				return
			}

			if !isFresh {
				mu.Lock()
				if len(cache) >= maxCapabilityCacheEntries {
					for k, v := range cache {
						if now.Sub(v.at) >= capabilityCacheTTL {
							delete(cache, k)
						}
					}
					if len(cache) >= maxCapabilityCacheEntries {
						var oldestKey string
						var oldestTime time.Time
						first := true
						for k, v := range cache {
							if first || v.at.Before(oldestTime) {
								oldestKey = k
								oldestTime = v.at
								first = false
							}
						}
						if !first {
							delete(cache, oldestKey)
						}
					}
				}
				cache[key] = capHit{ok: hasCap, at: now}
				mu.Unlock()
			}

			if hasCap {
				allowed = true
				break
			}
		}

		if !allowed {
			apierr.Abort(c, http.StatusForbidden, "forbidden", apierr.CodeAuthCapabilityDenied)
			return
		}
		c.Next()
	}
}

// RequireCapability allows the owner. A manager must hold the named grant.
func RequireCapability(cap string, checker CapabilityChecker) gin.HandlerFunc {
	return RequireAnyCapability(checker, cap)
}
