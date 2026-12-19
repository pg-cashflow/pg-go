package cmd_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	exemptMarker      = "//m12:validate-exempt"
	maintenanceMarker = "//m12:validate-maintenance"
	postgresImport    = "github.com/pg-cashflow/pg-go/internal/postgres"
)

func extractMarker(f *ast.File, marker string) (found bool, reason string) {
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			text := strings.TrimSpace(c.Text)
			if strings.HasPrefix(text, marker) {
				rem := strings.TrimSpace(strings.TrimPrefix(text, marker))
				return true, rem
			}
		}
	}
	return false, ""
}

// resolvePostgresAlias returns the local package identifier bound to
// "github.com/pg-cashflow/pg-go/internal/postgres", or "" if not imported.
func resolvePostgresAlias(f *ast.File) string {
	for _, imp := range f.Imports {
		if imp.Path == nil {
			continue
		}
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p != postgresImport {
			continue
		}
		if imp.Name != nil {
			if imp.Name.Name == "_" || imp.Name.Name == "." {
				return ""
			}
			return imp.Name.Name
		}
		return "postgres"
	}
	return ""
}

func findMainFunc(f *ast.File) *ast.FuncDecl {
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Recv == nil && fn.Name != nil && fn.Name.Name == "main" && fn.Body != nil {
			return fn
		}
	}
	return nil
}

func collectLocalFuncs(f *ast.File) map[string]*ast.FuncDecl {
	out := make(map[string]*ast.FuncDecl)
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Recv == nil && fn.Name != nil && fn.Body != nil {
			out[fn.Name.Name] = fn
		}
	}
	return out
}

func isCallNamed(call *ast.CallExpr, pkgName, fnName string) bool {
	if call == nil {
		return false
	}
	if pkgName == "" {
		ident, ok := call.Fun.(*ast.Ident)
		return ok && ident.Name == fnName
	}
	if pkgName == "" {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil || sel.Sel.Name != fnName {
		return false
	}
	if ident, ok := sel.X.(*ast.Ident); ok {
		return ident.Name == pkgName
	}
	return false
}

func isMethodCallNamed(call *ast.CallExpr, methodName string) bool {
	if call == nil {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && sel.Sel != nil && sel.Sel.Name == methodName
}

func isTerminatingStmt(stmt ast.Stmt) bool {
	switch s := stmt.(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.ExprStmt:
		if call, ok := s.X.(*ast.CallExpr); ok {
			if isCallNamed(call, "os", "Exit") || isCallNamed(call, "log", "Fatal") || isCallNamed(call, "log", "Fatalf") || isCallNamed(call, "", "panic") {
				return true
			}
		}
	}
	return false
}

func blockAlwaysTerminates(b *ast.BlockStmt) bool {
	if b == nil {
		return false
	}
	for _, st := range b.List {
		if isTerminatingStmt(st) {
			return true
		}
	}
	return false
}

// isErrNotNilCheck reports whether cond is `errIdent != nil` (or `nil != errIdent`).
func isErrNotNilCheck(cond ast.Expr, errIdent string) bool {
	bin, ok := cond.(*ast.BinaryExpr)
	if !ok || bin.Op != token.NEQ {
		return false
	}
	lIdent, lOk := bin.X.(*ast.Ident)
	rIdent, rOk := bin.Y.(*ast.Ident)
	return (lOk && lIdent.Name == errIdent && rOk && rIdent.Name == "nil") ||
		(rOk && rIdent.Name == errIdent && lOk && lIdent.Name == "nil")
}

// checkIfTerminatesOnError checks whether stmt is an `if err := <call>; err != nil { <terminate> }`
// statement, returning the matched call if so.
func callFromCheckedIfErr(stmt ast.Stmt) (*ast.CallExpr, bool) {
	ifStmt, ok := stmt.(*ast.IfStmt)
	if !ok || ifStmt.Init == nil || !blockAlwaysTerminates(ifStmt.Body) {
		return nil, false
	}
	assign, ok := ifStmt.Init.(*ast.AssignStmt)
	if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
		return nil, false
	}
	errIdent, ok := assign.Lhs[0].(*ast.Ident)
	if !ok || errIdent.Name == "_" {
		return nil, false
	}
	call, ok := assign.Rhs[0].(*ast.CallExpr)
	if !ok {
		return nil, false
	}
	if !isErrNotNilCheck(ifStmt.Cond, errIdent.Name) {
		return nil, false
	}
	return call, true
}

func stmtUsesIdent(stmt ast.Stmt, target string) bool {
	if stmt == nil || target == "" {
		return false
	}
	found := false
	ast.Inspect(stmt, func(n ast.Node) bool {
		if found {
			return false
		}
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		if ident, ok := n.(*ast.Ident); ok && ident.Name == target {
			found = true
			return false
		}
		return true
	})
	return found
}

// isBenignPoolUse permits only `defer pool.Close()` and `if err != nil { ... }` error checks
// between postgres.NewPool(...) and the mandatory role-validation statement.
func isBenignPoolUse(stmt ast.Stmt, poolIdent string) bool {
	switch s := stmt.(type) {
	case *ast.DeferStmt:
		if s.Call != nil {
			if sel, ok := s.Call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Close" {
				if ident, ok := sel.X.(*ast.Ident); ok && ident.Name == poolIdent {
					return true
				}
			}
		}
	}
	return false
}

