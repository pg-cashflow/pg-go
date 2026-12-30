package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

// RoomOccupancy represents the occupancy status of an individual room.
type RoomOccupancy struct {
	ID           uuid.UUID `json:"id"`
	RoomNumber   string    `json:"room_number"`
	Capacity     int       `json:"capacity"`
	OccupiedBeds int       `json:"occupied_beds"`
	VacantBeds   int       `json:"vacant_beds"`
	IsVacant     bool      `json:"is_vacant"`
	TenantNames  []string  `json:"tenant_names,omitempty"`
}

// FloorOccupancy represents aggregated occupancy and room vacancies for a floor.
type FloorOccupancy struct {
	FloorID          uuid.UUID       `json:"floor_id"`
	FloorNumber      int             `json:"floor_number"`
	FloorName        string          `json:"floor_name"`
	TotalRooms       int             `json:"total_rooms"`
	OccupiedRooms    int             `json:"occupied_rooms"`
	VacantRooms      int             `json:"vacant_rooms"`
	CapacityBeds     int             `json:"capacity_beds"`
	OccupiedBeds     int             `json:"occupied_beds"`
	VacantBeds       int             `json:"vacant_beds"`
	OccupancyRatePct float64         `json:"occupancy_rate_pct"`
	Rooms            []RoomOccupancy `json:"rooms"`
}

// OccupancyMetrics holds aggregated property-level and floor-level occupancy details.
type OccupancyMetrics struct {
	CapacityBeds        int              `json:"capacity_beds"`
	OccupiedBeds        int              `json:"occupied_beds"`
	VacantBeds          int              `json:"vacant_beds"`
	BedsAtRisk          int              `json:"beds_at_risk"`
	TotalRooms          int              `json:"total_rooms"`
	OccupiedRooms       int              `json:"occupied_rooms"`
	VacantRooms         int              `json:"vacant_rooms"`
	OccupancyRateBps    int              `json:"occupancy_rate_bps"`
	OccupancyRatePct    float64          `json:"occupancy_rate_pct"`
	ReservedBeds        int              `json:"reserved_beds"`
	OverCapacityBeds    int              `json:"over_capacity_beds"`
	AvailableNormalBeds int              `json:"available_normal_beds"`
	OccupancyRevision   int64            `json:"occupancy_revision"`
	Floors              []FloorOccupancy `json:"floors"`
}

type PropertyOccupancySummary struct {
	CapacityBeds     int     `json:"capacity_beds"`
	OccupiedBeds     int     `json:"occupied_beds"`
	VacantBeds       int     `json:"vacant_beds"`
	BedsAtRisk       int     `json:"beds_at_risk"`
	TotalRooms       int     `json:"total_rooms"`
	OccupiedRooms    int     `json:"occupied_rooms"`
	VacantRooms      int     `json:"vacant_rooms"`
	OccupancyRateBps int     `json:"occupancy_rate_bps"`
	OccupancyRatePct float64 `json:"occupancy_rate_pct"`
}

type MonthlyCashFlowItem struct {
	Month                string `json:"month"` // "YYYY-MM"
	IncomeCollectedPaise int64  `json:"income_collected_paise"`
	TotalExpensesPaise   int64  `json:"total_expenses_paise"`
	NetCashFlowPaise     int64  `json:"net_cash_flow_paise"`
}

type OwnerDashboardSummaryResponse struct {
	PropertyID          uuid.UUID                `json:"property_id"`
	Period              string                   `json:"period"`
	TotalOccupancy      PropertyOccupancySummary `json:"total_occupancy"`
	FloorOccupancy      []FloorOccupancy         `json:"floor_occupancy"`
	TotalCollectedPaise int64                    `json:"total_collected_paise"`
	TotalPendingPaise   int64                    `json:"total_pending_paise"`
	TotalExpensePaise   int64                    `json:"total_expense_paise"`
	NetCashFlowPaise    int64                    `json:"net_cash_flow_paise"`
	CollectionPct       float64                  `json:"collection_percentage"`
	MonthlyCashFlow     []MonthlyCashFlowItem    `json:"monthly_cash_flow"`
	AsOf                time.Time                `json:"as_of"`
	// PayoutEmailMissing is true when this owner account has no email on
	// file. Payout approval step-up OTP is email-only (ADR auth contract
	// §4.3), so an owner in this state will hit a hard 422
	// AUTH_NO_DELIVERY_CHANNEL the first time they try to approve a payout
	// batch. Surfaced here (not just a one-time pre-launch SQL audit) so the
	// owner dashboard can show a standing "add your email" banner and the
	// gap doesn't silently regress as new owners sign up post-launch.
	PayoutEmailMissing bool `json:"payout_email_missing"`
	// PayoutCashfreeApprovalsPendingCount is the count of transfers waiting for manual approval
	// in Cashfree Merchant Dashboard under Payout Protect.
	PayoutCashfreeApprovalsPendingCount int `json:"payout_cashfree_approvals_pending_count"`
	// PaymentQuarantineNeedsReviewCount is the count of superseded Cashfree orders requiring owner manual review.
	PaymentQuarantineNeedsReviewCount int `json:"payment_quarantine_needs_review_count"`
}

