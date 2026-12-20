package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/crypto"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

// ---------------------------------------------------------------------
// Tenant Departures (ADR-009)
// ---------------------------------------------------------------------

type createDepartureBody struct {
	PlannedVacateDate  string  `json:"planned_vacate_date" binding:"required"` // "YYYY-MM-DD"
	DepositAmountPaise *int64  `json:"deposit_amount_paise"`
	Notes              *string `json:"notes"`
}

// OwnerCreateDeparture handles POST /owner/tenants/:id/departures.
func (h *Handlers) OwnerCreateDeparture(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	tenantID, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}

	var body createDepartureBody
	if err := c.ShouldBindJSON(&body); err != nil {
		respondErr(c, clientErr(http.StatusBadRequest, "invalid request body"))
		return
	}

	plannedDate, err := time.Parse("2006-01-02", strings.TrimSpace(body.PlannedVacateDate))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid planned_vacate_date format (must be YYYY-MM-DD)"})
		return
	}

	// Verify tenant exists and belongs to this property
	t, err := h.TenantStore.GetByID(c.Request.Context(), tenantID)
	if err != nil || t.PropertyID != pid {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}

	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}

	// Check if active departure exists
	existing, err := repo.GetActiveDepartureByTenant(c.Request.Context(), tenantID)
	if err == nil && existing != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "active departure already exists for tenant", "departure_id": existing.ID})
		return
	}

	collectedDeposit, err := repo.GetCollectedDepositPaise(c.Request.Context(), pid, tenantID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed calculating collected deposit"})
		return
	}

	var depositPaise int64
	if body.DepositAmountPaise != nil {
		if *body.DepositAmountPaise < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "deposit_amount_paise must be non-negative"})
			return
		}
		if *body.DepositAmountPaise > collectedDeposit {
			c.JSON(http.StatusBadRequest, gin.H{
				"error":     fmt.Sprintf("requested deposit %d exceeds collected deposit %d", *body.DepositAmountPaise, collectedDeposit),
				"code":      "payment.invalid_amount",
				"collected": collectedDeposit,
			})
			return
		}
		depositPaise = *body.DepositAmountPaise
	} else {
		depositPaise = collectedDeposit
	}

	now := time.Now().UTC()
	dep := &domain.TenantDeparture{
		TenantID:           tenantID,
		PropertyID:         pid,
		NoticeGivenAt:      now,
		PlannedVacateDate:  plannedDate,
		DepositAmountPaise: depositPaise,
		Status:             domain.DeparturePending,
		Notes:              body.Notes,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	if err := repo.CreateDeparture(c.Request.Context(), dep); err != nil {
		respondErr(c, err)
		return
	}

	c.JSON(http.StatusCreated, gin.H{"departure": dep})
}

type inspectDepartureBody struct {
	InspectedAt *time.Time `json:"inspected_at"`
	Notes       *string    `json:"notes"`
}

// OwnerInspectDeparture handles POST /owner/departures/:id/inspect.
func (h *Handlers) OwnerInspectDeparture(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	depID, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}

	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}

	dep, err := repo.GetDepartureByID(c.Request.Context(), depID)
	if err != nil || dep.PropertyID != pid {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}

	var body inspectDepartureBody
	_ = c.ShouldBindJSON(&body)

	inspectedAt := time.Now().UTC()
	if body.InspectedAt != nil && !body.InspectedAt.IsZero() {
		inspectedAt = body.InspectedAt.UTC()
	}

	if err := repo.UpdateDepartureInspection(c.Request.Context(), depID, inspectedAt, body.Notes); err != nil {
		respondErr(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"status": "inspected", "inspected_at": inspectedAt, "sla_deadline_at": inspectedAt.Add(24 * time.Hour)})
}

type addDeductionBody struct {
	Description      string  `json:"description" binding:"required"`
	AmountPaise      int64   `json:"amount_paise" binding:"required"`
	EvidencePhotoKey *string `json:"evidence_photo_key"`
	Status           string  `json:"status"` // agreed, disputed, waived
}

// OwnerAddDepartureDeduction handles POST /owner/departures/:id/deductions.
func (h *Handlers) OwnerAddDepartureDeduction(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	depID, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}

	var body addDeductionBody
	if err := c.ShouldBindJSON(&body); err != nil {
		respondErr(c, clientErr(http.StatusBadRequest, "invalid request body"))
		return
	}
	if body.AmountPaise <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "amount_paise must be positive"})
		return
	}

	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}

	dep, err := repo.GetDepartureByID(c.Request.Context(), depID)
	if err != nil || dep.PropertyID != pid {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}

	status := domain.DeductionAgreed
	if body.Status != "" {
		status = domain.DeductionStatus(body.Status)
	}

	ded := &domain.DepartureDeduction{
		DepartureID:      depID,
		Description:      strings.TrimSpace(body.Description),
		AmountPaise:      body.AmountPaise,
		EvidencePhotoKey: body.EvidencePhotoKey,
		Status:           status,
	}

	if err := repo.AddDeduction(c.Request.Context(), ded); err != nil {
		respondErr(c, err)
		return
	}

	c.JSON(http.StatusCreated, gin.H{"deduction": ded})
}

