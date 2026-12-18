package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

func (h *Handlers) mfaService(c *gin.Context) (MFAService, bool) {
	if h.Auth == nil {
		apierr.Abort(c, http.StatusServiceUnavailable, "mfa service unavailable", apierr.Code("service.unavailable"))
		return nil, false
	}
	svc, ok := h.Auth.(MFAService)
	if !ok {
		apierr.Abort(c, http.StatusServiceUnavailable, "mfa service unavailable", apierr.Code("service.unavailable"))
		return nil, false
	}
	return svc, true
}

func mapMFAError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, auth.ErrMFALocked):
		apierr.Abort(c, http.StatusTooManyRequests, "too many failed mfa attempts; try again later", apierr.CodeAuthMFALocked)
	case errors.Is(err, auth.ErrMFACodeInvalid):
		apierr.Abort(c, http.StatusUnauthorized, "invalid mfa verification code", apierr.CodeAuthMFAInvalid)
	case errors.Is(err, auth.ErrMFAAlreadyEnrolled):
		apierr.Abort(c, http.StatusConflict, "mfa already enrolled", apierr.CodeAuthMFAAlreadyEnrolled)
	case errors.Is(err, auth.ErrMFANotEnrolled):
		apierr.Abort(c, http.StatusBadRequest, "mfa not enrolled", apierr.CodeAuthMFARequired)
	case errors.Is(err, auth.ErrMFASessionMissing):
		apierr.Abort(c, http.StatusUnauthorized, "active session required for mfa", apierr.CodeAuthUnauthorized)
	case errors.Is(err, auth.ErrMFABootstrapInvalid):
		apierr.Abort(c, http.StatusForbidden, "valid enrollment bootstrap token required", apierr.CodeAuthForbidden)
	case errors.Is(err, auth.ErrMFANotConfigured):
		apierr.Abort(c, http.StatusServiceUnavailable, "mfa service not configured", apierr.Code("service.unavailable"))
	case errors.Is(err, auth.ErrAtomicAuditUnavailable):
		apierr.Abort(c, http.StatusServiceUnavailable, "authentication audit unavailable", CodeAuthAuditUnavailable)
	default:
		apierr.Abort(c, http.StatusInternalServerError, "mfa verification failed", apierr.Code("internal.error"))
	}
}

// MFAStatus returns the caller's TOTP enrollment and current session elevation status.
func (h *Handlers) MFAStatus(c *gin.Context) {
	claims, ok := auth.ClaimsFromContext(c)
	if !ok {
		apierr.Abort(c, http.StatusUnauthorized, "unauthorized", apierr.CodeAuthUnauthorized)
		return
	}
	svc, ok := h.mfaService(c)
	if !ok {
		return
	}
	st, err := svc.GetMFAStatus(c.Request.Context(), claims.UserID, claims.Role, claims.FamilyID)
	if err != nil {
		mapMFAError(c, err)
		return
	}
	c.JSON(http.StatusOK, st)
}

type mfaEnrollBeginReq struct {
	BootstrapToken string `json:"bootstrap_token" binding:"required"`
}

// MFAEnrollBegin starts TOTP enrollment for a privileged user using a single-use bootstrap token
// and returns the secret and otpauth URI.
func (h *Handlers) MFAEnrollBegin(c *gin.Context) {
	claims, ok := auth.ClaimsFromContext(c)
	if !ok {
		apierr.Abort(c, http.StatusUnauthorized, "unauthorized", apierr.CodeAuthUnauthorized)
		return
	}
	if !auth.IsPrivilegedRole(claims.Role) {
		apierr.Abort(c, http.StatusForbidden, "mfa enrollment is only for privileged roles", apierr.CodeAuthForbidden)
		return
	}
	var req mfaEnrollBeginReq
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.BootstrapToken) == "" {
		apierr.Abort(c, http.StatusBadRequest, "bootstrap_token is required", apierr.Code("validation.invalidRequest"))
		return
	}
	svc, ok := h.mfaService(c)
	if !ok {
		return
	}
	if h.AuthUserRepo == nil {
		apierr.Abort(c, http.StatusServiceUnavailable, "user repository unavailable", apierr.Code("service.unavailable"))
		return
	}
	user, err := h.AuthUserRepo.GetByID(c.Request.Context(), claims.UserID)
	if err != nil || user == nil {
		apierr.Abort(c, http.StatusUnauthorized, "user not found", apierr.CodeAuthUnauthorized)
		return
	}
	account := claims.UserID.String()
	if user.Email != "" {
		account = user.Email
	} else if user.Phone != "" {
		account = user.Phone
	}
	secret, uri, err := svc.BeginTOTPEnrollment(c.Request.Context(), user, account, strings.TrimSpace(req.BootstrapToken))
	if err != nil {
		h.recordMFAAudit(c, "auth.mfa.enroll_begin", "failure", claims.UserID)
		mapMFAError(c, err)
		return
	}
	h.recordMFAAudit(c, "auth.mfa.enroll_begin", "success", claims.UserID)
	c.JSON(http.StatusOK, gin.H{
		"secret":      secret,
		"otpauth_uri": uri,
	})
}

