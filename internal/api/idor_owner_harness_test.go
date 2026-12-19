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
	"github.com/pg-cashflow/pg-go/internal/attendance"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/crypto"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/events"
	"github.com/pg-cashflow/pg-go/internal/finance"
	"github.com/pg-cashflow/pg-go/internal/gamification"
	"github.com/pg-cashflow/pg-go/internal/intelligence"
	"github.com/pg-cashflow/pg-go/internal/kyc"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/slotinvite"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

// ownerIDORAuthStub satisfies OTP step-up and MFA bootstrap calls inside live
// owner IDOR tests without sending real SMS or mutating external auth state.
type ownerIDORAuthStub struct {
	idorStepUpAuthStub
	otpRequested int
	lastPurpose  string
}

func (s *ownerIDORAuthStub) RequestStepUpOTPWithChannel(_ context.Context, _ string, purpose string, _ *uuid.UUID) (string, string, error) {
	s.otpRequested++
	s.lastPurpose = purpose
	return "sms", "+91XXXXXX0000", nil
}

func (s *ownerIDORAuthStub) VerifyStepUpOTP(_ context.Context, phone, otp string) error {
	if phone == "" || otp != "123456" {
		return auth.ErrInvalidOTP
	}
	return nil
}

func (s *ownerIDORAuthStub) IssueManagerMFABootstrapToken(_ context.Context, _, _ uuid.UUID) (string, time.Time, error) {
	return "bootstrap-test-token", time.Now().UTC().Add(15 * time.Minute), nil
}

// ownerIDORHarness wires concrete *postgres.*Repo implementations for Batches
// 2B-01..2B-05 and 3A..3E while keeping Batch 1 / 2A's harness untouched.
type ownerIDORHarness struct {
	pool   *pgxpool.Pool
	router http.Handler
	secret string

	authStub        *ownerIDORAuthStub
	cashfree        *idorCashfreeStub
	users           *postgres.UserRepo
	properties      *postgres.PropertyRepo
	tenants         *postgres.TenantRepo
	dues            *postgres.DueRepo
	payments        *postgres.PaymentRepo
	intents         *postgres.PaymentIntentRepo
	reports         *postgres.PaymentReportRepo
	capabilities    *postgres.CapabilityRepo
	slotInviteRepo  *postgres.SlotInviteRepo
	waitlistRepo    *postgres.WaitlistRepo
	joinRepo        *postgres.JoinRepo
	gamification    *postgres.GamificationRepo
	refundApprovals *postgres.RefundApprovalRepo
	financeRepo     *postgres.FinanceRepo
	payoutRepo      *postgres.PayoutRepo
	settlementRepo  *postgres.SettlementRepo
	bankTxnRepo     *postgres.BankTransactionRepo
	bankAccountRepo *postgres.BankAccountRepo
	kycRepo         *postgres.KYCRepo
	attendanceRepo  *postgres.AttendanceRepo
	outboxRepo      *postgres.OutboxRepo
}

