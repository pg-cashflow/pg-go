package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/pg-cashflow/pg-go/internal/auth"
)

func registerAPIRoutes(r *gin.Engine, d Deps, h *Handlers, health gin.HandlerFunc) {
	api := r.Group("/api", NoStoreAPI())
	api.GET("/healthz", health)
	// External calendar readers (Apple/Google Calendar) cannot send Firebase App Check headers.
	// This route is authenticated by a property-scoped revocable feed token and rate-limited via PostgreSQL.
	api.GET("/owner/calendar.ics", h.IPRateLimit(60.0/60, 20), h.OwnerCalendarICS)
	api.Use(RequireAppCheck(d.AppCheckVerifier, d.AppCheckRequired))
	api.GET("/push/vapid-public-key", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"public_key": d.VAPIDPublicKey})
	})
	api.GET("/join/invite/:code", h.IPRateLimit(60.0/60, 100), h.LookupInvite)

	// RequireSameOrigin is defense-in-depth behind SameSite=Strict cookies.
	// It rejects browser-initiated cross-origin POSTs without preventing
	// legitimate non-browser clients (native app, curl) that send no Origin.
	sameOrigin := RequireSameOrigin(d.CORSAllowedOrigins)
	api.POST("/auth/firebase", sameOrigin, h.IPRateLimit(120.0/60, 300), h.FirebaseAuth)
	api.POST("/auth/refresh", sameOrigin, h.CookieOrIPRateLimit(RefreshCookieName, 30.0/60, 60), h.AuthRefresh)
	api.POST("/auth/logout", sameOrigin, h.CookieOrIPRateLimit(RefreshCookieName, 10.0/60, 5), h.AuthLogout)
	sharedAuth := []gin.HandlerFunc{
		auth.RequireAuthoritativeAuth(),
		auth.RequireAuthenticatedRole(d.JWTSecret, d.AuthUserRepo),
		auth.RequireActiveTenantIfTenant(d.AuthTenantRepo),
	}
	// Session and identity endpoints use the PostgreSQL-backed user/IP limiter
	// when a database pool is configured, so edge limits remain consistent across
	// server instances. Auth middleware runs first to key authenticated requests
	// by user rather than by shared carrier/NAT IP.
	api.POST("/auth/revoke-sessions", append(sharedAuth, h.UserOrIPRateLimit(3.0/60, 3), h.RevokeSessions)...)
	api.GET("/auth/sessions", append(sharedAuth, h.UserOrIPRateLimit(30.0/60, 10), h.GetActiveSessions)...)
	api.DELETE("/auth/sessions/:id", append(sharedAuth, h.UserOrIPRateLimit(6.0/60, 3), h.DeleteSession)...)
	api.GET("/auth/identities", append(sharedAuth, h.UserOrIPRateLimit(30.0/60, 10), h.ListAuthIdentities)...)
	api.POST("/auth/identities/link", append(sharedAuth, h.UserOrIPRateLimit(3.0/60, 3), h.LinkAuthIdentity)...)
	api.POST("/auth/identities/merge", append(sharedAuth, h.UserOrIPRateLimit(3.0/60, 3), h.MergeAuthIdentity)...)

	preMFAAuth := []gin.HandlerFunc{
		auth.RequireAuthoritativeAuth(),
		auth.RequirePreMFAAuthenticated(d.JWTSecret, d.AuthUserRepo),
	}
	api.GET("/auth/mfa/status", append(preMFAAuth, h.UserOrIPRateLimit(30.0/60, 10), h.MFAStatus)...)
	api.POST("/auth/mfa/enroll", append(preMFAAuth, sameOrigin, h.UserOrIPRateLimit(5.0/60, 3), h.MFAEnrollBegin)...)
	api.POST("/auth/mfa/enroll/confirm", append(preMFAAuth, sameOrigin, h.UserOrIPRateLimit(5.0/60, 5), h.MFAEnrollConfirm)...)
	api.POST("/auth/mfa/verify", append(preMFAAuth, sameOrigin, h.UserOrIPRateLimit(5.0/60, 5), h.MFAVerify)...)
	api.POST("/auth/mfa/recovery", append(preMFAAuth, sameOrigin, h.UserOrIPRateLimit(5.0/60, 5), h.MFARecovery)...)

	pending := api.Group("/join", auth.RequirePendingJoin(d.JWTSecret, d.AuthUserRepo))
	{
		pending.GET("/me", h.JoinMe)
		pending.POST("", h.JoinProfile)
		pending.POST("/waitlist", h.JoinWaitlist)
		pending.POST("/waitlist/accept", h.JoinWaitlistAccept)
	}

	owner := api.Group("/owner", auth.RequireOwner(d.JWTSecret, d.AuthUserRepo), h.ResolveOwnerPropertyScope())
	ownerAuth := api.Group("/owner", auth.RequireAuthoritativeAuth(), auth.RequireOwner(d.JWTSecret, d.AuthUserRepo), h.ResolveOwnerPropertyScope())
	registerOwnerRoutes(owner, ownerAuth, h)

	manager := api.Group("/manager", auth.RequireManagerOrOwner(d.JWTSecret, d.AuthUserRepo), h.ResolveOwnerPropertyScope())
	managerAuth := api.Group("/manager", auth.RequireAuthoritativeAuth(), auth.RequireManagerOrOwner(d.JWTSecret, d.AuthUserRepo), h.ResolveOwnerPropertyScope())
	registerManagerRoutes(manager, managerAuth, d, h)

	tenant := api.Group("/tenant", auth.RequireTenant(d.JWTSecret, d.AuthTenantRepo, d.AuthUserRepo))
	tenantAuth := api.Group("/tenant", auth.RequireAuthoritativeAuth(), auth.RequireTenant(d.JWTSecret, d.AuthTenantRepo, d.AuthUserRepo))
	registerTenantRoutes(tenant, tenantAuth, h)

	platform := api.Group("/platform", auth.RequireAuthoritativeAuth(), auth.RequirePlatformOps(d.JWTSecret, d.AuthUserRepo))
	registerPlatformRoutes(platform, d, h)

	api.GET("/search", auth.RequireAuthenticatedRole(d.JWTSecret, d.AuthUserRepo), auth.RequireTenantLinkedIfTenant(), auth.RequireActiveTenantIfTenant(d.AuthTenantRepo), h.UserOrIPRateLimit(120.0/60, 20), h.Search)
	api.GET("/locales", h.ListLocales)

	prefs := api.Group("/me/preferences", auth.RequireAuthenticatedRole(d.JWTSecret, d.AuthUserRepo), auth.RequireActiveTenantIfTenant(d.AuthTenantRepo))
	{
		prefs.GET("", h.GetPreferences)
		prefs.PATCH("", h.PatchPreferences)
	}
	api.GET("/me/onboarding", auth.RequireTenant(d.JWTSecret, d.AuthTenantRepo, d.AuthUserRepo), h.MeOnboarding)

	notifs := api.Group("/notifications", auth.RequireAuthenticatedRole(d.JWTSecret, d.AuthUserRepo), auth.RequireTenantLinkedIfTenant(), auth.RequireActiveTenantIfTenant(d.AuthTenantRepo))
	{
		notifs.GET("", h.ListNotifications)
		notifs.PATCH("/:id/read", h.MarkNotificationRead)
		notifs.PATCH("/read-all", h.MarkAllNotificationsRead)
	}

}

