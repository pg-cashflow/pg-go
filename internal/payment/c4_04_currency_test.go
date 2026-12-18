package payment

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type c404UnmatchedRecord struct {
	orderID     string
	cfPaymentID string
	amountPaise int64
	reason      string
	currency    string
}

type c404GatewayRepo struct {
	mu              sync.Mutex
	processedEvents map[string]bool
	unmatched       []c404UnmatchedRecord
	quarantineErr   error
}

func newC404GatewayRepo() *c404GatewayRepo {
	return &c404GatewayRepo{
		processedEvents: make(map[string]bool),
	}
}

func (m *c404GatewayRepo) RecordProcessedEvent(_ context.Context, provider, eventType, referenceID, payloadHash string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := provider + ":" + eventType + ":" + referenceID + ":" + payloadHash
	if m.processedEvents[key] {
		return false, nil
	}
	m.processedEvents[key] = true
	return true, nil
}

func (m *c404GatewayRepo) RecordUnmatchedReceipt(_ context.Context, orderID, cfPaymentID string, intentID *uuid.UUID, amountPaise int64, reason string, payload []byte) error {
	return m.RecordUnmatchedReceiptWithCurrency(context.Background(), orderID, cfPaymentID, intentID, amountPaise, "INR", reason, payload)
}

func (m *c404GatewayRepo) RecordUnmatchedReceiptWithCurrency(_ context.Context, orderID, cfPaymentID string, _ *uuid.UUID, amountPaise int64, currency, reason string, _ []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.quarantineErr != nil {
		return m.quarantineErr
	}
	for _, existing := range m.unmatched {
		if existing.orderID == orderID && existing.cfPaymentID == cfPaymentID && existing.reason == reason {
			return nil
		}
	}
	m.unmatched = append(m.unmatched, c404UnmatchedRecord{
		orderID:     orderID,
		cfPaymentID: cfPaymentID,
		amountPaise: amountPaise,
		reason:      reason,
		currency:    currency,
	})
	return nil
}

func (m *c404GatewayRepo) Create(_ context.Context, _ *domain.Payment) error {
	return nil
}

func (m *c404GatewayRepo) CreateAllocation(_ context.Context, _, _ uuid.UUID, _ int64) error {
	return nil
}

type c404IntentRepo struct {
	mu       sync.Mutex
	intent   *domain.PaymentIntent
	snapshot []domain.PaymentIntentDue
	paidCFID string
}

func (m *c404IntentRepo) GetByOrderID(_ context.Context, orderID string) (*domain.PaymentIntent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.intent != nil && m.intent.ProviderOrderID == orderID {
		return m.intent, nil
	}
	return nil, context.DeadlineExceeded
}

func (m *c404IntentRepo) GetByCFPaymentID(_ context.Context, _ string) (*domain.PaymentIntent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.intent != nil && m.intent.Status == domain.IntentPaid {
		return m.intent, nil
	}
	return nil, nil
}

func (m *c404IntentRepo) GetDuesSnapshot(_ context.Context, _ uuid.UUID) ([]domain.PaymentIntentDue, error) {
	return m.snapshot, nil
}

func (m *c404IntentRepo) MarkPaid(_ context.Context, _ uuid.UUID, cfPaymentID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.paidCFID = cfPaymentID
	m.intent.Status = domain.IntentPaid
	return nil
}

func newC404Settler(t *testing.T) (*OrderSettlementService, *c404GatewayRepo, *c404IntentRepo, *stubPaymentRepo, *domain.PaymentIntent) {
	t.Helper()
	dueID := uuid.New()
	tenantID := uuid.New()
	propID := uuid.New()
	due := &domain.Due{
		ID:         dueID,
		PropertyID: propID,
		TenantID:   tenantID,
		Amount:     100000,
		Status:     domain.DueStatusPending,
	}
	dueRepo := &stubDueRepo{dues: map[uuid.UUID]*domain.Due{dueID: due}}
	payRepo := &stubPaymentRepo{payments: make(map[string]*domain.Payment)}
	tenantRepo := &stubTenantRepo{tenants: map[uuid.UUID]*domain.Tenant{
		tenantID: {ID: tenantID, PropertyID: propID, Status: domain.TenantStatusActive},
	}}
	paySvc := NewService(dueRepo, payRepo, tenantRepo, nil, stubPublisher{})

	intent := &domain.PaymentIntent{
		ID:              uuid.New(),
		DueID:           dueID,
		Provider:        "cashfree",
		ProviderOrderID: "order_c404_" + uuid.NewString()[:8],
		AmountPaise:     100000,
		Status:          domain.IntentCreated,
	}
	gw := newC404GatewayRepo()
	ir := &c404IntentRepo{
		intent:   intent,
		snapshot: []domain.PaymentIntentDue{{DueID: dueID, AmountPaise: 100000}},
	}
	svc := NewOrderSettlementService(OrderSettlementConfig{
		GatewayPaymentRepo: gw,
		IntentStore:        ir,
		Payments:           paySvc,
	})
	return svc, gw, ir, payRepo, intent
}

