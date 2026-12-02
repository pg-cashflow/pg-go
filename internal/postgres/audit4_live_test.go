package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestAudit4_Live_RevokeConsentClearsGuardianPIIAndPreservesAuditLog(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live database test in short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect to Postgres: %v", err))
	}
	defer pool.Close()

	ownerID := uuid.New()
	propID := uuid.New()
	tenantID := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO users (id, phone, role, token_version) VALUES ($1, $2, 'owner', 1)`,
		ownerID, "+919911"+uuid.New().String()[:6])
	if err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'KYC Test PG', '123 Test St', '+919900000003', 'test@upi', 'KYC Owner', 'kyc@test.com', $2)`,
		propID, uuid.NewString()[:8])
	if err != nil {
		t.Fatalf("seed property: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status, aadhaar_last4, guardian_name, guardian_phone, guardian_relation, guardian_kyc_reference_id, guardian_consent_verified_at)
		VALUES ($1, $2, 'Minor Tenant', $3, 1000000, 5, 'active', '1234', 'Guardian Name', '+919811112222', 'parent', 'guard_ref_1', NOW())`,
		tenantID, propID, "+919822"+uuid.New().String()[:6])
	if err != nil {
		t.Fatalf("seed minor tenant: %v", err)
	}

	repo := NewKYCRepo(pool, pool, nil)
	if err := repo.RevokeConsent(ctx, tenantID, "tenant:"+tenantID.String()); err != nil {
		t.Fatalf("RevokeConsent: %v", err)
	}

	var aadhaarLast4, gName, gPhone, gRel, gRef *string
	var gVerifiedAt *time.Time
	err = pool.QueryRow(ctx, `
		SELECT aadhaar_last4, guardian_name, guardian_phone, guardian_relation, guardian_kyc_reference_id, guardian_consent_verified_at
		FROM tenants WHERE id = $1`, tenantID).Scan(&aadhaarLast4, &gName, &gPhone, &gRel, &gRef, &gVerifiedAt)
	if err != nil {
		t.Fatalf("query tenant after revoke: %v", err)
	}
	if aadhaarLast4 != nil || gName != nil || gPhone != nil || gRel != nil || gRef != nil || gVerifiedAt != nil {
		t.Fatalf("expected all tenant Aadhaar and guardian PII fields cleared, got aadhaar=%v gName=%v gPhone=%v gRel=%v gRef=%v gVerifiedAt=%v",
			aadhaarLast4, gName, gPhone, gRel, gRef, gVerifiedAt)
	}

	logs, err := repo.ListAuditLogsByTenant(ctx, tenantID)
	if err != nil {
		t.Fatalf("ListAuditLogsByTenant: %v", err)
	}
	if len(logs) == 0 || logs[len(logs)-1].Action != "consent_revoked" {
		t.Fatalf("expected immutable consent_revoked audit log preserved, got %+v", logs)
	}
}
