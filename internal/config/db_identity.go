package config

import (
	"fmt"
	"net/url"
	"os"
	"strings"
)

// DatabaseRoleIdentity describes the expected connection target for a single pool role.
type DatabaseRoleIdentity struct {
	PoolRole     string
	EnvVar       string
	RawURL       string
	ExpectedUser string
}

// SanitizedDSNIdentity captures non-secret connection attributes for logging and errors.
type SanitizedDSNIdentity struct {
	PoolRole string
	Host     string
	Database string
	User     string
	SSLMode  string
}

// resolveScopedDBURL returns the explicit env var in staging/production without silent fallback.
// Fallbacks are only permitted in non-deployed environments (development/test).
func resolveScopedDBURL(appEnv, primary string, fallbacks ...string) string {
	if isDeployedEnvName(appEnv) {
		return strings.TrimSpace(os.Getenv(primary))
	}
	return envFirst(append([]string{primary}, fallbacks...)...)
}

func isDeployedEnvName(appEnv string) bool {
	env := strings.ToLower(strings.TrimSpace(appEnv))
	return env == "production" || env == "staging"
}

func isManagedRuntimeEnv() bool {
	for _, key := range []string{"RENDER", "RENDER_SERVICE_ID", "RENDER_INSTANCE_ID", "CI", "GITHUB_ACTIONS"} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
}

