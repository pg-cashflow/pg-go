package gamification

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// LogViolation records a violation, automatically computing the 90-day anchored step.
func (s *Service) LogViolation(ctx context.Context, tenantID uuid.UUID, ruleCode, severity, description string, evidence []byte, createdBy uuid.UUID) (*domain.Violation, error) {
	tenant, err := s.tenants.GetByID(ctx, tenantID)
	if err != nil {
		return nil, ErrTenantNotFound
	}

	// P2 Fix: Count violations in 90-day anchored window
	recentCount, err := s.store.CountRecentViolations(ctx, tenantID, 90)
	if err != nil {
		return nil, err
	}

	step := int16(1)
	if recentCount >= 2 {
		step = 3 // capped at step 3 formal warning ladder
	} else if recentCount == 1 {
		step = 2
	}

	v := &domain.Violation{
		TenantID:      tenantID,
		PropertyID:    tenant.PropertyID,
		RuleCode:      ruleCode,
		Severity:      severity,
		Step:          step,
		Description:   description,
		EvidenceBytes: evidence,
		CreatedBy:     createdBy,
	}

	if err := s.store.CreateViolation(ctx, v); err != nil {
		return nil, err
	}

	// Action based on step:
	switch step {
	case 1:
		// Step 1: Private notice logged in app. No points deducted.
		s.logger.Info("step-1 violation notice logged", "tenant_id", tenantID, "rule", ruleCode)

	case 2:
		// Step 2: 50 points deduction and streak resets
		refType := "violation"
		refID := v.ID.String()
		_ = s.DeductPoints(ctx, tenantID, "VIOLATION_PENALTY", 50, &refType, &refID, &createdBy)

		// Reset on-time streak
		streak, _ := s.store.GetStreak(ctx, tenantID)
		if streak != nil {
			streak.OnTimeMonths = 0
			_ = s.store.UpsertStreak(ctx, streak)
		}
		s.logger.Warn("step-2 violation applied: -50 points and streak reset", "tenant_id", tenantID)

	case 3:
		// Step 3: Formal warning. Ineligibility for rent credit that quarter is checked in RedeemReward.
		refType := "violation"
		refID := v.ID.String()
		_ = s.DeductPoints(ctx, tenantID, "VIOLATION_PENALTY", 50, &refType, &refID, &createdBy)

		streak, _ := s.store.GetStreak(ctx, tenantID)
		if streak != nil {
			streak.OnTimeMonths = 0
			_ = s.store.UpsertStreak(ctx, streak)
		}
		s.logger.Warn("step-3 formal warning issued: cash credit redemption suspended for quarter", "tenant_id", tenantID)
	}

	_ = s.pub.Publish(ctx, domain.Event{
		TenantID:   &tenantID,
		PropertyID: tenant.PropertyID,
		EventType:  domain.EvtViolationIssued,
		OccurredAt: s.now().UTC(),
	})

	return v, nil
}

// ReportHazard records a private hazard report.
func (s *Service) ReportHazard(ctx context.Context, tenantID uuid.UUID, category, description string, photo []byte) (*domain.HazardReport, error) {
	tenant, err := s.tenants.GetByID(ctx, tenantID)
	if err != nil {
		return nil, ErrTenantNotFound
	}

	if len(photo) > 0 {
		if _, err := s.blobs.ValidateImage(photo); err != nil {
			return nil, err
		}
	}

	h := &domain.HazardReport{
		PropertyID:         tenant.PropertyID,
		ReportedByTenantID: tenantID,
		Category:           category,
		Description:        description,
		PhotoBytes:         photo,
	}

	if err := s.store.CreateHazard(ctx, h); err != nil {
		return nil, err
	}

	_ = s.pub.Publish(ctx, domain.Event{
		PropertyID: tenant.PropertyID,
		EventType:  domain.EvtHazardReported,
		OccurredAt: s.now().UTC(),
	})

	return h, nil
}

// ResolveHazard marks a hazard resolved/rejected and runs crash-safe transactional event + reward processing.
func (s *Service) ResolveHazard(ctx context.Context, propertyID uuid.UUID, hazardID uuid.UUID, resolvedBy uuid.UUID, status string) error {
	return s.ResolveHazardWithRole(ctx, propertyID, hazardID, resolvedBy, "manager", status)
}

