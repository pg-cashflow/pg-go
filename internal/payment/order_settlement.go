package payment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

type webhookEventIDContextKey struct{}
type providerPaymentAtContextKey struct{}

// WithWebhookEventID attaches a webhook_events.id to ctx so SettleGatewayOrder can
// mark the audit row processed inside the same settlement database transaction.
func WithWebhookEventID(ctx context.Context, id uuid.UUID) context.Context {
	if id == uuid.Nil {
		return ctx
	}
	return context.WithValue(ctx, webhookEventIDContextKey{}, id)
}

// WebhookEventIDFromContext returns the webhook_events.id attached to ctx, if any.
func WebhookEventIDFromContext(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(webhookEventIDContextKey{}).(uuid.UUID)
	return id, ok && id != uuid.Nil
}

// WithProviderPaymentAt attaches the provider-reported payment completion timestamp to ctx.
func WithProviderPaymentAt(ctx context.Context, at time.Time) context.Context {
	if at.IsZero() {
		return ctx
	}
	u := at.UTC()
	return context.WithValue(ctx, providerPaymentAtContextKey{}, u)
}

// ProviderPaymentAtFromContext returns the provider-reported payment timestamp attached to ctx, if any.
func ProviderPaymentAtFromContext(ctx context.Context) (*time.Time, bool) {
	at, ok := ctx.Value(providerPaymentAtContextKey{}).(time.Time)
	if !ok || at.IsZero() {
		return nil, false
	}
	u := at.UTC()
	return &u, true
}

// SettlementOutcome classifies the durable result of SettleGatewayOrder.
type SettlementOutcome string

const (
	OutcomeSettled          SettlementOutcome = "settled"
	OutcomeQuarantined      SettlementOutcome = "quarantined"
	OutcomeAlreadyProcessed SettlementOutcome = "already_processed"
)

// OrderGatewaySettler settles a captured provider order canonically and idempotently.
type OrderGatewaySettler interface {
	SettleGatewayOrder(
		ctx context.Context,
		orderID string,
		cfPaymentID string,
		txnID string,
		amountPaise int64,
		paymentCurrency string,
		intent *domain.PaymentIntent,
		rawPayload []byte,
	) (SettlementOutcome, error)
}

// CurrencyAwareUnmatchedReceiptRepository persists unmatched receipts with explicit currency.
type CurrencyAwareUnmatchedReceiptRepository interface {
	RecordUnmatchedReceiptWithCurrency(ctx context.Context, orderID, cfPaymentID string, intentID *uuid.UUID, amountPaise int64, currency, reason string, payload []byte) error
}

// GatewayPaymentRepository provides persistence for gateway payments, audit events, and allocations.
type GatewayPaymentRepository interface {
	RecordProcessedEvent(ctx context.Context, provider, eventType, referenceID, payloadHash string) (bool, error)
	RecordUnmatchedReceipt(ctx context.Context, orderID, cfPaymentID string, intentID *uuid.UUID, amountPaise int64, reason string, payload []byte) error
	Create(ctx context.Context, p *domain.Payment) error
	CreateAllocation(ctx context.Context, paymentID, dueID uuid.UUID, amountPaise int64) error
}

// PaymentIntentRepository loads and updates payment intents and snapshot dues.
type PaymentIntentRepository interface {
	GetByOrderID(ctx context.Context, orderID string) (*domain.PaymentIntent, error)
	GetByCFPaymentID(ctx context.Context, cfPaymentID string) (*domain.PaymentIntent, error)
	GetDuesSnapshot(ctx context.Context, intentID uuid.UUID) ([]domain.PaymentIntentDue, error)
	MarkPaid(ctx context.Context, id uuid.UUID, cfPaymentID string) error
}

// LedgerOutboxInserter writes outbox events within a transaction.
type LedgerOutboxInserter interface {
	InsertLedgerOutboxEventTx(ctx context.Context, tx pgx.Tx, evt *domain.LedgerOutboxEvent) error
}

// GatewayPaymentSettler settles a due against a gateway transaction.
type GatewayPaymentSettler interface {
	GatewaySettle(ctx context.Context, dueID uuid.UUID, amountPaise int64, bankRef string, dedupKey ...string) (*domain.Payment, error)
}

// OrderSettlementConfig configures OrderSettlementService.
type OrderSettlementConfig struct {
	Pool               *pgxpool.Pool
	TxRole             string // optional: postgres.DBRoleWorker for worker pools (e.g. cashfree-poll); defaults to postgres.DBRoleMaint
	GatewayPaymentRepo GatewayPaymentRepository
	IntentStore        PaymentIntentRepository
	LedgerOutboxRepo   LedgerOutboxInserter
	FinanceEnabled     bool
	Payments           GatewayPaymentSettler
}

// OrderSettlementService performs canonical, idempotent settlement for gateway orders.
// Both HTTP webhooks and background polling workers invoke this service to prevent divergence.
type OrderSettlementService struct {
	pool               *pgxpool.Pool
	txRole             string
	gatewayPaymentRepo GatewayPaymentRepository
	intentStore        PaymentIntentRepository
	ledgerOutboxRepo   LedgerOutboxInserter
	financeEnabled     bool
	payments           GatewayPaymentSettler
}

// NewOrderSettlementService constructs an OrderSettlementService.
func NewOrderSettlementService(cfg OrderSettlementConfig) *OrderSettlementService {
	txRole := cfg.TxRole
	if txRole == "" {
		txRole = postgres.DBRoleMaint
	}
	return &OrderSettlementService{
		pool:               cfg.Pool,
		txRole:             txRole,
		gatewayPaymentRepo: cfg.GatewayPaymentRepo,
		intentStore:        cfg.IntentStore,
		ledgerOutboxRepo:   cfg.LedgerOutboxRepo,
		financeEnabled:     cfg.FinanceEnabled,
		payments:           cfg.Payments,
	}
}

const canonicalCashfreePaymentConstraint = "uq_payments_cf_payment_id"

type settlementCollisionError struct {
	constraintName string
	err            error
}

func (e *settlementCollisionError) Error() string {
	return fmt.Sprintf("settlement unique collision (%s): %v", e.constraintName, e.err)
}

func (e *settlementCollisionError) Unwrap() error { return e.err }

func classifyCreateCollision(err error) (bool, string) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return true, pgErr.ConstraintName
	}
	if errors.Is(err, domain.ErrDuplicateTxn) {
		return true, ""
	}
	return false, ""
}

func nonEmptyStrPtr(s string) *string {
	t := strings.TrimSpace(s)
	if t == "" {
		return nil
	}
	return &t
}

// ensureSettlementRawPayload guarantees SettleGatewayOrder and quarantineNonINR always pass
// valid, non-empty, PostgreSQL-JSONB-safe JSON to unmatched receipt repositories even when
// callers (polling, quarantine, checkout verify) pass nil or malformed provider bytes.
func ensureSettlementRawPayload(rawPayload []byte, orderID, cfPaymentID string, amountPaise int64, currency string) []byte {
	trimmed := bytes.TrimSpace(rawPayload)
	if len(trimmed) == 0 {
		curr := strings.ToUpper(strings.TrimSpace(currency))
		if curr == "" {
			curr = "UNKNOWN"
		}
		fallback, err := json.Marshal(map[string]any{
			"source":        "settlement_fallback",
			"order_id":      orderID,
			"cf_payment_id": cfPaymentID,
			"amount_paise":  amountPaise,
			"currency":      curr,
		})
		if err != nil {
			return []byte("{}")
		}
		return fallback
	}
	return postgres.NormalizeUnmatchedRawPayload(trimmed)
}