func (h *Handlers) computeOccupancyMetrics(c *gin.Context, pid uuid.UUID) (OccupancyMetrics, error) {
	ctx := c.Request.Context()

	var floors []domain.Floor
	var rooms []domain.Room
	if h.GamificationStore != nil {
		var err error
		floors, err = h.GamificationStore.ListFloors(ctx, pid)
		if err != nil {
			return OccupancyMetrics{}, fmt.Errorf("list floors: %w", err)
		}
		rooms, err = h.GamificationStore.ListRooms(ctx, pid)
		if err != nil {
			return OccupancyMetrics{}, fmt.Errorf("list rooms: %w", err)
		}
	}

	var tenants []domain.Tenant
	if h.TenantStore != nil {
		var err error
		tenants, err = h.TenantStore.ListByProperty(ctx, pid)
		if err != nil {
			return OccupancyMetrics{}, fmt.Errorf("list tenants: %w", err)
		}
	}

	// Filter active tenants and track notice/risk
	var activeTenants []domain.Tenant
	bedsAtRisk := 0
	for _, t := range tenants {
		if t.Status == domain.TenantStatusActive {
			activeTenants = append(activeTenants, t)
			if t.NoticeGivenAt != nil {
				bedsAtRisk++
			}
		}
	}

	// Index active tenants by room_id and room_number
	tenantsByRoomID := make(map[uuid.UUID][]domain.Tenant)
	tenantsByRoomNum := make(map[string][]domain.Tenant)
	assignedTenantIDs := make(map[uuid.UUID]bool)

	for _, t := range activeTenants {
		if t.RoomID != nil && *t.RoomID != uuid.Nil {
			tenantsByRoomID[*t.RoomID] = append(tenantsByRoomID[*t.RoomID], t)
			assignedTenantIDs[t.ID] = true
		}
		if t.RoomNumber != nil && strings.TrimSpace(*t.RoomNumber) != "" {
			k := strings.ToUpper(strings.TrimSpace(*t.RoomNumber))
			tenantsByRoomNum[k] = append(tenantsByRoomNum[k], t)
		}
	}

	// If no rooms are configured in GamificationStore, synthesize rooms from tenants' room numbers
	if len(rooms) == 0 {
		seenRoomNums := make(map[string]bool)
		for _, t := range activeTenants {
			if t.RoomNumber != nil && strings.TrimSpace(*t.RoomNumber) != "" {
				rn := strings.TrimSpace(*t.RoomNumber)
				upper := strings.ToUpper(rn)
				if !seenRoomNums[upper] {
					cnt := len(tenantsByRoomNum[upper])
					if cnt < 1 {
						cnt = 1
					} else if cnt > 32767 {
						cnt = 32767
					}
					roomCap := int16(cnt) // #nosec G115
					syntheticID := uuid.NewMD5(pid, []byte(upper))
					rooms = append(rooms, domain.Room{
						ID:         syntheticID,
						PropertyID: pid,
						RoomNumber: rn,
						Capacity:   roomCap,
					})
				}
			}
		}
	}

	// Build map of floorID -> *FloorOccupancy
	floorMap := make(map[uuid.UUID]*FloorOccupancy)
	for _, fl := range floors {
		flCopy := fl
		name := flCopy.Name
		if name == "" {
			name = fmt.Sprintf("Floor %d", flCopy.FloorNumber)
		}
		floorMap[fl.ID] = &FloorOccupancy{
			FloorID:     fl.ID,
			FloorNumber: fl.FloorNumber,
			FloorName:   name,
			Rooms:       []RoomOccupancy{},
		}
	}

	// Prepare an unassigned / general floor for rooms without valid floor_id
	var unassignedFloor *FloorOccupancy
	getUnassignedFloor := func() *FloorOccupancy {
		if unassignedFloor == nil {
			unassignedFloor = &FloorOccupancy{
				FloorID:     uuid.Nil,
				FloorNumber: 999,
				FloorName:   "Ground / General",
				Rooms:       []RoomOccupancy{},
			}
		}
		return unassignedFloor
	}

	// Process each room
	for _, rm := range rooms {
		matched := tenantsByRoomID[rm.ID]
		rnKey := strings.ToUpper(strings.TrimSpace(rm.RoomNumber))
		if candidateTenants, ok := tenantsByRoomNum[rnKey]; ok {
			for _, ct := range candidateTenants {
				if !assignedTenantIDs[ct.ID] {
					matched = append(matched, ct)
					assignedTenantIDs[ct.ID] = true
				}
			}
		}

		capVal := int(rm.Capacity)
		if capVal <= 0 {
			capVal = len(matched)
			if capVal <= 0 {
				capVal = 1
			}
		}
		occBeds := len(matched)
		vacBeds := capVal - occBeds
		if vacBeds < 0 {
			vacBeds = 0
		}

		var tNames []string
		for _, mt := range matched {
			if mt.Name != "" {
				tNames = append(tNames, mt.Name)
			}
		}

		roomOcc := RoomOccupancy{
			ID:           rm.ID,
			RoomNumber:   rm.RoomNumber,
			Capacity:     capVal,
			OccupiedBeds: occBeds,
			VacantBeds:   vacBeds,
			IsVacant:     occBeds == 0,
			TenantNames:  tNames,
		}

		targetFloor := floorMap[rm.FloorId]
		if targetFloor == nil {
			targetFloor = getUnassignedFloor()
		}
		targetFloor.Rooms = append(targetFloor.Rooms, roomOcc)
	}

	// Aggregate per-floor stats
	var resultFloors []FloorOccupancy
	for _, fl := range floorMap {
		aggregateFloor(fl)
		resultFloors = append(resultFloors, *fl)
	}
	if unassignedFloor != nil {
		aggregateFloor(unassignedFloor)
		resultFloors = append(resultFloors, *unassignedFloor)
	}

	// Sort floors by FloorNumber ascending
	sort.Slice(resultFloors, func(i, j int) bool {
		return resultFloors[i].FloorNumber < resultFloors[j].FloorNumber
	})

	// Property-wide aggregation
	totalRooms := 0
	occupiedRooms := 0
	vacantRooms := 0
	capacityBeds := 0
	occupiedBeds := 0

	for _, fl := range resultFloors {
		totalRooms += fl.TotalRooms
		occupiedRooms += fl.OccupiedRooms
		vacantRooms += fl.VacantRooms
		capacityBeds += fl.CapacityBeds
		occupiedBeds += fl.OccupiedBeds
	}

	// Fallback to h.occupancy if no room-level capacity was found
	if capacityBeds == 0 && len(activeTenants) > 0 {
		occ := h.occupancy(c, pid)
		capacityBeds = occ.CapacityBeds
		occupiedBeds = occ.OccupiedBeds
		bedsAtRisk = occ.BedsAtRisk
	}

	vacantBeds := capacityBeds - occupiedBeds
	if vacantBeds < 0 {
		vacantBeds = 0
	}

	occRatePct := 0.0
	occRateBps := 0
	if capacityBeds > 0 {
		occRatePct = float64(occupiedBeds) / float64(capacityBeds) * 100.0
		occRateBps = int(occRatePct * 100.0)
	}

	metrics := OccupancyMetrics{
		CapacityBeds:     capacityBeds,
		OccupiedBeds:     occupiedBeds,
		VacantBeds:       vacantBeds,
		BedsAtRisk:       bedsAtRisk,
		TotalRooms:       totalRooms,
		OccupiedRooms:    occupiedRooms,
		VacantRooms:      vacantRooms,
		OccupancyRateBps: occRateBps,
		OccupancyRatePct: occRatePct,
		Floors:           resultFloors,
	}
	if pool := h.appOrMaintPool(); pool != nil {
		snap, err := postgres.PropertyAdmissionSnapshot(ctx, pool, pid)
		if err == nil {
			metrics.ReservedBeds = snap.ReservedBeds
			metrics.OverCapacityBeds = snap.OverCapacityBeds
			metrics.AvailableNormalBeds = snap.AvailableNormalBeds
			metrics.OccupancyRevision = snap.OccupancyRevision
		}
	}
	return metrics, nil
}

