package testutil

import (
	"os"
	"testing"
)

type mockTB struct {
	testing.TB
	failed  bool
	skipped bool
	msg     string
}

func (m *mockTB) Helper() {}
func (m *mockTB) Fatalf(format string, args ...any) {
	m.failed = true
}
func (m *mockTB) Skip(args ...any) {
	m.skipped = true
}

func TestRequireDB_WhenUnsetAndRequireDB(t *testing.T) {
	origURL := os.Getenv("TEST_DATABASE_URL")
	origAppURL := os.Getenv("DATABASE_URL")
	origReq := os.Getenv("REQUIRE_DB")
	defer func() {
		os.Setenv("TEST_DATABASE_URL", origURL)
		os.Setenv("DATABASE_URL", origAppURL)
		os.Setenv("REQUIRE_DB", origReq)
	}()

	os.Unsetenv("TEST_DATABASE_URL")
	os.Setenv("DATABASE_URL", "postgres://app:pass@prod:5432/appdb")
	os.Setenv("REQUIRE_DB", "1")

	mock := &mockTB{}
	RequireDB(mock)

	if !mock.failed {
		t.Fatalf("expected test to fail when REQUIRE_DB=1 and TEST_DATABASE_URL is empty (even if DATABASE_URL is set)")
	}
	if mock.skipped {
		t.Fatalf("did not expect test to skip when REQUIRE_DB=1")
	}
}

func TestRequireDB_WhenUnsetAndNoRequireDB(t *testing.T) {
	origURL := os.Getenv("TEST_DATABASE_URL")
	origReq := os.Getenv("REQUIRE_DB")
	defer func() {
		os.Setenv("TEST_DATABASE_URL", origURL)
		os.Setenv("REQUIRE_DB", origReq)
	}()

	os.Unsetenv("TEST_DATABASE_URL")
	os.Unsetenv("REQUIRE_DB")

	mock := &mockTB{}
	RequireDB(mock)

	if !mock.skipped {
		t.Fatalf("expected test to skip when REQUIRE_DB is not set")
	}
	if mock.failed {
		t.Fatalf("did not expect test to fail when REQUIRE_DB is not set")
	}
}

func TestRequireDB_WhenSet(t *testing.T) {
	origURL := os.Getenv("TEST_DATABASE_URL")
	origReq := os.Getenv("REQUIRE_DB")
	defer func() {
		os.Setenv("TEST_DATABASE_URL", origURL)
		os.Setenv("REQUIRE_DB", origReq)
	}()

	expected := "postgres://user:pass@localhost:5432/pg_test"
	os.Setenv("TEST_DATABASE_URL", expected)
	os.Setenv("REQUIRE_DB", "1")

	mock := &mockTB{}
	url := RequireDB(mock)

	if url != expected {
		t.Fatalf("got %q, want %q", url, expected)
	}
	if mock.failed || mock.skipped {
		t.Fatalf("did not expect test to fail or skip when TEST_DATABASE_URL is set")
	}
}

func TestFailOnSkipIfDBRequired_WhenRequireDB(t *testing.T) {
	origReq := os.Getenv("REQUIRE_DB")
	defer os.Setenv("REQUIRE_DB", origReq)

	os.Setenv("REQUIRE_DB", "1")
	mock := &mockTB{}
	FailOnSkipIfDBRequired(mock, "network error")

	if !mock.failed {
		t.Fatalf("expected failure when REQUIRE_DB=1")
	}
	if mock.skipped {
		t.Fatalf("did not expect skip when REQUIRE_DB=1")
	}
}

func TestFailOnSkipIfDBRequired_WhenNoRequireDB(t *testing.T) {
	origReq := os.Getenv("REQUIRE_DB")
	defer os.Setenv("REQUIRE_DB", origReq)

	os.Unsetenv("REQUIRE_DB")
	mock := &mockTB{}
	FailOnSkipIfDBRequired(mock, "network error")

	if !mock.skipped {
		t.Fatalf("expected skip when REQUIRE_DB not set")
	}
	if mock.failed {
		t.Fatalf("did not expect failure when REQUIRE_DB not set")
	}
}

func TestFailOnSkipfIfDBRequired_WhenRequireDB(t *testing.T) {
	origReq := os.Getenv("REQUIRE_DB")
	defer os.Setenv("REQUIRE_DB", origReq)

	os.Setenv("REQUIRE_DB", "1")
	mock := &mockTB{}
	FailOnSkipfIfDBRequired(mock, "error code: %d", 500)

	if !mock.failed {
		t.Fatalf("expected failure when REQUIRE_DB=1")
	}
	if mock.skipped {
		t.Fatalf("did not expect skip when REQUIRE_DB=1")
	}
}

func TestFailOnSkipfIfDBRequired_WhenNoRequireDB(t *testing.T) {
	origReq := os.Getenv("REQUIRE_DB")
	defer os.Setenv("REQUIRE_DB", origReq)

	os.Unsetenv("REQUIRE_DB")
	mock := &mockTB{}
	FailOnSkipfIfDBRequired(mock, "error code: %d", 500)

	if !mock.skipped {
		t.Fatalf("expected skip when REQUIRE_DB not set")
	}
	if mock.failed {
		t.Fatalf("did not expect failure when REQUIRE_DB not set")
	}
}