// SettleGatewayOrder executes canonical, idempotent settlement for a gateway payment.
// It enforces top-down hierarchical locking (tenants -> dues -> payment_intents),
// natural key deduplication on cf_payment_id, snapshot-based multi-due allocation,
// unapplied payment handling, and ledger outbox mirroring.
type existingPaymentState struct {
	id              uuid.UUID
	amount          int64
	propertyID      uuid.UUID
	provider        string
	isUnapplied     bool
	providerOrderID string
	intentStatus    string
	hasAllocations  bool
}

func isExactSettledPaymentMatch(existing existingPaymentState, orderID string, propID uuid.UUID, amountPaise int64) bool {
	if existing.provider != "cashfree" {
		return false
	}
	if existing.amount <= 0 || existing.amount != amountPaise {
		return false
	}
	if propID == uuid.Nil || existing.propertyID != propID {
		return false
	}
	if strings.TrimSpace(orderID) == "" || existing.providerOrderID != orderID {
		return false
	}
	return existing.intentStatus == string(domain.IntentPaid) && (existing.hasAllocations || existing.isUnapplied)
}

func (s *OrderSettlementService) runSingleTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	switch s.txRole {
	case postgres.DBRoleWorker:
		return postgres.WithinWorkerTx(ctx, s.pool, "order_settlement.settle", fn)
	case postgres.DBRoleMaint:
		return postgres.WithinMaintTx(ctx, s.pool, "order_settlement.settle", fn)
	default:
		return fmt.Errorf("invalid OrderSettlementService tx role %q", s.txRole)
	}
}

