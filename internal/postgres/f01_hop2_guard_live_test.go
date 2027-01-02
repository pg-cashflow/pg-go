package postgres

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func scanRoleInfoRow(ctx context.Context, tx pgx.Tx) (RoleInfo, error) {
	var info RoleInfo
	err := tx.QueryRow(ctx, roleInfoQuerySQL).Scan(
		&info.RoleName,
		&info.SessionUser,
		&info.CanLogin,
		&info.RoleInherit,
		&info.IsSuperuser,
		&info.BypassRLS,
		&info.IsTableOwner,
		&info.HasOwnRoleSet,
		&info.HasOwnRoleInherit,
		&info.HasAppRoleSet,
		&info.HasAppRoleUsage,
		&info.HasAppRoleMember,
		&info.HasAdminOption,
		&info.HasUnexpectedMember,
		&info.Hop2WorkerAppValid,
		&info.Hop2MaintAppValid,
	)
	return info, err
}

func TestF01_Hop2MembershipDrift_LivePG(t *testing.T) {
	if os.Getenv("REQUIRE_DB") != "1" {
		t.Skip("REQUIRE_DB!=1; skipping live F-01 hop-2 guard regression test")
	}
	dbURL := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if dbURL == "" {
		t.Fatal("TEST_DATABASE_URL is required when REQUIRE_DB=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect test pool: %v", err)
	}
	defer pool.Close()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Verify healthy graph first.
	healthy, err := scanRoleInfoRow(ctx, tx)
	if err != nil {
		t.Fatalf("healthy scanRoleInfoRow: %v", err)
	}
	if !healthy.Hop2WorkerAppValid || !healthy.Hop2MaintAppValid {
		t.Fatalf("expected healthy hop-2 graph on baseline test DB, got worker=%v maint=%v",
			healthy.Hop2WorkerAppValid, healthy.Hop2MaintAppValid)
	}

	// Test all 4 drift modes independently on BOTH hop-2 edges inside savepoints.
	for _, member := range []string{"pgapp_worker", "pgapp_maint"} {
		cases := []struct {
			name string
			sql  string
		}{
			{
				name: member + "_inherit_option_true",
				sql:  "GRANT pgapp_app TO " + member + " WITH INHERIT TRUE, SET TRUE, ADMIN FALSE",
			},
			{
				name: member + "_set_option_false",
				sql:  "GRANT pgapp_app TO " + member + " WITH INHERIT FALSE, SET FALSE, ADMIN FALSE",
			},
			{
				name: member + "_admin_option_true",
				sql:  "GRANT pgapp_app TO " + member + " WITH INHERIT FALSE, SET TRUE, ADMIN TRUE",
			},
			{
				name: member + "_revoked_missing_edge",
				sql:  "REVOKE pgapp_app FROM " + member,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := tx.Exec(ctx, "SAVEPOINT sp_f01"); err != nil {
					t.Fatalf("savepoint: %v", err)
				}
				if _, err := tx.Exec(ctx, tc.sql); err != nil {
					_, _ = tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_f01")
					t.Fatalf("inject drift %q: %v", tc.sql, err)
				}
				got, err := scanRoleInfoRow(ctx, tx)
				_, _ = tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_f01")
				if err != nil {
					t.Fatalf("scanRoleInfoRow under drift: %v", err)
				}
				if member == "pgapp_worker" {
					if got.Hop2WorkerAppValid {
						t.Fatalf("expected Hop2WorkerAppValid=false for %s", tc.name)
					}
					if !got.Hop2MaintAppValid {
						t.Fatalf("expected Hop2MaintAppValid=true when only pgapp_worker drifted")
					}
					// Verify ValidateWorkerRoleConfig rejects this state.
					sim := RoleInfo{
						RoleName: DBRoleWorkerLogin, SessionUser: DBRoleWorkerLogin, CanLogin: true,
						HasOwnRoleSet: true, HasAppRoleSet: true, HasAppRoleMember: true,
						Hop2WorkerAppValid: got.Hop2WorkerAppValid, Hop2MaintAppValid: got.Hop2MaintAppValid,
					}
					if err := ValidateWorkerRoleConfig(sim, "production"); err == nil {
						t.Fatalf("expected ValidateWorkerRoleConfig to reject %s", tc.name)
					}
				} else {
					if got.Hop2MaintAppValid {
						t.Fatalf("expected Hop2MaintAppValid=false for %s", tc.name)
					}
					if !got.Hop2WorkerAppValid {
						t.Fatalf("expected Hop2WorkerAppValid=true when only pgapp_maint drifted")
					}
					// Verify both ValidateMaintBootstrapRoleInfo and ValidateRolesConfig reject this state.
					sim := RoleInfo{
						RoleName: DBRoleMaintLogin, SessionUser: DBRoleMaintLogin, CanLogin: true,
						HasOwnRoleSet: true, HasAppRoleSet: true, HasAppRoleMember: true,
						Hop2WorkerAppValid: got.Hop2WorkerAppValid, Hop2MaintAppValid: got.Hop2MaintAppValid,
					}
					if err := ValidateMaintBootstrapRoleInfo(sim, false); err == nil {
						t.Fatalf("expected ValidateMaintBootstrapRoleInfo to reject %s", tc.name)
					}
					appOK := RoleInfo{
						RoleName: DBRoleAppLogin, SessionUser: DBRoleAppLogin, CanLogin: true,
						HasOwnRoleSet: true, HasAppRoleSet: true, HasAppRoleMember: true,
						Hop2WorkerAppValid: true, Hop2MaintAppValid: true,
					}
					if err := ValidateRolesConfig(sim, appOK, "postgres://m", "postgres://a", "production"); err == nil {
						t.Fatalf("expected ValidateRolesConfig to reject %s", tc.name)
					}
				}
			})
		}
	}
}