func newOwnerIDORHarness(t *testing.T) *ownerIDORHarness {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping live owner IDOR Postgres test in -short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect to Postgres: %v", err))
	}
	t.Cleanup(pool.Close)

	encKey := bytes.Repeat([]byte{0x42}, 32)
	keyRing, err := crypto.NewKeyRing(1, encKey)
	if err != nil {
		t.Fatalf("new payout keyring: %v", err)
	}
	approvalKeyRing, err := crypto.NewApprovalKeyRing("v1", map[string][]byte{"v1": encKey})
	if err != nil {
		t.Fatalf("new approval keyring: %v", err)
	}

	h := &ownerIDORHarness{
		pool:            pool,
		secret:          "owner-idor-live-secret-32-bytes!!",
		authStub:        &ownerIDORAuthStub{},
		cashfree:        &idorCashfreeStub{},
		users:           postgres.NewUserRepo(pool),
		properties:      postgres.NewPropertyRepo(pool),
		tenants:         postgres.NewTenantRepo(pool),
		dues:            postgres.NewDueRepo(pool),
		payments:        postgres.NewPaymentRepo(pool),
		intents:         postgres.NewPaymentIntentRepo(pool),
		reports:         postgres.NewPaymentReportRepo(pool),
		capabilities:    postgres.NewCapabilityRepo(pool),
		slotInviteRepo:  postgres.NewSlotInviteRepo(pool),
		waitlistRepo:    postgres.NewWaitlistRepo(pool),
		joinRepo:        postgres.NewJoinRepo(pool),
		gamification:    postgres.NewGamificationRepo(pool),
		refundApprovals: postgres.NewRefundApprovalRepo(pool),
		financeRepo:     postgres.NewFinanceRepo(pool),
		payoutRepo:      postgres.NewPayoutRepo(pool),
		settlementRepo:  postgres.NewSettlementRepo(pool),
		bankTxnRepo:     postgres.NewBankTransactionRepo(pool),
		bankAccountRepo: postgres.NewBankAccountRepo(pool),
		kycRepo:         postgres.NewKYCRepo(pool),
		attendanceRepo:  postgres.NewAttendanceRepo(pool),
		outboxRepo:      postgres.NewOutboxRepo(pool),
	}

	onboardingRepo := postgres.NewOnboardingSettingsRepo(pool)
	gamSvc := gamification.NewService(h.gamification, h.tenants, h.dues, &events.NoopPublisher{}, nil)
	slotSvc := slotinvite.NewService(pool, h.slotInviteRepo, onboardingRepo)
	finSvc := finance.NewService(h.financeRepo, &events.NoopPublisher{})
	intelSvc := intelligence.NewService(h.financeRepo)
	kycSvc := kyc.NewService(h.kycRepo, nil, kyc.Config{})
	attSvc := attendance.NewService(pool, h.attendanceRepo, h.payoutRepo)

	gin.SetMode(gin.TestMode)
	h.router = NewRouter(Deps{
		JWTSecret:             h.secret,
		Auth:                  h.authStub,
		CashfreeClient:        h.cashfree,
		Pool:                  pool,
		PropertyStore:         h.properties,
		UserStore:             h.users,
		AuthUserRepo:          h.users,
		TenantStore:           h.tenants,
		AuthTenantRepo:        h.tenants,
		DueStore:              h.dues,
		PaymentStore:          h.payments,
		GatewayPaymentRepo:    h.payments,
		PaymentLookup:         h.payments,
		IntentStore:           h.intents,
		ReportStore:           h.reports,
		CapabilityStore:       h.capabilities,
		SlotInvites:           slotSvc,
		OnboardingSettings:    onboardingRepo,
		GamificationStore:     h.gamification,
		Gamification:          gamSvc,
		RefundApprovalRepo:    h.refundApprovals,
		Finance:               finSvc,
		Intelligence:          intelSvc,
		FinanceEnabled:        true,
		IntelligenceEnabled:   true,
		PayoutRepo:            h.payoutRepo,
		PayoutChecksumSecret:  "owner-idor-payout-checksum-32b!!",
		PayoutApprovalKeyRing: approvalKeyRing,
		PayoutEncryptionKey:   encKey,
		PayoutKeyRing:         keyRing,
		SettlementRepo:        h.settlementRepo,
		BankTxnRepo:           h.bankTxnRepo,
		BankAccountRepo:       h.bankAccountRepo,
		KYCSvc:                kycSvc,
		AttendanceRepo:        h.attendanceRepo,
		AttendanceSvc:         attSvc,
		OutboxEvents:          h.outboxRepo,
		LedgerOutboxRepo:      postgres.NewLedgerOutboxRepo(pool),
	})
	return h
}

func (h *ownerIDORHarness) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.pool.Exec(ctx, query, args...); err != nil {
		t.Fatalf("owner idor sql exec failed (%s): %v", query, err)
	}
}

func (h *ownerIDORHarness) queryInt(t *testing.T, query string, args ...any) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var val int
	if err := h.pool.QueryRow(ctx, query, args...).Scan(&val); err != nil {
		t.Fatalf("owner idor sql queryInt failed (%s): %v", query, err)
	}
	return val
}

func (h *ownerIDORHarness) queryString(t *testing.T, query string, args ...any) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var val string
	if err := h.pool.QueryRow(ctx, query, args...).Scan(&val); err != nil {
		t.Fatalf("owner idor sql queryString failed (%s): %v", query, err)
	}
	return val
}

