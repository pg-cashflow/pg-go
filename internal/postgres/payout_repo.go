package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

type DepartureMirrorer interface {
	MirrorDepartureSettlement(
		ctx context.Context,
		propertyID, departureID uuid.UUID,
		depositPaise, unusedRentReversal, damagesPaise, netRefundPaise, outstandingDuesNettedPaise, receivableBalancePaise int64,
		at time.Time,
	) error
	MirrorCashRefundDisbursed(
		ctx context.Context,
		propertyID, departureID uuid.UUID,
		amountPaise int64,
		at time.Time,
	) error
}

type PayoutRepo struct {
	pool                      *pgxpool.Pool
	platformOpsPool           *pgxpool.Pool
	db                        DBTX
	txRole                    string
	mirrorer                  DepartureMirrorer
	outbox                    *LedgerOutboxRepo
	dispatchLeaseTTL          time.Duration
	dispatchHeartbeatInterval time.Duration
}

// WithTxRole configures the explicit PostgreSQL role used for transactions opened by this repo.
func (r *PayoutRepo) WithTxRole(role string) *PayoutRepo {
	r.txRole = role
	return r
}

// SetDispatchLeaseTimings overrides the default 120s lease TTL and 40s heartbeat interval (primarily for tests).
func (r *PayoutRepo) SetDispatchLeaseTimings(ttl, heartbeat time.Duration) {
	if ttl > 0 {
		r.dispatchLeaseTTL = ttl
	}
	if heartbeat > 0 {
		r.dispatchHeartbeatInterval = heartbeat
	}
}

var ErrNoUnbatchedPayoutItems = errors.New("no unbatched pending payout items found")

func NewPayoutRepo(pool *pgxpool.Pool, args ...any) *PayoutRepo {
	var m DepartureMirrorer
	var db DBTX = pool
	for _, arg := range args {
		switch v := arg.(type) {
		case DepartureMirrorer:
			m = v
		case DBTX:
			if v != nil {
				db = v
			}
		}
	}
	return &PayoutRepo{
		pool:            pool,
		platformOpsPool: pool,
		db:              db,
		mirrorer:        m,
		outbox:          NewLedgerOutboxRepo(pool),
	}
}

func (r *PayoutRepo) WithPlatformOpsPool(pool *pgxpool.Pool) *PayoutRepo {
	cp := *r
	if pool != nil {
		cp.platformOpsPool = pool
	}
	return &cp
}

func (r *PayoutRepo) platformOpsPoolOrPool() *pgxpool.Pool {
	if r.platformOpsPool != nil {
		return r.platformOpsPool
	}
	return r.pool
}

func (r *PayoutRepo) WithScopedDB(db DBTX) *PayoutRepo {
	return &PayoutRepo{
		pool:            r.pool,
		platformOpsPool: r.platformOpsPool,
		db:              db,
		mirrorer:        r.mirrorer,
		outbox:          r.outbox,
	}
}

func (r *PayoutRepo) WithTx(tx pgx.Tx) *PayoutRepo {
	return &PayoutRepo{
		pool:            r.pool,
		platformOpsPool: r.platformOpsPool,
		db:              tx,
		mirrorer:        r.mirrorer,
		outbox:          r.outbox,
	}
}

func (r *PayoutRepo) SetMirrorer(m DepartureMirrorer) {
	r.mirrorer = m
}

// ---------------------------------------------------------
// Payees
// ---------------------------------------------------------

const payeeCols = `id, property_id, tenant_id, payee_type, name, phone, account_number_encrypted,
	account_number_last4, account_number_hash, ifsc, bank_name, upi_vpa,
	key_version, is_verified, verification_status, COALESCE(verification_method, ''),
	verification_ref, name_at_bank, name_match_score, name_match_result,
	verified_by, verified_at, created_at, updated_at`

