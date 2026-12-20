package tenant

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
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/billing"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/events"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

var (
	ErrInvalidDueDay = errors.New("tenant: due_day must be between 1 and 28")
	ErrInvalidPhone             = errors.New("tenant: phone is required")
	ErrPhoneFormat              = errors.New("tenant: invalid phone format")
	ErrNotFound                 = errors.New("tenant: not found")
	ErrGuardianApprovalRequired = errors.New("tenant: verified guardian approval required for minor tenant")
)

// Service manages tenant lifecycle.
type Service struct {
	tenants Repository
	push    PushRepository
	billing DepositDueCreator
	pub     events.Publisher
	now     func() time.Time

	// Optional TX wiring for CreateTenant atomicity.
	pool     *pgxpool.Pool
	tenantDB *postgres.TenantRepo
	dueDB    *postgres.DueRepo
	eventDB  *postgres.EventRepo
}

func NewService(tenants Repository, push PushRepository, billing DepositDueCreator, pub events.Publisher) *Service {
	return &Service{
		tenants: tenants,
		push:    push,
		billing: billing,
		pub:     pub,
		now:     func() time.Time { return time.Now().UTC() },
	}
}

// NewServiceWithPool enables transactional CreateTenant (tenant + events + deposit).
func NewServiceWithPool(
	pool *pgxpool.Pool,
	tenants *postgres.TenantRepo,
	dues *postgres.DueRepo,
	eventsRepo *postgres.EventRepo,
	push PushRepository,
) *Service {
	pub := events.NewPostgresPublisher(eventsRepo)
	bill := billing.NewServiceWithPool(pool, dues, tenants, eventsRepo)
	s := NewService(tenants, push, bill, pub)
	s.pool = pool
	s.tenantDB = tenants
	s.dueDB = dues
	s.eventDB = eventsRepo
	return s
}

func normalizePhoneInput(p *string) (*string, error) {
	if p == nil {
		return nil, nil
	}
	raw := strings.TrimSpace(*p)
	if raw == "" {
		return nil, nil
	}
	norm := auth.NormalizePhone(raw)
	if norm == "" {
		return nil, ErrPhoneFormat
	}
	return &norm, nil
}

func normalizeNewTenant(in domain.NewTenantInput, depositPaise int64) (domain.NewTenantInput, int64, error) {
	if in.DueDay < 1 || in.DueDay > 28 {
		return in, 0, ErrInvalidDueDay
	}
	if in.Name == "" {
		return in, 0, fmt.Errorf("tenant: name is required")
	}
	if in.RentAmount <= 0 {
		return in, 0, fmt.Errorf("tenant: rent_amount must be positive")
	}
	if in.NoticePeriodDays <= 0 {
		in.NoticePeriodDays = 30
	}
	if depositPaise <= 0 {
		depositPaise = in.RentAmount
	}
	normPhone, err := normalizePhoneInput(in.Phone)
	if err != nil {
		return in, 0, err
	}
	in.Phone = normPhone
	return in, depositPaise, nil
}

// CreateTenant validates due_day, creates the tenant, deposit due, and onboarding events.
// If depositPaise <= 0, deposit defaults to rent_amount.
func (s *Service) CreateTenant(ctx context.Context, in domain.NewTenantInput, depositPaise int64) (*domain.Tenant, error) {
	in, depositPaise, err := normalizeNewTenant(in, depositPaise)
	if err != nil {
		return nil, err
	}

	if s.pool != nil && s.tenantDB != nil && s.dueDB != nil && s.eventDB != nil {
		var out *domain.Tenant
		err := postgres.WithinTx(ctx, s.pool, func(tx pgx.Tx) error {
			t, err := s.createTenantOnTx(ctx, tx, in, depositPaise)
			if err != nil {
				return err
			}
			out = t
			return nil
		})
		return out, err
	}

	return createTenantCore(ctx, s.tenants, s.billing, s.pub, s.now(), in, depositPaise)
}