// orderedStep records a single guaranteed-execution statement along the unconditional spine
// of main() (and any unconditionally invoked local helper such as main() -> run()).
type orderedStep struct {
	stmt ast.Stmt
	seq  int
}

// collectSpine collects unconditional top-level statements along the guaranteed execution
// path starting from func main(). It follows an unconditional direct call to a local helper
// (including `if err := run(); err != nil { log.Fatal(err) }`) so idiomatic Go CLIs work
// while conditional branches (`if runtimeCondition { ... }`), closures, unused helpers,
// and dead `if false { ... }` blocks are NOT added to the guaranteed spine.
func collectSpine(body *ast.BlockStmt, localFuncs map[string]*ast.FuncDecl) []orderedStep {
	var steps []orderedStep
	visited := map[string]bool{"main": true}
	seq := 0

	var walk func(b *ast.BlockStmt)
	walk = func(b *ast.BlockStmt) {
		if b == nil {
			return
		}
		for _, st := range b.List {
			// Follow `if err := helper(); err != nil { <terminate> }` unconditionally
			// because helper() always executes before continuing.
			if call, ok := callFromCheckedIfErr(st); ok {
				if ident, ok := call.Fun.(*ast.Ident); ok && !visited[ident.Name] {
					if fn, exists := localFuncs[ident.Name]; exists && fn.Body != nil {
						visited[ident.Name] = true
						walk(fn.Body)
						continue
					}
				}
			}
			// Follow bare direct call `helper()`.
			if expr, ok := st.(*ast.ExprStmt); ok {
				if call, ok := expr.X.(*ast.CallExpr); ok {
					if ident, ok := call.Fun.(*ast.Ident); ok && !visited[ident.Name] {
						if fn, exists := localFuncs[ident.Name]; exists && fn.Body != nil {
							visited[ident.Name] = true
							walk(fn.Body)
							continue
						}
					}
				}
			}
			seq++
			steps = append(steps, orderedStep{stmt: st, seq: seq})
			if isTerminatingStmt(st) {
				break
			}
		}
	}

	walk(body)
	return steps
}

// hasAnyCallInFile reports whether a call matching pred exists anywhere in main() or
// reachable local helpers (including inside conditionals), used purely for classification
// conflict detection (e.g., rejecting a worker binary that puts ValidateForRealDeployment
// inside a conditional branch).
func hasValidateCallAnywhere(f *ast.File, mainFn *ast.FuncDecl) bool {
	if mainFn == nil {
		return false
	}
	found := false
	localFuncs := collectLocalFuncs(f)
	visited := map[string]bool{"main": true}
	var scan func(n ast.Node)
	scan = func(n ast.Node) {
		if found || n == nil {
			return
		}
		ast.Inspect(n, func(node ast.Node) bool {
			if found || node == nil {
				return false
			}
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			if isMethodCallNamed(call, "ValidateForRealDeployment") {
				found = true
				return false
			}
			if ident, ok := call.Fun.(*ast.Ident); ok && !visited[ident.Name] {
				if fn, exists := localFuncs[ident.Name]; exists && fn.Body != nil {
					visited[ident.Name] = true
					scan(fn.Body)
				}
			}
			return true
		})
	}
	scan(mainFn.Body)
	return found
}

