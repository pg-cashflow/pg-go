package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

var (
	ErrBankTransactionNotFound          = errors.New("bank transaction record not found")
	ErrBankTransactionInvalidState      = errors.New("bank transaction is in an invalid state for this operation")
	ErrBankTransactionAlreadyClassified = errors.New("bank transaction is already classified")
	ErrBankTransactionConflict          = errors.New("bank transaction already matched to a different due")
)

type BankTransactionRepo struct {
	db   DBTX
	pool *pgxpool.Pool
}

func NewBankTransactionRepo(db DBTX) *BankTransactionRepo {
	r := &BankTransactionRepo{db: db}
	if p, ok := db.(*pgxpool.Pool); ok {
		r.pool = p
	}
	return r
}

func (r *BankTransactionRepo) WithPool(pool *pgxpool.Pool) *BankTransactionRepo {
	r.pool = pool
	return r
}

func (r *BankTransactionRepo) WithTx(tx pgx.Tx) *BankTransactionRepo {
	return &BankTransactionRepo{db: tx, pool: r.pool}
}

// InsertTransaction inserts a new bank transaction. If a row with the same (property_id, dedup_hash)
// already exists, it is safely ignored and inserted returns false.
func (r *BankTransactionRepo) InsertTransaction(ctx context.Context, tx pgx.Tx, txn *domain.BankTransaction) (bool, error) {
	if txn.ID == uuid.Nil {
		txn.ID = uuid.New()
	}
	if txn.Status == "" {
		txn.Status = domain.BankTxnUnmatched
	}
	if txn.RowType == "" {
		txn.RowType = "credit"
	}
	if txn.OccurrenceIndex <= 0 {
		txn.OccurrenceIndex = 1
	}
	if txn.Classification == "" {
		txn.Classification = "unclassified"
	}
	if txn.DedupHash == "" {
		txn.DedupHash = domain.ComputeBankTxnDedupHash(
			txn.PropertyID,
			txn.BankAccountID,
			txn.TxnDate,
			txn.AmountPaise,
			txn.RowType,
			txn.TxnID,
			txn.ClosingBalancePaise,
			txn.OccurrenceIndex,
		)
	}

	query := `
		INSERT INTO bank_transactions (
			id, property_id, bank_account_id, txn_id, amount_paise, row_type, txn_date,
			narration, closing_balance_paise, occurrence_index, dedup_hash,
			status, classification, is_reversal, is_internal_transfer, payer_phone, payer_vpa,
			matched_due_id, suggested_due_id, confidence_score,
			matched_at, matched_by, journal_entry_id, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			$8, $9, $10, $11,
			$12, $13, $14, $15, $16, $17,
			$18, $19, $20,
			$21, $22, $23, NOW(), NOW()
		)
		ON CONFLICT (property_id, dedup_hash) DO NOTHING
		RETURNING id, created_at, updated_at;
	`

	var row pgx.Row
	if tx != nil {
		row = tx.QueryRow(ctx, query,
			txn.ID, txn.PropertyID, txn.BankAccountID, txn.TxnID, txn.AmountPaise, txn.RowType, txn.TxnDate,
			txn.Narration, txn.ClosingBalancePaise, txn.OccurrenceIndex, txn.DedupHash,
			string(txn.Status), txn.Classification, txn.IsReversal, txn.IsInternalTransfer, txn.PayerPhone, txn.PayerVPA,
			txn.MatchedDueID, txn.SuggestedDueID, txn.ConfidenceScore,
			txn.MatchedAt, txn.MatchedBy, txn.JournalEntryID,
		)
	} else {
		row = r.db.QueryRow(ctx, query,
			txn.ID, txn.PropertyID, txn.BankAccountID, txn.TxnID, txn.AmountPaise, txn.RowType, txn.TxnDate,
			txn.Narration, txn.ClosingBalancePaise, txn.OccurrenceIndex, txn.DedupHash,
			string(txn.Status), txn.Classification, txn.IsReversal, txn.IsInternalTransfer, txn.PayerPhone, txn.PayerVPA,
			txn.MatchedDueID, txn.SuggestedDueID, txn.ConfidenceScore,
			txn.MatchedAt, txn.MatchedBy, txn.JournalEntryID,
		)
	}

	err := row.Scan(&txn.ID, &txn.CreatedAt, &txn.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Existing duplicate detected — safely skipped
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("postgres: insert bank_transaction: %w", err)
	}
	return true, nil
}