func registerPlatformRoutes(platform *gin.RouterGroup, d Deps, h *Handlers) {
	platform.GET("/workers/health", platformWorkerHealthHandler(d.WorkerHealth))
	payouts := platform.Group("/payouts")
	{
		payouts.GET("/exceptions", h.PlatformListPayoutExceptions)
		payouts.GET("/batches", h.PlatformListPayoutBatches)
		payouts.GET("/batches/:id", h.PlatformGetPayoutBatch)
		payouts.POST("/batches/:id/approval-cases", h.PlatformCreatePayoutBatchApprovalCase)
		payouts.GET("/approval-cases", h.PlatformListPayoutBatchApprovalCases)
		payouts.GET("/approval-cases/:id", h.PlatformGetPayoutBatchApprovalCase)
		payouts.POST("/approval-cases/:id/approve", h.PlatformApprovePayoutBatchApprovalCase)
		payouts.POST("/approval-cases/:id/reject", h.PlatformRejectPayoutBatchApprovalCase)
		payouts.POST("/items/:id/reconcile", h.PlatformReconcilePayoutItem)
		payouts.POST("/items/:id/reconcile-case", h.PlatformCreatePayoutReconciliationCase)
		payouts.GET("/reconcile-cases", h.PlatformListPayoutReconciliationCases)
		payouts.GET("/reconcile-cases/:id", h.PlatformGetPayoutReconciliationCase)
		payouts.GET("/reconcile-cases/:id/events", h.PlatformListPayoutReconciliationCaseEvents)
		payouts.POST("/reconcile-cases/:id/approve", h.PlatformApprovePayoutReconciliationCase)
		payouts.POST("/reconcile-cases/:id/reject", h.PlatformRejectPayoutReconciliationCase)
	}

	refunds := platform.Group("/refunds")
	{
		refunds.GET("/dead-letters", h.PlatformListRefundDeadLetters)
		refunds.GET("/dead-letters/:id", h.PlatformGetRefundDeadLetter)
		refunds.POST("/dead-letters/:id/reconcile", h.PlatformReconcileRefundDeadLetter)
		refunds.POST("/dead-letters/:id/requeue", h.PlatformRequeueRefundDeadLetter)
	}
}
