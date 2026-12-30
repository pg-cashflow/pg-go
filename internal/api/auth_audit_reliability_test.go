package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type failingAuthAuditStore struct {
	mu         sync.Mutex
	failErr    error
	failOnCall int
	events     map[uuid.UUID]postgres.AuthAuditEvent
	calls      int
}

func (s *failingAuthAuditStore) Record(_ context.Context, ev postgres.AuthAuditEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.failErr != nil && (s.failOnCall == 0 || s.calls == s.failOnCall) {
		return s.failErr
	}
	if s.events == nil {
		s.events = make(map[uuid.UUID]postgres.AuthAuditEvent)
	}
	// Simulate ON CONFLICT (id) DO NOTHING idempotency.
	if _, exists := s.events[ev.ID]; !exists {
		s.events[ev.ID] = ev
	}
	return nil
}

func TestAuthAudit_StartupRequiresAuthAuditInStagingAndProduction(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dummyPool := &pgxpool.Pool{}

	for _, env := range []string{"staging", "production"} {
		t.Run(env+" panics without AuthAudit", func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic when AuthAudit is nil in %s", env)
				}
			}()
			NewRouter(Deps{
				AppEnv:        env,
				Pool:          dummyPool,
				AuthAudit:     nil,
				AuthAuditHMAC: "test-audit-hmac-secret-32-chars-minimum",
			})
		})

		t.Run(env+" panics without AuthAuditHMAC", func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic when AuthAuditHMAC is empty in %s", env)
				}
			}()
			NewRouter(Deps{
				AppEnv:        env,
				Pool:          dummyPool,
				AuthAudit:     &failingAuthAuditStore{},
				AuthAuditHMAC: "",
			})
		})
	}
}

func TestAuthAudit_ClassifiesRepoMissingVsWriteFailedAndUnifiesMFA(t *testing.T) {
	gin.SetMode(gin.TestMode)
	uid := uuid.New()

	t.Run("missing repo increments repo_missing and not write_failed for both public and MFA", func(t *testing.T) {
		beforeMissing := authAuditRepoMissing.Load()
		beforeFailed := authAuditWriteFailures.Load()

		h := &Handlers{Deps: Deps{AppEnv: "development", AuthAudit: nil}}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)

		h.recordAuthAudit(c, postgres.AuthAuditEvent{EventType: "auth.logout", Outcome: "success", ActorID: &uid})
		h.recordMFAAudit(c, "auth.mfa.verify", "success", uid)

		if got := authAuditRepoMissing.Load() - beforeMissing; got != 2 {
			t.Fatalf("expected repo_missing += 2, got %d", got)
		}
		if got := authAuditWriteFailures.Load() - beforeFailed; got != 0 {
			t.Fatalf("expected write_failed += 0, got %d", got)
		}
	})

	t.Run("DB write failure increments write_failed and not repo_missing for both public and MFA", func(t *testing.T) {
		beforeMissing := authAuditRepoMissing.Load()
		beforeFailed := authAuditWriteFailures.Load()

		outbox, err := NewAuthAuditDurableOutbox("")
		if err != nil {
			t.Fatalf("new outbox: %v", err)
		}
		store := &failingAuthAuditStore{failErr: errors.New("connection refused")}
		h := &Handlers{Deps: Deps{
			AppEnv:          "development",
			AuthAudit:       store,
			AuthAuditOutbox: outbox,
		}}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/auth/mfa/verify", nil)

		h.recordAuthAudit(c, postgres.AuthAuditEvent{EventType: "auth.refresh", Outcome: "success", ActorID: &uid})
		h.recordMFAAudit(c, "auth.mfa.verify", "success", uid)

		if got := authAuditWriteFailures.Load() - beforeFailed; got != 2 {
			t.Fatalf("expected write_failed += 2, got %d", got)
		}
		if got := authAuditRepoMissing.Load() - beforeMissing; got != 0 {
			t.Fatalf("expected repo_missing += 0, got %d", got)
		}
		if outbox.PendingCount() != 2 {
			t.Fatalf("expected 2 buffered events in durable outbox, got %d", outbox.PendingCount())
		}
	})
}

