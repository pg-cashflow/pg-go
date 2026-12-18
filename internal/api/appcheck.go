package api

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
)

const AppCheckHeader = "X-Firebase-AppCheck"

// RequireAppCheck enforces Firebase App Check attestation on custom API routes.
// When required is true (production/staging), missing verifiers fail closed (503)
// and missing/invalid tokens are rejected (401). Token values are never logged.
func RequireAppCheck(verifier auth.AppCheckVerifier, required bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !required && verifier == nil {
			c.Next()
			return
		}
		if verifier == nil {
			apierr.Abort(c, http.StatusServiceUnavailable, "app check verifier unavailable", apierr.Code("service.unavailable"))
			return
		}
		tok := strings.TrimSpace(c.GetHeader(AppCheckHeader))
		if tok == "" {
			apierr.Abort(c, http.StatusUnauthorized, "app check token required", apierr.CodeAuthUnauthorized)
			return
		}
		if err := verifier.VerifyAppCheckToken(c.Request.Context(), tok); err != nil {
			apierr.Abort(c, http.StatusUnauthorized, "invalid app check token", apierr.CodeAuthUnauthorized)
			return
		}
		c.Next()
	}
}