func TestC404_CurrencyInvariant_INR_SettlesNormally(t *testing.T) {
	svc, gw, ir, payRepo, intent := newC404Settler(t)
	outcome, err := svc.SettleGatewayOrder(context.Background(), intent.ProviderOrderID, "cf_inr_1", "UTR_INR_1", 100000, "INR", intent, nil)
	if err != nil {
		t.Fatalf("INR settlement failed: %v", err)
	}
	if outcome != OutcomeSettled {
		t.Fatalf("expected OutcomeSettled, got %q", outcome)
	}
	if len(payRepo.payments) != 1 {
		t.Fatalf("expected 1 settled payment, got %d", len(payRepo.payments))
	}
	if len(gw.unmatched) != 0 {
		t.Fatalf("expected 0 unmatched receipts, got %d", len(gw.unmatched))
	}
	if ir.paidCFID != "cf_inr_1" {
		t.Fatalf("expected intent marked paid with cf_inr_1, got %q", ir.paidCFID)
	}
}

func TestC404_CurrencyInvariant_USD_QuarantinedNeverSettled(t *testing.T) {
	svc, gw, ir, payRepo, intent := newC404Settler(t)
	outcome, err := svc.SettleGatewayOrder(context.Background(), intent.ProviderOrderID, "cf_usd_1", "UTR_USD_1", 100000, "USD", intent, nil)
	if err != nil {
		t.Fatalf("expected durable quarantine without error, got: %v", err)
	}
	if outcome != OutcomeQuarantined {
		t.Fatalf("expected OutcomeQuarantined for USD capture, got %q", outcome)
	}
	if len(payRepo.payments) != 0 {
		t.Fatalf("expected 0 settled payments for USD capture, got %d", len(payRepo.payments))
	}
	if ir.paidCFID != "" {
		t.Fatalf("expected intent NOT marked paid for USD capture, got %q", ir.paidCFID)
	}
	if len(gw.unmatched) != 1 || gw.unmatched[0].currency != "USD" {
		t.Fatalf("expected 1 durable unmatched receipt with currency USD, got %+v", gw.unmatched)
	}
}

func TestC404_CurrencyInvariant_EmptyCurrency_QuarantinedNeverSettled(t *testing.T) {
	svc, gw, ir, payRepo, intent := newC404Settler(t)
	outcome, err := svc.SettleGatewayOrder(context.Background(), intent.ProviderOrderID, "cf_empty_1", "UTR_EMPTY_1", 100000, "  ", intent, nil)
	if err != nil {
		t.Fatalf("expected durable quarantine without error, got: %v", err)
	}
	if outcome != OutcomeQuarantined {
		t.Fatalf("expected OutcomeQuarantined for empty currency, got %q", outcome)
	}
	if len(payRepo.payments) != 0 {
		t.Fatalf("expected 0 settled payments for empty currency, got %d", len(payRepo.payments))
	}
	if ir.paidCFID != "" {
		t.Fatalf("expected intent NOT marked paid for empty currency, got %q", ir.paidCFID)
	}
	if len(gw.unmatched) != 1 || gw.unmatched[0].currency != "UNKNOWN" {
		t.Fatalf("expected 1 durable unmatched receipt with currency UNKNOWN, got %+v", gw.unmatched)
	}
}

func TestC404_CurrencyInvariant_MissingCurrency_QuarantinedNeverSettled(t *testing.T) {
	svc, gw, ir, payRepo, intent := newC404Settler(t)
	outcome, err := svc.SettleGatewayOrder(context.Background(), intent.ProviderOrderID, "cf_missing_1", "UTR_MISS_1", 100000, "", intent, nil)
	if err != nil {
		t.Fatalf("expected durable quarantine without error, got: %v", err)
	}
	if outcome != OutcomeQuarantined {
		t.Fatalf("expected OutcomeQuarantined for missing currency, got %q", outcome)
	}
	if len(payRepo.payments) != 0 {
		t.Fatalf("expected 0 settled payments for missing currency, got %d", len(payRepo.payments))
	}
	if ir.paidCFID != "" {
		t.Fatalf("expected intent NOT marked paid for missing currency, got %q", ir.paidCFID)
	}
	if len(gw.unmatched) != 1 || gw.unmatched[0].currency != "UNKNOWN" {
		t.Fatalf("expected 1 durable unmatched receipt with currency UNKNOWN, got %+v", gw.unmatched)
	}
}

