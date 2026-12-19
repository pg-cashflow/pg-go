package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/events"
	"github.com/pg-cashflow/pg-go/internal/gamification"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/slotinvite"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

// idorLiveHarness provides reusable PostgreSQL 17 integration infrastructure
// for C2-AUTH-01 object-level isolation tests across Batches 1–5.
// It uses ONLY an explicit TEST_DATABASE_URL via testutil.RequireValidatedDB.
type idorLiveHarness struct {
	pool   *pgxpool.Pool
	router http.Handler
	secret string

	users           *postgres.UserRepo
	tenants         *postgres.TenantRepo
	dues            *postgres.DueRepo
	payments        *postgres.PaymentRepo
	capabilities    *postgres.CapabilityRepo
	slotInviteRepo  *postgres.SlotInviteRepo
	gamification    *postgres.GamificationRepo
	refundApprovals *postgres.RefundApprovalRepo
	stepUpAuth      *idorStepUpAuthStub
	cashfree        *idorCashfreeStub
}

// idorStepUpAuthStub permits only the payment-bound refund cancellation OTP used
// by Batch 1. It fails closed for an unexpected phone, OTP, purpose, or batch.
type idorStepUpAuthStub struct {
	stubPayoutAuthService
	expectedPurpose string
	verified        bool
}

func (s *idorStepUpAuthStub) VerifyStepUpOTPSpecific(_ context.Context, phone, otp, purpose string, batchID *uuid.UUID) error {
	if phone == "" || otp != "123456" || purpose != s.expectedPurpose || batchID != nil {
		return auth.ErrInvalidOTP
	}
	s.verified = true
	return nil
}

// idorCashfreeStub returns a deterministic, fully bound cancellation response.
type idorCashfreeStub struct {
	cancelCalls  int
	lastOrderID  string
	lastRefundID string
}

func (s *idorCashfreeStub) CreateRefund(context.Context, string, string, int64, string, string) (*cashfree.RefundDetails, error) {
	return nil, fmt.Errorf("unexpected CreateRefund call in IDOR harness")
}
func (s *idorCashfreeStub) FetchRefundStatus(context.Context, string, string) (*cashfree.RefundDetails, error) {
	return nil, fmt.Errorf("unexpected FetchRefundStatus call in IDOR harness")
}
func (s *idorCashfreeStub) FetchSuccessfulPayment(context.Context, string) (string, string, int64, bool, error) {
	return "", "", 0, false, fmt.Errorf("unexpected FetchSuccessfulPayment call in IDOR harness")
}
func (s *idorCashfreeStub) CancelRefund(_ context.Context, orderID, refundID, _ string) (*cashfree.RefundDetails, error) {
	s.cancelCalls++
	s.lastOrderID = orderID
	s.lastRefundID = refundID
	return &cashfree.RefundDetails{
		CFRefundID:   "cf_ref_idor_cancel",
		RefundID:     refundID,
		OrderID:      orderID,
		RefundStatus: "CANCELLED",
		AmountPaise:  10000,
	}, nil
}
func (s *idorCashfreeStub) IsSandbox() bool { return true }

type idorPropertyFixture struct {
	propID       uuid.UUID
	floorID      uuid.UUID
	roomID       uuid.UUID
	ownerID      uuid.UUID
	managerID    uuid.UUID
	lowManagerID uuid.UUID
	tenantUserID uuid.UUID
	tenantID     uuid.UUID

	ownerTok      string
	managerTok    string
	lowManagerTok string
	tenantTok     string
}