func (h *ownerIDORHarness) seedProperty(t *testing.T, label string) *idorPropertyFixture {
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
	tenantPhone := fmt.Sprintf("+916%08d%s", seed, "4")

	h.exec(t, `INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, $2, 'Owner IDOR Rd', $3, $4, 'IDOR Owner', $5, $6)`,
		f.propID, "OIDOR-"+label, ownerPhone, "oidor-"+uniq+"@upi", "owner-"+uniq+"@oidor.test", "O"+uniq)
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
	h.exec(t, `INSERT INTO tenants (id, property_id, room_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, $3, $4, $5, '101', 100000, 5, 'active')`,
		f.tenantID, f.propID, f.roomID, "Tenant-"+label, tenantPhone)
	h.exec(t, `INSERT INTO users (id, phone, role, property_id, tenant_id) VALUES ($1, $2, 'tenant', $3, $4)`,
		f.tenantUserID, tenantPhone, f.propID, f.tenantID)

	var err error
	f.ownerTok, err = issueTestToken(h.secret, &domain.User{ID: f.ownerID, Role: domain.RoleOwner, Phone: ownerPhone, PropertyID: &f.propID})
	if err != nil {
		t.Fatalf("owner token: %v", err)
	}
	f.managerTok, err = issueTestToken(h.secret, &domain.User{ID: f.managerID, Role: domain.RoleManager, Phone: mgrPhone, PropertyID: &f.propID})
	if err != nil {
		t.Fatalf("manager token: %v", err)
	}
	f.tenantTok, err = issueTestToken(h.secret, &domain.User{ID: f.tenantUserID, Role: domain.RoleTenant, Phone: tenantPhone, PropertyID: &f.propID, TenantID: &f.tenantID})
	if err != nil {
		t.Fatalf("tenant token: %v", err)
	}
	return f
}

// scrubProperty cleans up every dependent fixture row for propID using individual
// statements (never sharing a tx that could enter 25P02 on an optional missing table).
func (h *ownerIDORHarness) scrubProperty(propID uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, q := range []string{
		"DELETE FROM payment_reports WHERE property_id = $1",
		"DELETE FROM payment_intents WHERE property_id = $1",
		"DELETE FROM refund_approval_requests WHERE property_id = $1",
		"DELETE FROM refund_allocations WHERE refund_id IN (SELECT id FROM gateway_refunds WHERE property_id = $1)",
		"DELETE FROM gateway_refunds WHERE property_id = $1",
		"DELETE FROM payment_allocations WHERE payment_id IN (SELECT id FROM payments WHERE property_id = $1)",
		"DELETE FROM payments WHERE property_id = $1",
		"DELETE FROM dues WHERE property_id = $1",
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
		_ = postgres.WithinTx(ctx, h.pool, func(tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, "SET LOCAL app.ledger_maintenance = 'on'")
			_, err := tx.Exec(ctx, q, propID)
			return err
		})
	}
}

func (h *ownerIDORHarness) call(t *testing.T, method, path, token string, headers map[string]string, body any) (int, []byte) {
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

func assertOwnerIDORMatrix(t *testing.T, h *ownerIDORHarness, method, path string, propA, propB *idorPropertyFixture, body any, foreignCodes ...int) {
	t.Helper()
	if len(foreignCodes) == 0 {
		foreignCodes = []int{http.StatusNotFound, http.StatusForbidden}
	}
	check := func(label string, code int, respBody []byte, wants ...int) {
		t.Helper()
		for _, w := range wants {
			if code == w {
				return
			}
		}
		t.Fatalf("%s (%s %s): got %d, want one of %v (body=%s)", label, method, path, code, wants, string(respBody))
	}

	code, rb := h.call(t, method, path, "", nil, body)
	check("anonymous denied", code, rb, http.StatusUnauthorized)

	code, rb = h.call(t, method, path, propA.tenantTok, nil, body)
	check("tenant denied", code, rb, http.StatusForbidden)

	code, rb = h.call(t, method, path, propA.managerTok, nil, body)
	check("manager denied", code, rb, http.StatusForbidden)

	code, rb = h.call(t, method, path, propB.ownerTok, nil, body)
	check("foreign owner denied", code, rb, foreignCodes...)

	forged := map[string]string{"X-Property-ID": propA.propID.String()}
	code, rb = h.call(t, method, path, propB.ownerTok, forged, body)
	check("foreign owner forged X-Property-ID denied", code, rb, http.StatusForbidden, http.StatusNotFound)
}