type settleDepartureBody struct {
	ActualVacateDate  string     `json:"actual_vacate_date" binding:"required"` // "YYYY-MM-DD"
	ProratedRentPaise int64      `json:"prorated_rent_paise"`
	PayeeID           *uuid.UUID `json:"payee_id"`
	SettlementMode    string     `json:"settlement_mode"` // "payout" (default) or "offline_cash"
	Notes             *string    `json:"notes"`
}

// OwnerSettleDeparture handles POST /owner/departures/:id/settle.
func (h *Handlers) OwnerSettleDeparture(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	depID, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}

	var body settleDepartureBody
	if err := c.ShouldBindJSON(&body); err != nil {
		respondErr(c, clientErr(http.StatusBadRequest, "invalid request body"))
		return
	}

	vacateDate, err := time.Parse("2006-01-02", strings.TrimSpace(body.ActualVacateDate))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid actual_vacate_date format (must be YYYY-MM-DD)"})
		return
	}

	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}

	dep, err := repo.GetDepartureByID(c.Request.Context(), depID)
	if err != nil || dep.PropertyID != pid {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}

	res, err := repo.SettleDepartureUnderLock(c.Request.Context(), postgres.SettleDepartureParams{
		DepartureID:       depID,
		ActualVacateDate:  vacateDate,
		ProratedRentPaise: body.ProratedRentPaise,
		PayeeID:           body.PayeeID,
		SettlementMode:    body.SettlementMode,
		Notes:             body.Notes,
	})
	if err != nil {
		respondErr(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"departure":                     res.Departure,
		"payout_item":                   res.PayoutItem,
		"due_adjustments":               res.DueAdjustments,
		"internal_payment_id":           res.InternalPaymentID,
		"outstanding_dues_netted_paise": res.OutstandingDuesNettedPaise,
		"unused_rent_refund_paise":      res.UnusedRentRefundPaise,
		"prorated_rent_owed_paise":      res.ProratedRentOwedPaise,
		"deductions_paise":              res.DeductionsPaise,
		"net_refund_paise":              res.NetRefundPaise,
		"receivable_balance_paise":      res.ReceivableBalancePaise,
	})
}

type disburseCashBody struct {
	ReceiptRef string  `json:"receipt_ref" binding:"required"`
	Notes      *string `json:"notes"`
	StepUpAuthInput
}

// OwnerDisburseDepartureCash handles POST /owner/departures/:id/disburse-cash.
func (h *Handlers) OwnerDisburseDepartureCash(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	uid, ok := userIDFromClaims(c)
	if !ok {
		return
	}
	depID, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}

	var body disburseCashBody
	if err := c.ShouldBindJSON(&body); err != nil {
		respondErr(c, clientErr(http.StatusBadRequest, "receipt_ref is required"))
		return
	}

	body.StepUpAuthInput.Purpose = departureCashPurpose(depID)
	body.StepUpAuthInput.BatchID = nil
	if _, ok := h.verifyDualControlOrStepUp(c, pid, uid, nil, body.StepUpAuthInput); !ok {
		return
	}

	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}

	dep, err := repo.DisburseDepartureCashUnderLock(c.Request.Context(), postgres.DisburseCashParams{
		DepartureID: depID,
		PropertyID:  pid,
		DisbursedBy: uid,
		ReceiptRef:  body.ReceiptRef,
		Notes:       body.Notes,
	})
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
		if errors.Is(err, domain.ErrForbidden) {
			c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
			return
		}
		respondErr(c, clientErr(http.StatusBadRequest, err.Error()))
		return
	}

	c.JSON(http.StatusOK, gin.H{"departure": dep})
}

// ---------------------------------------------------------------------
// Operational Payouts Subsystem (ADR-009)
// ---------------------------------------------------------------------

type createPayeeBody struct {
	TenantID   *uuid.UUID `json:"tenant_id"`
	PayeeType  string     `json:"payee_type" binding:"required"` // staff, vendor, tenant_deposit, guardian_deposit
	Name       string     `json:"name" binding:"required"`
	Phone      *string    `json:"phone"`
	AccountNum *string    `json:"account_number"`
	IFSC       *string    `json:"ifsc"`
	BankName   *string    `json:"bank_name"`
	UPIVPA     *string    `json:"upi_vpa"`
}

