package postgres

import (
	"strings"
	"testing"
)

func TestValidateRolesConfig_Production(t *testing.T) {
	validMaint := RoleInfo{
		RoleName:           DBRoleMaintLogin,
		SessionUser:        DBRoleMaintLogin,
		CanLogin:           true,
		RoleInherit:        false,
		IsSuperuser:        false,
		BypassRLS:          false,
		IsTableOwner:       false,
		HasOwnRoleSet:      true,
		HasAppRoleSet:      true,
		HasAppRoleMember:   true,
		Hop2WorkerAppValid: true,
		Hop2MaintAppValid:  true,
	}
	validApp := RoleInfo{
		RoleName:           DBRoleAppLogin,
		SessionUser:        DBRoleAppLogin,
		CanLogin:           true,
		RoleInherit:        false,
		IsSuperuser:        false,
		BypassRLS:          false,
		IsTableOwner:       false,
		HasOwnRoleSet:      true,
		HasAppRoleSet:      true,
		HasAppRoleMember:   true,
		Hop2WorkerAppValid: true,
		Hop2MaintAppValid:  true,
	}
	maintURL := "postgres://pgapp_maint_login:secret@localhost:5432/pgapp"
	appURL := "postgres://pgapp_app_login:secret@localhost:5432/pgapp"

	t.Run("valid configuration passes in production", func(t *testing.T) {
		err := ValidateRolesConfig(validMaint, validApp, maintURL, appURL, "production")
		if err != nil {
			t.Fatalf("expected valid config to pass, got: %v", err)
		}
	})

	t.Run("fails when URLs are identical", func(t *testing.T) {
		err := ValidateRolesConfig(validMaint, validApp, maintURL, maintURL, "production")
		if err == nil || !strings.Contains(err.Error(), "must differ in production") {
			t.Fatalf("expected URL difference error, got: %v", err)
		}
	})

	t.Run("fails when maintPool uses legacy direct pgapp_maint role", func(t *testing.T) {
		badMaint := validMaint
		badMaint.RoleName = "pgapp_maint"
		badMaint.SessionUser = "pgapp_maint"
		err := ValidateRolesConfig(badMaint, validApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "pgapp_maint_login") {
			t.Fatalf("expected maint login identity error, got: %v", err)
		}
	})

	t.Run("fails when maintPool is not pgapp_maint_login", func(t *testing.T) {
		badMaint := validMaint
		badMaint.RoleName = "postgres"
		badMaint.SessionUser = "postgres"
		err := ValidateRolesConfig(badMaint, validApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "pgapp_maint_login") {
			t.Fatalf("expected maint role error, got: %v", err)
		}
	})

	t.Run("fails when maintPool hop-2 pgapp_maint->pgapp_app is invalid", func(t *testing.T) {
		badMaint := validMaint
		badMaint.Hop2MaintAppValid = false
		err := ValidateRolesConfig(badMaint, validApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "pgapp_maint -> pgapp_app invalid") {
			t.Fatalf("expected hop-2 maint error, got: %v", err)
		}
	})

	t.Run("fails when maintPool sees invalid hop-2 pgapp_worker->pgapp_app", func(t *testing.T) {
		badMaint := validMaint
		badMaint.Hop2WorkerAppValid = false
		err := ValidateRolesConfig(badMaint, validApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "hop-2 membership graph") {
			t.Fatalf("expected hop-2 graph error, got: %v", err)
		}
	})

	t.Run("fails when maintPool has passive paired-role inheritance", func(t *testing.T) {
		badMaint := validMaint
		badMaint.HasOwnRoleInherit = true
		err := ValidateRolesConfig(badMaint, validApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "inherit_option must be false") {
			t.Fatalf("expected inherit_option error, got: %v", err)
		}
	})

	t.Run("fails when maintPool has passive pgapp_app USAGE inheritance", func(t *testing.T) {
		badMaint := validMaint
		badMaint.HasAppRoleUsage = true
		err := ValidateRolesConfig(badMaint, validApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "USAGE must be false") {
			t.Fatalf("expected USAGE error, got: %v", err)
		}
	})

	t.Run("fails when maintPool has INHERIT", func(t *testing.T) {
		badMaint := validMaint
		badMaint.RoleInherit = true
		err := ValidateRolesConfig(badMaint, validApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "NOINHERIT") {
			t.Fatalf("expected NOINHERIT error, got: %v", err)
		}
	})

	t.Run("fails when maintPool has ADMIN OPTION", func(t *testing.T) {
		badMaint := validMaint
		badMaint.HasAdminOption = true
		err := ValidateRolesConfig(badMaint, validApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "ADMIN OPTION") {
			t.Fatalf("expected ADMIN OPTION error, got: %v", err)
		}
	})

	t.Run("fails when maintPool has unexpected membership", func(t *testing.T) {
		badMaint := validMaint
		badMaint.HasUnexpectedMember = true
		err := ValidateRolesConfig(badMaint, validApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "unexpected role membership") {
			t.Fatalf("expected unexpected membership error, got: %v", err)
		}
	})

	t.Run("fails when maintPool lacks pgapp_app membership", func(t *testing.T) {
		badMaint := validMaint
		badMaint.HasAppRoleMember = false
		badMaint.HasAppRoleSet = false
		err := ValidateRolesConfig(badMaint, validApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "pgapp_app") {
			t.Fatalf("expected maint membership error, got: %v", err)
		}
	})

	t.Run("fails when maintPool is superuser", func(t *testing.T) {
		badMaint := validMaint
		badMaint.IsSuperuser = true
		err := ValidateRolesConfig(badMaint, validApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "superuser") {
			t.Fatalf("expected superuser error, got: %v", err)
		}
	})

	t.Run("fails when maintPool has bypassrls", func(t *testing.T) {
		badMaint := validMaint
		badMaint.BypassRLS = true
		err := ValidateRolesConfig(badMaint, validApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "BYPASSRLS") {
			t.Fatalf("expected bypassrls error, got: %v", err)
		}
	})

	t.Run("fails when maintPool is table owner", func(t *testing.T) {
		badMaint := validMaint
		badMaint.IsTableOwner = true
		err := ValidateRolesConfig(badMaint, validApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "table owner") {
			t.Fatalf("expected table owner error, got: %v", err)
		}
	})

	t.Run("fails when appPool uses legacy direct pgapp_app role", func(t *testing.T) {
		badApp := validApp
		badApp.RoleName = "pgapp_app"
		badApp.SessionUser = "pgapp_app"
		err := ValidateRolesConfig(validMaint, badApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "pgapp_app_login") {
			t.Fatalf("expected app login identity error, got: %v", err)
		}
	})

	t.Run("fails when appPool is not pgapp_app_login", func(t *testing.T) {
		badApp := validApp
		badApp.RoleName = "pgapp_maint_login"
		badApp.SessionUser = "pgapp_maint_login"
		err := ValidateRolesConfig(validMaint, badApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "pgapp_app_login") {
			t.Fatalf("expected app role error, got: %v", err)
		}
	})

	t.Run("fails when appPool lacks pgapp_app membership", func(t *testing.T) {
		badApp := validApp
		badApp.HasAppRoleMember = false
		badApp.HasAppRoleSet = false
		err := ValidateRolesConfig(validMaint, badApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "pgapp_app") {
			t.Fatalf("expected membership error, got: %v", err)
		}
	})

	t.Run("fails when appPool is superuser", func(t *testing.T) {
		badApp := validApp
		badApp.IsSuperuser = true
		err := ValidateRolesConfig(validMaint, badApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "superuser") {
			t.Fatalf("expected superuser error, got: %v", err)
		}
	})

	t.Run("fails when appPool has bypassrls", func(t *testing.T) {
		badApp := validApp
		badApp.BypassRLS = true
		err := ValidateRolesConfig(validMaint, badApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "BYPASSRLS") {
			t.Fatalf("expected bypassrls error, got: %v", err)
		}
	})

	t.Run("fails when appPool is table owner", func(t *testing.T) {
		badApp := validApp
		badApp.IsTableOwner = true
		err := ValidateRolesConfig(validMaint, badApp, maintURL, appURL, "production")
		if err == nil || !strings.Contains(err.Error(), "table owner") {
			t.Fatalf("expected table owner error, got: %v", err)
		}
	})
}

