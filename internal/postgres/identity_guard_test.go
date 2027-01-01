package postgres

import (
	"strings"
	"testing"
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

	t.Run("wrong database name fails closed", func(t *testing.T) {
		actual := ActualDBIdentity{
			DatabaseName: "pg_prod",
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
			CurrentUser:  "pgapp_app",
			SSLActive:    false,
		}
		err := ValidateActualDBIdentity(expected, actual)
		if err == nil || !strings.Contains(err.Error(), "TLS") {
			t.Fatalf("expected TLS mismatch error, got: %v", err)
		}
	})
}
