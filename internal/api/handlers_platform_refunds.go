package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func parsePlatformCommandIDParam(c *gin.Context) (int64, bool) {
	raw := strings.TrimSpace(c.Param("id"))
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		respondErr(c, clientErr(http.StatusBadRequest, "invalid command id"))
		return 0, false
	}
	return id, true
}

func mapPlatformRefundRecoveryErr(err error) error {
	switch {
	case errors.Is(err, domain.ErrPaymentCommandNotFound), errors.Is(err, domain.ErrNotFound):
		return clientErr(http.StatusNotFound, "dead-letter refund command not found")
	case errors.Is(err, domain.ErrPlatformRefundReasonInvalid):
		return clientErr(http.StatusBadRequest, "reason must be between 3 and 500 characters")
	case errors.Is(err, domain.ErrPlatformRefundConfirmationRequired):
		return clientErr(http.StatusBadRequest, "explicit confirmation (confirm=true) is required")
	case errors.Is(err, domain.ErrPaymentCommandNotDeadLetter):
		return clientErr(http.StatusConflict, "payment command is no longer in dead_letter status")
	case errors.Is(err, domain.ErrPlatformRefundFenceMismatch):
		return clientErr(http.StatusConflict, "command state changed concurrently; refresh and try again")
	case errors.Is(err, domain.ErrPlatformRefundOperationInFlight):
		return clientErr(http.StatusConflict, "refund recovery operation is already in progress")
	case errors.Is(err, domain.ErrPlatformRefundRequeueBlocked):
		return clientErr(http.StatusConflict, "refund already exists at Cashfree; requeue is blocked — run reconcile instead")
	case errors.Is(err, domain.ErrPlatformRefundInvalidStateForRequeue):
		return clientErr(http.StatusConflict, "refund is not eligible for requeue; run reconcile instead")
	case errors.Is(err, domain.ErrPlatformRefundGatewayRefsMissing):
		return clientErr(http.StatusUnprocessableEntity, "refund is missing Cashfree order_id or refund_reference")
	case errors.Is(err, domain.ErrPlatformRefundValidationFailed):
		return clientErr(http.StatusUnprocessableEntity, "Cashfree refund status failed identity or amount validation; routed to needs_review")
	case errors.Is(err, domain.ErrPlatformRefundProviderUnavailable), errors.Is(err, domain.ErrPlatformRefundProviderFetchFailed):
		return clientErr(http.StatusBadGateway, "unable to verify authoritative refund status from Cashfree")
	case errors.Is(err, domain.ErrPlatformRefundRequeueAlreadyUsed):
		return clientErr(http.StatusConflict, "this refund command has already been requeued once; requeue is not repeatable")
	case errors.Is(err, domain.ErrPlatformRefundAuditFailed):
		return clientErr(http.StatusInternalServerError, "recovery audit write failed; operation aborted to preserve consistency")
	default:
		return err
	}
}