func TestValidateRolesConfig_Staging(t *testing.T) {
	validMaint := RoleInfo{
		RoleName:           DBRoleMaintLogin,
		SessionUser:        DBRoleMaintLogin,
		CanLogin:           true,
		HasOwnRoleSet:      true,
		HasAppRoleSet:      true,
		HasAppRoleMember:   true,
		Hop2WorkerAppValid: true,
		Hop2MaintAppValid:  true,
	}
	validApp := RoleInfo{
		RoleName:           DBRoleAppLogin,
		SessionUser:        DBRoleAppLogin,
		CanLogin:           true,
		HasOwnRoleSet:      true,
		HasAppRoleSet:      true,
		HasAppRoleMember:   true,
		Hop2WorkerAppValid: true,
		Hop2MaintAppValid:  true,
	}
	maintURL := "postgres://pgapp_maint_login:secret@localhost:5432/pgapp_staging"
	appURL := "postgres://pgapp_app_login:secret@localhost:5432/pgapp_staging"

	t.Run("valid staging config passes", func(t *testing.T) {
		if err := ValidateRolesConfig(validMaint, validApp, maintURL, appURL, "staging"); err != nil {
			t.Fatalf("expected valid staging config to pass, got: %v", err)
		}
	})

	t.Run("fails when URLs match in staging", func(t *testing.T) {
		err := ValidateRolesConfig(validMaint, validApp, appURL, appURL, "staging")
		if err == nil || !strings.Contains(err.Error(), "must differ in staging") {
			t.Fatalf("expected staging URL mismatch error, got: %v", err)
		}
	})

	t.Run("fails when maintPool is wrong role in staging", func(t *testing.T) {
		badMaint := validMaint
		badMaint.RoleName = "postgres"
		badMaint.SessionUser = "postgres"
		err := ValidateRolesConfig(badMaint, validApp, maintURL, appURL, "staging")
		if err == nil || !strings.Contains(err.Error(), "pgapp_maint_login") {
			t.Fatalf("expected staging maintPool role error, got: %v", err)
		}
	})

	t.Run("fails when appPool is wrong role in staging", func(t *testing.T) {
		badApp := validApp
		badApp.RoleName = "pgapp_maint_login"
		badApp.SessionUser = "pgapp_maint_login"
		err := ValidateRolesConfig(validMaint, badApp, maintURL, appURL, "staging")
		if err == nil || !strings.Contains(err.Error(), "pgapp_app_login") {
			t.Fatalf("expected staging appPool role error, got: %v", err)
		}
	})

	t.Run("fails when appPool has BYPASSRLS in staging", func(t *testing.T) {
		badApp := validApp
		badApp.BypassRLS = true
		err := ValidateRolesConfig(validMaint, badApp, maintURL, appURL, "staging")
		if err == nil || !strings.Contains(err.Error(), "BYPASSRLS") {
			t.Fatalf("expected BYPASSRLS error, got: %v", err)
		}
	})
}

