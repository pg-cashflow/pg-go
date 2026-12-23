package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// PlatformRefundRepo implements cross-property listing and strictly property-scoped
// recovery mutations for dead-lettered cashfree_refund_dispatch payment commands.
type PlatformRefundRepo struct {
	pool *pgxpool.Pool
}

// NewPlatformRefundRepo creates a new PlatformRefundRepo.
func NewPlatformRefundRepo(pool *pgxpool.Pool) *PlatformRefundRepo {
	return &PlatformRefundRepo{pool: pool}
}

const paymentCommandSelectCols = `
	id, command_type, property_id, source_id, payload, idempotency_key,
	status, attempt_count, max_attempts, last_error, locked_until, next_retry_at,
	created_at, processed_at, failed_at, fence_token,
	requeue_count, last_requeued_at, last_requeued_by, last_requeue_reason,
	last_reconciled_at, last_reconciled_by, last_reconcile_outcome, last_provider_status`

func scanPaymentCommandRow(row pgx.Row) (*domain.PaymentCommand, error) {
	var cmd domain.PaymentCommand
	err := row.Scan(
		&cmd.ID, &cmd.CommandType, &cmd.PropertyID, &cmd.SourceID, &cmd.Payload, &cmd.IdempotencyKey,
		&cmd.Status, &cmd.AttemptCount, &cmd.MaxAttempts, &cmd.LastError, &cmd.LockedUntil, &cmd.NextRetryAt,
		&cmd.CreatedAt, &cmd.ProcessedAt, &cmd.FailedAt, &cmd.FenceToken,
		&cmd.RequeueCount, &cmd.LastRequeuedAt, &cmd.LastRequeuedBy, &cmd.LastRequeueReason,
		&cmd.LastReconciledAt, &cmd.LastReconciledBy, &cmd.LastReconcileOutcome, &cmd.LastProviderStatus,
	)
	if err != nil {
		return nil, err
	}
	return &cmd, nil
}

func setPlatformOpsCommandScopeTx(ctx context.Context, tx pgx.Tx) error {
	return applyAndVerifyTxRole(ctx, tx, txRoleScope{role: DBRolePlatformOps}, "platform_refund_ops")
}

func setStrictPropertyScopeTx(ctx context.Context, tx pgx.Tx, propertyID uuid.UUID) error {
	if propertyID == uuid.Nil {
		return errors.New("platform refund repo: property_id must not be nil")
	}
	return applyAndVerifyTxRole(ctx, tx, txRoleScope{
		role:       DBRoleApp,
		propertyID: propertyID.String(),
	}, "platform_refund_property")
}

// WithinRefundRecoveryTx runs a single atomic PostgreSQL transaction across explicit,
// verified role-scoped phases on one physical connection and commit boundary:
//  1. lockCmdFn runs as pgapp_platform_ops to lock/validate payment_commands and return authoritative propertyID.
//  2. refundFn runs as pgapp_app strictly scoped to propertyID to validate/update gateway_refunds.
//  3. updateCmdFn runs as pgapp_platform_ops to perform the fenced UPDATE on payment_commands.
//  4. auditFn runs as pgapp_app strictly scoped to propertyID to insert the immutable recovery audit row.
//
// All five transaction-local GUCs are reset and current_user is verified at every transition.
// Any error in any phase rolls back the entire transaction.
func WithinRefundRecoveryTx(
	ctx context.Context,
	pool *pgxpool.Pool,
	lockCmdFn func(tx pgx.Tx) (uuid.UUID, error),
	refundFn func(tx pgx.Tx) error,
	updateCmdFn func(tx pgx.Tx) error,
	auditFn func(tx pgx.Tx) error,
) error {
	if pool == nil {
		return errors.New("platform refund repo: database pool is not configured")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("platform refund repo: begin recovery tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			rbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = tx.Rollback(rbCtx)
		}
	}()

	if err := setPlatformOpsCommandScopeTx(ctx, tx); err != nil {
		return err
	}
	propID, err := lockCmdFn(tx)
	if err != nil {
		return err
	}
	if propID == uuid.Nil {
		return errors.New("platform refund repo: authoritative property_id from locked command must not be nil")
	}

	if err := setStrictPropertyScopeTx(ctx, tx, propID); err != nil {
		return err
	}
	if err := refundFn(tx); err != nil {
		return err
	}

	if err := setPlatformOpsCommandScopeTx(ctx, tx); err != nil {
		return err
	}
	if err := updateCmdFn(tx); err != nil {
		return err
	}

	if err := setStrictPropertyScopeTx(ctx, tx, propID); err != nil {
		return err
	}
	if err := auditFn(tx); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("platform refund repo: commit recovery tx: %w", err)
	}
	committed = true
	return nil
}