// runQuarantineTx executes quarantineNonINR and amount_mismatch inside a single
// transaction serialized by cf_unmatched:<cfPaymentID>. While privileged, it checks
// global payments.cf_payment_id state and resolves missing intent.PropertyID
// authoritatively from payment_intents. Unless an exact settled match suppresses
// a duplicate delivery, it switches to property-scoped pgapp_app in the same
// transaction (keeping the advisory lock held) and persists the unmatched receipt.
func (s *OrderSettlementService) runQuarantineTx(
	ctx context.Context,
	orderID string,
	cfPaymentID string,
	intent *domain.PaymentIntent,
	amountPaise int64,
	storeCurr string,
	reason string,
	rawPayload []byte,
	suppressIfExactSettled bool,
) (SettlementOutcome, error) {
	evtID, hasEvtID := WebhookEventIDFromContext(ctx)
	outcome := OutcomeQuarantined

	txErr := s.runSingleTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "cf_unmatched:"+cfPaymentID); err != nil {
			return fmt.Errorf("acquire unmatched receipt advisory lock: %w", err)
		}

		var intentIDPtr *uuid.UUID
		var resolvedPropID uuid.UUID
		if intent != nil {
			if intent.ID != uuid.Nil {
				id := intent.ID
				intentIDPtr = &id
			}
			resolvedPropID = intent.PropertyID
		}

		// Resolve authoritative property_id from payment_intents while still privileged.
		if resolvedPropID == uuid.Nil {
			if strings.TrimSpace(orderID) == "" {
				return errors.New("quarantine unmatched receipt: order_id is required when resolving missing property_id")
			}
			var lookedUpID, lookedUpProp uuid.UUID
			var lookedUpOrder, lookedUpProvider string
			var lookupErr error
			if intentIDPtr != nil {
				lookupErr = tx.QueryRow(ctx, `
					SELECT id, COALESCE(property_id, '00000000-0000-0000-0000-000000000000'::uuid), COALESCE(provider_order_id, ''), COALESCE(provider, '')
					FROM payment_intents
					WHERE id = $1`, *intentIDPtr).Scan(&lookedUpID, &lookedUpProp, &lookedUpOrder, &lookedUpProvider)
			} else {
				lookupErr = tx.QueryRow(ctx, `
					SELECT id, COALESCE(property_id, '00000000-0000-0000-0000-000000000000'::uuid), COALESCE(provider_order_id, ''), COALESCE(provider, '')
					FROM payment_intents
					WHERE provider = 'cashfree' AND provider_order_id = $1
					ORDER BY created_at DESC LIMIT 1`, orderID).Scan(&lookedUpID, &lookedUpProp, &lookedUpOrder, &lookedUpProvider)
			}
			if lookupErr != nil {
				return fmt.Errorf("resolve authoritative property_id for quarantine: %w", lookupErr)
			}
			if lookedUpProp == uuid.Nil || lookedUpProvider != "cashfree" || lookedUpOrder != orderID {
				return errors.New("quarantine unmatched receipt: payment intent identity or property_id invalid")
			}
			resolvedPropID = lookedUpProp
			if intentIDPtr == nil {
				intentIDPtr = &lookedUpID
			}
		}

		// Global lookup on payments.cf_payment_id before downgrading to pgapp_app.
		var existing existingPaymentState
		errPay := tx.QueryRow(ctx, `
			SELECT p.id,
			       p.amount,
			       COALESCE(p.property_id, '00000000-0000-0000-0000-000000000000'::uuid),
			       COALESCE(p.provider, ''),
			       p.is_unapplied,
			       COALESCE(pi.provider_order_id, ''),
			       COALESCE(pi.status, ''),
			       EXISTS (SELECT 1 FROM payment_allocations pa WHERE pa.payment_id = p.id) AS has_allocations
			FROM payments p
			LEFT JOIN payment_intents pi ON pi.cf_payment_id = p.cf_payment_id AND pi.provider = 'cashfree'
			WHERE p.cf_payment_id = $1
			ORDER BY (CASE WHEN pi.provider_order_id = $2 THEN 0 ELSE 1 END), pi.created_at DESC NULLS LAST
			LIMIT 1`, cfPaymentID, orderID).Scan(
			&existing.id,
			&existing.amount,
			&existing.propertyID,
			&existing.provider,
			&existing.isUnapplied,
			&existing.providerOrderID,
			&existing.intentStatus,
			&existing.hasAllocations,
		)
		if errPay != nil && !errors.Is(errPay, pgx.ErrNoRows) {
			return fmt.Errorf("check existing payment for quarantine: %w", errPay)
		}

		txPayRepo := postgres.NewPaymentRepo(tx)
		if suppressIfExactSettled && errPay == nil && isExactSettledPaymentMatch(existing, orderID, resolvedPropID, amountPaise) {
			outcome = OutcomeAlreadyProcessed
			if hasEvtID {
				if err := txPayRepo.UpdateWebhookEventStatus(ctx, evtID, "processed", nil); err != nil {
					return fmt.Errorf("update webhook event status for already-settled delivery: %w", err)
				}
			}
			return nil
		}

		// Check for a prior held receipt on this globally unique (cashfree, cf_payment_id) while
		// still privileged so a conflicting USD/amount_mismatch delivery cannot be silently swallowed
		// by RecordUnmatchedReceiptWithCurrency's ON CONFLICT DO NOTHING and overwritten by a later INR delivery.
		var priorReceiptID uuid.UUID
		var priorPropID *uuid.UUID
		var priorCurr, priorReason, priorOrder string
		var priorAmt int64
		errPriorRec := tx.QueryRow(ctx, `
			SELECT id, property_id, COALESCE(provider_order_id, ''), amount_paise,
			       UPPER(BTRIM(COALESCE(currency, ''))), BTRIM(COALESCE(failure_reason, ''))
			FROM unmatched_gateway_receipts
			WHERE provider = 'cashfree' AND provider_payment_id = $1 AND status = 'held'
			ORDER BY created_at DESC, id ASC
			LIMIT 1
			FOR UPDATE`, cfPaymentID).Scan(&priorReceiptID, &priorPropID, &priorOrder, &priorAmt, &priorCurr, &priorReason)
		if errPriorRec != nil && !errors.Is(errPriorRec, pgx.ErrNoRows) {
			return fmt.Errorf("check prior unmatched receipt for quarantine: %w", errPriorRec)
		}

		// Cross-property conflict over a prior held UNKNOWN / currency_missing receipt:
		// because uq_unmatched_provider_payment is global, ON CONFLICT DO NOTHING would
		// silently drop this conflict and let a later INR delivery for priorPropID auto-settle.
		// Escalate failure_reason while still privileged using a non-leaking generic note
		// (zero incoming property/order/amount details written onto the other property's row).
		if errPriorRec == nil &&
			(priorPropID == nil || *priorPropID != resolvedPropID) &&
			priorCurr == "UNKNOWN" && priorReason == "currency_missing" {
			genericNote := "conflict escalated: conflicting capture detected for same provider payment id"
			tag, err := tx.Exec(ctx, `
				UPDATE unmatched_gateway_receipts
				SET failure_reason = 'duplicate_payment',
				    resolution_notes = CASE
				        WHEN COALESCE(resolution_notes, '') = '' THEN $2
				        ELSE resolution_notes || '; ' || $2
				    END,
				    updated_at = NOW()
				WHERE id = $1
				  AND status = 'held'
				  AND UPPER(BTRIM(currency)) = 'UNKNOWN'
				  AND BTRIM(failure_reason) = 'currency_missing'`,
				priorReceiptID, genericNote)
			if err != nil {
				return fmt.Errorf("escalate cross-property held unknown receipt: %w", err)
			}
			if tag.RowsAffected() != 1 {
				return fmt.Errorf("escalate cross-property held unknown receipt affected %d rows, want 1", tag.RowsAffected())
			}
			if hasEvtID {
				r := reason
				if err := txPayRepo.UpdateWebhookEventStatus(ctx, evtID, "unmatched", &r); err != nil {
					return fmt.Errorf("update webhook event status for cross-property quarantine: %w", err)
				}
			}
			return nil
		}

		// Drop to property-scoped pgapp_app inside the SAME transaction (advisory lock remains held).
		propStr := resolvedPropID.String()
		if _, err := tx.Exec(ctx, `SELECT set_config('role', 'pgapp_app', true), set_config('app.current_user_id', '', true), set_config('app.current_property_id', $1, true), set_config('app.current_tenant_id', '', true), set_config('app.current_role', '', true)`, propStr); err != nil {
			return fmt.Errorf("drop quarantine tx to pgapp_app: %w", err)
		}
		var activeRole, activeProp string
		if err := tx.QueryRow(ctx, `SELECT current_user, COALESCE(current_setting('app.current_property_id', true), '')`).Scan(&activeRole, &activeProp); err != nil {
			return fmt.Errorf("verify quarantine tx role and property scope: %w", err)
		}
		if activeRole != "pgapp_app" || activeProp != propStr {
			return fmt.Errorf("unexpected quarantine tx scope role=%q property=%q, want pgapp_app/%q", activeRole, activeProp, propStr)
		}

		escalatePrior := errPriorRec == nil &&
			priorPropID != nil && *priorPropID == resolvedPropID &&
			priorCurr == "UNKNOWN" && priorReason == "currency_missing" &&
			(storeCurr != "UNKNOWN" || reason != "currency_missing" || amountPaise != priorAmt || orderID != priorOrder)

		if escalatePrior {
			newCurr := priorCurr
			if storeCurr != "" && storeCurr != "UNKNOWN" {
				newCurr = storeCurr
			}
			newReason := reason
			if newReason == "" || newReason == "currency_missing" {
				if amountPaise != priorAmt {
					newReason = "amount_mismatch"
				} else if orderID != priorOrder {
					newReason = "duplicate_payment"
				} else if newReason == "" {
					newReason = priorReason
				}
			}
			note := fmt.Sprintf("conflict escalated from currency_missing (incoming currency=%s reason=%s amount=%d order=%s)", storeCurr, reason, amountPaise, orderID)
			tag, err := tx.Exec(ctx, `
				UPDATE unmatched_gateway_receipts
				SET currency = $2,
				    failure_reason = $3,
				    resolution_notes = CASE
				        WHEN COALESCE(resolution_notes, '') = '' THEN $4
				        ELSE resolution_notes || '; ' || $4
				    END,
				    updated_at = NOW()
				WHERE id = $1
				  AND status = 'held'
				  AND property_id = $5
				  AND UPPER(BTRIM(currency)) = 'UNKNOWN'
				  AND BTRIM(failure_reason) = 'currency_missing'`,
				priorReceiptID, newCurr, newReason, note, resolvedPropID)
			if err != nil {
				return fmt.Errorf("escalate held unknown receipt on conflict: %w", err)
			}
			if tag.RowsAffected() != 1 {
				return fmt.Errorf("escalate held unknown receipt affected %d rows, want 1", tag.RowsAffected())
			}
		} else if err := txPayRepo.RecordUnmatchedReceiptWithCurrency(ctx, orderID, cfPaymentID, intentIDPtr, amountPaise, storeCurr, reason, rawPayload); err != nil {
			return err
		}
		if hasEvtID {
			r := reason
			if err := txPayRepo.UpdateWebhookEventStatus(ctx, evtID, "unmatched", &r); err != nil {
				return fmt.Errorf("update webhook event status for quarantine: %w", err)
			}
		}
		return nil
	})
	if txErr != nil {
		return "", txErr
	}
	return outcome, nil
}

func (s *OrderSettlementService) quarantineNonINR(
	ctx context.Context,
	orderID string,
	cfPaymentID string,
	intent *domain.PaymentIntent,
	amountPaise int64,
	storeCurr string,
	reason string,
	rawPayload []byte,
) (SettlementOutcome, error) {
	rawPayload = ensureSettlementRawPayload(rawPayload, orderID, cfPaymentID, amountPaise, storeCurr)
	var intentIDPtr *uuid.UUID
	if intent != nil && intent.ID != uuid.Nil {
		intentIDPtr = &intent.ID
	}
	if s.pool != nil {
		suppress := storeCurr == "UNKNOWN" && reason == "currency_missing"
		return s.runQuarantineTx(ctx, orderID, cfPaymentID, intent, amountPaise, storeCurr, reason, rawPayload, suppress)
	}
	if s.gatewayPaymentRepo == nil {
		return "", errors.New("quarantine repository unavailable for non-INR capture")
	}
	if curRepo, ok := s.gatewayPaymentRepo.(CurrencyAwareUnmatchedReceiptRepository); ok {
		if err := curRepo.RecordUnmatchedReceiptWithCurrency(ctx, orderID, cfPaymentID, intentIDPtr, amountPaise, storeCurr, reason, rawPayload); err != nil {
			return "", err
		}
		return OutcomeQuarantined, nil
	}
	if err := s.gatewayPaymentRepo.RecordUnmatchedReceipt(ctx, orderID, cfPaymentID, intentIDPtr, amountPaise, reason, rawPayload); err != nil {
		return "", err
	}
	return OutcomeQuarantined, nil
}