// CreateTenantTx creates tenant + deposit + events on an already-open transaction.
// Callers that wrap Activate (or similar) must use this instead of CreateTenant to avoid a nested Begin.
func (s *Service) CreateTenantTx(ctx context.Context, tx pgx.Tx, in domain.NewTenantInput, depositPaise int64) (*domain.Tenant, error) {
	in, depositPaise, err := normalizeNewTenant(in, depositPaise)
	if err != nil {
		return nil, err
	}
	if s.tenantDB == nil || s.dueDB == nil || s.eventDB == nil {
		return nil, fmt.Errorf("tenant: tx create requires pool wiring")
	}
	return s.createTenantOnTx(ctx, tx, in, depositPaise)
}

func (s *Service) createTenantOnTx(ctx context.Context, tx pgx.Tx, in domain.NewTenantInput, depositPaise int64) (*domain.Tenant, error) {
	tenants := s.tenantDB.WithTx(tx)
	dues := s.dueDB.WithTx(tx)
	pub := events.NewPostgresPublisher(s.eventDB.WithTx(tx))
	bill := billing.NewService(dues, tenants, pub)
	return createTenantCore(ctx, tenants, bill, pub, s.now(), in, depositPaise)
}

func createTenantCore(
	ctx context.Context,
	tenants Repository,
	bill DepositDueCreator,
	pub events.Publisher,
	at time.Time,
	in domain.NewTenantInput,
	depositPaise int64,
) (*domain.Tenant, error) {
	dueDay := in.DueDay
	t := &domain.Tenant{
		PropertyID:       in.PropertyID,
		Name:             in.Name,
		Phone:            in.Phone,
		RoomNumber:       in.RoomNumber,
		AadhaarLast4:     in.AadhaarLast4,
		RentAmount:       in.RentAmount,
		DueDay:           &dueDay,
		NoticePeriodDays: in.NoticePeriodDays,
		Status:           domain.TenantStatusActive,
		PermanentAddress: in.PermanentAddress,
		CurrentAddress:   in.CurrentAddress,
		ParentName:       in.ParentName,
		EmergencyPhone:   in.EmergencyPhone,
		JoinedOn:         in.JoinedOn,
		IDPhotoBytes:     in.IDPhotoBytes,
	}
	if err := tenants.Create(ctx, t); err != nil {
		return nil, err
	}

	if err := pub.Publish(ctx, domain.Event{
		TenantID:   domain.Ptr(t.ID),
		PropertyID: t.PropertyID,
		EventType:  domain.EvtTenantCreated,
		OccurredAt: at,
		Payload:    json.RawMessage(`{}`),
	}); err != nil {
		return nil, err
	}

	termsPayload, _ := json.Marshal(domain.DepositTermsAcceptedPayload{
		Channel:          "onboarding",
		NoticePeriodDays: int(t.NoticePeriodDays),
	})
	if err := pub.Publish(ctx, domain.Event{
		TenantID:   domain.Ptr(t.ID),
		PropertyID: t.PropertyID,
		EventType:  domain.EvtDepositTermsAccepted,
		OccurredAt: at,
		Payload:    termsPayload,
	}); err != nil {
		return nil, err
	}

	if bill != nil {
		if _, err := bill.CreateDepositDue(ctx, t, depositPaise); err != nil {
			return nil, fmt.Errorf("tenant: create deposit due: %w", err)
		}
	}
	return t, nil
}

