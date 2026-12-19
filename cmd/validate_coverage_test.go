package cmd_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	exemptMarker      = "//m12:validate-exempt"
	maintenanceMarker = "//m12:validate-maintenance"
)

func markerReason(content, marker string) string {
	idx := strings.Index(content, marker)
	if idx == -1 {
		return ""
	}
	remainder := content[idx+len(marker):]
	if eol := strings.Index(remainder, "\n"); eol != -1 {
		remainder = remainder[:eol]
	}
	return strings.TrimSpace(remainder)
}

// checkCmdDirectory validates that all binaries in cmdDir (except server):
//  1. Declare exactly one classification:
//     - //m12:validate-exempt <reason> (no deployment validation required), OR
//     - //m12:validate-maintenance <reason> (maintenance CLI: must call requireExplicitMaintDBURL
//       and ValidateMaintBootstrapRole, prohibiting fallback to DATABASE_URL), OR
//     - ValidateForRealDeployment (worker CLI: must connect via DatabaseWorkerURL and call
//       ValidateWorkerRole per ADR-030 / R5).
//  2. Reject unclassified commands and conflicting classifications.
func checkCmdDirectory(cmdDir string) ([]string, error) {
	entries, err := os.ReadDir(cmdDir)
	if err != nil {
		return nil, fmt.Errorf("read cmd directory %s: %w", cmdDir, err)
	}

	var violations []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		binName := entry.Name()
		if binName == "server" {
			continue
		}

		mainFile := filepath.Join(cmdDir, binName, "main.go")
		contentBytes, err := os.ReadFile(mainFile)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("read %s: %w", mainFile, err)
		}
		content := string(contentBytes)

		hasValidate := strings.Contains(content, "ValidateForRealDeployment")
		hasExempt := strings.Contains(content, exemptMarker)
		hasMaint := strings.Contains(content, maintenanceMarker)

		classCount := 0
		if hasValidate {
			classCount++
		}
		if hasExempt {
			classCount++
		}
		if hasMaint {
			classCount++
		}

		if classCount == 0 {
			violations = append(violations, fmt.Sprintf("%s: missing ValidateForRealDeployment, %s, or %s annotation", binName, maintenanceMarker, exemptMarker))
			continue
		}
		if classCount > 1 {
			violations = append(violations, fmt.Sprintf("%s: conflicting command classifications (must declare exactly one of ValidateForRealDeployment, %s, or %s)", binName, maintenanceMarker, exemptMarker))
			continue
		}

		switch {
		case hasExempt:
			if markerReason(content, exemptMarker) == "" {
				violations = append(violations, fmt.Sprintf("%s: %s marker requires a documented reason", binName, exemptMarker))
			}
		case hasMaint:
			if markerReason(content, maintenanceMarker) == "" {
				violations = append(violations, fmt.Sprintf("%s: %s marker requires a documented reason", binName, maintenanceMarker))
			}
			if !strings.Contains(content, "requireExplicitMaintDBURL") {
				violations = append(violations, fmt.Sprintf("%s: maintenance CLI must call requireExplicitMaintDBURL", binName))
			}
			if !strings.Contains(content, "ValidateMaintBootstrapRole") {
				violations = append(violations, fmt.Sprintf("%s: maintenance CLI must call postgres.ValidateMaintBootstrapRole", binName))
			}
		default:
			// Recurring worker jobs must connect via DatabaseWorkerURL and call ValidateWorkerRole (ADR-030)
			if !strings.Contains(content, "DatabaseWorkerURL") {
				violations = append(violations, fmt.Sprintf("%s: non-exempt job must connect via DatabaseWorkerURL", binName))
			}
			if !strings.Contains(content, "ValidateWorkerRole") {
				violations = append(violations, fmt.Sprintf("%s: non-exempt job must call postgres.ValidateWorkerRole", binName))
			}
		}
	}

	return violations, nil
}

func TestCommandValidationCoverage(t *testing.T) {
	violations, err := checkCmdDirectory(".")
	if err != nil {
		t.Fatalf("checkCmdDirectory failed: %v", err)
	}
	if len(violations) > 0 {
		t.Fatalf("command validation coverage violations found:\n  - %s", strings.Join(violations, "\n  - "))
	}
}

