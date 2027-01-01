package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type gateSpec struct {
	Name string
	Args []string
}

type gateResult struct {
	Name       string `json:"name"`
	Command    string `json:"command"`
	Passed     bool   `json:"passed"`
	ExitCode   int    `json:"exit_code"`
	DurationMs int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
}

type releaseGateReport struct {
	GeneratedAt   string       `json:"generated_at"`
	RequireDB     bool         `json:"require_db"`
	PGVersionNum  int          `json:"pg_version_num,omitempty"`
	OverallPassed bool         `json:"overall_passed"`
	Gates         []gateResult `json:"gates"`
}

type normalizedDSN struct {
	Host   string
	Port   string
	DBName string
	User   string
}

var (
	dsnCredsRe = regexp.MustCompile(`(?i)(postgres(?:ql)?://)[^/\s@]+@`)
	kvPassRe   = regexp.MustCompile(`(?i)(password\s*=\s*)(\S+)`)
)

func redactCredentials(s string) string {
	s = dsnCredsRe.ReplaceAllString(s, `${1}[REDACTED]@`)
	s = kvPassRe.ReplaceAllString(s, `${1}[REDACTED]`)
	return s
}

func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if h == "127.0.0.1" || h == "::1" {
		return "localhost"
	}
	return h
}

func parseNormalizedDSN(raw string) (normalizedDSN, string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return normalizedDSN{}, "", err
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return normalizedDSN{}, "", fmt.Errorf("unsupported DSN scheme %q", u.Scheme)
	}
	rawHost := u.Hostname()
	port := u.Port()
	if port == "" {
		port = "5432"
	}
	dbName := strings.ToLower(strings.TrimPrefix(u.Path, "/"))
	user := ""
	if u.User != nil {
		user = strings.ToLower(u.User.Username())
	}
	return normalizedDSN{
		Host:   normalizeHost(rawHost),
		Port:   port,
		DBName: dbName,
		User:   user,
	}, strings.ToLower(strings.TrimSpace(rawHost)), nil
}

func defaultAllowedHosts() map[string]bool {
	hosts := map[string]bool{
		"localhost": true,
		"127.0.0.1": true,
		"::1":       true,
		"postgres":  true,
		"pg17":      true,
		"db":        true,
	}
	if extra := strings.TrimSpace(os.Getenv("PG17_GATE_ALLOWED_HOSTS")); extra != "" {
		for _, h := range strings.Split(extra, ",") {
			if t := strings.ToLower(strings.TrimSpace(h)); t != "" {
				hosts[t] = true
			}
		}
	}
	return hosts
}

func validateDisposableTestDB(rawURL string) error {
	if strings.TrimSpace(os.Getenv("PG17_GATE_CONFIRM")) != "YES" {
		return errors.New("explicit opt-in required: set PG17_GATE_CONFIRM=YES to run destructive release gate")
	}

	appEnv := strings.ToLower(strings.TrimSpace(os.Getenv("APP_ENV")))
	switch appEnv {
	case "", "test", "ci", "local", "dev", "development":
	default:
		return fmt.Errorf("refusing to run release gate with APP_ENV=%q (not in allowlist)", appEnv)
	}

	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("TEST_DATABASE_URL must be set for PostgreSQL 17 release gate")
	}

	target, rawHost, err := parseNormalizedDSN(trimmed)
	if err != nil {
		return fmt.Errorf("invalid TEST_DATABASE_URL: %w", err)
	}

	expectedDB := strings.ToLower(strings.TrimSpace(os.Getenv("PG17_GATE_ALLOWED_DB")))
	if expectedDB == "" {
		expectedDB = "pg_cashflow_test"
	}
	if target.DBName != expectedDB {
		return fmt.Errorf("refusing to run release gate on database %q (expected exact disposable DB %q)", target.DBName, expectedDB)
	}

	allowedHosts := defaultAllowedHosts()
	if rawHost == "" || !allowedHosts[rawHost] {
		// Also reject raw IPv4/IPv6 outside allowlist.
		_ = net.ParseIP(rawHost)
		return fmt.Errorf("refusing to run release gate on non-allowlisted host %q", rawHost)
	}

	for _, prodEnv := range []string{"DATABASE_URL", "DATABASE_MAINT_URL", "DATABASE_WORKER_URL", "PLATFORM_OPS_DATABASE_URL"} {
		other := strings.TrimSpace(os.Getenv(prodEnv))
		if other == "" {
			continue
		}
		if other == trimmed {
			return fmt.Errorf("refusing to run release gate: TEST_DATABASE_URL matches %s", prodEnv)
		}
		if otherNorm, _, oerr := parseNormalizedDSN(other); oerr == nil && otherNorm == target {
			return fmt.Errorf("refusing to run release gate: TEST_DATABASE_URL normalized identity matches %s", prodEnv)
		}
	}
	return nil
}

