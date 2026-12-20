package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

const (
	ContextClaimsKey = "claims"
	ContextTenantKey = "tenant"
)

// ClaimsFromContext extracts *Claims set by any auth middleware.
func ClaimsFromContext(c *gin.Context) (*Claims, bool) {
	v, ok := c.Get(ContextClaimsKey)
	if !ok {
		return nil, false
	}
	claims, ok := v.(*Claims)
	return claims, ok
}

// AttachRequestUserScope binds the verified user ID from JWT claims into the request context.
func AttachRequestUserScope(c *gin.Context, claims *Claims) {
	if claims == nil || c == nil || c.Request == nil || claims.UserID == uuid.Nil {
		return
	}
	c.Request = c.Request.WithContext(requestscope.WithUserID(c.Request.Context(), claims.UserID))
}

// AttachRequestPropertyScope binds the property ID from the verified token claims
// into the request context.
//
// It deliberately does NOT read X-Property-ID or property_id for any role. Owners
// may switch between properties, but that switch must be verified against the
// property store by ResolveOwnerPropertyScope (owner routes) before any handler
// runs. Trusting a request header here let an owner whose token carries no
// property_id read or write another property through routes that only call this
// middleware, such as the manager group.
func AttachRequestPropertyScope(c *gin.Context, claims *Claims) {
	if claims == nil || c == nil || c.Request == nil {
		return
	}
	if claims.PropertyID == nil || *claims.PropertyID == uuid.Nil {
		return
	}
	c.Request = c.Request.WithContext(requestscope.WithPropertyID(c.Request.Context(), *claims.PropertyID))
}

// AttachRequestTenantAndRoleScope binds the verified role and tenant ID (when present)
// from JWT claims into the request context for transaction-local PostgreSQL RLS scoping.
func AttachRequestTenantAndRoleScope(c *gin.Context, claims *Claims) {
	if claims == nil || c == nil || c.Request == nil {
		return
	}
	ctx := c.Request.Context()
	if claims.Role != "" {
		ctx = requestscope.WithRole(ctx, string(claims.Role))
	}
	if claims.TenantID != nil && *claims.TenantID != uuid.Nil {
		ctx = requestscope.WithTenantID(ctx, *claims.TenantID)
	}
	c.Request = c.Request.WithContext(ctx)
}

func requirePrivilegedMFA(c *gin.Context, claims *Claims) bool {
	if claims != nil && IsPrivilegedRole(claims.Role) && !claims.MFAVerified {
		apierr.Abort(c, http.StatusForbidden, "mfa verification required", apierr.CodeAuthMFARequired)
		return false
	}
	return true
}

// RequireManagerSensitiveMFA enforces live, database-verified TOTP step-up elevation
// on sensitive manager routes (expenses.post, expenses.void, refunds.request).
// Owners already satisfy mandatory global MFA; non-manager roles pass through.
// Fails closed with 503 if the MFA store is missing or unavailable, and 403 if
// elevation is missing or older than ManagerSensitiveMFAElevationTTL (15 minutes).
func RequireManagerSensitiveMFA(users UserLookup) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := ClaimsFromContext(c)
		if !ok {
			apierr.Abort(c, http.StatusUnauthorized, "unauthorized", apierr.CodeAuthUnauthorized)
			return
		}
		if claims.Role != domain.RoleManager {
			c.Next()
			return
		}
		if claims.FamilyID == nil || *claims.FamilyID == uuid.Nil {
			apierr.Abort(c, http.StatusForbidden, "mfa verification required", apierr.CodeAuthMFARequired)
			return
		}
		if users == nil {
			c.Header("Retry-After", "3")
			apierr.Abort(c, http.StatusServiceUnavailable, "service temporarily unavailable", apierr.Code("service.unavailable"))
			return
		}
		if freshChecker, ok := users.(MFAFreshElevationLookup); ok && freshChecker != nil {
			elevated, err := freshChecker.IsFamilyMFAElevatedWithin(c.Request.Context(), claims.UserID, *claims.FamilyID, ManagerSensitiveMFAElevationTTL)
			if err != nil {
				c.Header("Retry-After", "3")
				apierr.Abort(c, http.StatusServiceUnavailable, "service temporarily unavailable", apierr.Code("service.unavailable"))
				return
			}
			if !elevated {
				apierr.Abort(c, http.StatusForbidden, "mfa verification required", apierr.CodeAuthMFARequired)
				return
			}
			c.Next()
			return
		}
		mfaChecker, ok := users.(MFAElevationLookup)
		if !ok || mfaChecker == nil {
			c.Header("Retry-After", "3")
			apierr.Abort(c, http.StatusServiceUnavailable, "service temporarily unavailable", apierr.Code("service.unavailable"))
			return
		}
		elevated, err := mfaChecker.IsFamilyMFAElevated(c.Request.Context(), claims.UserID, *claims.FamilyID)
		if err != nil {
			c.Header("Retry-After", "3")
			apierr.Abort(c, http.StatusServiceUnavailable, "service temporarily unavailable", apierr.Code("service.unavailable"))
			return
		}
		if !elevated {
			apierr.Abort(c, http.StatusForbidden, "mfa verification required", apierr.CodeAuthMFARequired)
			return
		}
		c.Next()
	}
}