func TestAuthAudit_DurableOutboxCrashRecoveryAndIdempotentRetry(t *testing.T) {
	spoolPath := filepath.Join(t.TempDir(), "auth-audit-spool.jsonl")
	outbox1, err := NewAuthAuditDurableOutbox(spoolPath)
	if err != nil {
		t.Fatalf("create outbox1: %v", err)
	}

	uid := uuid.New()
	store := &failingAuthAuditStore{failErr: errors.New("db down")}
	h := &Handlers{Deps: Deps{
		AppEnv:          "development",
		AuthAudit:       store,
		AuthAuditOutbox: outbox1,
	}}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	h.recordAuthAudit(c, postgres.AuthAuditEvent{
		EventType:     "auth.logout",
		Outcome:       "success",
		ActorID:       &uid,
		SubjectUserID: &uid,
	})
	h.recordMFAAudit(c, "auth.mfa.recovery", "success", uid)

	if outbox1.PendingCount() != 2 {
		t.Fatalf("expected 2 pending events before crash, got %d", outbox1.PendingCount())
	}

	// Simulate process crash & restart by creating a brand new outbox from the same spool file.
	outbox2, err := NewAuthAuditDurableOutbox(spoolPath)
	if err != nil {
		t.Fatalf("reload outbox2 after crash: %v", err)
	}
	if outbox2.PendingCount() != 2 {
		t.Fatalf("expected 2 recovered events from disk spool, got %d", outbox2.PendingCount())
	}

	// Recover DB and flush; verify metrics and idempotency.
	store.mu.Lock()
	store.failErr = nil
	store.mu.Unlock()

	beforeRetries := authAuditDeliveryRetries.Load()
	beforeRecovered := authAuditDeliveryRecover.Load()

	recovered, err := outbox2.Flush(context.Background(), store)
	if err != nil || recovered != 2 {
		t.Fatalf("expected 2 recovered events with nil err, got %d, %v", recovered, err)
	}
	if outbox2.PendingCount() != 0 {
		t.Fatalf("expected empty outbox after flush, got %d", outbox2.PendingCount())
	}
	if authAuditDeliveryRetries.Load()-beforeRetries != 2 {
		t.Fatalf("expected 2 delivery retries recorded")
	}
	if authAuditDeliveryRecover.Load()-beforeRecovered != 2 {
		t.Fatalf("expected 2 delivery recoveries recorded")
	}
	if len(store.events) != 2 {
		t.Fatalf("expected 2 unique events persisted, got %d", len(store.events))
	}
}

func TestAuthAudit_FailedAuditNeverBlocksLogoutRevocation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "test-secret-key-with-sufficient-length-32"

	revoked := false
	authSvc := &logoutContractAuthService{
		cookieRevoker: func(_ context.Context, rawRefresh string) (*auth.RevokedSession, error) {
			if rawRefresh == "raw-refresh-token" {
				revoked = true
			}
			return &auth.RevokedSession{UserID: uuid.New(), FamilyID: uuid.New()}, nil
		},
	}

	outbox, _ := NewAuthAuditDurableOutbox("")
	h := &Handlers{Deps: Deps{
		AppEnv:          "development",
		JWTSecret:       secret,
		Auth:            authSvc,
		AuthAudit:       &failingAuthAuditStore{failErr: errors.New("audit db down")},
		AuthAuditOutbox: outbox,
	}}

	r := gin.New()
	r.POST("/api/auth/logout", h.AuthLogout)

	req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: RefreshCookieName, Value: "raw-refresh-token"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected logout 200 even when audit DB fails, got %d: %s", w.Code, w.Body.String())
	}
	if !revoked {
		t.Fatal("expected session revocation to succeed despite audit DB failure")
	}
	if outbox.PendingCount() == 0 {
		t.Fatal("expected failed logout audit event to be buffered in durable outbox")
	}
}