// OwnerCreatePayee handles POST /owner/payouts/payees.
func (h *Handlers) OwnerCreatePayee(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	if _, ok := userIDFromClaims(c); !ok {
		return
	}

	var body createPayeeBody
	if err := c.ShouldBindJSON(&body); err != nil {
		respondErr(c, clientErr(http.StatusBadRequest, "invalid request body"))
		return
	}

	cleanType := domain.PayeeType(strings.ToLower(strings.TrimSpace(body.PayeeType)))
	switch cleanType {
	case domain.PayeeTypeStaff, domain.PayeeTypeVendor, domain.PayeeTypeTenantDeposit, domain.PayeeTypeGuardianDeposit:
		// valid
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payee_type"})
		return
	}
	if cleanType == domain.PayeeTypeTenantDeposit || cleanType == domain.PayeeTypeGuardianDeposit {
		if body.TenantID == nil || *body.TenantID == uuid.Nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "tenant_id is required for deposit payees"})
			return
		}
		if h.TenantStore != nil {
			t, err := h.TenantStore.GetByID(c.Request.Context(), *body.TenantID)
			if err != nil || t.PropertyID != pid {
				c.JSON(http.StatusNotFound, gin.H{"error": "tenant not found on this property"})
				return
			}
		}
	}

	hasAcct := body.AccountNum != nil && strings.TrimSpace(*body.AccountNum) != ""
	hasUPI := body.UPIVPA != nil && strings.TrimSpace(*body.UPIVPA) != ""
	if !hasAcct && !hasUPI {
		c.JSON(http.StatusBadRequest, gin.H{"error": "either account_number or upi_vpa is required"})
		return
	}

	var acctIdentifier string
	var last4 *string
	var encryptedAcct []byte
	if hasAcct {
		raw := strings.TrimSpace(*body.AccountNum)
		if !accountNumPattern.MatchString(raw) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid bank account number format (must be 6-34 alphanumeric characters)"})
			return
		}
		if body.IFSC == nil || strings.TrimSpace(*body.IFSC) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "ifsc is required for bank account payees"})
			return
		}
		cleanIFSC := strings.ToUpper(strings.TrimSpace(*body.IFSC))
		if !ifscPattern.MatchString(cleanIFSC) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid IFSC format (must be 11 characters, e.g. HDFC0001234)"})
			return
		}
		body.IFSC = &cleanIFSC

		acctIdentifier = raw
		if len(raw) >= 4 {
			l4 := raw[len(raw)-4:]
			last4 = &l4
		} else {
			last4 = &raw
		}
		enc, err := crypto.EncryptWithKeyRing(h.getPayoutKeyRing(), []byte(raw))
		if err != nil {
			slog.Error("OwnerCreatePayee: failed to encrypt bank account", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to secure bank account"})
			return
		}
		encryptedAcct = enc
	} else {
		acctIdentifier = strings.TrimSpace(*body.UPIVPA)
	}

	salt := []byte(h.getChecksumSecret())
	acctHash := domain.ComputeAccountHash(salt, acctIdentifier)

	var phonePtr *string
	if body.Phone != nil && strings.TrimSpace(*body.Phone) != "" {
		norm := auth.NormalizePhone(*body.Phone)
		if norm != "" {
			phonePtr = &norm
		} else {
			raw := strings.TrimSpace(*body.Phone)
			phonePtr = &raw
		}
	}

	payee := &domain.PayoutPayee{
		PropertyID:             pid,
		TenantID:               body.TenantID,
		PayeeType:              cleanType,
		Name:                   strings.TrimSpace(body.Name),
		Phone:                  phonePtr,
		AccountNumberEncrypted: encryptedAcct,
		AccountNumberLast4:     last4,
		AccountNumberHash:      acctHash,
		IFSC:                   body.IFSC,
		BankName:               body.BankName,
		UPIVPA:                 body.UPIVPA,
		KeyVersion:             1,
		IsVerified:             false, // New payees must satisfy an explicit verification step
		VerifiedBy:             nil,
		VerifiedAt:             nil,
	}

	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}

	if err := repo.CreatePayee(c.Request.Context(), payee); err != nil {
		respondErr(c, err)
		return
	}

	c.JSON(http.StatusCreated, gin.H{"payee": payee})
}

// OwnerVerifyPayee handles POST /owner/payouts/payees/:id/verify.
func (h *Handlers) OwnerVerifyPayee(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	uid, ok := userIDFromClaims(c)
	if !ok {
		return
	}
	payeeID, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}

	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}

	payee, err := repo.VerifyPayee(c.Request.Context(), payeeID, pid, uid)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "payee not found"})
			return
		}
		respondErr(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"payee":               payee,
		"verification_status": "owner_attested",
		"verification_method": "owner_attestation",
	})
}