// QuarantineUnmatchedCapture persists an ambiguous multi-capture payment as an
// unmatched_gateway_receipt with failure_reason='duplicate_payment' using the
// canonical runQuarantineTx path (cf_unmatched advisory lock, global payment
// lookup, escalatePrior, and property-scoped pgapp_app downgrade).
// It never suppresses quarantine when an exact settled payment already exists
// and never enters normal settlement/allocation logic.
func (s *OrderSettlementService) QuarantineUnmatchedCapture(
	ctx context.Context,
	orderID string,
	cfPaymentID string,
	amountPaise int64,
	paymentCurrency string,
	intent *domain.PaymentIntent,
	rawPayload []byte,
) (SettlementOutcome, error) {
	if strings.TrimSpace(cfPaymentID) == "" {
		return "", errors.New("quarantine unmatched capture failed: cf_payment_id cannot be blank")
	}
	storeCurr := strings.ToUpper(strings.TrimSpace(paymentCurrency))
	if storeCurr == "" {
		storeCurr = "UNKNOWN"
	}
	const reason = "duplicate_payment"
	rawPayload = ensureSettlementRawPayload(rawPayload, orderID, cfPaymentID, amountPaise, storeCurr)
	var intentIDPtr *uuid.UUID
	if intent != nil && intent.ID != uuid.Nil {
		intentIDPtr = &intent.ID
	}
	if s.pool != nil {
		return s.runQuarantineTx(ctx, orderID, cfPaymentID, intent, amountPaise, storeCurr, reason, rawPayload, false)
	}
	if s.gatewayPaymentRepo == nil {
		return "", errors.New("quarantine repository unavailable for ambiguous capture")
	}
	if curRepo, ok := s.gatewayPaymentRepo.(CurrencyAwareUnmatchedReceiptRepository); ok {
		if err := curRepo.RecordUnmatchedReceiptWithCurrency(ctx, orderID, cfPaymentID, intentIDPtr, amountPaise, storeCurr, reason, rawPayload); err != nil {
			return "", err
		}
		return OutcomeQuarantined, nil
	}
	if err := s.gatewayPaymentRepo.RecordUnmatchedReceipt(ctx, orderID, cfPaymentID, intentIDPtr, amountPaise, reason, rawPayload); err != nil {
		return "", err
	}
	return OutcomeQuarantined, nil
}

type priorHeldReceipt struct {
	id            uuid.UUID
	orderID       string
	propertyID    *uuid.UUID
	amountPaise   int64
	currency      string
	failureReason string
}

type priorReceiptQuarantineError struct {
	reason string
}

func (e *priorReceiptQuarantineError) Error() string {
	return "prior held receipt failed INR recovery validation: " + e.reason
}

// evaluatePriorHeldReceipt enforces all five P-5 predicates before an existing
// held receipt can be auto-recovered upon authoritative INR verification:
// provider_order_id, amount_paise, property_id, currency == 'UNKNOWN', and
// failure_reason == 'currency_missing'.
func evaluatePriorHeldReceipt(prior priorHeldReceipt, orderID string, expectedPropID uuid.UUID, amountPaise int64) (string, bool) {
	if strings.ToUpper(strings.TrimSpace(prior.currency)) != "UNKNOWN" {
		return "prior_receipt_currency_mismatch", false
	}
	if strings.TrimSpace(prior.failureReason) != "currency_missing" {
		return "prior_receipt_reason_not_currency_missing", false
	}
	if strings.TrimSpace(orderID) == "" || prior.orderID != orderID {
		return "prior_receipt_order_mismatch", false
	}
	if prior.amountPaise != amountPaise {
		return "prior_receipt_amount_mismatch", false
	}
	if expectedPropID == uuid.Nil || prior.propertyID == nil || *prior.propertyID != expectedPropID {
		return "prior_receipt_property_mismatch", false
	}
	return "", true
}

