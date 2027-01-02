package postgres

import (
	"strings"
	"testing"
)

func TestADR040MembershipMatrix_ExactValidation(t *testing.T) {
	valid := ADR040ExpectedMembershipEdges()
	if len(valid) != 5 {
		t.Fatalf("expected 5 ADR-040 edges, got %d", len(valid))
	}
	if err := ValidateADR040MembershipSet(valid); err != nil {
		t.Fatalf("expected valid 5-edge matrix to pass, got: %v", err)
	}

	// Missing edge
	if err := ValidateADR040MembershipSet(valid[:4]); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("expected missing-edge error, got: %v", err)
	}

	// Duplicate grant row (PG 16+ multi-grantor)
	dup := append(append([]RoleMembershipEdge(nil), valid...), valid[0])
	if err := ValidateADR040MembershipSet(dup); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate-edge error, got: %v", err)
	}

	// Drifted INHERIT option
	drifted := append([]RoleMembershipEdge(nil), valid...)
	drifted[0].InheritOption = true
	if err := ValidateADR040MembershipSet(drifted); err == nil || !strings.Contains(err.Error(), "drifted") {
		t.Fatalf("expected drifted-options error, got: %v", err)
	}

	// Drifted ADMIN option
	driftedAdmin := append([]RoleMembershipEdge(nil), valid...)
	driftedAdmin[2].AdminOption = true
	if err := ValidateADR040MembershipSet(driftedAdmin); err == nil || !strings.Contains(err.Error(), "drifted") {
		t.Fatalf("expected drifted-options error for admin=true, got: %v", err)
	}

	// Forbidden direct worker_login -> pgapp_app shortcut
	extra := append(append([]RoleMembershipEdge(nil), valid...), RoleMembershipEdge{
		TargetRole: DBRoleApp, MemberRole: DBRoleWorkerLogin, SetOption: true,
	})
	if err := ValidateADR040MembershipSet(extra); err == nil || !strings.Contains(err.Error(), "unexpected") {
		t.Fatalf("expected unexpected-edge error for worker_login->pgapp_app, got: %v", err)
	}

	// Forbidden cross-role worker -> maint
	cross := append(append([]RoleMembershipEdge(nil), valid...), RoleMembershipEdge{
		TargetRole: DBRoleMaint, MemberRole: DBRoleWorker, SetOption: true,
	})
	if err := ValidateADR040MembershipSet(cross); err == nil || !strings.Contains(err.Error(), "unexpected") {
		t.Fatalf("expected unexpected-edge error for worker->maint, got: %v", err)
	}
}

func TestADR040RoleAttributeValidators(t *testing.T) {
	dormant := ADR040RoleAttributeSnapshot{RoleName: DBRoleAppLogin}
	if err := ValidateADR040LoginRoleAttributes(dormant, false); err != nil {
		t.Fatalf("expected dormant wrapper to pass: %v", err)
	}
	if err := ValidateADR040LoginRoleAttributes(dormant, true); err == nil {
		t.Fatal("expected dormant wrapper to fail when active LOGIN is required")
	}

	active := ADR040RoleAttributeSnapshot{RoleName: DBRoleAppLogin, CanLogin: true}
	if err := ValidateADR040LoginRoleAttributes(active, true); err != nil {
		t.Fatalf("expected active wrapper to pass: %v", err)
	}

	badInherit := active
	badInherit.Inherit = true
	if err := ValidateADR040LoginRoleAttributes(badInherit, true); err == nil {
		t.Fatal("expected INHERIT wrapper to fail")
	}

	badOwner := active
	badOwner.OwnsPublicTbl = true
	if err := ValidateADR040LoginRoleAttributes(badOwner, true); err == nil {
		t.Fatal("expected table-owner wrapper to fail")
	}

	priv := ADR040RoleAttributeSnapshot{RoleName: DBRoleMaint}
	if err := ValidateADR040PrivilegeRoleAttributes(priv); err != nil {
		t.Fatalf("expected NOLOGIN privilege role to pass: %v", err)
	}
	priv.CanLogin = true
	if err := ValidateADR040PrivilegeRoleAttributes(priv); err == nil {
		t.Fatal("expected LOGIN privilege role to fail")
	}
}
