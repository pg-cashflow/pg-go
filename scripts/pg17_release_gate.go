//go:build ignore

package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

type gateSpec struct {
	Name string
	Args []string
}

type gateResult struct {
	Name       string `json:"name"`
	Command    string `json:"command"`
	Passed     bool   `json:"passed"`
	DurationMs int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
}

type releaseGateReport struct {
	GeneratedAt   string       `json:"generated_at"`
	RequireDB     bool         `json:"require_db"`
	OverallPassed bool         `json:"overall_passed"`
	Gates         []gateResult `json:"gates"`
}

func main() {
	outPath := flag.String("out", "pg17-release-gate-report.json", "path to write JSON release gate report")
	flag.Parse()

	report := releaseGateReport{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		RequireDB:   true,
	}

	if strings.TrimSpace(os.Getenv("TEST_DATABASE_URL")) == "" {
		report.OverallPassed = false
		report.Gates = []gateResult{{
			Name:    "env_preflight",
			Command: "check TEST_DATABASE_URL",
			Passed:  false,
			Error:   "TEST_DATABASE_URL must be set for PostgreSQL 17 release gate",
		}}
		writeReport(*outPath, report)
		fmt.Fprintln(os.Stderr, "pg17_release_gate: TEST_DATABASE_URL is not set")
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
		cmd := exec.Command("go", g.Args...)
		cmd.Env = append(os.Environ(), "REQUIRE_DB=1")
		var outBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &outBuf
		err := cmd.Run()
		dur := time.Since(start).Milliseconds()

		res := gateResult{
			Name:       g.Name,
			Command:    "go " + strings.Join(g.Args, " "),
			Passed:     err == nil,
			DurationMs: dur,
		}
		if err != nil {
			allOK = false
			msg := strings.TrimSpace(outBuf.String())
			if len(msg) > 1000 {
				msg = msg[len(msg)-1000:]
			}
			res.Error = fmt.Sprintf("%v: %s", err, msg)
		}
		report.Gates = append(report.Gates, res)
		fmt.Printf("[%s] passed=%v (%dms)\n", g.Name, res.Passed, res.DurationMs)
	}

	report.OverallPassed = allOK
	writeReport(*outPath, report)
	if !allOK {
		os.Exit(1)
	}
}

func writeReport(path string, report releaseGateReport) {
	b, _ := json.MarshalIndent(report, "", "  ")
	_ = os.WriteFile(path, append(b, '\n'), 0o644)
}
