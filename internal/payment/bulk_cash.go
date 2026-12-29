package payment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/events"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

const (
	MaxBulkMarkPaidDues = 50
	BulkPreviewTTL      = 10 * time.Minute
)

// Dedicated domain/service sentinel errors for Bulk Mark-Paid (zero apierr coupling).
var (
	ErrBulkInvalidDueCount       = errors.New("payment: bulk mark-paid requires between 1 and 50 due_ids")
	ErrBulkInvalidDueID          = errors.New("payment: bulk mark-paid contains malformed due_id")
	ErrBulkDuplicateDue          = errors.New("payment: bulk mark-paid contains duplicate due_id")
	ErrBulkInvalidDueSelection   = errors.New("payment: one or more selected dues are unavailable")
	ErrBulkBatchNotFound         = errors.New("payment: bulk mark-paid batch not found")
	ErrBulkBatchForbidden        = errors.New("payment: bulk mark-paid batch actor mismatch")
	ErrBulkStalePreview          = errors.New("payment: bulk mark-paid preview is stale")
	ErrBulkGatewayIntentInFlight = errors.New("payment: bulk mark-paid blocked by active gateway payment intent or quarantine")
	ErrBulkIdempotencyConflict   = errors.New("payment: bulk mark-paid idempotency key reused with different payload")
	ErrBulkBatchAlreadyConfirmed = errors.New("payment: bulk mark-paid batch already confirmed")
	ErrBulkPreviewExpired        = errors.New("payment: bulk mark-paid preview expired")
)

// BulkOTPProvider abstracts the step-up OTP operations needed by BulkCashService.
type BulkOTPProvider interface {
	RequestStepUpOTPWithChannel(ctx context.Context, phone, purpose string, batchID *uuid.UUID) (channel string, message string, err error)
	VerifyStepUpOTPSpecific(ctx context.Context, phone, otp, purpose string, batchID *uuid.UUID) error
}

// BulkCashConfig configures BulkCashService dependencies.
type BulkCashConfig struct {
	Pool       *pgxpool.Pool
	BulkRepo   *postgres.BulkMarkPaidRepo
	DueRepo    *postgres.DueRepo
	TenantRepo *postgres.TenantRepo
	PayRepo    *postgres.PaymentRepo
	EventRepo  *postgres.EventRepo
	OutboxRepo *postgres.OutboxRepo
	OTP        BulkOTPProvider
	Now        func() time.Time
}

// BulkCashService implements the hardened Preview -> StepUp -> Confirm workflow
// for atomic multi-due cash settlement (ADR-038).
type BulkCashService struct {
	pool       *pgxpool.Pool
	bulkRepo   *postgres.BulkMarkPaidRepo
	dueRepo    *postgres.DueRepo
	tenantRepo *postgres.TenantRepo
	payRepo    *postgres.PaymentRepo
	eventRepo  *postgres.EventRepo
	outboxRepo *postgres.OutboxRepo
	otp        BulkOTPProvider
	now        func() time.Time
	onSettle   func(ctx context.Context, p *domain.Payment, due *domain.Due)

	// test-only hook invoked inside Confirm tx right before MarkConfirmed; nil in production.
	beforeMarkConfirmedHook func(tx pgx.Tx) error
}

func NewBulkCashService(cfg BulkCashConfig) *BulkCashService {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &BulkCashService{
		pool:       cfg.Pool,
		bulkRepo:   cfg.BulkRepo,
		dueRepo:    cfg.DueRepo,
		tenantRepo: cfg.TenantRepo,
		payRepo:    cfg.PayRepo,
		eventRepo:  cfg.EventRepo,
		outboxRepo: cfg.OutboxRepo,
		otp:        cfg.OTP,
		now:        nowFn,
	}
}

// SetSettlementHook registers the post-commit fast-path ledger mirroring callback.
// The callback MUST be idempotent; durable ledger_outbox_events remains the recovery source of truth.
func (s *BulkCashService) SetSettlementHook(fn func(ctx context.Context, p *domain.Payment, due *domain.Due)) {
	s.onSettle = fn
}