func newIDORLiveHarness(t *testing.T) *idorLiveHarness {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping live IDOR Postgres test in -short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect to Postgres: %v", err))
	}
	t.Cleanup(pool.Close)

	stepUpAuth := &idorStepUpAuthStub{}
	cashfreeStub := &idorCashfreeStub{}
	h := &idorLiveHarness{
		pool:            pool,
		secret:          "idor-live-test-secret-key-32-bytes!",
		stepUpAuth:      stepUpAuth,
		cashfree:        cashfreeStub,
		users:           postgres.NewUserRepo(pool),
		tenants:         postgres.NewTenantRepo(pool),
		dues:            postgres.NewDueRepo(pool),
		payments:        postgres.NewPaymentRepo(pool),
		capabilities:    postgres.NewCapabilityRepo(pool),
		slotInviteRepo:  postgres.NewSlotInviteRepo(pool),
		gamification:    postgres.NewGamificationRepo(pool),
		refundApprovals: postgres.NewRefundApprovalRepo(pool),
	}

	propRepo := postgres.NewPropertyRepo(pool)
	onboardingRepo := postgres.NewOnboardingSettingsRepo(pool)
	gamSvc := gamification.NewService(h.gamification, h.tenants, h.dues, &events.NoopPublisher{}, nil)
	slotSvc := slotinvite.NewService(pool, h.slotInviteRepo, onboardingRepo)

	gin.SetMode(gin.TestMode)
	h.router = NewRouter(Deps{
		JWTSecret:          h.secret,
		Auth:               stepUpAuth,
		CashfreeClient:     cashfreeStub,
		KYCSvc:             verifiedKYCSvc(),
		Pool:               pool,
		PropertyStore:      propRepo,
		UserStore:          h.users,
		AuthUserRepo:       h.users,
		TenantStore:        h.tenants,
		AuthTenantRepo:     h.tenants,
		DueStore:           h.dues,
		PaymentStore:       h.payments,
		GatewayPaymentRepo: h.payments,
		CapabilityStore:    h.capabilities,
		SlotInvites:        slotSvc,
		OnboardingSettings: onboardingRepo,
		GamificationStore:  h.gamification,
		Gamification:       gamSvc,
		RefundApprovalRepo: h.refundApprovals,
	})
	return h
}

func (h *idorLiveHarness) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.pool.Exec(ctx, query, args...); err != nil {
		t.Fatalf("idor sql exec failed (%s): %v", query, err)
	}
}

func (h *idorLiveHarness) queryString(t *testing.T, query string, args ...any) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var val string
	if err := h.pool.QueryRow(ctx, query, args...).Scan(&val); err != nil {
		t.Fatalf("idor sql queryString failed (%s): %v", query, err)
	}
	return val
}

func (h *idorLiveHarness) queryInt(t *testing.T, query string, args ...any) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var val int
	if err := h.pool.QueryRow(ctx, query, args...).Scan(&val); err != nil {
		t.Fatalf("idor sql queryInt failed (%s): %v", query, err)
	}
	return val
}