func TestAuthAuditDurableOutbox_InitFailsOnUnwritablePath(t *testing.T) {
	blockerFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blockerFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker file: %v", err)
	}
	if _, err := NewAuthAuditDurableOutbox(filepath.Join(blockerFile, "spool.jsonl")); err == nil {
		t.Fatal("expected NewAuthAuditDurableOutbox to fail when parent path is not a directory")
	}
}

func TestAuthAuditDurableOutbox_FlushPropagatesRewriteError(t *testing.T) {
	spoolPath := filepath.Join(t.TempDir(), "audit.jsonl")
	outbox, err := NewAuthAuditDurableOutbox(spoolPath)
	if err != nil {
		t.Fatalf("NewAuthAuditDurableOutbox error: %v", err)
	}
	if err := outbox.Enqueue(postgres.AuthAuditEvent{ID: uuid.New(), EventType: "auth.login", Outcome: "success"}); err != nil {
		t.Fatalf("Enqueue 1 error: %v", err)
	}
	if err := outbox.Enqueue(postgres.AuthAuditEvent{ID: uuid.New(), EventType: "auth.logout", Outcome: "success"}); err != nil {
		t.Fatalf("Enqueue 2 error: %v", err)
	}

	// Block tmpPath creation with a directory so rewriteSpoolLocked fails when rewriting remaining event.
	if err := os.Mkdir(spoolPath+".tmp", 0o700); err != nil {
		t.Fatalf("mkdir blocker: %v", err)
	}

	store := &failingAuthAuditStore{failOnCall: 2, failErr: errors.New("db interrupted")}
	recovered, flushErr := outbox.Flush(context.Background(), store)
	if recovered != 1 {
		t.Fatalf("expected 1 recovered event before DB error, got %d", recovered)
	}
	if flushErr == nil || !strings.Contains(flushErr.Error(), "rewrite spool") {
		t.Fatalf("expected flush error to surface rewrite spool failure, got: %v", flushErr)
	}
}

func TestAuthAuditDurableOutbox_FlushRejectsSymlinkTmpPath(t *testing.T) {
	tmp := t.TempDir()
	spoolPath := filepath.Join(tmp, "audit.jsonl")
	outbox, err := NewAuthAuditDurableOutbox(spoolPath)
	if err != nil {
		t.Fatalf("NewAuthAuditDurableOutbox error: %v", err)
	}
	if err := outbox.Enqueue(postgres.AuthAuditEvent{ID: uuid.New(), EventType: "auth.login", Outcome: "success"}); err != nil {
		t.Fatalf("Enqueue 1 error: %v", err)
	}
	if err := outbox.Enqueue(postgres.AuthAuditEvent{ID: uuid.New(), EventType: "auth.logout", Outcome: "success"}); err != nil {
		t.Fatalf("Enqueue 2 error: %v", err)
	}

	target := filepath.Join(tmp, "victim.txt")
	if err := os.WriteFile(target, []byte("untouched"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Symlink(target, spoolPath+".tmp"); err != nil {
		t.Skipf("symlink creation unavailable in this environment: %v", err)
	}

	store := &failingAuthAuditStore{failOnCall: 2, failErr: errors.New("db interrupted")}
	recovered, flushErr := outbox.Flush(context.Background(), store)
	if recovered != 1 {
		t.Fatalf("expected 1 recovered event before DB error, got %d", recovered)
	}
	if flushErr == nil || !strings.Contains(flushErr.Error(), "rewrite spool") {
		t.Fatalf("expected flush error to reject symlink tmpPath, got: %v", flushErr)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read victim target: %v", err)
	}
	if string(got) != "untouched" {
		t.Fatalf("victim symlink target was modified: %q", string(got))
	}
}

func TestAuthAuditDurableOutbox_InitNormalizesSpoolPath(t *testing.T) {
	tmp := t.TempDir()
	unclean := filepath.Join(tmp, "sub", "..", "audit.jsonl")
	outbox, err := NewAuthAuditDurableOutbox(unclean)
	if err != nil {
		t.Fatalf("NewAuthAuditDurableOutbox error: %v", err)
	}
	want := filepath.Clean(filepath.Join(tmp, "audit.jsonl"))
	if outbox.spoolPath != want {
		t.Fatalf("spoolPath = %q, want %q", outbox.spoolPath, want)
	}
}

func TestNewRouter_RequiresAuthAuditOutboxInStagingAndProd(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, env := range []string{"staging", "production"} {
		t.Run(env, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("expected NewRouter to panic in %s when AuthAuditOutbox is nil", env)
				}
				if !strings.Contains(r.(string), "AuthAuditOutbox") {
					t.Fatalf("expected panic about AuthAuditOutbox, got: %v", r)
				}
			}()
			NewRouter(Deps{
				AppEnv:        env,
				Pool:          &pgxpool.Pool{},
				AuthAudit:     &failingAuthAuditStore{},
				AuthAuditHMAC: strings.Repeat("a", 32),
			})
		})
	}
}

