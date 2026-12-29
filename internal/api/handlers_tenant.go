package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/aadhaar"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/localization"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/push"
)

// aadhaarLast4Pattern allows exactly four ASCII digits.
var aadhaarLast4Pattern = regexp.MustCompile(`^[0-9]{4}$`)

// TenantPatchMe handles PATCH /tenant/me (limited self-service profile fields).
func (h *Handlers) TenantPatchMe(c *gin.Context) {
	t := tenantFromContext(c)
	if t == nil {
		return
	}
	cloned := *t
	updatedTenant := &cloned

	var body struct {
		Name          *string `json:"name"`
		GuardianPhone *string `json:"guardian_phone"`
		Locale        *string `json:"locale"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	if body.Name != nil {
		name := strings.TrimSpace(*body.Name)
		if name == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "name cannot be empty"})
			return
		}
		if name != strings.TrimSpace(t.Name) && h.KYCSvc != nil {
			ver, _, kycErr := h.KYCSvc.GetStatus(c.Request.Context(), t.ID)
			if kycErr != nil {
				c.Header("Retry-After", "3")
				apierr.Abort(c, http.StatusServiceUnavailable, "KYC status is temporarily unavailable", apierr.Code("service.unavailable"))
				return
			}
			if ver != nil && (ver.Status == domain.KYCStatusVerified ||
				ver.Status == domain.KYCStatusPending ||
				ver.Status == domain.KYCStatusRequestUnknown ||
				ver.Status == domain.KYCStatusPendingManualReview) {
				slog.Warn("rejected tenant legal name mutation while KYC active or verified",
					"tenant_id", t.ID,
					"property_id", t.PropertyID,
					"kyc_status", ver.Status,
				)
				apierr.RespondClientErr(c, http.StatusConflict, "legal name cannot be changed while KYC verification is active or verified", apierr.CodeAuthForbidden)
				return
			}
		}
		updatedTenant.Name = name
	}
	if body.GuardianPhone != nil {
		phone := strings.TrimSpace(*body.GuardianPhone)
		if phone != "" {
			updatedTenant.GuardianPhone = &phone
		}
	}
	if body.Locale != nil {
		locale := strings.TrimSpace(*body.Locale)
		if locale == "" {
			respondErr(c, clientErrWithCode(http.StatusBadRequest, "locale cannot be empty", apierr.CodePreferencesLocaleRequired))
			return
		}
		if !localization.IsValid(locale) {
			respondErr(c, clientErrWithCode(http.StatusBadRequest, "unsupported locale", apierr.CodePreferencesInvalidLocale))
			return
		}
		if h.PreferencesStore != nil {
			claims, _ := auth.ClaimsFromContext(c)
			if claims != nil {
				if _, err := h.PreferencesStore.Upsert(c.Request.Context(), claims.UserID, &locale, nil); err != nil {
					respondErr(c, err)
					return
				}
			}
		}
	}
	if h.TenantStore != nil {
		if err := h.TenantStore.Update(c.Request.Context(), updatedTenant); err != nil {
			respondErr(c, err)
			return
		}
	}
	*t = *updatedTenant
	auth.InvalidateTenantCache(t.ID)
	c.JSON(http.StatusOK, tenantResponse(updatedTenant))
}

// TenantMe handles GET /tenant/me.
func (h *Handlers) TenantMe(c *gin.Context) {
	t := tenantFromContext(c)
	if t == nil {
		return
	}
	dues, err := h.DueStore.ListByTenant(c.Request.Context(), t.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "list dues"})
		return
	}
	active := make([]domain.Due, 0)
	for _, d := range dues {
		if d.Status == domain.DueStatusPending || d.Status == domain.DueStatusPartial {
			active = append(active, d)
		}
	}
	resp := tenantResponse(t)
	resp["active_dues"] = active
	c.JSON(http.StatusOK, resp)
}

// TenantDues handles GET /tenant/dues.
func (h *Handlers) TenantDues(c *gin.Context) {
	t := tenantFromContext(c)
	if t == nil {
		return
	}
	list, err := h.DueStore.ListByTenant(c.Request.Context(), t.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "list failed"})
		return
	}
	ptrList := make([]*domain.Due, len(list))
	var totalOutstanding int64
	for i := range list {
		ptrList[i] = &list[i]
		if list[i].Status == domain.DueStatusPending || list[i].Status == domain.DueStatusPartial {
			totalOutstanding += list[i].Amount
		}
	}
	options := domain.CalculatePaymentOptions(ptrList)
	c.JSON(http.StatusOK, gin.H{
		"dues":                    list,
		"total_outstanding_paise": totalOutstanding,
		"options":                 options,
	})
}

// TenantDuesOptions handles GET /tenant/dues/options.
func (h *Handlers) TenantDuesOptions(c *gin.Context) {
	t := tenantFromContext(c)
	if t == nil {
		return
	}
	list, err := h.DueStore.ListByTenant(c.Request.Context(), t.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "list failed"})
		return
	}
	ptrList := make([]*domain.Due, len(list))
	var totalOutstanding int64
	for i := range list {
		ptrList[i] = &list[i]
		if list[i].Status == domain.DueStatusPending || list[i].Status == domain.DueStatusPartial {
			totalOutstanding += list[i].Amount
		}
	}
	options := domain.CalculatePaymentOptions(ptrList)
	c.JSON(http.StatusOK, gin.H{
		"total_outstanding_paise": totalOutstanding,
		"options":                 options,
	})
}

// TenantDueQR handles GET /tenant/dues/:id/qr.
func (h *Handlers) TenantDueQR(c *gin.Context) {
	t := tenantFromContext(c)
	if t == nil {
		return
	}
	id, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}
	due, err := h.DueStore.GetByID(c.Request.Context(), id)
	if err != nil || due.TenantID != t.ID {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	h.serveDueQR(c, false, false)
}

// TenantCreateDueQR handles POST /tenant/dues/:id/qr (on-demand Cashfree order creation).
func (h *Handlers) TenantCreateDueQR(c *gin.Context) {
	t := tenantFromContext(c)
	if t == nil {
		return
	}
	id, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}
	due, err := h.DueStore.GetByID(c.Request.Context(), id)
	if err != nil || due.TenantID != t.ID || due.PropertyID != t.PropertyID {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	h.serveDueQR(c, false, true)
}

type paymentReceiptSummary struct {
	ReceiptStatus        string
	ReconciliationStatus string
	RefundedPaise        int64
	PendingRefundPaise   int64
	NetAmountPaise       int64
}

var (
	errNegativeRefundAmount = errors.New("receipt integrity error: negative refund amount")
	errRefundExceedsPayment = errors.New("receipt integrity error: refunds exceed payment amount")
)

func isReversalLedgerRow(p domain.Payment, corr domain.PaymentCorrectionRoles) bool {
	return p.Amount <= 0 || p.Provider == "correction" || corr.IsReversal
}

// derivePaymentReceiptSummary computes identical receipt_status, reconciliation_status,
// and refund/net totals for both Passbook (GET /tenant/payments) and Receipt (GET /tenant/payments/:id/receipt).
func derivePaymentReceiptSummary(
	p domain.Payment,
	agg domain.PaymentRefundAggregate,
	corr domain.PaymentCorrectionRoles,
	hasOpenException bool,
	exceptionLookupAvailable bool,
) (paymentReceiptSummary, error) {
	if agg.MinAmountPaise < 0 {
		return paymentReceiptSummary{}, errNegativeRefundAmount
	}

	reconStatus := domain.ReconciliationStatusClear
	if hasOpenException || (!exceptionLookupAvailable && corr.Any() && agg.RefundedPaise > 0) {
		reconStatus = domain.ReconciliationStatusPending
	}

	if isReversalLedgerRow(p, corr) {
		return paymentReceiptSummary{
			ReceiptStatus:        domain.ReceiptStatusReversalEntry,
			ReconciliationStatus: reconStatus,
			RefundedPaise:        agg.RefundedPaise,
			PendingRefundPaise:   agg.PendingRefundPaise,
			NetAmountPaise:       0,
		}, nil
	}

	// Never silently clamp negative net retained amount: fail closed as an integrity exception.
	if agg.RefundedPaise > p.Amount {
		return paymentReceiptSummary{}, errRefundExceedsPayment
	}

	netAmountPaise := p.Amount - agg.RefundedPaise
	receiptStatus := domain.ReceiptStatusPaid
	if corr.IsOriginal {
		receiptStatus = domain.ReceiptStatusReversed
	} else if agg.RefundedPaise == p.Amount && p.Amount > 0 {
		receiptStatus = domain.ReceiptStatusRefunded
	} else if agg.RefundedPaise > 0 {
		receiptStatus = domain.ReceiptStatusPartiallyRefunded
	}

	return paymentReceiptSummary{
		ReceiptStatus:        receiptStatus,
		ReconciliationStatus: reconStatus,
		RefundedPaise:        agg.RefundedPaise,
		PendingRefundPaise:   agg.PendingRefundPaise,
		NetAmountPaise:       netAmountPaise,
	}, nil
}

func (h *Handlers) loadPaymentBatchParityData(
	ctx context.Context,
	paymentIDs []uuid.UUID,
) (
	aggs map[uuid.UUID]domain.PaymentRefundAggregate,
	corrs map[uuid.UUID]domain.PaymentCorrectionRoles,
	openExcs map[uuid.UUID]bool,
	excAvailable bool,
	err error,
) {
	aggs = make(map[uuid.UUID]domain.PaymentRefundAggregate, len(paymentIDs))
	corrs = make(map[uuid.UUID]domain.PaymentCorrectionRoles, len(paymentIDs))
	if h.GatewayPaymentRepo == nil {
		return nil, nil, nil, false, errors.New("refund status unavailable")
	}
	if len(paymentIDs) == 0 {
		return aggs, corrs, map[uuid.UUID]bool{}, true, nil
	}

	if batchAgg, ok := h.GatewayPaymentRepo.(interface {
		GetPaymentRefundAggregatesBatch(ctx context.Context, paymentIDs []uuid.UUID) (map[uuid.UUID]domain.PaymentRefundAggregate, error)
	}); ok {
		aggs, err = batchAgg.GetPaymentRefundAggregatesBatch(ctx, paymentIDs)
		if err != nil {
			return nil, nil, nil, false, err
		}
	} else if singleAgg, ok := h.GatewayPaymentRepo.(interface {
		GetPaymentRefundAggregates(ctx context.Context, paymentID uuid.UUID) (refundedPaise int64, reservedPaise int64, err error)
	}); ok && len(paymentIDs) == 1 {
		rf, res, sErr := singleAgg.GetPaymentRefundAggregates(ctx, paymentIDs[0])
		if sErr != nil {
			return nil, nil, nil, false, sErr
		}
		aggs[paymentIDs[0]] = domain.PaymentRefundAggregate{
			PaymentID:          paymentIDs[0],
			RefundedPaise:      rf,
			PendingRefundPaise: res,
		}
	} else {
		return nil, nil, nil, false, errors.New("non-truncated refund aggregate query unavailable")
	}

	if batchCorr, ok := h.GatewayPaymentRepo.(interface {
		GetPaymentCorrectionRolesBatch(ctx context.Context, paymentIDs []uuid.UUID) (map[uuid.UUID]domain.PaymentCorrectionRoles, error)
	}); ok {
		corrs, err = batchCorr.GetPaymentCorrectionRolesBatch(ctx, paymentIDs)
		if err != nil {
			return nil, nil, nil, false, err
		}
	}

	if batchExc, ok := h.GatewayPaymentRepo.(interface {
		GetOpenReconciliationExceptionsBatch(ctx context.Context, paymentIDs []uuid.UUID) (map[uuid.UUID]bool, bool, error)
	}); ok {
		openExcs, excAvailable, err = batchExc.GetOpenReconciliationExceptionsBatch(ctx, paymentIDs)
		if err != nil {
			return nil, nil, nil, false, err
		}
	}

	return aggs, corrs, openExcs, excAvailable, nil
}

// TenantPayments handles GET /tenant/payments.
func (h *Handlers) TenantPayments(c *gin.Context) {
	t := tenantFromContext(c)
	if t == nil {
		return
	}
	ctx := c.Request.Context()
	list, err := h.PaymentStore.ListByTenant(ctx, t.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "list failed"})
		return
	}

	paymentIDs := make([]uuid.UUID, 0, len(list))
	for _, p := range list {
		if !p.IsUnapplied {
			paymentIDs = append(paymentIDs, p.ID)
		}
	}

	var (
		aggs         map[uuid.UUID]domain.PaymentRefundAggregate
		corrs        map[uuid.UUID]domain.PaymentCorrectionRoles
		openExcs     map[uuid.UUID]bool
		excAvailable bool
	)
	if len(paymentIDs) > 0 {
		if h.GatewayPaymentRepo == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "refund status unavailable"})
			return
		}
		var bErr error
		aggs, corrs, openExcs, excAvailable, bErr = h.loadPaymentBatchParityData(ctx, paymentIDs)
		if bErr != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "refund status unavailable"})
			return
		}
	}

	type TenantPaymentResponseItem struct {
		domain.Payment
		UIStatus                string `json:"ui_status,omitempty"`
		StatusMessage           string `json:"status_message,omitempty"`
		ReceiptStatus           string `json:"receipt_status,omitempty"`
		ReconciliationStatus    string `json:"reconciliation_status,omitempty"`
		RefundedAmountPaise     int64  `json:"refunded_amount_paise"`
		PendingRefundAmountPaise int64 `json:"pending_refund_amount_paise"`
		NetAmountPaise          int64  `json:"net_amount_paise"`
	}

	// Load unmatched receipts once (zero extra DB round-trips) for both held display
	// and distinguishing credited PaymentID==nil payments from still-held unapplied payments.
	var allReceipts []domain.UnmatchedGatewayReceipt
	creditedByPaymentID := make(map[uuid.UUID]bool)
	if h.UnmatchedReceipts != nil {
		receipts, err := h.UnmatchedReceipts.ListUnmatchedReceiptsByTenant(ctx, t.ID)
		if err == nil {
			allReceipts = receipts
			for _, r := range receipts {
				if r.PaymentID != nil &&
					r.Status == domain.ReceiptStatusResolved &&
					r.ResolutionAction != nil && *r.ResolutionAction == domain.ReceiptActionCredit &&
					r.PropertyID != nil && *r.PropertyID == t.PropertyID &&
					r.TenantID != nil && *r.TenantID == t.ID {
					creditedByPaymentID[*r.PaymentID] = true
				}
			}
		}
	}

	knownPaymentIDs := make(map[uuid.UUID]bool)
	respPayments := make([]TenantPaymentResponseItem, 0, len(list))
	for _, p := range list {
		knownPaymentIDs[p.ID] = true
		item := TenantPaymentResponseItem{Payment: p}
		if p.IsUnapplied {
			if creditedByPaymentID[p.ID] {
				item.UIStatus = "APPLIED_AS_CREDIT"
				item.StatusMessage = "Added to advance credit balance."
			} else {
				item.UIStatus = "HELD_UNAPPLIED"
				item.StatusMessage = domain.TenantUIStatusHeld
			}
			item.ReconciliationStatus = domain.ReconciliationStatusClear
			item.NetAmountPaise = p.Amount
			respPayments = append(respPayments, item)
			continue
		}
		summary, sErr := derivePaymentReceiptSummary(p, aggs[p.ID], corrs[p.ID], openExcs[p.ID], excAvailable)
		if sErr != nil {
			respondErr(c, sErr)
			return
		}
		item.ReceiptStatus = summary.ReceiptStatus
		item.ReconciliationStatus = summary.ReconciliationStatus
		item.RefundedAmountPaise = summary.RefundedPaise
		item.PendingRefundAmountPaise = summary.PendingRefundPaise
		item.NetAmountPaise = summary.NetAmountPaise
		respPayments = append(respPayments, item)
	}

	// Also surface held/resolving unmatched receipts that have not created a payment row yet (e.g. amount mismatch)
	var heldReceipts []domain.UnmatchedGatewayReceipt
	for _, r := range allReceipts {
		if r.Status == domain.ReceiptStatusHeld || r.Status == domain.ReceiptStatusResolving {
			heldReceipts = append(heldReceipts, r)
			if r.PaymentID == nil || !knownPaymentIDs[*r.PaymentID] {
				var cfPaymentID *string
				if r.ProviderPaymentID != "" {
					cfPaymentID = &r.ProviderPaymentID
				}
				respPayments = append(respPayments, TenantPaymentResponseItem{
					Payment: domain.Payment{
						ID:          r.ID,
						TenantID:    t.ID,
						Amount:      r.AmountPaise,
						Provider:    r.Provider,
						CFPaymentID: cfPaymentID,
						IsUnapplied: true,
						CreatedAt:   r.CreatedAt,
					},
					UIStatus:             "HELD_UNAPPLIED",
					StatusMessage:        domain.TenantUIStatusHeld,
					ReconciliationStatus: domain.ReconciliationStatusClear,
					NetAmountPaise:       r.AmountPaise,
				})
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"payments":           respPayments,
		"unapplied_receipts": heldReceipts,
	})
}

// TenantPaymentReceipt handles GET /tenant/payments/:id/receipt (read-only receipt payload).
func (h *Handlers) TenantPaymentReceipt(c *gin.Context) {
	t := tenantFromContext(c)
	if t == nil {
		return
	}
	id, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}
	if h.PaymentStore == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "payments unavailable"})
		return
	}
	p, err := h.PaymentStore.GetByID(c.Request.Context(), id)
	if err != nil || p == nil || p.TenantID != t.ID || p.PropertyID == nil || *p.PropertyID != t.PropertyID || p.IsUnapplied || p.MatchedAt.IsZero() {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	if h.GatewayPaymentRepo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "refund status unavailable"})
		return
	}

	aggs, corrs, openExcs, excAvailable, bErr := h.loadPaymentBatchParityData(c.Request.Context(), []uuid.UUID{p.ID})
	if bErr != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "refund status unavailable"})
		return
	}

	if isReversalLedgerRow(*p, corrs[p.ID]) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}

	summary, sErr := derivePaymentReceiptSummary(*p, aggs[p.ID], corrs[p.ID], openExcs[p.ID], excAvailable)
	if sErr != nil {
		respondErr(c, sErr)
		return
	}

	receipt := gin.H{
		"payment_id":                  p.ID,
		"due_id":                      p.DueID,
		"tenant_id":                   p.TenantID,
		"amount_paise":                p.Amount,
		"refunded_amount_paise":       summary.RefundedPaise,
		"pending_refund_amount_paise": summary.PendingRefundPaise,
		"net_amount_paise":            summary.NetAmountPaise,
		"receipt_status":              summary.ReceiptStatus,
		"reconciliation_status":       summary.ReconciliationStatus,
		"matched_at":                  p.MatchedAt,
		"matched_by":                  p.MatchedBy,
		"upi_txn_id":                  p.UPITxnID,
		"property_id":                 p.PropertyID,
	}
	if p.Provider != "" {
		receipt["provider"] = p.Provider
	}
	if p.CFPaymentID != nil && *p.CFPaymentID != "" {
		receipt["cf_payment_id"] = *p.CFPaymentID
	}
	if p.ProviderPaymentID != nil && *p.ProviderPaymentID != "" {
		receipt["provider_payment_id"] = *p.ProviderPaymentID
	}
	if p.BankReference != nil && *p.BankReference != "" {
		receipt["bank_reference"] = *p.BankReference
	}

	c.JSON(http.StatusOK, gin.H{"receipt": receipt})
}

// TenantLifecycle handles GET /tenant/lifecycle (deposit and departure read-only status).
func (h *Handlers) TenantLifecycle(c *gin.Context) {
	t := tenantFromContext(c)
	if t == nil {
		return
	}
	out := gin.H{
		"tenant_status":        t.Status,
		"credit_balance_paise": t.CreditBalancePaise,
	}
	if h.PayoutRepo != nil {
		dep, err := h.PayoutRepo.GetActiveDepartureByTenant(c.Request.Context(), t.ID)
		if err == nil && dep != nil {
			out["departure"] = dep
		}
	}
	c.JSON(http.StatusOK, out)
}

// TenantPushSubscribe handles POST /tenant/push/subscribe.
func (h *Handlers) TenantPushSubscribe(c *gin.Context) {
	t := tenantFromContext(c)
	if t == nil {
		return
	}
	var body pushSubBody
	if err := c.ShouldBindJSON(&body); err != nil {
		apierr.RespondBindErr(c, "invalid body", apierr.CodeRequestInvalidBody)
		return
	}
	if err := h.Push.Subscribe(c.Request.Context(), t.ID, body.Endpoint, body.Keys.P256dh, body.Keys.Auth); err != nil {
		switch {
		case errors.Is(err, push.ErrInvalidPushEndpoint):
			apierr.RespondClientErr(c, http.StatusBadRequest, "invalid push endpoint", apierr.CodePushEndpointInvalid)
		case errors.Is(err, postgres.ErrPushEndpointOwned):
			apierr.RespondClientErr(c, http.StatusConflict, "push endpoint already registered", apierr.CodePushEndpointConflict)
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": "subscribe failed"})
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

type aadhaarBody struct {
	QRPayload string `json:"qr_payload"`
	Name      string `json:"name"`
	DOB       string `json:"dob"`
	Gender    string `json:"gender"`
	UIDLast4  string `json:"uid_last4"`
	Consent   bool   `json:"consent" binding:"required"`
	Channel   string `json:"channel"`
	Confirm   bool   `json:"confirm"`
}

// TenantAadhaar handles POST /tenant/aadhaar.
func (h *Handlers) TenantAadhaar(c *gin.Context) {
	t := tenantFromContext(c)
	if t == nil {
		return
	}
	var body aadhaarBody
	if err := c.ShouldBindJSON(&body); err != nil || !body.Consent {
		c.JSON(http.StatusBadRequest, gin.H{"error": "consent required"})
		return
	}
	channel := body.Channel
	if channel == "" {
		channel = "tenant_app"
	}

	data := aadhaar.AadhaarData{
		Name:     body.Name,
		DOB:      body.DOB,
		Gender:   body.Gender,
		UIDLast4: body.UIDLast4,
	}
	partial := true
	fromQR := body.QRPayload != ""
	if fromQR {
		decoded, p, err := aadhaar.DecodeAadhaarQR(body.QRPayload)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "qr decode failed — use manual last-4 if the card has no Secure QR"})
			return
		}
		partial = p
		data = decoded
		if !body.Confirm {
			c.JSON(http.StatusOK, gin.H{
				"partial":       partial,
				"needs_confirm": true,
				"name":          data.Name,
				"dob":           data.DOB,
				"yob":           data.YOB,
				"gender":        data.Gender,
				"uid_last4":     data.UIDLast4,
				"verified":      data.Verified,
			})
			return
		}
		if body.Name != "" {
			data.Name = body.Name
		}
	}

	last4 := aadhaar.PersistableLast4(fromQR, data.Verified, data.UIDLast4, body.UIDLast4)
	if last4 != "" {
		if !aadhaarLast4Pattern.MatchString(last4) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "uid_last4 must be exactly 4 digits"})
			return
		}
		if err := aadhaar.GuardOverwrite(t.AadhaarLast4, last4); err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": "aadhaar last-4 already set"})
			return
		}
		nameChanged := data.Name != "" && data.Name != t.Name
		last4Changed := t.AadhaarLast4 == nil || *t.AadhaarLast4 != last4
		if last4Changed || nameChanged {
			cloned := *t
			if last4Changed {
				cloned.AadhaarLast4 = &last4
			}
			if nameChanged {
				cloned.Name = data.Name
			}
			if err := h.TenantStore.Update(c.Request.Context(), &cloned); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "update failed"})
				return
			}
			// F-P2-29: Never mutate the potentially cached *domain.Tenant pointer in place.
			// Invalidate cache first, then rebind local pointer to the updated copy.
			auth.InvalidateTenantCache(t.ID)
			t = &cloned
		}
	}

	if h.Events != nil {
		_ = aadhaar.RecordConsent(c.Request.Context(), h.Events, t.ID, t.PropertyID, channel, "aadhaar_kyc")
	}

	c.JSON(http.StatusOK, gin.H{
		"partial":       partial,
		"name":          data.Name,
		"dob":           data.DOB,
		"yob":           data.YOB,
		"gender":        data.Gender,
		"uid_last4":     data.UIDLast4,
		"verified":      data.Verified,
		"aadhaar_last4": t.AadhaarLast4,
	})
}

func tenantFromContext(c *gin.Context) *domain.Tenant {
	v, ok := c.Get(auth.ContextTenantKey)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"error": "access revoked"})
		return nil
	}
	t, ok := v.(*domain.Tenant)
	if !ok || t == nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "access revoked"})
		return nil
	}
	return t
}