func parseExpectedHosts(raw string) []string {
	var hosts []string
	for _, part := range strings.Split(raw, ",") {
		h := strings.ToLower(strings.TrimSpace(part))
		if h != "" {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

// ParseAndValidateDSNIdentity performs Level A (pre-connect) validation on a PostgreSQL DSN.
// It never includes the raw DSN or password in returned errors.
func ParseAndValidateDSNIdentity(
	id DatabaseRoleIdentity,
	allowedHosts []string,
	expectedDB string,
	requireTLS bool,
) (SanitizedDSNIdentity, error) {
	trimmedURL := strings.TrimSpace(id.RawURL)
	if trimmedURL == "" {
		return SanitizedDSNIdentity{PoolRole: id.PoolRole}, fmt.Errorf("db identity guard [%s]: %s is required", id.PoolRole, id.EnvVar)
	}
	parsed, err := url.Parse(trimmedURL)
	if err != nil {
		return SanitizedDSNIdentity{PoolRole: id.PoolRole}, fmt.Errorf("db identity guard [%s]: invalid URL syntax for %s", id.PoolRole, id.EnvVar)
	}
	if parsed.Scheme != "postgres" && parsed.Scheme != "postgresql" {
		return SanitizedDSNIdentity{PoolRole: id.PoolRole}, fmt.Errorf("db identity guard [%s]: %s must use postgres/postgresql scheme", id.PoolRole, id.EnvVar)
	}

	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	dbName := strings.TrimPrefix(strings.TrimSpace(parsed.Path), "/")
	user := ""
	if parsed.User != nil {
		user = strings.TrimSpace(parsed.User.Username())
	}
	sslMode := strings.ToLower(strings.TrimSpace(parsed.Query().Get("sslmode")))

	sanitized := SanitizedDSNIdentity{
		PoolRole: id.PoolRole,
		Host:     host,
		Database: dbName,
		User:     user,
		SSLMode:  sslMode,
	}

	if host == "" {
		return sanitized, fmt.Errorf("db identity guard [%s]: missing host in %s", id.PoolRole, id.EnvVar)
	}
	if len(allowedHosts) > 0 && !containsString(allowedHosts, host) {
		return sanitized, fmt.Errorf("db identity guard [%s]: host %q is not in PG_ENV_EXPECTED_HOST allowlist", id.PoolRole, host)
	}
	if dbName == "" {
		return sanitized, fmt.Errorf("db identity guard [%s]: missing database name in %s", id.PoolRole, id.EnvVar)
	}
	if expectedDB != "" && dbName != expectedDB {
		return sanitized, fmt.Errorf("db identity guard [%s]: database %q does not match expected %q", id.PoolRole, dbName, expectedDB)
	}
	if id.ExpectedUser != "" && user != id.ExpectedUser {
		return sanitized, fmt.Errorf("db identity guard [%s]: role %q does not match expected %q", id.PoolRole, user, id.ExpectedUser)
	}
	if requireTLS && sslMode != "verify-full" {
		return sanitized, fmt.Errorf("db identity guard [%s]: sslmode=%q rejected; sslmode=verify-full is required", id.PoolRole, sslMode)
	}
	return sanitized, nil
}

// ValidateDBEnvironmentIdentity enforces Level A database environment isolation checks
// before opening any connection pool.
//
// Policy:
//   - APP_ENV must be explicitly set (fail closed if omitted/empty/unsupported).
//   - Managed development, staging, and production all require explicit PG_ENV_EXPECTED_*.
//   - Explicit local-only bypass requires APP_ENV=development, PG_ENV_LOCAL_ONLY_BYPASS=true,
//     loopback-only database hosts, and must NOT run in CI or managed runtimes (e.g., Render).
//   - APP_ENV=test allows isolated test DBs without PG_ENV_EXPECTED_* unless configured.
func (c *Config) ValidateDBEnvironmentIdentity() ([]SanitizedDSNIdentity, error) {
	if !c.AppEnvSet {
		return nil, fmt.Errorf("db identity guard: APP_ENV must be explicitly set (development, staging, production, or test)")
	}
	appEnv := strings.ToLower(strings.TrimSpace(c.AppEnv))
	switch appEnv {
	case "development", "staging", "production", "test":
	default:
		return nil, fmt.Errorf("db identity guard: invalid APP_ENV %q (expected development, staging, production, or test)", c.AppEnv)
	}

	deployed := isDeployedEnvName(appEnv)
	isTest := appEnv == "test"
	allowedHosts := parseExpectedHosts(c.PGEnvExpectedHost)
	expectedDB := strings.TrimSpace(c.PGEnvExpectedDB)
	requireTLS := c.PGEnvRequireTLS

	roles := []DatabaseRoleIdentity{
		{PoolRole: "app", EnvVar: "DATABASE_URL", RawURL: c.DatabaseURL, ExpectedUser: strings.TrimSpace(c.PGEnvExpectedAppUser)},
	}
	if deployed || strings.TrimSpace(c.DatabaseMaintURL) != "" {
		roles = append(roles, DatabaseRoleIdentity{
			PoolRole: "maint", EnvVar: "DATABASE_MAINT_URL", RawURL: c.DatabaseMaintURL, ExpectedUser: strings.TrimSpace(c.PGEnvExpectedMaintUser),
		})
	}
	// Background workers currently share maintPool (no dedicated workerPool yet).
	// Only enforce DATABASE_WORKER_URL / PG_ENV_EXPECTED_WORKER_USER when explicitly configured
	// so we do not claim unused worker configuration is runtime-enforced.
	if strings.TrimSpace(c.DatabaseWorkerURL) != "" {
		roles = append(roles, DatabaseRoleIdentity{
			PoolRole: "worker", EnvVar: "DATABASE_WORKER_URL", RawURL: c.DatabaseWorkerURL, ExpectedUser: strings.TrimSpace(c.PGEnvExpectedWorkerUser),
		})
	}
	if strings.TrimSpace(c.DatabasePlatformOpsURL) != "" {
		roles = append(roles, DatabaseRoleIdentity{
			PoolRole: "platform_ops", EnvVar: "DATABASE_PLATFORM_OPS_URL", RawURL: c.DatabasePlatformOpsURL, ExpectedUser: strings.TrimSpace(c.PGEnvExpectedPlatformOpsUser),
		})
	}

	// Explicit local-only bypass is strictly limited to unmanaged APP_ENV=development on loopback endpoints.
	if c.PGEnvLocalOnlyBypass {
		if appEnv != "development" {
			return nil, fmt.Errorf("db identity guard: PG_ENV_LOCAL_ONLY_BYPASS is only permitted when APP_ENV=development (got %q)", appEnv)
		}
		if isManagedRuntimeEnv() {
			return nil, fmt.Errorf("db identity guard: PG_ENV_LOCAL_ONLY_BYPASS is prohibited in CI or managed runtimes")
		}
		for _, r := range roles {
			if strings.TrimSpace(r.RawURL) == "" {
				continue
			}
			parsed, err := url.Parse(strings.TrimSpace(r.RawURL))
			if err != nil {
				return nil, fmt.Errorf("db identity guard [%s]: invalid URL syntax for %s", r.PoolRole, r.EnvVar)
			}
			if !isLoopbackHost(strings.ToLower(strings.TrimSpace(parsed.Hostname()))) {
				return nil, fmt.Errorf("db identity guard [%s]: PG_ENV_LOCAL_ONLY_BYPASS requires loopback host (got %q)", r.PoolRole, parsed.Hostname())
			}
		}
		return nil, nil
	}

	if isTest && len(allowedHosts) == 0 && expectedDB == "" && !requireTLS {
		return nil, nil
	}

	// Managed development, staging, and production all require explicit identity expectations.
	if deployed || appEnv == "development" {
		if deployed && c.PGEnvRequireTLSSet && !c.PGEnvRequireTLS {
			return nil, fmt.Errorf("db identity guard: PG_ENV_REQUIRE_TLS must be true in %s", appEnv)
		}
		if deployed {
			requireTLS = true
		} else if !c.PGEnvRequireTLSSet {
			requireTLS = true
		}
		if len(allowedHosts) == 0 {
			return nil, fmt.Errorf("db identity guard: PG_ENV_EXPECTED_HOST is required in %s", appEnv)
		}
		if expectedDB == "" {
			return nil, fmt.Errorf("db identity guard: PG_ENV_EXPECTED_DB is required in %s", appEnv)
		}
		if strings.TrimSpace(c.PGEnvExpectedAppUser) == "" {
			return nil, fmt.Errorf("db identity guard: PG_ENV_EXPECTED_APP_USER (or PG_ENV_EXPECTED_USER) is required in %s", appEnv)
		}
		if strings.TrimSpace(c.PGEnvExpectedMaintUser) == "" {
			return nil, fmt.Errorf("db identity guard: PG_ENV_EXPECTED_MAINT_USER is required in %s", appEnv)
		}
		if strings.TrimSpace(c.DatabaseWorkerURL) != "" && strings.TrimSpace(c.PGEnvExpectedWorkerUser) == "" {
			return nil, fmt.Errorf("db identity guard: PG_ENV_EXPECTED_WORKER_USER is required in %s when DATABASE_WORKER_URL is set", appEnv)
		}
		if strings.TrimSpace(c.DatabasePlatformOpsURL) != "" && strings.TrimSpace(c.PGEnvExpectedPlatformOpsUser) == "" {
			return nil, fmt.Errorf("db identity guard: PG_ENV_EXPECTED_PLATFORM_OPS_USER is required in %s when DATABASE_PLATFORM_OPS_URL is set", appEnv)
		}
	}

	results := make([]SanitizedDSNIdentity, 0, len(roles))
	for _, r := range roles {
		info, err := ParseAndValidateDSNIdentity(r, allowedHosts, expectedDB, requireTLS)
		if err != nil {
			return results, err
		}
		results = append(results, info)
	}
	return results, nil
}

// DBIdentityExpectationEnabled reports whether Level B post-connect identity checks
// should be attached to connection pools for this configuration.
func (c *Config) DBIdentityExpectationEnabled() bool {
	if c.PGEnvLocalOnlyBypass {
		return false
	}
	return strings.TrimSpace(c.PGEnvExpectedDB) != "" ||
		strings.TrimSpace(c.PGEnvExpectedHost) != "" ||
		isDeployedEnvName(c.AppEnv)
}

// EffectiveRequireTLS reports whether live TLS enforcement applies for this config.
func (c *Config) EffectiveRequireTLS() bool {
	if c.PGEnvLocalOnlyBypass {
		return false
	}
	if isDeployedEnvName(c.AppEnv) {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(c.AppEnv), "development") && !c.PGEnvRequireTLSSet {
		return true
	}
	return c.PGEnvRequireTLS
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}