func TestAuthAuditDurableOutbox_RejectsDirectoryAndSymlink(t *testing.T) {
	t.Run("rejects directory as spool path", func(t *testing.T) {
		dirPath := filepath.Join(t.TempDir(), "spool-as-dir")
		if err := os.Mkdir(dirPath, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if _, err := NewAuthAuditDurableOutbox(dirPath); err == nil {
			t.Fatal("expected error when spoolPath is a directory")
		}
	})

	t.Run("rejects symlink as spool path", func(t *testing.T) {
		tmp := t.TempDir()
		target := filepath.Join(tmp, "target.jsonl")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatalf("write target: %v", err)
		}
		link := filepath.Join(tmp, "link.jsonl")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink creation unavailable in this environment: %v", err)
		}
		if _, err := NewAuthAuditDurableOutbox(link); err == nil {
			t.Fatal("expected error when spoolPath is a symlink")
		}
	})
}

func TestAuthAuditPolicy_TotalLossBehavior(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "audit-total-loss-test-secret-32bytes"

	uid := uuid.New()

	brokenOutbox := func(t *testing.T) *AuthAuditDurableOutbox {
		t.Helper()
		p := filepath.Join(t.TempDir(), "audit.jsonl")
		o, err := NewAuthAuditDurableOutbox(p)
		if err != nil {
			t.Fatalf("NewAuthAuditDurableOutbox: %v", err)
		}
		_ = os.Remove(p)
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatalf("mkdir blocker: %v", err)
		}
		return o
	}

	t.Run("AuditRequired fails closed with 503 and increments total_loss metric", func(t *testing.T) {
		before := authAuditTotalLoss.Load()
		h := &Handlers{Deps: Deps{
			AppEnv:          "staging",
			JWTSecret:       secret,
			AuthAudit:       &failingAuthAuditStore{failErr: errors.New("db down")},
			AuthAuditOutbox: brokenOutbox(t),
		}}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/auth/refresh", nil)

		err := h.recordAuthAuditWithPolicy(c, postgres.AuthAuditEvent{
			EventType: "auth.refresh",
			Outcome:   "success",
			ActorID:   &uid,
		}, AuditRequired)
		if !errors.Is(err, ErrAuthAuditUnavailable) {
			t.Fatalf("want ErrAuthAuditUnavailable, got %v", err)
		}
		if authAuditTotalLoss.Load() != before+1 {
			t.Fatalf("expected authAuditTotalLoss to increment by 1")
		}
	})

	t.Run("logout completes revocation even when both audit DB and spool fail", func(t *testing.T) {
		before := authAuditTotalLoss.Load()
		revoked := false
		authSvc := &logoutContractAuthService{
			cookieRevoker: func(_ context.Context, rawRefresh string) (*auth.RevokedSession, error) {
				revoked = rawRefresh == "raw-refresh"
				return &auth.RevokedSession{UserID: uuid.New(), FamilyID: uuid.New()}, nil
			},
		}
		h := &Handlers{Deps: Deps{
			AppEnv:          "staging",
			JWTSecret:       secret,
			Auth:            authSvc,
			AuthAudit:       &failingAuthAuditStore{failErr: errors.New("db down")},
			AuthAuditOutbox: brokenOutbox(t),
		}}
		r := gin.New()
		r.POST("/api/auth/logout", h.AuthLogout)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
		req.AddCookie(&http.Cookie{Name: RefreshCookieName, Value: "raw-refresh"})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected logout 200 even on total audit loss, got %d body=%s", w.Code, w.Body.String())
		}
		if !revoked {
			t.Fatal("expected session revocation to succeed")
		}
		if authAuditTotalLoss.Load() != before+1 {
			t.Fatalf("expected authAuditTotalLoss to increment by 1")
		}
	})

	t.Run("healthz returns 503 in staging when Audit infrastructure or readiness is nil", func(t *testing.T) {
		r := gin.New()
		r.GET("/healthz", healthHandler(Deps{AppEnv: "staging"}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("want 503 when audit deps nil, got %d", w.Code)
		}

		outbox, _ := NewAuthAuditDurableOutbox("")
		r2 := gin.New()
		r2.GET("/healthz", healthHandler(Deps{
			AppEnv:          "staging",
			AuthAudit:       &failingAuthAuditStore{},
			AuthAuditOutbox: outbox,
		}))
		w2 := httptest.NewRecorder()
		r2.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if w2.Code != http.StatusServiceUnavailable {
			t.Fatalf("want 503 when AuthAuditReadiness is nil in staging, got %d", w2.Code)
		}
	})

	t.Run("F-07D2: NewRouter panics in staging and production when AuthAuditReadiness is nil", func(t *testing.T) {
		outbox, _ := NewAuthAuditDurableOutbox("")
		for _, env := range []string{"staging", "production"} {
			t.Run(env, func(t *testing.T) {
				defer func() {
					r := recover()
					if r == nil {
						t.Fatalf("expected NewRouter to panic in %s when AuthAuditReadiness is nil", env)
					}
					if !strings.Contains(r.(string), "AuthAuditReadiness") {
						t.Fatalf("expected panic about AuthAuditReadiness, got: %v", r)
					}
				}()
				NewRouter(Deps{
					AppEnv:          env,
					Pool:            &pgxpool.Pool{},
					AuthAudit:       &failingAuthAuditStore{},
					AuthAuditOutbox: outbox,
					AuthAuditHMAC:   strings.Repeat("a", 32),
				})
			})
		}
	})
}

