package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func assertPgCode(t *testing.T, err error, wantCode, label string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected SQLSTATE %s, got nil", label, wantCode)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != wantCode {
		t.Fatalf("%s: expected SQLSTATE %s, got err=%v", label, wantCode, err)
	}
}

func TestP3C2_LivePG_ReconciliationExceptionsRLS(t *testing.T) {
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect to Postgres (%v)", err))
	}
	defer pool.Close()

	var dbName, dbUser, pgVersion string
	if err := pool.QueryRow(ctx, `SELECT current_database(), current_user, version()`).Scan(&dbName, &dbUser, &pgVersion); err != nil {
		t.Fatalf("query target metadata: %v", err)
	}
	t.Logf("Target verified: db=%s user=%s version=%s", dbName, dbUser, pgVersion)
	if dbName != "pg_test" {
		t.Fatalf("unexpected database %q; expected pg_test", dbName)
	}
	if err := Migrate(ctx, pool, "../../migrations"); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	// Seed two isolated properties, users, tenants, dues, payments, and a financial_correction.
	propA := uuid.New()
	propB := uuid.New()
	ownerID := uuid.New()
	opsUserID := uuid.New()
	tenantA1 := uuid.New()
	tenantA2 := uuid.New()
	dueA1 := uuid.New()
	dueA2 := uuid.New()
	origPayID := uuid.New()
	revPayID := uuid.New()
	replPayID := uuid.New()
	otherTenantPayID := uuid.New()
	corrID := uuid.New()
	suffix := uuid.New().String()[:8]
	now := time.Now().UTC().Truncate(time.Second)

	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, token_version)
		VALUES ($1, $2, 'owner', 1), ($3, $4, 'owner', 1)`,
		ownerID, fmt.Sprintf("+91981%07d", time.Now().UnixNano()%10000000),
		opsUserID, fmt.Sprintf("+91982%07d", (time.Now().UnixNano()+1)%10000000),
	); err != nil {
		t.Fatalf("seed users: %v", err)
	}
	for i, pid := range []uuid.UUID{propA, propB} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
			VALUES ($1, $2, '1 P3C2 Rd', '+919999900033', 'p3@upi', 'P3 Owner', $3, $4)`,
			pid, fmt.Sprintf("P3C2 PG %d", i), fmt.Sprintf("p3c2-%d-%s@test.com", i, suffix), fmt.Sprintf("P3%d%s", i, suffix[:5]),
		); err != nil {
			t.Fatalf("seed property %d: %v", i, err)
		}
	}

	// Clean up mutable rows on teardown (financial_corrections is immutable per trg_financial_corrections_immutable,
	// so rows anchored by FK to financial_corrections are left only if immutable trigger blocks delete; we clean
	// all non-immutable rows and payment_reconciliation_exceptions cleanly).
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM outbox_events WHERE property_id IN ($1, $2)`, propA, propB)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM ledger_outbox_events WHERE property_id IN ($1, $2)`, propA, propB)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_reconciliation_exceptions WHERE property_id IN ($1, $2)`, propA, propB)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM refund_allocations WHERE due_id IN ($1, $2)`, dueA1, dueA2)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM gateway_refunds WHERE property_id IN ($1, $2)`, propA, propB)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_allocations WHERE due_id IN ($1, $2)`, dueA1, dueA2)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propB)
	}()

	for i, tid := range []uuid.UUID{tenantA1, tenantA2} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status)
			VALUES ($1, $2, $3, $4, 100000, 1, 'active')`,
			tid, propA, fmt.Sprintf("P3C2 Tenant %d", i), fmt.Sprintf("+91983%07d", (time.Now().UnixNano()+int64(i))%10000000),
		); err != nil {
			t.Fatalf("seed tenant %d: %v", i, err)
		}
	}
	for i, pair := range []struct {
		dueID, tenantID uuid.UUID
		code            string
	}{
		{dueA1, tenantA1, fmt.Sprintf("P3A%s", suffix[:4])},
		{dueA2, tenantA2, fmt.Sprintf("P3B%s", suffix[:4])},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO dues (id, due_code, tenant_id, property_id, kind, amount, original_amount, period_start, period_end, due_date, status)
			VALUES ($1, $2, $3, $4, 'rent', 100000, 100000, '2026-12-01', '2026-12-31', '2026-12-05', 'paid')`,
			pair.dueID, pair.code, pair.tenantID, propA,
		); err != nil {
			t.Fatalf("seed due %d: %v", i, err)
		}
	}

	// Seed original payment, reversal payment, replacement payment (all tenantA1), plus unrelated payment (tenantA2).
	if _, err := pool.Exec(ctx, `
		INSERT INTO payments (id, property_id, due_id, tenant_id, amount, matched_by, provider, matched_at)
		VALUES
			($1, $2, $3, $4,  100000, 'manual', 'manual',     $5),
			($6, $2, $3, $4, -100000, 'manual', 'correction', $5),
			($7, $2, $3, $4,   90000, 'manual', 'correction', $5),
			($8, $2, $9, $10, 100000, 'manual', 'manual',     $5)`,
		origPayID, propA, dueA1, tenantA1, now,
		revPayID, replPayID, otherTenantPayID, dueA2, tenantA2,
	); err != nil {
		t.Fatalf("seed payments: %v", err)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO financial_corrections (id, property_id, original_payment_id, reversal_payment_id, corrected_payment_id, reason, corrected_by, occurred_at)
		VALUES ($1, $2, $3, $4, $5, 'P3C2 correction test', $6, $7)`,
		corrID, propA, origPayID, revPayID, replPayID, ownerID, now,
	); err != nil {
		t.Fatalf("seed financial_correction: %v", err)
	}

	seedRefund := func(id, payID, dueID uuid.UUID, refStr, idemKey string, amount int64, status string) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin seed refund: %v", err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `
			INSERT INTO gateway_refunds (id, property_id, payment_id, provider, refund_reference, idempotency_key, amount_paise, status, source, initiated_by, reason)
			VALUES ($1, $2, $3, 'cashfree', $4, $5, $6, $7, 'owner', $8, 'P3C2 test refund')`,
			id, propA, payID, refStr, idemKey, amount, status, ownerID,
		); err != nil {
			t.Fatalf("insert gateway_refund %s: %v", refStr, err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO refund_allocations (refund_id, due_id, amount_paise)
			VALUES ($1, $2, $3)`,
			id, dueID, amount,
		); err != nil {
			t.Fatalf("insert refund_allocation %s: %v", refStr, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit seed refund %s: %v", refStr, err)
		}
	}

	// Seed a pending refund on origPayID (50000 <= 90000 replacement cap).
	rfID := uuid.New()
	rfRef := "rf_p3c2_" + suffix
	ref := &domain.GatewayRefund{
		ID:              rfID,
		PaymentID:       origPayID,
		PropertyID:      propA,
		Provider:        "cashfree",
		RefundReference: &rfRef,
		AmountPaise:     50000,
		Status:          domain.RefundStatusPending,
		Source:          "owner",
		InitiatedBy:     &ownerID,
		Reason:          "P3C2 test refund",
	}
	seedRefund(rfID, origPayID, dueA1, rfRef, "idem-p3c2-"+suffix, 50000, "pending")

	ctxA := requestscope.WithPropertyID(ctx, propA)
	ctxB := requestscope.WithPropertyID(ctx, propB)
	appPayRepo := NewPaymentRepo(NewScopedDB(pool)) // DBRoleApp (pgapp_app)

	// ── P-3: pgapp_app ReconcileRefundTransition & GetOpenReconciliationExceptionsBatch ──
	t.Run("P3_pgapp_app_ReconcileRefundTransition_inserts_open_exception", func(t *testing.T) {
		if err := appPayRepo.ReconcileRefundTransition(ctxA, ref, domain.RefundStatusSucceeded); err != nil {
			t.Fatalf("ReconcileRefundTransition under pgapp_app failed: %v", err)
		}
		// Repeated call under pgapp_app must be idempotent (ON CONFLICT DO NOTHING).
		cp := *ref
		if err := appPayRepo.ReconcileRefundTransition(ctxA, &cp, domain.RefundStatusSucceeded); err != nil {
			t.Fatalf("repeated ReconcileRefundTransition under pgapp_app failed: %v", err)
		}

		// GetOpenReconciliationExceptionsBatch under pgapp_app for propA -> sees open exception.
		openA, availA, err := appPayRepo.GetOpenReconciliationExceptionsBatch(ctxA, []uuid.UUID{origPayID})
		if err != nil || !availA || !openA[origPayID] {
			t.Fatalf("GetOpenReconciliationExceptionsBatch propA: open=%v avail=%v err=%v", openA, availA, err)
		}

		// Cross-property SELECT (propB) -> returns empty map (RLS isolates propA).
		openB, availB, err := appPayRepo.GetOpenReconciliationExceptionsBatch(ctxB, []uuid.UUID{origPayID})
		if err != nil || !availB || openB[origPayID] {
			t.Fatalf("GetOpenReconciliationExceptionsBatch propB should not see propA: open=%v avail=%v err=%v", openB, availB, err)
		}

		// Unset property scope -> fails closed (0 rows visible under SELECT, RLS rejects INSERT).
		openUnset, availUnset, err := appPayRepo.GetOpenReconciliationExceptionsBatch(ctx, []uuid.UUID{origPayID})
		if err != nil || !availUnset || openUnset[origPayID] {
			t.Fatalf("GetOpenReconciliationExceptionsBatch unset scope should see 0 rows: open=%v avail=%v err=%v", openUnset, availUnset, err)
		}
	})

	t.Run("P3_pgapp_app_denies_cross_property_preresolved_unset_update_delete", func(t *testing.T) {
		// Seed a second refund for negative insert tests (20000; 50000+20000 <= 90000 cap).
		rf2ID := uuid.New()
		seedRefund(rf2ID, origPayID, dueA1, "rf2_p3c2_"+suffix, "idem2-p3c2-"+suffix, 20000, "succeeded")

		// 1. Cross-property INSERT (ctxB inserting propA row) -> 42501.
		err := WithinTx(ctxB, pool, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctxB, `
				INSERT INTO payment_reconciliation_exceptions (property_id, payment_id, refund_id, correction_id, exception_type, amount_paise, status)
				VALUES ($1, $2, $3, $4, 'refund_after_correction', 50000, 'open')`,
				propA, origPayID, rf2ID, corrID)
			return e
		})
		assertPgCode(t, err, "42501", "pgapp_app cross-property INSERT")

		// 2. Unset app.current_property_id INSERT -> 42501.
		err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctx, `
				INSERT INTO payment_reconciliation_exceptions (property_id, payment_id, refund_id, correction_id, exception_type, amount_paise, status)
				VALUES ($1, $2, $3, $4, 'refund_after_correction', 50000, 'open')`,
				propA, origPayID, rf2ID, corrID)
			return e
		})
		assertPgCode(t, err, "42501", "pgapp_app unset-scope INSERT")

		// 3. Pre-resolved INSERT by pgapp_app -> 42501 (WITH CHECK requires status='open', resolved_by IS NULL, resolved_at IS NULL).
		err = WithinTx(ctxA, pool, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctxA, `
				INSERT INTO payment_reconciliation_exceptions (property_id, payment_id, refund_id, correction_id, exception_type, amount_paise, status, resolved_by, resolved_at, resolution_note)
				VALUES ($1, $2, $3, $4, 'refund_after_correction', 50000, 'resolved', $5, NOW(), 'forged resolution')`,
				propA, origPayID, rf2ID, corrID, ownerID)
			return e
		})
		assertPgCode(t, err, "42501", "pgapp_app pre-resolved INSERT")

		// 3b. Open INSERT with non-null resolution_note by pgapp_app -> 42501.
		err = WithinTx(ctxA, pool, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctxA, `
				INSERT INTO payment_reconciliation_exceptions (property_id, payment_id, refund_id, correction_id, exception_type, amount_paise, status, resolution_note)
				VALUES ($1, $2, $3, $4, 'refund_after_correction', 20000, 'open', 'injected note')`,
				propA, origPayID, rf2ID, corrID)
			return e
		})
		assertPgCode(t, err, "42501", "pgapp_app open INSERT with resolution_note")

		// 4. UPDATE by pgapp_app -> 42501 (no UPDATE privilege).
		err = WithinTx(ctxA, pool, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctxA, `UPDATE payment_reconciliation_exceptions SET status = 'investigating' WHERE refund_id = $1`, rfID)
			return e
		})
		assertPgCode(t, err, "42501", "pgapp_app UPDATE")

		// 5. DELETE by pgapp_app -> 42501 (no DELETE privilege).
		err = WithinTx(ctxA, pool, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctxA, `DELETE FROM payment_reconciliation_exceptions WHERE refund_id = $1`, rfID)
			return e
		})
		assertPgCode(t, err, "42501", "pgapp_app DELETE")
	})

	// ── C-2: pgapp_platform_ops resolution + trigger validation + zero direct financial_corrections SELECT ──
	t.Run("C2_pgapp_platform_ops_resolve_and_hardened_trigger", func(t *testing.T) {
		// 1. Direct SELECT on financial_corrections by pgapp_platform_ops MUST remain denied (42501).
		err := WithinPlatformOpsTx(ctx, pool, func(tx pgx.Tx) error {
			var cnt int
			return tx.QueryRow(ctx, `SELECT COUNT(*) FROM financial_corrections`).Scan(&cnt)
		})
		assertPgCode(t, err, "42501", "pgapp_platform_ops direct SELECT on financial_corrections")

		// 2. Valid transition: open -> investigating -> resolved by pgapp_platform_ops MUST succeed!
		if err := WithinPlatformOpsTx(ctx, pool, func(tx pgx.Tx) error {
			tag, e := tx.Exec(ctx, `
				UPDATE payment_reconciliation_exceptions
				SET status = 'investigating', updated_at = NOW()
				WHERE refund_id = $1`, rfID)
			if e != nil {
				return e
			}
			if tag.RowsAffected() != 1 {
				return fmt.Errorf("expected 1 row updated to investigating, got %d", tag.RowsAffected())
			}
			return nil
		}); err != nil {
			t.Fatalf("pgapp_platform_ops open->investigating failed: %v", err)
		}

		// Reversing investigating -> open must be rejected (23514).
		err = WithinPlatformOpsTx(ctx, pool, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctx, `
				UPDATE payment_reconciliation_exceptions
				SET status = 'open', updated_at = NOW()
				WHERE refund_id = $1`, rfID)
			return e
		})
		assertPgCode(t, err, "23514", "pgapp_platform_ops investigating->open transition")

		// Mutating immutable amount_paise on UPDATE must be rejected (23514).
		err = WithinPlatformOpsTx(ctx, pool, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctx, `
				UPDATE payment_reconciliation_exceptions
				SET amount_paise = 1, updated_at = NOW()
				WHERE refund_id = $1`, rfID)
			return e
		})
		assertPgCode(t, err, "23514", "pgapp_platform_ops immutable amount_paise tamper")

		// Valid resolution: investigating -> resolved by pgapp_platform_ops succeeds!
		if err := WithinPlatformOpsTx(ctx, pool, func(tx pgx.Tx) error {
			tag, e := tx.Exec(ctx, `
				UPDATE payment_reconciliation_exceptions
				SET status = 'resolved', resolved_by = $2, resolved_at = NOW(), resolution_note = 'Verified against gateway settlement', updated_at = NOW()
				WHERE refund_id = $1`, rfID, opsUserID)
			if e != nil {
				return e
			}
			if tag.RowsAffected() != 1 {
				return fmt.Errorf("expected 1 row resolved, got %d", tag.RowsAffected())
			}
			return nil
		}); err != nil {
			t.Fatalf("pgapp_platform_ops resolve failed: %v", err)
		}

		// Reopening a resolved exception must be rejected (23514).
		err = WithinPlatformOpsTx(ctx, pool, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctx, `
				UPDATE payment_reconciliation_exceptions
				SET status = 'open', resolved_by = NULL, resolved_at = NULL, updated_at = NOW()
				WHERE refund_id = $1`, rfID)
			return e
		})
		assertPgCode(t, err, "23514", "pgapp_platform_ops reopen resolved exception")

		// Post-resolution audit tampering (resolution_note, resolved_by, id, created_at) must be rejected (23514).
		err = WithinPlatformOpsTx(ctx, pool, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctx, `
				UPDATE payment_reconciliation_exceptions
				SET resolution_note = 'rewritten audit note', updated_at = NOW()
				WHERE refund_id = $1`, rfID)
			return e
		})
		assertPgCode(t, err, "23514", "pgapp_platform_ops post-resolution resolution_note tamper")

		err = WithinPlatformOpsTx(ctx, pool, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctx, `
				UPDATE payment_reconciliation_exceptions
				SET created_at = NOW() - INTERVAL '1 day', updated_at = NOW()
				WHERE refund_id = $1`, rfID)
			return e
		})
		assertPgCode(t, err, "23514", "pgapp_platform_ops immutable created_at tamper")

		// After resolution, GetOpenReconciliationExceptionsBatch under pgapp_app returns empty for origPayID.
		openAfter, availAfter, err := appPayRepo.GetOpenReconciliationExceptionsBatch(ctxA, []uuid.UUID{origPayID})
		if err != nil || !availAfter || openAfter[origPayID] {
			t.Fatalf("expected origPayID no longer open after resolution: open=%v avail=%v err=%v", openAfter, availAfter, err)
		}

		// 3. Valid corrected_payment_id participation + direct open -> resolved transition succeeds.
		rfReplID := uuid.New()
		seedRefund(rfReplID, replPayID, dueA1, "rf_repl_"+suffix, "idem_repl_"+suffix, 10000, "succeeded")
		if err := WithinTx(ctxA, pool, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctxA, `
				INSERT INTO payment_reconciliation_exceptions (property_id, payment_id, refund_id, correction_id, exception_type, amount_paise, status)
				VALUES ($1, $2, $3, $4, 'refund_after_correction', 10000, 'open')`,
				propA, replPayID, rfReplID, corrID)
			return e
		}); err != nil {
			t.Fatalf("valid corrected_payment_id insert under pgapp_app failed: %v", err)
		}
		if err := WithinPlatformOpsTx(ctx, pool, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctx, `
				UPDATE payment_reconciliation_exceptions
				SET status = 'resolved', resolved_by = $2, resolved_at = NOW(), resolution_note = 'Direct open to resolved', updated_at = NOW()
				WHERE refund_id = $1`, rfReplID, opsUserID)
			return e
		}); err != nil {
			t.Fatalf("direct open->resolved by pgapp_platform_ops failed: %v", err)
		}

		// 4. Non-mutation-blind wrong-tenant trigger test:
		// Seed a correction whose original_payment_id belongs to tenantA1 and corrected_payment_id
		// belongs to tenantA2 (so payment_id IN (orig, rev, corr) is TRUE, and ONLY the same-tenant
		// check p_target.tenant_id IS NOT DISTINCT FROM p_orig.tenant_id rejects it with 23514!).
		origPay2ID := uuid.New()
		corrWrongTenantID := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO payments (id, property_id, due_id, tenant_id, amount, matched_by, provider, matched_at)
			VALUES ($1, $2, $3, $4, 50000, 'manual', 'manual', $5)`,
			origPay2ID, propA, dueA1, tenantA1, now,
		); err != nil {
			t.Fatalf("seed origPay2: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO financial_corrections (id, property_id, original_payment_id, corrected_payment_id, reason, corrected_by, occurred_at)
			VALUES ($1, $2, $3, $4, 'P3C2 cross-tenant trigger test', $5, $6)`,
			corrWrongTenantID, propA, origPay2ID, otherTenantPayID, ownerID, now,
		); err != nil {
			t.Fatalf("seed cross-tenant correction: %v", err)
		}
		rfOtherID := uuid.New()
		seedRefund(rfOtherID, otherTenantPayID, dueA2, "rf_other_"+suffix, "idem_other_"+suffix, 50000, "succeeded")
		err = WithinMaintTx(ctx, pool, "p3c2_wrong_tenant_test", func(tx pgx.Tx) error {
			_, e := tx.Exec(ctx, `
				INSERT INTO payment_reconciliation_exceptions (property_id, payment_id, refund_id, correction_id, exception_type, amount_paise, status)
				VALUES ($1, $2, $3, $4, 'refund_after_correction', 50000, 'open')`,
				propA, otherTenantPayID, rfOtherID, corrWrongTenantID)
			return e
		})
		assertPgCode(t, err, "23514", "trigger rejects linked payment with mismatched tenant")

		// 5. Missing/unlinked correction_id rejected by trigger (23514).
		err = WithinMaintTx(ctx, pool, "p3c2_missing_corr_test", func(tx pgx.Tx) error {
			_, e := tx.Exec(ctx, `
				INSERT INTO payment_reconciliation_exceptions (property_id, payment_id, refund_id, correction_id, exception_type, amount_paise, status)
				VALUES ($1, $2, $3, $4, 'refund_after_correction', 50000, 'open')`,
				propA, otherTenantPayID, rfOtherID, uuid.New())
			return e
		})
		assertPgCode(t, err, "23514", "trigger rejects missing correction_id")

		// 6. Live catalog invariants: role attributes, CREATE revoked, FORCE RLS, SECURITY DEFINER, non-inheriting membership.
		var rolSuper, rolBypassRLS, rolCanLogin, rolInherit bool
		if err := pool.QueryRow(ctx, `
			SELECT rolsuper, rolbypassrls, rolcanlogin, rolinherit
			FROM pg_roles WHERE rolname = 'pgapp_recon_trigger_validator'`).Scan(&rolSuper, &rolBypassRLS, &rolCanLogin, &rolInherit); err != nil {
			t.Fatalf("query validator role attributes: %v", err)
		}
		if rolSuper || rolBypassRLS || rolCanLogin || rolInherit {
			t.Fatalf("unexpected validator role flags: super=%v bypassrls=%v login=%v inherit=%v", rolSuper, rolBypassRLS, rolCanLogin, rolInherit)
		}
		var hasCreate bool
		if err := pool.QueryRow(ctx, `SELECT has_schema_privilege('pgapp_recon_trigger_validator', 'public', 'CREATE')`).Scan(&hasCreate); err != nil {
			t.Fatalf("check schema CREATE privilege: %v", err)
		}
		if hasCreate {
			t.Fatal("pgapp_recon_trigger_validator must NOT retain CREATE on schema public")
		}
		var secDef bool
		var ownerName string
		if err := pool.QueryRow(ctx, `
			SELECT p.prosecdef, r.rolname
			FROM pg_proc p
			JOIN pg_roles r ON r.oid = p.proowner
			WHERE p.proname = 'trg_validate_pay_recon_exc_correction_link'`).Scan(&secDef, &ownerName); err != nil {
			t.Fatalf("query trigger pg_proc: %v", err)
		}
		if !secDef || ownerName != "pgapp_recon_trigger_validator" {
			t.Fatalf("unexpected trigger pg_proc: secdef=%v owner=%q", secDef, ownerName)
		}
		for _, tbl := range []string{"financial_corrections", "payments", "payment_reconciliation_exceptions"} {
			var forced bool
			if err := pool.QueryRow(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE relname = $1 AND relnamespace = 'public'::regnamespace`, tbl).Scan(&forced); err != nil {
				t.Fatalf("query FORCE RLS on %s: %v", tbl, err)
			}
			if !forced {
				t.Fatalf("expected FORCE ROW LEVEL SECURITY on %s", tbl)
			}
		}
		var runtimeMemberCount int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM pg_auth_members m
			JOIN pg_roles grp ON grp.oid = m.roleid
			JOIN pg_roles mem ON mem.oid = m.member
			WHERE grp.rolname = 'pgapp_recon_trigger_validator'
			  AND mem.rolname IN ('pgapp_app', 'pgapp_maint', 'pgapp_worker', 'pgapp_platform_ops')`).Scan(&runtimeMemberCount); err != nil {
			t.Fatalf("query pg_auth_members: %v", err)
		}
		if runtimeMemberCount != 0 {
			t.Fatalf("runtime roles must not be members of pgapp_recon_trigger_validator, got %d", runtimeMemberCount)
		}
		var ownerInheritOpt bool
		if err := pool.QueryRow(ctx, `
			SELECT m.inherit_option
			FROM pg_auth_members m
			JOIN pg_roles grp ON grp.oid = m.roleid
			JOIN pg_roles mem ON mem.oid = m.member
			WHERE grp.rolname = 'pgapp_recon_trigger_validator'
			  AND mem.rolname = current_user`).Scan(&ownerInheritOpt); err != nil {
			t.Fatalf("query current_user inherit_option: %v", err)
		}
		if ownerInheritOpt {
			t.Fatal("current_user membership in pgapp_recon_trigger_validator must have inherit_option = false")
		}
	})
}