// checkCmdDirectory validates using Go AST inspection that every binary in cmdDir (except server):
//  1. Declares exactly one classification:
//     - //m12:validate-exempt <reason>
//     - //m12:validate-maintenance <reason>
//     - Worker CLI (calls ValidateForRealDeployment)
//  2. Enforces guaranteed (unconditional) execution along the main() spine:
//     - Imports real "github.com/pg-cashflow/pg-go/internal/postgres" (not a spoofed package).
//     - Validators are unconditional and have checked, terminating error handling.
//     - Maintenance CLI passes the exact identifier returned by requireExplicitMaintDBURL()
//       into postgres.NewPool(..., dbURL), with no prior reassignment.
//     - Worker CLI passes *.DatabaseWorkerURL into postgres.NewPool(...).
//     - Role validation runs after postgres.NewPool(...) and before any other use of pool.
func checkCmdDirectory(cmdDir string) ([]string, error) {
	entries, err := os.ReadDir(cmdDir)
	if err != nil {
		return nil, fmt.Errorf("read cmd directory %s: %w", cmdDir, err)
	}

	var violations []string
	fset := token.NewFileSet()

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

		parsed, err := parser.ParseFile(fset, mainFile, contentBytes, parser.ParseComments)
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s: failed to parse main.go: %v", binName, err))
			continue
		}

		hasExempt, exemptReason := extractMarker(parsed, exemptMarker)
		hasMaint, maintReason := extractMarker(parsed, maintenanceMarker)
		pgAlias := resolvePostgresAlias(parsed)
		mainFn := findMainFunc(parsed)
		var spine []orderedStep
		if mainFn != nil {
			spine = collectSpine(mainFn.Body, collectLocalFuncs(parsed))
		}
		hasValidate := hasValidateCallAnywhere(parsed, mainFn)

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
			if exemptReason == "" {
				violations = append(violations, fmt.Sprintf("%s: %s marker requires a documented reason", binName, exemptMarker))
			}

		case hasMaint:
			if maintReason == "" {
				violations = append(violations, fmt.Sprintf("%s: %s marker requires a documented reason", binName, maintenanceMarker))
			}
			if pgAlias == "" {
				violations = append(violations, fmt.Sprintf("%s: maintenance CLI must import %q", binName, postgresImport))
				continue
			}
			checkMaintSpine(binName, pgAlias, spine, &violations)

		default:
			if pgAlias == "" {
				violations = append(violations, fmt.Sprintf("%s: non-exempt job must import %q", binName, postgresImport))
				continue
			}
			checkWorkerSpine(binName, pgAlias, spine, &violations)
		}
	}

	return violations, nil
}

