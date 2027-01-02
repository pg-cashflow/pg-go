package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RoleMembershipEdge represents one directed PostgreSQL membership edge:
// GRANT TargetRole TO MemberRole WITH INHERIT InheritOption, SET SetOption.
type RoleMembershipEdge struct {
	TargetRole    string
	MemberRole    string
	InheritOption bool
	SetOption     bool
	AdminOption   bool
}

// ADR040ExpectedMembershipEdges returns the exact 5-edge membership matrix mandated by ADR-040:
//   - pgapp_app_login    -> pgapp_app    (INHERIT FALSE, SET TRUE, ADMIN FALSE)
//   - pgapp_worker_login -> pgapp_worker (INHERIT FALSE, SET TRUE, ADMIN FALSE)
//   - pgapp_maint_login  -> pgapp_maint  (INHERIT FALSE, SET TRUE, ADMIN FALSE)
//   - pgapp_worker       -> pgapp_app    (INHERIT FALSE, SET TRUE, ADMIN FALSE)
//   - pgapp_maint        -> pgapp_app    (INHERIT FALSE, SET TRUE, ADMIN FALSE)
func ADR040ExpectedMembershipEdges() []RoleMembershipEdge {
	return []RoleMembershipEdge{
		{TargetRole: DBRoleApp, MemberRole: DBRoleAppLogin, InheritOption: false, SetOption: true, AdminOption: false},
		{TargetRole: DBRoleWorker, MemberRole: DBRoleWorkerLogin, InheritOption: false, SetOption: true, AdminOption: false},
		{TargetRole: DBRoleMaint, MemberRole: DBRoleMaintLogin, InheritOption: false, SetOption: true, AdminOption: false},
		{TargetRole: DBRoleApp, MemberRole: DBRoleWorker, InheritOption: false, SetOption: true, AdminOption: false},
		{TargetRole: DBRoleApp, MemberRole: DBRoleMaint, InheritOption: false, SetOption: true, AdminOption: false},
	}
}

// ADR040RoleAttributeSnapshot captures catalog role attributes for verification.
type ADR040RoleAttributeSnapshot struct {
	RoleName      string
	CanLogin      bool
	Inherit       bool
	Superuser     bool
	CreateDB      bool
	CreateRole    bool
	Replication   bool
	BypassRLS     bool
	OwnsPublicTbl bool
}

// ValidateADR040LoginRoleAttributes checks invariants for a *_login wrapper identity.
// requireActiveLogin asserts rolcanlogin=true (post-activation); false asserts dormant NOLOGIN.
func ValidateADR040LoginRoleAttributes(s ADR040RoleAttributeSnapshot, requireActiveLogin bool) error {
	if s.CanLogin != requireActiveLogin {
		return fmt.Errorf("role %s: rolcanlogin=%v, want %v", s.RoleName, s.CanLogin, requireActiveLogin)
	}
	if s.Inherit {
		return fmt.Errorf("role %s: must be NOINHERIT", s.RoleName)
	}
	if s.Superuser {
		return fmt.Errorf("role %s: must be NOSUPERUSER", s.RoleName)
	}
	if s.CreateDB {
		return fmt.Errorf("role %s: must be NOCREATEDB", s.RoleName)
	}
	if s.CreateRole {
		return fmt.Errorf("role %s: must be NOCREATEROLE", s.RoleName)
	}
	if s.Replication {
		return fmt.Errorf("role %s: must be NOREPLICATION", s.RoleName)
	}
	if s.BypassRLS {
		return fmt.Errorf("role %s: must be NOBYPASSRLS", s.RoleName)
	}
	if s.OwnsPublicTbl {
		return fmt.Errorf("role %s: must not own tables in public schema", s.RoleName)
	}
	return nil
}

// ValidateADR040PrivilegeRoleAttributes checks invariants for pgapp_app/worker/maint.
func ValidateADR040PrivilegeRoleAttributes(s ADR040RoleAttributeSnapshot) error {
	if s.CanLogin {
		return fmt.Errorf("privilege role %s: must be NOLOGIN under ADR-040", s.RoleName)
	}
	if s.Superuser {
		return fmt.Errorf("privilege role %s: must be NOSUPERUSER", s.RoleName)
	}
	if s.BypassRLS {
		return fmt.Errorf("privilege role %s: must be NOBYPASSRLS", s.RoleName)
	}
	return nil
}

