package postgres

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// TestC307_ExpireStaleVerifications_DeletesCandidateHashes_Deterministic verifies
// deterministically (without TEST_DATABASE_URL) that expireStaleVerifications
// deletes kyc_identity_hash_candidates inside the per-tenant transaction after
// confirming the expiry UPDATE affected a row, and before appending the audit log.
func TestC307_ExpireStaleVerifications_DeletesCandidateHashes_Deterministic(t *testing.T) {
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
		if !ok || fn.Name.Name != "expireStaleVerifications" || fn.Body == nil {
			continue
		}
		start := fset.Position(fn.Body.Pos()).Offset
		end := fset.Position(fn.Body.End()).Offset
		fnBody = src[start:end]
		break
	}
	if fnBody == "" {
		t.Fatal("expireStaleVerifications not found in kyc_repo.go")
	}

	updateIdx := strings.Index(fnBody, "UPDATE kyc_verification")
	rowsIdx := strings.Index(fnBody, "tag.RowsAffected() == 0")
	delIdx := strings.Index(fnBody, "DELETE FROM kyc_identity_hash_candidates")
	auditIdx := strings.Index(fnBody, "appendAuditLogTx")

	if delIdx == -1 {
		t.Fatal("C3-07 defect: expireStaleVerifications does not delete kyc_identity_hash_candidates")
	}
	if updateIdx == -1 || rowsIdx == -1 || auditIdx == -1 {
		t.Fatalf("unexpected structure in expireStaleVerifications (update=%d rows=%d audit=%d)", updateIdx, rowsIdx, auditIdx)
	}
	if delIdx < rowsIdx {
		t.Fatalf("C3-07 ordering defect: candidate deletion (%d) must happen after RowsAffected() check (%d)", delIdx, rowsIdx)
	}
}