// ResolveHazardWithRole atomically transitions a hazard and persists EvtHazardResolved to events + outbox_events
// in Transaction A, then evaluates/awards points in Transaction B.
func (s *Service) ResolveHazardWithRole(ctx context.Context, propertyID uuid.UUID, hazardID uuid.UUID, resolvedBy uuid.UUID, actorRole string, status string) error {
	if status != "resolved" && status != "rejected" {
		return errors.New("hazard resolution status must be 'resolved' or 'rejected'")
	}
	if actorRole == "" {
		actorRole = "manager"
	}

	txA, err := s.store.BeginTx(ctx)
	if err != nil {
		return err
	}
	if txA != nil {
		defer func() { _ = txA.Rollback(ctx) }()
	}

	h, err := s.store.ResolveHazardTx(ctx, txA, propertyID, hazardID, resolvedBy, status)
	switch {
	case err == nil:
		if status == "resolved" {
			if h.ReportedByTenantID == uuid.Nil {
				return errors.New("cannot resolve hazard without reported_by_tenant_id")
			}
			now := s.now().UTC()
			payload, pErr := json.Marshal(map[string]string{"hazard_id": hazardID.String()})
			if pErr != nil {
				return fmt.Errorf("marshal hazard resolved payload: %w", pErr)
			}
			if evErr := s.store.InsertDomainEventTx(ctx, txA, &domain.Event{
				TenantID:   &h.ReportedByTenantID,
				PropertyID: h.PropertyID,
				EventType:  domain.EvtHazardResolved,
				OccurredAt: now,
				Payload:    payload,
			}); evErr != nil {
				return fmt.Errorf("persist hazard resolved domain event: %w", evErr)
			}
			dedupKey := "hazard.resolved:" + hazardID.String()
			if obErr := s.store.InsertNotificationOutboxTx(ctx, txA, &domain.OutboxEvent{
				EventType:  string(domain.EvtHazardResolved),
				PropertyID: h.PropertyID,
				TenantID:   &h.ReportedByTenantID,
				ActorRole:  actorRole,
				Payload:    payload,
				DedupKey:   &dedupKey,
			}); obErr != nil {
				return fmt.Errorf("persist hazard resolved outbox event: %w", obErr)
			}
		}
		if txA != nil {
			if cErr := txA.Commit(ctx); cErr != nil {
				return fmt.Errorf("commit hazard resolution tx: %w", cErr)
			}
		}
	case errors.Is(err, domain.ErrHazardAlreadyResolved) && status == "resolved" && h != nil && h.Status == "resolved" && (h.RewardStatus == "" || h.RewardStatus == domain.HazardRewardPending || h.RewardStatus == domain.HazardRewardHeldAgeVerification) && !h.PointsAwarded:
		// Hazard already transitioned on an earlier attempt whose reward failed or was held;
		// allow retrying Transaction B without overwriting resolution or re-publishing.
		if txA != nil {
			_ = txA.Rollback(ctx)
		}
	default:
		return err
	}

	if status == "resolved" {
		_, _, err := s.processHazardReward(ctx, propertyID, hazardID, &resolvedBy)
		return err
	}
	return nil
}

// RetryHeldHazardReward re-evaluates a previously held hazard reward (e.g. after age verification completes).
func (s *Service) RetryHeldHazardReward(ctx context.Context, propertyID uuid.UUID, hazardID uuid.UUID) error {
	_, _, err := s.processHazardReward(ctx, propertyID, hazardID, nil)
	return err
}

// RetryHeldHazardRewardsForTenant recovers all resolved hazards held for age verification for a tenant.
func (s *Service) RetryHeldHazardRewardsForTenant(ctx context.Context, propertyID, tenantID uuid.UUID) error {
	ids, err := s.store.ListHeldHazardIDsByTenant(ctx, propertyID, tenantID)
	if err != nil {
		return err
	}
	var firstErr error
	for _, hid := range ids {
		if _, _, rErr := s.processHazardReward(ctx, propertyID, hid, nil); rErr != nil && firstErr == nil {
			firstErr = rErr
		}
	}
	return firstErr
}

// RecoverHeldHazardRewardsBatch sweeps actionable resolved hazards in held_age_verification status
// and returns the count of rows that actually committed a state transition.
func (s *Service) RecoverHeldHazardRewardsBatch(ctx context.Context, limit int) (int, error) {
	refs, err := s.store.ListHeldHazardsBatch(ctx, limit)
	if err != nil {
		return 0, err
	}
	transitionedCount := 0
	var firstErr error
	for _, ref := range refs {
		_, transitioned, rErr := s.processHazardReward(ctx, ref.PropertyID, ref.HazardID, nil)
		if rErr != nil {
			if firstErr == nil {
				firstErr = rErr
			}
			continue
		}
		if transitioned {
			transitionedCount++
		}
	}
	return transitionedCount, firstErr
}