func checkMaintSpine(binName, pgAlias string, spine []orderedStep, violations *[]string) {
	var (
		maintURLSeq   = -1
		maintURLIdent string
		reassigned    bool

		newPoolSeq  = -1
		newPoolArg  ast.Expr
		poolIdent   string
		roleValSeq  = -1
		roleChecked bool
	)

	for _, s := range spine {
		// 1. dbURL, err := requireExplicitMaintDBURL()
		if a, ok := s.stmt.(*ast.AssignStmt); ok && len(a.Rhs) == 1 {
			if call, ok := a.Rhs[0].(*ast.CallExpr); ok && isCallNamed(call, "", "requireExplicitMaintDBURL") {
				if len(a.Lhs) >= 1 {
					if id, ok := a.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
						maintURLSeq = s.seq
						maintURLIdent = id.Name
						reassigned = false
						continue
					}
				}
			}
		}
		// Track reassignment of maintURLIdent before NewPool.
		if maintURLIdent != "" && newPoolSeq == -1 {
			if a, ok := s.stmt.(*ast.AssignStmt); ok {
				for _, lhs := range a.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name == maintURLIdent {
						reassigned = true
					}
				}
			}
		}
		// 2. pool, err := postgres.NewPool(ctx, dbURL)
		if newPoolSeq == -1 {
			if a, ok := s.stmt.(*ast.AssignStmt); ok && len(a.Rhs) == 1 {
				if call, ok := a.Rhs[0].(*ast.CallExpr); ok && isCallNamed(call, pgAlias, "NewPool") && len(call.Args) >= 2 {
					newPoolSeq = s.seq
					newPoolArg = call.Args[1]
					if len(a.Lhs) >= 1 {
						if id, ok := a.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
							poolIdent = id.Name
						}
					}
					continue
				}
			}
		}
		// 3. Checked unconditional role validation: if err := postgres.ValidateMaintBootstrapRole(...); err != nil { terminate }
		if roleValSeq == -1 {
			if call, ok := callFromCheckedIfErr(s.stmt); ok && isCallNamed(call, pgAlias, "ValidateMaintBootstrapRole") {
				roleValSeq = s.seq
				roleChecked = true
				continue
			}
		}
		// 4. Reject any privileged use of pool between NewPool and ValidateMaintBootstrapRole.
		if newPoolSeq != -1 && roleValSeq == -1 && poolIdent != "" {
			if !isBenignPoolUse(s.stmt, poolIdent) && stmtUsesIdent(s.stmt, poolIdent) {
				*violations = append(*violations, fmt.Sprintf("%s: maintenance CLI uses pool %q before ValidateMaintBootstrapRole", binName, poolIdent))
			}
		}
	}

	if maintURLSeq == -1 || maintURLIdent == "" {
		*violations = append(*violations, fmt.Sprintf("%s: maintenance CLI must unconditionally assign requireExplicitMaintDBURL() in func main()", binName))
	}
	if newPoolSeq == -1 {
		*violations = append(*violations, fmt.Sprintf("%s: maintenance CLI must unconditionally call postgres.NewPool(..., dbURL) in func main()", binName))
	} else {
		if maintURLSeq != -1 && newPoolSeq < maintURLSeq {
			*violations = append(*violations, fmt.Sprintf("%s: maintenance CLI must call requireExplicitMaintDBURL() before postgres.NewPool()", binName))
		}
		if reassigned {
			*violations = append(*violations, fmt.Sprintf("%s: maintenance URL variable %q is reassigned before postgres.NewPool()", binName, maintURLIdent))
		}
		argIdent, ok := newPoolArg.(*ast.Ident)
		if !ok || argIdent.Name != maintURLIdent {
			*violations = append(*violations, fmt.Sprintf("%s: maintenance CLI must pass %q from requireExplicitMaintDBURL() directly to postgres.NewPool()", binName, maintURLIdent))
		}
	}
	if !roleChecked || roleValSeq == -1 {
		*violations = append(*violations, fmt.Sprintf("%s: maintenance CLI must unconditionally call postgres.ValidateMaintBootstrapRole and handle its error", binName))
	} else if newPoolSeq != -1 && roleValSeq < newPoolSeq {
		*violations = append(*violations, fmt.Sprintf("%s: maintenance CLI must call postgres.ValidateMaintBootstrapRole after postgres.NewPool()", binName))
	}
}