func verifyPG17Version(ctx context.Context, dsn string) (int, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return 0, fmt.Errorf("connect for version check: %w", err)
	}
	defer pool.Close()

	var verStr string
	if err := pool.QueryRow(ctx, "SHOW server_version_num").Scan(&verStr); err != nil {
		return 0, fmt.Errorf("query server_version_num: %w", err)
	}
	verNum, err := strconv.Atoi(strings.TrimSpace(verStr))
	if err != nil {
		return 0, fmt.Errorf("parse server_version_num %q: %w", verStr, err)
	}
	if verNum < 170000 {
		return verNum, fmt.Errorf("PostgreSQL 17+ required (server_version_num=%d < 170000)", verNum)
	}
	return verNum, nil
}

func main() {
	outPath := flag.String("out", "pg17-release-gate-report.json", "path to write JSON release gate report")
	flag.Parse()

	report := releaseGateReport{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		RequireDB:   true,
	}

	testDSN := os.Getenv("TEST_DATABASE_URL")
	if err := validateDisposableTestDB(testDSN); err != nil {
		report.OverallPassed = false
		report.Gates = []gateResult{{
			Name:     "env_preflight",
			Command:  "validateDisposableTestDB(TEST_DATABASE_URL)",
			Passed:   false,
			ExitCode: 1,
			Error:    redactCredentials(err.Error()),
		}}
		writeReport(*outPath, report)
		fmt.Fprintln(os.Stderr, "pg17_release_gate:", redactCredentials(err.Error()))
		os.Exit(1)
	}

	vCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	verNum, verr := verifyPG17Version(vCtx, testDSN)
	cancel()
	report.PGVersionNum = verNum
	if verr != nil {
		report.OverallPassed = false
		report.Gates = []gateResult{{
			Name:     "pg17_version_check",
			Command:  "SHOW server_version_num",
			Passed:   false,
			ExitCode: 1,
			Error:    redactCredentials(verr.Error()),
		}}
		writeReport(*outPath, report)
		fmt.Fprintln(os.Stderr, "pg17_release_gate:", redactCredentials(verr.Error()))
		os.Exit(1)
	}

	gates := []gateSpec{
		{Name: "migrations_001_148", Args: []string{"run", "./cmd/migrate"}},
		{Name: "gate07_lock_safety", Args: []string{"test", "-count=1", "./internal/postgres", "-run", "TestGate07_LockSafetyStaticLinter"}},
		{Name: "audit1_webhook_rls", Args: []string{"test", "-count=1", "./internal/api", "-run", "TestCashfreeWebhook_LiveRLS_SuccessRefundAndBlankOptionalIDs"}},
		{Name: "audit3_db_concurrency_quarantine", Args: []string{"test", "-count=1", "./internal/postgres", "-run", "TestAudit3_Live_OutboxLeaseAndEODQuarantine|TestAudit3_Live_PeriodCloseConcurrency"}},
		{Name: "audit3_independent_settlement_recovery", Args: []string{"test", "-count=1", "./internal/api", "-run", "TestAudit3_Live_IndependentSettlementRecoveryAfterProcessedWebhook"}},
		{Name: "audit4_dpdp_guardian_erasure", Args: []string{"test", "-count=1", "./internal/postgres", "-run", "TestAudit4_Live_RevokeConsentClearsGuardianPIIAndPreservesAuditLog"}},
		{Name: "full_live_suite", Args: []string{"test", "-count=1", "./..."}},
	}

	allOK := true
	for _, g := range gates {
		start := time.Now()
		cmd := exec.Command("go", g.Args...) // #nosec G204 -- hardcoded go binary with static in-source gateSpec arguments
		cmd.Env = append(os.Environ(), "REQUIRE_DB=1")
		var outBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &outBuf
		err := cmd.Run()
		dur := time.Since(start).Milliseconds()

		exitCode := 0
		if err != nil {
			exitCode = 1
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exitCode = exitErr.ExitCode()
			}
		}

		res := gateResult{
			Name:       g.Name,
			Command:    "go " + strings.Join(g.Args, " "),
			Passed:     err == nil,
			ExitCode:   exitCode,
			DurationMs: dur,
		}
		if err != nil {
			allOK = false
			msg := redactCredentials(strings.TrimSpace(outBuf.String()))
			if len(msg) > 1000 {
				msg = msg[len(msg)-1000:]
			}
			res.Error = fmt.Sprintf("%s: %s", redactCredentials(err.Error()), msg)
		}
		report.Gates = append(report.Gates, res)
		fmt.Printf("[%s] passed=%v exit_code=%d (%dms)\n", g.Name, res.Passed, res.ExitCode, res.DurationMs)
	}

	report.OverallPassed = allOK
	writeReport(*outPath, report)
	if !allOK {
		os.Exit(1)
	}
}

func writeReport(path string, report releaseGateReport) {
	b, _ := json.MarshalIndent(report, "", "  ")
	_ = os.WriteFile(path, append(b, '\n'), 0o600)
}