// OwnerOccupancy handles GET /owner/occupancy.
// Returns aggregated bed capacity, occupancy counts, vacant beds, basis points,
// and complete floor-by-floor room vacancy breakdown.
func (h *Handlers) OwnerOccupancy(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}

	occ, err := h.computeOccupancyMetrics(c, pid)
	if err != nil {
		slog.ErrorContext(c.Request.Context(), "failed to compute occupancy metrics", "err", err, "property_id", pid)
		c.JSON(http.StatusInternalServerError, apierr.ErrorEnvelope{Error: "failed to compute occupancy metrics"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"property_id":           pid,
		"capacity_beds":         occ.CapacityBeds,
		"occupied_beds":         occ.OccupiedBeds,
		"vacant_beds":           occ.VacantBeds,
		"beds_at_risk":          occ.BedsAtRisk,
		"reserved_beds":         occ.ReservedBeds,
		"over_capacity_beds":    occ.OverCapacityBeds,
		"available_normal_beds": occ.AvailableNormalBeds,
		"occupancy_revision":    occ.OccupancyRevision,
		"total_rooms":           occ.TotalRooms,
		"occupied_rooms":        occ.OccupiedRooms,
		"vacant_rooms":          occ.VacantRooms,
		"occupancy_rate_bps":    occ.OccupancyRateBps,
		"occupancy_rate_pct":    occ.OccupancyRatePct,
		"floors":                occ.Floors,
		"as_of":                 time.Now().UTC(),
	})
}

func (h *Handlers) computeMonthlyCashFlow(ctx context.Context, pid uuid.UUID, months int) ([]MonthlyCashFlowItem, error) {
	if months <= 0 {
		months = 6
	}
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		loc = time.FixedZone("IST", 5*3600+1800)
	}
	now := time.Now().In(loc)

	var items []MonthlyCashFlowItem
	for i := months - 1; i >= 0; i-- {
		mDate := now.AddDate(0, -i, 0)
		period := mDate.Format("2006-01")

		var collected int64
		if h.Payments != nil {
			recon, err := h.Payments.BuildSummary(ctx, pid, period)
			if err != nil {
				return nil, fmt.Errorf("payments summary for %s: %w", period, err)
			}
			if recon != nil {
				collected = recon.RentCollected
			}
		}

		var expenses int64
		if h.Finance != nil {
			sum, err := h.Finance.OperatingSummary(ctx, pid, period, collected)
			if err != nil {
				return nil, fmt.Errorf("operating summary for %s: %w", period, err)
			}
			if sum != nil {
				expenses = sum.OpexPaise
			}
		}

		items = append(items, MonthlyCashFlowItem{
			Month:                period,
			IncomeCollectedPaise: collected,
			TotalExpensesPaise:   expenses,
			NetCashFlowPaise:     collected - expenses,
		})
	}
	return items, nil
}

// OwnerDashboardSummary handles GET /owner/dashboard/summary (Requirements 1 & 8 & 20).
// Returns single server-side dashboard response with:
// - Total occupancy for each floor
// - Total occupancy for the property
// - Monthly cash flow
// - Total collected amount
// - Total pending amount
// - Total expense amount
// - Net cash flow
// - Collection percentage
// All financial amounts in integer paise, calculated server-side.
func (h *Handlers) OwnerDashboardSummary(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}

	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		loc = time.FixedZone("IST", 5*3600+1800)
	}
	period := c.DefaultQuery("period", time.Now().In(loc).Format("2006-01"))

	ctx := c.Request.Context()
	occ, err := h.computeOccupancyMetrics(c, pid)
	if err != nil {
		slog.ErrorContext(ctx, "failed to compute occupancy metrics", "err", err, "property_id", pid)
		c.JSON(http.StatusInternalServerError, apierr.ErrorEnvelope{Error: "failed to compute occupancy metrics"})
		return
	}

	var rentCollected int64
	var pendingRent int64
	if h.Payments != nil {
		recon, err := h.Payments.BuildSummary(ctx, pid, period)
		if err != nil {
			slog.ErrorContext(ctx, "failed to build payments summary", "err", err, "property_id", pid)
			c.JSON(http.StatusInternalServerError, apierr.ErrorEnvelope{Error: "failed to build payments summary"})
			return
		}
		if recon != nil {
			rentCollected = recon.RentCollected
			pendingRent = recon.OutstandingRent
		}
	}

	var totalExpense int64
	if h.Finance != nil {
		sum, err := h.Finance.OperatingSummary(ctx, pid, period, rentCollected)
		if err != nil {
			slog.ErrorContext(ctx, "failed to build operating summary", "err", err, "property_id", pid)
			c.JSON(http.StatusInternalServerError, apierr.ErrorEnvelope{Error: "failed to build operating summary"})
			return
		}
		if sum != nil {
			totalExpense = sum.OpexPaise
		}
	}

	netCashFlow := rentCollected - totalExpense
	totalBilled := rentCollected + pendingRent
	collectionPct := 0.0
	if totalBilled > 0 {
		collectionPct = float64(rentCollected) / float64(totalBilled) * 100.0
	}

	monthlyCashFlow, err := h.computeMonthlyCashFlow(ctx, pid, 6)
	if err != nil {
		slog.ErrorContext(ctx, "failed to compute monthly cash flow", "err", err, "property_id", pid)
		c.JSON(http.StatusInternalServerError, apierr.ErrorEnvelope{Error: "failed to compute monthly cash flow"})
		return
	}

	payoutEmailMissing := false
	if uid, ok := userIDFromClaims(c); ok && h.UserStore != nil {
		if u, err := h.UserStore.GetByID(ctx, uid); err == nil && u != nil {
			payoutEmailMissing = strings.TrimSpace(u.Email) == ""
		}
	}

	payoutApprovalsPending := 0
	if h.PayoutRepo != nil {
		if cnt, err := h.PayoutRepo.CountPendingCashfreeApprovalsByProperty(ctx, pid); err == nil {
			payoutApprovalsPending = cnt
		}
	}

	quarantineNeedsReviewCount := 0
	if h.PaymentIntentQuarantine != nil {
		if cnt, err := h.PaymentIntentQuarantine.CountNeedsReviewByProperty(ctx, pid); err == nil {
			quarantineNeedsReviewCount = cnt
		}
	}

	c.JSON(http.StatusOK, OwnerDashboardSummaryResponse{
		PropertyID: pid,
		Period:     period,
		TotalOccupancy: PropertyOccupancySummary{
			CapacityBeds:     occ.CapacityBeds,
			OccupiedBeds:     occ.OccupiedBeds,
			VacantBeds:       occ.VacantBeds,
			BedsAtRisk:       occ.BedsAtRisk,
			TotalRooms:       occ.TotalRooms,
			OccupiedRooms:    occ.OccupiedRooms,
			VacantRooms:      occ.VacantRooms,
			OccupancyRateBps: occ.OccupancyRateBps,
			OccupancyRatePct: occ.OccupancyRatePct,
		},
		FloorOccupancy:                      occ.Floors,
		TotalCollectedPaise:                 rentCollected,
		TotalPendingPaise:                   pendingRent,
		TotalExpensePaise:                   totalExpense,
		NetCashFlowPaise:                    netCashFlow,
		CollectionPct:                       collectionPct,
		MonthlyCashFlow:                     monthlyCashFlow,
		AsOf:                                time.Now().UTC(),
		PayoutEmailMissing:                  payoutEmailMissing,
		PayoutCashfreeApprovalsPendingCount: payoutApprovalsPending,
		PaymentQuarantineNeedsReviewCount:   quarantineNeedsReviewCount,
	})
}