func scanPayee(row pgx.Row) (*domain.PayoutPayee, error) {
	var p domain.PayoutPayee
	err := row.Scan(
		&p.ID, &p.PropertyID, &p.TenantID, &p.PayeeType, &p.Name, &p.Phone, &p.AccountNumberEncrypted,
		&p.AccountNumberLast4, &p.AccountNumberHash, &p.IFSC, &p.BankName, &p.UPIVPA,
		&p.KeyVersion, &p.IsVerified, &p.VerificationStatus, &p.VerificationMethod,
		&p.VerificationRef, &p.NameAtBank, &p.NameMatchScore, &p.NameMatchResult,
		&p.VerifiedBy, &p.VerifiedAt, &p.CreatedAt, &p.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if p.VerificationStatus == "" {
		if p.IsVerified {
			p.VerificationStatus = domain.PayeeVerificationOwnerAttested
			p.VerificationMethod = "owner_attestation"
		} else {
			p.VerificationStatus = domain.PayeeVerificationUnverified
			p.VerificationMethod = ""
		}
	}
	return &p, nil
}

func (r *PayoutRepo) CreatePayee(ctx context.Context, p *domain.PayoutPayee) error {
	now := time.Now().UTC()
	p.CreatedAt = now
	p.UpdatedAt = now
	if p.KeyVersion == 0 {
		p.KeyVersion = 1
	}
	if p.VerificationStatus == "" {
		if p.IsVerified {
			p.VerificationStatus = domain.PayeeVerificationOwnerAttested
		} else {
			p.VerificationStatus = domain.PayeeVerificationUnverified
		}
	}
	return r.db.QueryRow(ctx, `
		INSERT INTO payout_payees (
			property_id, tenant_id, payee_type, name, phone, account_number_encrypted,
			account_number_last4, account_number_hash, ifsc, bank_name, upi_vpa,
			key_version, is_verified, verification_status, verification_method,
			verification_ref, name_at_bank, name_match_score, name_match_result,
			verified_by, verified_at, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11,
			$12, $13, $14, $15,
			$16, $17, $18, $19,
			$20, $21, $22, $23
		)
		RETURNING id`,
		p.PropertyID, p.TenantID, p.PayeeType, p.Name, p.Phone, p.AccountNumberEncrypted,
		p.AccountNumberLast4, p.AccountNumberHash, p.IFSC, p.BankName, p.UPIVPA,
		p.KeyVersion, p.IsVerified, p.VerificationStatus, p.VerificationMethod,
		p.VerificationRef, p.NameAtBank, p.NameMatchScore, p.NameMatchResult,
		p.VerifiedBy, p.VerifiedAt, p.CreatedAt, p.UpdatedAt,
	).Scan(&p.ID)
}

func (r *PayoutRepo) VerifyPayee(ctx context.Context, id, propertyID, verifiedBy uuid.UUID) (*domain.PayoutPayee, error) {
	now := time.Now().UTC()
	return scanPayee(r.db.QueryRow(ctx, `
		UPDATE payout_payees
		SET is_verified = TRUE,
		    verification_status = 'owner_attested',
		    verification_method = 'owner_attestation',
		    verified_by = $3,
		    verified_at = $4,
		    updated_at = $4
		WHERE id = $1 AND property_id = $2
		RETURNING `+payeeCols,
		id, propertyID, verifiedBy, now,
	))
}

func (r *PayoutRepo) MarkPayeeProviderVerified(
	ctx context.Context,
	id, propertyID uuid.UUID,
	verificationRef, nameAtBank, nameMatchResult string,
	nameMatchScore *float64,
	verifiedBy uuid.UUID,
) (*domain.PayoutPayee, error) {
	now := time.Now().UTC()
	return scanPayee(r.db.QueryRow(ctx, `
		UPDATE payout_payees
		SET is_verified = TRUE,
		    verification_status = 'provider_verified',
		    verification_method = 'cashfree_bank_sync',
		    verification_ref = $3,
		    name_at_bank = $4,
		    name_match_result = $5,
		    name_match_score = $6,
		    verified_by = $7,
		    verified_at = $8,
		    updated_at = $8
		WHERE id = $1 AND property_id = $2
		RETURNING `+payeeCols,
		id, propertyID, verificationRef, nameAtBank, nameMatchResult, nameMatchScore, verifiedBy, now,
	))
}

func (r *PayoutRepo) SaveVerifiedTenantPayee(ctx context.Context, p *domain.PayoutPayee) (*domain.PayoutPayee, error) {
	now := time.Now().UTC()
	p.CreatedAt = now
	p.UpdatedAt = now
	if p.KeyVersion == 0 {
		p.KeyVersion = 1
	}
	p.IsVerified = true
	p.VerificationStatus = domain.PayeeVerificationProviderVerified
	p.VerificationMethod = "cashfree_bank_sync"
	p.VerifiedAt = &now

	query := `
		INSERT INTO payout_payees (
			property_id, tenant_id, payee_type, name, phone, account_number_encrypted,
			account_number_last4, account_number_hash, ifsc, bank_name, upi_vpa,
			key_version, is_verified, verification_status, verification_method,
			verification_ref, name_at_bank, name_match_score, name_match_result,
			verified_by, verified_at, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11,
			$12, $13, $14, $15,
			$16, $17, $18, $19,
			$20, $21, $22, $23
		)
		ON CONFLICT (property_id, tenant_id, account_number_hash, payee_type)
		WHERE payee_type IN ('tenant_deposit', 'guardian_deposit')
		DO UPDATE SET
			name = EXCLUDED.name,
			phone = EXCLUDED.phone,
			account_number_encrypted = EXCLUDED.account_number_encrypted,
			account_number_last4 = EXCLUDED.account_number_last4,
			ifsc = EXCLUDED.ifsc,
			bank_name = EXCLUDED.bank_name,
			upi_vpa = EXCLUDED.upi_vpa,
			key_version = EXCLUDED.key_version,
			is_verified = TRUE,
			verification_status = EXCLUDED.verification_status,
			verification_method = EXCLUDED.verification_method,
			verification_ref = EXCLUDED.verification_ref,
			name_at_bank = EXCLUDED.name_at_bank,
			name_match_score = EXCLUDED.name_match_score,
			name_match_result = EXCLUDED.name_match_result,
			verified_at = EXCLUDED.verified_at,
			updated_at = EXCLUDED.updated_at
		RETURNING ` + payeeCols

	return scanPayee(r.db.QueryRow(ctx, query,
		p.PropertyID, p.TenantID, p.PayeeType, p.Name, p.Phone, p.AccountNumberEncrypted,
		p.AccountNumberLast4, p.AccountNumberHash, p.IFSC, p.BankName, p.UPIVPA,
		p.KeyVersion, p.IsVerified, p.VerificationStatus, p.VerificationMethod,
		p.VerificationRef, p.NameAtBank, p.NameMatchScore, p.NameMatchResult,
		p.VerifiedBy, p.VerifiedAt, p.CreatedAt, p.UpdatedAt,
	))
}

func (r *PayoutRepo) GetPayeeByTenant(ctx context.Context, propertyID, tenantID uuid.UUID) (*domain.PayoutPayee, error) {
	return scanPayee(r.db.QueryRow(ctx, `
		SELECT `+payeeCols+`
		FROM payout_payees
		WHERE property_id = $1 AND tenant_id = $2
		ORDER BY is_verified DESC, updated_at DESC LIMIT 1`,
		propertyID, tenantID,
	))
}

func (r *PayoutRepo) GetPayeeByID(ctx context.Context, id uuid.UUID) (*domain.PayoutPayee, error) {
	return scanPayee(r.db.QueryRow(ctx, `SELECT `+payeeCols+` FROM payout_payees WHERE id=$1`, id))
}

func (r *PayoutRepo) GetPayeeByHash(ctx context.Context, propertyID uuid.UUID, hash string, payeeType domain.PayeeType) (*domain.PayoutPayee, error) {
	return scanPayee(r.db.QueryRow(ctx, `
		SELECT `+payeeCols+` FROM payout_payees
		WHERE property_id=$1 AND account_number_hash=$2 AND payee_type=$3`,
		propertyID, hash, payeeType,
	))
}

func (r *PayoutRepo) ListPayeesByProperty(ctx context.Context, propertyID uuid.UUID) ([]domain.PayoutPayee, error) {
	rows, err := r.db.Query(ctx, `SELECT `+payeeCols+` FROM payout_payees WHERE property_id=$1 ORDER BY name ASC, id ASC LIMIT 50`, propertyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.PayoutPayee
	for rows.Next() {
		p, err := scanPayee(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------
// Departures & Deductions
// ---------------------------------------------------------

const departureCols = `id, tenant_id, property_id, notice_given_at, planned_vacate_date,
	actual_vacate_date, inspected_at, sla_deadline_at, deposit_amount_paise,
	unused_rent_refund_paise, prorated_rent_owed_paise, outstanding_dues_netted_paise,
	deductions_paise, net_refund_paise, receivable_balance_paise, status, notes,
	settlement_mode, cash_receipt_ref, cash_disbursed_at, cash_disbursed_by,
	created_at, updated_at`

func scanDeparture(row pgx.Row) (*domain.TenantDeparture, error) {
	var d domain.TenantDeparture
	err := row.Scan(
		&d.ID, &d.TenantID, &d.PropertyID, &d.NoticeGivenAt, &d.PlannedVacateDate,
		&d.ActualVacateDate, &d.InspectedAt, &d.SLADeadlineAt, &d.DepositAmountPaise,
		&d.UnusedRentRefundPaise, &d.ProratedRentOwedPaise, &d.OutstandingDuesNettedPaise,
		&d.DeductionsPaise, &d.NetRefundPaise, &d.ReceivableBalancePaise, &d.Status, &d.Notes,
		&d.SettlementMode, &d.CashReceiptRef, &d.CashDisbursedAt, &d.CashDisbursedBy,
		&d.CreatedAt, &d.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func (r *PayoutRepo) CreateDeparture(ctx context.Context, d *domain.TenantDeparture) error {
	now := time.Now().UTC()
	d.CreatedAt = now
	d.UpdatedAt = now
	if d.Status == "" {
		d.Status = domain.DeparturePending
	}
	if d.SettlementMode == "" {
		d.SettlementMode = "payout"
	}
	return r.db.QueryRow(ctx, `
		INSERT INTO tenant_departures (
			tenant_id, property_id, notice_given_at, planned_vacate_date,
			actual_vacate_date, inspected_at, sla_deadline_at, deposit_amount_paise,
			unused_rent_refund_paise, prorated_rent_owed_paise, outstanding_dues_netted_paise,
			deductions_paise, net_refund_paise, receivable_balance_paise, status, notes,
			settlement_mode, cash_receipt_ref, cash_disbursed_at, cash_disbursed_by,
			created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22)
		RETURNING id`,
		d.TenantID, d.PropertyID, d.NoticeGivenAt, d.PlannedVacateDate,
		d.ActualVacateDate, d.InspectedAt, d.SLADeadlineAt, d.DepositAmountPaise,
		d.UnusedRentRefundPaise, d.ProratedRentOwedPaise, d.OutstandingDuesNettedPaise,
		d.DeductionsPaise, d.NetRefundPaise, d.ReceivableBalancePaise, d.Status, d.Notes,
		d.SettlementMode, d.CashReceiptRef, d.CashDisbursedAt, d.CashDisbursedBy,
		d.CreatedAt, d.UpdatedAt,
	).Scan(&d.ID)
}

func (r *PayoutRepo) GetDepartureByID(ctx context.Context, id uuid.UUID) (*domain.TenantDeparture, error) {
	return scanDeparture(r.db.QueryRow(ctx, `SELECT `+departureCols+` FROM tenant_departures WHERE id=$1`, id))
}

func (r *PayoutRepo) GetActiveDepartureByTenant(ctx context.Context, tenantID uuid.UUID) (*domain.TenantDeparture, error) {
	return scanDeparture(r.db.QueryRow(ctx, `
		SELECT `+departureCols+` FROM tenant_departures
		WHERE tenant_id=$1 AND status IN ('pending', 'inspected', 'approved')
		ORDER BY created_at DESC LIMIT 1`, tenantID,
	))
}

// GetCollectedDepositPaise returns the sum of all paid deposit dues for a tenant on a property.
func (r *PayoutRepo) GetCollectedDepositPaise(ctx context.Context, propertyID, tenantID uuid.UUID) (int64, error) {
	var total int64
	err := r.db.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount), 0)::BIGINT
		FROM dues
		WHERE property_id = $1 AND tenant_id = $2 AND kind = 'deposit' AND status = 'paid'
	`, propertyID, tenantID).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("payout repo: get collected deposit: %w", err)
	}
	return total, nil
}

func (r *PayoutRepo) UpdateDepartureInspection(ctx context.Context, id uuid.UUID, inspectedAt time.Time, notes *string) error {
	slaDeadline := inspectedAt.Add(24 * time.Hour)
	_, err := r.db.Exec(ctx, `
		UPDATE tenant_departures
		SET inspected_at=$2, sla_deadline_at=$3, status='inspected', notes=COALESCE($4, notes), updated_at=NOW()
		WHERE id=$1 AND status='pending'`,
		id, inspectedAt, slaDeadline, notes,
	)
	return err
}

func (r *PayoutRepo) AddDeduction(ctx context.Context, ded *domain.DepartureDeduction) error {
	now := time.Now().UTC()
	ded.CreatedAt = now
	if ded.Status == "" {
		ded.Status = domain.DeductionAgreed
	}
	err := r.db.QueryRow(ctx, `
		INSERT INTO departure_deductions (
			departure_id, description, amount_paise, evidence_photo_key, status, tenant_acknowledged_at, created_at
		)
		SELECT d.id, $2, $3, $4, $5, $6, $7
		FROM tenant_departures d
		WHERE d.id = $1 AND d.status IN ('pending', 'inspected')
		RETURNING id`,
		ded.DepartureID, ded.Description, ded.AmountPaise, ded.EvidencePhotoKey, ded.Status, ded.TenantAcknowledgedAt, ded.CreatedAt,
	).Scan(&ded.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("cannot add deduction: departure is not in pending/inspected status")
	}
	return err
}

func (r *PayoutRepo) ListDeductions(ctx context.Context, departureID uuid.UUID) ([]domain.DepartureDeduction, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, departure_id, description, amount_paise, evidence_photo_key, status, tenant_acknowledged_at, created_at
		FROM departure_deductions WHERE departure_id=$1 ORDER BY created_at ASC`, departureID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.DepartureDeduction
	for rows.Next() {
		var d domain.DepartureDeduction
		if err := rows.Scan(&d.ID, &d.DepartureID, &d.Description, &d.AmountPaise, &d.EvidencePhotoKey, &d.Status, &d.TenantAcknowledgedAt, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (r *PayoutRepo) AddDueAdjustment(ctx context.Context, adj *domain.DepartureDueAdjustment) error {
	now := time.Now().UTC()
	adj.CreatedAt = now
	if adj.AdjustmentType == "" {
		adj.AdjustmentType = "unused_rent_reversal"
	}
	return r.db.QueryRow(ctx, `
		INSERT INTO departure_due_adjustments (departure_id, due_id, amount_paise, adjustment_type, created_at)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id`,
		adj.DepartureID, adj.DueID, adj.AmountPaise, adj.AdjustmentType, adj.CreatedAt,
	).Scan(&adj.ID)
}

func (r *PayoutRepo) ListDueAdjustments(ctx context.Context, departureID uuid.UUID) ([]domain.DepartureDueAdjustment, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, departure_id, due_id, amount_paise, adjustment_type, created_at
		FROM departure_due_adjustments WHERE departure_id=$1 ORDER BY created_at ASC`, departureID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.DepartureDueAdjustment
	for rows.Next() {
		var a domain.DepartureDueAdjustment
		if err := rows.Scan(&a.ID, &a.DepartureID, &a.DueID, &a.AmountPaise, &a.AdjustmentType, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------
// Payout Items & Batches
// ---------------------------------------------------------

const itemCols = `id, batch_id, payee_id, departure_id, reference_number,
	amount_paise, purpose, period_label, status, utr, settled_at, failure_reason,
	cf_transfer_id, retry_of, created_at, updated_at`

func scanPayoutItem(row pgx.Row) (*domain.PayoutItem, error) {
	var it domain.PayoutItem
	err := row.Scan(
		&it.ID, &it.BatchID, &it.PayeeID, &it.DepartureID, &it.ReferenceNumber,
		&it.AmountPaise, &it.Purpose, &it.PeriodLabel, &it.Status, &it.UTR, &it.SettledAt,
		&it.FailureReason, &it.CFTransferID, &it.RetryOf, &it.CreatedAt, &it.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &it, nil
}

func (r *PayoutRepo) CreatePayoutItem(ctx context.Context, it *domain.PayoutItem) error {
	return r.CreatePayoutItemTx(ctx, nil, it)
}

func (r *PayoutRepo) CreatePayoutItemTx(ctx context.Context, tx pgx.Tx, it *domain.PayoutItem) error {
	now := time.Now().UTC()
	it.CreatedAt = now
	it.UpdatedAt = now
	if it.Status == "" {
		it.Status = domain.PayoutPending
	}
	var runner DBTX = r.db
	if tx != nil {
		runner = tx
	}
	return runner.QueryRow(ctx, `
		INSERT INTO payout_items (
			batch_id, payee_id, departure_id, reference_number,
			amount_paise, purpose, period_label, status, utr, settled_at, failure_reason,
			cf_transfer_id, retry_of, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		RETURNING id`,
		it.BatchID, it.PayeeID, it.DepartureID, it.ReferenceNumber,
		it.AmountPaise, it.Purpose, it.PeriodLabel, it.Status, it.UTR, it.SettledAt, it.FailureReason,
		it.CFTransferID, it.RetryOf, it.CreatedAt, it.UpdatedAt,
	).Scan(&it.ID)
}

func (r *PayoutRepo) GetPayoutItemByID(ctx context.Context, id uuid.UUID) (*domain.PayoutItem, error) {
	return scanPayoutItem(r.db.QueryRow(ctx, `SELECT `+itemCols+` FROM payout_items WHERE id=$1`, id))
}

func (r *PayoutRepo) ListUnbatchedPendingPayoutItems(ctx context.Context, propertyID uuid.UUID) ([]domain.PayoutItem, error) {
	items, _, err := r.ListUnbatchedPendingPayoutItemsPaginated(ctx, propertyID, 0, nil, nil)
	return items, err
}

// ListUnbatchedPendingPayoutItemsPaginated returns a bounded keyset-paginated slice of unbatched
// pending payout items ordered by (created_at ASC, id ASC) along with the total pending count.
// When limit > 0, up to limit+1 rows are fetched so callers can detect has_more without an extra query.
func (r *PayoutRepo) ListUnbatchedPendingPayoutItemsPaginated(
	ctx context.Context,
	propertyID uuid.UUID,
	limit int,
	after *time.Time,
	afterID *uuid.UUID,
) ([]domain.PayoutItem, int, error) {
	txCtx, err := resolveAppPropertyScope(ctx, r.txRole, propertyID)
	if err != nil {
		return nil, 0, err
	}
	var (
		out        []domain.PayoutItem
		totalCount int
	)
	err = withinConfiguredTx(txCtx, r.pool, r.txRole, "payout_repo:list_unbatched_pending_payout_items", func(tx pgx.Tx) error {
		var txErr error
		out, totalCount, txErr = r.listUnbatchedPendingPayoutItemsTx(txCtx, tx, propertyID, limit, after, afterID)
		return txErr
	})
	if err != nil {
		return nil, 0, err
	}
	return out, totalCount, nil
}

func (r *PayoutRepo) listUnbatchedPendingPayoutItemsTx(
	ctx context.Context,
	tx pgx.Tx,
	propertyID uuid.UUID,
	limit int,
	after *time.Time,
	afterID *uuid.UUID,
) ([]domain.PayoutItem, int, error) {

	var totalCount int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM payout_items pi
		JOIN payout_payees pp ON pp.id = pi.payee_id
		WHERE pp.property_id=$1 AND pi.batch_id IS NULL AND pi.status='pending'`,
		propertyID,
	).Scan(&totalCount); err != nil {
		return nil, 0, err
	}

	query := `
		SELECT pi.id, pi.batch_id, pi.payee_id, pi.departure_id, pi.reference_number,
		       pi.amount_paise, pi.purpose, pi.period_label, pi.status, pi.utr, pi.settled_at,
		       pi.failure_reason, pi.cf_transfer_id, pi.retry_of, pi.created_at, pi.updated_at
		FROM payout_items pi
		JOIN payout_payees pp ON pp.id = pi.payee_id
		WHERE pp.property_id=$1 AND pi.batch_id IS NULL AND pi.status='pending'`
	args := []any{propertyID}
	argIdx := 2
	if after != nil && afterID != nil {
		query += fmt.Sprintf(" AND (pi.created_at, pi.id) > ($%d, $%d)", argIdx, argIdx+1)
		args = append(args, *after, *afterID)
		argIdx += 2
	}
	query += " ORDER BY pi.created_at ASC, pi.id ASC"
	if limit > 0 {
		query += fmt.Sprintf(" LIMIT $%d", argIdx)
		args = append(args, limit+1)
	}

	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]domain.PayoutItem, 0)
	for rows.Next() {
		it, err := scanPayoutItem(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, *it)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, totalCount, nil
}

func (r *PayoutRepo) ListPayoutItemsByBatch(ctx context.Context, batchID uuid.UUID) ([]domain.PayoutItem, error) {
	if pid, ok := requestscope.PropertyIDFromContext(ctx); ok && pid != uuid.Nil {
		_, _ = r.db.Exec(ctx, "SELECT set_config('role', 'pgapp_app', true), set_config('app.current_property_id', $1, true)", pid.String())
	}
	rows, err := r.db.Query(ctx, `SELECT `+itemCols+` FROM payout_items WHERE batch_id=$1 ORDER BY id ASC LIMIT $2`, batchID, domain.MaxPayoutBatchItems)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.PayoutItem
	for rows.Next() {
		it, err := scanPayoutItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *it)
	}
	return out, rows.Err()
}

const batchCols = `id, property_id, batch_number, format_type, status,
	total_amount_paise, item_count, created_by, approved_by, approved_at,
	file_checksum, notes, cf_batch_transfer_id, dispatch_fence_generation, dispatch_attempt_opened_at,
	dispatch_attempt_count, dispatch_reconciliation_attempts, dispatch_last_reconciled_at,
	dispatch_review_required_at, created_at, updated_at`

func scanBatch(row pgx.Row) (*domain.PayoutBatch, error) {
	var b domain.PayoutBatch
	err := row.Scan(
		&b.ID, &b.PropertyID, &b.BatchNumber, &b.FormatType, &b.Status,
		&b.TotalAmountPaise, &b.ItemCount, &b.CreatedBy, &b.ApprovedBy, &b.ApprovedAt,
		&b.FileChecksum, &b.Notes, &b.CFBatchTransferID, &b.DispatchFenceGeneration, &b.DispatchAttemptOpenedAt,
		&b.DispatchAttemptCount, &b.DispatchReconciliationAttempts, &b.DispatchLastReconciledAt,
		&b.DispatchReviewRequiredAt, &b.CreatedAt, &b.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &b, nil
}

func (r *PayoutRepo) GetBatchByID(ctx context.Context, id uuid.UUID) (*domain.PayoutBatch, error) {
	if pid, ok := requestscope.PropertyIDFromContext(ctx); ok && pid != uuid.Nil {
		_, _ = r.db.Exec(ctx, "SELECT set_config('role', 'pgapp_app', true), set_config('app.current_property_id', $1, true)", pid.String())
	}
	return scanBatch(r.db.QueryRow(ctx, `SELECT `+batchCols+` FROM payout_batches WHERE id=$1`, id))
}

func (r *PayoutRepo) ListBatchesByProperty(ctx context.Context, propertyID uuid.UUID) ([]domain.PayoutBatch, error) {
	rows, err := r.db.Query(ctx, `SELECT `+batchCols+` FROM payout_batches WHERE property_id=$1 ORDER BY created_at DESC LIMIT 100`, propertyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.PayoutBatch
	for rows.Next() {
		b, err := scanBatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

// CountPendingCashfreeApprovalsByProperty counts payout items in a property currently pending Cashfree dashboard approval.
func (r *PayoutRepo) CountPendingCashfreeApprovalsByProperty(ctx context.Context, propertyID uuid.UUID) (int, error) {
	if pid, ok := requestscope.PropertyIDFromContext(ctx); ok && pid != uuid.Nil {
		_, _ = r.db.Exec(ctx, "SELECT set_config('role', 'pgapp_app', true), set_config('app.current_property_id', $1, true)", pid.String())
	}
	var count int
	err := r.db.QueryRow(ctx, `
		SELECT COUNT(pi.id)
		FROM payout_items pi
		JOIN payout_batches pb ON pi.batch_id = pb.id
		WHERE pb.property_id = $1 AND pi.status = 'cashfree_approval_pending'
	`, propertyID).Scan(&count)
	if err != nil {
		return 0, err
	}
	return count, nil
}

// CreateBatchFromUnbatchedItems bundles unbatched pending payout items into an approved PayoutBatch with HMAC checksum.
func (r *PayoutRepo) CreateBatchFromUnbatchedItems(
	ctx context.Context,
	propertyID, ownerID uuid.UUID,
	batchNumber string,
	checksumSecret []byte,
	notes *string,
) (*domain.PayoutBatch, []domain.PayoutItem, error) {
	txCtx, err := resolveAppPropertyScope(ctx, r.txRole, propertyID)
	if err != nil {
		return nil, nil, err
	}
	var (
		batch *domain.PayoutBatch
		items []domain.PayoutItem
	)
	err = withinConfiguredTx(txCtx, r.pool, r.txRole, "payout_repo:create_batch_from_unbatched", func(tx pgx.Tx) error {
		var txErr error
		batch, items, txErr = r.createBatchFromUnbatchedItemsTx(txCtx, tx, propertyID, ownerID, batchNumber, checksumSecret, notes)
		return txErr
	})
	if err != nil {
		return nil, nil, err
	}
	return batch, items, nil
}

func (r *PayoutRepo) createBatchFromUnbatchedItemsTx(
	ctx context.Context,
	tx pgx.Tx,
	propertyID, ownerID uuid.UUID,
	batchNumber string,
	checksumSecret []byte,
	notes *string,
) (*domain.PayoutBatch, []domain.PayoutItem, error) {

	// Lock up to MaxPayoutBatchItems pending unbatched items for this property deterministically.
	rows, err := tx.Query(ctx, `
		SELECT pi.id, pi.batch_id, pi.payee_id, pi.departure_id, pi.reference_number,
		       pi.amount_paise, pi.purpose, pi.period_label, pi.status, pi.utr, pi.settled_at,
		       pi.failure_reason, pi.cf_transfer_id, pi.retry_of, pi.created_at, pi.updated_at
		FROM payout_items pi
		JOIN payout_payees pp ON pp.id = pi.payee_id
		WHERE pp.property_id=$1 AND pi.batch_id IS NULL AND pi.status='pending' AND pp.is_verified = TRUE AND pp.verification_status = 'provider_verified'
		ORDER BY pi.created_at ASC, pi.id ASC
		LIMIT $2
		FOR UPDATE OF pi SKIP LOCKED`, propertyID, domain.MaxPayoutBatchItems,
	)
	if err != nil {
		return nil, nil, err
	}
	var items []domain.PayoutItem
	for rows.Next() {
		it, err := scanPayoutItem(rows)
		if err != nil {
			rows.Close()
			return nil, nil, err
		}
		items = append(items, *it)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, fmt.Errorf("iterate pending payout items: %w", err)
	}
	rows.Close()

	if len(items) == 0 {
		return nil, nil, ErrNoUnbatchedPayoutItems
	}

	// REQ-SEC-007: Cooling-off guard — reject any batch that contains a payee
	// registered less than 24 hours ago. Runs inside the same locked transaction
	// so there is no TOCTOU window between registration and first disbursement.
	payeeIDs := make([]uuid.UUID, 0, len(items))
	seen := make(map[uuid.UUID]struct{}, len(items))
	for _, it := range items {
		if _, dup := seen[it.PayeeID]; !dup {
			payeeIDs = append(payeeIDs, it.PayeeID)
			seen[it.PayeeID] = struct{}{}
		}
	}
	coolingCutoff := time.Now().UTC().Add(-24 * time.Hour)
	var tooNewID uuid.UUID
	err = tx.QueryRow(ctx, `
		SELECT id FROM payout_payees
		WHERE id = ANY($1) 
		  AND GREATEST(created_at, COALESCE(verified_at, created_at)) > $2
		LIMIT 1`, payeeIDs, coolingCutoff,
	).Scan(&tooNewID)
	if err == nil {
		// At least one payee is still within the cooling-off window.
		return nil, nil, domain.ErrPayeeCoolingOff
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, fmt.Errorf("cooling-off check: %w", err)
	}
	// All payees are ≥ 24 h old — proceed.

	var totalPaise int64

	for _, it := range items {
		totalPaise += it.AmountPaise
	}

	checksum := domain.ComputeBatchChecksum(checksumSecret, items)
	now := time.Now().UTC()

	batch := &domain.PayoutBatch{
		PropertyID:       propertyID,
		BatchNumber:      batchNumber,
		FormatType:       "instruction_sheet",
		Status:           domain.BatchDraft,
		TotalAmountPaise: totalPaise,
		ItemCount:        len(items),
		CreatedBy:        ownerID,
		ApprovedBy:       nil,
		ApprovedAt:       nil,
		FileChecksum:     &checksum,
		Notes:            notes,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	err = tx.QueryRow(ctx, `
		INSERT INTO payout_batches (
			property_id, batch_number, format_type, status,
			total_amount_paise, item_count, created_by, approved_by, approved_at,
			file_checksum, notes, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		RETURNING id`,
		batch.PropertyID, batch.BatchNumber, batch.FormatType, batch.Status,
		batch.TotalAmountPaise, batch.ItemCount, batch.CreatedBy, batch.ApprovedBy, batch.ApprovedAt,
		batch.FileChecksum, batch.Notes, batch.CreatedAt, batch.UpdatedAt,
	).Scan(&batch.ID)
	if err != nil {
		return nil, nil, err
	}

	// Assign batch_id to all items
	for i := range items {
		items[i].BatchID = &batch.ID
	}
	itemIDs := make([]uuid.UUID, len(items))
	for i, it := range items {
		itemIDs[i] = it.ID
	}
	_, err = tx.Exec(ctx, `
		UPDATE payout_items
		SET batch_id=$2, updated_at=NOW()
		WHERE id = ANY($1)`, itemIDs, batch.ID,
	)
	if err != nil {
		return nil, nil, err
	}

	return batch, items, nil
}

// Deprecated: ApproveBatch is an unsafe legacy method that bypasses payee verification and snapshot creation.
// All production callers must use ApproveBatchSigned.
func (r *PayoutRepo) ApproveBatch(ctx context.Context, batchID, approverID uuid.UUID) (*domain.PayoutBatch, error) {
	now := time.Now().UTC()
	row := r.db.QueryRow(ctx, `
		UPDATE payout_batches
		SET status = 'approved', approved_by = $2, approved_at = $3, updated_at = $3
		WHERE id = $1 AND status = 'draft'
		RETURNING `+batchCols,
		batchID, approverID, now,
	)
	b, err := scanBatch(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, err
	}
	return b, nil
}

// PayoutDispatchLease represents an active, fenced dispatch lease for a payout batch.
// Ctx is cancelled immediately if heartbeat renewal fails or lease ownership is lost.
type PayoutDispatchLease struct {
	BatchID    uuid.UUID
	Generation int64
	Lease      *ResourceLease
	Ctx        context.Context
	Unlock     func()
}

// TryLockBatchDispatch attempts to acquire a distributed resource lease for a payout batch dispatch,
// atomically increments payout_batches.dispatch_fence_generation, and returns a lease-owned context
// that is cancelled immediately when heartbeat renewal fails or ownership cannot be confirmed.
func (r *PayoutRepo) TryLockBatchDispatch(ctx context.Context, batchID uuid.UUID) (*PayoutDispatchLease, bool, error) {
	txCtx, err := resolveAppPropertyScope(ctx, r.txRole, uuid.Nil)
	if err != nil {
		return nil, false, err
	}
	if _, inTx := TxFromContext(txCtx); inTx {
		return nil, false, errors.New("payout repo: TryLockBatchDispatch cannot run inside an existing transaction")
	}
	if r.pool == nil {
		return nil, false, errors.New("payout repo: pool is not configured")
	}

	ttl := r.dispatchLeaseTTL
	if ttl <= 0 {
		ttl = 120 * time.Second
	}
	heartbeatInterval := r.dispatchHeartbeatInterval
	if heartbeatInterval <= 0 {
		heartbeatInterval = 40 * time.Second
	}

	var scopedPropID uuid.UUID
	if r.txRole == "" || r.txRole == DBRoleApp {
		scopedPropID, _ = requestscope.PropertyIDFromContext(txCtx)
		// Verify RLS visibility of the target batch BEFORE acquiring a global resource_lease,
		// preventing cross-property lease contention leakage or transient lock hijacking.
		var batchVisible bool
		if visErr := withinConfiguredTx(txCtx, r.pool, r.txRole, "payout_repo:check_batch_scope", func(tx pgx.Tx) error {
			return tx.QueryRow(txCtx, `SELECT EXISTS (SELECT 1 FROM payout_batches WHERE id = $1)`, batchID).Scan(&batchVisible)
		}); visErr != nil {
			return nil, false, fmt.Errorf("verify payout batch visibility: %w", visErr)
		}
		if !batchVisible {
			return nil, false, domain.ErrNotFound
		}
	}

	manager := NewResourceLeaseManager(r.pool)
	lease, acquired, err := manager.TryAcquireLease(txCtx, "payout_batch", batchID.String(), "payout-dispatcher", ttl)
	if err != nil {
		return nil, false, fmt.Errorf("try payout batch lease lock: %w", err)
	}
	if !acquired {
		return nil, false, nil
	}

	releaseWithTimeout := func() {
		relCtx, relCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer relCancel()
		_ = manager.ReleaseLease(relCtx, lease)
	}

	// Atomically bind lease token and increment monotonic fencing generation on payout_batches.
	var (
		fenceGen   int64
		leaseValid = true
	)
	err = withinConfiguredTx(txCtx, r.pool, r.txRole, "payout_repo:try_lock_batch_dispatch", func(tx pgx.Tx) error {
		valid, valErr := manager.ValidateLeaseTx(txCtx, tx, lease)
		if valErr != nil {
			return fmt.Errorf("validate acquired batch lease: %w", valErr)
		}
		if !valid {
			leaseValid = false
			return nil
		}
		rowErr := tx.QueryRow(txCtx, `
			UPDATE payout_batches
			SET dispatch_fence_generation = dispatch_fence_generation + 1,
			    dispatch_lease_token = $2,
			    updated_at = NOW()
			WHERE id = $1
			RETURNING dispatch_fence_generation`,
			batchID, lease.LeaseToken,
		).Scan(&fenceGen)
		if rowErr != nil {
			if errors.Is(rowErr, pgx.ErrNoRows) {
				return domain.ErrNotFound
			}
			return fmt.Errorf("increment batch dispatch fence generation: %w", rowErr)
		}
		return nil
	})
	if err != nil {
		releaseWithTimeout()
		return nil, false, err
	}
	if !leaseValid {
		releaseWithTimeout()
		return nil, false, nil
	}

	leaseCtx, leaseCancel := context.WithCancel(txCtx)
	stopHeartbeat := make(chan struct{})
	heartbeatDone := make(chan struct{})

	go func() { // #nosec G118 -- bounded 5s lease heartbeat uses context.WithoutCancel(txCtx) to preserve request values independently of caller cancel
		defer close(heartbeatDone)
		ticker := time.NewTicker(heartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopHeartbeat:
				return
			case <-leaseCtx.Done():
				return
			case <-ticker.C:
				renewCtx, renewCancel := context.WithTimeout(context.WithoutCancel(txCtx), 5*time.Second)
				if scopedPropID != uuid.Nil {
					renewCtx = requestscope.WithPropertyID(renewCtx, scopedPropID)
				}
				renewed, err := manager.RenewLease(renewCtx, lease, ttl)
				if err != nil || !renewed {
					renewCancel()
					leaseCancel()
					slog.Warn("payout batch lease heartbeat failed; cancelled lease context", "batch_id", batchID, "generation", fenceGen, "error", err)
					return
				}
				var stillOwned int
				chkErr := withinConfiguredTx(renewCtx, r.pool, r.txRole, "payout_repo:heartbeat_batch_dispatch", func(tx pgx.Tx) error {
					return tx.QueryRow(renewCtx, `
						SELECT 1 FROM payout_batches
						WHERE id = $1
						  AND dispatch_fence_generation = $2
						  AND dispatch_lease_token = $3`,
						batchID, fenceGen, lease.LeaseToken,
					).Scan(&stillOwned)
				})
				renewCancel()
				if chkErr != nil || stillOwned != 1 {
					leaseCancel()
					slog.Warn("payout batch lease ownership check failed; cancelled lease context", "batch_id", batchID, "generation", fenceGen, "error", chkErr)
					return
				}
			}
		}
	}()

	var unlockOnce sync.Once
	unlock := func() {
		unlockOnce.Do(func() {
			leaseCancel()
			close(stopHeartbeat)
			<-heartbeatDone
			relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if scopedPropID != uuid.Nil {
				relCtx = requestscope.WithPropertyID(relCtx, scopedPropID)
			}
			defer cancel()
			if unlockErr := withinConfiguredTx(relCtx, r.pool, r.txRole, "payout_repo:unlock_batch_dispatch", func(tx pgx.Tx) error {
				_, execErr := tx.Exec(relCtx, `
					UPDATE payout_batches
					SET dispatch_lease_token = NULL
					WHERE id = $1
					  AND dispatch_fence_generation = $2
					  AND dispatch_lease_token = $3`,
					batchID, fenceGen, lease.LeaseToken,
				)
				return execErr
			}); unlockErr != nil {
				slog.Warn("payout batch lease unlock failed to clear dispatch_lease_token", "batch_id", batchID, "generation", fenceGen, "error", unlockErr)
			}
			_ = manager.ReleaseLease(relCtx, lease)
		})
	}

	return &PayoutDispatchLease{
		BatchID:    batchID,
		Generation: fenceGen,
		Lease:      lease,
		Ctx:        leaseCtx,
		Unlock:     unlock,
	}, true, nil
}

// verifyDispatchFenceTx verifies inside tx that the worker's lease is active, uncancelled,
// and matches both resource_leases and payout_batches.dispatch_fence_generation.
func (r *PayoutRepo) verifyDispatchFenceTx(ctx context.Context, tx pgx.Tx, lease *PayoutDispatchLease) error {
	if lease == nil || lease.Ctx == nil || lease.Lease == nil {
		return domain.ErrStaleDispatchLease
	}
	if err := lease.Ctx.Err(); err != nil {
		return fmt.Errorf("%w: %v", domain.ErrStaleDispatchLease, err)
	}
	manager := NewResourceLeaseManager(r.pool)
	valid, err := manager.ValidateLeaseTx(ctx, tx, lease.Lease)
	if err != nil {
		return fmt.Errorf("validate dispatch lease: %w", err)
	}
	if !valid {
		return domain.ErrStaleDispatchLease
	}
	var owned int
	err = tx.QueryRow(ctx, `
		SELECT 1 FROM payout_batches
		WHERE id = $1
		  AND dispatch_fence_generation = $2
		  AND dispatch_lease_token = $3
		FOR UPDATE`,
		lease.BatchID, lease.Generation, lease.Lease.LeaseToken,
	).Scan(&owned)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrStaleDispatchLease
	}
	if err != nil {
		return fmt.Errorf("verify batch dispatch fence: %w", err)
	}
	return nil
}

// InitiateBatchTransferTx atomically transitions an approved batch and its pending items to 'processing'
// and enqueues a durable outbox event for asynchronous Cashfree dispatch.
func (r *PayoutRepo) InitiateBatchTransferTx(ctx context.Context, batchID uuid.UUID) (*domain.PayoutBatch, []domain.PayoutItem, error) {
	txCtx, err := resolveAppPropertyScope(ctx, r.txRole, uuid.Nil)
	if err != nil {
		return nil, nil, err
	}
	if r.pool == nil {
		return nil, nil, errors.New("database pool unavailable")
	}
	if r.outbox == nil {
		return nil, nil, errors.New("outbox repository not configured")
	}
	var (
		batch *domain.PayoutBatch
		items []domain.PayoutItem
	)
	err = withinConfiguredTx(txCtx, r.pool, r.txRole, "payout_repo:initiate_batch_transfer", func(tx pgx.Tx) error {
		var txErr error
		batch, items, txErr = r.initiateBatchTransferInTx(txCtx, tx, batchID)
		return txErr
	})
	if err != nil {
		return nil, nil, err
	}
	return batch, items, nil
}

func (r *PayoutRepo) initiateBatchTransferInTx(ctx context.Context, tx pgx.Tx, batchID uuid.UUID) (*domain.PayoutBatch, []domain.PayoutItem, error) {

	// 1. Lock batch FOR UPDATE
	row := tx.QueryRow(ctx, `
		SELECT `+batchCols+`
		FROM payout_batches
		WHERE id = $1
		FOR UPDATE`, batchID,
	)
	batch, err := scanBatch(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, domain.ErrNotFound
		}
		return nil, nil, fmt.Errorf("lock batch: %w", err)
	}

	if batch.Status != domain.BatchApproved {
		return nil, nil, fmt.Errorf("cannot initiate transfer: batch status is '%s', must be 'approved'", batch.Status)
	}

	// 2. Lock items FOR UPDATE
	rows, err := tx.Query(ctx, `
		SELECT `+itemCols+`
		FROM payout_items
		WHERE batch_id = $1
		FOR UPDATE`, batchID,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("lock batch items: %w", err)
	}
	defer rows.Close()

	var items []domain.PayoutItem
	for rows.Next() {
		it, err := scanPayoutItem(rows)
		if err != nil {
			return nil, nil, fmt.Errorf("scan item: %w", err)
		}
		if it.Status != domain.PayoutPending && it.Status != domain.PayoutProcessing {
			return nil, nil, fmt.Errorf("item %s has invalid status '%s' for batch transfer", it.ID, it.Status)
		}
		items = append(items, *it)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(items) == 0 {
		return nil, nil, errors.New("no items found in batch")
	}

	now := time.Now().UTC()

	// 3. Flip batch -> processing
	_, err = tx.Exec(ctx, `
		UPDATE payout_batches
		SET status = 'processing', updated_at = $2
		WHERE id = $1`, batchID, now,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("update batch to processing: %w", err)
	}
	batch.Status = domain.BatchProcessing
	batch.UpdatedAt = now

	// 4. Flip items -> processing
	_, err = tx.Exec(ctx, `
		UPDATE payout_items
		SET status = 'processing', updated_at = $2
		WHERE batch_id = $1`, batchID, now,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("update items to processing: %w", err)
	}
	for i := range items {
		items[i].Status = domain.PayoutProcessing
		items[i].UpdatedAt = now
	}

	// 5. Transactional outbox event enqueue
	payload, _ := json.Marshal(map[string]any{
		"batch_id": batch.ID,
	})
	outboxEvt := &domain.LedgerOutboxEvent{
		EventType:      "payout_batch_transfer",
		PropertyID:     batch.PropertyID,
		SourceID:       batch.ID,
		Payload:        payload,
		IdempotencyKey: fmt.Sprintf("payout_batch_transfer:%s", batch.ID),
		MaxAttempts:    5,
	}
	if r.outbox == nil {
		return nil, nil, errors.New("outbox repository not configured")
	}
	if err := r.outbox.InsertLedgerOutboxEventTx(ctx, tx, outboxEvt); err != nil {
		return nil, nil, fmt.Errorf("enqueue payout outbox event: %w", err)
	}

	return batch, items, nil
}

// ListStaleInFlightBatchIDs returns IDs of batches that were handed to Cashfree (processing or
// dispatch_unknown) and have not changed for at least olderThan. Used by the payout poller to
// recover from missed or ignored webhooks. Oldest first, bounded by limit.
func (r *PayoutRepo) ListStaleInFlightBatchIDs(ctx context.Context, olderThan time.Time, limit int) ([]uuid.UUID, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := r.db.Query(ctx, `
		SELECT id FROM payout_batches
		WHERE status IN ('processing', 'dispatch_unknown')
		  AND dispatch_attempt_opened_at IS NOT NULL
		  AND dispatch_review_required_at IS NULL
		  AND COALESCE(dispatch_last_reconciled_at, updated_at) < $1
		ORDER BY COALESCE(dispatch_last_reconciled_at, updated_at) ASC, updated_at ASC
		LIMIT $2`, olderThan, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// OpenBatchDispatchAttemptFenced persists the pre-dispatch marker before the Cashfree POST.
// Once open, no worker may submit again until a typed provider response proves non-acceptance.
func (r *PayoutRepo) OpenBatchDispatchAttemptFenced(ctx context.Context, lease *PayoutDispatchLease) error {
	if err := checkDispatchLeasePrecondition(lease); err != nil {
		return err
	}
	return withinConfiguredTx(ctx, r.pool, r.txRole, "payout_repo", func(tx pgx.Tx) error {
		if err := r.verifyDispatchFenceTx(ctx, tx, lease); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE payout_batches
			SET dispatch_attempt_opened_at = NOW(),
			    dispatch_attempt_count = dispatch_attempt_count + 1,
			    dispatch_reconciliation_attempts = 0,
			    dispatch_last_reconciled_at = NULL,
			    dispatch_review_required_at = NULL,
			    updated_at = NOW()
			WHERE id = $1
			  AND status = 'processing'
			  AND dispatch_attempt_opened_at IS NULL
			  AND dispatch_review_required_at IS NULL
			  AND dispatch_fence_generation = $2
			  AND dispatch_lease_token = $3`,
			lease.BatchID, lease.Generation, lease.Lease.LeaseToken,
		)
		if err != nil {
			return fmt.Errorf("open payout dispatch attempt: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrBatchDispatchAttemptAlreadyOpened
		}
		return nil
	})
}

// ClearBatchDispatchAttemptFenced clears an open attempt only after a typed provider response
// that proves the batch POST was rejected and not accepted for processing. Attempt history remains.
func (r *PayoutRepo) ClearBatchDispatchAttemptFenced(ctx context.Context, lease *PayoutDispatchLease, reason string) error {
	if err := checkDispatchLeasePrecondition(lease); err != nil {
		return err
	}
	return withinConfiguredTx(ctx, r.pool, r.txRole, "payout_repo", func(tx pgx.Tx) error {
		if err := r.verifyDispatchFenceTx(ctx, tx, lease); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE payout_batches
			SET dispatch_attempt_opened_at = NULL,
			    notes = CASE WHEN notes IS NULL OR notes = '' THEN $2 ELSE notes || '; ' || $2 END,
			    updated_at = NOW()
			WHERE id = $1
			  AND status = 'processing'
			  AND dispatch_attempt_opened_at IS NOT NULL
			  AND dispatch_fence_generation = $3
			  AND dispatch_lease_token = $4`,
			lease.BatchID, "Cashfree definitively rejected dispatch: "+reason, lease.Generation, lease.Lease.LeaseToken,
		)
		if err != nil {
			return fmt.Errorf("clear rejected payout dispatch attempt: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrBatchDispatchAttemptAlreadyOpened
		}
		return nil
	})
}

// RecordBatchDispatchReconciliationFailureFenced records one failed provider status lookup.
// After the bounded limit, it sets dispatch_review_required_at and automatic polling stops.
func (r *PayoutRepo) RecordBatchDispatchReconciliationFailureFenced(
	ctx context.Context,
	lease *PayoutDispatchLease,
	reason string,
) (bool, error) {
	if err := checkDispatchLeasePrecondition(lease); err != nil {
		return false, err
	}
	var reviewRequired bool
	err := withinConfiguredTx(ctx, r.pool, r.txRole, "payout_repo", func(tx pgx.Tx) error {
		if err := r.verifyDispatchFenceTx(ctx, tx, lease); err != nil {
			return err
		}
		var reviewAt *time.Time
		err := tx.QueryRow(ctx, `
			UPDATE payout_batches
			SET status = 'dispatch_unknown',
			    dispatch_reconciliation_attempts = LEAST(
			        dispatch_reconciliation_attempts + 1,
			        $5::smallint
			    ),
			    dispatch_last_reconciled_at = NOW(),
			    dispatch_review_required_at = CASE
			        WHEN dispatch_reconciliation_attempts + 1 >= $5::smallint
			        THEN COALESCE(dispatch_review_required_at, NOW())
			        ELSE dispatch_review_required_at
			    END,
			    notes = CASE WHEN notes IS NULL OR notes = '' THEN $2 ELSE notes || '; ' || $2 END,
			    updated_at = NOW()
			WHERE id = $1
		  AND status IN ('processing', 'dispatch_unknown')
		  AND (dispatch_attempt_opened_at IS NOT NULL OR status = 'dispatch_unknown')
		  AND dispatch_review_required_at IS NULL
		  AND dispatch_fence_generation = $3
		  AND dispatch_lease_token = $4
			RETURNING dispatch_review_required_at`,
			lease.BatchID, "Cashfree status reconciliation failed: "+reason,
			lease.Generation, lease.Lease.LeaseToken, domain.MaxPayoutDispatchReconciliationAttempts,
		).Scan(&reviewAt)
		if errors.Is(err, pgx.ErrNoRows) {
			// A review marker may already have been set by an earlier attempt.
			var existing *time.Time
			if lookupErr := tx.QueryRow(ctx, `SELECT dispatch_review_required_at FROM payout_batches WHERE id=$1`, lease.BatchID).Scan(&existing); lookupErr != nil {
				return lookupErr
			}
			reviewRequired = existing != nil
			return nil
		}
		if err != nil {
			return fmt.Errorf("record payout dispatch reconciliation failure: %w", err)
		}
		reviewRequired = reviewAt != nil
		return nil
	})
	return reviewRequired, err
}

// MarkBatchDispatchReconciliationSuccessFenced resets consecutive lookup failures after a valid
// provider status response. It does not clear the durable dispatch-attempt marker.
func (r *PayoutRepo) MarkBatchDispatchReconciliationSuccessFenced(ctx context.Context, lease *PayoutDispatchLease) error {
	if err := checkDispatchLeasePrecondition(lease); err != nil {
		return err
	}
	return withinConfiguredTx(ctx, r.pool, r.txRole, "payout_repo", func(tx pgx.Tx) error {
		if err := r.verifyDispatchFenceTx(ctx, tx, lease); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE payout_batches
			SET dispatch_reconciliation_attempts = 0,
			    dispatch_last_reconciled_at = NOW(),
			    updated_at = NOW()
			WHERE id = $1
			  AND dispatch_attempt_opened_at IS NOT NULL
			  AND dispatch_review_required_at IS NULL
			  AND dispatch_fence_generation = $2
			  AND dispatch_lease_token = $3`,
			lease.BatchID, lease.Generation, lease.Lease.LeaseToken,
		)
		if err != nil {
			return fmt.Errorf("mark payout dispatch reconciliation success: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrStaleDispatchLease
		}
		return nil
	})
}

// SetBatchDispatchUnknown sets batch status to dispatch_unknown on ambiguous 5xx or transport timeouts.
func (r *PayoutRepo) SetBatchDispatchUnknown(ctx context.Context, batchID uuid.UUID, reason string) error {
	_, err := r.db.Exec(ctx, `
		UPDATE payout_batches
		SET status = 'dispatch_unknown',
		    notes = CASE WHEN notes IS NULL OR notes = '' THEN $2 ELSE notes || '; ' || $2 END,
		    updated_at = NOW()
		WHERE id = $1`, batchID, reason,
	)
	return err
}

// checkDispatchLeasePrecondition fails fast before acquiring a DB connection if the lease is nil or cancelled.
func checkDispatchLeasePrecondition(lease *PayoutDispatchLease) error {
	if lease == nil || lease.Ctx == nil || lease.Lease == nil {
		return domain.ErrStaleDispatchLease
	}
	if err := lease.Ctx.Err(); err != nil {
		return fmt.Errorf("%w: %v", domain.ErrStaleDispatchLease, err)
	}
	return nil
}

// RecordBatchCFTransferIDFenced persists Cashfree's cf_batch_transfer_id on payout_batches
// only if the worker's dispatch lease and monotonic fencing generation remain valid (F-P2-13).
// It is idempotent when the same non-empty ID is recorded again, rejects empty/whitespace IDs,
// and rejects conflicting overwrites while distinguishing missing batches, stale fences, and conflicts.
func (r *PayoutRepo) RecordBatchCFTransferIDFenced(ctx context.Context, lease *PayoutDispatchLease, cfBatchTransferID string) error {
	if err := checkDispatchLeasePrecondition(lease); err != nil {
		return err
	}
	trimmed := strings.TrimSpace(cfBatchTransferID)
	if trimmed == "" {
		return domain.ErrInvalidCFBatchTransferID
	}
	return withinConfiguredTx(ctx, r.pool, r.txRole, "payout_repo", func(tx pgx.Tx) error {
		if err := lease.Ctx.Err(); err != nil {
			return fmt.Errorf("%w: %v", domain.ErrStaleDispatchLease, err)
		}
		manager := NewResourceLeaseManager(r.pool)
		valid, err := manager.ValidateLeaseTx(ctx, tx, lease.Lease)
		if err != nil {
			return fmt.Errorf("validate dispatch lease: %w", err)
		}
		if !valid {
			return domain.ErrStaleDispatchLease
		}

		tag, err := tx.Exec(ctx, `
			UPDATE payout_batches
			SET cf_batch_transfer_id = COALESCE(NULLIF(cf_batch_transfer_id, ''), $2),
			    updated_at = NOW()
			WHERE id = $1
			  AND dispatch_fence_generation = $3
			  AND dispatch_lease_token = $4
			  AND (
			      cf_batch_transfer_id IS NULL
			      OR cf_batch_transfer_id = ''
			      OR cf_batch_transfer_id = $2
			  )`,
			lease.BatchID, trimmed, lease.Generation, lease.Lease.LeaseToken,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			return nil
		}

		var existingCFID *string
		var gen int64
		var leaseToken *uuid.UUID
		err = tx.QueryRow(ctx, `
			SELECT cf_batch_transfer_id, dispatch_fence_generation, dispatch_lease_token
			FROM payout_batches
			WHERE id = $1
			FOR UPDATE`,
			lease.BatchID,
		).Scan(&existingCFID, &gen, &leaseToken)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("payout batch %s: %w", lease.BatchID, pgx.ErrNoRows)
			}
			return err
		}
		if gen != lease.Generation || leaseToken == nil || *leaseToken != lease.Lease.LeaseToken {
			return domain.ErrStaleDispatchLease
		}
		if existingCFID != nil && *existingCFID != "" && *existingCFID != trimmed {
			return fmt.Errorf("%w: existing=%q incoming=%q", domain.ErrCFBatchTransferIDConflict, *existingCFID, trimmed)
		}
		return domain.ErrStaleDispatchLease
	})
}

// SetBatchDispatchUnknownFenced sets batch status to dispatch_unknown only if the worker's
// dispatch lease and monotonic fencing generation remain valid.
func (r *PayoutRepo) SetBatchDispatchUnknownFenced(ctx context.Context, lease *PayoutDispatchLease, reason string) error {
	if err := checkDispatchLeasePrecondition(lease); err != nil {
		return err
	}
	return withinConfiguredTx(ctx, r.pool, r.txRole, "payout_repo", func(tx pgx.Tx) error {
		if err := r.verifyDispatchFenceTx(ctx, tx, lease); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE payout_batches
			SET status = 'dispatch_unknown',
			    notes = CASE WHEN notes IS NULL OR notes = '' THEN $2 ELSE notes || '; ' || $2 END,
			    updated_at = NOW()
			WHERE id = $1
			  AND dispatch_fence_generation = $3
			  AND dispatch_lease_token = $4`,
			lease.BatchID, reason, lease.Generation, lease.Lease.LeaseToken,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrStaleDispatchLease
		}
		return nil
	})
}

// UpdatePayoutItemStatusFenced updates a payout item's status only if the worker's
// dispatch lease and monotonic fencing generation remain valid.
func (r *PayoutRepo) UpdatePayoutItemStatusFenced(
	ctx context.Context,
	lease *PayoutDispatchLease,
	itemID uuid.UUID,
	status domain.PayoutItemStatus,
	cfTransferID, utr *string,
	settledAt *time.Time,
	failureReason *string,
) error {
	if err := checkDispatchLeasePrecondition(lease); err != nil {
		return err
	}
	return withinConfiguredTx(ctx, r.pool, r.txRole, "payout_repo", func(tx pgx.Tx) error {
		if err := r.verifyDispatchFenceTx(ctx, tx, lease); err != nil {
			return err
		}
		return r.UpdatePayoutItemStatusTx(ctx, tx, itemID, status, cfTransferID, utr, settledAt, failureReason)
	})
}

// ReconcilePayoutItemWithOutboxFenced atomically reconciles a payout item and enqueues outbox events
// only if the worker's dispatch lease and monotonic fencing generation remain valid.
func (r *PayoutRepo) ReconcilePayoutItemWithOutboxFenced(
	ctx context.Context,
	lease *PayoutDispatchLease,
	propertyID, itemID uuid.UUID,
	amountPaise int64,
	status domain.PayoutItemStatus,
	cfTransferID, utr *string,
	settledAt *time.Time,
	failureReason *string,
) error {
	if err := checkDispatchLeasePrecondition(lease); err != nil {
		return err
	}
	return withinConfiguredTx(ctx, r.pool, r.txRole, "payout_repo", func(tx pgx.Tx) error {
		if err := r.verifyDispatchFenceTx(ctx, tx, lease); err != nil {
			return err
		}
		_, err := r.ReconcilePayoutItemTx(ctx, tx, domain.PayoutReconcileParams{
			PropertyID:    propertyID,
			ItemID:        itemID,
			AmountPaise:   amountPaise,
			TargetStatus:  status,
			CFTransferID:  cfTransferID,
			UTR:           utr,
			SettledAt:     settledAt,
			FailureReason: failureReason,
			Source:        "poller:batch_reconcile",
		})
		return err
	})
}

// UpdateBatchStatusFromItemsFenced rolls up item statuses onto payout_batches only if the worker's
// dispatch lease and monotonic fencing generation remain valid.
func (r *PayoutRepo) UpdateBatchStatusFromItemsFenced(ctx context.Context, lease *PayoutDispatchLease) (*domain.PayoutBatch, error) {
	if err := checkDispatchLeasePrecondition(lease); err != nil {
		return nil, err
	}
	var updated *domain.PayoutBatch
	err := withinConfiguredTx(ctx, r.pool, r.txRole, "payout_repo", func(tx pgx.Tx) error {
		if err := r.verifyDispatchFenceTx(ctx, tx, lease); err != nil {
			return err
		}
		b, err := r.UpdateBatchStatusFromItemsTx(ctx, tx, lease.BatchID)
		if err != nil {
			return err
		}
		updated = b
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// RecordBatchRejectionObservation records a rejection event in payout batch notes
// without marking the batch failed, allowing item-level polling and reconciliation to proceed.
func (r *PayoutRepo) RecordBatchRejectionObservation(ctx context.Context, batchID uuid.UUID, reason string) error {
	_, err := r.db.Exec(ctx, `
		UPDATE payout_batches
		SET notes = CASE WHEN notes IS NULL OR notes = '' THEN $2 ELSE notes || '; ' || $2 END,
		    updated_at = NOW()
		WHERE id = $1`, batchID, reason,
	)
	return err
}

// RecordBatchIncident records a reconciliation incident (such as duplicate or unknown transfer IDs)
// in the dedicated payout_reconciliation_incidents table as well as the batch notes audit trail.
func (r *PayoutRepo) RecordBatchIncident(ctx context.Context, batchID uuid.UUID, incidentType, details string) error {
	return withinConfiguredTx(ctx, r.pool, r.txRole, "payout_repo", func(tx pgx.Tx) error {
		return r.recordBatchIncidentTx(ctx, tx, batchID, incidentType, details)
	})
}

// RecordBatchIncidentFenced records a batch-level reconciliation incident only if the worker's
// dispatch lease and monotonic fencing generation remain valid.
func (r *PayoutRepo) RecordBatchIncidentFenced(ctx context.Context, lease *PayoutDispatchLease, incidentType, details string) error {
	if err := checkDispatchLeasePrecondition(lease); err != nil {
		return err
	}
	return withinConfiguredTx(ctx, r.pool, r.txRole, "payout_repo", func(tx pgx.Tx) error {
		if err := r.verifyDispatchFenceTx(ctx, tx, lease); err != nil {
			return err
		}
		return r.recordBatchIncidentTx(ctx, tx, lease.BatchID, incidentType, details)
	})
}

func (r *PayoutRepo) recordBatchIncidentTx(ctx context.Context, tx pgx.Tx, batchID uuid.UUID, incidentType, details string) error {
	_, err := r.recordBatchIncidentTxWithStatus(ctx, tx, batchID, incidentType, details)
	return err
}

func (r *PayoutRepo) recordBatchIncidentTxWithStatus(ctx context.Context, tx pgx.Tx, batchID uuid.UUID, incidentType, details string) (bool, error) {
	fpRaw := fmt.Sprintf("%s:%s:%s", batchID, incidentType, details)
	fp := fmt.Sprintf("%x", sha256.Sum256([]byte(fpRaw)))
	incidentMsg := fmt.Sprintf("RECONCILIATION_INCIDENT [%s]: %s", incidentType, details)

	var inserted bool
	err := tx.QueryRow(ctx, `
		INSERT INTO payout_reconciliation_incidents (
			fingerprint, incident_type, batch_id, details,
			occurrence_count, status, first_seen_at, last_seen_at
		) VALUES ($1, $2, $3, $4, 1, 'open', NOW(), NOW())
		ON CONFLICT (fingerprint) DO UPDATE SET
			occurrence_count = payout_reconciliation_incidents.occurrence_count + 1,
			details = EXCLUDED.details,
			last_seen_at = EXCLUDED.last_seen_at
		RETURNING (xmax = 0)
	`, fp, incidentType, batchID, details).Scan(&inserted)
	if err != nil {
		return false, fmt.Errorf("payout repo: insert batch incident: %w", err)
	}

	tagBatch, err := tx.Exec(ctx, `
		UPDATE payout_batches
		SET notes = CASE
			WHEN notes IS NULL OR notes = '' THEN $2
			WHEN position($2 in notes) > 0 THEN notes
			ELSE notes || ' | ' || $2
		    END,
		    updated_at = NOW()
		WHERE id = $1`, batchID, incidentMsg,
	)
	if err != nil {
		return false, fmt.Errorf("payout repo: record batch incident: %w", err)
	}
	if tagBatch.RowsAffected() == 0 {
		return false, fmt.Errorf("payout repo: record batch incident: batch %s not found or update blocked by rls", batchID)
	}
	return inserted, nil
}

// RecordBulkBatchRejectionAtomic resolves the batch's property under isolated
// pgapp_platform_ops scope, then switches to a strictly property-scoped pgapp_app
// transaction to record the reconciliation incident, batch note, and outbox event.
func (r *PayoutRepo) RecordBulkBatchRejectionAtomic(ctx context.Context, batchID uuid.UUID, incidentType, details string, outboxPayload []byte) error {
	var propID uuid.UUID
	if err := WithinPlatformOpsTx(ctx, r.platformOpsPoolOrPool(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT property_id FROM payout_batches WHERE id = $1`, batchID).Scan(&propID); err != nil {
			return fmt.Errorf("payout repo: load bulk rejected batch %s: %w", batchID, err)
		}
		return nil
	}); err != nil {
		return err
	}

	return WithinPropertyTx(ctx, r.pool, propID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM payout_batches WHERE id = $1 FOR UPDATE`, batchID); err != nil {
			return fmt.Errorf("payout repo: lock bulk rejected batch %s: %w", batchID, err)
		}

		inserted, err := r.recordBatchIncidentTxWithStatus(ctx, tx, batchID, incidentType, details)
		if err != nil {
			return err
		}
		if inserted && len(outboxPayload) > 0 {
			if _, err := tx.Exec(ctx, `
				INSERT INTO outbox_events (event_type, property_id, payload)
				VALUES ($1, $2, $3)`,
				string(domain.EvtPayoutBatchRejected), propID, json.RawMessage(outboxPayload),
			); err != nil {
				return fmt.Errorf("payout repo: insert bulk rejection outbox: %w", err)
			}
		}
		return nil
	})
}

// RecordItemIncident records a granular item-level reconciliation incident (e.g. mismatched or empty transfer ID)
// into payout_reconciliation_incidents and the batch notes audit trail.
func (r *PayoutRepo) RecordItemIncident(
	ctx context.Context,
	batchID, itemID uuid.UUID,
	incidentType, expectedTransferID, receivedTransferID, details string,
) error {
	return withinConfiguredTx(ctx, r.pool, r.txRole, "payout_repo", func(tx pgx.Tx) error {
		return r.recordItemIncidentTx(ctx, tx, batchID, itemID, incidentType, expectedTransferID, receivedTransferID, details)
	})
}

// RecordItemIncidentFenced records an item-level reconciliation incident only if the worker's
// dispatch lease and monotonic fencing generation remain valid.
func (r *PayoutRepo) RecordItemIncidentFenced(
	ctx context.Context,
	lease *PayoutDispatchLease,
	itemID uuid.UUID,
	incidentType, expectedTransferID, receivedTransferID, details string,
) error {
	if err := checkDispatchLeasePrecondition(lease); err != nil {
		return err
	}
	return withinConfiguredTx(ctx, r.pool, r.txRole, "payout_repo", func(tx pgx.Tx) error {
		if err := r.verifyDispatchFenceTx(ctx, tx, lease); err != nil {
			return err
		}
		return r.recordItemIncidentTx(ctx, tx, lease.BatchID, itemID, incidentType, expectedTransferID, receivedTransferID, details)
	})
}

func (r *PayoutRepo) recordItemIncidentTx(
	ctx context.Context,
	tx pgx.Tx,
	batchID, itemID uuid.UUID,
	incidentType, expectedTransferID, receivedTransferID, details string,
) error {
	fpRaw := fmt.Sprintf("%s:%s:%s:%s:%s", batchID, itemID, incidentType, expectedTransferID, receivedTransferID)
	fp := fmt.Sprintf("%x", sha256.Sum256([]byte(fpRaw)))
	incidentMsg := fmt.Sprintf("RECONCILIATION_ITEM_INCIDENT [%s] item %s: %s", incidentType, itemID, details)

	tagInc, err := tx.Exec(ctx, `
		INSERT INTO payout_reconciliation_incidents (
			fingerprint, incident_type, batch_id, payout_item_id,
			expected_transfer_id, received_transfer_id, details,
			occurrence_count, status, first_seen_at, last_seen_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, 1, 'open', NOW(), NOW())
		ON CONFLICT (fingerprint) DO UPDATE SET
			occurrence_count = payout_reconciliation_incidents.occurrence_count + 1,
			details = EXCLUDED.details,
			last_seen_at = EXCLUDED.last_seen_at
	`, fp, incidentType, batchID, itemID, expectedTransferID, receivedTransferID, details)
	if err != nil {
		return fmt.Errorf("payout repo: insert item incident: %w", err)
	}
	if tagInc.RowsAffected() == 0 {
		return fmt.Errorf("payout repo: insert item incident: zero rows affected")
	}

	tagBatch, err := tx.Exec(ctx, `
		UPDATE payout_batches
		SET notes = CASE
			WHEN notes IS NULL OR notes = '' THEN $2
			WHEN position($2 in notes) > 0 THEN notes
			ELSE notes || ' | ' || $2
		    END,
		    updated_at = NOW()
		WHERE id = $1`, batchID, incidentMsg,
	)
	if err != nil {
		return fmt.Errorf("payout repo: record item incident: %w", err)
	}
	if tagBatch.RowsAffected() == 0 {
		return fmt.Errorf("payout repo: record item incident: batch %s not found or update blocked by rls", batchID)
	}
	return nil
}

// SetBatchFailed sets batch status to failed on definitive rejections (e.g. manual operator intervention).
func (r *PayoutRepo) SetBatchFailed(ctx context.Context, batchID uuid.UUID, reason string) error {
	_, err := r.db.Exec(ctx, `
		UPDATE payout_batches
		SET status = 'failed',
		    notes = CASE WHEN notes IS NULL OR notes = '' THEN $2 ELSE notes || '; ' || $2 END,
		    updated_at = NOW()
		WHERE id = $1`, batchID, reason,
	)
	return err
}

// UpdatePayoutItemStatusTx updates status, UTR, settled_at, and failure reason on a payout item.
func (r *PayoutRepo) UpdatePayoutItemStatusTx(
	ctx context.Context,
	tx pgx.Tx,
	itemID uuid.UUID,
	status domain.PayoutItemStatus,
	cfTransferID *string,
	utr *string,
	settledAt *time.Time,
	failureReason *string,
) error {
	var runner DBTX = r.db
	if tx != nil {
		runner = tx
	}
	_, err := runner.Exec(ctx, `
		UPDATE payout_items
		SET status = CASE
		        -- Terminal immutable states: once succeeded, only allow reversal
		        WHEN status = 'succeeded' AND $2 != 'reversed' THEN status
		        WHEN status = 'reversed' THEN status
		        -- Do not allow acknowledged/processing or late success to downgrade/overwrite terminal failure/rejection
		        WHEN status IN ('failed', 'rejected', 'retriable_failed') AND $2 = 'processing' THEN status
		        WHEN status IN ('failed', 'rejected', 'retriable_failed') AND $2 = 'succeeded' THEN status
		        ELSE $2
		    END,
		    cf_transfer_id = COALESCE($3, cf_transfer_id),
		    utr = COALESCE($4, utr),
		    settled_at = COALESCE($5, settled_at),
		    failure_reason = CASE
		        WHEN status IN ('succeeded', 'reversed') AND $2 != 'reversed' THEN failure_reason
		        ELSE COALESCE($6, failure_reason)
		    END,
		    updated_at = NOW()
		WHERE id = $1`,
		itemID, status, cfTransferID, utr, settledAt, failureReason,
	)
	return err
}

// ReconcilePayoutItemTx locks the payout item row, evaluates the monotonic transition table,
// updates the item and batch rollup only when accepted, and inserts any required ledger outbox
// events in the exact same transaction. Rejected transitions record a batch incident for
// reconciliation and emit zero ledger outbox events.
func (r *PayoutRepo) ReconcilePayoutItemTx(
	ctx context.Context,
	tx pgx.Tx,
	params domain.PayoutReconcileParams,
) (*domain.PayoutReconcileResult, error) {
	if tx == nil {
		return nil, fmt.Errorf("reconcile payout item tx: transaction is required")
	}

	var priorStatus domain.PayoutItemStatus
	var batchID *uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT status, batch_id FROM payout_items WHERE id = $1 FOR UPDATE`, params.ItemID).Scan(&priorStatus, &batchID); err != nil {
		return nil, fmt.Errorf("lock payout item %s: %w", params.ItemID, err)
	}

	decision := domain.EvaluatePayoutTransition(priorStatus, params.TargetStatus)
	res := &domain.PayoutReconcileResult{
		PriorStatus: priorStatus,
		NewStatus:   priorStatus,
		NoOp:        decision.NoOp,
		Conflict:    decision.Conflict,
	}

	if decision.NoOp {
		return res, nil
	}

	if decision.Conflict {
		if batchID != nil {
			source := params.Source
			if source == "" {
				source = "reconciler"
			}
			incidentMsg := fmt.Sprintf("contradictory payout event (%s): local=%s incoming=%s item=%s", source, priorStatus, params.TargetStatus, params.ItemID)
			if _, incErr := tx.Exec(ctx, `
				UPDATE payout_batches
				SET notes = CASE WHEN notes IS NULL OR notes = '' THEN $2 ELSE notes || '; ' || $2 END,
				    updated_at = NOW()
				WHERE id = $1`, *batchID, incidentMsg,
			); incErr != nil {
				return nil, fmt.Errorf("record payout conflict incident: %w", incErr)
			}
		}
		return res, nil
	}

	if err := r.UpdatePayoutItemStatusTx(ctx, tx, params.ItemID, params.TargetStatus, params.CFTransferID, params.UTR, params.SettledAt, params.FailureReason); err != nil {
		return nil, err
	}
	res.Committed = true
	res.NewStatus = params.TargetStatus

	occurredAt := time.Now().UTC()
	if params.SettledAt != nil && !params.SettledAt.IsZero() {
		occurredAt = *params.SettledAt
	}

	if r.outbox != nil && params.PropertyID != uuid.Nil && params.AmountPaise > 0 {
		if decision.EnqueueSettlement {
			payload, mErr := json.Marshal(domain.PayoutSettlementMirrorPayload{
				PropertyID:   params.PropertyID,
				PayoutItemID: params.ItemID,
				AmountPaise:  params.AmountPaise,
				OccurredAt:   occurredAt,
			})
			if mErr != nil {
				return nil, fmt.Errorf("marshal payout settlement payload: %w", mErr)
			}
			outboxEvt := &domain.LedgerOutboxEvent{
				EventType:      domain.LedgerOutboxPayoutSettlement,
				PropertyID:     params.PropertyID,
				SourceID:       params.ItemID,
				Payload:        payload,
				IdempotencyKey: fmt.Sprintf("payout_settled:%s", params.ItemID),
				MaxAttempts:    5,
			}
			if err := r.outbox.InsertLedgerOutboxEventTx(ctx, tx, outboxEvt); err != nil {
				return nil, fmt.Errorf("insert payout settlement outbox event: %w", err)
			}
			res.EnqueuedSettlement = true
		}

		if decision.EnqueueReversal {
			payload, mErr := json.Marshal(domain.PayoutReversalMirrorPayload{
				PropertyID:   params.PropertyID,
				PayoutItemID: params.ItemID,
				AmountPaise:  params.AmountPaise,
				OccurredAt:   occurredAt,
			})
			if mErr != nil {
				return nil, fmt.Errorf("marshal payout reversal payload: %w", mErr)
			}
			outboxEvt := &domain.LedgerOutboxEvent{
				EventType:      domain.LedgerOutboxPayoutReversal,
				PropertyID:     params.PropertyID,
				SourceID:       params.ItemID,
				Payload:        payload,
				IdempotencyKey: fmt.Sprintf("payout_reversed:%s", params.ItemID),
				MaxAttempts:    5,
			}
			if err := r.outbox.InsertLedgerOutboxEventTx(ctx, tx, outboxEvt); err != nil {
				return nil, fmt.Errorf("insert payout reversal outbox event: %w", err)
			}
			res.EnqueuedReversal = true
		}
	}

	if batchID != nil {
		if _, rollErr := r.UpdateBatchStatusFromItemsTx(ctx, tx, *batchID); rollErr != nil {
			return nil, fmt.Errorf("roll up batch status %s: %w", *batchID, rollErr)
		}
	}

	return res, nil
}

// ReconcilePayoutItemWithOutbox atomically transitions a payout item status and, only if the
// transition is accepted, enqueues the double-entry financial ledger outbox event(s).
func (r *PayoutRepo) ReconcilePayoutItemWithOutbox(
	ctx context.Context,
	propertyID uuid.UUID,
	itemID uuid.UUID,
	amountPaise int64,
	status domain.PayoutItemStatus,
	cfTransferID *string,
	utr *string,
	settledAt *time.Time,
	failureReason *string,
) error {
	txCtx, err := resolveAppPropertyScope(ctx, r.txRole, propertyID)
	if err != nil {
		return err
	}
	if r.pool == nil {
		return r.UpdatePayoutItemStatusTx(txCtx, nil, itemID, status, cfTransferID, utr, settledAt, failureReason)
	}

	return withinConfiguredTx(txCtx, r.pool, r.txRole, "payout_repo:reconcile_payout_item", func(tx pgx.Tx) error {
		_, txErr := r.ReconcilePayoutItemTx(txCtx, tx, domain.PayoutReconcileParams{
			PropertyID:    propertyID,
			ItemID:        itemID,
			AmountPaise:   amountPaise,
			TargetStatus:  status,
			CFTransferID:  cfTransferID,
			UTR:           utr,
			SettledAt:     settledAt,
			FailureReason: failureReason,
			Source:        "poller:batch_reconcile",
		})
		return txErr
	})
}

// UpdateBatchStatusFromItemsTx evaluates all items in a batch and transitions the batch status.
//
// Rules:
// - All items succeeded -> 'completed'
// - All items failed/rejected -> 'failed'
// - Mixed terminal outcomes -> 'partially_failed'
// - Any item in-flight (pending, processing, cashfree_approval_pending, retriable_failed) -> 'processing'
func (r *PayoutRepo) UpdateBatchStatusFromItemsTx(ctx context.Context, tx pgx.Tx, batchID uuid.UUID) (*domain.PayoutBatch, error) {
	var runner DBTX = r.db
	if tx != nil {
		runner = tx
	}

	// Serialize concurrent roll-ups for the same batch to prevent race conditions.
	var lockedBatchID uuid.UUID
	if err := runner.QueryRow(ctx, `SELECT id FROM payout_batches WHERE id = $1 FOR UPDATE`, batchID).Scan(&lockedBatchID); err != nil {
		return nil, fmt.Errorf("lock payout batch %s: %w", batchID, err)
	}

	rows, err := runner.Query(ctx, `SELECT status FROM payout_items WHERE batch_id = $1`, batchID)
	if err != nil {
		return nil, fmt.Errorf("query item statuses: %w", err)
	}
	defer rows.Close()

	var (
		totalCount     int
		succeededCount int
		failedCount    int
		inFlightCount  int
	)

	for rows.Next() {
		var st domain.PayoutItemStatus
		if err := rows.Scan(&st); err != nil {
			return nil, err
		}
		totalCount++
		switch st {
		case domain.PayoutSucceeded:
			succeededCount++
		case domain.PayoutFailed, domain.PayoutRejected, domain.PayoutRetriableFailed,
			domain.PayoutReversed, domain.PayoutCancelled:
			failedCount++
		default:
			inFlightCount++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if totalCount == 0 {
		return nil, errors.New("batch has no items")
	}

	var newStatus domain.PayoutBatchStatus
	if inFlightCount > 0 {
		newStatus = domain.BatchProcessing
	} else if succeededCount == totalCount {
		newStatus = domain.BatchCompleted
	} else if failedCount == totalCount {
		newStatus = domain.BatchFailed
	} else {
		newStatus = domain.BatchPartiallyFailed
	}

	row := runner.QueryRow(ctx, `
		UPDATE payout_batches
		SET status = $2, updated_at = NOW()
		WHERE id = $1
		RETURNING `+batchCols,
		batchID, newStatus,
	)
	return scanBatch(row)
}

type SettleDepartureParams struct {
	DepartureID       uuid.UUID
	ActualVacateDate  time.Time
	ProratedRentPaise int64      // Contractual prorated rent for departure cycle
	PayeeID           *uuid.UUID // Required if net_refund_paise > 0 and SettlementMode != "offline_cash"
	SettlementMode    string     // "payout" (default) or "offline_cash"
	Notes             *string
}

type SettleDepartureResult struct {
	Departure                  *domain.TenantDeparture
	Due                        *domain.Due
	PayoutItem                 *domain.PayoutItem
	DueAdjustments             []domain.DepartureDueAdjustment
	InternalPaymentID          *uuid.UUID
	OutstandingDuesNettedPaise int64
	UnusedRentRefundPaise      int64
	ProratedRentOwedPaise      int64
	DeductionsPaise            int64
	NetRefundPaise             int64
	ReceivableBalancePaise     int64
}

// SettleDepartureUnderLock settles a tenant departure respecting the 15-step topological lock order:
// 1. tenants
// 3. dues
// 6. payments (if internal deposit offset)
// 7. payment_allocations (via trigger)
// 10. tenant_departures
// 11. departure_deductions
// 12. departure_due_adjustments
// 13. payout_payees
// 15. payout_items
func (r *PayoutRepo) SettleDepartureUnderLock(ctx context.Context, params SettleDepartureParams) (*SettleDepartureResult, error) {
	if params.ProratedRentPaise < 0 {
		return nil, errors.New("prorated_rent_paise must be non-negative")
	}
	// Unlocked read to resolve tenant_id and property_id
	var tenantID, propertyID uuid.UUID
	err := r.db.QueryRow(ctx, `SELECT tenant_id, property_id FROM tenant_departures WHERE id = $1`, params.DepartureID).Scan(&tenantID, &propertyID)
	if err != nil {
		return nil, fmt.Errorf("lookup departure: %w", err)
	}

	txCtx, err := resolveAppPropertyScope(ctx, r.txRole, propertyID)
	if err != nil {
		return nil, err
	}

	var out *settleDepartureTxOut
	err = withinConfiguredTx(txCtx, r.pool, r.txRole, "payout_repo:settle_departure", func(tx pgx.Tx) error {
		var txErr error
		out, txErr = r.settleDepartureTx(txCtx, tx, params, tenantID, propertyID)
		return txErr
	})
	if err != nil {
		return nil, err
	}

	// Post balanced financial mirror journals (inline fast path, strictly after commit)
	if r.mirrorer != nil {
		if err := r.mirrorer.MirrorDepartureSettlement(
			txCtx,
			out.result.Departure.PropertyID, out.result.Departure.ID,
			out.result.Departure.DepositAmountPaise,
			out.result.UnusedRentRefundPaise,
			out.result.DeductionsPaise,
			out.result.NetRefundPaise,
			out.result.OutstandingDuesNettedPaise,
			out.result.ReceivableBalancePaise,
			out.now,
		); err != nil {
			slog.Warn("inline departure settlement mirror deferred to ledger outbox processor",
				"departure_id", out.result.Departure.ID,
				"err", err,
			)
		} else if r.outbox != nil && out.outboxEvt != nil {
			r.markOutboxProcessed(txCtx, out.outboxEvt.IdempotencyKey)
		}
	}

	return out.result, nil
}

type settleDepartureTxOut struct {
	result    *SettleDepartureResult
	outboxEvt *domain.LedgerOutboxEvent
	now       time.Time
}

func (r *PayoutRepo) settleDepartureTx(
	ctx context.Context,
	tx pgx.Tx,
	params SettleDepartureParams,
	tenantID, propertyID uuid.UUID,
) (*settleDepartureTxOut, error) {
	var err error

	// Acquire the same advisory lock as SettleDepositAtomic BEFORE locking tenants/dues
	// to prevent AB-BA deadlocks and cross-path double release of the deposit (C5-08).
	depositLockKey := fmt.Sprintf("deposit-settlement:%s", tenantID)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, depositLockKey); err != nil {
		return nil, fmt.Errorf("acquire deposit settlement advisory lock: %w", err)
	}

	// Step 1: Lock tenant
	var tStatus string
	err = tx.QueryRow(ctx, `SELECT status FROM tenants WHERE id = $1 FOR UPDATE`, tenantID).Scan(&tStatus)
	if err != nil {
		return nil, fmt.Errorf("lock tenant: %w", err)
	}
	if tStatus == "vacated" {
		return nil, errors.New("tenant is already vacated")
	}

	var depositAlreadySettled bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM deposit_settlements
			WHERE tenant_id = $1 AND status IN ('settling', 'settled')
		)`, tenantID).Scan(&depositAlreadySettled); err != nil {
		return nil, fmt.Errorf("check existing deposit settlement: %w", err)
	}
	if depositAlreadySettled {
		return nil, ErrDepositAlreadySettled
	}

	// Step 3: Lock all dues for this tenant
	rows, err := tx.Query(ctx, `
		SELECT id, due_code, tenant_id, property_id, kind, amount, original_amount,
		       contractual_ceiling_paise, period_start, period_end, due_date, status,
		       paid_at, created_at, updated_at
		FROM dues
		WHERE tenant_id = $1
		ORDER BY due_date ASC, id ASC FOR UPDATE`, tenantID,
	)
	if err != nil {
		return nil, fmt.Errorf("lock dues: %w", err)
	}
	var lockedDues []domain.Due
	for rows.Next() {
		var d domain.Due
		if err := rows.Scan(
			&d.ID, &d.DueCode, &d.TenantID, &d.PropertyID, &d.Kind, &d.Amount, &d.OriginalAmount,
			&d.ContractualCeilingPaise, &d.PeriodStart, &d.PeriodEnd, &d.DueDate, &d.Status,
			&d.PaidAt, &d.CreatedAt, &d.UpdatedAt,
		); err != nil {
			rows.Close()
			return nil, err
		}
		lockedDues = append(lockedDues, d)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate locked dues: %w", err)
	}
	rows.Close()

	// Step 10: Lock departure
	var dep domain.TenantDeparture
	err = tx.QueryRow(ctx, `
		SELECT `+departureCols+`
		FROM tenant_departures
		WHERE id = $1 FOR UPDATE`, params.DepartureID,
	).Scan(
		&dep.ID, &dep.TenantID, &dep.PropertyID, &dep.NoticeGivenAt, &dep.PlannedVacateDate,
		&dep.ActualVacateDate, &dep.InspectedAt, &dep.SLADeadlineAt, &dep.DepositAmountPaise,
		&dep.UnusedRentRefundPaise, &dep.ProratedRentOwedPaise, &dep.OutstandingDuesNettedPaise,
		&dep.DeductionsPaise, &dep.NetRefundPaise, &dep.ReceivableBalancePaise, &dep.Status,
		&dep.Notes, &dep.SettlementMode, &dep.CashReceiptRef, &dep.CashDisbursedAt, &dep.CashDisbursedBy,
		&dep.CreatedAt, &dep.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("lock departure: %w", err)
	}
	if dep.Status != domain.DeparturePending && dep.Status != domain.DepartureInspected {
		return nil, fmt.Errorf("departure in status '%s' cannot be settled", dep.Status)
	}

	// Step 11: Lock departure deductions
	dedRows, err := tx.Query(ctx, `
		SELECT id, departure_id, description, amount_paise, evidence_photo_key, status, tenant_acknowledged_at, created_at
		FROM departure_deductions
		WHERE departure_id = $1 FOR UPDATE`, params.DepartureID,
	)
	if err != nil {
		return nil, fmt.Errorf("lock deductions: %w", err)
	}
	var totalDeductions int64
	for dedRows.Next() {
		var d domain.DepartureDeduction
		if err := dedRows.Scan(&d.ID, &d.DepartureID, &d.Description, &d.AmountPaise, &d.EvidencePhotoKey, &d.Status, &d.TenantAcknowledgedAt, &d.CreatedAt); err != nil {
			dedRows.Close()
			return nil, err
		}
		if d.Status != domain.DeductionWaived {
			totalDeductions += d.AmountPaise
		}
	}
	if err := dedRows.Err(); err != nil {
		dedRows.Close()
		return nil, fmt.Errorf("iterate departure deductions: %w", err)
	}
	dedRows.Close()

	// Identify departure cycle rent due
	var cycleDue *domain.Due
	for i := range lockedDues {
		d := &lockedDues[i]
		if d.Kind == domain.DueKindRent {
			if (!d.PeriodStart.After(params.ActualVacateDate)) && (!d.PeriodEnd.Before(params.ActualVacateDate)) {
				cycleDue = d
				break
			}
		}
	}
	if cycleDue == nil {
		for i := len(lockedDues) - 1; i >= 0; i-- {
			if lockedDues[i].Kind == domain.DueKindRent {
				cycleDue = &lockedDues[i]
				break
			}
		}
	}

	// Calculate net paid on cycleDue
	var netPaid int64
	if cycleDue != nil {
		err = tx.QueryRow(ctx, `
			SELECT COALESCE((SELECT SUM(amount_paise) FROM payment_allocations WHERE due_id = $1 AND NOT EXISTS (SELECT 1 FROM financial_corrections fc WHERE fc.original_payment_id = payment_allocations.payment_id)), 0)
			     - COALESCE((SELECT SUM(ra.amount_paise) FROM refund_allocations ra 
			                 JOIN gateway_refunds gr ON gr.id = ra.refund_id 
			                 WHERE ra.due_id = $1 AND gr.status = 'succeeded'), 0)
			     - COALESCE((SELECT SUM(amount_paise) FROM departure_due_adjustments WHERE due_id = $1), 0)
		`, cycleDue.ID).Scan(&netPaid)
		if err != nil {
			return nil, fmt.Errorf("get net paid for due: %w", err)
		}
	}

	proratedRentPaise := params.ProratedRentPaise

	var (
		unusedRentRefundPaise      int64
		proratedRentOwedPaise      int64
		outstandingDuesNettedPaise int64
		internalPaymentID          *uuid.UUID
		dueAdjustments             []domain.DepartureDueAdjustment
	)

	now := time.Now().UTC()

	if cycleDue != nil {
		ceiling := proratedRentPaise
		cycleDue.ContractualCeilingPaise = &ceiling

		if netPaid < proratedRentPaise {
			// Scenario 1 & 3b: Tenant paid less than prorated rent
			shortfall := proratedRentPaise - netPaid
			proratedRentOwedPaise = shortfall
			unusedRentRefundPaise = 0
			outstandingDuesNettedPaise += shortfall

			// Step 6 & 7: Insert internal deposit offset payment
			var pid uuid.UUID
			err = tx.QueryRow(ctx, `
				INSERT INTO payments (
					tenant_id, property_id, due_id, amount, matched_by, provider, raw_note, is_unapplied, payer_type, matched_at, created_at
				) VALUES ($1, $2, $3, $4, 'deposit_netting', 'internal', 'Settled via departure deposit deduction', false, 'tenant', $5, $5)
				RETURNING id`,
				tenantID, cycleDue.PropertyID, cycleDue.ID, shortfall, now,
			).Scan(&pid)
			if err != nil {
				return nil, fmt.Errorf("insert internal payment: %w", err)
			}
			internalPaymentID = &pid

			// SSoT status derivation
			newNetPaid := netPaid + shortfall
			newStatus, newAmount := domain.RecomputeDueStatusMath(newNetPaid, ceiling)
			cycleDue.Status = newStatus
			cycleDue.Amount = newAmount
			cycleDue.PaidAt = &now

			_, err = tx.Exec(ctx, `
				UPDATE dues
				SET contractual_ceiling_paise = $2,
					status = $3,
					amount = $4,
					paid_at = $5,
					updated_at = $5
				WHERE id = $1`,
				cycleDue.ID, cycleDue.ContractualCeilingPaise, cycleDue.Status, cycleDue.Amount, now,
			)
			if err != nil {
				return nil, fmt.Errorf("update due: %w", err)
			}

		} else if netPaid > proratedRentPaise {
			// Scenario 2 & 3: Tenant prepaid more than prorated rent
			excess := netPaid - proratedRentPaise
			unusedRentRefundPaise = excess
			proratedRentOwedPaise = 0

			// Step 12: Insert into departure_due_adjustments
			adj := domain.DepartureDueAdjustment{
				DepartureID:    params.DepartureID,
				DueID:          cycleDue.ID,
				AmountPaise:    excess,
				AdjustmentType: "unused_rent_reversal",
				CreatedAt:      now,
			}
			err = tx.QueryRow(ctx, `
				INSERT INTO departure_due_adjustments (departure_id, due_id, amount_paise, adjustment_type, created_at)
				VALUES ($1, $2, $3, $4, $5)
				RETURNING id`,
				adj.DepartureID, adj.DueID, adj.AmountPaise, adj.AdjustmentType, adj.CreatedAt,
			).Scan(&adj.ID)
			if err != nil {
				return nil, fmt.Errorf("insert due adjustment: %w", err)
			}
			dueAdjustments = append(dueAdjustments, adj)

			// SSoT status derivation
			newNetPaid := netPaid - excess
			newStatus, newAmount := domain.RecomputeDueStatusMath(newNetPaid, ceiling)
			cycleDue.Status = newStatus
			cycleDue.Amount = newAmount

			_, err = tx.Exec(ctx, `
				UPDATE dues
				SET contractual_ceiling_paise = $2,
					status = $3,
					amount = $4,
					updated_at = $5
				WHERE id = $1`,
				cycleDue.ID, cycleDue.ContractualCeilingPaise, cycleDue.Status, cycleDue.Amount, now,
			)
			if err != nil {
				return nil, fmt.Errorf("update due: %w", err)
			}

		} else {
			// Exact match
			proratedRentOwedPaise = 0
			unusedRentRefundPaise = 0

			newStatus, newAmount := domain.RecomputeDueStatusMath(netPaid, ceiling)
			cycleDue.Status = newStatus
			cycleDue.Amount = newAmount

			_, err = tx.Exec(ctx, `
				UPDATE dues
				SET contractual_ceiling_paise = $2,
					status = $3,
					amount = $4,
					updated_at = $5
				WHERE id = $1`,
				cycleDue.ID, cycleDue.ContractualCeilingPaise, cycleDue.Status, cycleDue.Amount, now,
			)
			if err != nil {
				return nil, fmt.Errorf("update due: %w", err)
			}
		}
	}

	// Net any other open dues from deposit
	for i := range lockedDues {
		d := &lockedDues[i]
		if cycleDue != nil && d.ID == cycleDue.ID {
			continue
		}
		if d.Status == domain.DueStatusPending || d.Status == domain.DueStatusPartial {
			unpaid := int64(d.Amount)
			if unpaid > 0 {
				outstandingDuesNettedPaise += unpaid
				var pid uuid.UUID
				err = tx.QueryRow(ctx, `
					INSERT INTO payments (
						tenant_id, property_id, due_id, amount, matched_by, provider, raw_note, is_unapplied, payer_type, matched_at, created_at
					) VALUES ($1, $2, $3, $4, 'deposit_netting', 'internal', 'Settled via departure deposit deduction', false, 'tenant', $5, $5)
					RETURNING id`,
					tenantID, d.PropertyID, d.ID, unpaid, now,
				).Scan(&pid)
				if err != nil {
					return nil, fmt.Errorf("insert internal payment for open due %s: %w", d.ID, err)
				}
				d.Status = domain.DueStatusPaid
				d.Amount = 0
				d.PaidAt = &now
				_, err = tx.Exec(ctx, `
					UPDATE dues SET status = 'paid', amount = 0, paid_at = $2, updated_at = $2 WHERE id = $1`,
					d.ID, now,
				)
				if err != nil {
					return nil, fmt.Errorf("update open due %s: %w", d.ID, err)
				}
			}
		}
	}

	// Net refund calculation
	totalCredits := dep.DepositAmountPaise + unusedRentRefundPaise
	totalDebits := outstandingDuesNettedPaise + totalDeductions

	var netRefundPaise int64
	var receivableBalancePaise int64
	if totalCredits >= totalDebits {
		netRefundPaise = totalCredits - totalDebits
		receivableBalancePaise = 0
	} else {
		netRefundPaise = 0
		receivableBalancePaise = totalDebits - totalCredits
	}

	mode := strings.TrimSpace(params.SettlementMode)
	if mode == "" {
		mode = "payout"
	}
	if mode != "payout" && mode != "offline_cash" {
		return nil, fmt.Errorf("invalid settlement_mode: must be 'payout' or 'offline_cash'")
	}
	dep.SettlementMode = mode

	// Step 13 & 15: payout_payees & payout_items
	var payoutItem *domain.PayoutItem
	if netRefundPaise > 0 {
		if dep.SettlementMode == "offline_cash" {
			// Two-step cash return: liability is credited to refund_payable by MirrorDepartureSettlement.
			// No payout_items row created; physical cash disbursal occurs via DisburseDepartureCashUnderLock.
		} else {
			if params.PayeeID == nil {
				return nil, errors.New("payee_id is required for deposit refund payout")
			}
			targetPayeeID := *params.PayeeID

			// Step 13: Lock payout_payee and verify property ownership and tenant binding
			payeePtr, err := scanPayee(tx.QueryRow(ctx, `
				SELECT `+payeeCols+`
				FROM payout_payees
				WHERE id = $1 AND property_id = $2
				FOR UPDATE`, targetPayeeID, propertyID,
			))
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, fmt.Errorf("payee %s does not belong to property %s: %w", targetPayeeID, propertyID, domain.ErrForbidden)
			}
			if err != nil {
				return nil, fmt.Errorf("lock payee %s: %w", targetPayeeID, err)
			}
			payee := *payeePtr
			if payee.TenantID == nil || *payee.TenantID != dep.TenantID {
				return nil, fmt.Errorf("payee %s does not belong to tenant %s: %w", targetPayeeID, dep.TenantID, domain.ErrForbidden)
			}
			if !payee.IsVerified || payee.VerificationStatus != domain.PayeeVerificationProviderVerified {
				return nil, fmt.Errorf("payee %s is not provider verified (status: %s)", targetPayeeID, payee.VerificationStatus)
			}
			if payee.PayeeType != domain.PayeeTypeTenantDeposit && payee.PayeeType != domain.PayeeTypeGuardianDeposit {
				return nil, fmt.Errorf("payee %s has invalid payee_type %s for deposit refund", targetPayeeID, payee.PayeeType)
			}

			// Step 15: Insert unbatched payout item
			refNum := fmt.Sprintf("dep_%s", strings.ReplaceAll(dep.ID.String(), "-", ""))
			periodLabel := fmt.Sprintf("dep_%s", params.ActualVacateDate.Format("2006_01"))
			it := domain.PayoutItem{
				PayeeID:         targetPayeeID,
				DepartureID:     &dep.ID,
				ReferenceNumber: refNum,
				AmountPaise:     netRefundPaise,
				Purpose:         "tenant_deposit_refund",
				PeriodLabel:     periodLabel,
				Status:          domain.PayoutPending,
				CreatedAt:       now,
				UpdatedAt:       now,
			}
			err = tx.QueryRow(ctx, `
				INSERT INTO payout_items (
					batch_id, payee_id, departure_id, reference_number,
					amount_paise, purpose, period_label, status, created_at, updated_at
				) VALUES (
					NULL, $1, $2, $3,
					$4, $5, $6, $7, $8, $9
				) RETURNING id`,
				it.PayeeID, it.DepartureID, it.ReferenceNumber,
				it.AmountPaise, it.Purpose, it.PeriodLabel, it.Status, it.CreatedAt, it.UpdatedAt,
			).Scan(&it.ID)
			if err != nil {
				return nil, fmt.Errorf("insert payout item: %w", err)
			}
			payoutItem = &it
		}
	}

	// Update departure
	dep.ActualVacateDate = &params.ActualVacateDate
	dep.UnusedRentRefundPaise = unusedRentRefundPaise
	dep.ProratedRentOwedPaise = proratedRentOwedPaise
	dep.OutstandingDuesNettedPaise = outstandingDuesNettedPaise
	dep.DeductionsPaise = totalDeductions
	dep.NetRefundPaise = netRefundPaise
	dep.ReceivableBalancePaise = receivableBalancePaise
	dep.Status = domain.DepartureApproved
	if params.Notes != nil {
		dep.Notes = params.Notes
	}
	dep.UpdatedAt = now

	_, err = tx.Exec(ctx, `
		UPDATE tenant_departures
		SET actual_vacate_date = $2,
			unused_rent_refund_paise = $3,
			prorated_rent_owed_paise = $4,
			outstanding_dues_netted_paise = $5,
			deductions_paise = $6,
			net_refund_paise = $7,
			receivable_balance_paise = $8,
			status = $9,
			notes = COALESCE($10, notes),
			settlement_mode = $11,
			updated_at = $12
		WHERE id = $1`,
		dep.ID, dep.ActualVacateDate, dep.UnusedRentRefundPaise, dep.ProratedRentOwedPaise,
		dep.OutstandingDuesNettedPaise, dep.DeductionsPaise, dep.NetRefundPaise,
		dep.ReceivableBalancePaise, dep.Status, dep.Notes, dep.SettlementMode, now,
	)
	if err != nil {
		return nil, fmt.Errorf("update departure: %w", err)
	}

	// C3-RET-01 / C3-RET-03: Update tenant to vacated and purge KYC PII/documents atomically.
	if err := PurgeTenantKYCOnVacateTx(ctx, tx, tenantID); err != nil {
		return nil, err
	}

	// Step 16: Transactional Ledger Outbox Enqueue (before commit)
	mirrorPayload := domain.DepartureSettlementMirrorPayload{
		PropertyID:                 dep.PropertyID,
		DepartureID:                dep.ID,
		DepositAmountPaise:         dep.DepositAmountPaise,
		UnusedRentRefundPaise:      unusedRentRefundPaise,
		TotalDeductions:            totalDeductions,
		NetRefundPaise:             netRefundPaise,
		OutstandingDuesNettedPaise: outstandingDuesNettedPaise,
		ReceivableBalancePaise:     receivableBalancePaise,
		OccurredAt:                 now,
	}
	payloadBytes, _ := json.Marshal(mirrorPayload)
	outboxEvt := &domain.LedgerOutboxEvent{
		EventType:      "departure_settlement_mirror",
		PropertyID:     dep.PropertyID,
		SourceID:       dep.ID,
		Payload:        payloadBytes,
		IdempotencyKey: fmt.Sprintf("departure_settlement:%s", dep.ID),
		MaxAttempts:    5,
	}
	if r.outbox == nil {
		return nil, errors.New("ledger outbox repository is required for departure settlement")
	}
	if err := r.outbox.InsertLedgerOutboxEventTx(ctx, tx, outboxEvt); err != nil {
		return nil, fmt.Errorf("enqueue ledger outbox event: %w", err)
	}

	return &settleDepartureTxOut{
		result: &SettleDepartureResult{
			Departure:                  &dep,
			Due:                        cycleDue,
			PayoutItem:                 payoutItem,
			DueAdjustments:             dueAdjustments,
			InternalPaymentID:          internalPaymentID,
			OutstandingDuesNettedPaise: outstandingDuesNettedPaise,
			UnusedRentRefundPaise:      unusedRentRefundPaise,
			ProratedRentOwedPaise:      proratedRentOwedPaise,
			DeductionsPaise:            totalDeductions,
			NetRefundPaise:             netRefundPaise,
			ReceivableBalancePaise:     receivableBalancePaise,
		},
		outboxEvt: outboxEvt,
		now:       now,
	}, nil
}

type DisburseCashParams struct {
	DepartureID uuid.UUID
	PropertyID  uuid.UUID
	DisbursedBy uuid.UUID
	ReceiptRef  string
	Notes       *string
}

// DisburseDepartureCashUnderLock executes the 2nd step of offline cash deposit return.
// Requires that the departure was settled in 'offline_cash' mode, is in 'approved' status,
// and has net_refund_paise > 0. Posts Dr refund_payable and Cr cash (domain.AcctCash).
func (r *PayoutRepo) DisburseDepartureCashUnderLock(ctx context.Context, params DisburseCashParams) (*domain.TenantDeparture, error) {
	if strings.TrimSpace(params.ReceiptRef) == "" {
		return nil, errors.New("receipt_ref is required for cash refund disbursement")
	}
	txCtx, err := resolveAppPropertyScope(ctx, r.txRole, params.PropertyID)
	if err != nil {
		return nil, err
	}

	var out *disburseCashTxOut
	err = withinConfiguredTx(txCtx, r.pool, r.txRole, "payout_repo:disburse_departure_cash", func(tx pgx.Tx) error {
		var txErr error
		out, txErr = r.disburseDepartureCashTx(txCtx, tx, params)
		return txErr
	})
	if err != nil {
		return nil, err
	}

	// Post balanced financial mirror journals (inline fast path, strictly after commit)
	if r.mirrorer != nil {
		if err := r.mirrorer.MirrorCashRefundDisbursed(txCtx, out.dep.PropertyID, out.dep.ID, out.dep.NetRefundPaise, out.now); err != nil {
			slog.Warn("inline cash refund mirror deferred to ledger outbox processor",
				"departure_id", out.dep.ID,
				"err", err,
			)
		} else if r.outbox != nil && out.outboxEvt != nil {
			r.markOutboxProcessed(txCtx, out.outboxEvt.IdempotencyKey)
		}
	}

	return out.dep, nil
}

// markOutboxProcessed marks a ledger_outbox_events row processed inside a role- and
// property-scoped transaction so it succeeds under FORCE ROW LEVEL SECURITY on pgapp_app.
func (r *PayoutRepo) markOutboxProcessed(ctx context.Context, idempotencyKey string) {
	if err := withinConfiguredTx(ctx, r.pool, r.txRole, "payout_repo:mark_outbox_processed", func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, `
			UPDATE ledger_outbox_events
			SET processed_at = now()
			WHERE idempotency_key = $1 AND processed_at IS NULL`,
			idempotencyKey,
		)
		return execErr
	}); err != nil {
		slog.Warn("failed to mark ledger outbox event processed after inline mirror",
			"idempotency_key", idempotencyKey,
			"err", err,
		)
	}
}

type disburseCashTxOut struct {
	dep       *domain.TenantDeparture
	outboxEvt *domain.LedgerOutboxEvent
	now       time.Time
}

func (r *PayoutRepo) disburseDepartureCashTx(ctx context.Context, tx pgx.Tx, params DisburseCashParams) (*disburseCashTxOut, error) {
	var err error

	var dep domain.TenantDeparture
	err = tx.QueryRow(ctx, `
		SELECT `+departureCols+`
		FROM tenant_departures
		WHERE id = $1 FOR UPDATE`, params.DepartureID,
	).Scan(
		&dep.ID, &dep.TenantID, &dep.PropertyID, &dep.NoticeGivenAt, &dep.PlannedVacateDate,
		&dep.ActualVacateDate, &dep.InspectedAt, &dep.SLADeadlineAt, &dep.DepositAmountPaise,
		&dep.UnusedRentRefundPaise, &dep.ProratedRentOwedPaise, &dep.OutstandingDuesNettedPaise,
		&dep.DeductionsPaise, &dep.NetRefundPaise, &dep.ReceivableBalancePaise, &dep.Status,
		&dep.Notes, &dep.SettlementMode, &dep.CashReceiptRef, &dep.CashDisbursedAt, &dep.CashDisbursedBy,
		&dep.CreatedAt, &dep.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lock departure: %w", err)
	}
	if dep.PropertyID != params.PropertyID {
		return nil, domain.ErrForbidden
	}
	if dep.SettlementMode != "offline_cash" {
		return nil, fmt.Errorf("departure is not in offline_cash settlement mode (mode=%s)", dep.SettlementMode)
	}
	if dep.Status != domain.DepartureApproved {
		return nil, fmt.Errorf("departure in status '%s' cannot be disbursed (must be 'approved')", dep.Status)
	}
	if dep.NetRefundPaise <= 0 {
		return nil, errors.New("departure has no net refund to disburse")
	}
	if dep.CashDisbursedAt != nil {
		return nil, errors.New("cash refund has already been disbursed for this departure")
	}

	now := time.Now().UTC()
	dep.Status = domain.DepartureRefunded
	ref := strings.TrimSpace(params.ReceiptRef)
	dep.CashReceiptRef = &ref
	dep.CashDisbursedAt = &now
	dep.CashDisbursedBy = &params.DisbursedBy
	if params.Notes != nil {
		dep.Notes = params.Notes
	}
	dep.UpdatedAt = now

	_, err = tx.Exec(ctx, `
		UPDATE tenant_departures
		SET status = $2,
			cash_receipt_ref = $3,
			cash_disbursed_at = $4,
			cash_disbursed_by = $5,
			notes = COALESCE($6, notes),
			updated_at = $7
		WHERE id = $1`,
		dep.ID, dep.Status, dep.CashReceiptRef, dep.CashDisbursedAt,
		dep.CashDisbursedBy, dep.Notes, now,
	)
	if err != nil {
		return nil, fmt.Errorf("update departure for cash disbursement: %w", err)
	}

	var outboxEvt *domain.LedgerOutboxEvent
	if r.outbox != nil {
		mirrorPayload := domain.CashRefundDisbursedMirrorPayload{
			PropertyID:  dep.PropertyID,
			DepartureID: dep.ID,
			AmountPaise: dep.NetRefundPaise,
			OccurredAt:  now,
		}
		rawPayload, mErr := json.Marshal(mirrorPayload)
		if mErr != nil {
			return nil, fmt.Errorf("marshal cash refund mirror payload: %w", mErr)
		}
		outboxEvt = &domain.LedgerOutboxEvent{
			EventType:      domain.LedgerOutboxCashRefundDisbursed,
			PropertyID:     dep.PropertyID,
			SourceID:       dep.ID,
			Payload:        rawPayload,
			IdempotencyKey: fmt.Sprintf("cash_refund:%s", dep.ID),
		}
		if err := r.outbox.InsertLedgerOutboxEventTx(ctx, tx, outboxEvt); err != nil {
			return nil, fmt.Errorf("enqueue ledger outbox event: %w", err)
		}
	}

	return &disburseCashTxOut{
		dep:       &dep,
		outboxEvt: outboxEvt,
		now:       now,
	}, nil
}

// ---------------------------------------------------------
// Platform Operations & Reconciliation
// ---------------------------------------------------------

// ListPayoutExceptions queries payout items requiring platform operations review across all properties.
// Items include failed, rejected, retriable_failed, cashfree_approval_pending, stale processing (>30m),
// and items belonging to batches in dispatch_unknown or failed state.
func (r *PayoutRepo) ListPayoutExceptions(ctx context.Context, limit, offset int) ([]domain.PayoutExceptionItem, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	staleThreshold := time.Now().UTC().Add(-30 * time.Minute)

	tx, err := r.beginPlatformOpsTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		SELECT pi.id, pi.batch_id, pi.payee_id, pi.departure_id, pi.reference_number,
		       pi.amount_paise, pi.purpose, pi.period_label, pi.status, pi.utr, pi.settled_at,
		       pi.failure_reason, pi.cf_transfer_id, pi.retry_of, pi.created_at, pi.updated_at,
		       pp.property_id, p.name AS property_name, pp.name AS payee_name, pp.payee_type,
		       pb.batch_number
		FROM payout_items pi
		JOIN payout_payees pp ON pp.id = pi.payee_id
		JOIN properties p ON p.id = pp.property_id
		LEFT JOIN payout_batches pb ON pb.id = pi.batch_id
		WHERE pi.status IN ('failed', 'rejected', 'retriable_failed', 'cashfree_approval_pending')
		   OR (pi.status = 'processing' AND pi.updated_at < $1)
		   OR pb.status IN ('dispatch_unknown', 'failed')
		ORDER BY pi.updated_at DESC, pi.id DESC
		LIMIT $2 OFFSET $3`,
		staleThreshold, limit, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.PayoutExceptionItem
	for rows.Next() {
		var it domain.PayoutExceptionItem
		if err := rows.Scan(
			&it.ID, &it.BatchID, &it.PayeeID, &it.DepartureID, &it.ReferenceNumber,
			&it.AmountPaise, &it.Purpose, &it.PeriodLabel, &it.Status, &it.UTR, &it.SettledAt,
			&it.FailureReason, &it.CFTransferID, &it.RetryOf, &it.CreatedAt, &it.UpdatedAt,
			&it.PropertyID, &it.PropertyName, &it.PayeeName, &it.PayeeType,
			&it.BatchNumber,
		); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListAllPayoutBatches retrieves payout batches across all properties with optional status filtering.
func (r *PayoutRepo) ListAllPayoutBatches(ctx context.Context, status *domain.PayoutBatchStatus, limit, offset int) ([]domain.PayoutBatch, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	tx, err := r.beginPlatformOpsTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var rows pgx.Rows
	if status != nil && *status != "" {
		rows, err = tx.Query(ctx, `SELECT `+batchCols+` FROM payout_batches WHERE status = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, *status, limit, offset)
	} else {
		rows, err = tx.Query(ctx, `SELECT `+batchCols+` FROM payout_batches ORDER BY created_at DESC LIMIT $1 OFFSET $2`, limit, offset)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.PayoutBatch
	for rows.Next() {
		b, err := scanBatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

// GetBatchByIDCrossProperty retrieves a payout batch without requiring property scoping.
func (r *PayoutRepo) GetBatchByIDCrossProperty(ctx context.Context, id uuid.UUID) (*domain.PayoutBatch, error) {
	tx, err := r.beginPlatformOpsTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	row := tx.QueryRow(ctx, `SELECT `+batchCols+` FROM payout_batches WHERE id=$1`, id)
	b, err := scanBatch(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, err
	}
	return b, nil
}

// ListPayoutItemsByBatchCrossProperty retrieves items in a batch across properties.
func (r *PayoutRepo) ListPayoutItemsByBatchCrossProperty(ctx context.Context, batchID uuid.UUID) ([]domain.PayoutItem, error) {
	tx, err := r.beginPlatformOpsTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `SELECT `+itemCols+` FROM payout_items WHERE batch_id=$1 ORDER BY id ASC LIMIT $2`, batchID, domain.MaxPayoutBatchItems)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.PayoutItem
	for rows.Next() {
		it, err := scanPayoutItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *it)
	}
	return out, rows.Err()
}

// ReconcilePayoutItemManual executes a platform-level manual reconciliation unit-of-work on a payout item.
// It locks the item, validates status transition, updates status/UTR/reason, records financial ledger outbox events,
// inserts a platform audit event, and recalculates parent batch status.
func (r *PayoutRepo) ReconcilePayoutItemManual(
	ctx context.Context,
	itemID uuid.UUID,
	newStatus domain.PayoutItemStatus,
	cfTransferID, utr *string,
	settledAt *time.Time,
	failureReason *string,
	operatorID uuid.UUID,
	notes string,
) (*domain.PayoutItem, error) {
	if operatorID == uuid.Nil {
		return nil, errors.New("operator_id is required")
	}
	if strings.TrimSpace(notes) == "" {
		return nil, errors.New("reconciliation notes are required")
	}

	switch newStatus {
	case domain.PayoutSucceeded:
		if utr == nil || strings.TrimSpace(*utr) == "" {
			return nil, errors.New("utr is required when status is succeeded")
		}
		if settledAt == nil || settledAt.IsZero() {
			now := time.Now().UTC()
			settledAt = &now
		}
	case domain.PayoutFailed, domain.PayoutRejected:
		if failureReason == nil || strings.TrimSpace(*failureReason) == "" {
			return nil, errors.New("failure_reason is required when status is failed or rejected")
		}
	case domain.PayoutReversed:
		// Reversal permitted
	default:
		return nil, fmt.Errorf("invalid manual reconciliation status: %s", newStatus)
	}

	tx, err := r.beginPlatformOpsTx(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin manual reconcile tx: %w", err)
	}
	defer tx.Rollback(ctx)

	var (
		item       domain.PayoutItem
		propertyID uuid.UUID
	)
	err = tx.QueryRow(ctx, `
		SELECT pi.id, pi.batch_id, pi.payee_id, pi.departure_id, pi.reference_number,
		       pi.amount_paise, pi.purpose, pi.period_label, pi.status, pi.utr, pi.settled_at,
		       pi.failure_reason, pi.cf_transfer_id, pi.retry_of, pi.created_at, pi.updated_at,
		       pp.property_id
		FROM payout_items pi
		JOIN payout_payees pp ON pp.id = pi.payee_id
		WHERE pi.id = $1
		FOR UPDATE OF pi`, itemID,
	).Scan(
		&item.ID, &item.BatchID, &item.PayeeID, &item.DepartureID, &item.ReferenceNumber,
		&item.AmountPaise, &item.Purpose, &item.PeriodLabel, &item.Status, &item.UTR, &item.SettledAt,
		&item.FailureReason, &item.CFTransferID, &item.RetryOf, &item.CreatedAt, &item.UpdatedAt,
		&propertyID,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("lock payout item %s: %w", itemID, err)
	}

	// State transition guard
	if item.Status == domain.PayoutSucceeded && newStatus != domain.PayoutReversed {
		return nil, fmt.Errorf("cannot transition payout item in terminal succeeded status to %s", newStatus)
	}
	if item.Status == domain.PayoutReversed {
		return nil, errors.New("cannot transition payout item in terminal reversed status")
	}

	if err := r.UpdatePayoutItemStatusTx(ctx, tx, itemID, newStatus, cfTransferID, utr, settledAt, failureReason); err != nil {
		return nil, fmt.Errorf("update payout item status: %w", err)
	}

	// Enqueue ledger outbox if transitioning to succeeded or reversed
	if r.outbox != nil && propertyID != uuid.Nil && item.AmountPaise > 0 {
		occurredAt := time.Now().UTC()
		if settledAt != nil && !settledAt.IsZero() {
			occurredAt = *settledAt
		}
		switch newStatus {
		case domain.PayoutSucceeded:
			if item.Status != domain.PayoutSucceeded {
				payload, mErr := json.Marshal(domain.PayoutSettlementMirrorPayload{
					PropertyID:   propertyID,
					PayoutItemID: itemID,
					AmountPaise:  item.AmountPaise,
					OccurredAt:   occurredAt,
				})
				if mErr != nil {
					return nil, fmt.Errorf("marshal payout settlement payload: %w", mErr)
				}
				outboxEvt := &domain.LedgerOutboxEvent{
					EventType:      domain.LedgerOutboxPayoutSettlement,
					PropertyID:     propertyID,
					SourceID:       itemID,
					Payload:        payload,
					IdempotencyKey: fmt.Sprintf("payout_settled:%s", itemID),
					MaxAttempts:    5,
				}
				if err := r.outbox.InsertLedgerOutboxEventTx(ctx, tx, outboxEvt); err != nil {
					return nil, fmt.Errorf("insert payout settlement outbox event: %w", err)
				}
			}
		case domain.PayoutReversed:
			if item.Status != domain.PayoutReversed {
				if item.Status != domain.PayoutSucceeded {
					sPayload, smErr := json.Marshal(domain.PayoutSettlementMirrorPayload{
						PropertyID:   propertyID,
						PayoutItemID: itemID,
						AmountPaise:  item.AmountPaise,
						OccurredAt:   occurredAt,
					})
					if smErr != nil {
						return nil, fmt.Errorf("marshal payout settlement payload before reversal: %w", smErr)
					}
					sOutboxEvt := &domain.LedgerOutboxEvent{
						EventType:      domain.LedgerOutboxPayoutSettlement,
						PropertyID:     propertyID,
						SourceID:       itemID,
						Payload:        sPayload,
						IdempotencyKey: fmt.Sprintf("payout_settled:%s", itemID),
						MaxAttempts:    5,
					}
					if err := r.outbox.InsertLedgerOutboxEventTx(ctx, tx, sOutboxEvt); err != nil {
						return nil, fmt.Errorf("insert payout settlement outbox event before reversal: %w", err)
					}
				}
				payload, mErr := json.Marshal(domain.PayoutReversalMirrorPayload{
					PropertyID:   propertyID,
					PayoutItemID: itemID,
					AmountPaise:  item.AmountPaise,
					OccurredAt:   occurredAt,
				})
				if mErr != nil {
					return nil, fmt.Errorf("marshal payout reversal payload: %w", mErr)
				}
				outboxEvt := &domain.LedgerOutboxEvent{
					EventType:      domain.LedgerOutboxPayoutReversal,
					PropertyID:     propertyID,
					SourceID:       itemID,
					Payload:        payload,
					IdempotencyKey: fmt.Sprintf("payout_reversed:%s", itemID),
					MaxAttempts:    5,
				}
				if err := r.outbox.InsertLedgerOutboxEventTx(ctx, tx, outboxEvt); err != nil {
					return nil, fmt.Errorf("insert payout reversal outbox event: %w", err)
				}
			}
		}
	}

	// Insert platform reconciliation audit event
	evtPayload, err := json.Marshal(domain.PlatformPayoutReconciledPayload{
		PayoutItemID:  itemID.String(),
		OldStatus:     string(item.Status),
		NewStatus:     string(newStatus),
		UTR:           utr,
		CFTransferID:  cfTransferID,
		SettledAt:     settledAt,
		FailureReason: failureReason,
		OperatorID:    operatorID.String(),
		Notes:         notes,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal platform reconciliation event: %w", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO events (property_id, event_type, occurred_at, payload, created_at)
		VALUES ($1, $2, $3, $4, $5)`,
		propertyID, domain.EvtPlatformPayoutReconciled, time.Now().UTC(), evtPayload, time.Now().UTC(),
	)
	if err != nil {
		return nil, fmt.Errorf("insert platform payout reconciled event: %w", err)
	}

	// Recalculate parent batch status if item belongs to a batch
	if item.BatchID != nil {
		if _, err := r.UpdateBatchStatusFromItemsTx(ctx, tx, *item.BatchID); err != nil {
			return nil, fmt.Errorf("update batch status from items: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit manual reconcile tx: %w", err)
	}

	// Fetch fresh state of item
	freshRow := r.pool.QueryRow(ctx, `SELECT `+itemCols+` FROM payout_items WHERE id = $1`, itemID)
	return scanPayoutItem(freshRow)
}

// CreatePayoutReconciliationCase creates a pending maker-checker reconciliation case for platform operations.
// It verifies the payout item exists, captures an immutable JSON snapshot, validates proposed status and evidence,
// and inserts a row into platform_payout_reconciliation_cases in 'pending' status without changing the payout item state.
func (r *PayoutRepo) CreatePayoutReconciliationCase(
	ctx context.Context,
	params domain.CreatePayoutReconciliationCaseParams,
) (*domain.PlatformPayoutReconciliationCase, error) {
	if params.MakerID == uuid.Nil {
		return nil, errors.New("maker_id is required")
	}
	if strings.TrimSpace(params.Notes) == "" {
		return nil, errors.New("reconciliation notes are required")
	}
	if strings.TrimSpace(params.EvidenceRef) == "" {
		return nil, errors.New("evidence_ref is required")
	}
	if strings.TrimSpace(params.EvidenceHash) == "" {
		return nil, errors.New("evidence_hash is required")
	}

	switch params.ProposedStatus {
	case domain.PayoutSucceeded:
		if params.UTR == nil || strings.TrimSpace(*params.UTR) == "" {
			return nil, errors.New("utr is required when proposed status is succeeded")
		}
		if params.SettledAt == nil || params.SettledAt.IsZero() {
			now := time.Now().UTC()
			params.SettledAt = &now
		}
	case domain.PayoutFailed, domain.PayoutRejected:
		if params.FailureReason == nil || strings.TrimSpace(*params.FailureReason) == "" {
			return nil, errors.New("failure_reason is required when proposed status is failed or rejected")
		}
	case domain.PayoutReversed:
		// Reversal permitted
	default:
		return nil, fmt.Errorf("invalid proposed reconciliation status: %s", params.ProposedStatus)
	}

	tx, err := r.beginPlatformOpsTx(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin create reconciliation case tx: %w", err)
	}
	defer tx.Rollback(ctx)

	var (
		item       domain.PayoutItem
		propertyID uuid.UUID
	)
	err = tx.QueryRow(ctx, `
		SELECT pi.id, pi.batch_id, pi.payee_id, pi.departure_id, pi.reference_number,
		       pi.amount_paise, pi.purpose, pi.period_label, pi.status, pi.utr, pi.settled_at,
		       pi.failure_reason, pi.cf_transfer_id, pi.retry_of, pi.created_at, pi.updated_at,
		       pp.property_id
		FROM payout_items pi
		JOIN payout_payees pp ON pp.id = pi.payee_id
		WHERE pi.id = $1
		FOR UPDATE OF pi`, params.PayoutItemID,
	).Scan(
		&item.ID, &item.BatchID, &item.PayeeID, &item.DepartureID, &item.ReferenceNumber,
		&item.AmountPaise, &item.Purpose, &item.PeriodLabel, &item.Status, &item.UTR, &item.SettledAt,
		&item.FailureReason, &item.CFTransferID, &item.RetryOf, &item.CreatedAt, &item.UpdatedAt,
		&propertyID,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("lock payout item %s: %w", params.PayoutItemID, err)
	}

	// State transition guard
	if item.Status == domain.PayoutSucceeded && params.ProposedStatus != domain.PayoutReversed {
		return nil, fmt.Errorf("cannot transition payout item in terminal succeeded status to %s", params.ProposedStatus)
	}
	if item.Status == domain.PayoutReversed {
		return nil, errors.New("cannot transition payout item in terminal reversed status")
	}

	// Check if pending case already exists for this item
	var existingCaseID uuid.UUID
	err = tx.QueryRow(ctx, `
		SELECT id FROM platform_payout_reconciliation_cases
		WHERE payout_item_id = $1 AND status = 'pending'
		LIMIT 1`, params.PayoutItemID,
	).Scan(&existingCaseID)
	if err == nil {
		return nil, fmt.Errorf("pending reconciliation case %s already exists for payout item %s", existingCaseID, params.PayoutItemID)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("check existing reconciliation case: %w", err)
	}

	snapshotBytes, err := json.Marshal(item)
	if err != nil {
		return nil, fmt.Errorf("marshal item snapshot: %w", err)
	}

	var reconCase domain.PlatformPayoutReconciliationCase
	err = tx.QueryRow(ctx, `
		INSERT INTO platform_payout_reconciliation_cases (
			payout_item_id, proposed_status, utr, cf_transfer_id, settled_at,
			failure_reason, notes, evidence_ref, evidence_hash, maker_id,
			status, item_snapshot, created_at, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'pending', $11, NOW(), NOW())
		RETURNING id, payout_item_id, proposed_status, utr, cf_transfer_id, settled_at,
		          failure_reason, notes, evidence_ref, evidence_hash, maker_id, checker_id,
		          status, item_snapshot::text, rejection_reason, created_at, reviewed_at, updated_at`,
		params.PayoutItemID, string(params.ProposedStatus), params.UTR, params.CFTransferID, params.SettledAt,
		params.FailureReason, params.Notes, params.EvidenceRef, params.EvidenceHash, params.MakerID,
		snapshotBytes,
	).Scan(
		&reconCase.ID, &reconCase.PayoutItemID, &reconCase.ProposedStatus, &reconCase.UTR, &reconCase.CFTransferID,
		&reconCase.SettledAt, &reconCase.FailureReason, &reconCase.Notes, &reconCase.EvidenceRef, &reconCase.EvidenceHash,
		&reconCase.MakerID, &reconCase.CheckerID, &reconCase.Status, &reconCase.ItemSnapshot, &reconCase.RejectionReason,
		&reconCase.CreatedAt, &reconCase.ReviewedAt, &reconCase.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("insert reconciliation case: %w", err)
	}

	// Write proposal_created lifecycle event in the same transaction (Finding 6).
	_, err = tx.Exec(ctx, `
		INSERT INTO payout_reconciliation_case_events
		  (case_id, event_type, actor_id, reason, evidence_ref, evidence_hash, metadata, created_at)
		VALUES ($1, 'proposal_created', $2, $3, $4, $5, $6, NOW())`,
		reconCase.ID, params.MakerID, params.Notes, params.EvidenceRef, params.EvidenceHash,
		[]byte(`{"source":"CreatePayoutReconciliationCase"}`),
	)
	if err != nil {
		return nil, fmt.Errorf("insert proposal_created case event: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create reconciliation case tx: %w", err)
	}

	return &reconCase, nil
}

// beginPlatformOpsTx starts a transaction on the platform-ops pool and sets
// the transaction-local role to pgapp_platform_ops (clearing app.current_property_id).
// Errors from Begin or set_config are propagated so misconfiguration fails closed.
// Callers must defer tx.Rollback(ctx).
func (r *PayoutRepo) beginPlatformOpsTx(ctx context.Context) (pgx.Tx, error) {
	pool := r.platformOpsPoolOrPool()
	if pool == nil {
		return nil, errors.New("begin platform ops tx: pool is nil")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin platform ops tx: %w", err)
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('role', 'pgapp_platform_ops', true), set_config('app.current_property_id', '', true)"); err != nil {
		_ = tx.Rollback(ctx)
		return nil, fmt.Errorf("set platform ops scope: %w", err)
	}
	return tx, nil
}

// GetPayoutReconciliationCase retrieves a single reconciliation case by ID.
// A scoped transaction is required so the RLS policy on
// platform_payout_reconciliation_cases (migration 124) allows the read.
func (r *PayoutRepo) GetPayoutReconciliationCase(ctx context.Context, caseID uuid.UUID) (*domain.PlatformPayoutReconciliationCase, error) {
	tx, err := r.beginPlatformOpsTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var c domain.PlatformPayoutReconciliationCase
	err = tx.QueryRow(ctx, `
		SELECT id, payout_item_id, proposed_status, utr, cf_transfer_id, settled_at,
		       failure_reason, notes, evidence_ref, evidence_hash, maker_id, checker_id,
		       status, item_snapshot::text, rejection_reason, created_at, reviewed_at, updated_at
		FROM platform_payout_reconciliation_cases
		WHERE id = $1`, caseID,
	).Scan(
		&c.ID, &c.PayoutItemID, &c.ProposedStatus, &c.UTR, &c.CFTransferID,
		&c.SettledAt, &c.FailureReason, &c.Notes, &c.EvidenceRef, &c.EvidenceHash,
		&c.MakerID, &c.CheckerID, &c.Status, &c.ItemSnapshot, &c.RejectionReason,
		&c.CreatedAt, &c.ReviewedAt, &c.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("get reconciliation case %s: %w", caseID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit get reconciliation case tx: %w", err)
	}
	return &c, nil
}

// ListPayoutReconciliationCases returns platform payout reconciliation cases with optional status filter.
// A scoped transaction is required so the RLS policy on
// platform_payout_reconciliation_cases (migration 124) allows the read.
func (r *PayoutRepo) ListPayoutReconciliationCases(ctx context.Context, status *domain.PayoutReconciliationCaseStatus, limit, offset int) ([]domain.PlatformPayoutReconciliationCase, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	tx, err := r.beginPlatformOpsTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	query := `
		SELECT id, payout_item_id, proposed_status, utr, cf_transfer_id, settled_at,
		       failure_reason, notes, evidence_ref, evidence_hash, maker_id, checker_id,
		       status, item_snapshot::text, rejection_reason, created_at, reviewed_at, updated_at
		FROM platform_payout_reconciliation_cases
		WHERE ($1::text IS NULL OR status = $1)
		ORDER BY created_at DESC
		LIMIT $2 OFFSET $3`
	var statusStr *string
	if status != nil {
		s := string(*status)
		statusStr = &s
	}
	rows, err := tx.Query(ctx, query, statusStr, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list reconciliation cases: %w", err)
	}
	defer rows.Close()

	var out []domain.PlatformPayoutReconciliationCase
	for rows.Next() {
		var c domain.PlatformPayoutReconciliationCase
		if err := rows.Scan(
			&c.ID, &c.PayoutItemID, &c.ProposedStatus, &c.UTR, &c.CFTransferID,
			&c.SettledAt, &c.FailureReason, &c.Notes, &c.EvidenceRef, &c.EvidenceHash,
			&c.MakerID, &c.CheckerID, &c.Status, &c.ItemSnapshot, &c.RejectionReason,
			&c.CreatedAt, &c.ReviewedAt, &c.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan reconciliation case: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit list reconciliation cases tx: %w", err)
	}
	return out, nil
}

// ApprovePayoutReconciliationCase approves a pending reconciliation case as an independent checker.
// It executes the status transition, enqueues ledger outbox events, updates the parent batch,
// records an audit event capturing both Maker and Checker identities, and marks the case approved.
func (r *PayoutRepo) ApprovePayoutReconciliationCase(
	ctx context.Context,
	caseID uuid.UUID,
	checkerID uuid.UUID,
	checkerNotes string,
) (*domain.PayoutItem, error) {
	if checkerID == uuid.Nil {
		return nil, errors.New("checker_id is required")
	}

	tx, err := r.beginPlatformOpsTx(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin approve reconciliation case tx: %w", err)
	}
	defer tx.Rollback(ctx)

	var reconCase domain.PlatformPayoutReconciliationCase
	err = tx.QueryRow(ctx, `
		SELECT id, payout_item_id, proposed_status, utr, cf_transfer_id, settled_at,
		       failure_reason, notes, evidence_ref, evidence_hash, maker_id, checker_id,
		       status, item_snapshot::text, rejection_reason, created_at, reviewed_at, updated_at
		FROM platform_payout_reconciliation_cases
		WHERE id = $1
		FOR UPDATE`, caseID,
	).Scan(
		&reconCase.ID, &reconCase.PayoutItemID, &reconCase.ProposedStatus, &reconCase.UTR, &reconCase.CFTransferID,
		&reconCase.SettledAt, &reconCase.FailureReason, &reconCase.Notes, &reconCase.EvidenceRef, &reconCase.EvidenceHash,
		&reconCase.MakerID, &reconCase.CheckerID, &reconCase.Status, &reconCase.ItemSnapshot, &reconCase.RejectionReason,
		&reconCase.CreatedAt, &reconCase.ReviewedAt, &reconCase.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("lock reconciliation case %s: %w", caseID, err)
	}

	// Idempotent return if already approved
	if reconCase.Status == domain.ReconciliationCaseApproved {
		freshRow := tx.QueryRow(ctx, `SELECT `+itemCols+` FROM payout_items WHERE id = $1`, reconCase.PayoutItemID)
		return scanPayoutItem(freshRow)
	}

	if reconCase.Status != domain.ReconciliationCasePending {
		return nil, fmt.Errorf("cannot approve reconciliation case in %s status", reconCase.Status)
	}

	// Maker-checker separation: Checker cannot be Maker!
	if checkerID == reconCase.MakerID {
		return nil, errors.New("maker cannot approve own reconciliation case; independent checker required")
	}

	var (
		item       domain.PayoutItem
		propertyID uuid.UUID
	)
	err = tx.QueryRow(ctx, `
		SELECT pi.id, pi.batch_id, pi.payee_id, pi.departure_id, pi.reference_number,
		       pi.amount_paise, pi.purpose, pi.period_label, pi.status, pi.utr, pi.settled_at,
		       pi.failure_reason, pi.cf_transfer_id, pi.retry_of, pi.created_at, pi.updated_at,
		       pp.property_id
		FROM payout_items pi
		JOIN payout_payees pp ON pp.id = pi.payee_id
		WHERE pi.id = $1
		FOR UPDATE OF pi`, reconCase.PayoutItemID,
	).Scan(
		&item.ID, &item.BatchID, &item.PayeeID, &item.DepartureID, &item.ReferenceNumber,
		&item.AmountPaise, &item.Purpose, &item.PeriodLabel, &item.Status, &item.UTR, &item.SettledAt,
		&item.FailureReason, &item.CFTransferID, &item.RetryOf, &item.CreatedAt, &item.UpdatedAt,
		&propertyID,
	)
	if err != nil {
		return nil, fmt.Errorf("lock payout item %s: %w", reconCase.PayoutItemID, err)
	}

	newStatus := reconCase.ProposedStatus

	// State transition guard
	if item.Status == domain.PayoutSucceeded && newStatus != domain.PayoutReversed {
		return nil, fmt.Errorf("cannot transition payout item in terminal succeeded status to %s", newStatus)
	}
	if item.Status == domain.PayoutReversed {
		return nil, errors.New("cannot transition payout item in terminal reversed status")
	}

	if err := r.UpdatePayoutItemStatusTx(ctx, tx, reconCase.PayoutItemID, newStatus, reconCase.CFTransferID, reconCase.UTR, reconCase.SettledAt, reconCase.FailureReason); err != nil {
		return nil, fmt.Errorf("update payout item status: %w", err)
	}

	// Enqueue ledger outbox if transitioning to succeeded or reversed
	if r.outbox != nil && propertyID != uuid.Nil && item.AmountPaise > 0 {
		occurredAt := time.Now().UTC()
		if reconCase.SettledAt != nil && !reconCase.SettledAt.IsZero() {
			occurredAt = *reconCase.SettledAt
		}
		switch newStatus {
		case domain.PayoutSucceeded:
			if item.Status != domain.PayoutSucceeded {
				payload, mErr := json.Marshal(domain.PayoutSettlementMirrorPayload{
					PropertyID:   propertyID,
					PayoutItemID: reconCase.PayoutItemID,
					AmountPaise:  item.AmountPaise,
					OccurredAt:   occurredAt,
				})
				if mErr != nil {
					return nil, fmt.Errorf("marshal payout settlement payload: %w", mErr)
				}
				outboxEvt := &domain.LedgerOutboxEvent{
					EventType:      domain.LedgerOutboxPayoutSettlement,
					PropertyID:     propertyID,
					SourceID:       reconCase.PayoutItemID,
					Payload:        payload,
					IdempotencyKey: fmt.Sprintf("payout_settled:%s", reconCase.PayoutItemID),
					MaxAttempts:    5,
				}
				if err := r.outbox.InsertLedgerOutboxEventTx(ctx, tx, outboxEvt); err != nil {
					return nil, fmt.Errorf("insert payout settlement outbox event: %w", err)
				}
			}
		case domain.PayoutReversed:
			if item.Status != domain.PayoutReversed {
				if item.Status != domain.PayoutSucceeded {
					sPayload, smErr := json.Marshal(domain.PayoutSettlementMirrorPayload{
						PropertyID:   propertyID,
						PayoutItemID: reconCase.PayoutItemID,
						AmountPaise:  item.AmountPaise,
						OccurredAt:   occurredAt,
					})
					if smErr != nil {
						return nil, fmt.Errorf("marshal payout settlement payload before reversal: %w", smErr)
					}
					sOutboxEvt := &domain.LedgerOutboxEvent{
						EventType:      domain.LedgerOutboxPayoutSettlement,
						PropertyID:     propertyID,
						SourceID:       reconCase.PayoutItemID,
						Payload:        sPayload,
						IdempotencyKey: fmt.Sprintf("payout_settled:%s", reconCase.PayoutItemID),
						MaxAttempts:    5,
					}
					if err := r.outbox.InsertLedgerOutboxEventTx(ctx, tx, sOutboxEvt); err != nil {
						return nil, fmt.Errorf("insert payout settlement outbox event before reversal: %w", err)
					}
				}
				payload, mErr := json.Marshal(domain.PayoutReversalMirrorPayload{
					PropertyID:   propertyID,
					PayoutItemID: reconCase.PayoutItemID,
					AmountPaise:  item.AmountPaise,
					OccurredAt:   occurredAt,
				})
				if mErr != nil {
					return nil, fmt.Errorf("marshal payout reversal payload: %w", mErr)
				}
				outboxEvt := &domain.LedgerOutboxEvent{
					EventType:      domain.LedgerOutboxPayoutReversal,
					PropertyID:     propertyID,
					SourceID:       reconCase.PayoutItemID,
					Payload:        payload,
					IdempotencyKey: fmt.Sprintf("payout_reversed:%s", reconCase.PayoutItemID),
					MaxAttempts:    5,
				}
				if err := r.outbox.InsertLedgerOutboxEventTx(ctx, tx, outboxEvt); err != nil {
					return nil, fmt.Errorf("insert payout reversal outbox event: %w", err)
				}
			}
		}
	}

	// Update reconciliation case to approved
	now := time.Now().UTC()
	_, err = tx.Exec(ctx, `
		UPDATE platform_payout_reconciliation_cases
		SET status = 'approved',
		    checker_id = $1,
		    reviewed_at = $2,
		    updated_at = $2
		WHERE id = $3`,
		checkerID, now, caseID,
	)
	if err != nil {
		return nil, fmt.Errorf("update reconciliation case approved: %w", err)
	}

	// Insert platform reconciliation audit event recording BOTH Maker and Checker!
	evtPayload, err := json.Marshal(map[string]any{
		"case_id":        caseID.String(),
		"payout_item_id": reconCase.PayoutItemID.String(),
		"old_status":     string(item.Status),
		"new_status":     string(newStatus),
		"utr":            reconCase.UTR,
		"cf_transfer_id": reconCase.CFTransferID,
		"settled_at":     reconCase.SettledAt,
		"failure_reason": reconCase.FailureReason,
		"maker_id":       reconCase.MakerID.String(),
		"checker_id":     checkerID.String(),
		"maker_notes":    reconCase.Notes,
		"checker_notes":  checkerNotes,
		"evidence_ref":   reconCase.EvidenceRef,
		"evidence_hash":  reconCase.EvidenceHash,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal platform reconciliation event: %w", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO events (property_id, event_type, occurred_at, payload, created_at)
		VALUES ($1, $2, $3, $4, $5)`,
		propertyID, domain.EvtPlatformPayoutReconciled, now, evtPayload, now,
	)
	if err != nil {
		return nil, fmt.Errorf("insert platform payout reconciled event: %w", err)
	}

	// Write approved lifecycle event to payout_reconciliation_case_events in the same tx (Finding 6).
	approveReason := strings.TrimSpace(checkerNotes)
	if approveReason == "" {
		approveReason = "approved by independent checker"
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO payout_reconciliation_case_events
		  (case_id, event_type, actor_id, reason, evidence_ref, evidence_hash, metadata, created_at)
		VALUES ($1, 'approved', $2, $3, $4, $5, $6, $7)`,
		reconCase.ID, checkerID, approveReason, reconCase.EvidenceRef, reconCase.EvidenceHash,
		[]byte(`{"source":"ApprovePayoutReconciliationCase"}`), now,
	)
	if err != nil {
		return nil, fmt.Errorf("insert approved case event: %w", err)
	}

	// Recalculate parent batch status if item belongs to a batch
	if item.BatchID != nil {
		if _, err := r.UpdateBatchStatusFromItemsTx(ctx, tx, *item.BatchID); err != nil {
			return nil, fmt.Errorf("update batch status from items: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit approve reconciliation case tx: %w", err)
	}

	freshRow := r.pool.QueryRow(ctx, `SELECT `+itemCols+` FROM payout_items WHERE id = $1`, reconCase.PayoutItemID)
	return scanPayoutItem(freshRow)
}

// RejectPayoutReconciliationCase marks a pending reconciliation case as rejected by an independent checker.
// The payout item remains in its original status.
func (r *PayoutRepo) RejectPayoutReconciliationCase(
	ctx context.Context,
	caseID uuid.UUID,
	checkerID uuid.UUID,
	rejectionReason string,
) (*domain.PlatformPayoutReconciliationCase, error) {
	if checkerID == uuid.Nil {
		return nil, errors.New("checker_id is required")
	}
	trimmedReason := strings.TrimSpace(rejectionReason)
	if trimmedReason == "" {
		return nil, errors.New("rejection_reason is required")
	}

	tx, err := r.beginPlatformOpsTx(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin reject reconciliation case tx: %w", err)
	}
	defer tx.Rollback(ctx)

	var reconCase domain.PlatformPayoutReconciliationCase
	err = tx.QueryRow(ctx, `
		SELECT id, payout_item_id, proposed_status, utr, cf_transfer_id, settled_at,
		       failure_reason, notes, evidence_ref, evidence_hash, maker_id, checker_id,
		       status, item_snapshot::text, rejection_reason, created_at, reviewed_at, updated_at
		FROM platform_payout_reconciliation_cases
		WHERE id = $1
		FOR UPDATE`, caseID,
	).Scan(
		&reconCase.ID, &reconCase.PayoutItemID, &reconCase.ProposedStatus, &reconCase.UTR, &reconCase.CFTransferID,
		&reconCase.SettledAt, &reconCase.FailureReason, &reconCase.Notes, &reconCase.EvidenceRef, &reconCase.EvidenceHash,
		&reconCase.MakerID, &reconCase.CheckerID, &reconCase.Status, &reconCase.ItemSnapshot, &reconCase.RejectionReason,
		&reconCase.CreatedAt, &reconCase.ReviewedAt, &reconCase.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("lock reconciliation case %s: %w", caseID, err)
	}

	if reconCase.Status != domain.ReconciliationCasePending {
		return nil, fmt.Errorf("cannot reject reconciliation case in %s status", reconCase.Status)
	}

	// Maker-checker separation: Maker cannot reject their own case pretending to be checker
	if checkerID == reconCase.MakerID {
		return nil, errors.New("maker cannot reject own reconciliation case; independent checker required")
	}

	now := time.Now().UTC()
	err = tx.QueryRow(ctx, `
		UPDATE platform_payout_reconciliation_cases
		SET status = 'rejected',
		    checker_id = $1,
		    rejection_reason = $2,
		    reviewed_at = $3,
		    updated_at = $3
		WHERE id = $4
		RETURNING id, payout_item_id, proposed_status, utr, cf_transfer_id, settled_at,
		          failure_reason, notes, evidence_ref, evidence_hash, maker_id, checker_id,
		          status, item_snapshot::text, rejection_reason, created_at, reviewed_at, updated_at`,
		checkerID, trimmedReason, now, caseID,
	).Scan(
		&reconCase.ID, &reconCase.PayoutItemID, &reconCase.ProposedStatus, &reconCase.UTR, &reconCase.CFTransferID,
		&reconCase.SettledAt, &reconCase.FailureReason, &reconCase.Notes, &reconCase.EvidenceRef, &reconCase.EvidenceHash,
		&reconCase.MakerID, &reconCase.CheckerID, &reconCase.Status, &reconCase.ItemSnapshot, &reconCase.RejectionReason,
		&reconCase.CreatedAt, &reconCase.ReviewedAt, &reconCase.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("update reconciliation case rejected: %w", err)
	}

	// Write rejected lifecycle event in the same transaction (Finding 6).
	_, err = tx.Exec(ctx, `
		INSERT INTO payout_reconciliation_case_events
		  (case_id, event_type, actor_id, reason, metadata, created_at)
		VALUES ($1, 'rejected', $2, $3, $4, NOW())`,
		reconCase.ID, checkerID, trimmedReason,
		[]byte(`{"source":"RejectPayoutReconciliationCase"}`),
	)
	if err != nil {
		return nil, fmt.Errorf("insert rejected case event: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit reject reconciliation case tx: %w", err)
	}

	return &reconCase, nil
}

// ListPayoutReconciliationCaseEvents returns chronological lifecycle events for a reconciliation case.
func (r *PayoutRepo) ListPayoutReconciliationCaseEvents(ctx context.Context, caseID uuid.UUID) ([]domain.PayoutReconciliationCaseEvent, error) {
	tx, err := r.beginPlatformOpsTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM platform_payout_reconciliation_cases WHERE id = $1)`, caseID).Scan(&exists); err != nil {
		return nil, fmt.Errorf("check reconciliation case %s: %w", caseID, err)
	}
	if !exists {
		return nil, domain.ErrNotFound
	}

	rows, err := tx.Query(ctx, `
		SELECT id, case_id, event_type, actor_id, reason, evidence_ref, evidence_hash, COALESCE(metadata::text, ''), created_at
		FROM payout_reconciliation_case_events
		WHERE case_id = $1
		ORDER BY created_at ASC, id ASC`, caseID,
	)
	if err != nil {
		return nil, fmt.Errorf("list reconciliation case events: %w", err)
	}
	defer rows.Close()

	var events []domain.PayoutReconciliationCaseEvent
	for rows.Next() {
		var ev domain.PayoutReconciliationCaseEvent
		if err := rows.Scan(
			&ev.ID, &ev.CaseID, &ev.EventType, &ev.ActorID, &ev.Reason,
			&ev.EvidenceRef, &ev.EvidenceHash, &ev.Metadata, &ev.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan reconciliation case event: %w", err)
		}
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate reconciliation case events: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit list reconciliation case events tx: %w", err)
	}
	return events, nil
}