func (s *OrderSettlementService) SettleGatewayOrder(
	ctx context.Context,
	orderID string,
	cfPaymentID string,
	txnID string,
	amountPaise int64,
	paymentCurrency string,
	intent *domain.PaymentIntent,
	rawPayload []byte,
) (SettlementOutcome, error) {
	rawPayload = ensureSettlementRawPayload(rawPayload, orderID, cfPaymentID, amountPaise, paymentCurrency)
	bankRef := txnID
	if strings.TrimSpace(cfPaymentID) == "" {
		return "", errors.New("settle payment failed: cf_payment_id cannot be blank")
	}
	if intent == nil && s.intentStore != nil {
		var err error
		intent, err = s.intentStore.GetByOrderID(ctx, orderID)
		if err != nil {
			return "", err
		}
	}
	if intent == nil {
		return "", errors.New("payment intent unavailable")
	}

	normCurr := strings.ToUpper(strings.TrimSpace(paymentCurrency))
	if normCurr != "INR" {
		storeCurr := normCurr
		reason := "currency_mismatch"
		if storeCurr == "" {
			storeCurr = "UNKNOWN"
			reason = "currency_missing"
		}
		return s.quarantineNonINR(ctx, orderID, cfPaymentID, intent, amountPaise, storeCurr, reason, rawPayload)
	}

	if intent.AmountPaise <= 0 {
		return "", fmt.Errorf("invalid payment intent amount: %d paise", intent.AmountPaise)
	}
	if amountPaise != intent.AmountPaise {
		reason := "amount_mismatch"
		if s.pool != nil {
			return s.runQuarantineTx(ctx, orderID, cfPaymentID, intent, amountPaise, "INR", reason, rawPayload, true)
		} else if s.gatewayPaymentRepo != nil {
			if err := s.gatewayPaymentRepo.RecordUnmatchedReceipt(ctx, orderID, cfPaymentID, &intent.ID, amountPaise, reason, rawPayload); err != nil {
				return "", fmt.Errorf("record unmatched receipt for amount mismatch: %w", err)
			}
			return OutcomeQuarantined, nil
		}
		return "", fmt.Errorf("settle amount mismatch: expected %d paise, got %d paise", intent.AmountPaise, amountPaise)
	}

	if s.pool != nil && s.gatewayPaymentRepo != nil {
		if intent.PropertyID != uuid.Nil {
			ctx = requestscope.WithPropertyID(ctx, intent.PropertyID)
		}
		evtID, hasEvtID := WebhookEventIDFromContext(ctx)
		outcome := OutcomeSettled
		var quarantineReason string
		txErr := s.runSingleTx(ctx, func(tx pgx.Tx) error {
			// Serialize prior-receipt visibility and settlement for this globally unique
			// (provider, provider_payment_id) in ONE transaction to eliminate TOCTOU races
			// across properties and NULL-property held receipts.
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "cf_unmatched:"+cfPaymentID); err != nil {
				return fmt.Errorf("acquire unmatched receipt advisory lock: %w", err)
			}

			// F-P1-15: Resolve authoritative PropertyID BEFORE evaluatePriorHeldReceipt
			// and BEFORE dropping to pgapp_app RLS if intent.PropertyID is Nil.
			resolvedPropID := intent.PropertyID
			if resolvedPropID == uuid.Nil {
				if intent.DueID != uuid.Nil {
					_ = tx.QueryRow(ctx, `SELECT property_id FROM dues WHERE id = $1`, intent.DueID).Scan(&resolvedPropID)
				}
				if resolvedPropID == uuid.Nil && intent.ID != uuid.Nil {
					_ = tx.QueryRow(ctx, `
						SELECT d.property_id
						FROM payment_intent_dues pid
						JOIN dues d ON d.id = pid.due_id
						WHERE pid.payment_intent_id = $1
						LIMIT 1`, intent.ID).Scan(&resolvedPropID)
				}
				if resolvedPropID == uuid.Nil {
					return fmt.Errorf("settle gateway order %s: unable to resolve authoritative property_id before RLS downgrade", orderID)
				}
				intent.PropertyID = resolvedPropID
				ctx = requestscope.WithPropertyID(ctx, resolvedPropID)
			}

			txPayRepo := postgres.NewPaymentRepo(tx)
			var prior priorHeldReceipt
			var hasPriorUnknown bool
			errPrior := tx.QueryRow(ctx, `
				SELECT id,
				       COALESCE(provider_order_id, ''),
				       property_id,
				       amount_paise,
				       UPPER(COALESCE(currency, '')),
				       COALESCE(failure_reason, '')
				FROM unmatched_gateway_receipts
				WHERE provider = 'cashfree' AND provider_payment_id = $1 AND status = 'held'
				ORDER BY created_at DESC, id ASC
				LIMIT 1
				FOR UPDATE
			`, cfPaymentID).Scan(
				&prior.id,
				&prior.orderID,
				&prior.propertyID,
				&prior.amountPaise,
				&prior.currency,
				&prior.failureReason,
			)
			if errPrior == nil {
				if reason, ok := evaluatePriorHeldReceipt(prior, orderID, resolvedPropID, amountPaise); !ok {
					outcome = OutcomeQuarantined
					quarantineReason = reason
					if hasEvtID {
						if err := txPayRepo.UpdateWebhookEventStatus(ctx, evtID, "unmatched", &quarantineReason); err != nil {
							return fmt.Errorf("update webhook event status for prior receipt quarantine: %w", err)
						}
					}
					return nil
				}
				hasPriorUnknown = true
			} else if !errors.Is(errPrior, pgx.ErrNoRows) {
				return fmt.Errorf("check prior unmatched receipt currency: %w", errPrior)
			}

			// Drop down to property-scoped pgapp_app in the SAME transaction while keeping
			// both the advisory lock and the FOR UPDATE row lock held until COMMIT.
			propGUC := resolvedPropID.String()
			if _, err := tx.Exec(ctx, `SELECT set_config('role', 'pgapp_app', true), set_config('app.current_user_id', '', true), set_config('app.current_property_id', $1, true), set_config('app.current_tenant_id', '', true), set_config('app.current_role', '', true)`, propGUC); err != nil {
				return fmt.Errorf("drop settlement tx to pgapp_app: %w", err)
			}
			var activeRole string
			if err := tx.QueryRow(ctx, `SELECT current_user`).Scan(&activeRole); err != nil {
				return fmt.Errorf("verify settlement tx role: %w", err)
			}
			if activeRole != "pgapp_app" {
				return fmt.Errorf("unexpected settlement tx role %q, want pgapp_app", activeRole)
			}

			if err := func() error {
				txDueRepo := postgres.NewDueRepo(tx)
				txIntentRepo := postgres.NewPaymentIntentRepo(tx)

				// Step 1: In-transaction deduplication on natural key (PAYMENT_SETTLED, cfPaymentID)
				firstSeen, err := txPayRepo.RecordProcessedEvent(ctx, "cashfree", "PAYMENT_SETTLED", cfPaymentID, "")
				if err != nil {
					return err
				}
				if !firstSeen {
					outcome = OutcomeAlreadyProcessed
					return nil // already processed by either webhook, verify, or poller
				}

				// Step 2: Dues snapshot from payment_intent_dues
				snapshot, err := txIntentRepo.GetDuesSnapshot(ctx, intent.ID)
				if err != nil {
					return fmt.Errorf("get dues snapshot: %w", err)
				}
				if len(snapshot) == 0 {
					snapshot = []domain.PaymentIntentDue{{DueID: intent.DueID, AmountPaise: int64(intent.AmountPaise)}}
				}

				// Step 3: Resolve first due to determine tenantID and propertyID
				due0, err := txDueRepo.GetByID(ctx, snapshot[0].DueID)
				if err != nil {
					return err
				}
				if hasPriorUnknown && (prior.propertyID == nil || *prior.propertyID != due0.PropertyID) {
					return &priorReceiptQuarantineError{reason: "prior_receipt_property_mismatch"}
				}
				tenantID := due0.TenantID
				ctx = requestscope.WithPropertyID(ctx, due0.PropertyID)
				if _, err := tx.Exec(ctx, "SELECT set_config('app.current_property_id', $1, true)", due0.PropertyID.String()); err != nil {
					return fmt.Errorf("set settlement property scope: %w", err)
				}

				// Step 4: Acquire locks strictly top-down: tenants -> dues -> payment_intents
				var dummy uuid.UUID
				if err := tx.QueryRow(ctx, `SELECT id FROM tenants WHERE id=$1 FOR UPDATE`, tenantID).Scan(&dummy); err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}

				allClosed := true
				lockedDues := make(map[uuid.UUID]*domain.Due)
				for _, item := range snapshot {
					d, err := txDueRepo.GetByIDForUpdate(ctx, item.DueID)
					if err != nil {
						return err
					}
					if d.PropertyID != due0.PropertyID || d.TenantID != tenantID {
						return fmt.Errorf("snapshot due %s belongs to different property/tenant than primary due %s", d.ID, due0.ID)
					}
					lockedDues[d.ID] = d
					if (d.Status == domain.DueStatusPending || d.Status == domain.DueStatusPartial) && d.Amount > 0 {
						allClosed = false
					}
				}

				var lockedIntent domain.PaymentIntent
				err = tx.QueryRow(ctx, `SELECT id, status FROM payment_intents WHERE id=$1 FOR UPDATE`, intent.ID).Scan(&lockedIntent.ID, &lockedIntent.Status)
				if err != nil {
					return fmt.Errorf("lock payment intent %s: %w", intent.ID, err)
				}
				if lockedIntent.Status == domain.IntentPaid {
					// If this exact payment was already recorded, return idempotently.
					var existingCount int
					if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE cf_payment_id = $1`, cfPaymentID).Scan(&existingCount); err == nil && existingCount > 0 {
						outcome = OutcomeAlreadyProcessed
						return nil
					}
					// Otherwise, this is a distinct additional successful capture for an already-paid order/intent.
					// Route it to the unapplied branch instead of silently dropping it or double-allocating dues.
					allClosed = true
				}

				at := time.Now().UTC()

				if allClosed || lockedIntent.Status == domain.IntentSuperseded {
					// UNAPPLIED / RACE LOSER BRANCH. A capture from a superseded order
					// must never be allocated to live dues, even when those dues remain open.
					var existingCount int
					if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE cf_payment_id = $1`, cfPaymentID).Scan(&existingCount); err == nil && existingCount > 0 {
						outcome = OutcomeAlreadyProcessed
						return nil
					}

					failureReason := "due_already_settled"
					if lockedIntent.Status == domain.IntentPaid {
						failureReason = "duplicate_payment"
					} else if lockedIntent.Status == "superseded" {
						failureReason = "session_superseded"
					}
					if !hasPriorUnknown {
						if err := txPayRepo.RecordUnmatchedReceipt(ctx, orderID, cfPaymentID, &intent.ID, amountPaise, failureReason, rawPayload); err != nil {
							return err
						}
					}

					note := "unapplied duplicate: dues already closed, pending owner refund or manual allocation"
					if lockedIntent.Status == domain.IntentPaid {
						note = "unapplied duplicate capture: order was already paid, held for owner review/refund"
					} else if lockedIntent.Status == domain.IntentSuperseded {
						note = "late capture from a superseded Cashfree order: held for owner review, credit or refund"
					}
					providerPaymentAt, _ := ProviderPaymentAtFromContext(ctx)
					propIDCopy := due0.PropertyID
					p := &domain.Payment{
						PropertyID:        &propIDCopy,
						DueID:             gatewayPaymentDueID(snapshot),
						TenantID:          tenantID,
						UPITxnID:          nil,
						BankReference:     nonEmptyStrPtr(bankRef),
						CFPaymentID:       &cfPaymentID,
						Amount:            amountPaise,
						MatchedBy:         domain.MatchedByCashfree,
						Provider:          "cashfree",
						MatchedAt:         at,
						ProviderPaymentAt: providerPaymentAt,
						IsUnapplied:       true,
						RawNote:           &note,
						SkipOutboxEnqueue: true,
					}
					if err := txPayRepo.Create(ctx, p); err != nil {
						if isDup, constraint := classifyCreateCollision(err); isDup {
							return &settlementCollisionError{constraintName: constraint, err: err}
						}
						return err
					}
					if hasPriorUnknown {
						// P-5: Keep receipt 'held' on closed/superseded orders so owner can resolve via credit or refund,
						// while recording verified INR currency, accurate failure_reason, and linked payment_id.
						tag, err := tx.Exec(ctx, `
							UPDATE unmatched_gateway_receipts
							SET currency = 'INR',
							    failure_reason = $2,
							    payment_id = $3,
							    updated_at = NOW()
							WHERE id = $1
							  AND status = 'held'
							  AND UPPER(BTRIM(currency)) = 'UNKNOWN'
							  AND BTRIM(failure_reason) = 'currency_missing'
							  AND provider_order_id = $4
							  AND amount_paise = $5
							  AND property_id = $6`,
							prior.id, failureReason, p.ID, orderID, amountPaise, due0.PropertyID)
						if err != nil {
							return fmt.Errorf("update unknown-currency held receipt for unapplied capture: %w", err)
						}
						if tag.RowsAffected() != 1 {
							return fmt.Errorf("update unknown-currency held receipt affected %d rows, want 1", tag.RowsAffected())
						}
					} else if err := txPayRepo.LinkUnmatchedReceiptPaymentByProvider(ctx, orderID, cfPaymentID, p.ID); err != nil {
						return err
					}

					if err := txIntentRepo.MarkPaid(ctx, intent.ID, cfPaymentID); err != nil {
						return err
					}
					if s.financeEnabled && s.ledgerOutboxRepo != nil {
						payload, err := json.Marshal(domain.PaymentMirrorPayload{
							PropertyID:  due0.PropertyID,
							PaymentID:   p.ID,
							IsUnapplied: true,
							MatchedAt:   p.MatchedAt,
							MatchedBy:   p.MatchedBy,
							AmountPaise: int64(p.Amount),
						})
						if err != nil {
							return err
						}
						outboxEvt := &domain.LedgerOutboxEvent{
							EventType:      "payment_mirror",
							PropertyID:     due0.PropertyID,
							SourceID:       p.ID,
							Payload:        payload,
							IdempotencyKey: fmt.Sprintf("payment_mirror:%s", p.ID.String()),
							MaxAttempts:    5,
						}
						if err := s.ledgerOutboxRepo.InsertLedgerOutboxEventTx(ctx, tx, outboxEvt); err != nil {
							return err
						}
					}
					return nil
				}

				// APPLIED TO OPEN DUES BRANCH
				var existingCount int
				if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE cf_payment_id = $1`, cfPaymentID).Scan(&existingCount); err == nil && existingCount > 0 {
					outcome = OutcomeAlreadyProcessed
					return nil
				}

				providerPaymentAt, _ := ProviderPaymentAtFromContext(ctx)
				propIDCopy := due0.PropertyID
				p := &domain.Payment{
					PropertyID:        &propIDCopy,
					DueID:             gatewayPaymentDueID(snapshot),
					TenantID:          tenantID,
					UPITxnID:          nil,
					BankReference:     nonEmptyStrPtr(bankRef),
					CFPaymentID:       &cfPaymentID,
					Amount:            amountPaise,
					MatchedBy:         domain.MatchedByCashfree,
					Provider:          "cashfree",
					MatchedAt:         at,
					ProviderPaymentAt: providerPaymentAt,
					IsUnapplied:       false,
					SkipOutboxEnqueue: true,
				}
				if err := txPayRepo.Create(ctx, p); err != nil {
					if isDup, constraint := classifyCreateCollision(err); isDup {
						return &settlementCollisionError{constraintName: constraint, err: err}
					}
					return err
				}

				remainingPaise := amountPaise
				type allocItem struct {
					AmountPaise int64
					DueKind     domain.DueKind
				}
				var allocations []allocItem
				for _, item := range snapshot {
					if remainingPaise <= 0 {
						break
					}
					targetDue := lockedDues[item.DueID]
					allocPaise := computeDueAllocationPaise(targetDue, remainingPaise)
					if allocPaise <= 0 {
						continue
					}
					if err := txPayRepo.CreateAllocation(ctx, p.ID, targetDue.ID, allocPaise); err != nil {
						return err
					}
					allocations = append(allocations, allocItem{
						AmountPaise: allocPaise,
						DueKind:     targetDue.Kind,
					})
					credit := targetDue.ApplyPayment(allocPaise, at)
					if err := txDueRepo.Update(ctx, targetDue); err != nil {
						return err
					}
					if targetDue.Status == domain.DueStatusPaid {
						if _, err := tx.Exec(ctx, `UPDATE payment_tokens SET used=TRUE WHERE due_id=$1 AND used=FALSE`, targetDue.ID); err != nil {
							return err
						}
					}
					if credit > 0 {
						if _, err := tx.Exec(ctx, `UPDATE tenants SET credit_balance_paise = credit_balance_paise + $2 WHERE id=$1`, tenantID, credit); err != nil {
							return err
						}
					}
					remainingPaise -= allocPaise
				}
				unappliedPaise := remainingPaise
				if unappliedPaise > 0 {
					if _, err := tx.Exec(ctx, `UPDATE tenants SET credit_balance_paise = credit_balance_paise + $2 WHERE id=$1`, tenantID, unappliedPaise); err != nil {
						return err
					}
				}

				if err := txIntentRepo.MarkPaid(ctx, intent.ID, cfPaymentID); err != nil {
					return err
				}
				if s.financeEnabled && s.ledgerOutboxRepo != nil {
					allocPayloads := make([]domain.PaymentAllocationItemPayload, 0, len(allocations))
					for _, a := range allocations {
						allocPayloads = append(allocPayloads, domain.PaymentAllocationItemPayload{
							AmountPaise: a.AmountPaise,
							DueKind:     string(a.DueKind),
						})
					}
					mirrorPayload, err := buildSettledPaymentMirrorPayload(
						due0.PropertyID, p.ID, int64(p.Amount), p.MatchedBy, p.MatchedAt, due0.Kind, allocPayloads, unappliedPaise,
					)
					if err != nil {
						return err
					}
					payload, err := json.Marshal(mirrorPayload)
					if err != nil {
						return err
					}
					outboxEvt := &domain.LedgerOutboxEvent{
						EventType:      "payment_mirror",
						PropertyID:     due0.PropertyID,
						SourceID:       p.ID,
						Payload:        payload,
						IdempotencyKey: fmt.Sprintf("payment_mirror:%s", p.ID.String()),
						MaxAttempts:    5,
					}
					if err := s.ledgerOutboxRepo.InsertLedgerOutboxEventTx(ctx, tx, outboxEvt); err != nil {
						return err
					}
				}
				if hasPriorUnknown {
					// P-5: Resolve atomically with verified INR currency, resolved_at, resolution_action,
					// and linked payment_id only after full settlement and conservation checks succeed.
					tag, err := tx.Exec(ctx, `
						UPDATE unmatched_gateway_receipts
						SET status = 'resolved',
						    currency = 'INR',
						    resolved_at = NOW(),
						    resolved_by = NULL,
						    resolution_action = $2,
						    resolution_notes = $3,
						    payment_id = $4,
						    updated_at = NOW()
						WHERE id = $1
						  AND status = 'held'
						  AND UPPER(BTRIM(currency)) = 'UNKNOWN'
						  AND BTRIM(failure_reason) = 'currency_missing'
						  AND provider_order_id = $5
						  AND amount_paise = $6
						  AND property_id = $7`,
						prior.id,
						domain.ReceiptActionSettledAfterCurrencyVerified,
						"auto-settled after authoritative INR currency verification",
						p.ID,
						orderID,
						amountPaise,
						due0.PropertyID,
					)
					if err != nil {
						return fmt.Errorf("resolve unknown-currency unmatched receipt after settlement: %w", err)
					}
					if tag.RowsAffected() != 1 {
						return fmt.Errorf("resolve unknown-currency unmatched receipt affected %d rows, want 1", tag.RowsAffected())
					}
				}
				outcome = OutcomeSettled
				return nil
			}(); err != nil {
				return err
			}
			if hasEvtID {
				statusToSet := "processed"
				var reasonPtr *string
				if outcome == OutcomeQuarantined {
					statusToSet = "unmatched"
					if quarantineReason != "" {
						r := quarantineReason
						reasonPtr = &r
					}
				}
				if err := txPayRepo.UpdateWebhookEventStatus(ctx, evtID, statusToSet, reasonPtr); err != nil {
					return fmt.Errorf("update webhook event status: %w", err)
				}
			}
			return nil
		})
		if txErr == nil {
			return outcome, nil
		}
		var qErr *priorReceiptQuarantineError
		if errors.As(txErr, &qErr) {
			if hasEvtID {
				r := qErr.reason
				if uErr := postgres.NewPaymentRepo(s.pool).UpdateWebhookEventStatus(ctx, evtID, "unmatched", &r); uErr != nil {
					return "", fmt.Errorf("update webhook event status after prior receipt quarantine: %w", uErr)
				}
			}
			return OutcomeQuarantined, nil
		}
		var coll *settlementCollisionError
		if errors.As(txErr, &coll) {
			return s.handlePostRollbackCollision(ctx, coll, orderID, cfPaymentID, intent, amountPaise, rawPayload, evtID, hasEvtID)
		}
		return "", txErr
	}

	// Fallback path for unit tests without a database pool
	if s.gatewayPaymentRepo != nil && cfPaymentID != "" {
		firstSeen, err := s.gatewayPaymentRepo.RecordProcessedEvent(ctx, "cashfree", "PAYMENT_SETTLED", cfPaymentID, "")
		if err != nil {
			return "", err
		}
		if !firstSeen {
			return OutcomeAlreadyProcessed, nil
		}
	}
	if cfPaymentID != "" && s.intentStore != nil {
		if existing, err := s.intentStore.GetByCFPaymentID(ctx, cfPaymentID); err == nil && existing != nil && existing.Status == domain.IntentPaid {
			return OutcomeAlreadyProcessed, nil
		}
	}
	if intent.Status == domain.IntentSuperseded {
		if s.gatewayPaymentRepo == nil {
			return "", errors.New("superseded Cashfree capture requires unmatched-receipt persistence")
		}
		if err := s.gatewayPaymentRepo.RecordUnmatchedReceipt(ctx, orderID, cfPaymentID, &intent.ID, amountPaise, "session_superseded", rawPayload); err != nil {
			return "", err
		}
		return OutcomeQuarantined, nil
	}
	if s.payments != nil {
		var duesToSettle []domain.PaymentIntentDue
		if s.intentStore != nil {
			duesToSettle, _ = s.intentStore.GetDuesSnapshot(ctx, intent.ID)
		}
		if len(duesToSettle) == 0 {
			duesToSettle = []domain.PaymentIntentDue{{DueID: intent.DueID, AmountPaise: amountPaise}}
		}
		var settledCount int
		for _, item := range duesToSettle {
			itemTxn := strings.TrimSpace(bankRef)
			if itemTxn != "" && len(duesToSettle) > 1 {
				itemTxn = fmt.Sprintf("%s:due:%s", itemTxn, item.DueID)
			}
			dedupKey := ""
			if cfPaymentID != "" {
				if len(duesToSettle) > 1 {
					dedupKey = fmt.Sprintf("cashfree:pg:%s:due:%s", cfPaymentID, item.DueID)
				} else {
					dedupKey = fmt.Sprintf("cashfree:pg:%s", cfPaymentID)
				}
			}
			var err error
			if dedupKey != "" {
				_, err = s.payments.GatewaySettle(ctx, item.DueID, item.AmountPaise, itemTxn, dedupKey)
			} else {
				_, err = s.payments.GatewaySettle(ctx, item.DueID, item.AmountPaise, itemTxn)
			}
			if err != nil {
				if errors.Is(err, ErrDuplicateTxn) {
					settledCount++
					continue
				}
				if errors.Is(err, ErrDueNotOpen) || errors.Is(err, ErrEmptyTxnID) {
					continue
				}
				return "", err
			}
			settledCount++
		}
		if settledCount == 0 {
			return OutcomeAlreadyProcessed, nil
		}
	}
	if cfPaymentID != "" && s.intentStore != nil {
		_ = s.intentStore.MarkPaid(ctx, intent.ID, cfPaymentID)
	}
	return OutcomeSettled, nil
}

type existingPaymentIdentity struct {
	amount          int64
	tenantID        uuid.UUID
	propertyID      uuid.UUID
	intentID        uuid.UUID
	providerOrderID string
}

func verifyExistingPaymentIdentity(
	existing existingPaymentIdentity,
	orderID string,
	intent *domain.PaymentIntent,
	expectedTenantID uuid.UUID,
	amountPaise int64,
) bool {
	if existing.amount != amountPaise {
		return false
	}
	if strings.TrimSpace(orderID) == "" || existing.providerOrderID != orderID {
		return false
	}
	if intent != nil {
		if intent.ID != uuid.Nil && existing.intentID != intent.ID {
			return false
		}
		if intent.PropertyID != uuid.Nil && existing.propertyID != intent.PropertyID {
			return false
		}
	}
	if expectedTenantID != uuid.Nil && existing.tenantID != expectedTenantID {
		return false
	}
	return true
}

// handlePostRollbackCollision runs after a 23505 aborted the settlement transaction and WithinTx
// rolled it back. It never issues SQL on the aborted transaction.
func (s *OrderSettlementService) handlePostRollbackCollision(
	ctx context.Context,
	coll *settlementCollisionError,
	orderID string,
	cfPaymentID string,
	intent *domain.PaymentIntent,
	amountPaise int64,
	rawPayload []byte,
	evtID uuid.UUID,
	hasEvtID bool,
) (SettlementOutcome, error) {
	rawPayload = ensureSettlementRawPayload(rawPayload, orderID, cfPaymentID, amountPaise, "INR")
	var intentIDPtr *uuid.UUID
	if intent != nil && intent.ID != uuid.Nil {
		intentIDPtr = &intent.ID
	}

	if coll.constraintName == canonicalCashfreePaymentConstraint && s.pool != nil {
		var existing existingPaymentIdentity
		err := s.pool.QueryRow(ctx, `
			SELECT p.amount,
			       p.tenant_id,
			       COALESCE(p.property_id, d.property_id, '00000000-0000-0000-0000-000000000000'::uuid),
			       COALESCE(pi.id, '00000000-0000-0000-0000-000000000000'::uuid),
			       COALESCE(pi.provider_order_id, '')
			FROM payments p
			LEFT JOIN dues d ON d.id = p.due_id
			LEFT JOIN payment_intents pi ON pi.cf_payment_id = p.cf_payment_id
			WHERE p.cf_payment_id = $1
			ORDER BY pi.created_at DESC NULLS LAST
			LIMIT 1`, cfPaymentID).Scan(
			&existing.amount,
			&existing.tenantID,
			&existing.propertyID,
			&existing.intentID,
			&existing.providerOrderID,
		)
		if err == nil {
			var expectedTenantID uuid.UUID
			if intent != nil && intent.DueID != uuid.Nil {
				_ = s.pool.QueryRow(ctx, `SELECT tenant_id FROM dues WHERE id = $1`, intent.DueID).Scan(&expectedTenantID)
			}
			if verifyExistingPaymentIdentity(existing, orderID, intent, expectedTenantID, amountPaise) {
				if hasEvtID {
					if uErr := postgres.NewPaymentRepo(s.pool).UpdateWebhookEventStatus(ctx, evtID, "processed", nil); uErr != nil {
						return "", fmt.Errorf("update webhook event status after idempotent duplicate: %w", uErr)
					}
				}
				return OutcomeAlreadyProcessed, nil
			}
			// Identity mismatch on same cf_payment_id: fall through to quarantine as unmatched receipt.
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("verify existing cf_payment_id %s after collision: %w", cfPaymentID, err)
		}
	}

	// F-P1-14: Route post-rollback collision quarantine through runQuarantineTx
	// (with cf_unmatched advisory lock, RLS downgrade, and webhook_events.status='unmatched').
	// Canonical cf_payment_id collisions with identity mismatch are terminally quarantined
	// (OutcomeQuarantined, nil); non-canonical 23505 collisions preserve the retryable error.
	if s.pool != nil {
		suppressIfExactSettled := coll.constraintName != canonicalCashfreePaymentConstraint
		outcome, qErr := s.runQuarantineTx(ctx, orderID, cfPaymentID, intent, amountPaise, "INR", "duplicate_payment", rawPayload, suppressIfExactSettled)
		if qErr != nil {
			return "", fmt.Errorf("quarantine unmatched receipt after collision (%s): %w", coll.constraintName, qErr)
		}
		if coll.constraintName == canonicalCashfreePaymentConstraint {
			return outcome, nil
		}
		return outcome, coll
	}
	if s.gatewayPaymentRepo == nil {
		return "", fmt.Errorf("unmatched receipt persistence unavailable after collision (%s): %w", coll.constraintName, coll)
	}
	if recErr := s.gatewayPaymentRepo.RecordUnmatchedReceipt(ctx, orderID, cfPaymentID, intentIDPtr, amountPaise, "duplicate_payment", rawPayload); recErr != nil {
		return "", fmt.Errorf("record unmatched receipt after collision (%s): %w", coll.constraintName, recErr)
	}
	if coll.constraintName == canonicalCashfreePaymentConstraint {
		return OutcomeQuarantined, nil
	}
	return "", coll
}

// gatewayPaymentDueID returns snapshot[0].DueID for single-due settlements (preserving
// legacy single-due payment linkage) and uuid.Nil (SQL NULL) for multi-due settlements
// so PaymentRepo.Create and trg_payments_auto_allocate never auto-allocate the full
// payment amount to snapshot[0].
func gatewayPaymentDueID(snapshot []domain.PaymentIntentDue) uuid.UUID {
	if len(snapshot) == 1 {
		return snapshot[0].DueID
	}
	return uuid.Nil
}

// computeDueAllocationPaise returns the positive amount (in paise) to allocate to
// targetDue from remainingPaise, or 0 if the due is closed/ineligible or has <= 0 remaining.
func computeDueAllocationPaise(targetDue *domain.Due, remainingPaise int64) int64 {
	if targetDue == nil || remainingPaise <= 0 {
		return 0
	}
	if targetDue.Status != domain.DueStatusPending && targetDue.Status != domain.DueStatusPartial {
		return 0
	}
	if targetDue.Amount <= 0 {
		return 0
	}
	allocPaise := int64(targetDue.Amount)
	if allocPaise > remainingPaise {
		allocPaise = remainingPaise
	}
	return allocPaise
}

// buildSettledPaymentMirrorPayload builds a balanced PaymentMirrorPayload where
// sum(allocations) + unappliedPaise == amountPaise. Only falls back to due0 when both
// allocations and unappliedPaise are empty/zero.
func buildSettledPaymentMirrorPayload(
	propertyID, paymentID uuid.UUID,
	amountPaise int64,
	matchedBy domain.MatchedBy,
	matchedAt time.Time,
	due0Kind domain.DueKind,
	allocPayloads []domain.PaymentAllocationItemPayload,
	unappliedPaise int64,
) (domain.PaymentMirrorPayload, error) {
	if amountPaise <= 0 {
		return domain.PaymentMirrorPayload{}, fmt.Errorf("payment mirror amount must be positive, got %d", amountPaise)
	}
	if unappliedPaise < 0 {
		return domain.PaymentMirrorPayload{}, fmt.Errorf("payment mirror unappliedPaise must be non-negative, got %d", unappliedPaise)
	}
	outAllocs := make([]domain.PaymentAllocationItemPayload, 0, len(allocPayloads))
	var allocSum int64
	for _, a := range allocPayloads {
		if a.AmountPaise <= 0 {
			return domain.PaymentMirrorPayload{}, fmt.Errorf("payment mirror allocation must be positive, got %d", a.AmountPaise)
		}
		allocSum += a.AmountPaise
		outAllocs = append(outAllocs, a)
	}
	if len(outAllocs) == 0 && unappliedPaise == 0 {
		outAllocs = append(outAllocs, domain.PaymentAllocationItemPayload{
			AmountPaise: amountPaise,
			DueKind:     string(due0Kind),
		})
		allocSum = amountPaise
	}
	if allocSum+unappliedPaise != amountPaise {
		return domain.PaymentMirrorPayload{}, fmt.Errorf("payment mirror conservation violated: allocations(%d) + unapplied(%d) != amount(%d)", allocSum, unappliedPaise, amountPaise)
	}
	return domain.PaymentMirrorPayload{
		PropertyID:     propertyID,
		PaymentID:      paymentID,
		Allocations:    outAllocs,
		UnappliedPaise: unappliedPaise,
		IsUnapplied:    false,
		MatchedAt:      matchedAt,
		MatchedBy:      matchedBy,
		AmountPaise:    amountPaise,
	}, nil
}