// OwnerListQuarantinedIntents handles GET /owner/payments/quarantine.
func (h *Handlers) OwnerListQuarantinedIntents(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	if h.PaymentIntentQuarantine == nil {
		c.JSON(http.StatusOK, gin.H{
			"items":               []domain.PaymentIntentQuarantine{},
			"quarantined_intents": []domain.PaymentIntentQuarantine{},
			"count":               0,
		})
		return
	}

	statusFilter := strings.TrimSpace(c.Query("status"))
	limit := 50
	if l := strings.TrimSpace(c.Query("limit")); l != "" {
		if n, err := strconv.Atoi(l); err == nil && n > 0 && n <= 100 {
			limit = n
		}
	}

	list, err := h.PaymentIntentQuarantine.ListByProperty(c.Request.Context(), pid, statusFilter, limit)
	if err != nil {
		slog.Error("failed to list quarantined payment intents", "property_id", pid, "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list quarantined payment intents"})
		return
	}
	if list == nil {
		list = []domain.PaymentIntentQuarantine{}
	}

	c.JSON(http.StatusOK, gin.H{
		"items":               list,
		"quarantined_intents": list,
		"count":               len(list),
	})
}

// OwnerMonthlyCashFlow handles GET /owner/dashboard/monthly-cashflow (Requirement 19).
func (h *Handlers) OwnerMonthlyCashFlow(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	months := 6
	if m := c.Query("months"); m != "" {
		if n, err := strconv.Atoi(m); err == nil && n > 0 && n <= 36 {
			months = n
		}
	}
	cf, err := h.computeMonthlyCashFlow(c.Request.Context(), pid, months)
	if err != nil {
		slog.ErrorContext(c.Request.Context(), "failed to compute monthly cash flow", "err", err, "property_id", pid)
		c.JSON(http.StatusInternalServerError, apierr.ErrorEnvelope{Error: "failed to compute monthly cash flow"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"property_id": pid,
		"cash_flow":   cf,
	})
}

func aggregateFloor(fl *FloorOccupancy) {
	fl.TotalRooms = len(fl.Rooms)
	fl.OccupiedRooms = 0
	fl.VacantRooms = 0
	fl.CapacityBeds = 0
	fl.OccupiedBeds = 0
	fl.VacantBeds = 0

	// Sort rooms within floor by RoomNumber
	sort.Slice(fl.Rooms, func(i, j int) bool {
		return fl.Rooms[i].RoomNumber < fl.Rooms[j].RoomNumber
	})

	for _, rm := range fl.Rooms {
		if rm.IsVacant {
			fl.VacantRooms++
		} else {
			fl.OccupiedRooms++
		}
		fl.CapacityBeds += rm.Capacity
		fl.OccupiedBeds += rm.OccupiedBeds
		fl.VacantBeds += rm.VacantBeds
	}

	if fl.CapacityBeds > 0 {
		fl.OccupancyRatePct = float64(fl.OccupiedBeds) / float64(fl.CapacityBeds) * 100.0
	}
}

type BulkMarkPaidPreviewRequest struct {
	DueIDs []string `json:"due_ids"`
}

type BulkMarkPaidStepUpRequest struct {
	BatchRef    string `json:"batch_ref"`
	PayloadHash string `json:"payload_hash"`
}

type BulkMarkPaidConfirmRequest struct {
	BatchRef string `json:"batch_ref"`
	OTP      string `json:"otp"`
	Note     string `json:"note"`
}

// respondBulkCashErr maps every known BulkCashService and auth OTP sentinel
// independently to its exact registered HTTP status and apierr.Code.
// Only unknown errors and unexpected database failures fall through to respondErr (sanitized 500).
func respondBulkCashErr(c *gin.Context, err error) {
	switch {
	case errors.Is(err, payment.ErrBulkInvalidDueCount):
		respondErr(c, clientErrWithCode(http.StatusUnprocessableEntity, "due_ids must contain between 1 and 50 items", apierr.CodePaymentBulkInvalidDueCount))
	case errors.Is(err, payment.ErrBulkInvalidDueID):
		respondErr(c, clientErrWithCode(http.StatusUnprocessableEntity, "one or more due_ids are not valid UUIDs", apierr.CodePaymentBulkInvalidDueID))
	case errors.Is(err, payment.ErrBulkDuplicateDue):
		respondErr(c, clientErrWithCode(http.StatusUnprocessableEntity, "due_ids must not contain duplicates", apierr.CodePaymentBulkDuplicateDue))
	case errors.Is(err, payment.ErrBulkInvalidDueSelection):
		// Exact non-leaking 404 contract for missing or cross-property dues.
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "invalid_due_selection",
			"message": "One or more selected dues are unavailable.",
			"code":    apierr.CodePaymentBulkInvalidDueSelection,
		})
	case errors.Is(err, payment.ErrBulkBatchNotFound):
		respondErr(c, clientErrWithCode(http.StatusNotFound, "bulk mark-paid batch not found", apierr.CodePaymentBulkBatchNotFound))
	case errors.Is(err, payment.ErrBulkBatchForbidden):
		respondErr(c, clientErrWithCode(http.StatusForbidden, "forbidden", apierr.CodeAuthForbidden))
	case errors.Is(err, payment.ErrBulkStalePreview):
		respondErr(c, clientErrWithCode(http.StatusConflict, "preview is stale; please preview again", apierr.CodePaymentBulkStalePreview))
	case errors.Is(err, payment.ErrBulkGatewayIntentInFlight):
		respondErr(c, clientErrWithCode(http.StatusConflict, "one or more selected dues have an active online payment or unresolved quarantine", apierr.CodePaymentBulkGatewayIntentInFlight))
	case errors.Is(err, payment.ErrBulkIdempotencyConflict):
		respondErr(c, clientErrWithCode(http.StatusConflict, "idempotency key already used with a different request payload", apierr.CodePaymentBulkIdempotencyConflict))
	case errors.Is(err, payment.ErrBulkBatchAlreadyConfirmed):
		respondErr(c, clientErrWithCode(http.StatusConflict, "bulk mark-paid batch has already been confirmed", apierr.CodePaymentBulkBatchAlreadyConfirmed))
	case errors.Is(err, payment.ErrBulkPreviewExpired):
		respondErr(c, clientErrWithCode(http.StatusGone, "bulk mark-paid preview has expired; please preview again", apierr.CodePaymentBulkPreviewExpired))
	case errors.Is(err, auth.ErrInvalidOTP):
		respondErr(c, clientErrWithCode(http.StatusUnauthorized, "invalid OTP", apierr.CodeAuthInvalidOtp))
	case errors.Is(err, auth.ErrOTPExpired):
		respondErr(c, clientErrWithCode(http.StatusUnauthorized, "OTP expired", apierr.CodeAuthOtpExpired))
	case errors.Is(err, auth.ErrOTPLocked):
		respondErr(c, clientErrWithCode(http.StatusUnauthorized, "OTP locked after too many failed attempts", apierr.CodeAuthOtpLocked))
	case errors.Is(err, auth.ErrRateLimited):
		respondErr(c, clientErrWithCode(http.StatusTooManyRequests, "please wait before requesting another code", apierr.CodeAuthRateLimited))
	case errors.Is(err, auth.ErrNoDeliveryChannel):
		respondErr(c, clientErrWithCode(http.StatusUnprocessableEntity, "no delivery channel available", apierr.CodeAuthNoDeliveryChannel))
	default:
		respondErr(c, err)
	}
}