// CreatePendingFromOnboarding creates a tenant with pending_allocation and no deposit due.
func (s *Service) CreatePendingFromOnboarding(ctx context.Context, in domain.NewTenantInput) (*domain.Tenant, error) {
	if strings.TrimSpace(in.Name) == "" {
		return nil, fmt.Errorf("tenant: name is required")
	}
	if in.NoticePeriodDays <= 0 {
		in.NoticePeriodDays = 30
	}
	normPhone, err := normalizePhoneInput(in.Phone)
	if err != nil {
		return nil, err
	}
	in.Phone = normPhone
	t := &domain.Tenant{
		PropertyID:       in.PropertyID,
		Name:             strings.TrimSpace(in.Name),
		Phone:            in.Phone,
		RentAmount:       0,
		DueDay:           nil,
		NoticePeriodDays: in.NoticePeriodDays,
		Status:           domain.TenantStatusPendingAllocation,
		PermanentAddress: strings.TrimSpace(in.PermanentAddress),
		CurrentAddress:   strings.TrimSpace(in.CurrentAddress),
		ParentName:       strings.TrimSpace(in.ParentName),
		EmergencyPhone:   strings.TrimSpace(in.EmergencyPhone),
		JoinedOn:         in.JoinedOn,
		IDPhotoBytes:     in.IDPhotoBytes,
		HasIDPhoto:       len(in.IDPhotoBytes) > 0,
	}

	create := func(tenants Repository, pub events.Publisher, at time.Time) (*domain.Tenant, error) {
		if err := tenants.Create(ctx, t); err != nil {
			return nil, err
		}
		if err := pub.Publish(ctx, domain.Event{
			TenantID:   domain.Ptr(t.ID),
			PropertyID: t.PropertyID,
			EventType:  domain.EvtTenantCreated,
			OccurredAt: at,
			Payload:    json.RawMessage(`{"status":"pending_allocation"}`),
		}); err != nil {
			return nil, err
		}
		return t, nil
	}

	if s.pool != nil && s.tenantDB != nil && s.eventDB != nil {
		var out *domain.Tenant
		err := postgres.WithinTx(ctx, s.pool, func(tx pgx.Tx) error {
			got, err := s.CreatePendingFromOnboardingTx(ctx, tx, in)
			if err != nil {
				return err
			}
			out = got
			return nil
		})
		return out, err
	}
	return create(s.tenants, s.pub, s.now())
}

// GetByID loads a tenant row.
func (s *Service) GetByID(ctx context.Context, id uuid.UUID) (*domain.Tenant, error) {
	return s.tenants.GetByID(ctx, id)
}

// ErrMinorOnboardingDisabled is returned when a minor DOB is supplied while adult-only launch mode is active.
var ErrMinorOnboardingDisabled = errors.New("tenant: minor onboarding is disabled")

