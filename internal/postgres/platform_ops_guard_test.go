package postgres

import (
	"context"
	"strings"
	"testing"
)

func validPlatformOpsRoleInfo() PlatformOpsRoleInfo {
	return PlatformOpsRoleInfo{
		SessionUser:          "pgapp_platform_ops_login",
		CurrentUser:          "pgapp_platform_ops_login",
		RoleInherit:          false,
		IsSuperuser:          false,
		BypassRLS:            false,
		IsTableOwner:         false,
		HasPlatformOpsSet:    true,
		HasAppRoleMembership: false,
	}
}

func TestValidatePlatformOpsRoleInfo(t *testing.T) {
	for _, env := range []string{"staging", "production"} {
		t.Run(env+" valid identity passes", func(t *testing.T) {
			if err := ValidatePlatformOpsRoleInfo(validPlatformOpsRoleInfo(), env); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})

		t.Run(env+" wrong session_user fails", func(t *testing.T) {
			info := validPlatformOpsRoleInfo()
			info.SessionUser = "pgapp_app"
			if err := ValidatePlatformOpsRoleInfo(info, env); err == nil || !strings.Contains(err.Error(), "session_user") {
				t.Fatalf("expected session_user error, got %v", err)
			}
		})

		t.Run(env+" wrong current_user fails", func(t *testing.T) {
			info := validPlatformOpsRoleInfo()
			info.CurrentUser = "pgapp_platform_ops"
			if err := ValidatePlatformOpsRoleInfo(info, env); err == nil || !strings.Contains(err.Error(), "current_user") {
				t.Fatalf("expected current_user error, got %v", err)
			}
		})

		t.Run(env+" inherit enabled fails", func(t *testing.T) {
			info := validPlatformOpsRoleInfo()
			info.RoleInherit = true
			if err := ValidatePlatformOpsRoleInfo(info, env); err == nil || !strings.Contains(err.Error(), "NOINHERIT") {
				t.Fatalf("expected NOINHERIT error, got %v", err)
			}
		})

		t.Run(env+" superuser fails", func(t *testing.T) {
			info := validPlatformOpsRoleInfo()
			info.IsSuperuser = true
			if err := ValidatePlatformOpsRoleInfo(info, env); err == nil || !strings.Contains(err.Error(), "superuser") {
				t.Fatalf("expected superuser error, got %v", err)
			}
		})

		t.Run(env+" bypassrls fails", func(t *testing.T) {
			info := validPlatformOpsRoleInfo()
			info.BypassRLS = true
			if err := ValidatePlatformOpsRoleInfo(info, env); err == nil || !strings.Contains(err.Error(), "BYPASSRLS") {
				t.Fatalf("expected BYPASSRLS error, got %v", err)
			}
		})

		t.Run(env+" table owner fails", func(t *testing.T) {
			info := validPlatformOpsRoleInfo()
			info.IsTableOwner = true
			if err := ValidatePlatformOpsRoleInfo(info, env); err == nil || !strings.Contains(err.Error(), "own tables") {
				t.Fatalf("expected table owner error, got %v", err)
			}
		})

		t.Run(env+" missing SET membership fails", func(t *testing.T) {
			info := validPlatformOpsRoleInfo()
			info.HasPlatformOpsSet = false
			if err := ValidatePlatformOpsRoleInfo(info, env); err == nil || !strings.Contains(err.Error(), "SET membership") {
				t.Fatalf("expected SET membership error, got %v", err)
			}
		})

		t.Run(env+" accidental pgapp_app membership fails", func(t *testing.T) {
			info := validPlatformOpsRoleInfo()
			info.HasAppRoleMembership = true
			if err := ValidatePlatformOpsRoleInfo(info, env); err == nil || !strings.Contains(err.Error(), "pgapp_app") {
				t.Fatalf("expected pgapp_app membership error, got %v", err)
			}
		})
	}

	t.Run("nil pool in staging fails closed", func(t *testing.T) {
		if err := ValidatePlatformOpsRole(context.Background(), nil, "staging"); err == nil {
			t.Fatal("expected error for nil pool in staging")
		}
	})

	t.Run("development allows relaxed fallback", func(t *testing.T) {
		if err := ValidatePlatformOpsRole(context.Background(), nil, "development"); err != nil {
			t.Fatalf("expected nil in development, got %v", err)
		}
	})
}