func (h *idorLiveHarness) seedProperty(t *testing.T, label string, managerCaps []string) *idorPropertyFixture {
	t.Helper()
	f := &idorPropertyFixture{
		propID:       uuid.New(),
		floorID:      uuid.New(),
		roomID:       uuid.New(),
		ownerID:      uuid.New(),
		managerID:    uuid.New(),
		lowManagerID: uuid.New(),
		tenantUserID: uuid.New(),
		tenantID:     uuid.New(),
	}
	t.Cleanup(func() { h.scrubProperty(f.propID) })

	uniq := uuid.New().String()[:8]
	seed := time.Now().UnixNano() % 100000000
	ownerPhone := fmt.Sprintf("+919%08d%s", seed, "1")
	mgrPhone := fmt.Sprintf("+918%08d%s", seed, "2")
	lowMgrPhone := fmt.Sprintf("+917%08d%s", seed, "3")
	tenantPhone := fmt.Sprintf("+916%08d%s", seed, "4")

	h.exec(t, `INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, $2, 'IDOR Test Rd', $3, $4, 'IDOR Owner', $5, $6)`,
		f.propID, "IDOR-"+label, ownerPhone, "idor-"+uniq+"@upi", "owner-"+uniq+"@idor.test", "I"+uniq)
	h.exec(t, `INSERT INTO floors (id, property_id, floor_number, name) VALUES ($1, $2, 1, 'F1')`,
		f.floorID, f.propID)
	h.exec(t, `INSERT INTO rooms (id, property_id, floor_id, room_number, capacity) VALUES ($1, $2, $3, '101', 2)`,
		f.roomID, f.propID, f.floorID)

	h.exec(t, `INSERT INTO users (id, phone, role, property_id) VALUES ($1, $2, 'owner', $3)`,
		f.ownerID, ownerPhone, f.propID)
	h.exec(t, `INSERT INTO property_owners (property_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		f.propID, f.ownerID)
	h.exec(t, `INSERT INTO users (id, phone, role, property_id) VALUES ($1, $2, 'manager', $3)`,
		f.managerID, mgrPhone, f.propID)
	h.exec(t, `INSERT INTO users (id, phone, role, property_id) VALUES ($1, $2, 'manager', $3)`,
		f.lowManagerID, lowMgrPhone, f.propID)

	h.exec(t, `INSERT INTO tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, $3, $4, '101', 100000, 5, 'active')`,
		f.tenantID, f.propID, "Tenant-"+label, tenantPhone)
	h.exec(t, `INSERT INTO users (id, phone, role, property_id, tenant_id) VALUES ($1, $2, 'tenant', $3, $4)`,
		f.tenantUserID, tenantPhone, f.propID, f.tenantID)

	for _, capName := range managerCaps {
		h.exec(t, `INSERT INTO manager_capabilities (property_id, user_id, capability, granted_by, granted_at, revoked_at)
			VALUES ($1, $2, $3, $4, NOW(), NULL)
			ON CONFLICT (property_id, user_id, capability) DO UPDATE
			SET granted_by = EXCLUDED.granted_by, granted_at = NOW(), revoked_at = NULL`,
			f.propID, f.managerID, capName, f.ownerID)
	}

	var err error
	f.ownerTok, err = issueTestToken(h.secret, &domain.User{ID: f.ownerID, Role: domain.RoleOwner, Phone: ownerPhone, PropertyID: &f.propID})
	if err != nil {
		t.Fatalf("owner token: %v", err)
	}
	f.managerTok, err = issueTestToken(h.secret, &domain.User{ID: f.managerID, Role: domain.RoleManager, Phone: mgrPhone, PropertyID: &f.propID})
	if err != nil {
		t.Fatalf("manager token: %v", err)
	}
	f.lowManagerTok, err = issueTestToken(h.secret, &domain.User{ID: f.lowManagerID, Role: domain.RoleManager, Phone: lowMgrPhone, PropertyID: &f.propID})
	if err != nil {
		t.Fatalf("low manager token: %v", err)
	}
	f.tenantTok, err = issueTestToken(h.secret, &domain.User{ID: f.tenantUserID, Role: domain.RoleTenant, Phone: tenantPhone, PropertyID: &f.propID, TenantID: &f.tenantID})
	if err != nil {
		t.Fatalf("tenant token: %v", err)
	}
	return f
}

func (h *idorLiveHarness) scrubProperty(propID uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = postgres.WithinTx(ctx, h.pool, func(tx pgx.Tx) error {
		for _, q := range []string{
			"DELETE FROM refund_approval_requests WHERE property_id = $1",
			"DELETE FROM refund_allocations WHERE refund_id IN (SELECT id FROM gateway_refunds WHERE property_id = $1)",
			"DELETE FROM gateway_refunds WHERE property_id = $1",
			"DELETE FROM payment_allocations WHERE payment_id IN (SELECT id FROM payments WHERE property_id = $1)",
			"DELETE FROM payments WHERE property_id = $1",
			"DELETE FROM dues WHERE property_id = $1",
			"DELETE FROM redemptions WHERE property_id = $1",
			"DELETE FROM tenant_streaks WHERE property_id = $1",
			"DELETE FROM rewards_catalog WHERE property_id = $1",
			"DELETE FROM points_ledger WHERE property_id = $1",
			"DELETE FROM hazards WHERE property_id = $1",
			"DELETE FROM inspection_items WHERE inspection_id IN (SELECT id FROM inspections WHERE property_id = $1)",
			"DELETE FROM inspections WHERE property_id = $1",
			"DELETE FROM slot_invite_audit WHERE property_id = $1",
			"DELETE FROM slot_invites WHERE property_id = $1",
			"DELETE FROM room_occupancy WHERE property_id = $1",
			"DELETE FROM manager_capabilities WHERE property_id = $1",
			"DELETE FROM property_onboarding_settings WHERE property_id = $1",
			"DELETE FROM property_owners WHERE property_id = $1",
			"DELETE FROM users WHERE property_id = $1",
			"DELETE FROM tenants WHERE property_id = $1",
			"DELETE FROM rooms WHERE property_id = $1",
			"DELETE FROM floors WHERE property_id = $1",
			"DELETE FROM properties WHERE id = $1",
		} {
			_, _ = tx.Exec(ctx, q, propID)
		}
		return nil
	})
}

func (h *idorLiveHarness) call(t *testing.T, method, path, token string, headers map[string]string, body any) (int, []byte) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}