type BulkPreviewRequest struct {
	PropertyID  uuid.UUID
	ActorUserID uuid.UUID
	DueIDs      []string
}

type BulkSkippedDue struct {
	DueID  uuid.UUID `json:"due_id"`
	Reason string    `json:"reason"`
}

type BulkPreviewResult struct {
	BatchRef           string                          `json:"batch_ref,omitempty"`
	PayloadHash        string                          `json:"payload_hash,omitempty"`
	ExpiresAt          *time.Time                      `json:"expires_at,omitempty"`
	EligibleCount      int                             `json:"eligible_count"`
	ExpectedTotalPaise int64                           `json:"expected_total_paise"`
	EligibleDues       []domain.BulkMarkPaidSnapshotItem `json:"eligible_dues"`
	SkippedDues        []BulkSkippedDue                `json:"skipped_dues"`
}

type BulkStepUpRequest struct {
	PropertyID  uuid.UUID
	ActorUserID uuid.UUID
	ActorPhone  string
	BatchRef    string
	PayloadHash string
}

type BulkStepUpResult struct {
	BatchRef  string    `json:"batch_ref"`
	Channel   string    `json:"channel"`
	ExpiresAt time.Time `json:"expires_at"`
}

type BulkConfirmRequest struct {
	PropertyID     uuid.UUID
	ActorUserID    uuid.UUID
	ActorPhone     string
	BatchRef       string
	OTP            string
	Note           string
	IdempotencyKey string
}

type BulkConfirmResult struct {
	BatchRef          string      `json:"batch_ref"`
	SettledCount      int         `json:"settled_count"`
	TotalSettledPaise int64       `json:"total_settled_paise"`
	PaymentIDs        []uuid.UUID `json:"payment_ids"`
	ConfirmedAt       time.Time   `json:"confirmed_at"`
}

// parseAndValidateBulkDueIDs enforces pre-DB validation (count 1..50, valid UUIDs,
// and zero exact or case-variant duplicates) before any PostgreSQL round-trip.
func parseAndValidateBulkDueIDs(rawIDs []string) ([]uuid.UUID, error) {
	if len(rawIDs) == 0 || len(rawIDs) > MaxBulkMarkPaidDues {
		return nil, ErrBulkInvalidDueCount
	}
	parsed := make([]uuid.UUID, 0, len(rawIDs))
	seen := make(map[uuid.UUID]struct{}, len(rawIDs))
	for _, raw := range rawIDs {
		id, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil || id == uuid.Nil {
			return nil, ErrBulkInvalidDueID
		}
		if _, dup := seen[id]; dup {
			return nil, ErrBulkDuplicateDue
		}
		seen[id] = struct{}{}
		parsed = append(parsed, id)
	}
	return parsed, nil
}