func (h *Handlers) resolveOwnerActorPhone(c *gin.Context, uid uuid.UUID) (string, bool) {
	if h.UserStore == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "bulk mark-paid unavailable"})
		return "", false
	}
	user, err := h.UserStore.GetByID(c.Request.Context(), uid)
	if err != nil {
		respondErr(c, err)
		return "", false
	}
	if user == nil || strings.TrimSpace(user.Phone) == "" {
		respondErr(c, clientErrWithCode(http.StatusUnprocessableEntity, "registered phone required for step-up authorization", apierr.CodeAuthNoDeliveryChannel))
		return "", false
	}
	return strings.TrimSpace(user.Phone), true
}

// BulkMarkCashPaidPreview handles POST /api/owner/dues/bulk-mark-paid/preview.
// Validates due_ids pre-DB (1..50, valid UUIDs, no duplicates), enforces property ownership,
// fences active Cashfree intents/quarantine, and persists a durable 10-minute batch snapshot.
func (h *Handlers) BulkMarkCashPaidPreview(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	uid, ok := userIDFromClaims(c)
	if !ok {
		return
	}
	if h.BulkCash == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "bulk mark-paid unavailable"})
		return
	}

	var req BulkMarkPaidPreviewRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.DueIDs == nil {
		respondErr(c, clientErrWithCode(http.StatusBadRequest, "due_ids array is required", apierr.CodePaymentBulkInvalidRequest))
		return
	}

	res, err := h.BulkCash.Preview(c.Request.Context(), payment.BulkPreviewRequest{
		PropertyID:  pid,
		ActorUserID: uid,
		DueIDs:      req.DueIDs,
	})
	if err != nil {
		respondBulkCashErr(c, err)
		return
	}

	c.JSON(http.StatusOK, res)
}

// BulkMarkCashPaidStepUp handles POST /api/owner/dues/bulk-mark-paid/step-up.
// Issues an explicit, batch-bound step-up OTP (purpose=bulk_mark_paid) to the authenticated owner's registered phone.
func (h *Handlers) BulkMarkCashPaidStepUp(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	uid, ok := userIDFromClaims(c)
	if !ok {
		return
	}
	if h.BulkCash == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "bulk mark-paid unavailable"})
		return
	}

	var req BulkMarkPaidStepUpRequest
	if err := c.ShouldBindJSON(&req); err != nil ||
		strings.TrimSpace(req.BatchRef) == "" ||
		strings.TrimSpace(req.PayloadHash) == "" {
		respondErr(c, clientErrWithCode(http.StatusBadRequest, "batch_ref and payload_hash are required", apierr.CodePaymentBulkInvalidRequest))
		return
	}

	actorPhone, ok := h.resolveOwnerActorPhone(c, uid)
	if !ok {
		return
	}

	res, err := h.BulkCash.StepUp(c.Request.Context(), payment.BulkStepUpRequest{
		PropertyID:  pid,
		ActorUserID: uid,
		ActorPhone:  actorPhone,
		BatchRef:    strings.TrimSpace(req.BatchRef),
		PayloadHash: strings.TrimSpace(req.PayloadHash),
	})
	if err != nil {
		respondBulkCashErr(c, err)
		return
	}

	c.JSON(http.StatusOK, res)
}

// BulkMarkCashPaidConfirm handles POST /api/owner/dues/bulk-mark-paid/confirm.
// Requires Idempotency-Key header plus batch_ref and step-up OTP; executes atomic settlement via BulkCashService.
func (h *Handlers) BulkMarkCashPaidConfirm(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	uid, ok := userIDFromClaims(c)
	if !ok {
		return
	}
	if h.BulkCash == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "bulk mark-paid unavailable"})
		return
	}

	idemKey := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if idemKey == "" || len(idemKey) > 128 {
		respondErr(c, clientErrWithCode(http.StatusBadRequest, "Idempotency-Key header is required (max 128 characters)", apierr.CodePaymentBulkInvalidRequest))
		return
	}

	var req BulkMarkPaidConfirmRequest
	if err := c.ShouldBindJSON(&req); err != nil ||
		strings.TrimSpace(req.BatchRef) == "" ||
		strings.TrimSpace(req.OTP) == "" {
		respondErr(c, clientErrWithCode(http.StatusBadRequest, "batch_ref and otp are required", apierr.CodePaymentBulkInvalidRequest))
		return
	}

	actorPhone, ok := h.resolveOwnerActorPhone(c, uid)
	if !ok {
		return
	}

	res, err := h.BulkCash.Confirm(c.Request.Context(), payment.BulkConfirmRequest{
		PropertyID:     pid,
		ActorUserID:    uid,
		ActorPhone:     actorPhone,
		BatchRef:       strings.TrimSpace(req.BatchRef),
		OTP:            strings.TrimSpace(req.OTP),
		Note:           req.Note,
		IdempotencyKey: idemKey,
	})
	if err != nil {
		respondBulkCashErr(c, err)
		return
	}

	c.JSON(http.StatusOK, res)
}