func checkWorkerSpine(binName, pgAlias string, spine []orderedStep, violations *[]string) {
	var (
		validateSeq = -1
		newPoolSeq  = -1
		newPoolArg  ast.Expr
		poolIdent   string
		roleValSeq  = -1
		roleChecked bool
	)

	for _, s := range spine {
		// 1. Checked unconditional `if err := cfg.ValidateForRealDeployment(); err != nil { terminate }`
		if validateSeq == -1 {
			if call, ok := callFromCheckedIfErr(s.stmt); ok && isMethodCallNamed(call, "ValidateForRealDeployment") {
				validateSeq = s.seq
				continue
			}
		}
		// 2. pool, err := postgres.NewPool(ctx, cfg.DatabaseWorkerURL)
		if newPoolSeq == -1 {
			if a, ok := s.stmt.(*ast.AssignStmt); ok && len(a.Rhs) == 1 {
				if call, ok := a.Rhs[0].(*ast.CallExpr); ok && isCallNamed(call, pgAlias, "NewPool") && len(call.Args) >= 2 {
					newPoolSeq = s.seq
					newPoolArg = call.Args[1]
					if len(a.Lhs) >= 1 {
						if id, ok := a.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
							poolIdent = id.Name
						}
					}
					continue
				}
			}
		}
		// 3. Checked unconditional role validation: if err := postgres.ValidateWorkerRole(...); err != nil { terminate }
		if roleValSeq == -1 {
			if call, ok := callFromCheckedIfErr(s.stmt); ok && isCallNamed(call, pgAlias, "ValidateWorkerRole") {
				roleValSeq = s.seq
				roleChecked = true
				continue
			}
		}
		// 4. Reject any use of pool between NewPool and ValidateWorkerRole.
		if newPoolSeq != -1 && roleValSeq == -1 && poolIdent != "" {
			if !isBenignPoolUse(s.stmt, poolIdent) && stmtUsesIdent(s.stmt, poolIdent) {
				*violations = append(*violations, fmt.Sprintf("%s: non-exempt job uses pool %q before ValidateWorkerRole", binName, poolIdent))
			}
		}
	}

	if validateSeq == -1 {
		*violations = append(*violations, fmt.Sprintf("%s: non-exempt job must unconditionally call ValidateForRealDeployment() and handle its error", binName))
	}
	if newPoolSeq == -1 {
		*violations = append(*violations, fmt.Sprintf("%s: non-exempt job must unconditionally call postgres.NewPool(ctx, cfg.DatabaseWorkerURL)", binName))
	} else {
		if validateSeq != -1 && newPoolSeq < validateSeq {
			*violations = append(*violations, fmt.Sprintf("%s: non-exempt job must call ValidateForRealDeployment() before postgres.NewPool()", binName))
		}
		sel, ok := newPoolArg.(*ast.SelectorExpr)
		if !ok || sel.Sel == nil || sel.Sel.Name != "DatabaseWorkerURL" {
			*violations = append(*violations, fmt.Sprintf("%s: non-exempt job must connect via DatabaseWorkerURL in postgres.NewPool()", binName))
		}
	}
	if !roleChecked || roleValSeq == -1 {
		*violations = append(*violations, fmt.Sprintf("%s: non-exempt job must unconditionally call postgres.ValidateWorkerRole and handle its error", binName))
	} else if newPoolSeq != -1 && roleValSeq < newPoolSeq {
		*violations = append(*violations, fmt.Sprintf("%s: non-exempt job must call postgres.ValidateWorkerRole after postgres.NewPool()", binName))
	}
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

func writeFixture(t *testing.T, dir, name, code string) {
	t.Helper()
	binDir := filepath.Join(dir, name)
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", name, err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "main.go"), []byte(code), 0o644); err != nil {
		t.Fatalf("write %s/main.go: %v", name, err)
	}
}

func TestCommandValidationCoverage_NegativeFixture(t *testing.T) {
	t.Run("unexempted binary without validation fails", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "bad-binary", "package main\nfunc main() {}\n")
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) == 0 || !strings.Contains(violations[0], "bad-binary") {
			t.Fatalf("expected violation for bad-binary, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("exempt marker without reason fails", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "no-reason", "//m12:validate-exempt\npackage main\nfunc main() {}\n")
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) == 0 || !strings.Contains(violations[0], "documented reason") {
			t.Fatalf("expected documented reason violation, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("valid exempt binary passes", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "valid-exempt", "//m12:validate-exempt maintenance tool with custom guards\npackage main\nfunc main() {}\n")
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) != 0 {
			t.Fatalf("expected 0 violations, got err=%v violations=%v", err, violations)
		}
	})
}

