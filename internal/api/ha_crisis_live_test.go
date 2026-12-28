package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/config"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

type haElevatedUserStore struct {
	*postgres.UserRepo
}

func (s *haElevatedUserStore) IsFamilyMFAElevated(ctx context.Context, _ uuid.UUID, familyID uuid.UUID) (bool, error) {
	return s.UserRepo.IsFamilyActive(ctx, familyID)
}

func TestHACrisis_CrossReplicaRevocationAndDBOutageFailClosed(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		if os.Getenv("REQUIRE_DB") == "1" {
			t.Fatal("REQUIRE_DB=1 but TEST_DATABASE_URL is not set")
		}
		t.Skip("TEST_DATABASE_URL not set")
	}
	if err := testutil.ValidateTestURL(dbURL); err != nil {
		t.Fatalf("TEST_DATABASE_URL rejected by live test safety guard: %v", err)
	}

	// 1. Confirm startup config guard rejects multi-replica + local cache.
	badCfg := config.Config{
		AppEnv:              "staging",
		AuthAPIReplicaCount: 2,
		AuthCacheMode:       "local",
		JWTSecret:           "0123456789abcdef0123456789abcdef",
		DatabaseURL:         dbURL,
	}
	if err := badCfg.ValidateForRealDeployment(); err == nil {
		t.Fatal("expected ValidateForRealDeployment to reject AUTH_API_REPLICA_COUNT=2 with AUTH_CACHE_MODE=local")
	} else {
		t.Logf("startup guard rejected multi-replica local cache: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Two independent connection pools simulating Replica A and Replica B.
	poolA, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		t.Fatalf("poolA: %v", err)
	}
	defer poolA.Close()
	poolB, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		t.Fatalf("poolB: %v", err)
	}
	defer poolB.Close()

	// Multi-replica mode: disable positive process-local auth caches.
	prevCache := auth.ArePositiveAuthCachesDisabled()
	auth.SetPositiveAuthCachesDisabled(true)
	t.Cleanup(func() { auth.SetPositiveAuthCachesDisabled(prevCache) })

	secret := "ha-crisis-test-secret-key-32-bytes!"
	userRepoA := postgres.NewUserRepo(poolA)
	userRepoB := postgres.NewUserRepo(poolB)
	refreshRepoA := postgres.NewRefreshTokenRepo(poolA)
	refreshRepoB := postgres.NewRefreshTokenRepo(poolB)

	// Insert a real owner user + refresh session family in PG17.
	ownerID := uuid.New()
	phone := "+919876543210"
	_, _ = poolA.Exec(ctx, `DELETE FROM refresh_tokens WHERE user_id IN (SELECT id FROM users WHERE phone = $1)`, phone)
	_, _ = poolA.Exec(ctx, `DELETE FROM users WHERE phone = $1`, phone)

	_, err = poolA.Exec(ctx, `
		INSERT INTO users (id, phone, role, token_version, created_at)
		VALUES ($1, $2, 'owner', 1, now())
	`, ownerID, phone)
	if err != nil {
		t.Fatalf("insert owner user: %v", err)
	}
	defer func() {
		_, _ = poolA.Exec(context.Background(), `DELETE FROM refresh_tokens WHERE user_id = $1`, ownerID)
		_, _ = poolA.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, ownerID)
	}()

	familyID := uuid.New()
	rawRefreshBytes := make([]byte, 32)
	_, _ = rand.Read(rawRefreshBytes)
	rawRefresh := hex.EncodeToString(rawRefreshBytes)
	hashSum := sha256.Sum256([]byte(rawRefresh))
	tokenHash := hex.EncodeToString(hashSum[:])
	refreshID := uuid.New()
	now := time.Now().UTC()
	err = refreshRepoA.StoreRefreshToken(ctx, &domain.RefreshToken{
		ID:              refreshID,
		UserID:          ownerID,
		FamilyID:        familyID,
		TokenHash:       tokenHash,
		ExpiresAt:       now.Add(30 * 24 * time.Hour),
		FamilyStartedAt: now,
		LastUsedAt:      now,
		CreatedAt:       now,
	})
	if err != nil {
		t.Fatalf("StoreRefreshToken: %v", err)
	}

	// Issue a valid access JWT carrying TokenVersion=1 and FamilyID.
	ownerUser := &domain.User{ID: ownerID, Role: domain.RoleOwner, Phone: phone, TokenVersion: 1}
	tok, err := auth.IssuePrivilegedAccessToken(secret, ownerUser, &familyID)
	if err != nil {
		t.Fatalf("issue access token: %v", err)
	}

	authSvcA := auth.NewService(nil, userRepoA, nil, nil, nil, secret, secret)
	authSvcA.SetRefreshTokenRepo(refreshRepoA)

	authSvcB := auth.NewService(nil, userRepoB, nil, nil, nil, secret, secret)
	authSvcB.SetRefreshTokenRepo(refreshRepoB)

	srvA := httptest.NewServer(NewRouter(Deps{
		JWTSecret:    secret,
		Auth:         authSvcA,
		AuthUserRepo: &haElevatedUserStore{UserRepo: userRepoA},
		UserStore:    userRepoA,
		AuthAudit:    postgres.NewAuthAuditRepo(poolA),
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(NewRouter(Deps{
		JWTSecret:    secret,
		Auth:         authSvcB,
		AuthUserRepo: &haElevatedUserStore{UserRepo: userRepoB},
		UserStore:    userRepoB,
		AuthAudit:    postgres.NewAuthAuditRepo(poolB),
	}))
	defer srvB.Close()

	doGet := func(url, bearer string) (int, string, time.Duration) {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		start := time.Now()
		resp, err := http.DefaultClient.Do(req)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("GET %s failed: %v", url, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(b), elapsed
	}

	// Capture baseline memory stats.
	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)

	// 2. Both Replica A and Replica B accept the valid session (measure latency).
	var latencies []time.Duration
	for i := 0; i < 10; i++ {
		target := srvA.URL
		if i%2 == 1 {
			target = srvB.URL
		}
		code, body, dur := doGet(target+"/api/auth/sessions", tok)
		if code != http.StatusOK {
			t.Fatalf("pre-revoke iter %d on %s: expected 200, got %d (%s)", i, target, code, body)
		}
		latencies = append(latencies, dur)
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	t.Logf("pre-revoke auth latency (n=10 across A/B): p50=%v p95=%v max=%v",
		latencies[len(latencies)/2], latencies[len(latencies)-1], latencies[len(latencies)-1])

	// 3. Replica A revokes the owner's session family via PostgreSQL.
	if err := refreshRepoA.RevokeFamily(ctx, familyID); err != nil {
		t.Fatalf("RevokeFamily on replica A: %v", err)
	}

	// 4. Immediately call Replica B with T1 -> MUST return exact 401 auth.accessRevoked with zero grace window!
	revCode, revBody, revDur := doGet(srvB.URL+"/api/auth/sessions", tok)
	if revCode != http.StatusUnauthorized {
		t.Fatalf("post-revoke Replica B GET /api/auth/sessions: expected exact 401, got %d (%s)", revCode, revBody)
	}
	var revEnv struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(revBody), &revEnv); err != nil || revEnv.Code != "auth.accessRevoked" {
		t.Fatalf("post-revoke Replica B GET /api/auth/sessions: expected code auth.accessRevoked, got %q (body=%s)", revEnv.Code, revBody)
	}
	t.Logf("post-revoke Replica B rejected with exact HTTP %d code=%s in %v (zero grace window)", revCode, revEnv.Code, revDur)

	// Also attempt refresh on Replica B with revoked cookie R1 -> MUST return 401.
	refreshReq, _ := http.NewRequest(http.MethodPost, srvB.URL+"/api/auth/refresh", nil)
	refreshReq.AddCookie(&http.Cookie{Name: "pg_refresh", Value: rawRefresh, Path: "/api/auth"})
	refreshResp, err := http.DefaultClient.Do(refreshReq)
	if err != nil {
		t.Fatalf("refresh request on Replica B: %v", err)
	}
	_ = refreshResp.Body.Close()
	if refreshResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("post-revoke Replica B POST /api/auth/refresh: expected 401, got %d", refreshResp.StatusCode)
	}
	t.Logf("post-revoke Replica B refresh rejected with HTTP %d", refreshResp.StatusCode)

	// 5. Seed a SECOND valid, unrevoked session family and simulate PostgreSQL outage on Replica B.
	familyID2 := uuid.New()
	rawRefreshBytes2 := make([]byte, 32)
	_, _ = rand.Read(rawRefreshBytes2)
	hashSum2 := sha256.Sum256([]byte(hex.EncodeToString(rawRefreshBytes2)))
	err = refreshRepoA.StoreRefreshToken(ctx, &domain.RefreshToken{
		ID:              uuid.New(),
		UserID:          ownerID,
		FamilyID:        familyID2,
		TokenHash:       hex.EncodeToString(hashSum2[:]),
		ExpiresAt:       now.Add(30 * 24 * time.Hour),
		FamilyStartedAt: now,
		LastUsedAt:      now,
		CreatedAt:       now,
	})
	if err != nil {
		t.Fatalf("StoreRefreshToken (family2): %v", err)
	}
	tok2, err := auth.IssuePrivilegedAccessToken(secret, ownerUser, &familyID2)
	if err != nil {
		t.Fatalf("issue access token 2: %v", err)
	}

	// Confirm Replica B accepts tok2 while PostgreSQL is healthy.
	okCode, okBody, _ := doGet(srvB.URL+"/api/auth/sessions", tok2)
	if okCode != http.StatusOK {
		t.Fatalf("pre-outage Replica B tok2: expected 200, got %d (%s)", okCode, okBody)
	}

	// Close poolB to simulate PostgreSQL outage on Replica B.
	poolB.Close()
	outCode, outBody, outageDur := doGet(srvB.URL+"/api/auth/sessions", tok2)
	if outCode != http.StatusServiceUnavailable {
		t.Fatalf("DB outage Replica B (valid session): expected fail-closed 503, got %d (%s)", outCode, outBody)
	}
	var outEnv struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(outBody), &outEnv); err != nil || outEnv.Code != "service.unavailable" {
		t.Fatalf("DB outage Replica B: expected code service.unavailable, got %q (body=%s)", outEnv.Code, outBody)
	}
	t.Logf("DB-outage Replica B failed closed with exact HTTP %d code=%s in %v", outCode, outEnv.Code, outageDur)

	// Capture post-test memory and pool stats.
	runtime.ReadMemStats(&mAfter)
	statA := poolA.Stat()
	t.Logf("heap_alloc_delta_bytes=%d total_alloc_delta_bytes=%d poolA_total_conns=%d poolA_acquire_count=%d poolA_acquire_dur=%v",
		int64(mAfter.HeapAlloc)-int64(mBefore.HeapAlloc),
		int64(mAfter.TotalAlloc)-int64(mBefore.TotalAlloc),
		statA.TotalConns(),
		statA.AcquireCount(),
		statA.AcquireDuration(),
	)
}
