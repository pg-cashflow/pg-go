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

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type auditTestAuthService struct {
	AuthService
	revokeSessionFn func(ctx context.Context, rawRefresh string) error
}

func (s *auditTestAuthService) RevokeSession(ctx context.Context, rawRefresh string) error {
	if s.revokeSessionFn != nil {
		return s.revokeSessionFn(ctx, rawRefresh)
	}
	return nil
}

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
	authSvc := &auditTestAuthService{
		revokeSessionFn: func(_ context.Context, rawRefresh string) error {
			if rawRefresh == "raw-refresh-token" {
				revoked = true
			}
			return nil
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
		authSvc := &auditTestAuthService{
			revokeSessionFn: func(_ context.Context, rawRefresh string) error {
				revoked = rawRefresh == "raw-refresh"
				return nil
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

	t.Run("healthz returns 503 in staging when Audit infrastructure is nil", func(t *testing.T) {
		r := gin.New()
		r.GET("/healthz", healthHandler(Deps{AppEnv: "staging"}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("want 503, got %d", w.Code)
		}
	})
}