// RequirePreMFAAuthenticated validates the Bearer JWT and session family without requiring
// completed MFA, allowing privileged users to enroll or verify TOTP on /api/auth/mfa/*.
func RequirePreMFAAuthenticated(jwtSecret string, users UserLookup) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := authenticate(c, jwtSecret, users)
		if !ok {
			return
		}
		c.Set(ContextClaimsKey, claims)
		c.Next()
	}
}

// RequireOwner validates the Bearer JWT and requires role=owner.
func RequireOwner(jwtSecret string, users UserLookup) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := authenticate(c, jwtSecret, users)
		if !ok {
			return
		}
		if claims.Role != domain.RoleOwner {
			apierr.Abort(c, http.StatusForbidden, "forbidden", apierr.CodeAuthForbidden)
			return
		}
		if !requirePrivilegedMFA(c, claims) {
			return
		}
		c.Set(ContextClaimsKey, claims)
		c.Next()
	}
}

// RequirePlatformOps validates the Bearer JWT and requires role=platform_ops.
func RequirePlatformOps(jwtSecret string, users UserLookup) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := authenticate(c, jwtSecret, users)
		if !ok {
			return
		}
		if claims.Role != domain.RolePlatformOps {
			apierr.Abort(c, http.StatusForbidden, "forbidden", apierr.CodeAuthForbidden)
			return
		}
		if !requirePrivilegedMFA(c, claims) {
			return
		}
		c.Set(ContextClaimsKey, claims)
		c.Next()
	}
}

// RequireManagerOrOwner validates the Bearer JWT and requires role=owner or role=manager.
func RequireManagerOrOwner(jwtSecret string, users UserLookup) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := authenticate(c, jwtSecret, users)
		if !ok {
			return
		}
		if claims.Role != domain.RoleOwner && claims.Role != domain.RoleManager {
			apierr.Abort(c, http.StatusForbidden, "forbidden", apierr.CodeAuthForbidden)
			return
		}
		if !requirePrivilegedMFA(c, claims) {
			return
		}
		c.Set(ContextClaimsKey, claims)
		c.Next()
	}
}

// RequireOwnerOrManagerOrTenant validates the Bearer JWT and accepts any
// authenticated property role (owner, manager, tenant).
func RequireOwnerOrManagerOrTenant(jwtSecret string, users UserLookup) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := authenticate(c, jwtSecret, users)
		if !ok {
			return
		}
		if claims.Role != domain.RoleOwner && claims.Role != domain.RoleManager && claims.Role != domain.RoleTenant {
			apierr.Abort(c, http.StatusForbidden, "forbidden", apierr.CodeAuthForbidden)
			return
		}
		if !requirePrivilegedMFA(c, claims) {
			return
		}
		c.Set(ContextClaimsKey, claims)
		c.Next()
	}
}

// RequireAuthenticatedRole validates the Bearer JWT and accepts any
// authenticated application role (owner, manager, tenant, platform_ops).
func RequireAuthenticatedRole(jwtSecret string, users UserLookup) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := authenticate(c, jwtSecret, users)
		if !ok {
			return
		}
		switch claims.Role {
		case domain.RoleOwner, domain.RoleManager, domain.RoleTenant, domain.RolePlatformOps:
			if !requirePrivilegedMFA(c, claims) {
				return
			}
			c.Set(ContextClaimsKey, claims)
			c.Next()
		default:
			apierr.Abort(c, http.StatusForbidden, "forbidden", apierr.CodeAuthForbidden)
		}
	}
}