// CreatePendingFromOnboardingTx creates pending_allocation tenant on an open transaction.
func (s *Service) CreatePendingFromOnboardingTx(ctx context.Context, tx pgx.Tx, in domain.NewTenantInput) (*domain.Tenant, error) {
	if strings.TrimSpace(in.Name) == "" {
		return nil, fmt.Errorf("tenant: name is required")
	}
	// C3-MINOR-02: Defense-in-depth adult-only launch gate before persisting DOB,
	// guardian info, or ID-photo bytes.
	if in.DateOfBirth != nil && in.DateOfBirth.AddDate(18, 0, 0).After(s.now()) {
		return nil, ErrMinorOnboardingDisabled
	}
	if in.NoticePeriodDays <= 0 {
		in.NoticePeriodDays = 30
	}
	normPhone, err := normalizePhoneInput(in.Phone)
	if err != nil {
		return nil, err
	}
	in.Phone = normPhone
	if s.tenantDB == nil || s.eventDB == nil {
		return nil, fmt.Errorf("tenant: tx create requires pool wiring")
	}
	t := &domain.Tenant{
		PropertyID:           in.PropertyID,
		Name:                 strings.TrimSpace(in.Name),
		Phone:                in.Phone,
		RoomID:               in.RoomID,
		RentAmount:           0,
		DueDay:               nil,
		NoticePeriodDays:     in.NoticePeriodDays,
		Status:               domain.TenantStatusPendingAllocation,
		PermanentAddress:     strings.TrimSpace(in.PermanentAddress),
		CurrentAddress:       strings.TrimSpace(in.CurrentAddress),
		ParentName:           strings.TrimSpace(in.ParentName),
		EmergencyPhone:       strings.TrimSpace(in.EmergencyPhone),
		EmergencyContactName: strings.TrimSpace(in.EmergencyContactName),
		OccupationType:       in.OccupationType,
		DateOfBirth:          in.DateOfBirth,
		OccupationDetails:    in.OccupationDetails,
		JoinedOn:             in.JoinedOn,
		IDPhotoBytes:         in.IDPhotoBytes,
		HasIDPhoto:           len(in.IDPhotoBytes) > 0,
		GuardianName:         in.GuardianName,
		GuardianPhone:        in.GuardianPhone,
		GuardianRelation:     in.GuardianRelation,
		AadhaarLast4:         in.AadhaarLast4,
	}
	if in.DateOfBirth != nil {
		majority := in.DateOfBirth.AddDate(18, 0, 0)
		t.MajorityDate = &majority
		if majority.After(s.now()) {
			t.IsGamificationDisabled = true
		}
	}
	tenants := s.tenantDB.WithTx(tx)
	pub := events.NewPostgresPublisher(s.eventDB.WithTx(tx))

	var existing *domain.Tenant
	if in.Phone != nil && *in.Phone != "" {
		normPhone := *in.Phone
		ex, err := tenants.GetByPhone(ctx, normPhone)
		if err == nil && ex != nil {
			existing = ex
		} else {
			digits := ""
			for _, r := range normPhone {
				if r >= '0' && r <= '9' {
					digits += string(r)
				}
			}
			last10 := digits
			if len(last10) > 10 {
				last10 = last10[len(last10)-10:]
			}
			if len(last10) == 10 {
				var existingID uuid.UUID
				row := tx.QueryRow(ctx, `SELECT id FROM tenants WHERE phone = $1 OR phone = $2 OR (length(phone) >= 10 AND RIGHT(phone, 10) = $3) LIMIT 1`,
					normPhone, "+91"+last10, last10)
				if scanErr := row.Scan(&existingID); scanErr == nil {
					if loaded, getErr := tenants.GetByID(ctx, existingID); getErr == nil && loaded != nil {
						existing = loaded
					}
				}
			}
		}
	}

	updateExisting := func(ex *domain.Tenant) (*domain.Tenant, error) {
		ex.PropertyID = in.PropertyID
		ex.Status = domain.TenantStatusPendingAllocation
		ex.RentAmount = 0
		ex.DueDay = nil
		ex.RoomNumber = nil
		ex.RoomID = in.RoomID
		ex.Name = strings.TrimSpace(in.Name)
		if in.Phone != nil && *in.Phone != "" {
			ex.Phone = in.Phone
		}
		if in.AadhaarLast4 != nil {
			ex.AadhaarLast4 = in.AadhaarLast4
		}
		ex.PermanentAddress = strings.TrimSpace(in.PermanentAddress)
		ex.CurrentAddress = strings.TrimSpace(in.CurrentAddress)
		ex.ParentName = strings.TrimSpace(in.ParentName)
		ex.EmergencyPhone = strings.TrimSpace(in.EmergencyPhone)
		ex.EmergencyContactName = strings.TrimSpace(in.EmergencyContactName)
		ex.OccupationType = in.OccupationType
		ex.DateOfBirth = in.DateOfBirth
		ex.OccupationDetails = in.OccupationDetails
		if in.JoinedOn != nil {
			ex.JoinedOn = in.JoinedOn
		}
		if len(in.IDPhotoBytes) > 0 {
			ex.IDPhotoBytes = in.IDPhotoBytes
			ex.HasIDPhoto = true
		}
		ex.GuardianName = in.GuardianName
		ex.GuardianPhone = in.GuardianPhone
		ex.GuardianRelation = in.GuardianRelation
		ex.MajorityDate = t.MajorityDate
		ex.IsGamificationDisabled = t.IsGamificationDisabled

		if _, err := tx.Exec(ctx, `UPDATE tenants SET property_id=$2, status=$3, rent_amount=0, due_day=NULL, room_number=NULL, room_id=$4 WHERE id=$1`,
			ex.ID, in.PropertyID, domain.TenantStatusPendingAllocation, in.RoomID); err != nil {
			return nil, err
		}
		if err := tenants.Update(ctx, ex); err != nil {
			return nil, err
		}
		return ex, nil
	}

	if existing != nil {
		return updateExisting(existing)
	}

	if err := tenants.Create(ctx, t); err != nil {
		if in.Phone != nil && (strings.Contains(err.Error(), "tenants_phone_key") || strings.Contains(err.Error(), "23505")) {
			var existingID uuid.UUID
			row := tx.QueryRow(ctx, `SELECT id FROM tenants WHERE phone = $1 LIMIT 1`, *in.Phone)
			if scanErr := row.Scan(&existingID); scanErr == nil {
				if loaded, getErr := tenants.GetByID(ctx, existingID); getErr == nil && loaded != nil {
					return updateExisting(loaded)
				}
			}
		}
		return nil, err
	}
	if err := pub.Publish(ctx, domain.Event{
		TenantID:   domain.Ptr(t.ID),
		PropertyID: t.PropertyID,
		EventType:  domain.EvtTenantCreated,
		OccurredAt: s.now(),
		Payload:    json.RawMessage(`{"status":"pending_allocation"}`),
	}); err != nil {
		return nil, err
	}
	return t, nil
}

