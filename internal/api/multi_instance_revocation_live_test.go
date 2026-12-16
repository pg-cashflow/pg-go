package api

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/finance"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

const multiInstanceHelperEnv = "PG_MULTI_INSTANCE_HELPER"

// TestLiveMultiInstanceRevocation_Helper runs a standalone API server process
// with independent process-local auth caches (disabled via AUTH_API_REPLICA_COUNT=2).
func TestLiveMultiInstanceRevocation_Helper(t *testing.T) {
	if os.Getenv(multiInstanceHelperEnv) != "1" {
		return
	}
	dbURL := os.Getenv("TEST_DATABASE_URL")
	jwtSecret := os.Getenv("PG_MULTI_INSTANCE_JWT")
	if dbURL == "" || jwtSecret == "" {
		t.Fatal("missing TEST_DATABASE_URL or PG_MULTI_INSTANCE_JWT")
	}

	gin.SetMode(gin.TestMode)
	auth.SetPositiveAuthCachesDisabled(true)

	ctx := context.Background()
	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}
	defer pool.Close()

	userRepo := postgres.NewUserRepo(pool)
	tenantRepo := postgres.NewTenantRepo(pool)
	propRepo := postgres.NewPropertyRepo(pool)
	dueRepo := postgres.NewDueRepo(pool)
	refreshRepo := postgres.NewRefreshTokenRepo(pool)
	capRepo := postgres.NewCapabilityRepo(pool)
	authSvc := auth.NewService(nil, userRepo, tenantRepo, propRepo, nil, "otp-secret-32-chars-minimum-test", jwtSecret)
	authSvc.SetRefreshTokenRepo(refreshRepo)

	router := NewRouter(Deps{
		JWTSecret:       jwtSecret,
		Pool:            pool,
		Auth:            authSvc,
		PropertyStore:   propRepo,
		UserStore:       userRepo,
		TenantStore:     tenantRepo,
		DueStore:        dueRepo,
		AuthTenantRepo:  tenantRepo,
		AuthUserRepo:    userRepo,
		CapabilityStore: capRepo,
		Finance:         finance.NewService(finance.NewMemoryStore(), nil),
		FinanceEnabled:  true,
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: router}
	go func() { _ = srv.Serve(ln) }()
	fmt.Printf("READY http://%s\n", ln.Addr().String())
	_ = os.Stdout.Sync()

	// Stay alive until killed by parent test.
	select {
	case <-time.After(60 * time.Second):
	}
	_ = srv.Close()
}