func computeBulkPayloadHash(propertyID, actorUserID uuid.UUID, items []domain.BulkMarkPaidSnapshotItem, expectedTotalPaise int64) (string, error) {
	sorted := make([]domain.BulkMarkPaidSnapshotItem, len(items))
	copy(sorted, items)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].DueID.String() < sorted[j].DueID.String()
	})
	canonical := struct {
		PropertyID         string                            `json:"property_id"`
		ActorUserID        string                            `json:"actor_user_id"`
		ExpectedTotalPaise int64                             `json:"expected_total_paise"`
		Items              []domain.BulkMarkPaidSnapshotItem `json:"items"`
	}{
		PropertyID:         propertyID.String(),
		ActorUserID:        actorUserID.String(),
		ExpectedTotalPaise: expectedTotalPaise,
		Items:              sorted,
	}
	b, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("marshal canonical bulk payload: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// computeBulkRequestFingerprint hashes ONLY semantic confirmation inputs,
// explicitly excluding raw OTP and Idempotency-Key.
func computeBulkRequestFingerprint(propertyID, actorUserID uuid.UUID, batchRef, note string) string {
	canonical := struct {
		ActorUserID string `json:"actor_user_id"`
		BatchRef    string `json:"batch_ref"`
		Note        string `json:"note"`
		PropertyID  string `json:"property_id"`
	}{
		ActorUserID: actorUserID.String(),
		BatchRef:    strings.TrimSpace(batchRef),
		Note:        strings.TrimSpace(note),
		PropertyID:  propertyID.String(),
	}
	b, _ := json.Marshal(canonical)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Preview validates the due selection, checks Cashfree/quarantine fencing,
// computes the canonical SHA-256 payload_hash, and persists an immutable previewed
// batch snapshot (10m TTL) when eligible_count > 0. Never sends OTPs.
func (s *BulkCashService) Preview(ctx context.Context, req BulkPreviewRequest) (*BulkPreviewResult, error) {
	if req.PropertyID == uuid.Nil || req.ActorUserID == uuid.Nil {
		return nil, ErrPropertyMismatch
	}
	parsedIDs, err := parseAndValidateBulkDueIDs(req.DueIDs)
	if err != nil {
		return nil, err
	}
	if s.pool == nil || s.bulkRepo == nil || s.dueRepo == nil {
		return nil, errors.New("payment: bulk cash service not configured")
	}

	scopedCtx := requestscope.WithPropertyID(ctx, req.PropertyID)
	var result *BulkPreviewResult

	err = postgres.WithinPropertyTx(scopedCtx, s.pool, req.PropertyID, func(tx pgx.Tx) error {
		txBulk := s.bulkRepo.WithTx(tx)
		txDues := s.dueRepo.WithTx(tx)

		// Load every requested due under property-scoped RLS; any missing or foreign due
		// returns indistinguishable ErrBulkInvalidDueSelection (generic 404).
		dues := make([]*domain.Due, 0, len(parsedIDs))
		for _, id := range parsedIDs {
			d, gErr := txDues.GetByID(scopedCtx, id)
			if gErr != nil {
				if errors.Is(gErr, pgx.ErrNoRows) || errors.Is(gErr, domain.ErrNotFound) {
					return ErrBulkInvalidDueSelection
				}
				return fmt.Errorf("load due %s: %w", id, gErr)
			}
			if d == nil || d.PropertyID != req.PropertyID {
				return ErrBulkInvalidDueSelection
			}
			dues = append(dues, d)
		}

		blocked, bErr := txBulk.FindBlockingDueIDs(scopedCtx, parsedIDs)
		if bErr != nil {
			return fmt.Errorf("check blocking intents/quarantine: %w", bErr)
		}

		eligible := make([]domain.BulkMarkPaidSnapshotItem, 0, len(dues))
		eligibleIDs := make([]uuid.UUID, 0, len(dues))
		skipped := make([]BulkSkippedDue, 0)
		var expectedTotal int64

		for _, d := range dues {
			if reason, isBlocked := blocked[d.ID]; isBlocked {
				skipped = append(skipped, BulkSkippedDue{DueID: d.ID, Reason: reason})
				continue
			}
			if d.Status != domain.DueStatusPending && d.Status != domain.DueStatusPartial {
				skipped = append(skipped, BulkSkippedDue{DueID: d.ID, Reason: "status_" + string(d.Status)})
				continue
			}
			if d.Amount <= 0 {
				skipped = append(skipped, BulkSkippedDue{DueID: d.ID, Reason: "zero_balance"})
				continue
			}
			eligible = append(eligible, domain.BulkMarkPaidSnapshotItem{
				DueID:          d.ID,
				TenantID:       d.TenantID,
				AmountPaise:    d.Amount,
				ExpectedStatus: d.Status,
			})
			eligibleIDs = append(eligibleIDs, d.ID)
			expectedTotal += d.Amount
		}

		res := &BulkPreviewResult{
			EligibleCount:      len(eligible),
			ExpectedTotalPaise: expectedTotal,
			EligibleDues:       eligible,
			SkippedDues:        skipped,
		}
		if len(eligible) == 0 {
			result = res
			return nil
		}

		payloadHash, hErr := computeBulkPayloadHash(req.PropertyID, req.ActorUserID, eligible, expectedTotal)
		if hErr != nil {
			return hErr
		}
		snapJSON, mErr := json.Marshal(eligible)
		if mErr != nil {
			return fmt.Errorf("marshal snapshot items: %w", mErr)
		}

		now := s.now()
		expiresAt := now.Add(BulkPreviewTTL)
		batchRef := "bulk_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		batch := &domain.BulkMarkPaidBatch{
			BatchRef:           batchRef,
			PropertyID:         req.PropertyID,
			ActorUserID:        req.ActorUserID,
			Status:             "previewed",
			DueIDs:             eligibleIDs,
			SnapshotItems:      snapJSON,
			PayloadHash:        payloadHash,
			ExpectedTotalPaise: expectedTotal,
			ExpiresAt:          expiresAt,
		}
		if cErr := txBulk.CreateSnapshot(scopedCtx, batch); cErr != nil {
			return fmt.Errorf("create bulk preview snapshot: %w", cErr)
		}

		res.BatchRef = batchRef
		res.PayloadHash = payloadHash
		res.ExpiresAt = &expiresAt
		result = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// StepUp validates owner, property, batch status, expiry, and explicit payload_hash
// match before issuing a step-up OTP bound to auth.PurposeBulkMarkPaid and batch.ID.
// Does NOT consume the OTP.
func (s *BulkCashService) StepUp(ctx context.Context, req BulkStepUpRequest) (*BulkStepUpResult, error) {
	if req.PropertyID == uuid.Nil || req.ActorUserID == uuid.Nil {
		return nil, ErrPropertyMismatch
	}
	if strings.TrimSpace(req.BatchRef) == "" || strings.TrimSpace(req.PayloadHash) == "" {
		return nil, ErrBulkStalePreview
	}
	if s.pool == nil || s.bulkRepo == nil || s.otp == nil {
		return nil, errors.New("payment: bulk cash service not configured")
	}

	scopedCtx := requestscope.WithPropertyID(ctx, req.PropertyID)
	var batch *domain.BulkMarkPaidBatch
	err := postgres.WithinPropertyTx(scopedCtx, s.pool, req.PropertyID, func(tx pgx.Tx) error {
		b, gErr := s.bulkRepo.WithTx(tx).GetByBatchRef(scopedCtx, strings.TrimSpace(req.BatchRef), req.PropertyID)
		if gErr != nil {
			if errors.Is(gErr, domain.ErrNotFound) {
				return ErrBulkBatchNotFound
			}
			return fmt.Errorf("load bulk batch for step-up: %w", gErr)
		}
		batch = b
		return nil
	})
	if err != nil {
		return nil, err
	}

	if batch.PropertyID != req.PropertyID || batch.ActorUserID != req.ActorUserID {
		return nil, ErrBulkBatchForbidden
	}
	switch batch.Status {
	case "confirmed":
		return nil, ErrBulkBatchAlreadyConfirmed
	case "expired":
		return nil, ErrBulkPreviewExpired
	case "previewed":
		// ok
	default:
		return nil, ErrBulkStalePreview
	}
	now := s.now()
	if !now.Before(batch.ExpiresAt) {
		return nil, ErrBulkPreviewExpired
	}
	if strings.TrimSpace(req.PayloadHash) != batch.PayloadHash {
		return nil, ErrBulkStalePreview
	}

	batchID := batch.ID
	channel, _, otpErr := s.otp.RequestStepUpOTPWithChannel(ctx, req.ActorPhone, auth.PurposeBulkMarkPaid, &batchID)
	if otpErr != nil {
		return nil, fmt.Errorf("request bulk step-up otp: %w", otpErr)
	}
	return &BulkStepUpResult{
		BatchRef:  batch.BatchRef,
		Channel:   channel,
		ExpiresAt: batch.ExpiresAt,
	}, nil
}

// Confirm executes the atomic single-transaction bulk settlement following the exact
// C1 lock hierarchy, pre-OTP idempotency replay/conflict contract, Cashfree/quarantine
// fencing, tx-aware OTP consumption, PaymentRepo.Create, domain events, durable
// outbox_events, MarkConfirmed, and post-commit fireSettle fast path.
func (s *BulkCashService) Confirm(ctx context.Context, req BulkConfirmRequest) (*BulkConfirmResult, error) {
	if req.PropertyID == uuid.Nil || req.ActorUserID == uuid.Nil {
		return nil, ErrPropertyMismatch
	}
	batchRef := strings.TrimSpace(req.BatchRef)
	idemKey := strings.TrimSpace(req.IdempotencyKey)
	if batchRef == "" || idemKey == "" {
		return nil, ErrBulkBatchNotFound
	}
	if s.pool == nil || s.bulkRepo == nil || s.dueRepo == nil || s.payRepo == nil || s.eventRepo == nil || s.outboxRepo == nil || s.otp == nil {
		return nil, errors.New("payment: bulk cash service not configured")
	}

	fingerprint := computeBulkRequestFingerprint(req.PropertyID, req.ActorUserID, batchRef, req.Note)
	scopedCtx := requestscope.WithPropertyID(ctx, req.PropertyID)

	var (
		confirmResult  *BulkConfirmResult
		isReplay       bool
		settledEntries []struct {
			payment *domain.Payment
			due     *domain.Due
		}
	)

	err := postgres.WithinPropertyTx(scopedCtx, s.pool, req.PropertyID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(scopedCtx, `SET LOCAL lock_timeout = '5s'`); err != nil {
			return fmt.Errorf("set lock_timeout: %w", err)
		}

		txCtx := postgres.ContextWithTx(scopedCtx, tx)
		txBulk := s.bulkRepo.WithTx(tx)
		txDues := s.dueRepo.WithTx(tx)
		txPays := s.payRepo.WithTx(tx)
		txPub := events.NewPostgresPublisher(s.eventRepo.WithTx(tx))

		// Level -1: Transaction-scoped advisory lock serializing concurrent retries across replicas.
		if err := txBulk.AcquireIdempotencyLock(txCtx, req.PropertyID, req.ActorUserID, idemKey); err != nil {
			return fmt.Errorf("acquire idempotency advisory lock: %w", err)
		}

		// Level 0a: Pre-OTP idempotency replay / fingerprint conflict check.
		existingByKey, err := txBulk.LockByIdempotencyKeyForUpdate(txCtx, req.PropertyID, req.ActorUserID, idemKey)
		if err != nil {
			return fmt.Errorf("lock by idempotency key: %w", err)
		}
		if existingByKey != nil {
			if existingByKey.RequestFingerprint != nil && *existingByKey.RequestFingerprint == fingerprint {
				var cached BulkConfirmResult
				if uErr := json.Unmarshal(existingByKey.CommittedResponseJSON, &cached); uErr != nil {
					return fmt.Errorf("unmarshal committed bulk response: %w", uErr)
				}
				confirmResult = &cached
				isReplay = true
				return nil
			}
			return ErrBulkIdempotencyConflict
		}

		// Level 0b: Lock batch snapshot by (batch_ref, property_id).
		batch, err := txBulk.LockByBatchRefForUpdate(txCtx, batchRef, req.PropertyID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return ErrBulkBatchNotFound
			}
			return fmt.Errorf("lock batch by ref: %w", err)
		}
		if batch.ActorUserID != req.ActorUserID {
			return ErrBulkBatchForbidden
		}
		switch batch.Status {
		case "confirmed":
			return ErrBulkBatchAlreadyConfirmed
		case "expired":
			return ErrBulkPreviewExpired
		case "previewed":
			// ok
		default:
			return ErrBulkStalePreview
		}
		now := s.now()
		if !now.Before(batch.ExpiresAt) {
			return ErrBulkPreviewExpired
		}

		var snapItems []domain.BulkMarkPaidSnapshotItem
		if err := json.Unmarshal(batch.SnapshotItems, &snapItems); err != nil {
			return fmt.Errorf("unmarshal snapshot items: %w", err)
		}
		if len(snapItems) == 0 {
			return ErrBulkStalePreview
		}
		// Verify immutable snapshot integrity: recomputed canonical payload_hash must match
		// the persisted batch.PayloadHash bound to batch.ID during Preview and StepUp.
		expectedHash, err := computeBulkPayloadHash(batch.PropertyID, batch.ActorUserID, snapItems, batch.ExpectedTotalPaise)
		if err != nil {
			return err
		}
		if expectedHash != batch.PayloadHash {
			return ErrBulkStalePreview
		}

		snapByDue := make(map[uuid.UUID]domain.BulkMarkPaidSnapshotItem, len(snapItems))
		dueIDs := make([]uuid.UUID, 0, len(snapItems))
		tenantSet := make(map[uuid.UUID]struct{}, len(snapItems))
		tenantIDs := make([]uuid.UUID, 0, len(snapItems))
		for _, item := range snapItems {
			if _, dup := snapByDue[item.DueID]; dup {
				return ErrBulkStalePreview
			}
			snapByDue[item.DueID] = item
			dueIDs = append(dueIDs, item.DueID)
			if _, seen := tenantSet[item.TenantID]; !seen {
				tenantSet[item.TenantID] = struct{}{}
				tenantIDs = append(tenantIDs, item.TenantID)
			}
		}

		// Level 1 & Level 2: Lock all participating tenants (id ASC) then dues (due_date ASC, id ASC).
		lockedDues, err := txBulk.LockTenantsAndDues(txCtx, req.PropertyID, tenantIDs, dueIDs)
		if err != nil {
			return fmt.Errorf("lock tenants and dues: %w", err)
		}
		if len(lockedDues) != len(snapItems) {
			return ErrBulkStalePreview
		}

		// Authoritative due-state validation against immutable snapshot (outstanding payable balance).
		for _, d := range lockedDues {
			snap, ok := snapByDue[d.ID]
			if !ok {
				return ErrBulkStalePreview
			}
			if d.PropertyID != req.PropertyID || d.TenantID != snap.TenantID {
				return ErrBulkStalePreview
			}
			if d.Status != domain.DueStatusPending && d.Status != domain.DueStatusPartial {
				return ErrBulkStalePreview
			}
			if d.Amount <= 0 || d.Amount != snap.AmountPaise {
				return ErrBulkStalePreview
			}
		}

		// Level 2.5a & 2.5b: Lock ALL unresolved quarantine rows (created_at ASC, id ASC)
		// and ALL blocking payment_intents (id ASC) across due_id and payment_intent_dues.
		blocked, err := txBulk.FindBlockingDueIDs(txCtx, dueIDs)
		if err != nil {
			return fmt.Errorf("check blocking intents/quarantine: %w", err)
		}
		if len(blocked) > 0 {
			return ErrBulkGatewayIntentInFlight
		}

		// Level 2.6: Transaction-aware OTP verification and consumption.
		// IncrementAttempts persists on r.pool; MarkUsed executes on txCtx's tx.
		batchID := batch.ID
		if err := s.otp.VerifyStepUpOTPSpecific(txCtx, req.ActorPhone, req.OTP, auth.PurposeBulkMarkPaid, &batchID); err != nil {
			return err
		}

		// Level 3: Atomic financial writes, domain events, and durable outbox_events.
		at := s.now()
		var notePtr *string
		if trimmedNote := strings.TrimSpace(req.Note); trimmedNote != "" {
			notePtr = &trimmedNote
		}
		batchRefCopy := batch.BatchRef

		paymentIDs := make([]uuid.UUID, 0, len(lockedDues))
		var totalSettled int64
		settledEntries = make([]struct {
			payment *domain.Payment
			due     *domain.Due
		}, 0, len(lockedDues))

		for _, due := range lockedDues {
			payAmount := due.Amount
			_ = due.ApplyPayment(payAmount, at)
			if err := txDues.Update(txCtx, due); err != nil {
				return fmt.Errorf("update due %s: %w", due.ID, err)
			}

			p := &domain.Payment{
				PropertyID: &due.PropertyID,
				DueID:      due.ID,
				TenantID:   due.TenantID,
				Amount:     payAmount,
				MatchedBy:  domain.MatchedByCash,
				RecordedBy: &req.ActorUserID,
				MatchedAt:  at,
				RawNote:    notePtr,
				BatchRef:   &batchRefCopy,
			}
			if err := txPays.Create(txCtx, p); err != nil {
				return fmt.Errorf("create payment for due %s: %w", due.ID, err)
			}

			cashPayload, _ := json.Marshal(domain.CashPaymentRecordedPayload{
				DueID:       due.ID.String(),
				DueCode:     due.DueCode,
				AmountPaise: payAmount,
				RecordedBy:  req.ActorUserID.String(),
				Note:        strings.TrimSpace(req.Note),
			})
			did := due.ID
			if err := txPub.Publish(txCtx, domain.Event{
				TenantID:   domain.Ptr(due.TenantID),
				PropertyID: due.PropertyID,
				EventType:  domain.EvtCashPaymentRecorded,
				DueID:      &did,
				OccurredAt: at,
				Payload:    cashPayload,
			}); err != nil {
				return fmt.Errorf("publish cash payment event: %w", err)
			}
			if due.Status == domain.DueStatusPaid {
				if err := publishDuePaid(txCtx, txPub, due, at, string(domain.MatchedByCash)); err != nil {
					return fmt.Errorf("publish due paid event: %w", err)
				}
				outboxEvtType := domain.EvtDuePaidOnTime
				if at.After(due.DueDate) {
					outboxEvtType = domain.EvtDuePaidLate
				}
				outboxPayload, _ := json.Marshal(map[string]any{
					"due_id":       due.ID.String(),
					"due_code":     due.DueCode,
					"amount_paise": payAmount,
					"batch_ref":    batch.BatchRef,
					"matched_by":   string(domain.MatchedByCash),
				})
				dedupKey := "bulk_due_paid:" + p.ID.String()
				if err := s.outboxRepo.InsertOutboxEventTx(txCtx, tx, &domain.OutboxEvent{
					EventType:  string(outboxEvtType),
					PropertyID: due.PropertyID,
					TenantID:   domain.Ptr(due.TenantID),
					ActorRole:  "owner",
					Payload:    outboxPayload,
					DedupKey:   &dedupKey,
				}); err != nil {
					return fmt.Errorf("insert notification outbox event: %w", err)
				}
			}

			paymentIDs = append(paymentIDs, p.ID)
			totalSettled += payAmount
			settledEntries = append(settledEntries, struct {
				payment *domain.Payment
				due     *domain.Due
			}{payment: p, due: due})
		}

		if s.beforeMarkConfirmedHook != nil {
			if err := s.beforeMarkConfirmedHook(tx); err != nil {
				return err
			}
		}

		res := &BulkConfirmResult{
			BatchRef:          batch.BatchRef,
			SettledCount:      len(paymentIDs),
			TotalSettledPaise: totalSettled,
			PaymentIDs:        paymentIDs,
			ConfirmedAt:       at,
		}
		committedJSON, err := json.Marshal(res)
		if err != nil {
			return fmt.Errorf("marshal committed bulk response: %w", err)
		}
		if err := txBulk.MarkConfirmed(txCtx, batch.ID, idemKey, fingerprint, len(paymentIDs), totalSettled, committedJSON, at); err != nil {
			if errors.Is(err, postgres.ErrBulkPreviewExpired) {
				return fmt.Errorf("%w: %w", ErrBulkPreviewExpired, err)
			}
			return fmt.Errorf("mark bulk batch confirmed: %w", err)
		}

		confirmResult = res
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Post-commit fast path: invoke idempotent settlement hook only for newly committed batches.
	if !isReplay && s.onSettle != nil {
		postCtx := postgres.DetachedPostCommitContext(scopedCtx)
		for _, entry := range settledEntries {
			s.onSettle(postCtx, entry.payment, entry.due)
		}
	}

	return confirmResult, nil
}