// ValidateADR040MembershipSet verifies an observed list of membership edges exactly matches
// the 5-edge ADR-040 matrix (no missing edges, no duplicate grant rows, no drifted options,
// no forbidden outbound/inbound wrapper or cross-privilege edges).
func ValidateADR040MembershipSet(observed []RoleMembershipEdge) error {
	expected := ADR040ExpectedMembershipEdges()
	type edgeKey struct{ target, member string }
	counts := make(map[edgeKey]int, len(observed))

	allowed := make(map[edgeKey]RoleMembershipEdge, len(expected))
	for _, e := range expected {
		allowed[edgeKey{e.TargetRole, e.MemberRole}] = e
	}

	for _, got := range observed {
		k := edgeKey{got.TargetRole, got.MemberRole}
		want, ok := allowed[k]
		if !ok {
			return fmt.Errorf("unexpected ADR-040 membership edge: %s -> %s", got.MemberRole, got.TargetRole)
		}
		counts[k]++
		if counts[k] > 1 {
			return fmt.Errorf("duplicate grant row for ADR-040 membership edge: %s -> %s", got.MemberRole, got.TargetRole)
		}
		if got.InheritOption != want.InheritOption || got.SetOption != want.SetOption || got.AdminOption != want.AdminOption {
			return fmt.Errorf(
				"drifted options on %s -> %s: got (inherit=%v, set=%v, admin=%v), want (inherit=%v, set=%v, admin=%v)",
				got.MemberRole, got.TargetRole,
				got.InheritOption, got.SetOption, got.AdminOption,
				want.InheritOption, want.SetOption, want.AdminOption,
			)
		}
	}
	for _, e := range expected {
		if counts[edgeKey{e.TargetRole, e.MemberRole}] != 1 {
			return fmt.Errorf("missing ADR-040 membership edge: %s -> %s", e.MemberRole, e.TargetRole)
		}
	}
	return nil
}

// QueryADR040MembershipEdges queries PostgreSQL for all membership edges involving the
// 3 login wrappers (outbound and inbound) and any privilege-to-privilege edges among
// pgapp_app, pgapp_worker, and pgapp_maint.
func QueryADR040MembershipEdges(ctx context.Context, pool *pgxpool.Pool) ([]RoleMembershipEdge, error) {
	if pool == nil {
		return nil, fmt.Errorf("nil database pool")
	}
	const q = `
		SELECT r.rolname, g.rolname, m.inherit_option, m.set_option, m.admin_option
		  FROM pg_catalog.pg_auth_members m
		  JOIN pg_catalog.pg_roles r ON r.oid = m.roleid
		  JOIN pg_catalog.pg_roles g ON g.oid = m.member
		 WHERE (
		        g.rolname IN ('pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login')
		        OR r.rolname IN ('pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login')
		        OR (
		            g.rolname IN ('pgapp_app', 'pgapp_worker', 'pgapp_maint')
		            AND r.rolname IN ('pgapp_app', 'pgapp_worker', 'pgapp_maint')
		        )
		    )
		   AND NOT (
		        r.rolname IN ('pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login')
		        AND g.rolname = current_user
		        AND g.rolname NOT LIKE 'pgapp\_%' ESCAPE '\'
		        AND g.rolcreaterole = TRUE
		        AND g.rolsuper = FALSE
		        AND m.admin_option = TRUE
		        AND m.inherit_option = FALSE
		        AND m.set_option = FALSE
		    )
		 ORDER BY g.rolname, r.rolname`
	rows, err := pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("query ADR-040 membership edges: %w", err)
	}
	defer rows.Close()

	var edges []RoleMembershipEdge
	for rows.Next() {
		var e RoleMembershipEdge
		if err := rows.Scan(&e.TargetRole, &e.MemberRole, &e.InheritOption, &e.SetOption, &e.AdminOption); err != nil {
			return nil, fmt.Errorf("scan ADR-040 membership edge: %w", err)
		}
		edges = append(edges, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate ADR-040 membership edges: %w", err)
	}
	return edges, nil
}