func TestValidateRolesConfig_Development(t *testing.T) {
	devMaint := RoleInfo{RoleName: "postgres", IsSuperuser: true}
	devApp := RoleInfo{RoleName: "postgres", IsSuperuser: true}
	url := "postgres://postgres:secret@localhost:5432/pgapp"

	t.Run("shared superuser pool allowed in development", func(t *testing.T) {
		err := ValidateRolesConfig(devMaint, devApp, url, url, "development")
		if err != nil {
			t.Fatalf("expected dev config to pass, got: %v", err)
		}
	})

	t.Run("maintPool connected as pgapp_app rejected in development", func(t *testing.T) {
		badMaint := RoleInfo{RoleName: "pgapp_app"}
		err := ValidateRolesConfig(badMaint, devApp, url, url, "development")
		if err == nil || !strings.Contains(err.Error(), "restricted app role") {
			t.Fatalf("expected maint pgapp_app rejection, got: %v", err)
		}
	})
}

func TestValidateWorkerRoleConfig(t *testing.T) {
	validWorker := RoleInfo{
		RoleName:           DBRoleWorkerLogin,
		SessionUser:        DBRoleWorkerLogin,
		CanLogin:           true,
		HasOwnRoleSet:      true,
		HasAppRoleSet:      true,
		HasAppRoleMember:   true,
		Hop2WorkerAppValid: true,
		Hop2MaintAppValid:  true,
	}

	tests := []struct {
		name       string
		info       RoleInfo
		appEnv     string
		wantErr    bool
		wantErrSub string
	}{
		{
			name:    "valid pgapp_worker_login in production passes",
			info:    validWorker,
			appEnv:  "production",
			wantErr: false,
		},
		{
			name:    "valid pgapp_worker_login in staging passes",
			info:    validWorker,
			appEnv:  "staging",
			wantErr: false,
		},
		{
			name: "rejects legacy direct pgapp_worker in production",
			info: RoleInfo{
				RoleName:    "pgapp_worker",
				SessionUser: "pgapp_worker",
			},
			appEnv:     "production",
			wantErr:    true,
			wantErrSub: "pgapp_worker_login",
		},
		{
			name: "rejects wrong role name in production",
			info: RoleInfo{
				RoleName:    "postgres",
				SessionUser: "postgres",
			},
			appEnv:     "production",
			wantErr:    true,
			wantErrSub: "pgapp_worker_login",
		},
		{
			name: "rejects pgapp_maint_login as worker in production",
			info: RoleInfo{
				RoleName:    DBRoleMaintLogin,
				SessionUser: DBRoleMaintLogin,
			},
			appEnv:     "production",
			wantErr:    true,
			wantErrSub: "pgapp_worker_login",
		},
		{
			name: "rejects INHERIT worker in production",
			info: func() RoleInfo {
				w := validWorker
				w.RoleInherit = true
				return w
			}(),
			appEnv:     "production",
			wantErr:    true,
			wantErrSub: "NOINHERIT",
		},
		{
			name: "rejects superuser in production",
			info: func() RoleInfo {
				w := validWorker
				w.IsSuperuser = true
				return w
			}(),
			appEnv:     "production",
			wantErr:    true,
			wantErrSub: "superuser",
		},
		{
			name: "rejects BYPASSRLS in production",
			info: func() RoleInfo {
				w := validWorker
				w.BypassRLS = true
				return w
			}(),
			appEnv:     "production",
			wantErr:    true,
			wantErrSub: "BYPASSRLS",
		},
		{
			name: "rejects invalid hop-2 pgapp_worker->pgapp_app in production",
			info: func() RoleInfo {
				w := validWorker
				w.Hop2WorkerAppValid = false
				return w
			}(),
			appEnv:     "production",
			wantErr:    true,
			wantErrSub: "pgapp_worker -> pgapp_app invalid",
		},
		{
			name: "rejects invalid hop-2 pgapp_maint->pgapp_app in production",
			info: func() RoleInfo {
				w := validWorker
				w.Hop2MaintAppValid = false
				return w
			}(),
			appEnv:     "production",
			wantErr:    true,
			wantErrSub: "hop-2 membership graph",
		},
		{
			name: "rejects table owner in production",
			info: func() RoleInfo {
				w := validWorker
				w.IsTableOwner = true
				return w
			}(),
			appEnv:     "production",
			wantErr:    true,
			wantErrSub: "table owner",
		},
		{
			name: "rejects pgapp_app in non-production",
			info: RoleInfo{
				RoleName: "pgapp_app",
			},
			appEnv:     "development",
			wantErr:    true,
			wantErrSub: "restricted app role",
		},
		{
			name: "allows postgres/pgapp_maint in development",
			info: RoleInfo{
				RoleName:    "postgres",
				IsSuperuser: true,
			},
			appEnv:  "development",
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateWorkerRoleConfig(tt.info, tt.appEnv)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if !strings.Contains(err.Error(), tt.wantErrSub) {
					t.Fatalf("expected error containing %q, got: %v", tt.wantErrSub, err)
				}
			} else if err != nil {
				t.Fatalf("expected nil error, got: %v", err)
			}
		})
	}
}

