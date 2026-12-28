package postgres

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type PropertyRepo struct {
	pool   *pgxpool.Pool
	db     DBTX
	txRole string
}

func NewPropertyRepo(db DBTX) *PropertyRepo {
	r := &PropertyRepo{db: db}
	if pool, ok := db.(*pgxpool.Pool); ok {
		r.pool = pool
	}
	return r
}

func (r *PropertyRepo) WithTx(tx pgx.Tx) *PropertyRepo {
	return &PropertyRepo{pool: r.pool, db: tx, txRole: r.txRole}
}

// WithTxRole configures the explicit PostgreSQL role used for transactions opened by this repo.
func (r *PropertyRepo) WithTxRole(role string) *PropertyRepo {
	r.txRole = role
	return r
}

func (r *PropertyRepo) Create(ctx context.Context, p *domain.Property) error {
	if p.PaymentMode == "" {
		p.PaymentMode = domain.PaymentModeManual
	}
	if p.InviteCode == "" {
		code, err := randomInviteCode()
		if err != nil {
			return err
		}
		p.InviteCode = code
	}
	return r.db.QueryRow(ctx, `
		INSERT INTO properties (name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code, payment_mode)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		RETURNING id, created_at`,
		p.Name, p.Address, p.OwnerPhone, p.UPIVPA, p.OwnerName, p.OwnerEmail, p.InviteCode, p.PaymentMode,
	).Scan(&p.ID, &p.CreatedAt)
}

// CreateWithOwner creates a property and links its initial owner in one transaction.
// Fails closed if neither a pool nor an active transaction is available.
func (r *PropertyRepo) CreateWithOwner(ctx context.Context, p *domain.Property, ownerUserID uuid.UUID) error {
	if r.pool != nil {
		return withinConfiguredTx(ctx, r.pool, r.txRole, "property_repo.CreateWithOwner", func(tx pgx.Tx) error {
			txRepo := r.WithTx(tx)
			if err := txRepo.Create(ctx, p); err != nil {
				return err
			}
			return txRepo.AddOwner(ctx, p.ID, ownerUserID)
		})
	}
	if _, isTx := r.db.(pgx.Tx); isTx {
		if err := r.Create(ctx, p); err != nil {
			return err
		}
		return r.AddOwner(ctx, p.ID, ownerUserID)
	}
	return errors.New("property_repo: transactional pool or tx required for CreateWithOwner")
}

func (r *PropertyRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.Property, error) {
	return scanProperty(r.db.QueryRow(ctx, `
		SELECT id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code, payment_mode, created_at
		FROM properties WHERE id=$1`, id))
}

func (r *PropertyRepo) GetByOwnerPhone(ctx context.Context, phone string) (*domain.Property, error) {
	return scanProperty(r.db.QueryRow(ctx, `
		SELECT id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code, payment_mode, created_at
		FROM properties WHERE owner_phone=$1
		ORDER BY created_at ASC LIMIT 1`, phone))
}

func (r *PropertyRepo) GetByOwnerEmail(ctx context.Context, email string) (*domain.Property, error) {
	clean := strings.ToLower(strings.TrimSpace(email))
	return scanProperty(r.db.QueryRow(ctx, `
		SELECT id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code, payment_mode, created_at
		FROM properties WHERE LOWER(owner_email)=$1
		ORDER BY created_at ASC LIMIT 1`, clean))
}