// PlatformListRefundDeadLetters handles GET /api/platform/refunds/dead-letters.
func (h *Handlers) PlatformListRefundDeadLetters(c *gin.Context) {
	if h.PlatformRefundRecovery == nil {
		respondErr(c, clientErr(http.StatusServiceUnavailable, "platform refund recovery service not configured"))
		return
	}

	limit := 50
	if l := strings.TrimSpace(c.Query("limit")); l != "" {
		val, err := strconv.Atoi(l)
		if err != nil || val <= 0 || val > 100 {
			respondErr(c, clientErr(http.StatusBadRequest, "limit must be between 1 and 100"))
			return
		}
		limit = val
	}
	offset := 0
	if o := strings.TrimSpace(c.Query("offset")); o != "" {
		val, err := strconv.Atoi(o)
		if err != nil || val < 0 {
			respondErr(c, clientErr(http.StatusBadRequest, "offset must be a non-negative integer"))
			return
		}
		offset = val
	}

	status := strings.TrimSpace(strings.ToLower(c.DefaultQuery("status", string(domain.PaymentCommandStatusDeadLetter))))
	switch status {
	case "dead_letter", "pending", "processing", "completed", "failed", "all":
	default:
		respondErr(c, clientErr(http.StatusBadRequest, "invalid status filter"))
		return
	}

	var propIDPtr *uuid.UUID
	if rawProp := strings.TrimSpace(c.Query("property_id")); rawProp != "" {
		parsed, err := uuid.Parse(rawProp)
		if err != nil || parsed == uuid.Nil {
			respondErr(c, clientErr(http.StatusBadRequest, "invalid property_id"))
			return
		}
		propIDPtr = &parsed
	}

	items, total, err := h.PlatformRefundRecovery.ListDeadLetters(c.Request.Context(), domain.PlatformRefundDeadLetterFilter{
		Status:     status,
		PropertyID: propIDPtr,
		Limit:      limit,
		Offset:     offset,
	})
	if err != nil {
		respondErr(c, mapPlatformRefundRecoveryErr(err))
		return
	}
	if items == nil {
		items = []domain.PlatformRefundDeadLetterItem{}
	}
	c.JSON(http.StatusOK, gin.H{
		"items":  items,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

// PlatformGetRefundDeadLetter handles GET /api/platform/refunds/dead-letters/:id.
func (h *Handlers) PlatformGetRefundDeadLetter(c *gin.Context) {
	if h.PlatformRefundRecovery == nil {
		respondErr(c, clientErr(http.StatusServiceUnavailable, "platform refund recovery service not configured"))
		return
	}
	commandID, ok := parsePlatformCommandIDParam(c)
	if !ok {
		return
	}

	detail, err := h.PlatformRefundRecovery.GetDeadLetter(c.Request.Context(), commandID)
	if err != nil {
		respondErr(c, mapPlatformRefundRecoveryErr(err))
		return
	}
	c.JSON(http.StatusOK, detail)
}

// PlatformReconcileRefundDeadLetter handles POST /api/platform/refunds/dead-letters/:id/reconcile.
func (h *Handlers) PlatformReconcileRefundDeadLetter(c *gin.Context) {
	claims, ok := auth.ClaimsFromContext(c)
	if !ok || claims == nil {
		apierr.Abort(c, http.StatusUnauthorized, "unauthorized", apierr.CodeAuthUnauthorized)
		return
	}
	if claims.UserID == uuid.Nil {
		apierr.Abort(c, http.StatusForbidden, "operator identity required", apierr.CodeAuthForbidden)
		return
	}
	if h.PlatformRefundRecovery == nil {
		respondErr(c, clientErr(http.StatusServiceUnavailable, "platform refund recovery service not configured"))
		return
	}
	commandID, ok := parsePlatformCommandIDParam(c)
	if !ok {
		return
	}

	var req domain.PlatformRefundReconcileRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		respondErr(c, clientErr(http.StatusBadRequest, "invalid request body"))
		return
	}

	res, err := h.PlatformRefundRecovery.ReconcileDeadLetter(c.Request.Context(), claims.UserID, commandID, req)
	if err != nil {
		respondErr(c, mapPlatformRefundRecoveryErr(err))
		return
	}
	c.JSON(http.StatusOK, res)
}

// PlatformRequeueRefundDeadLetter handles POST /api/platform/refunds/dead-letters/:id/requeue.
func (h *Handlers) PlatformRequeueRefundDeadLetter(c *gin.Context) {
	claims, ok := auth.ClaimsFromContext(c)
	if !ok || claims == nil {
		apierr.Abort(c, http.StatusUnauthorized, "unauthorized", apierr.CodeAuthUnauthorized)
		return
	}
	if claims.UserID == uuid.Nil {
		apierr.Abort(c, http.StatusForbidden, "operator identity required", apierr.CodeAuthForbidden)
		return
	}
	if h.PlatformRefundRecovery == nil {
		respondErr(c, clientErr(http.StatusServiceUnavailable, "platform refund recovery service not configured"))
		return
	}
	commandID, ok := parsePlatformCommandIDParam(c)
	if !ok {
		return
	}

	var req domain.PlatformRefundRequeueRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		respondErr(c, clientErr(http.StatusBadRequest, "invalid request body"))
		return
	}

	res, err := h.PlatformRefundRecovery.RequeueDeadLetter(c.Request.Context(), claims.UserID, commandID, req)
	if err != nil {
		respondErr(c, mapPlatformRefundRecoveryErr(err))
		return
	}
	c.JSON(http.StatusOK, res)
}
