package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

func TestAuthAuditRepoNilFailsClosed(t *testing.T) {
	var nilRepo *AuthAuditRepo
	if err := nilRepo.Record(context.Background(), AuthAuditEvent{EventType: "auth.login", Outcome: "failure"}); err == nil {
		t.Fatal("expected nil AuthAuditRepo.Record to return error")
	}
	if err := NewAuthAuditRepo(nil).Record(context.Background(), AuthAuditEvent{EventType: "auth.login", Outcome: "failure"}); err == nil {
		t.Fatal("expected uninitialized AuthAuditRepo.Record to return error")
	}
}

func TestAuthAuditEventsAppInsertOnlyAndAppendOnly(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 60*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	eventID := uuid.New()
	actorID := uuid.New()

	event := AuthAuditEvent{
		ID:                  eventID,
		EventType:           "auth.login",
		Outcome:             "success",
		ActorID:             &actorID,
		SubjectUserID:       &actorID,
		AuthMethod:          "firebase",
		ClientIPFingerprint: AuthAuditFingerprint("test-secret", "client_ip", "127.0.0.1"),
	}

	err := WithinTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
			return fmt.Errorf("set local role pgapp_app: %w", err)
		}
		repo := NewAuthAuditRepo(tx)
		if err := repo.Record(ctx, event); err != nil {
			return fmt.Errorf("first insert: %w", err)
		}
		if err := repo.Record(ctx, event); err != nil {
			return fmt.Errorf("duplicate insert must be harmless: %w", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("pgapp_app insert into auth_audit_events failed: %v", err)
	}
	var insertedCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM auth_audit_events WHERE id = $1`, eventID).Scan(&insertedCount); err != nil {
		t.Fatalf("count auth_audit_events by id: %v", err)
	}
	if insertedCount != 1 {
		t.Fatalf("expected exactly 1 row after duplicate insert of %s, got %d", eventID, insertedCount)
	}
	defer func() {
		// Cleanup via trigger bypass is intentionally blocked; test uses unique IDs.
		_ = eventID
	}()

	// Verify pgapp_app cannot UPDATE or DELETE rows in auth_audit_events.
	err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SAVEPOINT sp_upd"); err != nil {
			return err
		}
		_, updErr := tx.Exec(ctx, `UPDATE auth_audit_events SET outcome = 'failure' WHERE id = $1`, eventID)
		if updErr == nil {
			return fmt.Errorf("expected UPDATE on auth_audit_events to fail for pgapp_app")
		}
		if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_upd"); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("update guard check failed: %v", err)
	}

	err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SAVEPOINT sp_del"); err != nil {
			return err
		}
		_, delErr := tx.Exec(ctx, `DELETE FROM auth_audit_events WHERE id = $1`, eventID)
		if delErr == nil {
			return fmt.Errorf("expected DELETE on auth_audit_events to fail for pgapp_app")
		}
		if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_del"); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("delete guard check failed: %v", err)
	}

	// Verify pgapp_app cannot SELECT from auth_audit_events (INSERT-only).
	err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SAVEPOINT sp_sel"); err != nil {
			return err
		}
		var cnt int
		selErr := tx.QueryRow(ctx, `SELECT COUNT(*) FROM auth_audit_events`).Scan(&cnt)
		if selErr == nil {
			return fmt.Errorf("expected SELECT on auth_audit_events to be denied for pgapp_app")
		}
		if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_sel"); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("select denial check failed: %v", err)
	}

	// Verify append-only trigger blocks UPDATE and DELETE independently of role grants (as table owner).
	if _, updErr := pool.Exec(ctx, `UPDATE auth_audit_events SET outcome = 'failure' WHERE id = $1`, eventID); updErr == nil {
		t.Fatal("expected append-only trigger to block privileged UPDATE on auth_audit_events")
	} else if !strings.Contains(updErr.Error(), "append-only") {
		t.Fatalf("expected append-only trigger error on UPDATE, got: %v", updErr)
	}
	if _, delErr := pool.Exec(ctx, `DELETE FROM auth_audit_events WHERE id = $1`, eventID); delErr == nil {
		t.Fatal("expected append-only trigger to block privileged DELETE on auth_audit_events")
	} else if !strings.Contains(delErr.Error(), "append-only") {
		t.Fatalf("expected append-only trigger error on DELETE, got: %v", delErr)
	}
}

func TestLiveUsers_ForceRLSAndAuthLookupIsolation(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 60*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	propA := uuid.New()
	propB := uuid.New()
	userA := uuid.New()
	userB := uuid.New()
	suffix := time.Now().UnixNano() % 10000000
	phoneA := fmt.Sprintf("+91971%07d", suffix)
	phoneB := fmt.Sprintf("+91972%07d", suffix)
	emailA := fmt.Sprintf("usera-%s@example.com", propA.String()[:8])
	emailB := fmt.Sprintf("userb-%s@example.com", propB.String()[:8])
	fbA := "fb-uid-a-" + propA.String()[:8]
	fbB := "fb-uid-b-" + propB.String()[:8]

	_, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'Users RLS Prop A', '1 A St', $3, 'a@upi', 'Owner A', $5, $7),
		       ($2, 'Users RLS Prop B', '2 B St', $4, 'b@upi', 'Owner B', $6, $8)
	`, propA, propB, phoneA, phoneB, emailA, emailB, "UA"+propA.String()[:6], "UB"+propB.String()[:6])
	if err != nil {
		t.Fatalf("insert properties: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM properties WHERE id IN ($1, $2)`, propA, propB)
	}()

	_, err = pool.Exec(ctx, `
		INSERT INTO users (id, phone, email, role, property_id, firebase_uid)
		VALUES ($1, $2, $3, 'owner', $4, $5),
		       ($6, $7, $8, 'owner', $9, $10)
	`, userA, phoneA, emailA, propA, fbA, userB, phoneB, emailB, propB, fbB)
	if err != nil {
		t.Fatalf("insert users: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id IN ($1, $2)`, userA, userB)
	}()

	// 1. pgapp_app with NO property or user context -> 0 rows.
	err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE id IN ($1, $2)`, userA, userB).Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return fmt.Errorf("expected 0 users without context, got %d", count)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("unscoped pgapp_app check failed: %v", err)
	}

	// 2. pgapp_app scoped to propA as userA (owner) -> only userA, never userB.
	err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT set_config('app.current_property_id', $1, true), set_config('app.current_user_id', $2, true), set_config('app.current_role', 'owner', true)", propA.String(), userA.String()); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE id IN ($1, $2)`, userA, userB).Scan(&count); err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf("expected 1 user for propA, got %d", count)
		}
		var gotID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT id FROM users WHERE id IN ($1, $2)`, userA, userB).Scan(&gotID); err != nil {
			return err
		}
		if gotID != userA {
			return fmt.Errorf("expected userA %s, got %s", userA, gotID)
		}
		// Cross-property INSERT must fail WITH CHECK.
		if _, err := tx.Exec(ctx, "SAVEPOINT sp_ins"); err != nil {
			return err
		}
		_, insErr := tx.Exec(ctx, `INSERT INTO users (id, phone, role, property_id) VALUES ($1, '+919777700099', 'tenant', $2)`, uuid.New(), propB)
		if insErr == nil {
			return fmt.Errorf("expected cross-property INSERT on users to fail")
		}
		if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_ins"); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("propA scoped pgapp_app check failed: %v", err)
	}

	// 3. pgapp_app with app.current_user_id = userA -> only userA.
	err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT set_config('app.current_user_id', $1, true)", userA.String()); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE id IN ($1, $2)`, userA, userB).Scan(&count); err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf("expected 1 self user row, got %d", count)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("self-user pgapp_app check failed: %v", err)
	}

	// 4. SECURITY DEFINER AuthIdentityRepo lookups work as pgapp_app without property/user GUC,
	//    and GetByID uses requestscope.WithUserID self-scope RLS.
	err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
			return err
		}
		repo := NewAuthIdentityRepo(tx, tx)
		u, err := repo.GetByPhone(ctx, phoneA)
		if err != nil || u.ID != userA {
			return fmt.Errorf("GetByPhone failed: u=%v err=%v", u, err)
		}
		u, err = repo.GetByEmail(ctx, emailB)
		if err != nil || u.ID != userB {
			return fmt.Errorf("GetByEmail failed: u=%v err=%v", u, err)
		}
		u, err = repo.GetByFirebaseUID(ctx, fbA)
		if err != nil || u.ID != userA {
			return fmt.Errorf("GetByFirebaseUID failed: u=%v err=%v", u, err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("SECURITY DEFINER auth lookup check failed: %v", err)
	}

	// 4b. ScopedDB + requestscope.WithUserID self-scope allows own row and denies other user.
	scoped := NewScopedDB(pool)
	selfCtx := requestscope.WithUserID(ctx, userA)
	selfRepo := NewAuthIdentityRepo(scoped, pool)
	if u, err := selfRepo.GetByID(selfCtx, userA); err != nil || u.ID != userA {
		t.Fatalf("ScopedDB self-scope GetByID(userA) failed: u=%v err=%v", u, err)
	}
	if _, err := selfRepo.GetByID(selfCtx, userB); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("expected pgx.ErrNoRows for self-scope GetByID(userB), got %v", err)
	}

	// 4c. pgapp_maint without property context fails closed (0 rows).
	err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_maint"); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE id IN ($1, $2)`, userA, userB).Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return fmt.Errorf("expected pgapp_maint without property context to see 0 users, got %d", count)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("pgapp_maint fail-closed check failed: %v", err)
	}

	// 5. Revoked user_identities row must return pgx.ErrNoRows (no legacy fallback).
	_, err = pool.Exec(ctx, `
		INSERT INTO user_identities (user_id, firebase_project_id, firebase_uid, provider, status, link_method)
		VALUES ($1, 'proj-1', $2, 'phone', 'revoked', 'signup')
	`, userA, fbA)
	if err != nil {
		t.Fatalf("insert revoked user_identity: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_identities WHERE firebase_uid = $1`, fbA)
	}()

	err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
			return err
		}
		repo := NewAuthIdentityRepo(tx, tx)
		_, err := repo.GetByFirebaseUID(ctx, fbA)
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("expected pgx.ErrNoRows for revoked identity, got %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("revoked identity check failed: %v", err)
	}

	// 6. pgapp_platform_ops retains SELECT access on users.
	err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_platform_ops"); err != nil {
			return err
		}
		var role domain.Role
		if err := tx.QueryRow(ctx, `SELECT role FROM users WHERE id = $1`, userA).Scan(&role); err != nil {
			return err
		}
		if role != domain.RoleOwner {
			return fmt.Errorf("expected owner role, got %s", role)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("platform_ops select check failed: %v", err)
	}
}