// OwnerVerifyPayeeProvider handles POST /owner/payouts/payees/:id/verify-provider.
// Performs synchronous Cashfree Secure ID bank account penny-drop verification for staff and vendor payees,
// promoting payee to 'provider_verified' required for Cashfree batch dispatch.
func (h *Handlers) OwnerVerifyPayeeProvider(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	uid, ok := userIDFromClaims(c)
	if !ok {
		return
	}
	payeeID, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}

	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}

	payee, err := repo.GetPayeeByID(c.Request.Context(), payeeID)
	if err != nil || payee == nil || payee.PropertyID != pid {
		c.JSON(http.StatusNotFound, gin.H{"error": "payee not found"})
		return
	}

	if payee.IsVerified && payee.VerificationStatus == domain.PayeeVerificationProviderVerified {
		c.JSON(http.StatusOK, gin.H{
			"payee":               payee,
			"verification_status": payee.VerificationStatus,
			"is_verified":         true,
		})
		return
	}

	// Deposit payees must be named after the KYC-verified tenant. Matching the bank
	// holder against an owner-typed payee name would let a third party's account pass.
	if payee.PayeeType == domain.PayeeTypeTenantDeposit && payee.TenantID != nil {
		if h.TenantStore == nil || h.KYCSvc == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "tenant identity verification unavailable"})
			return
		}
		tenant, tErr := h.TenantStore.GetByID(c.Request.Context(), *payee.TenantID)
		if tErr != nil || tenant == nil || tenant.PropertyID != pid {
			c.JSON(http.StatusNotFound, gin.H{"error": "payee not found"})
			return
		}
		ver, _, kycErr := h.KYCSvc.GetStatus(c.Request.Context(), tenant.ID)
		if kycErr != nil || ver == nil || ver.Status != domain.KYCStatusVerified || ver.NameMismatch ||
			!domain.IsNameMatch(tenant.Name, payee.Name) {
			apierr.RespondClientErr(c, http.StatusUnprocessableEntity, "payee name does not match the KYC-verified tenant identity", apierr.CodeBankNameMismatch)
			return
		}
	}

	var verifier BankAccountVerifier
	if h.BankVerifier != nil {
		verifier = h.BankVerifier
	} else if cf, ok := h.CashfreeClient.(BankAccountVerifier); ok {
		verifier = cf
	}

	if verifier == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "bank account verification service unavailable"})
		return
	}

	var decryptedAcct string
	if len(payee.AccountNumberEncrypted) > 0 {
		keyRing := h.getPayoutKeyRing()
		if keyRing != nil {
			dec, _, dErr := crypto.DecryptWithKeyRing(keyRing, payee.AccountNumberEncrypted)
			if dErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to decrypt account number"})
				return
			}
			decryptedAcct = string(dec)
		} else if len(h.PayoutEncryptionKey) == 32 {
			dec, _, dErr := crypto.Decrypt(h.PayoutEncryptionKey, payee.AccountNumberEncrypted)
			if dErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to decrypt account number"})
				return
			}
			decryptedAcct = string(dec)
		}
	}

	if decryptedAcct == "" || payee.IFSC == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "payee bank account or IFSC not configured"})
		return
	}

	cleanPhone := ""
	if payee.Phone != nil {
		cleanPhone = *payee.Phone
	}

	cleanName := SanitizeBankVerificationName(payee.Name)

	verifyResult, err := verifier.VerifyBankAccountSync(c.Request.Context(), cashfree.BankAccountVerificationRequest{
		BankAccount: decryptedAcct,
		IFSC:        *payee.IFSC,
		Name:        cleanName,
		Phone:       cleanPhone,
	})
	if err != nil {
		slog.Error("bank verification provider error for owner payee", "err", err, "payee_id", payee.ID)
		c.JSON(http.StatusBadGateway, gin.H{"error": "verification provider call failed"})
		return
	}

	if verifyResult == nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "empty response from verification provider"})
		return
	}

	if !verifyResult.IsValid() {
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error":       "bank account is invalid or inactive at destination bank",
			"code":        verifyResult.AccountStatusCode,
			"sub_code":    verifyResult.SubCode,
			"description": verifyResult.Message,
		})
		return
	}

	if !isAcceptableNameMatch(verifyResult.NameMatchResult, verifyResult.NameMatchScore) {
		apierr.RespondClientErr(c, http.StatusUnprocessableEntity, "bank account holder name does not match payee registered legal name", apierr.CodeBankNameMismatch)
		return
	}

	var scorePtr *float64
	if verifyResult.NameMatchScore != "" {
		if s, parseErr := strconv.ParseFloat(verifyResult.NameMatchScore, 64); parseErr == nil {
			scorePtr = &s
		}
	}

	updatedPayee, err := repo.MarkPayeeProviderVerified(
		c.Request.Context(),
		payee.ID,
		pid,
		verifyResult.ReferenceID,
		verifyResult.NameAtBank,
		verifyResult.NameMatchResult,
		scorePtr,
		uid,
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to persist provider verification"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"payee":               updatedPayee,
		"verification_status": updatedPayee.VerificationStatus,
		"is_verified":         true,
	})
}

// OwnerListPayees handles GET /owner/payouts/payees.
func (h *Handlers) OwnerListPayees(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}
	payees, err := repo.ListPayeesByProperty(c.Request.Context(), pid)
	if err != nil {
		respondErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"payees": payees})
}

