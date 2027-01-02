package postgres

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// TestIdentityGuard_TLSVerifyFull_LivePG validates actual certificate-chain and
// hostname verification with sslmode=verify-full against an ephemeral TLS-enabled
// PostgreSQL instance configured in CI.
//
// When REQUIRE_TLS_LIVE_TEST=1 (set in CI), any missing prerequisite fails the test
// instead of skipping so the TLS gate cannot silently pass without executing.
//
// Required env vars:
//   - TEST_TLS_DATABASE_URL: postgres://user:pass@host:port/db (no sslmode needed; test sets verify-full)
//   - TEST_TLS_CA_CERT_PATH: path to the ephemeral CA certificate trusting the server cert
//   - TEST_TLS_UNTRUSTED_CA_CERT_PATH: path to a different CA that does NOT trust the server cert
//   - TEST_TLS_MISMATCH_HOST: hostname/IP that resolves to the same server but is NOT in cert SANs
func TestIdentityGuard_TLSVerifyFull_LivePG(t *testing.T) {
	requireTLS := strings.TrimSpace(os.Getenv("REQUIRE_TLS_LIVE_TEST")) == "1"
	baseDSN := strings.TrimSpace(os.Getenv("TEST_TLS_DATABASE_URL"))
	trustedCA := strings.TrimSpace(os.Getenv("TEST_TLS_CA_CERT_PATH"))
	untrustedCA := strings.TrimSpace(os.Getenv("TEST_TLS_UNTRUSTED_CA_CERT_PATH"))
	mismatchHost := strings.TrimSpace(os.Getenv("TEST_TLS_MISMATCH_HOST"))

	if baseDSN == "" || trustedCA == "" {
		if requireTLS {
			t.Fatalf("REQUIRE_TLS_LIVE_TEST=1 but TEST_TLS_DATABASE_URL or TEST_TLS_CA_CERT_PATH is unset")
		}
		t.Skip("TEST_TLS_DATABASE_URL or TEST_TLS_CA_CERT_PATH not set; skipping live verify-full TLS test")
	}
	if requireTLS && (untrustedCA == "" || mismatchHost == "") {
		t.Fatalf("REQUIRE_TLS_LIVE_TEST=1 requires both TEST_TLS_UNTRUSTED_CA_CERT_PATH and TEST_TLS_MISMATCH_HOST")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	withTLSParams := func(rawDSN, caPath, overrideHost string) string {
		u, err := url.Parse(rawDSN)
		if err != nil {
			t.Fatalf("parse TEST_TLS_DATABASE_URL: %v", err)
		}
		if overrideHost != "" {
			port := u.Port()
			if port != "" {
				u.Host = fmt.Sprintf("%s:%s", overrideHost, port)
			} else {
				u.Host = overrideHost
			}
		}
		q := u.Query()
		q.Set("sslmode", "verify-full")
		q.Set("sslrootcert", caPath)
		u.RawQuery = q.Encode()
		return u.String()
	}

	trustedDSN := withTLSParams(baseDSN, trustedCA, "")

	t.Run("trusted CA and matching SAN hostname connect with verify-full", func(t *testing.T) {
		probe, err := NewPool(ctx, trustedDSN)
		if err != nil {
			t.Fatalf("expected verify-full connection with trusted CA to succeed, got: %v", err)
		}
		defer probe.Close()

		actual, err := QueryDBIdentity(ctx, probe)
		if err != nil {
			t.Fatalf("query db identity: %v", err)
		}
		if !actual.SSLActive {
			t.Fatal("expected pg_stat_ssl.ssl=true on verify-full connection")
		}

		exp := ExpectedDBIdentity{
			AppEnv:       "staging",
			PoolRole:     "app",
			ExpectedDB:   actual.DatabaseName,
			ExpectedUser: actual.CurrentUser,
			RequireTLS:   true,
		}
		guarded, err := NewPoolWithIdentity(ctx, trustedDSN, &exp)
		if err != nil {
			t.Fatalf("expected guarded verify-full pool to succeed, got: %v", err)
		}
		guarded.Close()
	})

	t.Run("untrusted CA is rejected by verify-full handshake", func(t *testing.T) {
		if untrustedCA == "" {
			t.Skip("TEST_TLS_UNTRUSTED_CA_CERT_PATH not set")
		}
		untrustedDSN := withTLSParams(baseDSN, untrustedCA, "")
		p, err := NewPool(ctx, untrustedDSN)
		if err == nil {
			p.Close()
			t.Fatal("expected verify-full connection with untrusted CA to be rejected")
		}
	})

	t.Run("trusted CA with mismatched hostname is rejected by verify-full handshake", func(t *testing.T) {
		if mismatchHost == "" {
			t.Skip("TEST_TLS_MISMATCH_HOST not set")
		}
		mismatchDSN := withTLSParams(baseDSN, trustedCA, mismatchHost)
		p, err := NewPool(ctx, mismatchDSN)
		if err == nil {
			p.Close()
			t.Fatal("expected verify-full connection with mismatched hostname to be rejected")
		}
	})
}