// ListByOwnerUser returns non-archived properties explicitly owned by userID via property_owners.
func (r *PropertyRepo) ListByOwnerUser(ctx context.Context, userID uuid.UUID) ([]domain.Property, error) {
	if userID == uuid.Nil {
		return nil, nil
	}
	rows, err := r.db.Query(ctx, `
		SELECT p.id, p.name, p.address, p.owner_phone, p.upi_vpa, p.owner_name, p.owner_email, p.invite_code, p.payment_mode, p.created_at
		FROM properties p
		JOIN property_owners po ON po.property_id = p.id
		WHERE p.archived_at IS NULL
		  AND po.user_id = $1
		ORDER BY p.created_at`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Property
	for rows.Next() {
		p, err := scanProperty(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (r *PropertyRepo) GetByInviteCode(ctx context.Context, code string) (*domain.Property, error) {
	return scanProperty(r.db.QueryRow(ctx, `
		SELECT id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code, payment_mode, created_at
		FROM properties WHERE invite_code=$1`, code))
}

func (r *PropertyRepo) SetInviteCode(ctx context.Context, id uuid.UUID, code string) error {
	_, err := r.db.Exec(ctx, `UPDATE properties SET invite_code=$2 WHERE id=$1`, id, code)
	return err
}

// ErrPropertyNotFound is returned when archiving or unarchiving a property that does not exist.
var ErrPropertyNotFound = errors.New("property not found")

// Archive retires a property without deleting it. Archived properties are hidden from List and keep
// all financial history (hard deletes are blocked once audit rows exist). Archiving is idempotent.
func (r *PropertyRepo) Archive(ctx context.Context, id uuid.UUID) error {
	cmd, err := r.db.Exec(ctx, `UPDATE properties SET archived_at = COALESCE(archived_at, NOW()) WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return ErrPropertyNotFound
	}
	return nil
}

// Unarchive restores an archived property.
func (r *PropertyRepo) Unarchive(ctx context.Context, id uuid.UUID) error {
	cmd, err := r.db.Exec(ctx, `UPDATE properties SET archived_at = NULL WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return ErrPropertyNotFound
	}
	return nil
}

// UpdatePaymentMode updates properties.payment_mode for a property.
func (r *PropertyRepo) UpdatePaymentMode(ctx context.Context, id uuid.UUID, mode string) error {
	cleanMode := strings.TrimSpace(strings.ToLower(mode))
	if cleanMode != domain.PaymentModeManual && cleanMode != domain.PaymentModeCashfree {
		return errors.New("invalid payment_mode: must be manual or cashfree")
	}
	cmd, err := r.db.Exec(ctx, `UPDATE properties SET payment_mode=$2 WHERE id=$1`, id, cleanMode)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return ErrPropertyNotFound
	}
	return nil
}

func (r *PropertyRepo) List(ctx context.Context) ([]domain.Property, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code, payment_mode, created_at
		FROM properties WHERE archived_at IS NULL ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Property
	for rows.Next() {
		p, err := scanProperty(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (r *PropertyRepo) GetSettings(ctx context.Context, propertyID uuid.UUID) (*domain.PropertySettings, error) {
	var s domain.PropertySettings
	var rawModules []byte
	var offsets []int32

	var propPaymentMode string
	_ = r.db.QueryRow(ctx, `SELECT payment_mode FROM properties WHERE id=$1`, propertyID).Scan(&propPaymentMode)
	if propPaymentMode == "" {
		propPaymentMode = domain.PaymentModeManual
	}
	s.PaymentMode = propPaymentMode

	err := r.db.QueryRow(ctx, `
		SELECT property_id, payout_auto_dispatch, reminder_offsets, reminder_catch_up_days,
		       active_modules, auto_apply_credit, created_at, updated_at
		FROM property_settings WHERE property_id=$1`, propertyID).Scan(
		&s.PropertyID, &s.PayoutAutoDispatch, &offsets, &s.ReminderCatchUpDays,
		&rawModules, &s.AutoApplyCredit, &s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			defaults := domain.DefaultPropertySettings(propertyID)
			defaults.PaymentMode = propPaymentMode
			return &defaults, nil
		}
		return nil, err
	}
	s.ReminderOffsets = make([]int, len(offsets))
	for i, o := range offsets {
		s.ReminderOffsets[i] = int(o)
	}
	if len(rawModules) > 0 {
		_ = json.Unmarshal(rawModules, &s.ActiveModules)
	}
	return &s, nil
}

func (r *PropertyRepo) UpsertSettings(ctx context.Context, s *domain.PropertySettings) error {
	rawModules, err := json.Marshal(s.ActiveModules)
	if err != nil {
		return err
	}
	offsets := make([]int32, len(s.ReminderOffsets))
	for i, o := range s.ReminderOffsets {
		offsets[i] = int32(o) // #nosec G115
	}
	s.UpdatedAt = time.Now().UTC()
	_, err = r.db.Exec(ctx, `
		INSERT INTO property_settings (property_id, payout_auto_dispatch, reminder_offsets,
		                               reminder_catch_up_days, active_modules, auto_apply_credit, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (property_id) DO UPDATE SET
			payout_auto_dispatch=EXCLUDED.payout_auto_dispatch,
			reminder_offsets=EXCLUDED.reminder_offsets,
			reminder_catch_up_days=EXCLUDED.reminder_catch_up_days,
			active_modules=EXCLUDED.active_modules,
			auto_apply_credit=EXCLUDED.auto_apply_credit,
			updated_at=EXCLUDED.updated_at`,
		s.PropertyID, s.PayoutAutoDispatch, offsets, s.ReminderCatchUpDays,
		rawModules, s.AutoApplyCredit, s.UpdatedAt)
	return err
}

func (r *PropertyRepo) IsOwner(ctx context.Context, propertyID, userID uuid.UUID) (bool, error) {
	var exists bool
	err := r.db.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM property_owners WHERE property_id=$1 AND user_id=$2)`,
		propertyID, userID,
	).Scan(&exists)
	return exists, err
}

func (r *PropertyRepo) AddOwner(ctx context.Context, propertyID, userID uuid.UUID) error {
	_, err := r.db.Exec(ctx,
		`INSERT INTO property_owners (property_id, user_id) VALUES ($1, $2) ON CONFLICT (property_id, user_id) DO NOTHING`,
		propertyID, userID,
	)
	return err
}

func scanProperty(row pgx.Row) (*domain.Property, error) {
	var p domain.Property
	err := row.Scan(&p.ID, &p.Name, &p.Address, &p.OwnerPhone, &p.UPIVPA, &p.OwnerName, &p.OwnerEmail, &p.InviteCode, &p.PaymentMode, &p.CreatedAt)
	if err != nil {
		return nil, err
	}
	if p.PaymentMode == "" {
		p.PaymentMode = domain.PaymentModeManual
	}
	return &p, nil
}

func randomInviteCode() (string, error) {
	const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	out := make([]byte, 8)
	max := big.NewInt(int64(len(alphabet)))
	for i := range out {
		v, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		out[i] = alphabet[v.Int64()]
	}
	return string(out), nil
}

type TenantRepo struct{ db DBTX }

func NewTenantRepo(db DBTX) *TenantRepo { return &TenantRepo{db: db} }

func (r *TenantRepo) WithTx(tx pgx.Tx) *TenantRepo { return &TenantRepo{db: tx} }

const tenantCols = `id, property_id, name, phone, room_number, room_id, aadhaar_last4, rent_amount, due_day,
	notice_period_days, notice_given_at, credit_balance_paise, status,
	permanent_address, current_address, parent_name, emergency_phone, joined_on, has_id_photo,
	majority_date, guardian_name, guardian_phone, guardian_relation, guardian_kyc_reference_id, guardian_consent_verified_at, is_gamification_disabled,
	occupation_type, date_of_birth, occupation_details, emergency_contact_name,
	created_at, updated_at`

func scanTenant(row pgx.Row) (*domain.Tenant, error) {
	var t domain.Tenant
	var occType *string
	err := row.Scan(
		&t.ID, &t.PropertyID, &t.Name, &t.Phone, &t.RoomNumber, &t.RoomID, &t.AadhaarLast4, &t.RentAmount, &t.DueDay,
		&t.NoticePeriodDays, &t.NoticeGivenAt, &t.CreditBalancePaise, &t.Status,
		&t.PermanentAddress, &t.CurrentAddress, &t.ParentName, &t.EmergencyPhone, &t.JoinedOn, &t.HasIDPhoto,
		&t.MajorityDate, &t.GuardianName, &t.GuardianPhone, &t.GuardianRelation, &t.GuardianKYCReferenceID, &t.GuardianConsentVerifiedAt, &t.IsGamificationDisabled,
		&occType, &t.DateOfBirth, &t.OccupationDetails, &t.EmergencyContactName,
		&t.CreatedAt, &t.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if occType != nil {
		t.OccupationType = domain.OccupationType(*occType)
	}
	return &t, nil
}

func nullableOccupationType(t domain.OccupationType) *string {
	if t == "" {
		return nil
	}
	s := string(t)
	return &s
}

func nullIfEmptyBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b
}

func (r *TenantRepo) Create(ctx context.Context, t *domain.Tenant) error {
	now := time.Now().UTC()
	t.CreatedAt = now
	t.UpdatedAt = now
	if t.Status == "" {
		t.Status = domain.TenantStatusActive
	}
	t.HasIDPhoto = len(t.IDPhotoBytes) > 0
	var occType *string
	if t.OccupationType != "" {
		s := string(t.OccupationType)
		occType = &s
	}
	occDetails := t.OccupationDetails
	if len(occDetails) == 0 {
		occDetails = json.RawMessage("{}")
	}
	return r.db.QueryRow(ctx, `
		INSERT INTO tenants (
			property_id, name, phone, room_number, room_id, aadhaar_last4, rent_amount, due_day,
			notice_period_days, notice_given_at, credit_balance_paise, status,
			permanent_address, current_address, parent_name, emergency_phone, joined_on,
			id_photo_bytes, has_id_photo,
			majority_date, guardian_name, guardian_phone, guardian_relation, guardian_kyc_reference_id, guardian_consent_verified_at, is_gamification_disabled,
			occupation_type, date_of_birth, occupation_details, emergency_contact_name,
			created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32)
		RETURNING id`,
		t.PropertyID, t.Name, t.Phone, t.RoomNumber, t.RoomID, t.AadhaarLast4, t.RentAmount, t.DueDay,
		t.NoticePeriodDays, t.NoticeGivenAt, t.CreditBalancePaise, t.Status,
		t.PermanentAddress, t.CurrentAddress, t.ParentName, t.EmergencyPhone, t.JoinedOn,
		nullIfEmptyBytes(t.IDPhotoBytes), t.HasIDPhoto,
		t.MajorityDate, t.GuardianName, t.GuardianPhone, t.GuardianRelation, t.GuardianKYCReferenceID, t.GuardianConsentVerifiedAt, t.IsGamificationDisabled,
		occType, t.DateOfBirth, occDetails, t.EmergencyContactName,
		t.CreatedAt, t.UpdatedAt,
	).Scan(&t.ID)
}

func (r *TenantRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.Tenant, error) {
	return scanTenant(r.db.QueryRow(ctx, `SELECT `+tenantCols+` FROM tenants WHERE id=$1`, id))
}

// GetMagicLinkTenantDisplay fetches only the minimal tenant display fields needed by magiclink.
// It intentionally avoids selecting Aadhaar, guardian, DOB, address, or occupation columns.
func (r *TenantRepo) GetMagicLinkTenantDisplay(ctx context.Context, id uuid.UUID) (*domain.Tenant, error) {
	var t domain.Tenant
	err := r.db.QueryRow(ctx, `SELECT id, name, room_number, phone FROM tenants WHERE id=$1`, id).Scan(
		&t.ID, &t.Name, &t.RoomNumber, &t.Phone,
	)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// GetVacatedTenantRoom fetches only the minimal property/room coordinates needed by the waitlist consumer.
// It intentionally avoids selecting any tenant PII or identity columns.
func (r *TenantRepo) GetVacatedTenantRoom(ctx context.Context, id uuid.UUID) (*domain.Tenant, error) {
	var t domain.Tenant
	err := r.db.QueryRow(ctx, `SELECT id, property_id, room_id FROM tenants WHERE id=$1`, id).Scan(
		&t.ID, &t.PropertyID, &t.RoomID,
	)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// GetByIDs loads many tenants in a single round trip (WHERE id = ANY(...)).
// IDs with no matching row are simply absent from the returned map. Intended for
// batch jobs (e.g. reminders) that would otherwise issue one GetByID per row.
func (r *TenantRepo) GetByIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]*domain.Tenant, error) {
	out := make(map[uuid.UUID]*domain.Tenant, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	strs := make([]string, len(ids))
	for i, id := range ids {
		strs[i] = id.String()
	}
	rows, err := r.db.Query(ctx, `SELECT `+tenantCols+` FROM tenants WHERE id = ANY($1::uuid[])`, strs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		t, err := scanTenant(rows)
		if err != nil {
			return nil, err
		}
		out[t.ID] = t
	}
	return out, rows.Err()
}

func (r *TenantRepo) GetByIDForUpdate(ctx context.Context, id uuid.UUID) (*domain.Tenant, error) {
	return scanTenant(r.db.QueryRow(ctx, `SELECT `+tenantCols+` FROM tenants WHERE id=$1 FOR UPDATE`, id))
}

func (r *TenantRepo) classifyCreditUpdateMiss(ctx context.Context, tenantID uuid.UUID) error {
	var exists int
	err := r.db.QueryRow(ctx, `SELECT 1 FROM tenants WHERE id = $1`, tenantID).Scan(&exists)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrTenantNotFound
		}
		return fmt.Errorf("check tenant existence for credit update: %w", err)
	}
	return domain.ErrInsufficientCredit
}

func (r *TenantRepo) AddCredit(ctx context.Context, tenantID uuid.UUID, deltaPaise int64) error {
	tag, err := r.db.Exec(ctx, `
		UPDATE tenants
		SET credit_balance_paise = credit_balance_paise + $2,
		    updated_at = NOW()
		WHERE id = $1
		  AND credit_balance_paise + $2 >= 0`, tenantID, deltaPaise)
	if err != nil {
		return fmt.Errorf("add tenant credit: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return r.classifyCreditUpdateMiss(ctx, tenantID)
	}
	return nil
}

func (r *TenantRepo) DeductCredit(ctx context.Context, tenantID uuid.UUID, amountPaise int64) (int64, error) {
	if amountPaise <= 0 {
		return 0, domain.ErrInvalidAmount
	}
	var remaining int64
	err := r.db.QueryRow(ctx, `
		UPDATE tenants
		SET credit_balance_paise = credit_balance_paise - $2,
		    updated_at = NOW()
		WHERE id = $1
		  AND $2 > 0
		  AND credit_balance_paise >= $2
		RETURNING credit_balance_paise`, tenantID, amountPaise).Scan(&remaining)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, r.classifyCreditUpdateMiss(ctx, tenantID)
		}
		return 0, fmt.Errorf("deduct tenant credit: %w", err)
	}
	return remaining, nil
}

func (r *TenantRepo) GetIDPhoto(ctx context.Context, id uuid.UUID) ([]byte, error) {
	var b []byte
	err := r.db.QueryRow(ctx, `
		SELECT id_photo_bytes
		FROM tenants
		WHERE id = $1
		  AND status <> 'vacated'
		  AND has_id_photo = TRUE
		  AND id_photo_bytes IS NOT NULL`, id).Scan(&b)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// GetIDPhotoForProperty fetches the legacy ID photo in a single scoped query that
// enforces property ownership, non-vacated status, and photo existence atomically (C3-RET-03).
func (r *TenantRepo) GetIDPhotoForProperty(ctx context.Context, propertyID, id uuid.UUID) ([]byte, error) {
	var b []byte
	err := r.db.QueryRow(ctx, `
		SELECT id_photo_bytes
		FROM tenants
		WHERE id = $1
		  AND property_id = $2
		  AND status <> 'vacated'
		  AND has_id_photo = TRUE
		  AND id_photo_bytes IS NOT NULL`, id, propertyID).Scan(&b)
	if err != nil {
		return nil, err
	}
	return b, nil
}

func (r *TenantRepo) ListByProperty(ctx context.Context, propertyID uuid.UUID) ([]domain.Tenant, error) {
	rows, err := r.db.Query(ctx, `
		SELECT `+tenantCols+` FROM tenants WHERE property_id=$1 ORDER BY created_at DESC`, propertyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Tenant
	for rows.Next() {
		t, err := scanTenant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// Update persists the owner-editable tenant fields. It deliberately does NOT write
// credit_balance_paise: credit is mutated only through the atomic statements
// AddCredit / DeductCredit / AddTenantCreditTx. Writing a credit value read earlier
// would silently overwrite a concurrent credit change (lost update).
func (r *TenantRepo) Update(ctx context.Context, t *domain.Tenant) error {
	t.UpdatedAt = time.Now().UTC()
	occDetails := t.OccupationDetails
	if len(occDetails) == 0 {
		occDetails = json.RawMessage("{}")
	}
	_, err := r.db.Exec(ctx, `
		UPDATE tenants SET name=$2, phone=$3, room_number=$4, room_id=$5, aadhaar_last4=$6, rent_amount=$7,
			due_day=$8, notice_period_days=$9, notice_given_at=$10,
			status=$11, permanent_address=$12, current_address=$13, parent_name=$14,
			emergency_phone=$15, joined_on=$16,
			majority_date=$17, guardian_name=$18, guardian_phone=$19, guardian_relation=$20,
			guardian_kyc_reference_id=$21, guardian_consent_verified_at=$22, is_gamification_disabled=$23,
			occupation_type=$24, date_of_birth=$25, occupation_details=$26, emergency_contact_name=$27,
			updated_at=$28
		WHERE id=$1`,
		t.ID, t.Name, t.Phone, t.RoomNumber, t.RoomID, t.AadhaarLast4, t.RentAmount,
		t.DueDay, t.NoticePeriodDays, t.NoticeGivenAt,
		t.Status, t.PermanentAddress, t.CurrentAddress, t.ParentName,
		t.EmergencyPhone, t.JoinedOn,
		t.MajorityDate, t.GuardianName, t.GuardianPhone, t.GuardianRelation,
		t.GuardianKYCReferenceID, t.GuardianConsentVerifiedAt, t.IsGamificationDisabled,
		nullableOccupationType(t.OccupationType), t.DateOfBirth, occDetails, t.EmergencyContactName,
		t.UpdatedAt,
	)
	return err
}

func (r *TenantRepo) ListActiveByDueDay(ctx context.Context, dueDay int, propertyID *uuid.UUID) ([]domain.Tenant, error) {
	q := `SELECT ` + tenantCols + ` FROM tenants WHERE status='active' AND due_day=$1`
	args := []any{dueDay}
	if propertyID != nil {
		q += ` AND property_id=$2`
		args = append(args, *propertyID)
	}
	rows, err := r.db.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Tenant
	for rows.Next() {
		t, err := scanTenant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func (r *TenantRepo) GetByPhone(ctx context.Context, phone string) (*domain.Tenant, error) {
	return scanTenant(r.db.QueryRow(ctx, `SELECT `+tenantCols+` FROM tenants WHERE phone=$1`, phone))
}
