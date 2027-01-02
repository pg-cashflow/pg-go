package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestValidateActualDBIdentity(t *testing.T) {
	expected := ExpectedDBIdentity{
		AppEnv:       "staging",
		PoolRole:     "app",
		ExpectedDB:   "pg_staging",
		ExpectedUser: "pgapp_app",
		RequireTLS:   true,
	}

	t.Run("matching identity with TLS passes", func(t *testing.T) {
		actual := ActualDBIdentity{
			DatabaseName:     "pg_staging",
			SessionUser:      "pgapp_app",
			CurrentUser:      "pgapp_app",
			ServerVersionNum: 180001,
			BackendPID:       42,
			SSLActive:        true,
			SSLVersion:       "TLSv1.3",
		}
		if err := ValidateActualDBIdentity(expected, actual); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("empty session_user fails closed (F-04)", func(t *testing.T) {
		actual := ActualDBIdentity{
			DatabaseName: "pg_staging",
			SessionUser:  "",
			CurrentUser:  "pgapp_app",
			SSLActive:    true,
		}
		err := ValidateActualDBIdentity(expected, actual)
		if err == nil || !strings.Contains(err.Error(), "session_user") {
			t.Fatalf("expected empty session_user rejection, got: %v", err)
		}
	})

	t.Run("mismatched session_user with matching current_user fails closed (F-04)", func(t *testing.T) {
		actual := ActualDBIdentity{
			DatabaseName: "pg_staging",
			SessionUser:  "neondb_owner",
			CurrentUser:  "pgapp_app",
			SSLActive:    true,
		}
		err := ValidateActualDBIdentity(expected, actual)
		if err == nil || !strings.Contains(err.Error(), "session_user") || !strings.Contains(err.Error(), "neondb_owner") {
			t.Fatalf("expected session_user mismatch rejection, got: %v", err)
		}
	})

	t.Run("wrong database name fails closed", func(t *testing.T) {
		actual := ActualDBIdentity{
			DatabaseName: "pg_prod",
			SessionUser:  "pgapp_app",
			CurrentUser:  "pgapp_app",
			SSLActive:    true,
		}
		err := ValidateActualDBIdentity(expected, actual)
		if err == nil || !strings.Contains(err.Error(), "pg_prod") || !strings.Contains(err.Error(), "pg_staging") {
			t.Fatalf("expected db mismatch error, got: %v", err)
		}
	})

	t.Run("wrong role fails closed", func(t *testing.T) {
		actual := ActualDBIdentity{
			DatabaseName: "pg_staging",
			SessionUser:  "neondb_owner",
			CurrentUser:  "neondb_owner",
			SSLActive:    true,
		}
		err := ValidateActualDBIdentity(expected, actual)
		if err == nil || !strings.Contains(err.Error(), "neondb_owner") {
			t.Fatalf("expected user mismatch error, got: %v", err)
		}
	})

	t.Run("missing TLS fails closed when required", func(t *testing.T) {
		actual := ActualDBIdentity{
			DatabaseName: "pg_staging",
			SessionUser:  "pgapp_app",
			CurrentUser:  "pgapp_app",
			SSLActive:    false,
		}
		err := ValidateActualDBIdentity(expected, actual)
		if err == nil || !strings.Contains(err.Error(), "TLS") {
			t.Fatalf("expected TLS mismatch error, got: %v", err)
		}
	})
}

func TestAttachIdentityGuardWithQuerier_ComposesAfterConnect(t *testing.T) {
	expected := ExpectedDBIdentity{
		AppEnv:       "staging",
		PoolRole:     "maint",
		ExpectedDB:   "pg_staging",
		ExpectedUser: "pgapp_maint",
		RequireTLS:   true,
	}

	t.Run("runs previous hook first and passes matching identity", func(t *testing.T) {
		cfg, err := pgxpool.ParseConfig("postgres://pgapp_maint:pw@localhost:5432/pg_staging")
		if err != nil {
			t.Fatalf("parse config: %v", err)
		}
		order := []string{}
		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			order = append(order, "prev")
			return nil
		}
		AttachIdentityGuardWithQuerier(cfg, expected, func(ctx context.Context, conn *pgx.Conn) (ActualDBIdentity, error) {
			order = append(order, "identity")
			return ActualDBIdentity{DatabaseName: "pg_staging", SessionUser: "pgapp_maint", CurrentUser: "pgapp_maint", SSLActive: true}, nil
		})
		if err := cfg.AfterConnect(context.Background(), nil); err != nil {
			t.Fatalf("expected success, got: %v", err)
		}
		if strings.Join(order, ",") != "prev,identity" {
			t.Fatalf("expected hook order prev,identity, got %v", order)
		}
	})

	t.Run("propagates previous hook error without calling query", func(t *testing.T) {
		cfg, err := pgxpool.ParseConfig("postgres://pgapp_maint:pw@localhost:5432/pg_staging")
		if err != nil {
			t.Fatalf("parse config: %v", err)
		}
		prevErr := errors.New("boom")
		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			return prevErr
		}
		called := false
		AttachIdentityGuardWithQuerier(cfg, expected, func(ctx context.Context, conn *pgx.Conn) (ActualDBIdentity, error) {
			called = true
			return ActualDBIdentity{}, nil
		})
		err = cfg.AfterConnect(context.Background(), nil)
		if !errors.Is(err, prevErr) {
			t.Fatalf("expected wrapped prevErr, got: %v", err)
		}
		if called {
			t.Fatal("identity query must not run when prior hook fails")
		}
	})

	t.Run("rejects connection on identity mismatch", func(t *testing.T) {
		cfg, err := pgxpool.ParseConfig("postgres://pgapp_maint:pw@localhost:5432/pg_staging")
		if err != nil {
			t.Fatalf("parse config: %v", err)
		}
		AttachIdentityGuardWithQuerier(cfg, expected, func(ctx context.Context, conn *pgx.Conn) (ActualDBIdentity, error) {
			return ActualDBIdentity{DatabaseName: "pg_prod", SessionUser: "pgapp_maint", CurrentUser: "pgapp_maint", SSLActive: true}, nil
		})
		err = cfg.AfterConnect(context.Background(), nil)
		if err == nil || !strings.Contains(err.Error(), "database identity mismatch") {
			t.Fatalf("expected mismatch error, got: %v", err)
		}
	})
}