// AssignTerms flips pending_allocation → active and creates the deposit due.
func (s *Service) AssignTerms(ctx context.Context, tenantID uuid.UUID, room *string, rentAmount int64, dueDay int16, depositPaise int64, noticePeriodDays int16) (*domain.Tenant, error) {
	if dueDay < 1 || dueDay > 28 {
		return nil, ErrInvalidDueDay
	}
	if rentAmount <= 0 {
		return nil, fmt.Errorf("tenant: rent_amount must be positive")
	}
	if noticePeriodDays <= 0 {
		noticePeriodDays = 30
	}
	if depositPaise <= 0 {
		depositPaise = rentAmount
	}

	assign := func(tenants Repository, bill DepositDueCreator, pub events.Publisher, at time.Time) (*domain.Tenant, error) {
		t, err := tenants.GetByID(ctx, tenantID)
		if err != nil {
			return nil, err
		}
		if t.Status != domain.TenantStatusPendingAllocation {
			return nil, fmt.Errorf("tenant: not awaiting room/rent assignment")
		}
		if t.AgeStatus(at) == domain.AgeStateMinor && t.GuardianConsentVerifiedAt == nil {
			return nil, ErrGuardianApprovalRequired
		}
		t.RoomNumber = room
		t.RentAmount = rentAmount
		t.DueDay = &dueDay
		t.NoticePeriodDays = noticePeriodDays
		t.Status = domain.TenantStatusActive
		if err := tenants.Update(ctx, t); err != nil {
			return nil, err
		}
		termsPayload, _ := json.Marshal(domain.DepositTermsAcceptedPayload{
			Channel:          "assign_terms",
			NoticePeriodDays: int(t.NoticePeriodDays),
		})
		if err := pub.Publish(ctx, domain.Event{
			TenantID:   domain.Ptr(t.ID),
			PropertyID: t.PropertyID,
			EventType:  domain.EvtDepositTermsAccepted,
			OccurredAt: at,
			Payload:    termsPayload,
		}); err != nil {
			return nil, err
		}
		if bill != nil {
			if _, err := bill.CreateDepositDue(ctx, t, depositPaise); err != nil {
				return nil, fmt.Errorf("tenant: create deposit due: %w", err)
			}
		}
		return t, nil
	}

	if s.pool != nil && s.tenantDB != nil && s.dueDB != nil && s.eventDB != nil {
		var out *domain.Tenant
		err := postgres.WithinTx(ctx, s.pool, func(tx pgx.Tx) error {
			tenants := s.tenantDB.WithTx(tx)
			dues := s.dueDB.WithTx(tx)
			pub := events.NewPostgresPublisher(s.eventDB.WithTx(tx))
			bill := billing.NewService(dues, tenants, pub)
			got, err := assign(tenants, bill, pub, s.now())
			if err != nil {
				return err
			}
			out = got
			return nil
		})
		return out, err
	}
	return assign(s.tenants, s.billing, s.pub, s.now())
}