func TestCommandValidationCoverage_Categories(t *testing.T) {
	t.Run("accepts valid worker CLI", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "good-worker", `package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func main() {
	if err := cfg.ValidateForRealDeployment(); err != nil {
		return
	}
	pool, err := postgres.NewPool(ctx, cfg.DatabaseWorkerURL)
	if err != nil {
		return
	}
	defer pool.Close()
	if err := postgres.ValidateWorkerRole(ctx, pool, cfg.AppEnv); err != nil {
		return
	}
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) != 0 {
			t.Fatalf("expected 0 violations for valid worker CLI, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("accepts valid maintenance CLI", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "good-maint", `//m12:validate-maintenance privileged bootstrap CLI
package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func main() {
	dbURL, err := requireExplicitMaintDBURL()
	if err != nil {
		return
	}
	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		return
	}
	defer pool.Close()
	if err := postgres.ValidateMaintBootstrapRole(ctx, pool); err != nil {
		return
	}
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) != 0 {
			t.Fatalf("expected 0 violations for valid maintenance CLI, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("rejects required calls inside comments", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "comment-spoof", `//m12:validate-maintenance privileged bootstrap CLI
package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func main() {
	// dbURL, err := requireExplicitMaintDBURL()
	// pool, err := postgres.NewPool(ctx, dbURL)
	// postgres.ValidateMaintBootstrapRole(ctx, pool)
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) == 0 {
			t.Fatalf("expected rejection for comment-only calls, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("rejects required calls inside unused helper", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "unused-helper", `//m12:validate-maintenance privileged bootstrap CLI
package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func neverCalled() {
	dbURL, _ := requireExplicitMaintDBURL()
	pool, _ := postgres.NewPool(ctx, dbURL)
	if err := postgres.ValidateMaintBootstrapRole(ctx, pool); err != nil {
		return
	}
}
func main() {}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) == 0 {
			t.Fatalf("expected rejection for unused helper calls, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("rejects required calls inside unused closure", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "unused-closure", `//m12:validate-maintenance privileged bootstrap CLI
package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func main() {
	_ = func() {
		dbURL, _ := requireExplicitMaintDBURL()
		pool, _ := postgres.NewPool(ctx, dbURL)
		if err := postgres.ValidateMaintBootstrapRole(ctx, pool); err != nil {
			return
		}
	}
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) == 0 {
			t.Fatalf("expected rejection for unused closure calls, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("rejects validator inside runtime conditional branch only", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "cond-maint", `//m12:validate-maintenance privileged bootstrap CLI
package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func main() {
	dbURL, err := requireExplicitMaintDBURL()
	if err != nil {
		return
	}
	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		return
	}
	if strictMode {
		if err := postgres.ValidateMaintBootstrapRole(ctx, pool); err != nil {
			return
		}
	}
}
`)
		writeFixture(t, tmp, "cond-worker", `package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func main() {
	if strictMode {
		if err := cfg.ValidateForRealDeployment(); err != nil {
			return
		}
	}
	pool, err := postgres.NewPool(ctx, cfg.DatabaseWorkerURL)
	if err != nil {
		return
	}
	if err := postgres.ValidateWorkerRole(ctx, pool, cfg.AppEnv); err != nil {
		return
	}
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var sawMaint, sawWorker bool
		for _, v := range violations {
			if strings.HasPrefix(v, "cond-maint:") && strings.Contains(v, "unconditionally call postgres.ValidateMaintBootstrapRole") {
				sawMaint = true
			}
			if strings.HasPrefix(v, "cond-worker:") && strings.Contains(v, "unconditionally call ValidateForRealDeployment()") {
				sawWorker = true
			}
		}
		if !sawMaint || !sawWorker {
			t.Fatalf("expected conditional rejections for both cond-maint and cond-worker, got violations=%v", violations)
		}
	})

	t.Run("rejects validator with ignored error", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "ignored-maint-err", `//m12:validate-maintenance privileged bootstrap CLI
package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func main() {
	dbURL, err := requireExplicitMaintDBURL()
	if err != nil {
		return
	}
	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		return
	}
	_ = postgres.ValidateMaintBootstrapRole(ctx, pool)
}
`)
		writeFixture(t, tmp, "ignored-worker-err", `package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func main() {
	_ = cfg.ValidateForRealDeployment()
	pool, err := postgres.NewPool(ctx, cfg.DatabaseWorkerURL)
	if err != nil {
		return
	}
	_ = postgres.ValidateWorkerRole(ctx, pool, cfg.AppEnv)
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var sawMaint, sawWorkerDeploy, sawWorkerRole bool
		for _, v := range violations {
			if strings.HasPrefix(v, "ignored-maint-err:") && strings.Contains(v, "handle its error") {
				sawMaint = true
			}
			if strings.HasPrefix(v, "ignored-worker-err:") && strings.Contains(v, "ValidateForRealDeployment() and handle its error") {
				sawWorkerDeploy = true
			}
			if strings.HasPrefix(v, "ignored-worker-err:") && strings.Contains(v, "ValidateWorkerRole and handle its error") {
				sawWorkerRole = true
			}
		}
		if !sawMaint || !sawWorkerDeploy || !sawWorkerRole {
			t.Fatalf("expected ignored-error rejections for maint and worker validators, got violations=%v", violations)
		}
	})

	t.Run("rejects privileged operation before role validation", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "maint-early-use", `//m12:validate-maintenance privileged bootstrap CLI
package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func main() {
	dbURL, err := requireExplicitMaintDBURL()
	if err != nil {
		return
	}
	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		return
	}
	defer pool.Close()
	_, _ = pool.Exec(ctx, "DELETE FROM mfa_bootstrap_state")
	if err := postgres.ValidateMaintBootstrapRole(ctx, pool); err != nil {
		return
	}
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) != 1 || !strings.Contains(violations[0], "before ValidateMaintBootstrapRole") {
			t.Fatalf("expected early-use violation, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("rejects spoofed postgres package import", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "spoof-maint-pkg", `//m12:validate-maintenance privileged bootstrap CLI
package main
import "example.com/spoof/postgres"
func main() {
	dbURL, err := requireExplicitMaintDBURL()
	if err != nil {
		return
	}
	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		return
	}
	if err := postgres.ValidateMaintBootstrapRole(ctx, pool); err != nil {
		return
	}
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) != 1 || !strings.Contains(violations[0], postgresImport) {
			t.Fatalf("expected spoofed import violation, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("rejects wrong database URL variable in maintenance CLI", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "wrong-url", `//m12:validate-maintenance privileged bootstrap CLI
package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func main() {
	dbURL, err := requireExplicitMaintDBURL()
	if err != nil {
		return
	}
	_ = dbURL
	pool, err := postgres.NewPool(ctx, otherURL)
	if err != nil {
		return
	}
	if err := postgres.ValidateMaintBootstrapRole(ctx, pool); err != nil {
		return
	}
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) != 1 || !strings.Contains(violations[0], "directly to postgres.NewPool") {
			t.Fatalf("expected wrong URL variable violation, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("rejects worker using maintenance or app URL", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "worker-maint-url", `package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func main() {
	if err := cfg.ValidateForRealDeployment(); err != nil {
		return
	}
	pool, err := postgres.NewPool(ctx, cfg.DatabaseMaintURL)
	if err != nil {
		return
	}
	if err := postgres.ValidateWorkerRole(ctx, pool, cfg.AppEnv); err != nil {
		return
	}
}
`)
		writeFixture(t, tmp, "worker-app-url", `package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func main() {
	if err := cfg.ValidateForRealDeployment(); err != nil {
		return
	}
	pool, err := postgres.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return
	}
	if err := postgres.ValidateWorkerRole(ctx, pool, cfg.AppEnv); err != nil {
		return
	}
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) != 2 {
			t.Fatalf("expected 2 DatabaseWorkerURL violations, got err=%v violations=%v", err, violations)
		}
		for _, v := range violations {
			if !strings.Contains(v, "DatabaseWorkerURL") {
				t.Fatalf("expected DatabaseWorkerURL violation, got: %s", v)
			}
		}
	})

	t.Run("rejects missing role validator", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "maint-no-role", `//m12:validate-maintenance privileged bootstrap CLI
package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func main() {
	dbURL, err := requireExplicitMaintDBURL()
	if err != nil {
		return
	}
	_, _ = postgres.NewPool(ctx, dbURL)
}
`)
		writeFixture(t, tmp, "worker-no-role", `package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func main() {
	if err := cfg.ValidateForRealDeployment(); err != nil {
		return
	}
	_, _ = postgres.NewPool(ctx, cfg.DatabaseWorkerURL)
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) != 2 {
			t.Fatalf("expected 2 missing role validator violations, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("rejects pool creation before validation", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "worker-order", `package main
import "github.com/pg-cashflow/pg-go/internal/postgres"
func main() {
	pool, err := postgres.NewPool(ctx, cfg.DatabaseWorkerURL)
	if err != nil {
		return
	}
	if err := cfg.ValidateForRealDeployment(); err != nil {
		return
	}
	if err := postgres.ValidateWorkerRole(ctx, pool, cfg.AppEnv); err != nil {
		return
	}
}
`)
		violations, err := checkCmdDirectory(tmp)
		if err != nil || len(violations) != 1 || !strings.Contains(violations[0], "before postgres.NewPool") {
			t.Fatalf("expected validation-before-pool violation, got err=%v violations=%v", err, violations)
		}
	})

	t.Run("rejects conflicting classifications", func(t *testing.T) {
		tmp := t.TempDir()
		writeFixture(t, tmp, "conflict-maint-exempt", `//m12:validate-maintenance privileged CLI
//m12:validate-exempt should not coexist
package main
func main() {}
`)
		writeFixture(t, tmp, "conflict-worker-maint", `//m12:validate-maintenance privileged CLI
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
