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
	gatewayPaymentRepo GatewayPaymentRepository
	intentStore        PaymentIntentRepository
	ledgerOutboxRepo   LedgerOutboxInserter
	financeEnabled     bool
	payments           GatewayPaymentSettler
}

// NewOrderSettlementService constructs an OrderSettlementService.
func NewOrderSettlementService(cfg OrderSettlementConfig) *OrderSettlementService {
	return &OrderSettlementService{
		pool:               cfg.Pool,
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
		evtID, hasEvtID := WebhookEventIDFromContext(ctx)
		err := postgres.WithinTx(ctx, s.pool, func(tx pgx.Tx) error {
			txPayRepo := postgres.NewPaymentRepo(tx)
			if err := txPayRepo.RecordUnmatchedReceiptWithCurrency(ctx, orderID, cfPaymentID, intentIDPtr, amountPaise, storeCurr, reason, rawPayload); err != nil {
				return err
			}
			if hasEvtID {
				r := reason
				if err := txPayRepo.UpdateWebhookEventStatus(ctx, evtID, "unmatched", &r); err != nil {
					return fmt.Errorf("update webhook event status for currency quarantine: %w", err)
				}
			}
			return nil
		})
		if err != nil {
			return "", err
		}
		return OutcomeQuarantined, nil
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
			evtID, hasEvtID := WebhookEventIDFromContext(ctx)
			txErr := postgres.WithinTx(ctx, s.pool, func(tx pgx.Tx) error {
				txPayRepo := postgres.NewPaymentRepo(tx)
				if err := txPayRepo.RecordUnmatchedReceipt(ctx, orderID, cfPaymentID, &intent.ID, amountPaise, reason, rawPayload); err != nil {
					return fmt.Errorf("record unmatched receipt for amount mismatch: %w", err)
				}
				if hasEvtID {
					if err := txPayRepo.UpdateWebhookEventStatus(ctx, evtID, "unmatched", &reason); err != nil {
						return fmt.Errorf("update webhook event status for amount mismatch: %w", err)
					}
				}
				return nil
			})
			if txErr != nil {
				return "", txErr
			}
		} else if s.gatewayPaymentRepo != nil {
			if err := s.gatewayPaymentRepo.RecordUnmatchedReceipt(ctx, orderID, cfPaymentID, &intent.ID, amountPaise, reason, rawPayload); err != nil {
				return "", fmt.Errorf("record unmatched receipt for amount mismatch: %w", err)
			}
		}
		return "", fmt.Errorf("settle amount mismatch: expected %d paise, got %d paise", intent.AmountPaise, amountPaise)
	}

	if s.pool != nil && s.gatewayPaymentRepo != nil {
		if intent.PropertyID != uuid.Nil {
			ctx = requestscope.WithPropertyID(ctx, intent.PropertyID)
		}
		evtID, hasEvtID := WebhookEventIDFromContext(ctx)
		outcome := OutcomeSettled
		txErr := postgres.WithinTx(ctx, s.pool, func(tx pgx.Tx) error {
			txPayRepo := postgres.NewPaymentRepo(tx)
			var priorCurr string
			errPrior := tx.QueryRow(ctx, `
				SELECT UPPER(COALESCE(currency, ''))
				FROM unmatched_gateway_receipts
				WHERE provider = 'cashfree' AND provider_payment_id = $1 AND status = 'held'
				ORDER BY created_at DESC LIMIT 1 FOR UPDATE
			`, cfPaymentID).Scan(&priorCurr)
			if errPrior == nil {
				if priorCurr != "" && priorCurr != "UNKNOWN" && priorCurr != "INR" {
					// Previously confirmed non-INR vs later INR: hold for investigation.
					outcome = OutcomeQuarantined
					return nil
				}
				if _, err := tx.Exec(ctx, `
					UPDATE unmatched_gateway_receipts
					SET status = 'resolved', currency = 'INR', updated_at = NOW()
					WHERE provider = 'cashfree' AND provider_payment_id = $1 AND status = 'held' AND currency = 'UNKNOWN'
				`, cfPaymentID); err != nil {
					return fmt.Errorf("resolve unknown-currency unmatched receipt: %w", err)
				}
			} else if !errors.Is(errPrior, pgx.ErrNoRows) {
				return fmt.Errorf("check prior unmatched receipt currency: %w", errPrior)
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
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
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
					if err := txPayRepo.RecordUnmatchedReceipt(ctx, orderID, cfPaymentID, &intent.ID, amountPaise, failureReason, rawPayload); err != nil {
						return err
					}

					note := "unapplied duplicate: dues already closed, pending owner refund or manual allocation"
					if lockedIntent.Status == domain.IntentPaid {
						note = "unapplied duplicate capture: order was already paid, held for owner review/refund"
					} else if lockedIntent.Status == domain.IntentSuperseded {
						note = "late capture from a superseded Cashfree order: held for owner review, credit or refund"
					}
					providerPaymentAt, _ := ProviderPaymentAtFromContext(ctx)
					p := &domain.Payment{
						DueID:             snapshot[0].DueID,
						TenantID:          tenantID,
						UPITxnID:          nil,
						BankReference:     nonEmptyStrPtr(bankRef),
						CFPaymentID:       &cfPaymentID,
						Amount:            amountPaise,
						MatchedBy:         domain.MatchedByCashfree,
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
					if err := txPayRepo.LinkUnmatchedReceiptPaymentByProvider(ctx, orderID, cfPaymentID, p.ID); err != nil {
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

	if s.gatewayPaymentRepo == nil {
		return "", fmt.Errorf("unmatched receipt persistence unavailable after collision (%s): %w", coll.constraintName, coll)
	}
	if recErr := s.gatewayPaymentRepo.RecordUnmatchedReceipt(ctx, orderID, cfPaymentID, intentIDPtr, amountPaise, "duplicate_payment", rawPayload); recErr != nil {
		return "", fmt.Errorf("record unmatched receipt after collision (%s): %w", coll.constraintName, recErr)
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