func extractRefundIDsFromCommand(cmd *domain.PaymentCommand) (refundID uuid.UUID, paymentID uuid.UUID) {
	refundID = cmd.SourceID
	if len(cmd.Payload) > 0 {
		var p domain.RefundDispatchPayload
		if err := json.Unmarshal(cmd.Payload, &p); err == nil {
			if p.RefundID != uuid.Nil {
				refundID = p.RefundID
			}
			if p.PaymentID != uuid.Nil {
				paymentID = p.PaymentID
			}
		}
	}
	return refundID, paymentID
}

func extractOrderIDFromRawPayload(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var payloadMap struct {
		OrderID string `json:"order_id"`
	}
	if err := json.Unmarshal(raw, &payloadMap); err == nil {
		return strings.TrimSpace(payloadMap.OrderID)
	}
	return ""
}

func buildDeadLetterItem(cmd *domain.PaymentCommand, rf *domain.GatewayRefund, orderID string) domain.PlatformRefundDeadLetterItem {
	refundID, paymentID := extractRefundIDsFromCommand(cmd)
	item := domain.PlatformRefundDeadLetterItem{
		CommandID:            cmd.ID,
		CommandType:          cmd.CommandType,
		CommandStatus:        cmd.Status,
		PropertyID:           cmd.PropertyID,
		RefundID:             refundID,
		PaymentID:            paymentID,
		OrderID:              orderID,
		XIdempotencyKey:      domain.CashfreeRefundIdempotencyKey(refundID),
		LastError:            cmd.LastError,
		AttemptCount:         cmd.AttemptCount,
		MaxAttempts:          cmd.MaxAttempts,
		FenceToken:           cmd.FenceToken,
		RequeueCount:         cmd.RequeueCount,
		LastRequeuedAt:       cmd.LastRequeuedAt,
		LastReconciledAt:     cmd.LastReconciledAt,
		LastReconcileOutcome: cmd.LastReconcileOutcome,
		LastProviderStatus:   cmd.LastProviderStatus,
		CreatedAt:            cmd.CreatedAt,
		DeadLetteredAt:       cmd.FailedAt,
	}
	if rf != nil {
		item.RefundID = rf.ID
		item.PaymentID = rf.PaymentID
		item.CFRefundID = rf.CFRefundID
		item.RefundReference = rf.RefundReference
		item.XIdempotencyKey = domain.CashfreeRefundIdempotencyKey(rf.ID)
		item.AmountPaise = rf.AmountPaise
		item.RefundStatus = rf.Status
		item.RefundReason = rf.Reason
	}
	return item
}