// RequireTenantLinkedIfTenant rejects pending-join tenants (role=tenant with nil/zero
// TenantID) on shared application routes that require an onboarded tenant profile.
// Non-tenant roles and linked tenants pass through.
func RequireTenantLinkedIfTenant() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := ClaimsFromContext(c)
		if !ok || claims.Role != domain.RoleTenant {
			c.Next()
			return
		}
		if claims.TenantID == nil || *claims.TenantID == uuid.Nil {
			apierr.Abort(c, http.StatusForbidden, "complete your profile to continue", apierr.CodeAuthProfileIncomplete)
			return
		}
		c.Next()
	}
}

// RequireActiveTenantIfTenant enforces live tenant.CanSignIn() on shared
// owner/manager/tenant routes when the caller is a tenant, ensuring vacated
// tenants cannot access /api/search, /api/notifications, /api/me/preferences,
// or /api/auth/* with an unexpired access token.
func RequireActiveTenantIfTenant(tenantRepo TenantRepository) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := ClaimsFromContext(c)
		if !ok || claims.Role != domain.RoleTenant || claims.TenantID == nil {
			c.Next()
			return
		}
		if tenantRepo == nil {
			if gin.Mode() == gin.TestMode && testing.Testing() {
				c.Next()
				return
			}
			c.Header("Retry-After", "3")
			apierr.Abort(c, http.StatusServiceUnavailable, "service temporarily unavailable", apierr.Code("service.unavailable"))
			return
		}
		tenant, ok := verifyActiveTenant(c, tenantRepo, claims)
		if !ok {
			return
		}
		c.Set(ContextTenantKey, tenant)
		c.Next()
	}
}

// RequireTenant validates the Bearer JWT, requires role=tenant, and checks live
// tenant.status is active or pending_allocation via TenantRepo.GetByID.
// Vacated tenants get 403 "access revoked" — a 30-day JWT alone is not enough.
func RequireTenant(jwtSecret string, tenantRepo TenantRepository, users UserLookup) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := authenticate(c, jwtSecret, users)
		if !ok {
			return
		}
		if claims.Role != domain.RoleTenant {
			apierr.Abort(c, http.StatusForbidden, "forbidden", apierr.CodeAuthForbidden)
			return
		}
		tenant, ok := verifyActiveTenant(c, tenantRepo, claims)
		if !ok {
			return
		}
		c.Set(ContextClaimsKey, claims)
		c.Set(ContextTenantKey, tenant)
		c.Next()
	}
}

func verifyActiveTenant(c *gin.Context, tenantRepo TenantRepository, claims *Claims) (*domain.Tenant, bool) {
	if claims.TenantID == nil {
		apierr.Abort(c, http.StatusForbidden, "complete your profile to continue", apierr.CodeAuthProfileIncomplete)
		return nil, false
	}
	tenantID := *claims.TenantID
	forceAuthoritative := c.GetBool("auth.authoritative") || isFinancialMutation(c) || ArePositiveAuthCachesDisabled()
	var tenant *domain.Tenant
	var cacheHit bool
	if !forceAuthoritative {
		tenant, cacheHit = getCachedTenant(tenantID)
	}
	if !cacheHit {
		var err error
		tenant, err = tenantRepo.GetByID(c.Request.Context(), tenantID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				apierr.Abort(c, http.StatusForbidden, "access revoked", apierr.CodeAuthAccessRevoked)
				return nil, false
			}
			c.Header("Retry-After", "3")
			apierr.Abort(c, http.StatusServiceUnavailable, "service temporarily unavailable", apierr.Code("service.unavailable"))
			return nil, false
		}
		if !ArePositiveAuthCachesDisabled() {
			setCachedTenant(tenantID, tenant)
		}
	}
	switch tenant.Status {
	case domain.TenantStatusActive, domain.TenantStatusPendingAllocation:
		return tenant, true
	default:
		InvalidateTenantCache(tenantID)
		apierr.Abort(c, http.StatusForbidden, "access revoked", apierr.CodeAuthAccessRevoked)
		return nil, false
	}
}