// escapeICalText escapes special characters according to RFC 5545 text rules
func escapeICalText(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `;`, `\;`)
	s = strings.ReplaceAll(s, `,`, `\,`)
	s = strings.ReplaceAll(s, "\r\n", `\n`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, "\r", `\n`)
	return s
}

// calendarFeedSecret returns the dedicated calendar feed secret, or derives a
// domain-separated key from JWTSecret so raw JWT signing keys are never reused directly.
func (h *Handlers) calendarFeedSecret() string {
	if s := strings.TrimSpace(h.CalendarFeedSecret); s != "" {
		return s
	}
	return deriveCalendarFeedSecret(h.JWTSecret)
}

func deriveCalendarFeedSecret(jwtSecret string) string {
	mac := hmac.New(sha256.New, []byte(jwtSecret))
	mac.Write([]byte("pg-cashflow:calendar-feed:v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

// Generate calendar token scoped to property with optional expiration
func generateCalendarToken(propertyID uuid.UUID, secret string, expiresAt ...time.Time) string {
	exp := time.Now().UTC().Add(30 * 24 * time.Hour).Unix()
	if len(expiresAt) > 0 && !expiresAt[0].IsZero() {
		exp = expiresAt[0].UTC().Unix()
	}
	payload := fmt.Sprintf("calendar_feed:%s:%d", propertyID.String(), exp)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	sig := hex.EncodeToString(mac.Sum(nil))
	return fmt.Sprintf("%s.%d.%s", propertyID.String(), exp, sig[:32])
}

// Verify calendar token scoped to property, enforcing expiration (M-02)
func verifyCalendarToken(token, secret string) (uuid.UUID, bool) {
	parts := strings.Split(token, ".")
	if len(parts) == 3 {
		propID, err := uuid.Parse(parts[0])
		if err != nil {
			return uuid.Nil, false
		}
		exp, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || time.Now().UTC().Unix() > exp {
			return uuid.Nil, false
		}
		payload := fmt.Sprintf("calendar_feed:%s:%d", propID.String(), exp)
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(payload))
		sig := hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(parts[2]), []byte(sig[:32])) {
			return uuid.Nil, false
		}
		return propID, true
	}
	return uuid.Nil, false
}

// OwnerGetCalendarToken handles POST /owner/calendar/token.
// Ensures at most one active long-lived subscription token exists per property.
// Repeating the call without rotate=true reports the existing active token instead of
// minting unbounded rows. Passing ?rotate=true revokes any prior token and mints a new one.
func (h *Handlers) OwnerGetCalendarToken(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	if h.CalendarTokenStore == nil {
		slog.ErrorContext(c.Request.Context(), "calendar token store unavailable", "property_id", pid)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "calendar token storage unavailable"})
		return
	}

	rotate := strings.EqualFold(strings.TrimSpace(c.Query("rotate")), "true") || c.Query("rotate") == "1"
	if !rotate {
		exists, activeExp, err := h.CalendarTokenStore.GetActiveToken(c.Request.Context(), pid)
		if err != nil {
			slog.ErrorContext(c.Request.Context(), "failed to check active calendar token", "property_id", pid, "err", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to check calendar token"})
			return
		}
		if exists {
			resp := gin.H{
				"property_id": pid,
				"active":      true,
				"reused":      true,
			}
			if !activeExp.IsZero() {
				resp["expires_at"] = activeExp.UTC().Format(time.RFC3339)
			}
			c.JSON(http.StatusOK, resp)
			return
		}
	}

	// Revoke any prior active tokens before inserting the new one to maintain a single active token per property.
	if _, err := h.CalendarTokenStore.RevokeTokens(c.Request.Context(), pid); err != nil {
		slog.ErrorContext(c.Request.Context(), "failed to revoke previous calendar tokens", "property_id", pid, "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to rotate calendar token"})
		return
	}

	expiresAt := time.Now().UTC().Add(365 * 24 * time.Hour)
	tok := generateCalendarToken(pid, h.calendarFeedSecret(), expiresAt)
	hash := sha256.Sum256([]byte(tok))
	tokenHash := hex.EncodeToString(hash[:])

	if err := h.CalendarTokenStore.InsertToken(c.Request.Context(), pid, tokenHash, expiresAt); err != nil {
		slog.ErrorContext(c.Request.Context(), "failed to store calendar token", "property_id", pid, "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to store calendar token"})
		return
	}

	baseURL := h.MagicLinkBaseURL
	if baseURL == "" {
		baseURL = "http://localhost:8080"
	}
	calendarURL := fmt.Sprintf("%s/api/owner/calendar.ics?token=%s", strings.TrimRight(baseURL, "/"), tok)

	c.JSON(http.StatusOK, gin.H{
		"property_id":  pid,
		"token":        tok,
		"calendar_url": calendarURL,
		"expires_at":   expiresAt.Format(time.RFC3339),
		"active":       true,
		"reused":       false,
	})
}