func TestC404_CurrencyInvariant_DuplicateQuarantinedCapture_SingleReceipt(t *testing.T) {
	svc, gw, _, payRepo, intent := newC404Settler(t)
	o1, err1 := svc.SettleGatewayOrder(context.Background(), intent.ProviderOrderID, "cf_usd_dup", "UTR_DUP", 100000, "USD", intent, nil)
	o2, err2 := svc.SettleGatewayOrder(context.Background(), intent.ProviderOrderID, "cf_usd_dup", "UTR_DUP", 100000, "USD", intent, nil)
	if err1 != nil || err2 != nil || o1 != OutcomeQuarantined || o2 != OutcomeQuarantined {
		t.Fatalf("expected both deliveries quarantined without error, got (%q,%v) (%q,%v)", o1, err1, o2, err2)
	}
	if len(payRepo.payments) != 0 {
		t.Fatalf("expected 0 settled payments, got %d", len(payRepo.payments))
	}
	if len(gw.unmatched) != 1 {
		t.Fatalf("expected exactly 1 deduplicated unmatched receipt, got %d", len(gw.unmatched))
	}
}

func TestC404_CurrencyInvariant_MissingCurrencyFollowedByVerifiedINR_Recovers(t *testing.T) {
	svc, gw, ir, payRepo, intent := newC404Settler(t)

	// 1. Initial delivery has missing currency -> quarantined as UNKNOWN, must NOT suppress cf_recover_1
	outcome, err := svc.SettleGatewayOrder(context.Background(), intent.ProviderOrderID, "cf_recover_1", "UTR_REC_1", 100000, "", intent, nil)
	if err != nil || outcome != OutcomeQuarantined {
		t.Fatalf("expected initial missing-currency delivery quarantined, got (%q, %v)", outcome, err)
	}
	if len(payRepo.payments) != 0 {
		t.Fatalf("expected 0 payments before currency verification, got %d", len(payRepo.payments))
	}
	if len(gw.unmatched) != 1 || gw.unmatched[0].currency != "UNKNOWN" {
		t.Fatalf("expected UNKNOWN unmatched receipt, got %+v", gw.unmatched)
	}

	// 2. Authoritative recovery confirms INR for the same cf_payment_id -> must settle normally
	outcome2, err2 := svc.SettleGatewayOrder(context.Background(), intent.ProviderOrderID, "cf_recover_1", "UTR_REC_1", 100000, "INR", intent, nil)
	if err2 != nil || outcome2 != OutcomeSettled {
		t.Fatalf("expected verified INR recovery to settle, got (%q, %v)", outcome2, err2)
	}
	if len(payRepo.payments) != 1 {
		t.Fatalf("expected 1 settled payment after INR verification, got %d", len(payRepo.payments))
	}
	if ir.paidCFID != "cf_recover_1" {
		t.Fatalf("expected intent marked paid with cf_recover_1, got %q", ir.paidCFID)
	}
}

func TestC404_CurrencyInvariant_ConcurrentINRAndUSD_OnlyINRSettles(t *testing.T) {
	svc, gw, ir, payRepo, intent := newC404Settler(t)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = svc.SettleGatewayOrder(context.Background(), intent.ProviderOrderID, "cf_conc_usd", "UTR_USD", 100000, "USD", intent, nil)
	}()
	go func() {
		defer wg.Done()
		_, _ = svc.SettleGatewayOrder(context.Background(), intent.ProviderOrderID, "cf_conc_inr", "UTR_INR", 100000, "INR", intent, nil)
	}()
	wg.Wait()

	if len(payRepo.payments) != 1 {
		t.Fatalf("expected exactly 1 settled payment (INR only), got %d", len(payRepo.payments))
	}
	if ir.paidCFID != "cf_conc_inr" {
		t.Fatalf("expected intent marked paid by cf_conc_inr, got %q", ir.paidCFID)
	}
	if len(gw.unmatched) != 1 || gw.unmatched[0].cfPaymentID != "cf_conc_usd" {
		t.Fatalf("expected cf_conc_usd quarantined in unmatched receipts, got %+v", gw.unmatched)
	}
}

func TestC404_CurrencyInvariant_QuarantineDBFailure_ReturnsError(t *testing.T) {
	svc, gw, ir, payRepo, intent := newC404Settler(t)
	gw.quarantineErr = errors.New("db unavailable")

	_, err := svc.SettleGatewayOrder(context.Background(), intent.ProviderOrderID, "cf_usd_dbfail", "UTR_DBFAIL", 100000, "USD", intent, nil)
	if err == nil {
		t.Fatal("expected error when quarantine persistence fails, got nil")
	}
	if len(payRepo.payments) != 0 {
		t.Fatalf("expected 0 settled payments, got %d", len(payRepo.payments))
	}
	if ir.paidCFID != "" {
		t.Fatalf("expected intent not paid, got %q", ir.paidCFID)
	}
}