func TestValidateLoopbackTestURL(t *testing.T) {
	cases := []struct {
		name    string
		url     string
		wantErr bool
	}{
		{name: "localhost allowed", url: "postgres://test_user:localpass@localhost:5432/pg_test?sslmode=disable", wantErr: false},
		{name: "127.0.0.1 allowed", url: "postgresql://test_user:localpass@127.0.0.1:5432/pg_test?sslmode=disable", wantErr: false},
		{name: "IPv6 loopback allowed", url: "postgresql://test_user:localpass@[::1]:5432/pg_test?sslmode=disable", wantErr: false},
		{name: "Neon hostname rejected", url: "postgres://user:pass@ep-cool-leaf-123456.us-east-2.aws.neon.tech/pg_test?sslmode=require", wantErr: true},
		{name: "other remote hostname rejected", url: "postgres://user:pass@db.example.com:5432/pg_test", wantErr: true},
		{name: "remote IP rejected", url: "postgres://user:pass@10.0.0.5:5432/pg_test", wantErr: true},
		{name: "empty host rejected", url: "postgres:///pg_test", wantErr: true},
		{name: "query host override rejected", url: "postgresql://test_user:password@localhost:5432/pg_test?host=remote.example.com", wantErr: true},
		{name: "multi-host query param rejected", url: "postgresql://test_user:password@localhost:5432/pg_test?host=127.0.0.1,remote.example.com", wantErr: true},
		{name: "duplicate host query param rejected", url: "postgresql://test_user:password@localhost:5432/pg_test?host=remote.example.com&host=127.0.0.1", wantErr: true},
		{name: "service query param rejected", url: "postgresql://test_user:password@localhost:5432/pg_test?service=remote_service", wantErr: true},
		{name: "loopback query host allowed", url: "postgresql://test_user:password@localhost:5432/pg_test?host=127.0.0.1", wantErr: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateLoopbackTestURL(tc.url)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error for %q, got nil", tc.url)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("expected nil for %q, got %v", tc.url, err)
			}
		})
	}
}

func TestValidateLiveTestDB_RejectsWrongDBAndOldPostgres(t *testing.T) {
	if err := ValidateLiveTestDB("prod_db", 170004, ""); err == nil {
		t.Fatalf("expected error for wrong database name")
	}
	if err := ValidateLiveTestDB("pg_test", 160004, ""); err == nil {
		t.Fatalf("expected error for PostgreSQL below 17")
	}
	if err := ValidateLiveTestDB("pg_test", 170004, ""); err != nil {
		t.Fatalf("expected nil for pg_test on PG 17, got %v", err)
	}
}

func TestRequireDB_RejectsRemoteHostEvenWhenAllowlistedName(t *testing.T) {
	origURL := os.Getenv("TEST_DATABASE_URL")
	origReq := os.Getenv("REQUIRE_DB")
	defer func() {
		os.Setenv("TEST_DATABASE_URL", origURL)
		os.Setenv("REQUIRE_DB", origReq)
	}()

	os.Setenv("TEST_DATABASE_URL", "postgres://user:pass@ep-test-direct.region.aws.neon.tech/pg_test?sslmode=require")
	os.Setenv("REQUIRE_DB", "1")

	mock := &mockTB{}
	got := RequireDB(mock)
	if !mock.failed {
		t.Fatalf("expected RequireDB to fail closed on remote Neon host even when database is pg_test")
	}
	if got != "" {
		t.Fatalf("expected empty URL when rejected, got %q", got)
	}
}

func TestValidateTestURL_AllowsRemoteOnlyWhenExplicitlyOptedInAndNotProtected(t *testing.T) {
	t.Setenv("ALLOW_REMOTE_TEST_DB", "1")
	t.Setenv("PROD_DATABASE_URL", "postgres://user:pass@ep-prod.region.aws.neon.tech/neondb?sslmode=require")
	t.Setenv("STAGING_DATABASE_URL", "postgres://user:pass@ep-staging.region.aws.neon.tech/neondb?sslmode=require")

	neonTestURL := "postgres://user:pass@ep-test-direct.region.aws.neon.tech/pg_test?sslmode=require"
	if err := ValidateTestURL(neonTestURL); err != nil {
		t.Fatalf("expected dedicated remote test branch URL to pass with ALLOW_REMOTE_TEST_DB=1, got: %v", err)
	}
	if err := ValidateTestURL("postgres://user:pass@ep-prod.region.aws.neon.tech/neondb?sslmode=require"); err == nil {
		t.Fatalf("expected PROD_DATABASE_URL match to be rejected even with ALLOW_REMOTE_TEST_DB=1")
	}
	if err := ValidateTestURL("postgres://user:pass@ep-staging.region.aws.neon.tech/neondb?sslmode=require"); err == nil {
		t.Fatalf("expected STAGING_DATABASE_URL match to be rejected even with ALLOW_REMOTE_TEST_DB=1")
	}
	if err := ValidateTestURL(neonTestURL + "&service=prod"); err == nil {
		t.Fatalf("expected ?service= parameter to be rejected even with ALLOW_REMOTE_TEST_DB=1")
	}
}
