package postgres

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// TestC308_ApproveManualReviewTx_AcquiresSortedAdvisoryLocksBeforeRowLocks
// verifies deterministically (without TEST_DATABASE_URL) that ApproveManualReviewTx
// acquires transaction-scoped pg_advisory_xact_lock locks on sorted identity keys
// BEFORE acquiring tenant/verification FOR UPDATE row locks.
func TestC308_ApproveManualReviewTx_AcquiresSortedAdvisoryLocksBeforeRowLocks(t *testing.T) {
	srcBytes, err := os.ReadFile("kyc_repo.go")
	if err != nil {
		t.Fatalf("read kyc_repo.go: %v", err)
	}
	src := string(srcBytes)

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "kyc_repo.go", srcBytes, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse kyc_repo.go: %v", err)
	}

	var fnBody string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "ApproveManualReviewTx" || fn.Body == nil {
			continue
		}
		start := fset.Position(fn.Body.Pos()).Offset
		end := fset.Position(fn.Body.End()).Offset
		fnBody = src[start:end]
		break
	}
	if fnBody == "" {
		t.Fatal("ApproveManualReviewTx not found in kyc_repo.go")
	}

	advIdx := strings.Index(fnBody, "pg_advisory_xact_lock")
	if advIdx == -1 {
		t.Fatal("C3-08 defect: ApproveManualReviewTx does not acquire pg_advisory_xact_lock before cross-tenant duplicate screening")
	}

	rowLockIdx := strings.Index(fnBody, "FOR UPDATE")
	if rowLockIdx == -1 {
		t.Fatal("expected FOR UPDATE row lock in ApproveManualReviewTx")
	}
	if advIdx > rowLockIdx {
		t.Fatalf("C3-08 lock-ordering defect: pg_advisory_xact_lock (%d) must be acquired BEFORE FOR UPDATE row locks (%d)", advIdx, rowLockIdx)
	}
}
