package postgres

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"time"
)

func TestClusterConfigFromEnv_PropagatesSessionTimeouts(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/pg_test?sslmode=disable")
	t.Setenv("DATABASE_STATEMENT_TIMEOUT", "12s")
	t.Setenv("DATABASE_IDLE_IN_TRANSACTION_TIMEOUT", "25s")
	t.Setenv("DATABASE_LOCK_TIMEOUT", "4s")

	cfg, err := clusterConfigFromEnv("")
	if err != nil {
		t.Fatalf("clusterConfigFromEnv returned error: %v", err)
	}
	if cfg.StatementTimeout != 12*time.Second {
		t.Fatalf("StatementTimeout = %v, want 12s", cfg.StatementTimeout)
	}
	if cfg.IdleInTransactionTimeout != 25*time.Second {
		t.Fatalf("IdleInTransactionTimeout = %v, want 25s", cfg.IdleInTransactionTimeout)
	}
	if cfg.LockTimeout != 4*time.Second {
		t.Fatalf("LockTimeout = %v, want 4s", cfg.LockTimeout)
	}

	// Verify explicit primaryURL argument takes precedence over DATABASE_URL (including when unset).
	explicitURL := "postgres://user:pass@localhost:5432/pg_explicit?sslmode=disable"
	t.Setenv("DATABASE_URL", "")
	cfgExplicit, err := clusterConfigFromEnv(explicitURL)
	if err != nil {
		t.Fatalf("clusterConfigFromEnv(explicitURL) failed when DATABASE_URL unset: %v", err)
	}
	if cfgExplicit.PrimaryURL != explicitURL {
		t.Fatalf("PrimaryURL = %q, want %q", cfgExplicit.PrimaryURL, explicitURL)
	}
}

func TestValidateSingleStatementNoTxMigration(t *testing.T) {
	if err := validateSingleStatementNoTxMigration("191_idx.sql", "-- migrate:no-transaction\nCREATE INDEX CONCURRENTLY idx_a ON t(a);\n"); err != nil {
		t.Fatalf("expected single statement to pass, got %v", err)
	}
	if err := validateSingleStatementNoTxMigration("192_bad.sql", "-- migrate:no-transaction\nCREATE INDEX CONCURRENTLY idx_a ON t(a);\nCREATE INDEX CONCURRENTLY idx_b ON t(b);\n"); err == nil {
		t.Fatal("expected multi-statement no-transaction migration to be rejected")
	}
}

func TestIsNoTransactionMigration(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want bool
	}{
		{
			name: "directive on first line",
			sql:  "-- migrate:no-transaction\nCREATE INDEX CONCURRENTLY idx_foo ON bar(id);",
			want: true,
		},
		{
			name: "directive after leading comment and blank line",
			sql:  "-- Migration 191\n\n--   MIGRATE:NO-TRANSACTION  \nCREATE INDEX CONCURRENTLY idx_foo ON bar(id);",
			want: true,
		},
		{
			name: "regular transactional migration",
			sql:  "-- Migration 192\nALTER TABLE foo ADD COLUMN bar TEXT;",
			want: false,
		},
		{
			name: "directive after SQL statement is ignored",
			sql:  "ALTER TABLE foo ADD COLUMN bar TEXT;\n-- migrate:no-transaction\n",
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isNoTransactionMigration(tc.sql); got != tc.want {
				t.Fatalf("isNoTransactionMigration(%q) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestBatchB_CriticalReposCheckRowsErr(t *testing.T) {
	targets := []string{
		"payout_repo.go",
		"settlement_repo.go",
		"settlement_balancer_repo.go",
		"attendance_repo.go",
		"gamification_repo.go",
		"search_repo.go",
	}

	fset := token.NewFileSet()
	for _, filename := range targets {
		f, err := parser.ParseFile(fset, filename, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", filename, err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			// In search_repo.go, rows are iterated centrally in SearchLexical and searchDocumentsLexical.
			if filename == "search_repo.go" && fn.Name.Name != "SearchLexical" && fn.Name.Name != "searchDocumentsLexical" {
				continue
			}

			var nextIdents []string
			hasErrCheck := map[string]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				id, ok := sel.X.(*ast.Ident)
				if !ok {
					return true
				}
				if sel.Sel.Name == "Next" && strings.Contains(strings.ToLower(id.Name), "row") {
					nextIdents = append(nextIdents, id.Name)
				}
				if sel.Sel.Name == "Err" {
					hasErrCheck[id.Name] = true
				}
				return true
			})

			if filename == "search_repo.go" && (fn.Name.Name == "SearchLexical" || fn.Name.Name == "searchDocumentsLexical") {
				if !hasErrCheck["rows"] {
					t.Errorf("%s:%s iterates rows without checking rows.Err()", filename, fn.Name.Name)
				}
				continue
			}
			for _, ident := range nextIdents {
				if !hasErrCheck[ident] {
					t.Errorf("%s:%s calls %s.Next() without checking %s.Err()", filename, fn.Name.Name, ident, ident)
				}
			}
		}
	}
}