// processHazardReward executes Transaction B using Universal Lock Hierarchy (tenants -> hazards -> budget -> ledger -> streak):
// 1. Non-locking GetHazardByID to obtain reported_by_tenant_id.
// 2. BeginTx, LockTenantTx (step 1), GetHazardByIDForUpdateTx (step 2), verify reporter unchanged.
// 3. Evaluate eligibility once under lock; skip DB write if outcome == h.RewardStatus; return (outcome, transitioned, err).
func (s *Service) processHazardReward(ctx context.Context, propertyID, hazardID uuid.UUID, resolvedBy *uuid.UUID) (domain.HazardRewardStatus, bool, error) {
	seed, err := s.store.GetHazardByID(ctx, hazardID)
	if err != nil {
		return "", false, err
	}
	if seed.PropertyID != propertyID || seed.ReportedByTenantID == uuid.Nil {
		return "", false, domain.ErrNotFound
	}

	tx, err := s.store.BeginTx(ctx)
	if err != nil {
		return "", false, err
	}
	if tx != nil {
		defer func() { _ = tx.Rollback(ctx) }()
	}

	// Universal Lock Hierarchy step 1: lock tenant before hazard row.
	if err := s.store.LockTenantTx(ctx, tx, seed.ReportedByTenantID); err != nil {
		return "", false, fmt.Errorf("hazard resolved but lock tenant failed: %w", err)
	}

	// Universal Lock Hierarchy step 2: lock hazard row and verify reporter did not change.
	h, err := s.store.GetHazardByIDForUpdateTx(ctx, tx, propertyID, hazardID)
	if err != nil {
		return "", false, err
	}
	if h.ReportedByTenantID != seed.ReportedByTenantID {
		return "", false, ErrHazardReporterChanged
	}
	if h.Status != "resolved" {
		return h.RewardStatus, false, nil
	}
	// Terminal states: already awarded or permanently skipped.
	if h.PointsAwarded || h.RewardStatus == domain.HazardRewardAwarded ||
		h.RewardStatus == domain.HazardRewardSkippedMinor ||
		h.RewardStatus == domain.HazardRewardSkippedOptOut ||
		h.RewardStatus == domain.HazardRewardSkippedRejected {
		return h.RewardStatus, false, nil
	}

	tenant, err := s.tenants.GetByID(ctx, h.ReportedByTenantID)
	if err != nil {
		return "", false, fmt.Errorf("hazard resolved but tenant lookup failed: %w", err)
	}
	if tenant.PropertyID != propertyID {
		return "", false, domain.ErrNotFound
	}

	// Evaluate DPDP eligibility once under tenant row lock at hazard creation date.
	outcome := classifyEligibilityOutcome(tenant, h.CreatedAt)
	if outcome != domain.HazardRewardAwarded {
		if outcome == h.RewardStatus {
			return outcome, false, nil
		}
		if markErr := s.store.MarkHazardRewardOutcomeTx(ctx, tx, propertyID, hazardID, outcome); markErr != nil {
			return "", false, fmt.Errorf("mark hazard reward outcome %s: %w", outcome, markErr)
		}
		if tx != nil {
			if err := tx.Commit(ctx); err != nil {
				return "", false, fmt.Errorf("commit hazard reward outcome tx: %w", err)
			}
		}
		return outcome, true, nil
	}

	refType := "hazard"
	refID := h.ID.String()
	res, awardErr := s.awardPointsForTenantTx(ctx, tx, tenant, "HAZARD_REPORT", &refType, &refID, resolvedBy, h.CreatedAt)
	if awardErr != nil {
		return "", false, fmt.Errorf("hazard resolved but reward award failed: %w", awardErr)
	}
	if res.Outcome != domain.HazardRewardAwarded || res.Entry == nil || res.Entry.ID == 0 {
		// Never mark HazardRewardAwarded without a persisted ledger entry.
		safeOutcome := res.Outcome
		if safeOutcome == "" || safeOutcome == domain.HazardRewardAwarded {
			safeOutcome = domain.HazardRewardPending
		}
		if safeOutcome == h.RewardStatus {
			return safeOutcome, false, nil
		}
		if markErr := s.store.MarkHazardRewardOutcomeTx(ctx, tx, propertyID, hazardID, safeOutcome); markErr != nil {
			return "", false, fmt.Errorf("mark hazard reward outcome %s: %w", safeOutcome, markErr)
		}
		if tx != nil {
			if err := tx.Commit(ctx); err != nil {
				return "", false, fmt.Errorf("commit hazard reward outcome tx: %w", err)
			}
		}
		return safeOutcome, true, nil
	}

	if markErr := s.store.MarkHazardRewardOutcomeTx(ctx, tx, propertyID, hazardID, domain.HazardRewardAwarded); markErr != nil {
		return "", false, fmt.Errorf("mark hazard reward awarded: %w", markErr)
	}

	if tx != nil {
		if err := tx.Commit(ctx); err != nil {
			return "", false, fmt.Errorf("commit hazard reward tx: %w", err)
		}
	}

	s.afterPointsAwarded(ctx, res)
	return domain.HazardRewardAwarded, true, nil
}