func TestCommandValidationCoverage_NegativeFixture(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. Unexempted binary without validation must fail
	badDir := filepath.Join(tmpDir, "bad-binary")
	if err := os.MkdirAll(badDir, 0755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}
	badMain := filepath.Join(badDir, "main.go")
	badCode := "package main\n\nfunc main() {}\n"
	if err := os.WriteFile(badMain, []byte(badCode), 0644); err != nil {
		t.Fatalf("write bad main failed: %v", err)
	}

	violations, err := checkCmdDirectory(tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(violations) == 0 {
		t.Fatalf("expected violation for unexempted binary without validation, got none")
	}
	if !strings.Contains(violations[0], "bad-binary") {
		t.Fatalf("expected violation mentioning bad-binary, got: %s", violations[0])
	}

	// 2. Binary with exempt marker but no reason must fail
	noReasonDir := filepath.Join(tmpDir, "no-reason-binary")
	if err := os.MkdirAll(noReasonDir, 0755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}
	noReasonMain := filepath.Join(noReasonDir, "main.go")
	noReasonCode := "package main\n\n//m12:validate-exempt\n\nfunc main() {}\n"
	if err := os.WriteFile(noReasonMain, []byte(noReasonCode), 0644); err != nil {
		t.Fatalf("write no-reason main failed: %v", err)
	}

	violations, err = checkCmdDirectory(tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	foundNoReason := false
	for _, v := range violations {
		if strings.Contains(v, "no-reason-binary") && strings.Contains(v, "documented reason") {
			foundNoReason = true
			break
		}
	}
	if !foundNoReason {
		t.Fatalf("expected violation for marker without reason, got: %v", violations)
	}

	// 3. Binary with validation but missing worker guard must fail
	noGuardDir := filepath.Join(tmpDir, "no-guard-binary")
	if err := os.MkdirAll(noGuardDir, 0755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}
	noGuardMain := filepath.Join(noGuardDir, "main.go")
	noGuardCode := "package main\n\nfunc main() {\n\t_ = cfg.ValidateForRealDeployment()\n}\n"
	if err := os.WriteFile(noGuardMain, []byte(noGuardCode), 0644); err != nil {
		t.Fatalf("write no-guard main failed: %v", err)
	}

	violations, err = checkCmdDirectory(tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	foundNoGuard := false
	for _, v := range violations {
		if strings.Contains(v, "no-guard-binary") && strings.Contains(v, "ValidateWorkerRole") {
			foundNoGuard = true
			break
		}
	}
	if !foundNoGuard {
		t.Fatalf("expected violation for missing worker role guard, got: %v", violations)
	}

	// 4. Binary with valid exempt marker and reason must pass
	_ = os.RemoveAll(badDir)
	_ = os.RemoveAll(noReasonDir)
	_ = os.RemoveAll(noGuardDir)
	validExemptDir := filepath.Join(tmpDir, "valid-exempt")
	if err := os.MkdirAll(validExemptDir, 0755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}
	validExemptMain := filepath.Join(validExemptDir, "main.go")
	validExemptCode := "package main\n\n//m12:validate-exempt maintenance tool with custom guards\n\nfunc main() {}\n"
	if err := os.WriteFile(validExemptMain, []byte(validExemptCode), 0644); err != nil {
		t.Fatalf("write valid exempt main failed: %v", err)
	}

	violations, err = checkCmdDirectory(tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(violations) != 0 {
		t.Fatalf("expected 0 violations for valid exempt binary, got: %v", violations)
	}
}

func TestCommandValidationCoverage_Categories(t *testing.T) {
	writeMain := func(dir, name, code string) string {
		binDir := filepath.Join(dir, name)
		if err := os.MkdirAll(binDir, 0755); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "main.go"), []byte(code), 0644); err != nil {
			t.Fatalf("write %s/main.go: %v", name, err)
		}
		return binDir
	}

	t.Run("accepts valid worker CLI", func(t *testing.T) {
		tmp := t.TempDir()
		writeMain(tmp, "good-worker", `package main
func main() {
	_ = cfg.ValidateForRealDeployment()
	_ = cfg.DatabaseWorkerURL
	_ = postgres.ValidateWorkerRole(ctx, pool)
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) != 0 {
			t.Fatalf("expected 0 violations for valid worker CLI, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("accepts valid maintenance CLI", func(t *testing.T) {
		tmp := t.TempDir()
		writeMain(tmp, "good-maint", `//m12:validate-maintenance privileged bootstrap CLI
package main
func main() {
	_, _ = requireExplicitMaintDBURL()
	_ = postgres.ValidateMaintBootstrapRole(ctx, pool)
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) != 0 {
			t.Fatalf("expected 0 violations for valid maintenance CLI, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("rejects maintenance CLI without explicit URL validation", func(t *testing.T) {
		tmp := t.TempDir()
		writeMain(tmp, "maint-no-url", `//m12:validate-maintenance privileged bootstrap CLI
package main
func main() {
	_ = postgres.ValidateMaintBootstrapRole(ctx, pool)
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) != 1 || !strings.Contains(violations[0], "requireExplicitMaintDBURL") {
			t.Fatalf("expected requireExplicitMaintDBURL violation, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("rejects maintenance CLI without role validation", func(t *testing.T) {
		tmp := t.TempDir()
		writeMain(tmp, "maint-no-role", `//m12:validate-maintenance privileged bootstrap CLI
package main
func main() {
	_, _ = requireExplicitMaintDBURL()
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) != 1 || !strings.Contains(violations[0], "ValidateMaintBootstrapRole") {
			t.Fatalf("expected ValidateMaintBootstrapRole violation, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("rejects maintenance CLI without reason", func(t *testing.T) {
		tmp := t.TempDir()
		writeMain(tmp, "maint-no-reason", `//m12:validate-maintenance
package main
func main() {
	_, _ = requireExplicitMaintDBURL()
	_ = postgres.ValidateMaintBootstrapRole(ctx, pool)
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) != 1 || !strings.Contains(violations[0], "documented reason") {
			t.Fatalf("expected documented reason violation, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("rejects conflicting classifications", func(t *testing.T) {
		tmp := t.TempDir()
		writeMain(tmp, "conflict-maint-exempt", `//m12:validate-maintenance privileged CLI
//m12:validate-exempt should not coexist
package main
func main() {}
`)
		writeMain(tmp, "conflict-worker-maint", `//m12:validate-maintenance privileged CLI
package main
func main() {
	_ = cfg.ValidateForRealDeployment()
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) != 2 {
			t.Fatalf("expected 2 conflicting classification violations, got err=%v violations=%v", err, violations)
		}
		for _, v := range violations {
			if !strings.Contains(v, "conflicting command classifications") {
				t.Fatalf("expected conflicting classification message, got: %s", v)
			}
		}
	})
}