// OwnerIssueManagerMFABootstrap issues a single-use, 15-minute TOTP enrollment bootstrap token
// for a manager belonging to the MFA-verified owner's property.
func (h *Handlers) OwnerIssueManagerMFABootstrap(c *gin.Context) {
	claims, ok := auth.ClaimsFromContext(c)
	if !ok {
		apierr.Abort(c, http.StatusUnauthorized, "unauthorized", apierr.CodeAuthUnauthorized)
		return
	}
	propID, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	mgrID, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}
	svc, ok := h.mfaService(c)
	if !ok {
		return
	}
	if h.AuthUserRepo == nil {
		apierr.Abort(c, http.StatusServiceUnavailable, "user repository unavailable", apierr.Code("service.unavailable"))
		return
	}
	mgr, err := h.AuthUserRepo.GetByID(c.Request.Context(), mgrID)
	if err != nil || mgr == nil {
		apierr.Abort(c, http.StatusNotFound, "manager not found", apierr.Code("resource.notFound"))
		return
	}
	token, expiresAt, err := svc.IssueManagerBootstrapToken(c.Request.Context(), claims.UserID, propID, mgr)
	if err != nil {
		h.recordMFAAudit(c, "auth.mfa.bootstrap_issue", "failure", mgrID)
		mapMFAError(c, err)
		return
	}
	h.recordMFAAudit(c, "auth.mfa.bootstrap_issue", "success", mgrID)
	c.JSON(http.StatusOK, gin.H{
		"bootstrap_token": token,
		"expires_at":      expiresAt,
		"manager_id":      mgrID,
	})
}

type mfaCodeReq struct {
	Code string `json:"code" binding:"required"`
}

// MFAEnrollConfirm verifies the first TOTP code, enables TOTP, generates single-use recovery codes,
// and elevates the current session family.
func (h *Handlers) MFAEnrollConfirm(c *gin.Context) {
	claims, ok := auth.ClaimsFromContext(c)
	if !ok {
		apierr.Abort(c, http.StatusUnauthorized, "unauthorized", apierr.CodeAuthUnauthorized)
		return
	}
	if !auth.IsPrivilegedRole(claims.Role) {
		apierr.Abort(c, http.StatusForbidden, "forbidden", apierr.CodeAuthForbidden)
		return
	}
	var req mfaCodeReq
	if err := c.ShouldBindJSON(&req); err != nil {
		apierr.Abort(c, http.StatusBadRequest, "code is required", apierr.Code("validation.invalidRequest"))
		return
	}
	svc, ok := h.mfaService(c)
	if !ok {
		return
	}
	if h.AuthUserRepo == nil {
		apierr.Abort(c, http.StatusServiceUnavailable, "user repository unavailable", apierr.Code("service.unavailable"))
		return
	}
	user, err := h.AuthUserRepo.GetByID(c.Request.Context(), claims.UserID)
	if err != nil {
		apierr.Abort(c, http.StatusUnauthorized, "user not found", apierr.CodeAuthUnauthorized)
		return
	}
	recoveryCodes, token, err := svc.ConfirmTOTPEnrollment(c.Request.Context(), user, claims.FamilyID, req.Code)
	if err != nil {
		h.recordMFAAudit(c, "auth.mfa.enroll_confirm", "failure", claims.UserID)
		mapMFAError(c, err)
		return
	}
	if !h.authServiceOwnsAudit() {
		if err := h.recordMFAAuditWithPolicy(c, "auth.mfa.enroll_confirm", "success", claims.UserID, AuditRequired); err != nil {
			apierr.Abort(c, http.StatusServiceUnavailable, "authentication audit unavailable", CodeAuthAuditUnavailable)
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"token":          token,
		"recovery_codes": recoveryCodes,
		"mfa_verified":   true,
		"user":           user,
	})
}