// GetByID retrieves a bank transaction by its ID.
func (r *BankTransactionRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.BankTransaction, error) {
	query := `
		SELECT
			id, property_id, bank_account_id, txn_id, amount_paise, row_type, txn_date,
			narration, closing_balance_paise, occurrence_index, dedup_hash,
			status, classification, is_reversal, is_internal_transfer, payer_phone, payer_vpa,
			matched_due_id, suggested_due_id, confidence_score,
			matched_at, matched_by, journal_entry_id, created_at, updated_at
		FROM bank_transactions
		WHERE id = $1
	`
	row := r.db.QueryRow(ctx, query, id)
	return scanBankTransaction(row)
}

// GetByPropertyAndID retrieves a bank transaction scoped by property ID and transaction ID.
func (r *BankTransactionRepo) GetByPropertyAndID(ctx context.Context, propertyID, id uuid.UUID) (*domain.BankTransaction, error) {
	query := `
		SELECT
			id, property_id, bank_account_id, txn_id, amount_paise, row_type, txn_date,
			narration, closing_balance_paise, occurrence_index, dedup_hash,
			status, classification, is_reversal, is_internal_transfer, payer_phone, payer_vpa,
			matched_due_id, suggested_due_id, confidence_score,
			matched_at, matched_by, journal_entry_id, created_at, updated_at
		FROM bank_transactions
		WHERE property_id = $1 AND id = $2
	`
	row := r.db.QueryRow(ctx, query, propertyID, id)
	return scanBankTransaction(row)
}

// ListByProperty lists bank transactions for a property filtered by status and date range.
func (r *BankTransactionRepo) ListByProperty(ctx context.Context, propertyID uuid.UUID, filter domain.BankTransactionFilter) ([]*domain.BankTransaction, int, error) {
	whereClauses := []string{"property_id = $1"}
	args := []any{propertyID}
	argIdx := 2

	if filter.Status != nil {
		whereClauses = append(whereClauses, fmt.Sprintf("status = $%d", argIdx))
		args = append(args, string(*filter.Status))
		argIdx++
	}
	if filter.FromDate != nil {
		whereClauses = append(whereClauses, fmt.Sprintf("txn_date >= $%d", argIdx))
		args = append(args, *filter.FromDate)
		argIdx++
	}
	if filter.ToDate != nil {
		whereClauses = append(whereClauses, fmt.Sprintf("txn_date <= $%d", argIdx))
		args = append(args, *filter.ToDate)
		argIdx++
	}

	whereSQL := "WHERE " + whereClauses[0]
	for _, c := range whereClauses[1:] {
		whereSQL += " AND " + c
	}

	countQuery := fmt.Sprintf("SELECT COUNT(*) FROM bank_transactions %s", whereSQL)
	var total int
	if err := r.db.QueryRow(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("postgres: count bank_transactions: %w", err)
	}

	limit := filter.Limit
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	query := fmt.Sprintf(`
		SELECT
			id, property_id, bank_account_id, txn_id, amount_paise, row_type, txn_date,
			narration, closing_balance_paise, occurrence_index, dedup_hash,
			status, classification, is_reversal, is_internal_transfer, payer_phone, payer_vpa,
			matched_due_id, suggested_due_id, confidence_score,
			matched_at, matched_by, journal_entry_id, created_at, updated_at
		FROM bank_transactions
		%s
		ORDER BY txn_date DESC, created_at DESC
		LIMIT $%d OFFSET $%d
	`, whereSQL, argIdx, argIdx+1)

	args = append(args, limit, offset)
	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("postgres: list bank_transactions: %w", err)
	}
	defer rows.Close()

	var txns []*domain.BankTransaction
	for rows.Next() {
		txn, err := scanBankTransaction(rows)
		if err != nil {
			return nil, 0, err
		}
		txns = append(txns, txn)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("postgres: scan bank_transactions rows: %w", err)
	}

	return txns, total, nil
}