// RequirePendingJoin allows a tenant JWT that is not yet linked to a tenant row (invite wait).
func RequirePendingJoin(jwtSecret string, users UserLookup) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set("auth.authoritative", true)
		claims, ok := authenticate(c, jwtSecret, users)
		if !ok {
			return
		}
		if claims.Role != domain.RoleTenant {
			apierr.Abort(c, http.StatusForbidden, "forbidden", apierr.CodeAuthForbidden)
			return
		}
		if claims.TenantID != nil {
			apierr.Abort(c, http.StatusForbidden, "already activated", apierr.CodeAuthAlreadyActivated)
			return
		}
		if claims.PropertyID == nil {
			apierr.Abort(c, http.StatusForbidden, "forbidden", apierr.CodeAuthForbidden)
			return
		}
		if users != nil {
			u, err := users.GetByID(c.Request.Context(), claims.UserID)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					apierr.Abort(c, http.StatusForbidden, "access revoked", apierr.CodeAuthAccessRevoked)
					return
				}
				c.Header("Retry-After", "3")
				apierr.Abort(c, http.StatusServiceUnavailable, "service temporarily unavailable", apierr.Code("service.unavailable"))
				return
			}
			if u == nil || u.IsDisabled() {
				apierr.Abort(c, http.StatusForbidden, "access revoked", apierr.CodeAuthAccessRevoked)
				return
			}
			if u.TenantID != nil {
				apierr.Abort(c, http.StatusForbidden, "already activated", apierr.CodeAuthAlreadyActivated)
				return
			}
		}
		c.Set(ContextClaimsKey, claims)
		c.Next()
	}
}

func authenticate(c *gin.Context, jwtSecret string, users UserLookup) (*Claims, bool) {
	header := c.GetHeader("Authorization")
	if header == "" || !strings.HasPrefix(header, "Bearer ") {
		apierr.Abort(c, http.StatusUnauthorized, "missing bearer token", apierr.CodeAuthMissingToken)
		return nil, false
	}
	raw := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
	claims, err := VerifyToken(jwtSecret, raw)
	if err != nil {
		apierr.Abort(c, http.StatusUnauthorized, "invalid token", apierr.CodeAuthInvalidToken)
		return nil, false
	}
	AttachRequestUserScope(c, claims)
	AttachRequestPropertyScope(c, claims)
	AttachRequestTenantAndRoleScope(c, claims)
	if !sessionStillValid(c, users, claims) {
		return nil, false
	}
	return claims, true
}

var positiveAuthCachesDisabled atomic.Bool

// SetPositiveAuthCachesDisabled controls whether process-local positive auth caches
// (token version, active session family, tenant status, and manager capability caches)
// are bypassed. Multi-replica deployments must disable these caches at startup.
func SetPositiveAuthCachesDisabled(disabled bool) {
	positiveAuthCachesDisabled.Store(disabled)
}

// ArePositiveAuthCachesDisabled reports whether process-local positive auth caches are bypassed.
func ArePositiveAuthCachesDisabled() bool {
	return positiveAuthCachesDisabled.Load()
}

type tokenVersionHit struct {
	version    int
	hasSnap    bool
	role       domain.Role
	propertyID *uuid.UUID
	tenantID   *uuid.UUID
	disabled   bool
	expiresAt  time.Time
}

var (
	tokenVersionMu    sync.RWMutex
	tokenVersionCache = make(map[uuid.UUID]tokenVersionHit)
)

// tokenVersionCacheTTL bounds how long a revoked access token keeps working
// after RevokeUserSessions / InvalidateTokenVersionCache is called elsewhere
// in the process. This is a deliberate latency-vs-load tradeoff, not an
// oversight: a 30s window means a force-logged-out user (password/session
// reset, fraud action) can keep making authenticated calls for up to 30s
// after revocation, in exchange for not hitting the users table on every
// request. Acceptable for this domain (PG tenant management, not a
// payments-authorization check) because money-moving actions (payout
// approval) sit behind a separate step-up OTP, not this cache. If a
// requirement ever needs sub-second revocation (e.g. a stolen-device kill
// switch), InvalidateTokenVersionCache already exists for an immediate,
// call-site-triggered eviction — shrinking the TTL is the wrong lever since
// it just trades latency back in for every request, not only revoked ones.
//
// Deployment topology and revocation latency:
//   - Single instance with AUTH_CACHE_MODE=local (AUTH_API_REPLICA_COUNT=1):
//     positive caches bound staleness by tokenVersionCacheTTL (30s), tenantCacheTTL (30s),
//     and activeFamilyCacheTTL (10s); local revocations evict immediately.
//   - Multiple instances (AUTH_API_REPLICA_COUNT > 1) or AUTH_CACHE_MODE=disabled:
//     SetPositiveAuthCachesDisabled(true) bypasses all process-local positive caches so
//     every relevant request performs an authoritative primary-DB lookup (zero cross-instance
//     staleness). Startup validation rejects AUTH_API_REPLICA_COUNT > 1 with local caches.
//   - Database unavailable: all authoritative checks fail closed with HTTP 503.
const tokenVersionCacheTTL = 30 * time.Second