// OwnerCalendarICS handles GET /owner/calendar.ics.
// Public feed authenticated via property-scoped token query parameter.
// Outputs standard RFC 5545 iCalendar format with anonymized aggregated dues.
func (h *Handlers) OwnerCalendarICS(c *gin.Context) {
	c.Header("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	c.Header("Pragma", "no-cache")
	c.Header("Referrer-Policy", "no-referrer")

	token := c.Query("token")
	if token == "" {
		c.String(http.StatusUnauthorized, "missing token")
		return
	}

	propID, ok := verifyCalendarToken(token, h.calendarFeedSecret())
	if !ok {
		c.String(http.StatusUnauthorized, "invalid calendar token")
		return
	}

	hash := sha256.Sum256([]byte(token))
	tokenHash := hex.EncodeToString(hash[:])

	if h.CalendarTokenStore != nil {
		revoked, exists, err := h.CalendarTokenStore.GetTokenRevocation(c.Request.Context(), propID, tokenHash)
		if err != nil {
			slog.ErrorContext(c.Request.Context(), "failed checking calendar token status", "err", err)
			c.String(http.StatusServiceUnavailable, "database error checking calendar token status")
			return
		}
		if !exists {
			c.String(http.StatusUnauthorized, "calendar token not found or invalid")
			return
		}
		if revoked {
			c.String(http.StatusUnauthorized, "calendar token revoked")
			return
		}
	} else {
		c.String(http.StatusServiceUnavailable, "calendar token storage unavailable")
		return
	}

	ctx := requestscope.WithPropertyID(c.Request.Context(), propID)
	c.Request = c.Request.WithContext(ctx)

	prop, err := h.PropertyStore.GetByID(ctx, propID)
	if err != nil {
		c.String(http.StatusNotFound, "property not found")
		return
	}

	// Fetch dues for property
	dues, err := h.DueStore.List(ctx, postgres.DueListFilter{PropertyID: propID})
	if err != nil {
		c.String(http.StatusInternalServerError, "failed to load dues")
		return
	}

	// Group pending/partial dues by date (YYYYMMDD)
	type daySummary struct {
		Date        time.Time
		Count       int
		AmountPaise int64
	}
	summaryByDate := make(map[string]*daySummary)

	for _, d := range dues {
		if d.Status != domain.DueStatusPending && d.Status != domain.DueStatusPartial {
			continue
		}
		dateKey := d.DueDate.Format("20060102")
		if summaryByDate[dateKey] == nil {
			summaryByDate[dateKey] = &daySummary{
				Date: d.DueDate,
			}
		}
		summaryByDate[dateKey].Count++
		summaryByDate[dateKey].AmountPaise += int64(d.Amount)
	}

	// Sort dates for deterministic output
	var dateKeys []string
	for k := range summaryByDate {
		dateKeys = append(dateKeys, k)
	}
	sort.Strings(dateKeys)

	// Build RFC 5545 iCalendar stream
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\n")
	b.WriteString("VERSION:2.0\r\n")
	b.WriteString("PRODID:-//PG Cashflow//Rent Calendar//EN\r\n")
	b.WriteString("CALSCALE:GREGORIAN\r\n")
	b.WriteString("METHOD:PUBLISH\r\n")
	b.WriteString(fmt.Sprintf("X-WR-CALNAME:Rent Dues - %s\r\n", escapeICalText(prop.Name)))
	b.WriteString("X-WR-TIMEZONE:Asia/Kolkata\r\n")

	nowStamp := time.Now().UTC().Format("20060102T150405Z")

	for _, k := range dateKeys {
		s := summaryByDate[k]
		rupeesWhole := s.AmountPaise / 100
		rupeesCents := s.AmountPaise % 100
		if rupeesCents < 0 {
			rupeesCents = -rupeesCents
		}

		b.WriteString("BEGIN:VEVENT\r\n")
		b.WriteString(fmt.Sprintf("UID:rent-%s-%s@pg-cashflow\r\n", propID.String()[:8], k))
		b.WriteString(fmt.Sprintf("DTSTAMP:%s\r\n", nowStamp))
		b.WriteString(fmt.Sprintf("DTSTART;VALUE=DATE:%s\r\n", k))
		b.WriteString(fmt.Sprintf("SUMMARY:Rent Due: %d dues (₹%d)\r\n", s.Count, rupeesWhole))
		b.WriteString(fmt.Sprintf("DESCRIPTION:Aggregated rent dues for %s: %d pending dues totaling ₹%d.%02d.\r\n", escapeICalText(prop.Name), s.Count, rupeesWhole, rupeesCents))
		b.WriteString("STATUS:CONFIRMED\r\n")
		b.WriteString("TRANSP:TRANSPARENT\r\n")
		b.WriteString("END:VEVENT\r\n")
	}

	b.WriteString("END:VCALENDAR\r\n")

	c.Header("Content-Type", "text/calendar; charset=utf-8")
	c.Header("Content-Disposition", "inline; filename=\"rent-dues.ics\"")
	c.String(http.StatusOK, b.String())
}

// OwnerRevokeCalendarToken handles POST /owner/calendar/revoke.
// Revokes all active calendar subscription tokens for the property.
func (h *Handlers) OwnerRevokeCalendarToken(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}

	if h.CalendarTokenStore != nil {
		revokedCount, err := h.CalendarTokenStore.RevokeTokens(c.Request.Context(), pid)
		if err != nil {
			slog.ErrorContext(c.Request.Context(), "failed revoking calendar tokens", "property_id", pid, "err", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to revoke calendar tokens"})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"property_id": pid,
			"revoked":     revokedCount,
		})
		return
	}

	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "calendar token storage unavailable"})
}

// OwnerGetPropertySettings handles GET /owner/settings.
func (h *Handlers) OwnerGetPropertySettings(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	settings, err := h.getPropertySettings(c.Request.Context(), pid)
	if err != nil {
		respondErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"settings": settings})
}

type UpdatePropertySettingsInput struct {
	PaymentMode         *string         `json:"payment_mode"`
	PayoutAutoDispatch  *bool           `json:"payout_auto_dispatch"`
	ReminderOffsets     []int           `json:"reminder_offsets"`
	ReminderCatchUpDays *int            `json:"reminder_catch_up_days"`
	ActiveModules       map[string]bool `json:"active_modules"`
	AutoApplyCredit     *bool           `json:"auto_apply_credit"`
}

// OwnerUpdatePropertySettings handles PATCH /owner/settings.
func (h *Handlers) OwnerUpdatePropertySettings(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}

	var in UpdatePropertySettingsInput
	if err := c.ShouldBindJSON(&in); err != nil {
		respondErr(c, clientErr(http.StatusBadRequest, "invalid request body"))
		return
	}

	current, err := h.getPropertySettings(c.Request.Context(), pid)
	if err != nil {
		respondErr(c, err)
		return
	}

	if in.PaymentMode != nil {
		cleanMode := strings.TrimSpace(strings.ToLower(*in.PaymentMode))
		if cleanMode != domain.PaymentModeManual && cleanMode != domain.PaymentModeCashfree {
			respondErr(c, clientErr(http.StatusBadRequest, "invalid payment_mode: must be manual or cashfree"))
			return
		}
		if cleanMode == domain.PaymentModeCashfree {
			if h.Collector == nil || !h.Collector.HasCashfree() {
				respondErr(c, clientErr(http.StatusUnprocessableEntity, "cashfree payment gateway is not configured or client is dormant"))
				return
			}
		}
		if pmu, ok := h.PropertyStore.(interface {
			UpdatePaymentMode(context.Context, uuid.UUID, string) error
		}); ok {
			if err := pmu.UpdatePaymentMode(c.Request.Context(), pid, cleanMode); err != nil {
				respondErr(c, err)
				return
			}
		} else if pool := h.appOrMaintPool(); pool != nil {
			repo := postgres.NewPropertyRepo(pool)
			if err := repo.UpdatePaymentMode(c.Request.Context(), pid, cleanMode); err != nil {
				respondErr(c, err)
				return
			}
		}
		current.PaymentMode = cleanMode
	}

	if in.PayoutAutoDispatch != nil {
		current.PayoutAutoDispatch = *in.PayoutAutoDispatch
	}
	if in.ReminderOffsets != nil {
		current.ReminderOffsets = in.ReminderOffsets
	}
	if in.ReminderCatchUpDays != nil {
		current.ReminderCatchUpDays = *in.ReminderCatchUpDays
	}
	if in.ActiveModules != nil {
		// ADR-032 D6: KYC consent and payment matters are legal requirements and not toggleable.
		in.ActiveModules["kyc"] = true
		current.ActiveModules = in.ActiveModules
	}
	if in.AutoApplyCredit != nil {
		current.AutoApplyCredit = *in.AutoApplyCredit
	}

	if pss, ok := h.PropertyStore.(interface {
		UpsertSettings(context.Context, *domain.PropertySettings) error
	}); ok {
		if err := pss.UpsertSettings(c.Request.Context(), current); err != nil {
			respondErr(c, err)
			return
		}
	} else if pool := h.appOrMaintPool(); pool != nil {
		repo := postgres.NewPropertyRepo(pool)
		if err := repo.UpsertSettings(c.Request.Context(), current); err != nil {
			respondErr(c, err)
			return
		}
	}

	if h.Events != nil {
		payload, _ := json.Marshal(map[string]interface{}{
			"property_id":    pid.String(),
			"active_modules": current.ActiveModules,
			"payment_mode":   current.PaymentMode,
		})
		_ = h.Events.Publish(c.Request.Context(), domain.Event{
			PropertyID: pid,
			EventType:  domain.EvtPropertySettingsChanged,
			Payload:    payload,
		})
	}

	c.JSON(http.StatusOK, gin.H{"settings": current})
}

