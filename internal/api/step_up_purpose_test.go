package api

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
)

func TestStepUpPurpose_StaticAllHandlerAssignmentsUseBoundedPurposes(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob api go files: %v", err)
	}

	fset := token.NewFileSet()
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i, lhs := range assign.Lhs {
				sel, ok := lhs.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Purpose" {
					continue
				}
				lhsStr := exprString(sel.X)
				if !strings.Contains(lhsStr, "StepUpAuth") {
					continue
				}
				if i >= len(assign.Rhs) {
					continue
				}
				rhs := assign.Rhs[i]
				pos := fset.Position(assign.Pos())
				switch v := rhs.(type) {
				case *ast.BasicLit:
					val := strings.Trim(v.Value, `"`)
					if len(val) > 32 {
						t.Errorf("%s:%d: literal Purpose %q exceeds VARCHAR(32) (%d chars)", file, pos.Line, val, len(val))
					}
				case *ast.BinaryExpr:
					t.Errorf("%s:%d: concatenated Purpose assignment risks exceeding VARCHAR(32); use a compact helper", file, pos.Line)
				case *ast.CallExpr:
					callName := exprString(v.Fun)
					if callName == "fmt.Sprintf" && len(v.Args) > 0 {
						if lit, ok := v.Args[0].(*ast.BasicLit); ok {
							fmtStr := strings.Trim(lit.Value, `"`)
							if strings.Contains(fmtStr, "resolve_settlement:") ||
								strings.Contains(fmtStr, "disburse_departure_cash:") ||
								strings.Contains(fmtStr, "unapplied_receipt_credit:") {
								t.Errorf("%s:%d: fmt.Sprintf Purpose %q exceeds VARCHAR(32) when formatted with UUID", file, pos.Line, fmtStr)
							}
						}
					}
				}
			}
			return true
		})
	}
}

func exprString(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return exprString(v.X) + "." + v.Sel.Name
	default:
		return ""
	}
}

func TestStepUpPurpose_AllHelpersContract(t *testing.T) {
	idA := uuid.MustParse("11111111-2222-4333-8444-555555555555")
	idB := uuid.MustParse("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")

	helpers := []struct {
		name   string
		prefix string
		fn     func(uuid.UUID) string
	}{
		{"departureCashPurpose", "dc", departureCashPurpose},
		{"resolveSettlementPurpose", "rs", resolveSettlementPurpose},
		{"unappliedCreditPurpose", "uc", unappliedCreditPurpose},
		{"waiveDuePurpose", "wd", waiveDuePurpose},
		{"paymentRefundPurpose", "rf", paymentRefundPurpose},
		{"unappliedReceiptRefundPurpose", "ur", unappliedReceiptRefundPurpose},
	}

	seenSameID := make(map[string]string, len(helpers))
	for _, h := range helpers {
		gotA1 := h.fn(idA)
		gotA2 := h.fn(idA)
		gotB := h.fn(idB)

		if len(gotA1) != 24 || len(gotA1) > 32 {
			t.Fatalf("%s(%s): expected 24 chars (<= 32), got %d (%q)", h.name, idA, len(gotA1), gotA1)
		}
		if !strings.HasPrefix(gotA1, h.prefix) {
			t.Fatalf("%s(%s): expected prefix %q, got %q", h.name, idA, h.prefix, gotA1)
		}
		if gotA1 != gotA2 {
			t.Fatalf("%s(%s): non-deterministic output %q != %q", h.name, idA, gotA1, gotA2)
		}
		if gotA1 == gotB {
			t.Fatalf("%s: different UUIDs produced identical purpose %q", h.name, gotA1)
		}
		if prev, dup := seenSameID[gotA1]; dup {
			t.Fatalf("same UUID produced colliding purpose %q for %s and %s", gotA1, prev, h.name)
		}
		seenSameID[gotA1] = h.name
	}
}

type scopedPurposeAuthStub struct {
	issuedPurpose string
	issuedOTP     string
}

func (s *scopedPurposeAuthStub) VerifyStepUpOTPSpecific(_ context.Context, _, otp, purpose string, _ *uuid.UUID) error {
	if otp != s.issuedOTP || purpose != s.issuedPurpose {
		return auth.ErrInvalidOTP
	}
	return nil
}

func TestStepUpPurpose_CrossResourceAndCrossOperationReplayRejected(t *testing.T) {
	depA := uuid.New()
	depB := uuid.New()

	stub := &scopedPurposeAuthStub{
		issuedPurpose: departureCashPurpose(depA),
		issuedOTP:     "654321",
	}

	// Exact resource + operation succeeds.
	if err := stub.VerifyStepUpOTPSpecific(context.Background(), "+919000000001", "654321", departureCashPurpose(depA), nil); err != nil {
		t.Fatalf("expected issued purpose to verify, got: %v", err)
	}

	// Cross-resource replay (departure B) must fail.
	if err := stub.VerifyStepUpOTPSpecific(context.Background(), "+919000000001", "654321", departureCashPurpose(depB), nil); err == nil {
		t.Fatal("expected cross-resource OTP replay for departure B to be rejected")
	}

	// Cross-operation replay on same UUID must fail.
	otherOps := []struct {
		name    string
		purpose string
	}{
		{"resolveSettlement", resolveSettlementPurpose(depA)},
		{"unappliedCredit", unappliedCreditPurpose(depA)},
		{"waiveDue", waiveDuePurpose(depA)},
		{"paymentRefund", paymentRefundPurpose(depA)},
		{"unappliedReceiptRefund", unappliedReceiptRefundPurpose(depA)},
		{"payout_approval", "payout_approval"},
	}
	for _, op := range otherOps {
		if err := stub.VerifyStepUpOTPSpecific(context.Background(), "+919000000001", "654321", op.purpose, nil); err == nil {
			t.Fatalf("expected cross-operation OTP replay for %s (%q) to be rejected", op.name, op.purpose)
		}
	}
}
