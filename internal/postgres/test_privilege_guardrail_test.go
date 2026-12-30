package postgres

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// broadRuntimeRoleGrantRe matches any SQL GRANT statement targeting ALL TABLES
// where the recipient list includes any pgapp_* runtime role, regardless of
// casing, whitespace, newlines, schema name, or multiple target roles.
var broadRuntimeRoleGrantRe = regexp.MustCompile(`(?is)\bGRANT\b[^;]*?\bON\s+ALL\s+TABLES\b[^;]*?\bTO\b[^;]*?\bpgapp_[a-z0-9_]+\b`)

func findBroadRuntimeRoleGrants(src string) []string {
	return broadRuntimeRoleGrantRe.FindAllString(src, -1)
}

func TestBroadRuntimeRoleGrantDetector(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want bool
	}{
		{
			name: "single line GRANT ALL",
			sql:  `GRANT ALL ON ALL TABLES IN SCHEMA public TO pgapp_app;`,
			want: true,
		},
		{
			name: "lowercase and extra whitespace",
			sql:  "grant\t select,  insert \n\t on   all   tables   in  schema  public \n  to  pgapp_maint;",
			want: true,
		},
		{
			name: "multiline with multiple target roles",
			sql: `GRANT SELECT, INSERT, UPDATE, DELETE
				ON ALL TABLES IN SCHEMA public
				TO other_role, pgapp_worker;`,
			want: true,
		},
		{
			name: "multiple pgapp roles with custom schema",
			sql:  `GRANT UPDATE ON ALL TABLES IN SCHEMA billing TO pgapp_app, pgapp_maint;`,
			want: true,
		},
		{
			name: "without trailing semicolon",
			sql:  `GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA public TO pgapp_auth_writer`,
			want: true,
		},
		{
			name: "separate GRANT statements do not cross semicolon boundary",
			sql:  `GRANT ALL ON ALL TABLES IN SCHEMA public TO admin_role; GRANT USAGE ON SCHEMA public TO pgapp_app;`,
			want: false,
		},
		{
			name: "role membership grant allowed",
			sql:  `EXECUTE format('GRANT pgapp_app TO %I', CURRENT_USER);`,
			want: false,
		},
		{
			name: "schema usage grant allowed",
			sql:  `GRANT USAGE ON SCHEMA public TO pgapp_app;`,
			want: false,
		},
		{
			name: "single table grant allowed",
			sql:  `GRANT SELECT, INSERT ON public.outbox_events TO pgapp_app;`,
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matches := findBroadRuntimeRoleGrants(tc.sql)
			got := len(matches) > 0
			if got != tc.want {
				t.Fatalf("findBroadRuntimeRoleGrants(%q) matched=%v (%v), want %v", tc.sql, got, matches, tc.want)
			}
		})
	}
}

func TestNoBroadRuntimeRoleGrantsInTests(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	var violations []string
	err = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), "_test.go") || d.Name() == "test_privilege_guardrail_test.go" {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		matches := findBroadRuntimeRoleGrants(string(data))
		if len(matches) > 0 {
			rel, _ := filepath.Rel(repoRoot, path)
			for _, m := range matches {
				compact := strings.Join(strings.Fields(m), " ")
				violations = append(violations, rel+": "+compact)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
	if len(violations) > 0 {
		t.Fatalf("found forbidden broad ON ALL TABLES grant(s) to pgapp_* role(s) in test files:\n  %s", strings.Join(violations, "\n  "))
	}
}