type receiptAuditStore struct {
	*failingAuthAuditStore
	receipts map[uuid.UUID]bool
}

func (s *receiptAuditStore) HasSpoolReceipt(_ context.Context, id uuid.UUID) (bool, error) {
	return s.receipts[id], nil
}

func (s *receiptAuditStore) DeleteSpoolReceipt(_ context.Context, id uuid.UUID) error {
	delete(s.receipts, id)
	return nil
}

func TestAuthAuditReadiness_And_PreparedSpoolProtocol(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("F-07D: readiness degrades on total loss, recovers on DB/spool success, and preserves cumulative loss", func(t *testing.T) {
		readiness := auth.NewAuditReadinessTracker()
		spoolPath := filepath.Join(t.TempDir(), "audit.jsonl")
		outbox, err := NewAuthAuditDurableOutbox(spoolPath)
		if err != nil {
			t.Fatalf("NewAuthAuditDurableOutbox: %v", err)
		}
		outbox.SetReadiness(readiness)

		r := gin.New()
		r.GET("/healthz", healthHandler(Deps{
			AppEnv:             "staging",
			AuthAudit:          &failingAuthAuditStore{},
			AuthAuditOutbox:    outbox,
			AuthAuditReadiness: readiness,
		}))

		// Healthy initially -> 200
		w1 := httptest.NewRecorder()
		r.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if w1.Code != http.StatusOK {
			t.Fatalf("initial /healthz: want 200, got %d", w1.Code)
		}

		// Break spool so total loss occurs
		_ = os.Remove(spoolPath)
		_ = os.Mkdir(spoolPath, 0o700)
		h := &Handlers{Deps: Deps{
			AppEnv:             "staging",
			AuthAudit:          &failingAuthAuditStore{failErr: errors.New("db down")},
			AuthAuditOutbox:    outbox,
			AuthAuditReadiness: readiness,
		}}
		beforeLoss := authAuditTotalLoss.Load()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/api/auth/refresh", nil)
		if err := h.recordAuthAuditWithPolicy(c, postgres.AuthAuditEvent{EventType: "auth.refresh", Outcome: "success"}, AuditRequired); !errors.Is(err, ErrAuthAuditUnavailable) {
			t.Fatalf("want ErrAuthAuditUnavailable, got %v", err)
		}

		// Degraded -> /healthz 503
		w2 := httptest.NewRecorder()
		r.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if w2.Code != http.StatusServiceUnavailable {
			t.Fatalf("degraded /healthz: want 503, got %d body=%s", w2.Code, w2.Body.String())
		}

		// Subsequent DB write succeeds -> recovers to 200 while total loss counter stays nonzero
		h.AuthAudit = &failingAuthAuditStore{}
		if err := h.recordAuthAuditWithPolicy(c, postgres.AuthAuditEvent{EventType: "auth.refresh", Outcome: "success"}, AuditRequired); err != nil {
			t.Fatalf("expected recovery DB write to succeed, got %v", err)
		}
		w3 := httptest.NewRecorder()
		r.ServeHTTP(w3, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if w3.Code != http.StatusOK {
			t.Fatalf("recovered /healthz: want 200, got %d", w3.Code)
		}
		if authAuditTotalLoss.Load() <= beforeLoss {
			t.Fatal("expected cumulative total loss counter to remain nonzero after recovery")
		}
		if readiness.Recoveries() == 0 {
			t.Fatal("expected recovery counter to increment")
		}
	})

	t.Run("F-07A/C: prepared spool replays only events with committed receipts and discards expired orphans", func(t *testing.T) {
		spoolPath := filepath.Join(t.TempDir(), "prepared.jsonl")
		outbox, err := NewAuthAuditDurableOutbox(spoolPath)
		if err != nil {
			t.Fatalf("NewAuthAuditDurableOutbox: %v", err)
		}
		outbox.SetOrphanGrace(10 * time.Millisecond)

		committedID := uuid.New()
		orphanID := uuid.New()
		if _, err := outbox.Prepare(postgres.AuthAuditEvent{ID: committedID, EventType: "auth.login", Outcome: "success"}); err != nil {
			t.Fatalf("Prepare committed: %v", err)
		}
		if _, err := outbox.Prepare(postgres.AuthAuditEvent{ID: orphanID, EventType: "auth.mfa.verify", Outcome: "success"}); err != nil {
			t.Fatalf("Prepare orphan: %v", err)
		}

		time.Sleep(25 * time.Millisecond)

		store := &receiptAuditStore{
			failingAuthAuditStore: &failingAuthAuditStore{},
			receipts:              map[uuid.UUID]bool{committedID: true},
		}
		recovered, err := outbox.Flush(context.Background(), store)
		if err != nil {
			t.Fatalf("Flush error: %v", err)
		}
		if recovered != 1 {
			t.Fatalf("expected 1 recovered committed event, got %d", recovered)
		}
		if _, ok := store.events[committedID]; !ok {
			t.Fatal("expected committed prepared event to be replayed")
		}
		if _, ok := store.events[orphanID]; ok {
			t.Fatal("expected orphaned prepared event NOT to be replayed")
		}
		if store.receipts[committedID] {
			t.Fatal("expected reconciled receipt to be deleted")
		}
		if outbox.PendingCount() != 0 {
			t.Fatalf("expected 0 pending events after flush/orphan cleanup, got %d", outbox.PendingCount())
		}
	})
}
