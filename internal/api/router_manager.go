package api

import (
	"github.com/gin-gonic/gin"
	"github.com/pg-cashflow/pg-go/internal/auth"
)

func registerManagerRoutes(manager, managerAuth *gin.RouterGroup, d Deps, h *Handlers) {
	capOf := func(name ...string) gin.HandlerFunc {
		if len(name) == 1 {
			return auth.RequireCapability(name[0], d.CapabilityStore)
		}
		return auth.RequireAnyCapability(d.CapabilityStore, name...)
	}
	manager.GET("/me/capabilities", h.ManagerMyCapabilities)
	manager.GET("/onboarding-settings", h.ManagerGetOnboardingSettings)
	managerAuth.POST("/slot-invites", capOf("slot_invites.create"), h.OwnerCreateSlotInvite)
	manager.GET("/slot-invites", capOf("slot_invites.create"), h.OwnerListSlotInvites)
	managerAuth.POST("/slot-invites/:id/revoke", capOf("slot_invites.create"), h.OwnerRevokeSlotInvite)
	manager.GET("/tenants", capOf("tenants.view"), h.ListTenants)
	manager.GET("/dues", capOf("dues.view"), h.ListDues)
	managerAuth.POST("/attendance/daily", capOf("attendance.mark"), h.OwnerMarkDailyAttendance)
	manager.GET("/rooms", capOf("inspections.write", "meters.write"), h.ManagerListRooms)
	manager.GET("/floors", capOf("inspections.write", "meters.write"), h.ManagerListFloors)
	manager.GET("/violation-tenants", capOf("inspections.write"), h.UserOrIPRateLimit(60.0/60, 15), h.ManagerViolationTenants)
	managerAuth.POST("/inspections", capOf("inspections.write"), h.ManagerSubmitInspection)
	manager.GET("/inspections", capOf("inspections.write"), h.ManagerListInspections)
	managerAuth.POST("/inspections/items/:id/resolve", capOf("inspections.write"), h.ManagerResolveInspectionItem)
	managerAuth.POST("/violations", capOf("inspections.write"), h.ManagerLogViolation)
	managerAuth.POST("/meter-readings", capOf("meters.write"), h.ManagerRecordMeterReading)
	manager.GET("/kitchen/headcount", capOf("kitchen.headcount"), h.ManagerKitchenHeadcount)
	manager.GET("/hazards", capOf("complaints.respond", "inspections.write"), h.ManagerListHazards)
	managerAuth.POST("/hazards/:id/resolve", capOf("complaints.respond", "inspections.write"), h.ManagerResolveHazard)
	manager.GET("/complaints", capOf("complaints.respond", "inspections.write"), h.ManagerListHazards)
	managerAuth.POST("/complaints/:id/resolve", capOf("complaints.respond", "inspections.write"), h.ManagerResolveHazard)
	managerAuth.POST("/vendor-inspections", capOf("inspections.write"), h.ManagerSubmitVendorInspection)
	managerMFA := auth.RequireManagerSensitiveMFA(d.AuthUserRepo)
	manager.GET("/finance/expenses", capOf("expenses.post"), managerMFA, h.ListExpenses)
	managerAuth.POST("/finance/expenses", capOf("expenses.post"), managerMFA, h.PostExpense)
	managerAuth.POST("/finance/expenses/:id/void", capOf("expenses.void"), managerMFA, h.VoidExpense)
	managerAuth.POST("/finance/expenses/:id/payments", capOf("expenses.post"), managerMFA, h.PostExpensePayment)
	manager.GET("/finance/today", capOf("expenses.post"), managerMFA, h.ManagerFinanceToday)
	managerAuth.POST("/finance/meal-prep", capOf("expenses.post"), managerMFA, h.PostMealPrep)
	// KYC review routes are owner-only under Invariant 0.1 and removed from manager group.
	managerAuth.POST("/payments/:id/refund/requests", capOf("refunds.request"), managerMFA, h.ManagerCreateRefundRequest)
	managerAuth.POST("/payments/:id/refunds/:refund_id/cancel", capOf("refunds.request"), managerMFA, h.ManagerCancelRefund)
	manager.GET("/payments/:id/refunds", capOf("refunds.request"), managerMFA, h.GetPaymentRefundHistory)
}