// OwnerListUnbatchedPayoutItems handles GET /owner/payouts/items/unbatched.
func (h *Handlers) OwnerListUnbatchedPayoutItems(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}

	const defaultLimit = 50
	const maxLimit = 100
	limit := defaultLimit
	if l := strings.TrimSpace(c.Query("limit")); l != "" {
		if n, err := strconv.Atoi(l); err == nil && n > 0 {
			if n > maxLimit {
				n = maxLimit
			}
			limit = n
		}
	}

	var after *time.Time
	var afterID *uuid.UUID
	if cur := strings.TrimSpace(c.Query("cursor")); cur != "" {
		t, err := time.Parse(time.RFC3339Nano, cur)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid cursor"})
			return
		}
		after = &t
	}
	if cid := strings.TrimSpace(c.Query("cursor_id")); cid != "" {
		id, err := uuid.Parse(cid)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid cursor_id"})
			return
		}
		afterID = &id
	}
	if (after == nil) != (afterID == nil) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cursor and cursor_id must both be provided"})
		return
	}

	if paginated, ok := any(repo).(interface {
		ListUnbatchedPendingPayoutItemsPaginated(ctx context.Context, propertyID uuid.UUID, limit int, after *time.Time, afterID *uuid.UUID) ([]domain.PayoutItem, int, error)
	}); ok {
		items, totalCount, err := paginated.ListUnbatchedPendingPayoutItemsPaginated(c.Request.Context(), pid, limit, after, afterID)
		if err != nil {
			respondErr(c, err)
			return
		}
		hasMore := len(items) > limit
		if hasMore {
			items = items[:limit]
		}
		var nextCursor *string
		var nextCursorID *string
		if hasMore && len(items) > 0 {
			last := items[len(items)-1]
			ts := last.CreatedAt.UTC().Format(time.RFC3339Nano)
			id := last.ID.String()
			nextCursor = &ts
			nextCursorID = &id
		}
		c.JSON(http.StatusOK, gin.H{
			"items":          items,
			"limit":          limit,
			"total_count":    totalCount,
			"has_more":       hasMore,
			"next_cursor":    nextCursor,
			"next_cursor_id": nextCursorID,
		})
		return
	}

	items, err := repo.ListUnbatchedPendingPayoutItems(c.Request.Context(), pid)
	if err != nil {
		respondErr(c, err)
		return
	}
	totalCount := len(items)
	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	if items == nil {
		items = []domain.PayoutItem{}
	}
	c.JSON(http.StatusOK, gin.H{
		"items":          items,
		"limit":          limit,
		"total_count":    totalCount,
		"has_more":       hasMore,
		"next_cursor":    nil,
		"next_cursor_id": nil,
	})
}

// OwnerListPayoutBatches handles GET /owner/payouts/batches.
func (h *Handlers) OwnerListPayoutBatches(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}
	batches, err := repo.ListBatchesByProperty(c.Request.Context(), pid)
	if err != nil {
		respondErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"batches": batches})
}

// OwnerGetPayoutBatch handles GET /owner/payouts/batches/:id.
func (h *Handlers) OwnerGetPayoutBatch(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	batchID, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}
	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}
	batch, err := repo.GetBatchByID(c.Request.Context(), batchID)
	if err != nil || batch.PropertyID != pid {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	items, err := repo.ListPayoutItemsByBatch(c.Request.Context(), batchID)
	if err != nil {
		respondErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"batch": batch, "items": items})
}

type createBatchBody struct {
	Notes *string `json:"notes"`
}

// OwnerCreatePayoutBatch handles POST /owner/payouts/batches.
func (h *Handlers) OwnerCreatePayoutBatch(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	if !h.requirePropertyActiveModule(c, pid, "payouts") {
		return
	}
	uid, ok := userIDFromClaims(c)
	if !ok {
		return
	}

	var body createBatchBody
	if err := c.ShouldBindJSON(&body); err != nil && !errors.Is(err, io.EOF) {
		respondErr(c, clientErr(http.StatusBadRequest, "invalid request body: malformed json"))
		return
	}

	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}

	// Generate deterministic batch number
	randBytes := make([]byte, 3)
	_, _ = rand.Read(randBytes)
	batchNumber := fmt.Sprintf("BATCH-%s-%s", time.Now().Format("20060102"), hex.EncodeToString(randBytes))

	secret := []byte(h.getChecksumSecret())
	batch, items, err := repo.CreateBatchFromUnbatchedItems(c.Request.Context(), pid, uid, batchNumber, secret, body.Notes)
	if err != nil {
		if errors.Is(err, postgres.ErrNoUnbatchedPayoutItems) {
			respondErr(c, clientErr(http.StatusBadRequest, "no unbatched pending payout items found"))
			return
		}
		if errors.Is(err, domain.ErrPayeeCoolingOff) {
			// REQ-SEC-007: one or more payees was added < 24 h ago.
			respondErr(c, clientErr(http.StatusBadRequest, "batch blocked: one or more payees is within the 24-hour cooling-off period — wait until all payees are at least 24 hours old"))
			return
		}
		respondErr(c, err)
		return
	}

	c.JSON(http.StatusCreated, gin.H{"batch": batch, "items": items})
}

type approveBatchBody struct {
	ExpectedItemCount  int    `json:"expected_item_count" binding:"required"`
	ExpectedTotalPaise int64  `json:"expected_total_paise" binding:"required"`
	OTP                string `json:"otp"`
	FirebaseIDToken    string `json:"firebase_id_token"`
	ReauthConfirmation string `json:"reauth_confirmation"`
}

func maskPhone(phone string) string {
	cleaned := strings.TrimSpace(phone)
	if len(cleaned) <= 4 {
		return "****"
	}
	return strings.Repeat("*", len(cleaned)-4) + cleaned[len(cleaned)-4:]
}