// ListRefundDeadLetters lists cashfree_refund_dispatch payment commands using restricted
// platform_ops RLS on payment_commands, then enriches linked refund/order metadata
// strictly under each command's property_id RLS scope.
func (r *PlatformRefundRepo) ListRefundDeadLetters(ctx context.Context, filter domain.PlatformRefundDeadLetterFilter) ([]domain.PlatformRefundDeadLetterItem, int, error) {
	if r == nil || r.pool == nil {
		return nil, 0, errors.New("platform refund repo: database pool is not configured")
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	status := strings.TrimSpace(strings.ToLower(filter.Status))
	if status == "" {
		status = string(domain.PaymentCommandStatusDeadLetter)
	}

	var (
		cmds  []*domain.PaymentCommand
		total int
	)

	err := WithinPlatformOpsTx(ctx, r.pool, func(tx pgx.Tx) error {
		where := []string{"command_type = $1"}
		args := []any{domain.PaymentCommandRefundDispatch}
		argIdx := 2

		if status != "all" {
			where = append(where, fmt.Sprintf("status = $%d", argIdx))
			args = append(args, status)
			argIdx++
		}
		if filter.PropertyID != nil && *filter.PropertyID != uuid.Nil {
			where = append(where, fmt.Sprintf("property_id = $%d", argIdx))
			args = append(args, *filter.PropertyID)
			argIdx++
		}
		whereClause := strings.Join(where, " AND ")

		countSQL := "SELECT COUNT(*) FROM payment_commands WHERE " + whereClause
		if err := tx.QueryRow(ctx, countSQL, args...).Scan(&total); err != nil {
			return fmt.Errorf("platform refund repo: count dead letters: %w", err)
		}

		listSQL := fmt.Sprintf(`
			SELECT %s
			FROM payment_commands
			WHERE %s
			ORDER BY failed_at DESC NULLS LAST, id DESC
			LIMIT $%d OFFSET $%d`,
			paymentCommandSelectCols, whereClause, argIdx, argIdx+1,
		)
		listArgs := append(append([]any{}, args...), limit, offset)
		rows, err := tx.Query(ctx, listSQL, listArgs...)
		if err != nil {
			return fmt.Errorf("platform refund repo: list dead letters: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			cmd, scanErr := scanPaymentCommandRow(rows)
			if scanErr != nil {
				return fmt.Errorf("platform refund repo: scan dead letter: %w", scanErr)
			}
			cmds = append(cmds, cmd)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, 0, err
	}

	if len(cmds) == 0 {
		return []domain.PlatformRefundDeadLetterItem{}, total, nil
	}

	// Step 2: Enrich linked gateway_refunds + order_id strictly under each property_id scope.
	byProp := make(map[uuid.UUID][]*domain.PaymentCommand)
	propOrder := make([]uuid.UUID, 0)
	for _, cmd := range cmds {
		if _, exists := byProp[cmd.PropertyID]; !exists {
			propOrder = append(propOrder, cmd.PropertyID)
		}
		byProp[cmd.PropertyID] = append(byProp[cmd.PropertyID], cmd)
	}

	refundByID := make(map[uuid.UUID]*domain.GatewayRefund, len(cmds))
	orderByRefundID := make(map[uuid.UUID]string, len(cmds))

	for _, propID := range propOrder {
		propCmds := byProp[propID]
		refundIDs := make([]uuid.UUID, 0, len(propCmds))
		for _, c := range propCmds {
			rID, _ := extractRefundIDsFromCommand(c)
			if rID != uuid.Nil {
				refundIDs = append(refundIDs, rID)
			}
		}
		if len(refundIDs) == 0 {
			continue
		}

		if err := WithinPropertyTx(ctx, r.pool, propID, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `
				SELECT `+refundCols+`
				FROM gateway_refunds
				WHERE property_id = $1 AND id = ANY($2)`,
				propID, refundIDs,
			)
			if err != nil {
				return fmt.Errorf("platform refund repo: load property refunds: %w", err)
			}
			var loaded []*domain.GatewayRefund
			for rows.Next() {
				rf, scanErr := scanRefund(rows)
				if scanErr != nil {
					rows.Close()
					return fmt.Errorf("platform refund repo: scan property refund: %w", scanErr)
				}
				loaded = append(loaded, rf)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}

			payRepo := NewPaymentRepo(tx)
			for _, rf := range loaded {
				refundByID[rf.ID] = rf
				ordID := extractOrderIDFromRawPayload(rf.RawPayload)
				if ordID == "" {
					if resolved, oErr := payRepo.GetPaymentOrderID(ctx, rf.PaymentID); oErr == nil {
						ordID = resolved
					}
				}
				orderByRefundID[rf.ID] = ordID
			}
			return nil
		}); err != nil {
			return nil, 0, err
		}
	}

	items := make([]domain.PlatformRefundDeadLetterItem, 0, len(cmds))
	for _, cmd := range cmds {
		rID, _ := extractRefundIDsFromCommand(cmd)
		items = append(items, buildDeadLetterItem(cmd, refundByID[rID], orderByRefundID[rID]))
	}
	return items, total, nil
}

// GetRefundDeadLetter loads a single cashfree_refund_dispatch command, its linked
// gateway_refunds + payment context (under strict property RLS), and immutable audit history.
func (r *PlatformRefundRepo) GetRefundDeadLetter(ctx context.Context, commandID int64) (*domain.PlatformRefundDeadLetterDetail, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("platform refund repo: database pool is not configured")
	}

	var cmd *domain.PaymentCommand
	err := WithinPlatformOpsTx(ctx, r.pool, func(tx pgx.Tx) error {
		var loadErr error
		cmd, loadErr = scanPaymentCommandRow(tx.QueryRow(ctx, `
			SELECT `+paymentCommandSelectCols+`
			FROM payment_commands
			WHERE id = $1 AND command_type = $2`,
			commandID, domain.PaymentCommandRefundDispatch,
		))
		if loadErr != nil {
			if errors.Is(loadErr, pgx.ErrNoRows) {
				return domain.ErrPaymentCommandNotFound
			}
			return fmt.Errorf("platform refund repo: load command %d: %w", commandID, loadErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	var detail domain.PlatformRefundDeadLetterDetail
	err = WithinPropertyTx(ctx, r.pool, cmd.PropertyID, func(tx pgx.Tx) error {
		refundID, _ := extractRefundIDsFromCommand(cmd)
		payRepo := NewPaymentRepo(tx)

		var rf *domain.GatewayRefund
		if refundID != uuid.Nil {
			rf, err = payRepo.GetRefundByID(ctx, refundID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("platform refund repo: load refund %s: %w", refundID, err)
			}
			if errors.Is(err, pgx.ErrNoRows) {
				rf = nil
			}
		}

		var payment *domain.Payment
		orderID := ""
		if rf != nil {
			if rf.PropertyID != cmd.PropertyID {
				return fmt.Errorf("platform refund repo: refund %s property mismatch", rf.ID)
			}
			orderID = extractOrderIDFromRawPayload(rf.RawPayload)
			if p, pErr := payRepo.GetByID(ctx, rf.PaymentID); pErr == nil {
				payment = p
			} else if !errors.Is(pErr, pgx.ErrNoRows) {
				return fmt.Errorf("platform refund repo: load payment %s: %w", rf.PaymentID, pErr)
			}
			if orderID == "" {
				if resolved, oErr := payRepo.GetPaymentOrderID(ctx, rf.PaymentID); oErr == nil {
					orderID = resolved
				}
			}
		}

		auditHistory, err := r.listAuditHistoryTx(ctx, tx, cmd.ID, cmd.PropertyID)
		if err != nil {
			return err
		}

		detail = domain.PlatformRefundDeadLetterDetail{
			Item:         buildDeadLetterItem(cmd, rf, orderID),
			Refund:       rf,
			Payment:      payment,
			AuditHistory: auditHistory,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &detail, nil
}

// LoadRefundRecoveryContext fetches the dead-letter command and property-scoped refund/payment
// metadata without holding a row lock across outbound Cashfree API calls.
func (r *PlatformRefundRepo) LoadRefundRecoveryContext(ctx context.Context, commandID int64) (*domain.PlatformRefundRecoveryContext, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("platform refund repo: database pool is not configured")
	}

	var cmd *domain.PaymentCommand
	err := WithinPlatformOpsTx(ctx, r.pool, func(tx pgx.Tx) error {
		var loadErr error
		cmd, loadErr = scanPaymentCommandRow(tx.QueryRow(ctx, `
			SELECT `+paymentCommandSelectCols+`
			FROM payment_commands
			WHERE id = $1 AND command_type = $2`,
			commandID, domain.PaymentCommandRefundDispatch,
		))
		if loadErr != nil {
			if errors.Is(loadErr, pgx.ErrNoRows) {
				return domain.ErrPaymentCommandNotFound
			}
			return fmt.Errorf("platform refund repo: load command %d: %w", commandID, loadErr)
		}
		if cmd.Status != domain.PaymentCommandStatusDeadLetter {
			return domain.ErrPaymentCommandNotDeadLetter
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	var out domain.PlatformRefundRecoveryContext
	err = WithinPropertyTx(ctx, r.pool, cmd.PropertyID, func(tx pgx.Tx) error {
		refundID, _ := extractRefundIDsFromCommand(cmd)
		payRepo := NewPaymentRepo(tx)
		rf, err := payRepo.GetRefundByID(ctx, refundID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("platform refund repo: linked refund %s not found: %w", refundID, domain.ErrNotFound)
			}
			return fmt.Errorf("platform refund repo: load refund %s: %w", refundID, err)
		}
		if rf.PropertyID != cmd.PropertyID {
			return fmt.Errorf("platform refund repo: refund %s property mismatch", rf.ID)
		}

		var payment *domain.Payment
		if p, pErr := payRepo.GetByID(ctx, rf.PaymentID); pErr == nil {
			payment = p
		} else if !errors.Is(pErr, pgx.ErrNoRows) {
			return fmt.Errorf("platform refund repo: load payment %s: %w", rf.PaymentID, pErr)
		}

		orderID := extractOrderIDFromRawPayload(rf.RawPayload)
		if orderID == "" {
			if resolved, oErr := payRepo.GetPaymentOrderID(ctx, rf.PaymentID); oErr == nil {
				orderID = resolved
			}
		}

		out = domain.PlatformRefundRecoveryContext{
			Command: cmd,
			Refund:  rf,
			Payment: payment,
			OrderID: orderID,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ApplyRefundReconcile atomically locks the dead-letter command, transitions linked
// financial state under strict property RLS (if target status differs), increments fence_token,
// updates command status/metadata, and appends an immutable audit row.
func (r *PlatformRefundRepo) ApplyRefundReconcile(ctx context.Context, params domain.ApplyRefundReconcileParams) (*domain.PlatformRefundRecoveryResult, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("platform refund repo: database pool is not configured")
	}

	var (
		cmd              *domain.PaymentCommand
		rf               *domain.GatewayRefund
		prevCmdStatus    string
		prevRefundStatus string
		prevFence        int64
		newCmdStatus     domain.PaymentCommandStatus
		orderID          string
		result           domain.PlatformRefundRecoveryResult
	)
	err := WithinRefundRecoveryTx(
		ctx,
		r.pool,
		func(tx pgx.Tx) (uuid.UUID, error) {
			var lockErr error
			cmd, lockErr = scanPaymentCommandRow(tx.QueryRow(ctx, `
				SELECT `+paymentCommandSelectCols+`
				FROM payment_commands
				WHERE id = $1 AND command_type = $2
				FOR UPDATE`,
				params.CommandID, domain.PaymentCommandRefundDispatch,
			))
			if lockErr != nil {
				if errors.Is(lockErr, pgx.ErrNoRows) {
					return uuid.Nil, domain.ErrPaymentCommandNotFound
				}
				return uuid.Nil, fmt.Errorf("platform refund repo: lock command %d: %w", params.CommandID, lockErr)
			}
			if cmd.Status != domain.PaymentCommandStatusDeadLetter {
				return uuid.Nil, domain.ErrPaymentCommandNotDeadLetter
			}
			if params.ExpectedFenceToken != nil && cmd.FenceToken != *params.ExpectedFenceToken {
				return uuid.Nil, domain.ErrPlatformRefundFenceMismatch
			}
			prevCmdStatus = string(cmd.Status)
			prevFence = cmd.FenceToken
			return cmd.PropertyID, nil
		},
		func(tx pgx.Tx) error {
			refundID, _ := extractRefundIDsFromCommand(cmd)
			payRepo := NewPaymentRepo(tx)
			var rfErr error
			rf, rfErr = payRepo.GetRefundByID(ctx, refundID)
			if rfErr != nil {
				return fmt.Errorf("platform refund repo: load refund %s for reconcile: %w", refundID, rfErr)
			}
			if rf.PropertyID != cmd.PropertyID {
				return fmt.Errorf("platform refund repo: refund %s property mismatch", rf.ID)
			}
			prevRefundStatus = rf.Status

			needRefundTransition := params.TargetRefundStatus != "" && params.TargetRefundStatus != rf.Status
			if params.ProviderCFRefundID != nil && strings.TrimSpace(*params.ProviderCFRefundID) != "" {
				cfID := strings.TrimSpace(*params.ProviderCFRefundID)
				if rf.CFRefundID == nil || strings.TrimSpace(*rf.CFRefundID) == "" {
					rf.CFRefundID = &cfID
					rf.ProviderRefundID = &cfID
					if params.TargetRefundStatus != "" {
						needRefundTransition = true
					}
				}
			}

			if needRefundTransition {
				if err := payRepo.ReconcileRefundTransition(ctx, rf, params.TargetRefundStatus); err != nil {
					return fmt.Errorf("platform refund repo: reconcile refund transition: %w", err)
				}
			}
			orderID = extractOrderIDFromRawPayload(rf.RawPayload)
			if orderID == "" {
				if resolved, oErr := payRepo.GetPaymentOrderID(ctx, rf.PaymentID); oErr == nil {
					orderID = resolved
				}
			}
			return nil
		},
		func(tx pgx.Tx) error {
			var (
				newFence         int64
				processedAt      *time.Time
				lastReconciledAt *time.Time
				updErr           error
			)
			if params.CompleteCommand {
				newCmdStatus = domain.PaymentCommandStatusCompleted
				updErr = tx.QueryRow(ctx, `
					UPDATE payment_commands
					SET status = 'completed',
					    processed_at = NOW(),
					    locked_until = NULL,
					    fence_token = fence_token + 1,
					    last_reconciled_at = NOW(),
					    last_reconciled_by = $2,
					    last_reconcile_outcome = $3,
					    last_provider_status = $4
					WHERE id = $1
					  AND command_type = $5
					  AND status = 'dead_letter'
					  AND fence_token = $6
					RETURNING fence_token, processed_at, last_reconciled_at`,
					cmd.ID, params.ActorID, params.Outcome, params.ProviderStatus,
					domain.PaymentCommandRefundDispatch, prevFence,
				).Scan(&newFence, &processedAt, &lastReconciledAt)
			} else {
				newCmdStatus = domain.PaymentCommandStatusDeadLetter
				updErr = tx.QueryRow(ctx, `
					UPDATE payment_commands
					SET fence_token = fence_token + 1,
					    last_reconciled_at = NOW(),
					    last_reconciled_by = $2,
					    last_reconcile_outcome = $3,
					    last_provider_status = $4
					WHERE id = $1
					  AND command_type = $5
					  AND status = 'dead_letter'
					  AND fence_token = $6
					RETURNING fence_token, last_reconciled_at`,
					cmd.ID, params.ActorID, params.Outcome, params.ProviderStatus,
					domain.PaymentCommandRefundDispatch, prevFence,
				).Scan(&newFence, &lastReconciledAt)
			}
			if updErr != nil {
				if errors.Is(updErr, pgx.ErrNoRows) {
					return domain.ErrPlatformRefundFenceMismatch
				}
				return fmt.Errorf("platform refund repo: update reconciled command %d: %w", cmd.ID, updErr)
			}

			cmd.Status = newCmdStatus
			cmd.FenceToken = newFence
			cmd.ProcessedAt = processedAt
			cmd.LastReconciledAt = lastReconciledAt
			cmd.LastReconciledBy = &params.ActorID
			outcomeCopy := params.Outcome
			cmd.LastReconcileOutcome = &outcomeCopy
			cmd.LastProviderStatus = params.ProviderStatus
			return nil
		},
		func(tx pgx.Tx) error {
			xIdemKey := params.XIdempotencyKey
			if xIdemKey == "" {
				xIdemKey = domain.CashfreeRefundIdempotencyKey(rf.ID)
			}
			auditEntry, err := r.insertAuditEntryTx(ctx, tx, &domain.PlatformRefundRecoveryAuditEntry{
				CommandID:             cmd.ID,
				PropertyID:            cmd.PropertyID,
				RefundID:              rf.ID,
				ActorID:               params.ActorID,
				Action:                "reconcile",
				Outcome:               params.Outcome,
				Reason:                params.Reason,
				PreviousCommandStatus: prevCmdStatus,
				NewCommandStatus:      string(newCmdStatus),
				PreviousRefundStatus:  prevRefundStatus,
				NewRefundStatus:       rf.Status,
				PreviousFenceToken:    prevFence,
				NewFenceToken:         cmd.FenceToken,
				ProviderStatus:        params.ProviderStatus,
				CFRefundID:            rf.CFRefundID,
				RefundReference:       rf.RefundReference,
				XIdempotencyKey:       &xIdemKey,
				EvidencePayload:       params.EvidencePayload,
			})
			if err != nil {
				return err
			}
			result = domain.PlatformRefundRecoveryResult{
				Inconclusive: params.Outcome == "inconclusive_404",
				Outcome:      params.Outcome,
				Item:         buildDeadLetterItem(cmd, rf, orderID),
				AuditEntry:   auditEntry,
			}
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// ApplyRefundRequeue atomically locks the dead-letter command, verifies local
// refund invariants under strict property RLS, transitions dead_letter -> pending,
// extends max_attempts, increments fence_token, sets last_requeued_at, and records audit.
func (r *PlatformRefundRepo) ApplyRefundRequeue(ctx context.Context, params domain.ApplyRefundRequeueParams) (*domain.PlatformRefundRecoveryResult, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("platform refund repo: database pool is not configured")
	}

	extraAttempts := params.ExtraAttempts
	if extraAttempts <= 0 {
		extraAttempts = 5
	}

	var (
		cmd           *domain.PaymentCommand
		rf            *domain.GatewayRefund
		prevCmdStatus string
		prevFence     int64
		orderID       string
		result        domain.PlatformRefundRecoveryResult
	)
	err := WithinRefundRecoveryTx(
		ctx,
		r.pool,
		func(tx pgx.Tx) (uuid.UUID, error) {
			var lockErr error
			cmd, lockErr = scanPaymentCommandRow(tx.QueryRow(ctx, `
				SELECT `+paymentCommandSelectCols+`
				FROM payment_commands
				WHERE id = $1 AND command_type = $2
				FOR UPDATE`,
				params.CommandID, domain.PaymentCommandRefundDispatch,
			))
			if lockErr != nil {
				if errors.Is(lockErr, pgx.ErrNoRows) {
					return uuid.Nil, domain.ErrPaymentCommandNotFound
				}
				return uuid.Nil, fmt.Errorf("platform refund repo: lock command %d for requeue: %w", params.CommandID, lockErr)
			}
			if cmd.Status != domain.PaymentCommandStatusDeadLetter {
				return uuid.Nil, domain.ErrPaymentCommandNotDeadLetter
			}
			if params.ExpectedFenceToken != nil && cmd.FenceToken != *params.ExpectedFenceToken {
				return uuid.Nil, domain.ErrPlatformRefundFenceMismatch
			}
			prevCmdStatus = string(cmd.Status)
			prevFence = cmd.FenceToken
			return cmd.PropertyID, nil
		},
		func(tx pgx.Tx) error {
			refundID, _ := extractRefundIDsFromCommand(cmd)
			payRepo := NewPaymentRepo(tx)
			var rfErr error
			rf, rfErr = payRepo.GetRefundByID(ctx, refundID)
			if rfErr != nil {
				return fmt.Errorf("platform refund repo: load refund %s for requeue: %w", refundID, rfErr)
			}
			if rf.PropertyID != cmd.PropertyID {
				return fmt.Errorf("platform refund repo: refund %s property mismatch", rf.ID)
			}

			if domain.NormalizeRefundStatus(rf.Status) != domain.RefundStatusInitiated ||
				(rf.CFRefundID != nil && strings.TrimSpace(*rf.CFRefundID) != "") ||
				(rf.ProviderRefundID != nil && strings.TrimSpace(*rf.ProviderRefundID) != "") {
				return domain.ErrPlatformRefundInvalidStateForRequeue
			}
			orderID = extractOrderIDFromRawPayload(rf.RawPayload)
			if orderID == "" {
				if resolved, oErr := payRepo.GetPaymentOrderID(ctx, rf.PaymentID); oErr == nil {
					orderID = resolved
				}
			}
			return nil
		},
		func(tx pgx.Tx) error {
			var (
				newFence       int64
				newMaxAttempts int
				newRequeueCnt  int
				lastRequeuedAt *time.Time
			)
			updErr := tx.QueryRow(ctx, `
				UPDATE payment_commands
				SET status = 'pending',
				    next_retry_at = NOW(),
				    locked_until = NULL,
				    failed_at = NULL,
				    last_error = NULL,
				    max_attempts = GREATEST(max_attempts, attempt_count + $2),
				    fence_token = fence_token + 1,
				    requeue_count = requeue_count + 1,
				    last_requeued_at = NOW(),
				    last_requeued_by = $3,
				    last_requeue_reason = $4
				WHERE id = $1
				  AND command_type = $5
				  AND status = 'dead_letter'
				  AND fence_token = $6
				  AND requeue_count = 0
				RETURNING fence_token, max_attempts, requeue_count, last_requeued_at`,
				cmd.ID, extraAttempts, params.ActorID, params.Reason,
				domain.PaymentCommandRefundDispatch, prevFence,
			).Scan(&newFence, &newMaxAttempts, &newRequeueCnt, &lastRequeuedAt)
			if updErr != nil {
				if errors.Is(updErr, pgx.ErrNoRows) {
					return domain.ErrPlatformRefundFenceMismatch
				}
				return fmt.Errorf("platform refund repo: update requeued command %d: %w", cmd.ID, updErr)
			}

			cmd.Status = domain.PaymentCommandStatusPending
			cmd.FenceToken = newFence
			cmd.MaxAttempts = newMaxAttempts
			cmd.RequeueCount = newRequeueCnt
			cmd.LastRequeuedAt = lastRequeuedAt
			cmd.LastRequeuedBy = &params.ActorID
			reasonCopy := params.Reason
			cmd.LastRequeueReason = &reasonCopy
			cmd.FailedAt = nil
			cmd.LastError = nil
			return nil
		},
		func(tx pgx.Tx) error {
			xIdemKey := params.XIdempotencyKey
			if xIdemKey == "" {
				xIdemKey = domain.CashfreeRefundIdempotencyKey(rf.ID)
			}
			var provStatusPtr *string
			if params.ProviderStatus != "" {
				ps := params.ProviderStatus
				provStatusPtr = &ps
			}

			auditEntry, err := r.insertAuditEntryTx(ctx, tx, &domain.PlatformRefundRecoveryAuditEntry{
				CommandID:             cmd.ID,
				PropertyID:            cmd.PropertyID,
				RefundID:              rf.ID,
				ActorID:               params.ActorID,
				Action:                "requeue",
				Outcome:               "requeued",
				Reason:                params.Reason,
				PreviousCommandStatus: prevCmdStatus,
				NewCommandStatus:      string(domain.PaymentCommandStatusPending),
				PreviousRefundStatus:  rf.Status,
				NewRefundStatus:       rf.Status,
				PreviousFenceToken:    prevFence,
				NewFenceToken:         cmd.FenceToken,
				ProviderStatus:        provStatusPtr,
				CFRefundID:            rf.CFRefundID,
				RefundReference:       rf.RefundReference,
				XIdempotencyKey:       &xIdemKey,
				EvidencePayload:       params.EvidencePayload,
			})
			if err != nil {
				return err
			}
			result = domain.PlatformRefundRecoveryResult{
				Inconclusive: false,
				Outcome:      "requeued",
				Item:         buildDeadLetterItem(cmd, rf, orderID),
				AuditEntry:   auditEntry,
			}
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// RecordRejectedRecoveryAudit appends an immutable 'rejected' audit entry without mutating command/refund status.
func (r *PlatformRefundRepo) RecordRejectedRecoveryAudit(ctx context.Context, params domain.RecordRejectedAuditParams) (*domain.PlatformRefundRecoveryAuditEntry, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("platform refund repo: database pool is not configured")
	}

	var entry *domain.PlatformRefundRecoveryAuditEntry
	err := WithinPropertyTx(ctx, r.pool, params.PropertyID, func(tx pgx.Tx) error {
		xIdemKey := params.XIdempotencyKey
		if xIdemKey == "" && params.RefundID != uuid.Nil {
			xIdemKey = domain.CashfreeRefundIdempotencyKey(params.RefundID)
		}
		var xIdemPtr *string
		if xIdemKey != "" {
			xIdemPtr = &xIdemKey
		}
		inserted, err := r.insertAuditEntryTx(ctx, tx, &domain.PlatformRefundRecoveryAuditEntry{
			CommandID:             params.CommandID,
			PropertyID:            params.PropertyID,
			RefundID:              params.RefundID,
			ActorID:               params.ActorID,
			Action:                params.Action,
			Outcome:               "rejected",
			Reason:                params.Reason,
			PreviousCommandStatus: params.CommandStatus,
			NewCommandStatus:      params.CommandStatus,
			PreviousRefundStatus:  params.RefundStatus,
			NewRefundStatus:       params.RefundStatus,
			PreviousFenceToken:    params.FenceToken,
			NewFenceToken:         params.FenceToken,
			ProviderStatus:        params.ProviderStatus,
			CFRefundID:            params.CFRefundID,
			RefundReference:       params.RefundReference,
			XIdempotencyKey:       xIdemPtr,
			EvidencePayload:       params.EvidencePayload,
		})
		if err != nil {
			return err
		}
		entry = inserted
		return nil
	})
	if err != nil {
		return nil, err
	}
	return entry, nil
}

func (r *PlatformRefundRepo) insertAuditEntryTx(ctx context.Context, tx pgx.Tx, entry *domain.PlatformRefundRecoveryAuditEntry) (*domain.PlatformRefundRecoveryAuditEntry, error) {
	ev := entry.EvidencePayload
	if len(ev) == 0 {
		ev = json.RawMessage("{}")
	}
	err := tx.QueryRow(ctx, `
		INSERT INTO platform_refund_recovery_audit (
			command_id, property_id, refund_id, actor_id, action, outcome, reason,
			previous_command_status, new_command_status,
			previous_refund_status, new_refund_status,
			previous_fence_token, new_fence_token,
			provider_status, cf_refund_id, refund_reference, x_idempotency_key, evidence_payload
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			$8, $9, $10, $11, $12, $13,
			$14, $15, $16, $17, $18
		)
		RETURNING id, created_at`,
		entry.CommandID, entry.PropertyID, entry.RefundID, entry.ActorID, entry.Action, entry.Outcome, entry.Reason,
		entry.PreviousCommandStatus, entry.NewCommandStatus,
		entry.PreviousRefundStatus, entry.NewRefundStatus,
		entry.PreviousFenceToken, entry.NewFenceToken,
		entry.ProviderStatus, entry.CFRefundID, entry.RefundReference, entry.XIdempotencyKey, ev,
	).Scan(&entry.ID, &entry.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("platform refund repo: insert recovery audit: %w", err)
	}
	entry.EvidencePayload = ev
	return entry, nil
}

func (r *PlatformRefundRepo) listAuditHistoryTx(ctx context.Context, tx pgx.Tx, commandID int64, propertyID uuid.UUID) ([]domain.PlatformRefundRecoveryAuditEntry, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, command_id, property_id, refund_id, actor_id, action, outcome, reason,
		       previous_command_status, new_command_status,
		       previous_refund_status, new_refund_status,
		       previous_fence_token, new_fence_token,
		       provider_status, cf_refund_id, refund_reference, x_idempotency_key, evidence_payload, created_at
		FROM platform_refund_recovery_audit
		WHERE command_id = $1 AND property_id = $2
		ORDER BY created_at DESC, id DESC`,
		commandID, propertyID,
	)
	if err != nil {
		return nil, fmt.Errorf("platform refund repo: list audit history: %w", err)
	}
	defer rows.Close()

	entries := []domain.PlatformRefundRecoveryAuditEntry{}
	for rows.Next() {
		var e domain.PlatformRefundRecoveryAuditEntry
		if err := rows.Scan(
			&e.ID, &e.CommandID, &e.PropertyID, &e.RefundID, &e.ActorID, &e.Action, &e.Outcome, &e.Reason,
			&e.PreviousCommandStatus, &e.NewCommandStatus,
			&e.PreviousRefundStatus, &e.NewRefundStatus,
			&e.PreviousFenceToken, &e.NewFenceToken,
			&e.ProviderStatus, &e.CFRefundID, &e.RefundReference, &e.XIdempotencyKey, &e.EvidencePayload, &e.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("platform refund repo: scan audit entry: %w", err)
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}