// InvalidateTokenVersionCache evicts the cached token version for a user so
// subsequent requests force a fresh DB lookup.
func InvalidateTokenVersionCache(userID uuid.UUID) {
	tokenVersionMu.Lock()
	delete(tokenVersionCache, userID)
	tokenVersionMu.Unlock()
}

// ResetTokenVersionCache clears all cached token versions (primarily for testing).
func ResetTokenVersionCache() {
	tokenVersionMu.Lock()
	tokenVersionCache = make(map[uuid.UUID]tokenVersionHit)
	tokenVersionMu.Unlock()
}

var (
	revokedFamilyMu    sync.RWMutex
	revokedFamilyCache = make(map[uuid.UUID]time.Time)

	activeFamilyMu       sync.RWMutex
	activeFamilyCache    = make(map[uuid.UUID]time.Time)
	activeFamilyCacheTTL = 10 * time.Second
)

// InvalidateFamily records a revoked token family so that any outstanding
// 15-minute access token carrying this family_id is immediately rejected
// by sessionStillValid with 403 Forbidden (CodeAuthAccessRevoked).
func InvalidateFamily(familyID uuid.UUID) {
	if familyID == uuid.Nil {
		return
	}
	InvalidateActiveFamilyCache(familyID)
	revokedFamilyMu.Lock()
	revokedFamilyCache[familyID] = time.Now().Add(AccessTokenTTL)
	revokedFamilyMu.Unlock()
}

// InvalidateActiveFamilyCache removes a family from the positive activity cache.
func InvalidateActiveFamilyCache(familyID uuid.UUID) {
	if familyID == uuid.Nil {
		return
	}
	activeFamilyMu.Lock()
	delete(activeFamilyCache, familyID)
	activeFamilyMu.Unlock()
}

// IsFamilyCachedActive checks whether the family was verified active in the database within activeFamilyCacheTTL.
func IsFamilyCachedActive(familyID uuid.UUID) bool {
	if familyID == uuid.Nil || ArePositiveAuthCachesDisabled() {
		return false
	}
	activeFamilyMu.RLock()
	expiresAt, ok := activeFamilyCache[familyID]
	activeFamilyMu.RUnlock()
	return ok && time.Now().Before(expiresAt)
}

// SetFamilyCachedActive marks a family active in memory for activeFamilyCacheTTL.
func SetFamilyCachedActive(familyID uuid.UUID) {
	if familyID == uuid.Nil || ArePositiveAuthCachesDisabled() {
		return
	}
	activeFamilyMu.Lock()
	activeFamilyCache[familyID] = time.Now().Add(activeFamilyCacheTTL)
	activeFamilyMu.Unlock()
}

// IsFamilyRevoked checks whether the given family_id has been explicitly revoked.
func IsFamilyRevoked(familyID uuid.UUID) bool {
	if familyID == uuid.Nil {
		return false
	}
	revokedFamilyMu.RLock()
	expiresAt, ok := revokedFamilyCache[familyID]
	revokedFamilyMu.RUnlock()
	if !ok {
		return false
	}
	if time.Now().Before(expiresAt) {
		return true
	}
	revokedFamilyMu.Lock()
	delete(revokedFamilyCache, familyID)
	revokedFamilyMu.Unlock()
	return false
}

// ResetRevokedFamilyCache clears all cached revoked family IDs (primarily for testing).
func ResetRevokedFamilyCache() {
	revokedFamilyMu.Lock()
	revokedFamilyCache = make(map[uuid.UUID]time.Time)
	revokedFamilyMu.Unlock()
	activeFamilyMu.Lock()
	activeFamilyCache = make(map[uuid.UUID]time.Time)
	activeFamilyMu.Unlock()
}

