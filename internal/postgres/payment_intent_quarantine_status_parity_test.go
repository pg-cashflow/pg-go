package postgres

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestPaymentIntentQuarantineStatusMatchesSQLConstraint inspects the latest
// migration defining chk_payment_intent_quarantine_status and verifies it matches
// the statuses accepted by RecordAttempt / MarkResolved in this repo, and that
// the retry scheduler partial index excludes both terminal states.
func TestPaymentIntentQuarantineStatusMatchesSQLConstraint(t *testing.T) {
	migDir := filepath.Join("..", "..", "migrations")
	entries, err := os.ReadDir(migDir)
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}
	var sqlFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			sqlFiles = append(sqlFiles, e.Name())
		}
	}
	sort.Strings(sqlFiles)

	constraintRe := regexp.MustCompile(`(?is)ADD\s+CONSTRAINT\s+chk_payment_intent_quarantine_status\s+CHECK\s*\(\s*status\s+IN\s*\(([^)]+)\)\s*\)`)
	indexRe := regexp.MustCompile(`(?is)CREATE\s+INDEX\s+(?:IF\s+NOT\s+EXISTS\s+)?idx_payment_intent_quarantine_next_check\s+ON\s+payment_intent_quarantine\s*\([^)]+\)\s+WHERE\s+([^;]+);`)

	var latestConstraintFile, latestIndexFile string
	var constraintList, indexWhere string
	for _, name := range sqlFiles {
		b, err := os.ReadFile(filepath.Join(migDir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		text := string(b)
		if m := constraintRe.FindStringSubmatch(text); m != nil {
			latestConstraintFile = name
			constraintList = m[1]
		}
		if m := indexRe.FindStringSubmatch(text); m != nil {
			latestIndexFile = name
			indexWhere = m[1]
		}
	}

	if latestConstraintFile == "" {
		t.Fatal("could not find chk_payment_intent_quarantine_status in migrations/*.sql")
	}
	if latestIndexFile == "" {
		t.Fatal("could not find idx_payment_intent_quarantine_next_check in migrations/*.sql")
	}

	// Extract quoted SQL status literals from the latest migration CHECK constraint.
	valRe := regexp.MustCompile(`'([^']+)'`)
	sqlStatuses := make(map[string]bool)
	for _, m := range valRe.FindAllStringSubmatch(constraintList, -1) {
		sqlStatuses[m[1]] = true
	}

	// Extract the exact status literals allowed by RecordAttempt in payment_intent_quarantine_repo.go
	// plus 'resolved' from MarkResolved.
	repoBytes, err := os.ReadFile("payment_intent_quarantine_repo.go")
	if err != nil {
		t.Fatalf("read payment_intent_quarantine_repo.go: %v", err)
	}
	repoText := string(repoBytes)
	switchRe := regexp.MustCompile(`(?s)switch\s+status\s*\{([^}]+)\}`)
	sm := switchRe.FindStringSubmatch(repoText)
	if sm == nil {
		t.Fatal("could not locate RecordAttempt status switch in payment_intent_quarantine_repo.go")
	}
	caseRe := regexp.MustCompile(`(?m)^\s*case\s+([^:]+):`)
	goCaseRe := regexp.MustCompile(`"([^"]+)"`)
	goStatuses := map[string]bool{"resolved": true}
	for _, cm := range caseRe.FindAllStringSubmatch(sm[1], -1) {
		for _, m := range goCaseRe.FindAllStringSubmatch(cm[1], -1) {
			goStatuses[m[1]] = true
		}
	}

	for st := range goStatuses {
		if !sqlStatuses[st] {
			t.Errorf("Go allows status %q but latest SQL constraint in %s does not: %v", st, latestConstraintFile, sqlStatuses)
		}
	}
	for st := range sqlStatuses {
		if !goStatuses[st] {
			t.Errorf("SQL constraint in %s allows status %q but Go repo does not handle it: %v", latestConstraintFile, st, goStatuses)
		}
	}

	// Verify the latest partial index excludes both terminal states.
	whereUpper := strings.ToUpper(indexWhere)
	if !strings.Contains(whereUpper, "'RESOLVED'") || !strings.Contains(whereUpper, "'ORDER_NOT_FOUND'") {
		t.Errorf("latest idx_payment_intent_quarantine_next_check (%s) WHERE clause must exclude 'resolved' and 'order_not_found', got: %s", latestIndexFile, indexWhere)
	}
	// Verify ListReady excludes both terminal states too.
	if !strings.Contains(repoText, "status NOT IN ('resolved', 'order_not_found')") {
		t.Error("ListReady in payment_intent_quarantine_repo.go must explicitly exclude ('resolved', 'order_not_found')")
	}
}