// OwnerCashfreeReadiness handles GET /owner/settings/cashfree-readiness.
func (h *Handlers) OwnerCashfreeReadiness(c *gin.Context) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return
	}
	ready := h.Collector != nil && h.Collector.HasCashfree()
	var reason string
	if ready {
		reason = "Cashfree payment gateway initialized and operational"
	} else {
		reason = "Cashfree credentials missing or gateway client disabled"
	}

	mode := domain.PaymentModeManual
	if prop, err := h.PropertyStore.GetByID(c.Request.Context(), pid); err == nil && prop != nil {
		if prop.PaymentMode != "" {
			mode = prop.PaymentMode
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"ready":        ready,
		"payment_mode": mode,
		"reason":       reason,
		"env":          h.CashfreeEnv,
	})
}

// OwnerUpdatePropertyPaymentMode handles PATCH /owner/properties/:id/payment-mode.
func (h *Handlers) OwnerUpdatePropertyPaymentMode(c *gin.Context) {
	pid, ok := ParseUUIDParam(c, "id")
	if !ok {
		return
	}
	claims, ok := auth.ClaimsFromContext(c)
	if !ok {
		apierr.RespondClientErr(c, http.StatusUnauthorized, "unauthorized", apierr.CodeAuthUnauthorized)
		return
	}
	if claims.Role != domain.RoleOwner {
		apierr.RespondClientErr(c, http.StatusForbidden, "forbidden", apierr.CodeAuthForbidden)
		return
	}
	prop, err := h.PropertyStore.GetByID(c.Request.Context(), pid)
	if err != nil || prop == nil {
		apierr.RespondClientErr(c, http.StatusNotFound, "property not found", apierr.CodeRequestNotFound)
		return
	}

	if !isPropertyOwner(c.Request.Context(), h.PropertyStore, prop.ID, claims.UserID) {
		apierr.RespondClientErr(c, http.StatusForbidden, "cannot modify other properties", apierr.CodeAuthForbidden)
		return
	}

	var in struct {
		PaymentMode string `json:"payment_mode" binding:"required"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		respondErr(c, clientErr(http.StatusBadRequest, "invalid request body"))
		return
	}
	cleanMode := strings.TrimSpace(strings.ToLower(in.PaymentMode))
	if cleanMode != domain.PaymentModeManual && cleanMode != domain.PaymentModeCashfree {
		respondErr(c, clientErr(http.StatusBadRequest, "invalid payment_mode: must be manual or cashfree"))
		return
	}
	if cleanMode == domain.PaymentModeCashfree {
		if h.Collector == nil || !h.Collector.HasCashfree() {
			respondErr(c, clientErr(http.StatusUnprocessableEntity, "cashfree payment gateway is not configured or client is dormant"))
			return
		}
	}

	if pmu, ok := h.PropertyStore.(interface {
		UpdatePaymentMode(context.Context, uuid.UUID, string) error
	}); ok {
		if err := pmu.UpdatePaymentMode(c.Request.Context(), pid, cleanMode); err != nil {
			respondErr(c, err)
			return
		}
	} else if pool := h.appOrMaintPool(); pool != nil {
		repo := postgres.NewPropertyRepo(pool)
		if err := repo.UpdatePaymentMode(c.Request.Context(), pid, cleanMode); err != nil {
			respondErr(c, err)
			return
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"ok":           true,
		"property_id":  pid,
		"payment_mode": cleanMode,
	})
}

func (h *Handlers) appOrMaintPool() *pgxpool.Pool {
	if h.AppPool != nil {
		return h.AppPool
	}
	return h.Pool
}

func loadDuesByID(ctx context.Context, store DueStore, ids []uuid.UUID) (map[uuid.UUID]*domain.Due, error) {
	out := make(map[uuid.UUID]*domain.Due, len(ids))
	if len(ids) == 0 || store == nil {
		return out, nil
	}
	if batch, ok := store.(interface {
		GetByIDs(ctx context.Context, ids []uuid.UUID) ([]domain.Due, error)
	}); ok {
		dues, err := batch.GetByIDs(ctx, ids)
		if err != nil {
			return nil, err
		}
		for i := range dues {
			d := dues[i]
			out[d.ID] = &d
		}
		return out, nil
	}
	for _, id := range ids {
		if _, seen := out[id]; seen {
			continue
		}
		if d, err := store.GetByID(ctx, id); err == nil && d != nil {
			out[id] = d
		}
	}
	return out, nil
}

func loadTenantsByID(ctx context.Context, store TenantStore, ids []uuid.UUID) map[uuid.UUID]*domain.Tenant {
	out := make(map[uuid.UUID]*domain.Tenant, len(ids))
	if len(ids) == 0 || store == nil {
		return out
	}
	if batch, ok := store.(interface {
		GetByIDs(ctx context.Context, ids []uuid.UUID) ([]domain.Tenant, error)
	}); ok {
		if tenants, err := batch.GetByIDs(ctx, ids); err == nil {
			for i := range tenants {
				t := tenants[i]
				out[t.ID] = &t
			}
			return out
		}
	}
	for _, id := range ids {
		if _, seen := out[id]; seen {
			continue
		}
		if t, err := store.GetByID(ctx, id); err == nil && t != nil {
			out[id] = t
		}
	}
	return out
}