// AssignTermsTx assigns room/rent on an open transaction.
func (s *Service) AssignTermsTx(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, room *string, rentAmount int64, dueDay int16, depositPaise int64, noticePeriodDays int16) (*domain.Tenant, error) {
	if dueDay < 1 || dueDay > 28 {
		return nil, ErrInvalidDueDay
	}
	if rentAmount <= 0 {
		return nil, fmt.Errorf("tenant: rent_amount must be positive")
	}
	if noticePeriodDays <= 0 {
		noticePeriodDays = 30
	}
	if depositPaise <= 0 {
		depositPaise = rentAmount
	}
	if s.tenantDB == nil || s.dueDB == nil || s.eventDB == nil {
		return nil, fmt.Errorf("tenant: tx assign requires pool wiring")
	}
	tenants := s.tenantDB.WithTx(tx)
	dues := s.dueDB.WithTx(tx)
	pub := events.NewPostgresPublisher(s.eventDB.WithTx(tx))
	bill := billing.NewService(dues, tenants, pub)
	t, err := tenants.GetByID(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if t.Status != domain.TenantStatusPendingAllocation {
		return nil, fmt.Errorf("tenant: not awaiting room/rent assignment")
	}
	if t.AgeStatus(s.now()) == domain.AgeStateMinor && t.GuardianConsentVerifiedAt == nil {
		return nil, ErrGuardianApprovalRequired
	}
	t.RoomNumber = room
	t.RentAmount = rentAmount
	t.DueDay = &dueDay
	t.NoticePeriodDays = noticePeriodDays
	t.Status = domain.TenantStatusActive
	if err := tenants.Update(ctx, t); err != nil {
		return nil, err
	}
	termsPayload, _ := json.Marshal(domain.DepositTermsAcceptedPayload{
		Channel:          "assign_terms",
		NoticePeriodDays: int(t.NoticePeriodDays),
	})
	if err := pub.Publish(ctx, domain.Event{
		TenantID:   domain.Ptr(t.ID),
		PropertyID: t.PropertyID,
		EventType:  domain.EvtDepositTermsAccepted,
		OccurredAt: s.now(),
		Payload:    termsPayload,
	}); err != nil {
		return nil, err
	}
	if _, err := bill.CreateDepositDue(ctx, t, depositPaise); err != nil {
		return nil, fmt.Errorf("tenant: create deposit due: %w", err)
	}
	return t, nil
}

// UpdateTenant updates mutable fields. Rent changes publish RentAmountChanged and never touch dues.
func (s *Service) UpdateTenant(ctx context.Context, t *domain.Tenant) error {
	if t.Status == domain.TenantStatusPendingAllocation {
		return fmt.Errorf("tenant: assign room and rent before editing")
	}
	if t.DueDay == nil || *t.DueDay < 1 || *t.DueDay > 28 {
		return ErrInvalidDueDay
	}
	if t.RentAmount <= 0 {
		return fmt.Errorf("tenant: rent_amount must be positive")
	}
	normPhone, err := normalizePhoneInput(t.Phone)
	if err != nil {
		return err
	}
	t.Phone = normPhone
	existing, err := s.tenants.GetByID(ctx, t.ID)
	if err != nil {
		return err
	}
	oldRent := existing.RentAmount
	if err := s.tenants.Update(ctx, t); err != nil {
		return err
	}
	if t.RentAmount != oldRent {
		at := s.now()
		payload, _ := json.Marshal(domain.RentAmountChangedPayload{
			TenantID:      t.ID.String(),
			OldPaise:      int64(oldRent),
			NewPaise:      int64(t.RentAmount),
			EffectiveFrom: at.UTC().Format("2006-01-02"),
		})
		if err := s.pub.Publish(ctx, domain.Event{
			TenantID:   domain.Ptr(t.ID),
			PropertyID: t.PropertyID,
			EventType:  domain.EvtRentAmountChanged,
			OccurredAt: at,
			Payload:    payload,
		}); err != nil {
			return err
		}
	}
	return nil
}

// Vacate marks tenant vacated, supersedes outstanding payment intents,
// retires active KYC records, deletes push subscriptions, and publishes TenantVacated.
// Payment tokens are intentionally left intact.
func (s *Service) Vacate(ctx context.Context, tenantID uuid.UUID) error {
	var propID uuid.UUID
	if s.pool != nil {
		err := postgres.WithinTx(ctx, s.pool, func(tx pgx.Tx) error {
			// 1. Lock tenant FOR UPDATE
			var currentStatus domain.TenantStatus
			err := tx.QueryRow(ctx, `SELECT status, property_id FROM tenants WHERE id=$1 FOR UPDATE`, tenantID).Scan(&currentStatus, &propID)
			if err != nil {
				return err
			}
			if currentStatus == domain.TenantStatusVacated {
				return nil // already vacated
			}

			// 2. Lock tenant dues FOR UPDATE
			rows, err := tx.Query(ctx, `SELECT id FROM dues WHERE tenant_id=$1 ORDER BY due_date ASC, id ASC FOR UPDATE`, tenantID)
			if err != nil {
				return fmt.Errorf("lock dues: %w", err)
			}
			for rows.Next() {
				var lockedDueID uuid.UUID
				if scanErr := rows.Scan(&lockedDueID); scanErr != nil {
					rows.Close()
					return fmt.Errorf("scan locked tenant due: %w", scanErr)
				}
			}
			rowsErr := rows.Err()
			rows.Close()
			if rowsErr != nil {
				return fmt.Errorf("iterate locked tenant dues: %w", rowsErr)
			}

			// 3. Supersede all open payment intents for this tenant
			_, err = tx.Exec(ctx, `
				UPDATE payment_intents
				SET status='superseded', updated_at=NOW()
				WHERE status IN ('initiating', 'created') AND (
					due_id IN (SELECT id FROM dues WHERE tenant_id=$1)
					OR id IN (
						SELECT payment_intent_id FROM payment_intent_dues pid
						JOIN dues d ON pid.due_id = d.id
						WHERE d.tenant_id=$1
					)
				)`, tenantID)
			if err != nil {
				return fmt.Errorf("supersede open payment intents: %w", err)
			}

			// 4. C3-RET-01: Atomically retire active KYC verifications and purge DB-resident
			// identity PII/documents upon tenant departure (preserving minimal consent/audit evidence).
			_, err = tx.Exec(ctx, `
				UPDATE kyc_verification
				SET status = CASE
						WHEN status IN ('verified', 'pending', 'request_unknown', 'pending_manual_review') THEN 'expired'
						ELSE status
					END,
					masked_uid = NULL,
					identity_hash = NULL,
					attested_photo_bytes = NULL,
					photo_stored = FALSE,
					document_bytes = NULL,
					document_content_type = NULL,
					document_url = NULL,
					ocr_data = NULL,
					updated_at = NOW()
				WHERE tenant_id = $1`,
				tenantID,
			)
			if err != nil {
				return fmt.Errorf("purge kyc on vacate: %w", err)
			}

			// 4b. Delete temporary candidate identity hashes for the vacated tenant.
			_, err = tx.Exec(ctx, `DELETE FROM kyc_identity_hash_candidates WHERE tenant_id = $1`, tenantID)
			if err != nil {
				return fmt.Errorf("delete kyc candidate hashes on vacate: %w", err)
			}

			// 4c. Reconcile any queued webhook inbox items so delayed callbacks cannot repopulate PII.
			_, err = tx.Exec(ctx, `
				UPDATE kyc_webhook_inbox
				SET processing_status = 'processed',
					processed_at = NOW(),
					error_message = 'tenant_vacated',
					claim_token = NULL,
					lease_expires_at = NULL
				WHERE processing_status IN ('pending', 'processing', 'failed')
				  AND (
					verification_id IN (SELECT vendor_reference_id FROM kyc_verification WHERE tenant_id = $1 AND vendor_reference_id <> '')
					OR reference_id IN (SELECT cf_reference_id FROM kyc_verification WHERE tenant_id = $1 AND cf_reference_id IS NOT NULL)
				  )`,
				tenantID,
			)
			if err != nil {
				return fmt.Errorf("reconcile kyc inbox on vacate: %w", err)
			}

			// 5. Update tenant status to vacated and clear profile identity/guardian PII
			//    plus legacy ID-photo bytes (C3-RET-03).
			_, err = tx.Exec(ctx, `
				UPDATE tenants
				SET status = $2,
					aadhaar_last4 = NULL,
					id_photo_bytes = NULL,
					has_id_photo = FALSE,
					guardian_name = NULL,
					guardian_phone = NULL,
					guardian_relation = NULL,
					guardian_kyc_reference_id = NULL,
					guardian_consent_verified_at = NULL,
					updated_at = NOW()
				WHERE id = $1`, tenantID, domain.TenantStatusVacated)
			if err != nil {
				return fmt.Errorf("update tenant status: %w", err)
			}
			return nil
		})
		if err != nil {
			return err
		}
	} else {
		t, err := s.tenants.GetByID(ctx, tenantID)
		if err != nil {
			return err
		}
		propID = t.PropertyID
		t.Status = domain.TenantStatusVacated
		if err := s.tenants.Update(ctx, t); err != nil {
			return err
		}
	}

	if s.push != nil {
		if err := s.push.DeleteByTenant(ctx, tenantID); err != nil {
			return fmt.Errorf("tenant: delete push subscriptions: %w", err)
		}
	}
	return s.pub.Publish(ctx, domain.Event{
		TenantID:   domain.Ptr(tenantID),
		PropertyID: propID,
		EventType:  domain.EvtTenantVacated,
		OccurredAt: s.now(),
		Payload:    json.RawMessage(`{}`),
	})
}

// LogNotice sets notice_given_at and publishes NoticeGiven.
func (s *Service) LogNotice(ctx context.Context, tenantID uuid.UUID, givenAt time.Time) error {
	t, err := s.tenants.GetByID(ctx, tenantID)
	if err != nil {
		return err
	}
	at := givenAt.UTC()
	if at.IsZero() {
		at = s.now()
	}
	t.NoticeGivenAt = &at
	if err := s.tenants.Update(ctx, t); err != nil {
		return err
	}
	expected := at.AddDate(0, 0, int(t.NoticePeriodDays))
	payload, _ := json.Marshal(domain.NoticeGivenPayload{
		TenantID:         t.ID.String(),
		NoticeGivenAt:    at.Format(time.RFC3339),
		NoticePeriodDays: int(t.NoticePeriodDays),
		ExpectedVacateBy: expected.Format("2006-01-02"),
	})
	return s.pub.Publish(ctx, domain.Event{
		TenantID:   domain.Ptr(t.ID),
		PropertyID: t.PropertyID,
		EventType:  domain.EvtNoticeGiven,
		OccurredAt: at,
		Payload:    payload,
	})
}

// AttachPhone sets phone and publishes PhoneAttached (phone-less → self-service upgrade).
func (s *Service) AttachPhone(ctx context.Context, tenantID uuid.UUID, phone string) error {
	raw := strings.TrimSpace(phone)
	if raw == "" {
		return ErrInvalidPhone
	}
	norm := auth.NormalizePhone(raw)
	if norm == "" {
		return ErrPhoneFormat
	}
	t, err := s.tenants.GetByID(ctx, tenantID)
	if err != nil {
		return err
	}
	t.Phone = &norm
	if err := s.tenants.Update(ctx, t); err != nil {
		return err
	}
	payload, _ := json.Marshal(domain.PhoneAttachedPayload{
		TenantID: t.ID.String(),
		Phone:    norm,
	})
	return s.pub.Publish(ctx, domain.Event{
		TenantID:   domain.Ptr(t.ID),
		PropertyID: t.PropertyID,
		EventType:  domain.EvtPhoneAttached,
		OccurredAt: s.now(),
		Payload:    payload,
	})
}

// ApplyCredit adds paise to the tenant's credit_balance_paise atomically.
func (s *Service) ApplyCredit(ctx context.Context, tenantID uuid.UUID, creditPaise int64) error {
	if creditPaise == 0 {
		return nil
	}
	if adder, ok := s.tenants.(interface {
		AddCredit(ctx context.Context, id uuid.UUID, deltaPaise int64) error
	}); ok {
		return adder.AddCredit(ctx, tenantID, creditPaise)
	}
	if locker, ok := s.tenants.(interface {
		GetByIDForUpdate(ctx context.Context, id uuid.UUID) (*domain.Tenant, error)
	}); ok {
		t, err := locker.GetByIDForUpdate(ctx, tenantID)
		if err != nil {
			return err
		}
		t.CreditBalancePaise += creditPaise
		if t.CreditBalancePaise < 0 {
			t.CreditBalancePaise = 0
		}
		return s.tenants.Update(ctx, t)
	}
	return errors.New("tenant: repository does not support atomic credit mutation")
}