// OwnerRequestPayoutBatchOTP handles POST /owner/payouts/batches/:id/approve/request-otp.
func (h *Handlers) OwnerRequestPayoutBatchOTP(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	uid, ok := userIDFromClaims(c)
	if !ok {
		return
	}
	batchID, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}

	batchStore := h.getPayoutBatchStore()
	if batchStore == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}

	batch, err := batchStore.GetBatchByID(c.Request.Context(), batchID)
	if err != nil || batch.PropertyID != pid {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	if batch.Status != domain.BatchDraft {
		respondErr(c, clientErr(http.StatusConflict, fmt.Sprintf("batch cannot request approval OTP from status '%s'", batch.Status)))
		return
	}

	if h.UserStore == nil || h.Auth == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "auth service not configured"})
		return
	}

	user, err := h.UserStore.GetByID(c.Request.Context(), uid)
	if err != nil {
		respondErr(c, clientErr(http.StatusUnauthorized, "authenticated owner account not found"))
		return
	}
	phone := strings.TrimSpace(user.Phone)
	if phone == "" {
		respondErr(c, clientErr(http.StatusBadRequest, "owner account has no registered phone for OTP step-up"))
		return
	}

	channel, destination, err := h.Auth.RequestStepUpOTPWithChannel(c.Request.Context(), phone, "payout_approval", &batchID)
	if err != nil {
		if errors.Is(err, auth.ErrRateLimited) {
			respondErr(c, clientErrWithCode(http.StatusTooManyRequests, "otp rate limit exceeded; please wait before requesting another code", apierr.CodeAuthRateLimited))
			return
		}
		if errors.Is(err, auth.ErrNoDeliveryChannel) {
			respondErr(c, clientErrWithCode(http.StatusUnprocessableEntity, "no delivery channel available for payout approval; please register a verified email or phone", apierr.CodeAuthNoDeliveryChannel))
			return
		}
		respondErr(c, fmt.Errorf("dispatch approval otp: %w", err))
		return
	}

	displayDest := destination
	if channel == "sms" {
		displayDest = maskPhone(destination)
	}

	c.JSON(http.StatusOK, gin.H{
		"message":     "payout approval code sent via " + channel,
		"channel":     channel,
		"destination": displayDest,
		"phone":       maskPhone(phone),
	})
}

// OwnerApprovePayoutBatch handles POST /owner/payouts/batches/:id/approve.
// Under the amended ADR-009 policy, property owners cannot directly approve or release
// payout batches. Release requires independent Platform Operations two-person
// maker-checker approval.
func (h *Handlers) OwnerApprovePayoutBatch(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	if !h.requirePropertyActiveModule(c, pid, "payouts") {
		return
	}
	apierr.Abort(c, http.StatusForbidden, "owners cannot directly approve or release payout batches; platform_ops maker-checker approval is required", apierr.CodeAuthForbidden)
	return
}

// legacyOwnerApprovePayoutBatchBody retained only for reference during migration.
func (h *Handlers) _unusedOwnerApprovePayoutBatchLegacy(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	if !h.requirePropertyActiveModule(c, pid, "payouts") {
		return
	}
	uid, ok := userIDFromClaims(c)
	if !ok {
		return
	}
	batchID, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}

	var body approveBatchBody
	if err := c.ShouldBindJSON(&body); err != nil {
		respondErr(c, clientErr(http.StatusBadRequest, "invalid request body: expected_item_count and expected_total_paise are required"))
		return
	}

	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}

	batch, err := repo.GetBatchByID(c.Request.Context(), batchID)
	if err != nil || batch.PropertyID != pid {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}

	if batch.Status != domain.BatchDraft {
		respondErr(c, clientErr(http.StatusConflict, fmt.Sprintf("batch cannot be approved from status '%s'", batch.Status)))
		return
	}

	// Affirmative verification check: must match batch item count and total paise
	if body.ExpectedItemCount != batch.ItemCount || body.ExpectedTotalPaise != batch.TotalAmountPaise {
		respondErr(c, clientErr(http.StatusBadRequest, fmt.Sprintf("batch affirmative verification mismatch: expected %d items totaling %d paise, batch has %d items totaling %d paise",
			body.ExpectedItemCount, body.ExpectedTotalPaise, batch.ItemCount, batch.TotalAmountPaise)))
		return
	}

	approvalMode, ok := h.verifyDualControlOrStepUp(c, pid, uid, &batch.CreatedBy, StepUpAuthInput{
		OTP:                body.OTP,
		ReauthConfirmation: body.ReauthConfirmation,
		FirebaseIDToken:    body.FirebaseIDToken,
		Purpose:            "payout_approval",
		BatchID:            &batchID,
	})
	if !ok {
		return
	}

	signingKey, keyID := h.getPayoutApprovalSigningKey()
	if len(signingKey) < domain.MinApprovalSigningKeyLength {
		if h.AppEnv == "production" || h.AppEnv == "staging" || h.PayoutDispatcher != nil {
			respondErr(c, fmt.Errorf("payout approval signing key not configured"))
			return
		}
		// In local development/test environments without a dispatcher, use a deterministic 32-byte key
		// to exercise signature verification without external configuration.
		signingKey = []byte("pg_payout_approval_dev_key_32bytes!")
		keyID = "dev-v1"
	}

	approvedBatch, snapshot, err := repo.ApproveBatchSigned(c.Request.Context(), pid, batchID, uid, signingKey, keyID)
	if err != nil {
		respondErr(c, err)
		return
	}
	_ = snapshot

	slog.Info("payout batch approved",
		"batch_id", approvedBatch.ID,
		"batch_number", approvedBatch.BatchNumber,
		"approved_by", uid,
		"approval_mode", approvalMode,
	)

	// Auto-dispatch: if payout_auto_dispatch is enabled for this property,
	// initiate the batch transfer transaction so the durable outbox worker
	// picks it up. The worker is the sole dispatcher (Decision 4); this call
	// only enqueues the outbox event and transitions the batch to 'processing'.
	if h.PayoutDispatcher != nil {
		autoDispatch := false
		if st, err := h.getPropertySettings(c.Request.Context(), pid); err == nil && st != nil {
			autoDispatch = st.PayoutAutoDispatch
		}
		if autoDispatch {
			if updatedBatch, _, err := repo.InitiateBatchTransferTx(c.Request.Context(), batchID); err == nil {
				approvedBatch = updatedBatch
			} else {
				slog.Error("failed to initiate auto-dispatch transfer for approved batch", "batch_id", batchID, "err", err)
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"batch":         approvedBatch,
		"approval_mode": approvalMode,
	})
}

