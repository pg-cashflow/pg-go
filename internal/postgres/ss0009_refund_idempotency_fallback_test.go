package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

type ss0009Row struct {
	err    error
	values []any
}

func (r ss0009Row) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) != len(r.values) {
		return fmt.Errorf("ss0009Row scan arg count mismatch: got %d want %d", len(dest), len(r.values))
	}
	for i := range dest {
		switch d := dest[i].(type) {
		case *uuid.UUID:
			*d = r.values[i].(uuid.UUID)
		case **uuid.UUID:
			*d = r.values[i].(*uuid.UUID)
		case *string:
			*d = r.values[i].(string)
		case **string:
			*d = r.values[i].(*string)
		case *int64:
			*d = r.values[i].(int64)
		case *[]byte:
			*d = r.values[i].([]byte)
		case *time.Time:
			*d = r.values[i].(time.Time)
		default:
			return fmt.Errorf("ss0009Row unsupported dest type %T at index %d", dest[i], i)
		}
	}
	return nil
}

type ss0009StubDBTX struct {
	insertErr    error
	lookupRow    pgx.Row
	lookupCalled int
}

func (s *ss0009StubDBTX) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("unexpected Exec call")
}

func (s *ss0009StubDBTX) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected Query call")
}

func (s *ss0009StubDBTX) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	if strings.Contains(sql, "INSERT INTO gateway_refunds") {
		return ss0009Row{err: s.insertErr}
	}
	if strings.Contains(sql, "FROM gateway_refunds WHERE payment_id=$1 AND idempotency_key=$2") {
		s.lookupCalled++
		return s.lookupRow
	}
	return ss0009Row{err: fmt.Errorf("unexpected QueryRow SQL: %s", sql)}
}

func ss0009CanonicalRow(id, paymentID, propertyID uuid.UUID, idemKey string, amount int64, status string, ts time.Time) pgx.Row {
	cfRef := "cf_ref_canon"
	provRef := "cf_ref_canon"
	key := idemKey
	return ss0009Row{
		values: []any{
			id,
			paymentID,
			propertyID,
			"cashfree",
			&provRef,
			(*string)(nil),
			&key,
			amount,
			status,
			&cfRef,
			"canonical refund",
			"system",
			(*uuid.UUID)(nil),
			[]byte(nil),
			ts,
			ts,
		},
	}
}