func cloneUUIDPtr(p *uuid.UUID) *uuid.UUID {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func uuidPtrEqual(a, b *uuid.UUID) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func identityMatchesClaims(role domain.Role, propertyID, tenantID *uuid.UUID, disabled bool, claims *Claims) bool {
	if disabled || claims == nil {
		return false
	}
	return role == claims.Role &&
		uuidPtrEqual(propertyID, claims.PropertyID) &&
		uuidPtrEqual(tenantID, claims.TenantID)
}

func getCachedTokenVersion(userID uuid.UUID) (tokenVersionHit, bool) {
	tokenVersionMu.RLock()
	hit, ok := tokenVersionCache[userID]
	tokenVersionMu.RUnlock()
	if ok && time.Now().Before(hit.expiresAt) {
		return hit, true
	}
	return tokenVersionHit{}, false
}

func setCachedTokenVersion(userID uuid.UUID, version int) {
	tokenVersionMu.Lock()
	tokenVersionCache[userID] = tokenVersionHit{
		version:   version,
		expiresAt: time.Now().Add(tokenVersionCacheTTL),
	}
	tokenVersionMu.Unlock()
}

func setCachedUserIdentity(u *domain.User) {
	if u == nil {
		return
	}
	tokenVersionMu.Lock()
	tokenVersionCache[u.ID] = tokenVersionHit{
		version:    tokenVersionOf(u),
		hasSnap:    true,
		role:       u.Role,
		propertyID: cloneUUIDPtr(u.PropertyID),
		tenantID:   cloneUUIDPtr(u.TenantID),
		disabled:   u.IsDisabled(),
		expiresAt:  time.Now().Add(tokenVersionCacheTTL),
	}
	tokenVersionMu.Unlock()
}

type tenantCacheHit struct {
	tenant    *domain.Tenant
	expiresAt time.Time
}

var (
	tenantCacheMu sync.RWMutex
	tenantCache   = make(map[uuid.UUID]tenantCacheHit)
)

// tenantCacheTTL is the same deliberate tradeoff as tokenVersionCacheTTL
// above, applied to tenant.status reads in RequireTenant: a tenant marked
// `vacated` can keep hitting tenant routes for up to 30s before the cache
// expires or InvalidateTenantCache is called explicitly (e.g. from the
// vacate handler). Kept equal to tokenVersionCacheTTL so both caches expire
// together and this window has one documented value, not two.
const tenantCacheTTL = 30 * time.Second

// InvalidateTenantCache evicts the cached tenant for an ID so subsequent requests force a fresh DB lookup.
func InvalidateTenantCache(tenantID uuid.UUID) {
	tenantCacheMu.Lock()
	delete(tenantCache, tenantID)
	tenantCacheMu.Unlock()
}

// ResetTenantCache clears all cached tenants (primarily for testing).
func ResetTenantCache() {
	tenantCacheMu.Lock()
	tenantCache = make(map[uuid.UUID]tenantCacheHit)
	tenantCacheMu.Unlock()
}

func getCachedTenant(tenantID uuid.UUID) (*domain.Tenant, bool) {
	tenantCacheMu.RLock()
	hit, ok := tenantCache[tenantID]
	tenantCacheMu.RUnlock()
	if ok && time.Now().Before(hit.expiresAt) {
		return hit.tenant, true
	}
	return nil, false
}

func setCachedTenant(tenantID uuid.UUID, tenant *domain.Tenant) {
	tenantCacheMu.Lock()
	tenantCache[tenantID] = tenantCacheHit{
		tenant:    tenant,
		expiresAt: time.Now().Add(tenantCacheTTL),
	}
	tenantCacheMu.Unlock()
}

// StartCacheSweeper launches a background goroutine that periodically evicts expired
// entries from tokenVersionCache and tenantCache, bounding memory to O(active sessions).
func StartCacheSweeper(ctx context.Context, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				sweepExpiredCaches(now)
			}
		}
	}()
}

func sweepExpiredCaches(now time.Time) {
	tokenVersionMu.Lock()
	for k, v := range tokenVersionCache {
		if now.After(v.expiresAt) {
			delete(tokenVersionCache, k)
		}
	}
	tokenVersionMu.Unlock()

	tenantCacheMu.Lock()
	for k, v := range tenantCache {
		if now.After(v.expiresAt) {
			delete(tenantCache, k)
		}
	}
	tenantCacheMu.Unlock()

	revokedFamilyMu.Lock()
	for k, exp := range revokedFamilyCache {
		if now.After(exp) {
			delete(revokedFamilyCache, k)
		}
	}
	revokedFamilyMu.Unlock()

	activeFamilyMu.Lock()
	for k, exp := range activeFamilyCache {
		if now.After(exp) {
			delete(activeFamilyCache, k)
		}
	}
	activeFamilyMu.Unlock()
}