// MFAVerify verifies a TOTP code for an already-enrolled privileged user and elevates the session family.
func (h *Handlers) MFAVerify(c *gin.Context) {
	claims, ok := auth.ClaimsFromContext(c)
	if !ok {
		apierr.Abort(c, http.StatusUnauthorized, "unauthorized", apierr.CodeAuthUnauthorized)
		return
	}
	if !auth.IsPrivilegedRole(claims.Role) {
		apierr.Abort(c, http.StatusForbidden, "forbidden", apierr.CodeAuthForbidden)
		return
	}
	var req mfaCodeReq
	if err := c.ShouldBindJSON(&req); err != nil {
		apierr.Abort(c, http.StatusBadRequest, "code is required", apierr.Code("validation.invalidRequest"))
		return
	}
	svc, ok := h.mfaService(c)
	if !ok {
		return
	}
	if h.AuthUserRepo == nil {
		apierr.Abort(c, http.StatusServiceUnavailable, "user repository unavailable", apierr.Code("service.unavailable"))
		return
	}
	user, err := h.AuthUserRepo.GetByID(c.Request.Context(), claims.UserID)
	if err != nil {
		apierr.Abort(c, http.StatusUnauthorized, "user not found", apierr.CodeAuthUnauthorized)
		return
	}
	token, err := svc.VerifyTOTPAndElevate(c.Request.Context(), user, claims.FamilyID, req.Code)
	if err != nil {
		h.recordMFAAudit(c, "auth.mfa.verify", "failure", claims.UserID)
		mapMFAError(c, err)
		return
	}
	if !h.authServiceOwnsAudit() {
		if err := h.recordMFAAuditWithPolicy(c, "auth.mfa.verify", "success", claims.UserID, AuditRequired); err != nil {
			apierr.Abort(c, http.StatusServiceUnavailable, "authentication audit unavailable", CodeAuthAuditUnavailable)
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"token":        token,
		"mfa_verified": true,
		"user":         user,
	})
}

type mfaRecoveryReq struct {
	RecoveryCode string `json:"recovery_code" binding:"required"`
}

// MFARecovery consumes a single-use recovery code and elevates the session family.
func (h *Handlers) MFARecovery(c *gin.Context) {
	claims, ok := auth.ClaimsFromContext(c)
	if !ok {
		apierr.Abort(c, http.StatusUnauthorized, "unauthorized", apierr.CodeAuthUnauthorized)
		return
	}
	if !auth.IsPrivilegedRole(claims.Role) {
		apierr.Abort(c, http.StatusForbidden, "forbidden", apierr.CodeAuthForbidden)
		return
	}
	var req mfaRecoveryReq
	if err := c.ShouldBindJSON(&req); err != nil {
		apierr.Abort(c, http.StatusBadRequest, "recovery_code is required", apierr.Code("validation.invalidRequest"))
		return
	}
	svc, ok := h.mfaService(c)
	if !ok {
		return
	}
	if h.AuthUserRepo == nil {
		apierr.Abort(c, http.StatusServiceUnavailable, "user repository unavailable", apierr.Code("service.unavailable"))
		return
	}
	user, err := h.AuthUserRepo.GetByID(c.Request.Context(), claims.UserID)
	if err != nil {
		apierr.Abort(c, http.StatusUnauthorized, "user not found", apierr.CodeAuthUnauthorized)
		return
	}
	token, err := svc.VerifyRecoveryCodeAndElevate(c.Request.Context(), user, claims.FamilyID, req.RecoveryCode)
	if err != nil {
		h.recordMFAAudit(c, "auth.mfa.recovery", "failure", claims.UserID)
		mapMFAError(c, err)
		return
	}
	if !h.authServiceOwnsAudit() {
		if err := h.recordMFAAuditWithPolicy(c, "auth.mfa.recovery", "success", claims.UserID, AuditRequired); err != nil {
			apierr.Abort(c, http.StatusServiceUnavailable, "authentication audit unavailable", CodeAuthAuditUnavailable)
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"token":        token,
		"mfa_verified": true,
		"user":         user,
	})
}

func (h *Handlers) recordMFAAudit(c *gin.Context, eventType, outcome string, userID interface{}) {
	_ = h.recordMFAAuditWithPolicy(c, eventType, outcome, userID, AuditBestEffort)
}

func (h *Handlers) recordMFAAuditWithPolicy(c *gin.Context, eventType, outcome string, userID interface{}, policy AuthAuditPolicy) error {
	var uid *uuid.UUID
	if id, ok := userID.(uuid.UUID); ok && id != uuid.Nil {
		uid = &id
	} else if claims, ok := auth.ClaimsFromContext(c); ok && claims != nil && claims.UserID != uuid.Nil {
		id := claims.UserID
		uid = &id
	}
	if uid == nil {
		return nil
	}
	return h.recordAuthAuditWithPolicy(c, postgres.AuthAuditEvent{
		EventType:     eventType,
		Outcome:       outcome,
		ActorID:       uid,
		SubjectUserID: uid,
		AuthMethod:    "totp",
	}, policy)
}