// OwnerExportPayoutBatch handles GET /owner/payouts/batches/:id/export.
func (h *Handlers) OwnerExportPayoutBatch(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	batchID, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}

	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}

	batch, err := repo.GetBatchByID(c.Request.Context(), batchID)
	if err != nil || batch.PropertyID != pid {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}

	// Gated on approval: draft or in-flight processing batches cannot be exported
	if batch.Status != domain.BatchApproved && batch.Status != domain.BatchCompleted {
		respondErr(c, clientErr(http.StatusConflict, fmt.Sprintf("payout batch is in status '%s'; only approved or completed batches can be exported", batch.Status)))
		return
	}

	items, err := repo.ListPayoutItemsByBatch(c.Request.Context(), batchID)
	if err != nil {
		respondErr(c, err)
		return
	}

	// Active Checksum Verification Gate:
	// Verify that current item rows strictly match the approved HMAC checksum.
	secret := []byte(h.getChecksumSecret())
	computedChecksum := domain.ComputeBatchChecksum(secret, items)
	if batch.FileChecksum != nil && *batch.FileChecksum != "" {
		if !hmac.Equal([]byte(*batch.FileChecksum), []byte(computedChecksum)) {
			slog.Error("payout batch checksum mismatch on export - possible tampering or manual mutation",
				"batch_id", batch.ID,
				"batch_number", batch.BatchNumber,
				"stored_checksum", *batch.FileChecksum,
				"computed_checksum", computedChecksum,
			)
			respondErr(c, clientErr(http.StatusConflict, "payout batch checksum mismatch"))
			return
		}
	}

	actorID, _ := userIDFromClaims(c)
	checksumVal := ""
	if batch.FileChecksum != nil {
		checksumVal = *batch.FileChecksum
	}
	slog.Info("payout batch exported",
		"audit", "payout_export",
		"actor_id", actorID,
		"property_id", pid,
		"batch_id", batch.ID,
		"batch_number", batch.BatchNumber,
		"row_count", len(items),
		"checksum", checksumVal,
	)

	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=\"payout_%s.csv\"", batch.BatchNumber))
	if batch.FileChecksum != nil {
		c.Header("X-Batch-Checksum", *batch.FileChecksum)
	}

	writer := csv.NewWriter(c.Writer)
	defer writer.Flush()

	// Write CSV Header
	_ = writer.Write([]string{
		"Reference Number",
		"Payee ID",
		"Purpose",
		"Period",
		"Amount (Paise)",
		"Amount (INR)",
		"Status",
		"UTR",
		"Created At",
	})

	for _, it := range items {
		inr := formatPaiseToINR(it.AmountPaise)
		utr := ""
		if it.UTR != nil {
			utr = *it.UTR
		}
		_ = writer.Write([]string{
			sanitizeCSVCell(it.ReferenceNumber),
			it.PayeeID.String(),
			sanitizeCSVCell(it.Purpose),
			sanitizeCSVCell(it.PeriodLabel),
			fmt.Sprintf("%d", it.AmountPaise),
			inr,
			string(it.Status),
			sanitizeCSVCell(utr),
			it.CreatedAt.Format(time.RFC3339),
		})
	}
}

// sanitizeCSVCell prefixes any cell value beginning with formula-trigger characters with a single quote.
func sanitizeCSVCell(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	default:
		return s
	}
}

// formatPaiseToINR formats an integer paise balance to an INR string with exact 2-decimal precision without float conversion.
func formatPaiseToINR(paise int64) string {
	sign := ""
	if paise < 0 {
		sign = "-"
		paise = -paise
	}
	return fmt.Sprintf("%s%d.%02d", sign, paise/100, paise%100)
}

// Helper methods
func (h *Handlers) getPayoutBatchStore() PayoutBatchStore {
	if h.PayoutBatchRepo != nil {
		return h.PayoutBatchRepo
	}
	repo := h.getPayoutRepo()
	if repo != nil {
		return repo
	}
	return nil
}