// isFinancialMutation returns true if the incoming HTTP request executes a money-moving,
// identity/KYC, membership, role, or access-control state mutation that must bypass
// process-local positive auth caches and validate against the live database.
func isFinancialMutation(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	m := c.Request.Method
	p := c.Request.URL.Path
	if m == http.MethodGet || m == http.MethodHead {
		return strings.Contains(p, "/kyc") ||
			strings.HasSuffix(p, "/id-photo") ||
			strings.HasSuffix(p, "/export") ||
			strings.Contains(p, "/platform/") ||
			strings.Contains(p, "/auth/sessions") ||
			strings.Contains(p, "/bank-accounts") ||
			strings.Contains(p, "/payouts") ||
			strings.Contains(p, "/refund") ||
			strings.Contains(p, "/finance/") ||
			strings.Contains(p, "/managers") ||
			strings.Contains(p, "/staff")
	}
	if m != http.MethodPost && m != http.MethodPut && m != http.MethodPatch && m != http.MethodDelete {
		return false
	}
	return strings.Contains(p, "/finance/") ||
		strings.Contains(p, "/pay") ||
		strings.Contains(p, "/payouts") ||
		strings.Contains(p, "/refund") ||
		strings.Contains(p, "/vacate") ||
		strings.Contains(p, "/capital") ||
		strings.Contains(p, "/expenses") ||
		strings.Contains(p, "/budgets") ||
		strings.Contains(p, "/kyc") ||
		strings.Contains(p, "/join-requests/") ||
		strings.Contains(p, "/managers") ||
		strings.Contains(p, "/slot-invites") ||
		strings.Contains(p, "/waitlist/") ||
		strings.Contains(p, "/staff") ||
		strings.Contains(p, "/auth/revoke-sessions") ||
		strings.Contains(p, "/auth/sessions") ||
		strings.Contains(p, "/properties/") ||
		strings.Contains(p, "/tenants/") ||
		strings.Contains(p, "/departures/") ||
		strings.Contains(p, "/settlements/") ||
		strings.Contains(p, "/bank-accounts")
}

// SetAuthoritativeAuth forces the authentication middleware to perform a live, authoritative
// database lookup for the token version and session family, bypassing in-memory caches.
func SetAuthoritativeAuth(c *gin.Context) {
	if c != nil {
		c.Set("auth.authoritative", true)
	}
}

// RequireAuthoritativeAuth is a middleware that marks the request as requiring real-time
// authoritative database authentication validation.
func RequireAuthoritativeAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		SetAuthoritativeAuth(c)
		c.Next()
	}
}

