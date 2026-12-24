package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// ManagerMyCapabilities handles GET /manager/me/capabilities.
func (h *Handlers) ManagerMyCapabilities(c *gin.Context) {
	pid, ok := resolveVerifiedPropertyScope(c)
	if !ok {
		return
	}
	claims, _ := auth.ClaimsFromContext(c)
	if claims.Role == domain.RoleOwner {
		c.JSON(http.StatusOK, gin.H{"capabilities": []string{}, "is_owner": true})
		return
	}
	if h.CapabilityStore == nil {
		c.JSON(http.StatusOK, gin.H{"capabilities": []string{}, "is_owner": false})
		return
	}
	uid, ok := userIDFromClaims(c)
	if !ok {
		return
	}
	caps, err := h.CapabilityStore.ListActive(c.Request.Context(), pid, uid)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "capability lookup failed"})
		return
	}
	if caps == nil {
		caps = []string{}
	}
	c.JSON(http.StatusOK, gin.H{"capabilities": caps, "is_owner": false})
}