func TestValidateMaintBootstrapRoleInfo(t *testing.T) {
	valid := RoleInfo{
		RoleName:           DBRoleMaintLogin,
		SessionUser:        DBRoleMaintLogin,
		CanLogin:           true,
		RoleInherit:        false,
		IsSuperuser:        false,
		BypassRLS:          false,
		IsTableOwner:       false,
		HasOwnRoleSet:      true,
		HasAppRoleSet:      true,
		HasAppRoleMember:   true,
		Hop2WorkerAppValid: true,
		Hop2MaintAppValid:  true,
	}

	if err := ValidateMaintBootstrapRoleInfo(valid, false); err != nil {
		t.Fatalf("expected valid pgapp_maint_login role to pass, got: %v", err)
	}

	with := func(fn func(*RoleInfo)) RoleInfo {
		c := valid
		fn(&c)
		return c
	}

	cases := []struct {
		name      string
		info      RoleInfo
		unauthMem bool
		wantSub   string
	}{
		{
			name:    "rejects legacy direct pgapp_maint login (no fallback)",
			info:    with(func(r *RoleInfo) { r.RoleName = "pgapp_maint"; r.SessionUser = "pgapp_maint" }),
			wantSub: "pgapp_maint_login",
		},
		{
			name:    "rejects mismatched session_user",
			info:    with(func(r *RoleInfo) { r.SessionUser = "neondb_owner" }),
			wantSub: "session_user",
		},
		{
			name:    "rejects mismatched startup current_user (SET ROLE already active)",
			info:    with(func(r *RoleInfo) { r.RoleName = "pgapp_maint" }),
			wantSub: "startup current_user",
		},
		{
			name:    "rejects neondb_owner",
			info:    RoleInfo{RoleName: "neondb_owner", SessionUser: "neondb_owner", BypassRLS: true},
			wantSub: "session_user",
		},
		{
			name:    "rejects pgapp_app_login",
			info:    with(func(r *RoleInfo) { r.RoleName = DBRoleAppLogin; r.SessionUser = DBRoleAppLogin }),
			wantSub: "session_user",
		},
		{
			name:    "rejects wrapper with CanLogin=false",
			info:    with(func(r *RoleInfo) { r.CanLogin = false }),
			wantSub: "LOGIN attribute",
		},
		{
			name:    "rejects wrapper with RoleInherit=true",
			info:    with(func(r *RoleInfo) { r.RoleInherit = true }),
			wantSub: "NOINHERIT",
		},
		{
			name:    "rejects superuser",
			info:    with(func(r *RoleInfo) { r.IsSuperuser = true }),
			wantSub: "superuser",
		},
		{
			name:    "rejects bypassrls",
			info:    with(func(r *RoleInfo) { r.BypassRLS = true }),
			wantSub: "BYPASSRLS",
		},
		{
			name:    "rejects table owner",
			info:    with(func(r *RoleInfo) { r.IsTableOwner = true }),
			wantSub: "own tables",
		},
		{
			name:    "rejects missing SET membership in pgapp_maint",
			info:    with(func(r *RoleInfo) { r.HasOwnRoleSet = false }),
			wantSub: "SET membership",
		},
		{
			name:    "rejects passive inherit_option on paired role",
			info:    with(func(r *RoleInfo) { r.HasOwnRoleInherit = true }),
			wantSub: "inherit_option must be false",
		},
		{
			name:    "rejects passive USAGE on pgapp_app",
			info:    with(func(r *RoleInfo) { r.HasAppRoleUsage = true }),
			wantSub: "USAGE must be false",
		},
		{
			name:    "rejects ADMIN OPTION on wrapper membership",
			info:    with(func(r *RoleInfo) { r.HasAdminOption = true }),
			wantSub: "ADMIN OPTION",
		},
		{
			name:    "rejects unexpected role membership",
			info:    with(func(r *RoleInfo) { r.HasUnexpectedMember = true }),
			wantSub: "unexpected role membership",
		},
		{
			name:    "rejects invalid hop-2 pgapp_maint->pgapp_app",
			info:    with(func(r *RoleInfo) { r.Hop2MaintAppValid = false }),
			wantSub: "pgapp_maint -> pgapp_app invalid",
		},
		{
			name:    "rejects invalid hop-2 pgapp_worker->pgapp_app",
			info:    with(func(r *RoleInfo) { r.Hop2WorkerAppValid = false }),
			wantSub: "pgapp_worker -> pgapp_app invalid",
		},
		{
			name:      "rejects unauthorized SET ROLE membership",
			info:      valid,
			unauthMem: true,
			wantSub:   "SET ROLE membership",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateMaintBootstrapRoleInfo(tc.info, tc.unauthMem)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantSub, err)
			}
		})
	}
}