// TestLiveMultiInstanceRevocation_Subprocess verifies AUTH-03 across two genuinely
// separate OS processes (Process A and Process B) sharing one PostgreSQL database
// with positive auth caches disabled.
func TestLiveMultiInstanceRevocation_Subprocess(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live multi-instance subprocess test in -short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect test db: %v", err)
	}
	defer pool.Close()

	jwtSecret := "multi-instance-test-jwt-secret-32b"

	propID := uuid.New()
	ownerID := uuid.New()
	mgrID := uuid.New()
	tenantID := uuid.New()
	tenantUserID := uuid.New()
	familyID := uuid.New()

	base := time.Now().UnixNano() % 100000000
	ownerPhone := fmt.Sprintf("+919%09d", base)
	mgrPhone := fmt.Sprintf("+919%09d", base+1)
	tenantPhone := fmt.Sprintf("+919%09d", base+2)

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'MultiInst Prop', '10 MI Rd', $2, 'mi@upi', 'MI Owner', 'mi@example.com', $3)
	`, propID, ownerPhone, "MI"+uuid.NewString()[:6]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, property_id, token_version)
		VALUES ($1, $4, 'owner', $3, 1),
		       ($2, $5, 'manager', $3, 1)
	`, ownerID, mgrID, propID, ownerPhone, mgrPhone); err != nil {
		t.Fatalf("seed owner/manager: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO property_owners (property_id, user_id)
		VALUES ($1, $2) ON CONFLICT DO NOTHING
	`, propID, ownerID); err != nil {
		t.Fatalf("seed property_owners: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status)
		VALUES ($1, $2, 'MI Tenant', $3, 10000, 5, 'active')
	`, tenantID, propID, tenantPhone); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, property_id, tenant_id, token_version)
		VALUES ($1, $4, 'tenant', $2, $3, 1)
	`, tenantUserID, propID, tenantID, tenantPhone); err != nil {
		t.Fatalf("seed tenant user: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO manager_capabilities (property_id, user_id, capability, granted_by, granted_at)
		VALUES ($1, $2, 'expenses.post', $3, NOW())
	`, propID, mgrID, ownerID); err != nil {
		t.Fatalf("seed manager capability: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO refresh_tokens (id, user_id, family_id, token_hash, expires_at, revoked, family_started_at, last_used_at, created_at)
		VALUES ($1, $2, $3, $4, NOW() + INTERVAL '1 day', FALSE, NOW(), NOW(), NOW())
	`, uuid.New(), ownerID, familyID, "mi_hash_"+uuid.NewString()[:8]); err != nil {
		t.Fatalf("seed refresh family: %v", err)
	}

	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM manager_capabilities WHERE property_id = $1`, propID)
		_, _ = pool.Exec(bg, `DELETE FROM refresh_tokens WHERE user_id IN ($1, $2, $3)`, ownerID, mgrID, tenantUserID)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id IN ($1, $2, $3)`, ownerID, mgrID, tenantUserID)
		_, _ = pool.Exec(bg, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(bg, `DELETE FROM properties WHERE id = $1`, propID)
	})

	startHelper := func(name string) (string, func()) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestLiveMultiInstanceRevocation_Helper$", "-test.v")
		cmd.Env = append(os.Environ(),
			multiInstanceHelperEnv+"=1",
			"TEST_DATABASE_URL="+dbURL,
			"PG_MULTI_INSTANCE_JWT="+jwtSecret,
			"AUTH_API_REPLICA_COUNT=2",
			"AUTH_CACHE_MODE=disabled",
		)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatalf("%s stdout pipe: %v", name, err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatalf("%s start: %v", name, err)
		}
		cleanup := func() {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		}
		t.Cleanup(cleanup)

		scanner := bufio.NewScanner(stdout)
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) && scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "READY ") {
				return strings.TrimSpace(strings.TrimPrefix(line, "READY ")), cleanup
			}
		}
		t.Fatalf("%s failed to become ready (err=%v)", name, scanner.Err())
		return "", cleanup
	}

	baseA, _ := startHelper("InstanceA")
	baseB, _ := startHelper("InstanceB")

	ownerTok, err := auth.IssueAccessTokenWithFamily(jwtSecret, &domain.User{
		ID: ownerID, Role: domain.RoleOwner, PropertyID: &propID, TokenVersion: 1,
	}, &familyID)
	if err != nil {
		t.Fatalf("issue owner token: %v", err)
	}
	mgrTok, err := auth.IssueToken(jwtSecret, &domain.User{
		ID: mgrID, Role: domain.RoleManager, PropertyID: &propID, TokenVersion: 1,
	})
	if err != nil {
		t.Fatalf("issue manager token: %v", err)
	}
	tenantTok, err := auth.IssueToken(jwtSecret, &domain.User{
		ID: tenantUserID, Role: domain.RoleTenant, PropertyID: &propID, TenantID: &tenantID, TokenVersion: 1,
	})
	if err != nil {
		t.Fatalf("issue tenant token: %v", err)
	}

	getStatus := func(method, url, tok string) int {
		req, err := http.NewRequestWithContext(ctx, method, url, nil)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do %s %s: %v", method, url, err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// Warm up Instance B so any local cache would be populated if not disabled.
	if code := getStatus(http.MethodGet, baseB+"/api/manager/finance/expenses", mgrTok); code != http.StatusOK {
		t.Fatalf("warm B manager expenses: want 200, got %d", code)
	}
	if code := getStatus(http.MethodGet, baseB+"/api/tenant/dues", tenantTok); code != http.StatusOK {
		t.Fatalf("warm B tenant dues: want 200, got %d", code)
	}
	if code := getStatus(http.MethodGet, baseB+"/api/owner/tenants", ownerTok); code != http.StatusOK {
		t.Fatalf("warm B owner tenants: want 200, got %d", code)
	}

	// 1. Revoke manager capability on A (via DB/A) -> B must deny immediately (403).
	if _, err := pool.Exec(ctx, `UPDATE manager_capabilities SET revoked_at = NOW() WHERE property_id = $1 AND user_id = $2`, propID, mgrID); err != nil {
		t.Fatalf("revoke manager capability: %v", err)
	}
	if code := getStatus(http.MethodGet, baseB+"/api/manager/finance/expenses", mgrTok); code != http.StatusForbidden {
		t.Fatalf("B after manager capability revocation: want 403, got %d", code)
	}

	// 2. Revoke owner's refresh family via Instance A -> B must reject family-bound access token immediately (403 access revoked).
	if code := getStatus(http.MethodDelete, baseA+"/api/auth/sessions/"+familyID.String(), ownerTok); code != http.StatusOK {
		t.Fatalf("A revoke session family: want 200, got %d", code)
	}
	if code := getStatus(http.MethodGet, baseB+"/api/owner/tenants", ownerTok); code != http.StatusForbidden {
		t.Fatalf("B after session family revocation on A: want 403, got %d", code)
	}

	// 3. Vacate tenant -> B must reject tenant access immediately (403).
	if _, err := pool.Exec(ctx, `UPDATE tenants SET status = 'vacated' WHERE id = $1`, tenantID); err != nil {
		t.Fatalf("vacate tenant: %v", err)
	}
	if code := getStatus(http.MethodGet, baseB+"/api/tenant/dues", tenantTok); code != http.StatusForbidden {
		t.Fatalf("B after tenant vacated: want 403, got %d", code)
	}
}
