package postgres

import (
	"strings"
	"testing"
)

func TestPre201BootstrapSQL_Contract(t *testing.T) {
	required := []string{
		"CREATE ROLE %I WITH NOLOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS",
		"('pgapp_app',    'pgapp_app_login')",
		"('pgapp_worker', 'pgapp_worker_login')",
		"('pgapp_maint',  'pgapp_maint_login')",
		"('pgapp_app',    'pgapp_worker')",
		"('pgapp_app',    'pgapp_maint')",
		"GRANT %I TO %I WITH INHERIT FALSE, SET TRUE",
		"m.inherit_option = FALSE",
		"m.set_option = TRUE",
		"m.admin_option = FALSE",
		"has % grant row(s) (expected exactly 1)",
		"r.rolname IN ('pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login')",
		"REVOKE ALL ON TABLE public.schema_bootstrap_markers FROM PUBLIC;",
		"REVOKE ALL ON TABLE public.schema_bootstrap_markers FROM pgapp_app, pgapp_worker, pgapp_maint;",
		"ALTER ROLE pgapp_app    NOLOGIN;",
		"ALTER ROLE pgapp_worker NOLOGIN;",
		"ALTER ROLE pgapp_maint  NOLOGIN;",
	}
	for _, needle := range required {
		if !strings.Contains(pre201BootstrapSQL, needle) {
			t.Errorf("pre201BootstrapSQL missing required contract fragment: %q", needle)
		}
	}
	forbidden := []string{
		"PASSWORD",
		"ALTER ROLE pgapp_app_login",
		"ALTER ROLE pgapp_worker_login",
		"ALTER ROLE pgapp_maint_login",
		"WITH LOGIN",
	}
	for _, bad := range forbidden {
		if strings.Contains(pre201BootstrapSQL, bad) {
			t.Errorf("pre201BootstrapSQL must not contain %q", bad)
		}
	}
}

func TestMigrateOptions_DefaultIsSafe(t *testing.T) {
	var opts MigrateOptions
	if opts.BootstrapNoLoginPrivilegeRoles {
		t.Fatal("zero-value MigrateOptions must default BootstrapNoLoginPrivilegeRoles to false")
	}
}