func TestCreateOrUpdateRefund_IdempotencyFallback_Unit(t *testing.T) {
	paymentID := uuid.New()
	propertyID := uuid.New()
	canonicalID := uuid.New()
	idemKey := "idem-ss0009-unit"
	now := time.Now().UTC().Truncate(time.Second)

	newCandidate := func() *domain.GatewayRefund {
		k := idemKey
		return &domain.GatewayRefund{
			ID:             uuid.New(),
			PaymentID:      paymentID,
			PropertyID:     propertyID,
			Provider:       "cashfree",
			IdempotencyKey: &k,
			AmountPaise:    50000,
			Status:         domain.RefundStatusInitiated,
			Source:         "system",
			Reason:         "candidate refund",
		}
	}

	t.Run("23505 on uq_refund_idempotency loads canonical refund", func(t *testing.T) {
		stub := &ss0009StubDBTX{
			insertErr: &pgconn.PgError{Code: "23505", ConstraintName: "uq_refund_idempotency", Message: "duplicate key"},
			lookupRow: ss0009CanonicalRow(canonicalID, paymentID, propertyID, idemKey, 50000, domain.RefundStatusPending, now),
		}
		repo := NewPaymentRepo(stub)
		ref := newCandidate()

		if err := repo.CreateOrUpdateRefund(context.Background(), ref); err != nil {
			t.Fatalf("expected nil on uq_refund_idempotency fallback, got %v", err)
		}
		if stub.lookupCalled != 1 {
			t.Fatalf("expected 1 lookup call, got %d", stub.lookupCalled)
		}
		if ref.ID != canonicalID || ref.Status != domain.RefundStatusPending {
			t.Fatalf("expected canonical refund (%s, %s), got (%s, %s)", canonicalID, domain.RefundStatusPending, ref.ID, ref.Status)
		}
	})

	t.Run("23505 on uq_refund_idempotency with lookup failure preserves both errors", func(t *testing.T) {
		insertErr := &pgconn.PgError{Code: "23505", ConstraintName: "uq_refund_idempotency", Message: "duplicate key"}
		lookupErr := errors.New("connection reset by peer")
		stub := &ss0009StubDBTX{
			insertErr: insertErr,
			lookupRow: ss0009Row{err: lookupErr},
		}
		repo := NewPaymentRepo(stub)
		ref := newCandidate()

		err := repo.CreateOrUpdateRefund(context.Background(), ref)
		if err == nil {
			t.Fatal("expected error when lookup fails after uq_refund_idempotency, got nil")
		}
		if !errors.Is(err, lookupErr) {
			t.Fatalf("expected lookup error to be preserved in returned error, got: %v", err)
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "uq_refund_idempotency" {
			t.Fatalf("expected original 23505 uq_refund_idempotency error to be preserved, got: %v", err)
		}
	})

	t.Run("23505 on unrelated constraint propagates error without lookup", func(t *testing.T) {
		insertErr := &pgconn.PgError{Code: "23505", ConstraintName: "uq_refunds_reference", Message: "duplicate reference"}
		stub := &ss0009StubDBTX{
			insertErr: insertErr,
			lookupRow: ss0009CanonicalRow(canonicalID, paymentID, propertyID, idemKey, 50000, domain.RefundStatusPending, now),
		}
		repo := NewPaymentRepo(stub)
		ref := newCandidate()
		origID := ref.ID

		err := repo.CreateOrUpdateRefund(context.Background(), ref)
		if !errors.Is(err, insertErr) {
			t.Fatalf("expected original insert error, got %v", err)
		}
		if stub.lookupCalled != 0 {
			t.Fatalf("expected no fallback lookup on uq_refunds_reference, got %d", stub.lookupCalled)
		}
		if ref.ID != origID {
			t.Fatalf("expected ref.ID unchanged (%s), got %s", origID, ref.ID)
		}
	})

	t.Run("foreign key violation propagates error without lookup", func(t *testing.T) {
		insertErr := &pgconn.PgError{Code: "23503", ConstraintName: "gateway_refunds_property_id_fkey", Message: "fk violation"}
		stub := &ss0009StubDBTX{
			insertErr: insertErr,
			lookupRow: ss0009CanonicalRow(canonicalID, paymentID, propertyID, idemKey, 50000, domain.RefundStatusPending, now),
		}
		repo := NewPaymentRepo(stub)
		ref := newCandidate()

		err := repo.CreateOrUpdateRefund(context.Background(), ref)
		if !errors.Is(err, insertErr) {
			t.Fatalf("expected original 23503 error, got %v", err)
		}
		if stub.lookupCalled != 0 {
			t.Fatalf("expected no fallback lookup on 23503, got %d", stub.lookupCalled)
		}
	})

	t.Run("connection failure propagates error without lookup", func(t *testing.T) {
		connErr := errors.New("dial tcp: connection refused")
		stub := &ss0009StubDBTX{
			insertErr: connErr,
			lookupRow: ss0009CanonicalRow(canonicalID, paymentID, propertyID, idemKey, 50000, domain.RefundStatusPending, now),
		}
		repo := NewPaymentRepo(stub)
		ref := newCandidate()

		err := repo.CreateOrUpdateRefund(context.Background(), ref)
		if !errors.Is(err, connErr) {
			t.Fatalf("expected original connection error, got %v", err)
		}
		if stub.lookupCalled != 0 {
			t.Fatalf("expected no fallback lookup on connection error, got %d", stub.lookupCalled)
		}
	})

	t.Run("23505 on uq_refund_idempotency inside tx does not run doomed lookup", func(t *testing.T) {
		insertErr := &pgconn.PgError{Code: "23505", ConstraintName: "uq_refund_idempotency", Message: "duplicate key"}
		stub := &ss0009StubDBTX{
			insertErr: insertErr,
			lookupRow: ss0009Row{err: &pgconn.PgError{Code: "25P02", Message: "current transaction is aborted"}},
		}
		repo := NewPaymentRepo(stubTxDB{stub: stub})
		ref := newCandidate()

		err := repo.CreateOrUpdateRefund(context.Background(), ref)
		if !errors.Is(err, insertErr) {
			t.Fatalf("expected original 23505 error inside tx, got %v", err)
		}
		if stub.lookupCalled != 0 {
			t.Fatalf("expected no fallback lookup inside tx, got %d", stub.lookupCalled)
		}
	})

	t.Run("23505 on uq_refund_idempotency with ContextWithTx does not run doomed lookup", func(t *testing.T) {
		insertErr := &pgconn.PgError{Code: "23505", ConstraintName: "uq_refund_idempotency", Message: "duplicate key"}
		stub := &ss0009StubDBTX{
			insertErr: insertErr,
			lookupRow: ss0009Row{err: &pgconn.PgError{Code: "25P02", Message: "current transaction is aborted"}},
		}
		// Non-pgx.Tx DBTX (mirrors *ScopedDB routing via ContextWithTx).
		repo := NewPaymentRepo(stub)
		ctxWithTx := ContextWithTx(context.Background(), stubTxDB{stub: stub})
		ref := newCandidate()

		err := repo.CreateOrUpdateRefund(ctxWithTx, ref)
		if !errors.Is(err, insertErr) {
			t.Fatalf("expected original 23505 error with ContextWithTx, got %v", err)
		}
		if stub.lookupCalled != 0 {
			t.Fatalf("expected no fallback lookup with ContextWithTx, got %d", stub.lookupCalled)
		}
	})

	t.Run("non-23505 SQLSTATE with uq_refund_idempotency constraint propagates error without lookup", func(t *testing.T) {
		insertErr := &pgconn.PgError{Code: "23P01", ConstraintName: "uq_refund_idempotency", Message: "exclusion violation"}
		stub := &ss0009StubDBTX{
			insertErr: insertErr,
			lookupRow: ss0009CanonicalRow(canonicalID, paymentID, propertyID, idemKey, 50000, domain.RefundStatusPending, now),
		}
		repo := NewPaymentRepo(stub)
		ref := newCandidate()

		err := repo.CreateOrUpdateRefund(context.Background(), ref)
		if !errors.Is(err, insertErr) {
			t.Fatalf("expected original 23P01 error, got %v", err)
		}
		if stub.lookupCalled != 0 {
			t.Fatalf("expected no fallback lookup on non-23505 SQLSTATE, got %d", stub.lookupCalled)
		}
	})
}

func TestCreateOrUpdateRefund_IdempotencyFallback_LivePG(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 45*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	propID := uuid.New()
	tenantID := uuid.New()
	paymentID := uuid.New()
	canonicalID := uuid.New()
	otherRefundID := uuid.New()
	inviteCode := "S9" + uuid.New().String()[:6]
	cfPayID := "cf_pay_ss0009_" + uuid.New().String()[:8]
	idemKey := "idem_ss0009_" + uuid.New().String()[:8]
	takenRef := "ref_ss0009_taken_" + uuid.New().String()[:8]
	raceIdemKey := "idem_ss0009_race_" + uuid.New().String()[:8]

	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer ccancel()
		_, _ = pool.Exec(cctx, `DELETE FROM gateway_refunds WHERE payment_id = $1`, paymentID)
		_, _ = pool.Exec(cctx, `DELETE FROM payments WHERE id = $1`, paymentID)
		_, _ = pool.Exec(cctx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cctx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'SS0009 Test Property', 'Address', '+919999900091', 'ss0009@upi', 'Owner', 'ss0009@test.com', $2)`,
		propID, inviteCode,
	); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, 'SS0009 Tenant', '+919999900092', '101', 500000, 5, 'active')`,
		tenantID, propID,
	); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payments (id, tenant_id, property_id, amount, matched_by, provider, provider_payment_id, cf_payment_id, is_unapplied, created_at)
		VALUES ($1, $2, $3, 500000, 'cashfree', 'cashfree', $4, $4, TRUE, NOW())`,
		paymentID, tenantID, propID, cfPayID,
	); err != nil {
		t.Fatalf("insert payment: %v", err)
	}

	scopedCtx := requestscope.WithPropertyID(ctx, propID)
	repo := NewPaymentRepo(pool)

	// Seed canonical refund row for (paymentID, idemKey).
	cfCanon := "cf_ref_canon_" + uuid.New().String()[:8]
	seedKey := idemKey
	if err := repo.CreateOrUpdateRefund(scopedCtx, &domain.GatewayRefund{
		ID:               canonicalID,
		PaymentID:        paymentID,
		PropertyID:       propID,
		Provider:         "cashfree",
		ProviderRefundID: &cfCanon,
		CFRefundID:       &cfCanon,
		IdempotencyKey:   &seedKey,
		AmountPaise:      100000,
		Status:           domain.RefundStatusPending,
		Source:           "system",
		Reason:           "canonical refund",
	}); err != nil {
		t.Fatalf("seed canonical refund: %v", err)
	}

	// Seed an unrelated refund owning takenRef so we can trigger 23505 on uq_refunds_reference.
	cfOther := "cf_ref_other_" + uuid.New().String()[:8]
	if err := repo.CreateOrUpdateRefund(scopedCtx, &domain.GatewayRefund{
		ID:               otherRefundID,
		PaymentID:        paymentID,
		PropertyID:       propID,
		Provider:         "cashfree",
		ProviderRefundID: &cfOther,
		CFRefundID:       &cfOther,
		RefundReference:  &takenRef,
		AmountPaise:      50000,
		Status:           domain.RefundStatusInitiated,
		Source:           "system",
		Reason:           "other refund",
	}); err != nil {
		t.Fatalf("seed other refund: %v", err)
	}

	t.Run("expected 23505 on uq_refund_idempotency resolves to canonical refund", func(t *testing.T) {
		k := idemKey
		dup := &domain.GatewayRefund{
			ID:             uuid.New(),
			PaymentID:      paymentID,
			PropertyID:     propID,
			Provider:       "cashfree",
			IdempotencyKey: &k,
			AmountPaise:    100000,
			Status:         domain.RefundStatusInitiated,
			Source:         "system",
			Reason:         "duplicate attempt",
		}
		if err := repo.CreateOrUpdateRefund(scopedCtx, dup); err != nil {
			t.Fatalf("expected canonical fallback nil error, got %v", err)
		}
		if dup.ID != canonicalID {
			t.Fatalf("expected canonical ID %s, got %s", canonicalID, dup.ID)
		}
		if dup.Status != domain.RefundStatusPending {
			t.Fatalf("expected canonical status %s, got %s", domain.RefundStatusPending, dup.Status)
		}
	})

	t.Run("23505 on uq_refunds_reference must propagate even when idempotency row exists", func(t *testing.T) {
		k := idemKey
		dupRef := takenRef
		attempt := &domain.GatewayRefund{
			ID:              canonicalID,
			PaymentID:       paymentID,
			PropertyID:      propID,
			Provider:        "cashfree",
			RefundReference: &dupRef,
			IdempotencyKey:  &k,
			AmountPaise:     100000,
			Status:          domain.RefundStatusPending,
			Source:          "system",
			Reason:          "conflicting reference update",
		}
		err := repo.CreateOrUpdateRefund(scopedCtx, attempt)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "uq_refunds_reference" {
			t.Fatalf("expected SQLSTATE 23505 on uq_refunds_reference, got: %v", err)
		}
	})

	t.Run("foreign key violation must propagate", func(t *testing.T) {
		// Use a distinct idempotency key because PostgreSQL checks unique indexes
		// (uq_refund_idempotency) before foreign-key AFTER triggers (23503).
		k := idemKey + "_fk"
		badUser := uuid.New()
		attempt := &domain.GatewayRefund{
			ID:             uuid.New(),
			PaymentID:      paymentID,
			PropertyID:     propID,
			Provider:       "cashfree",
			IdempotencyKey: &k,
			AmountPaise:    50000,
			Status:         domain.RefundStatusInitiated,
			Source:         "owner",
			InitiatedBy:    &badUser,
			Reason:         "invalid initiated_by fk",
		}
		err := repo.CreateOrUpdateRefund(scopedCtx, attempt)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
			t.Fatalf("expected SQLSTATE 23503 foreign key violation, got: %v", err)
		}
	})

	t.Run("check violation must propagate even when idempotency row exists", func(t *testing.T) {
		k := idemKey
		attempt := &domain.GatewayRefund{
			ID:             uuid.New(),
			PaymentID:      paymentID,
			PropertyID:     propID,
			Provider:       "cashfree",
			IdempotencyKey: &k,
			AmountPaise:    0,
			Status:         domain.RefundStatusInitiated,
			Source:         "system",
			Reason:         "invalid zero amount",
		}
		err := repo.CreateOrUpdateRefund(scopedCtx, attempt)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("expected SQLSTATE 23514 check violation, got: %v", err)
		}
	})

	t.Run("concurrent duplicate requests produce one canonical refund", func(t *testing.T) {
		const workers = 4
		start := make(chan struct{})
		results := make([]*domain.GatewayRefund, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			idx := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				k := raceIdemKey
				ref := &domain.GatewayRefund{
					ID:             uuid.New(),
					PaymentID:      paymentID,
					PropertyID:     propID,
					Provider:       "cashfree",
					IdempotencyKey: &k,
					AmountPaise:    25000,
					Status:         domain.RefundStatusInitiated,
					Source:         "system",
					Reason:         "concurrent duplicate",
				}
				<-start
				errs[idx] = repo.CreateOrUpdateRefund(scopedCtx, ref)
				results[idx] = ref
			}()
		}
		close(start)
		wg.Wait()

		var winnerID uuid.UUID
		for i := 0; i < workers; i++ {
			if errs[i] != nil {
				t.Fatalf("worker %d failed: %v", i, errs[i])
			}
			if winnerID == uuid.Nil {
				winnerID = results[i].ID
			} else if results[i].ID != winnerID {
				t.Fatalf("worker %d returned ID %s, want canonical %s", i, results[i].ID, winnerID)
			}
		}

		var count int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM gateway_refunds WHERE payment_id = $1 AND idempotency_key = $2`, paymentID, raceIdemKey).Scan(&count); err != nil {
			t.Fatalf("count race refunds: %v", err)
		}
		if count != 1 {
			t.Fatalf("expected exactly 1 canonical refund row, got %d", count)
		}
	})

	t.Run("23505 on uq_refund_idempotency inside real tx returns 23505 without 25P02", func(t *testing.T) {
		tx, err := pool.Begin(scopedCtx)
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()

		k := idemKey
		dup := &domain.GatewayRefund{
			ID:             uuid.New(),
			PaymentID:      paymentID,
			PropertyID:     propID,
			Provider:       "cashfree",
			IdempotencyKey: &k,
			AmountPaise:    100000,
			Status:         domain.RefundStatusInitiated,
			Source:         "system",
			Reason:         "duplicate inside tx",
		}
		err = NewPaymentRepo(tx).CreateOrUpdateRefund(scopedCtx, dup)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "uq_refund_idempotency" {
			t.Fatalf("expected SQLSTATE 23505 on uq_refund_idempotency inside tx (not 25P02), got: %v", err)
		}
	})
}
