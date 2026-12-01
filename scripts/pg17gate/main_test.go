package main

import (
	"strings"
	"testing"
)

func TestValidateDisposableTestDB_NegativeCases(t *testing.T) {
	validDSN := "postgres://postgres:supersecret@localhost:5432/pg_cashflow_test?sslmode=disable"

	t.Run("requires explicit opt-in", func(t *testing.T) {
		t.Setenv("PG17_GATE_CONFIRM", "")
		t.Setenv("APP_ENV", "test")
		if err := validateDisposableTestDB(validDSN); err == nil {
			t.Fatal("expected error when PG17_GATE_CONFIRM is unset")
		}
	})

	for _, env := range []string{"production", "staging", "uat"} {
		t.Run("rejects disallowed APP_ENV "+env, func(t *testing.T) {
			t.Setenv("PG17_GATE_CONFIRM", "YES")
			t.Setenv("APP_ENV", env)
			if err := validateDisposableTestDB(validDSN); err == nil {
				t.Fatalf("expected error for APP_ENV=%s", env)
			}
		})
	}

	t.Run("rejects non-exact database name even if containing test", func(t *testing.T) {
		t.Setenv("PG17_GATE_CONFIRM", "YES")
		t.Setenv("APP_ENV", "test")
		if err := validateDisposableTestDB("postgres://u:p@localhost:5432/pg_prod_test?sslmode=disable"); err == nil {
			t.Fatal("expected error for non-exact database name")
		}
	})

	t.Run("rejects non-allowlisted cloud host", func(t *testing.T) {
		t.Setenv("PG17_GATE_CONFIRM", "YES")
		t.Setenv("APP_ENV", "test")
		if err := validateDisposableTestDB("postgres://u:p@ep-cool-rain.us-east-2.aws.neon.tech:5432/pg_cashflow_test"); err == nil {
			t.Fatal("expected error for non-allowlisted cloud host")
		}
	})

	t.Run("rejects normalized DSN collision with DATABASE_URL", func(t *testing.T) {
		t.Setenv("PG17_GATE_CONFIRM", "YES")
		t.Setenv("APP_ENV", "test")
		t.Setenv("DATABASE_URL", "postgres://POSTGRES:differentpass@127.0.0.1/PG_CASHFLOW_TEST?sslmode=require")
		if err := validateDisposableTestDB(validDSN); err == nil {
			t.Fatal("expected error when normalized host/port/db/user matches DATABASE_URL")
		}
	})

	t.Run("accepts valid disposable test config", func(t *testing.T) {
		t.Setenv("PG17_GATE_CONFIRM", "YES")
		t.Setenv("APP_ENV", "test")
		t.Setenv("DATABASE_URL", "postgres://produser:prodpass@127.0.0.1:5432/pg_cashflow_prod")
		if err := validateDisposableTestDB(validDSN); err != nil {
			t.Fatalf("expected valid disposable config to pass, got %v", err)
		}
	})
}

func TestRedactCredentials(t *testing.T) {
	in := `connect failed postgres://admin:s3cr3tPass@localhost:5432/pg_cashflow_test and password=anotherSecret`
	out := redactCredentials(in)
	if strings.Contains(out, "s3cr3tPass") || strings.Contains(out, "anotherSecret") {
		t.Fatalf("credentials leaked in redacted output: %s", out)
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in %s", out)
	}
}