func sessionStillValid(c *gin.Context, users UserLookup, claims *Claims) bool {
	forceAuthoritative := ArePositiveAuthCachesDisabled()
	if c != nil {
		forceAuthoritative = forceAuthoritative || c.GetBool("auth.authoritative") || isFinancialMutation(c)
	}

	if claims.FamilyID == nil || *claims.FamilyID == uuid.Nil {
		// Legacy/unit-test tokens without a session family are permitted only inside
		// Go test runs under gin.TestMode; production/staging always require a family_id.
		if !(gin.Mode() == gin.TestMode && testing.Testing()) {
			apierr.Abort(c, http.StatusUnauthorized, "access revoked", apierr.CodeAuthAccessRevoked)
			return false
		}
	}

	if claims.FamilyID != nil && *claims.FamilyID != uuid.Nil {
		// Fast path in-memory check
		if IsFamilyRevoked(*claims.FamilyID) {
			apierr.Abort(c, http.StatusUnauthorized, "access revoked", apierr.CodeAuthAccessRevoked)
			return false
		}

		// Positive in-memory cache check (bypassed on authoritative requests)
		if forceAuthoritative || !IsFamilyCachedActive(*claims.FamilyID) {
			// Durable database session-family lookup if configured
			if users != nil {
				checker, ok := users.(SessionFamilyChecker)
				if !ok || checker == nil {
					// Server wiring failure — do NOT falsely report 401 auth.accessRevoked.
					slog.Error("ALERT: authoritative request missing SessionFamilyChecker on UserLookup",
						"user_id", claims.UserID,
						"role", claims.Role,
					)
					c.Header("Retry-After", "3")
					apierr.Abort(c, http.StatusServiceUnavailable, "service temporarily unavailable", apierr.Code("service.unavailable"))
					return false
				}

				active, err := checker.IsFamilyActive(c.Request.Context(), *claims.FamilyID)
				if err != nil {
					c.Header("Retry-After", "3")
					apierr.Abort(c, http.StatusServiceUnavailable, "service temporarily unavailable", apierr.Code("service.unavailable"))
					return false
				}
				if !active {
					InvalidateFamily(*claims.FamilyID)
					apierr.Abort(c, http.StatusUnauthorized, "access revoked", apierr.CodeAuthAccessRevoked)
					return false
				}
				SetFamilyCachedActive(*claims.FamilyID)
			}
			if IsPrivilegedRole(claims.Role) && claims.MFAVerified && forceAuthoritative {
				if users != nil {
					mfaChecker, ok := users.(MFAElevationLookup)
					if !ok || mfaChecker == nil {
						// Server wiring failure — do NOT falsely report missing MFA elevation.
						slog.Error("ALERT: privileged authoritative request missing MFAElevationLookup on UserLookup",
							"user_id", claims.UserID,
							"role", claims.Role,
						)
						c.Header("Retry-After", "3")
						apierr.Abort(c, http.StatusServiceUnavailable, "service temporarily unavailable", apierr.Code("service.unavailable"))
						return false
					}
					elevated, merr := mfaChecker.IsFamilyMFAElevated(c.Request.Context(), claims.UserID, *claims.FamilyID)
					if merr != nil {
						c.Header("Retry-After", "3")
						apierr.Abort(c, http.StatusServiceUnavailable, "service temporarily unavailable", apierr.Code("service.unavailable"))
						return false
					}
					if !elevated {
						apierr.Abort(c, http.StatusForbidden, "mfa verification required", apierr.CodeAuthMFARequired)
						return false
					}
				}
			}
		}
	}

	if users == nil {
		if gin.Mode() == gin.TestMode && testing.Testing() {
			return true
		}
		slog.Error("ALERT: sessionStillValid invoked with nil UserRepository in non-test mode")
		apierr.Abort(c, http.StatusInternalServerError, "authentication service unavailable", apierr.CodeAuthForbidden)
		return false
	}

	claimTV := claims.TokenVersion
	if claimTV < DefaultTokenVersion {
		claimTV = DefaultTokenVersion
	}

	// Bypass in-memory identity/token-version cache on authoritative or financial mutating requests
	if !forceAuthoritative {
		if hit, ok := getCachedTokenVersion(claims.UserID); ok {
			if claimTV < hit.version {
				apierr.Abort(c, http.StatusForbidden, "access revoked", apierr.CodeAuthAccessRevoked)
				return false
			}
			if hit.hasSnap && !identityMatchesClaims(hit.role, hit.propertyID, hit.tenantID, hit.disabled, claims) {
				apierr.Abort(c, http.StatusForbidden, "access revoked", apierr.CodeAuthAccessRevoked)
				return false
			}
			return true
		}
	}

	u, err := users.GetByID(c.Request.Context(), claims.UserID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			apierr.Abort(c, http.StatusForbidden, "access revoked", apierr.CodeAuthAccessRevoked)
			return false
		}
		c.Header("Retry-After", "3")
		apierr.Abort(c, http.StatusServiceUnavailable, "service temporarily unavailable", apierr.Code("service.unavailable"))
		return false
	}
	if u == nil || u.IsDisabled() {
		apierr.Abort(c, http.StatusForbidden, "access revoked", apierr.CodeAuthAccessRevoked)
		return false
	}
	live := tokenVersionOf(u)
	if claimTV < live || !identityMatchesClaims(u.Role, u.PropertyID, u.TenantID, u.IsDisabled(), claims) {
		apierr.Abort(c, http.StatusForbidden, "access revoked", apierr.CodeAuthAccessRevoked)
		return false
	}
	if !ArePositiveAuthCachesDisabled() {
		setCachedUserIdentity(u)
	}
	return true
}