// UpdateStatus updates the status and matching fields of a bank transaction.
func (r *BankTransactionRepo) UpdateStatus(ctx context.Context, tx pgx.Tx, id uuid.UUID, status domain.BankTransactionStatus, matchedDueID *uuid.UUID, matchedBy *uuid.UUID, matchedAt *time.Time, journalEntryID *uuid.UUID) error {
	query := `
		UPDATE bank_transactions
		SET status = $2,
		    matched_due_id = $3,
		    matched_by = $4,
		    matched_at = $5,
		    journal_entry_id = COALESCE($6, journal_entry_id),
		    updated_at = NOW()
		WHERE id = $1
	`
	var err error
	if tx != nil {
		_, err = tx.Exec(ctx, query, id, string(status), matchedDueID, matchedBy, matchedAt, journalEntryID)
	} else {
		_, err = r.db.Exec(ctx, query, id, string(status), matchedDueID, matchedBy, matchedAt, journalEntryID)
	}
	if err != nil {
		return fmt.Errorf("postgres: update bank_transaction status: %w", err)
	}
	return nil
}

// Reclassify updates the classification and journal entry of a quarantined bank transaction.
func (r *BankTransactionRepo) Reclassify(ctx context.Context, tx pgx.Tx, id uuid.UUID, classification string, journalEntryID *uuid.UUID) error {
	query := `
		UPDATE bank_transactions
		SET classification = $2,
		    journal_entry_id = COALESCE($3, journal_entry_id),
		    updated_at = NOW()
		WHERE id = $1
	`
	var err error
	if tx != nil {
		_, err = tx.Exec(ctx, query, id, classification, journalEntryID)
	} else {
		_, err = r.db.Exec(ctx, query, id, classification, journalEntryID)
	}
	if err != nil {
		return fmt.Errorf("postgres: reclassify bank_transaction: %w", err)
	}
	return nil
}

func getBankTxnForUpdateTx(ctx context.Context, tx pgx.Tx, propertyID, id uuid.UUID) (*domain.BankTransaction, error) {
	query := `
		SELECT
			id, property_id, bank_account_id, txn_id, amount_paise, row_type, txn_date,
			narration, closing_balance_paise, occurrence_index, dedup_hash,
			status, classification, is_reversal, is_internal_transfer, payer_phone, payer_vpa,
			matched_due_id, suggested_due_id, confidence_score,
			matched_at, matched_by, journal_entry_id, created_at, updated_at
		FROM bank_transactions
		WHERE property_id = $1 AND id = $2
		FOR UPDATE
	`
	return scanBankTransaction(tx.QueryRow(ctx, query, propertyID, id))
}

func insertBankJournalLinesTx(ctx context.Context, tx pgx.Tx, lines []domain.JournalLine) (*uuid.UUID, error) {
	if len(lines) == 0 {
		return nil, nil
	}
	var firstID *uuid.UUID
	for _, l := range lines {
		var insertedID uuid.UUID
		err := tx.QueryRow(ctx, `
			INSERT INTO financial_journal_entries (id, property_id, account_code, debit_paise, credit_paise, source_type, source_id, line_kind, occurred_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
			ON CONFLICT (source_type, source_id, line_kind) DO NOTHING
			RETURNING id`,
			l.ID, l.PropertyID, l.AccountCode, l.DebitPaise, l.CreditPaise, l.SourceType, l.SourceID, l.LineKind, l.OccurredAt).Scan(&insertedID)
		if errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, `
				SELECT id FROM financial_journal_entries
				WHERE source_type = $1 AND source_id = $2 AND line_kind = $3`,
				l.SourceType, l.SourceID, l.LineKind).Scan(&insertedID)
		}
		if err != nil {
			return nil, mapLedgerPgErr(err)
		}
		if firstID == nil {
			idCopy := insertedID
			firstID = &idCopy
		}
	}
	return firstID, nil
}