func (h *Handlers) getPayoutRepo() *postgres.PayoutRepo {
	if h.PayoutRepo != nil {
		return h.PayoutRepo
	}
	pool := h.AppPool
	if pool == nil {
		pool = h.Pool
	}
	if pool != nil {
		return postgres.NewPayoutRepo(pool, h.Finance)
	}
	return nil
}

// getChecksumSecret returns the HMAC key used to sign payout batch export files.
// REQ-SEC-008: In production PAYOUT_CHECKSUM_SECRET must be set (enforced at startup by config.Load).
// In non-production environments falls back to JWTSecret. Never uses a hard-coded literal.
func (h *Handlers) getChecksumSecret() string {
	if h.PayoutChecksumSecret != "" {
		return h.PayoutChecksumSecret
	}
	if h.JWTSecret != "" {
		return h.JWTSecret
	}
	// Neither secret is configured — the server was started with a broken config.
	// Panic immediately so the error is never silently swallowed.
	panic("getChecksumSecret: neither PayoutChecksumSecret nor JWTSecret is configured")
}

// getPayoutApprovalSigningKey returns the dedicated HMAC secret and keyID used to sign immutable payout approval snapshots.
// It uses PayoutApprovalKeyRing exclusively, ensuring the active KID is always selected for signing.
// Legacy and cross-domain secret fallbacks are strictly forbidden to enforce cryptographic isolation.
func (h *Handlers) getPayoutApprovalSigningKey() ([]byte, string) {
	if h.PayoutApprovalKeyRing != nil {
		k, kid, err := h.PayoutApprovalKeyRing.ActiveKey()
		if err == nil && len(k) >= domain.MinApprovalSigningKeyLength {
			return k, kid
		}
	}
	return nil, ""
}

func (h *Handlers) getPayoutKeyRing() *crypto.KeyRing {
	if h.PayoutKeyRing != nil {
		return h.PayoutKeyRing
	}
	key := h.getPayoutEncryptionKey()
	kr, _ := crypto.NewKeyRing(crypto.CurrentKeyVersion, key)
	return kr
}

func (h *Handlers) getPayoutEncryptionKey() []byte {
	if len(h.PayoutEncryptionKey) == 32 {
		return h.PayoutEncryptionKey
	}
	return crypto.DeriveKey(h.getChecksumSecret())
}

func (h *Handlers) getPropertySettings(ctx context.Context, pid uuid.UUID) (*domain.PropertySettings, error) {
	if pss, ok := h.PropertyStore.(interface {
		GetSettings(context.Context, uuid.UUID) (*domain.PropertySettings, error)
	}); ok {
		return pss.GetSettings(ctx, pid)
	}
	pool := h.AppPool
	if pool == nil {
		pool = h.Pool
	}
	if pool != nil {
		repo := postgres.NewPropertyRepo(pool)
		return repo.GetSettings(ctx, pid)
	}
	defaults := domain.DefaultPropertySettings(pid)
	return &defaults, nil
}

// OwnerDispatchPayoutBatch handles POST /owner/payouts/batches/:id/dispatch.
// It initiates automated Cashfree Transfers V2 batch transfer for an approved batch.
func (h *Handlers) OwnerDispatchPayoutBatch(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	if !h.requirePropertyActiveModule(c, pid, "payouts") {
		return
	}
	batchID, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}

	repo := h.getPayoutRepo()
	if repo == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "payout repo not configured"})
		return
	}

	batch, err := repo.GetBatchByID(c.Request.Context(), batchID)
	if err != nil || batch.PropertyID != pid {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}

	if batch.Status != domain.BatchApproved {
		respondErr(c, clientErr(http.StatusConflict, fmt.Sprintf("payout batch is in status '%s'; only approved batches can be dispatched", batch.Status)))
		return
	}
	approvalStore, ok := h.getPayoutPlatformStore().(PayoutBatchApprovalStore)
	if !ok || approvalStore == nil {
		apierr.Abort(c, http.StatusServiceUnavailable, "payout batch approval store unavailable", apierr.Code("service.unavailable"))
		return
	}
	approved, err := approvalStore.HasApprovedBatchApprovalCase(c.Request.Context(), batchID)
	if err != nil {
		respondErr(c, err)
		return
	}
	if !approved {
		apierr.Abort(c, http.StatusForbidden, "dispatch requires an independently approved platform_ops batch approval case", apierr.CodeAuthForbidden)
		return
	}

	if h.PayoutDispatcher == nil {
		respondErr(c, clientErr(http.StatusBadRequest, "automated payout dispatch is not enabled or credentials are not configured on this server"))
		return
	}

	// Atomically transitions batch and items to 'processing' and enqueues outbox event
	updatedBatch, items, err := repo.InitiateBatchTransferTx(c.Request.Context(), batchID)
	if err != nil {
		respondErr(c, err)
		return
	}

	// The durable outbox worker is the sole dispatcher. The outbox event was
	// enqueued by InitiateBatchTransferTx above; the worker will claim it via
	// lease fencing. No inline goroutine is started here: a fire-and-forget
	// goroutine racing the worker violated Decision 4 (single dispatcher).
	c.JSON(http.StatusOK, gin.H{
		"batch": updatedBatch,
		"items": items,
	})
}