// ClassifyAtomic locks the bank transaction FOR UPDATE, validates state and classification,
// inserts any reclassification journal lines, and updates bank_transactions in one transaction.
func (r *BankTransactionRepo) ClassifyAtomic(ctx context.Context, propertyID, txnID uuid.UUID, classification string, lines []domain.JournalLine) (*domain.BankTransaction, bool, error) {
	if r.pool == nil {
		return nil, false, fmt.Errorf("postgres: ClassifyAtomic requires pool access")
	}
	txCtx, err := resolveAppPropertyScope(ctx, DBRoleApp, propertyID)
	if err != nil {
		return nil, false, err
	}
	var out *domain.BankTransaction
	var idempotent bool
	err = withinConfiguredTx(txCtx, r.pool, DBRoleApp, "bank_txn_repo:classify_atomic", func(tx pgx.Tx) error {
		txn, err := getBankTxnForUpdateTx(txCtx, tx, propertyID, txnID)
		if err != nil {
			return err
		}
		if txn.Classification == classification {
			out = txn
			idempotent = true
			return nil
		}
		if txn.Status == domain.BankTxnMatched || txn.Status == domain.BankTxnRefunded {
			return ErrBankTransactionInvalidState
		}
		if txn.Classification != "" && txn.Classification != "unclassified" {
			return ErrBankTransactionAlreadyClassified
		}
		var entryID *uuid.UUID
		if txn.RowType == "credit" && len(lines) > 0 {
			entryID, err = insertBankJournalLinesTx(txCtx, tx, lines)
			if err != nil {
				return fmt.Errorf("insert reclassification journal: %w", err)
			}
		}
		tag, err := tx.Exec(txCtx, `
			UPDATE bank_transactions
			SET classification = $2,
			    journal_entry_id = COALESCE($3, journal_entry_id),
			    updated_at = NOW()
			WHERE id = $1 AND property_id = $4`,
			txn.ID, classification, entryID, propertyID)
		if err != nil {
			return fmt.Errorf("update bank_transaction classification: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrBankTransactionNotFound
		}
		txn.Classification = classification
		if entryID != nil {
			txn.JournalEntryID = entryID
		}
		out = txn
		return nil
	})
	return out, idempotent, err
}

// RefundAtomic locks the bank transaction FOR UPDATE, validates refund eligibility,
// inserts refund journal lines, and updates bank_transactions status to refunded in one transaction.
func (r *BankTransactionRepo) RefundAtomic(ctx context.Context, propertyID, txnID, actorID uuid.UUID, at time.Time, lines []domain.JournalLine) (*domain.BankTransaction, bool, error) {
	if r.pool == nil {
		return nil, false, fmt.Errorf("postgres: RefundAtomic requires pool access")
	}
	txCtx, err := resolveAppPropertyScope(ctx, DBRoleApp, propertyID)
	if err != nil {
		return nil, false, err
	}
	var out *domain.BankTransaction
	var idempotent bool
	err = withinConfiguredTx(txCtx, r.pool, DBRoleApp, "bank_txn_repo:refund_atomic", func(tx pgx.Tx) error {
		txn, err := getBankTxnForUpdateTx(txCtx, tx, propertyID, txnID)
		if err != nil {
			return err
		}
		if txn.Status == domain.BankTxnRefunded {
			out = txn
			idempotent = true
			return nil
		}
		if txn.Status == domain.BankTxnMatched {
			return ErrBankTransactionInvalidState
		}
		if txn.RowType != "credit" || txn.AmountPaise <= 0 {
			return ErrBankTransactionInvalidState
		}
		entryID, err := insertBankJournalLinesTx(txCtx, tx, lines)
		if err != nil {
			return fmt.Errorf("insert refund journal: %w", err)
		}
		tag, err := tx.Exec(txCtx, `
			UPDATE bank_transactions
			SET status = $2,
			    matched_by = $3,
			    matched_at = $4,
			    journal_entry_id = COALESCE($5, journal_entry_id),
			    updated_at = NOW()
			WHERE id = $1 AND property_id = $6`,
			txn.ID, string(domain.BankTxnRefunded), &actorID, &at, entryID, propertyID)
		if err != nil {
			return fmt.Errorf("update bank_transaction refunded: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrBankTransactionNotFound
		}
		txn.Status = domain.BankTxnRefunded
		txn.MatchedBy = &actorID
		txn.MatchedAt = &at
		if entryID != nil {
			txn.JournalEntryID = entryID
		}
		out = txn
		return nil
	})
	return out, idempotent, err
}

// ConfirmMatchAtomic locks the bank transaction FOR UPDATE, validates state, executes settleFn
// inside the same transaction, inserts allocation journal lines, and marks the bank transaction matched.
func (r *BankTransactionRepo) ConfirmMatchAtomic(
	ctx context.Context,
	propertyID, txnID, dueID, actorID uuid.UUID,
	at time.Time,
	lines []domain.JournalLine,
	settleFn func(ctx context.Context, tx pgx.Tx, txn *domain.BankTransaction) (*domain.Payment, error),
) (*domain.BankTransaction, *domain.Payment, bool, error) {
	if r.pool == nil {
		return nil, nil, false, fmt.Errorf("postgres: ConfirmMatchAtomic requires pool access")
	}
	txCtx, err := resolveAppPropertyScope(ctx, DBRoleApp, propertyID)
	if err != nil {
		return nil, nil, false, err
	}
	var outTxn *domain.BankTransaction
	var outPay *domain.Payment
	var idempotent bool
	err = withinConfiguredTx(txCtx, r.pool, DBRoleApp, "bank_txn_repo:confirm_match_atomic", func(tx pgx.Tx) error {
		txn, err := getBankTxnForUpdateTx(txCtx, tx, propertyID, txnID)
		if err != nil {
			return err
		}
		if txn.Status == domain.BankTxnMatched {
			if txn.MatchedDueID != nil && *txn.MatchedDueID == dueID {
				outTxn = txn
				idempotent = true
				return nil
			}
			return ErrBankTransactionConflict
		}
		if txn.Status == domain.BankTxnRefunded || txn.RowType != "credit" || txn.AmountPaise <= 0 {
			return ErrBankTransactionInvalidState
		}
		if settleFn != nil {
			nestedCtx := ContextWithTx(ContextWithTxRole(txCtx, DBRoleApp), tx)
			if pc, ok := tx.(interface{ PostCommitQueue() *PostCommitQueue }); ok && pc.PostCommitQueue() != nil {
				nestedCtx = context.WithValue(nestedCtx, postCommitContextKey{}, pc.PostCommitQueue())
			}
			pay, err := settleFn(nestedCtx, tx, txn)
			if err != nil {
				return err
			}
			outPay = pay
		}
		entryID, err := insertBankJournalLinesTx(txCtx, tx, lines)
		if err != nil {
			return fmt.Errorf("insert allocation journal: %w", err)
		}
		tag, err := tx.Exec(txCtx, `
			UPDATE bank_transactions
			SET status = $2,
			    matched_due_id = $3,
			    matched_by = $4,
			    matched_at = $5,
			    journal_entry_id = COALESCE($6, journal_entry_id),
			    updated_at = NOW()
			WHERE id = $1 AND property_id = $7`,
			txn.ID, string(domain.BankTxnMatched), &dueID, &actorID, &at, entryID, propertyID)
		if err != nil {
			return fmt.Errorf("update bank_transaction matched: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrBankTransactionNotFound
		}
		txn.Status = domain.BankTxnMatched
		txn.MatchedDueID = &dueID
		txn.MatchedBy = &actorID
		txn.MatchedAt = &at
		if entryID != nil {
			txn.JournalEntryID = entryID
		}
		outTxn = txn
		return nil
	})
	return outTxn, outPay, idempotent, err
}

func scanBankTransaction(row pgx.Row) (*domain.BankTransaction, error) {
	var txn domain.BankTransaction
	var statusStr string
	err := row.Scan(
		&txn.ID, &txn.PropertyID, &txn.BankAccountID, &txn.TxnID, &txn.AmountPaise, &txn.RowType, &txn.TxnDate,
		&txn.Narration, &txn.ClosingBalancePaise, &txn.OccurrenceIndex, &txn.DedupHash,
		&statusStr, &txn.Classification, &txn.IsReversal, &txn.IsInternalTransfer, &txn.PayerPhone, &txn.PayerVPA,
		&txn.MatchedDueID, &txn.SuggestedDueID, &txn.ConfidenceScore,
		&txn.MatchedAt, &txn.MatchedBy, &txn.JournalEntryID, &txn.CreatedAt, &txn.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrBankTransactionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("postgres: scan bank_transaction: %w", err)
	}
	txn.Status = domain.BankTransactionStatus(statusStr)
	return &txn, nil
}
