package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type c204AuditOwnedAuthStub struct {
	stubAuthService
	rotateErr error
}

func (s *c204AuditOwnedAuthStub) AtomicAuditEnabled() bool { return true }

func (s *c204AuditOwnedAuthStub) RotateRefreshTokenWithClient(context.Context, string, string, string) (string, string, *domain.User, error) {
	return "", "", nil, s.rotateErr
}

type c204RecordingAuditStore struct {
	err    error
	events []postgres.AuthAuditEvent
}

func (s *c204RecordingAuditStore) Record(_ context.Context, ev postgres.AuthAuditEvent) error {
	if s.err != nil {
		return s.err
	}
	s.events = append(s.events, ev)
	return nil
}

func TestC2_04_ReplayAuditLostErrorIsDurableAndDeduplicated(t *testing.T) {
	gin.SetMode(gin.TestMode)

	userID := uuid.New()
	familyID := uuid.New()
	eventID := uuid.New()
	lostErr := &postgres.ReplayAuditLostError{
		Event: postgres.AuthAuditEvent{
			ID:              eventID,
			EventType:       "auth.refresh_replay",
			Outcome:         "blocked",
			ReasonCode:      "replay_detected",
			ActorID:         &userID,
			SubjectUserID:   &userID,
			SessionFamilyID: &familyID,
			AuthMethod:      "refresh",
		},
		Err: errors.New("simulated savepoint write failure"),
	}

	if !errors.Is(lostErr, auth.ErrReplayDetected) {
		t.Fatalf("expected errors.Is(lostErr, auth.ErrReplayDetected) == true")
	}

	t.Run("savepoint audit failure falls back to durable disk spool and recovers after restart", func(t *testing.T) {
		spoolPath := filepath.Join(t.TempDir(), "replay_audit.jsonl")
		outbox, err := NewAuthAuditDurableOutbox(spoolPath)
		if err != nil {
			t.Fatalf("new outbox: %v", err)
		}
		store := &c204RecordingAuditStore{err: errors.New("db temporarily down")}
		h := &Handlers{Deps: Deps{
			AppEnv:          "test",
			Auth:            &c204AuditOwnedAuthStub{rotateErr: lostErr},
			AuthAudit:       store,
			AuthAuditOutbox: outbox,
		}}

		r := gin.New()
		r.POST("/api/auth/refresh", h.AuthRefresh)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/refresh", nil)
		req.AddCookie(&http.Cookie{Name: RefreshCookieName, Value: "replayed-refresh-token"})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 when replay detected despite audit failure, got %d (body=%s)", w.Code, w.Body.String())
		}
		if outbox.PendingCount() != 1 {
			t.Fatalf("expected 1 durably spooled replay event, got %d", outbox.PendingCount())
		}

		// Simulate process restart by reloading the outbox from disk.
		restarted, err := NewAuthAuditDurableOutbox(spoolPath)
		if err != nil {
			t.Fatalf("reload outbox after restart: %v", err)
		}
		if restarted.PendingCount() != 1 {
			t.Fatalf("expected 1 pending event after restart, got %d", restarted.PendingCount())
		}

		// Database recovers; flush must deliver the exact event once with preserved IDs.
		store.err = nil
		flushed, err := restarted.Flush(context.Background(), store)
		if err != nil {
			t.Fatalf("flush recovered event: %v", err)
		}
		if flushed != 1 || restarted.PendingCount() != 0 {
			t.Fatalf("expected flushed=1 pending=0, got flushed=%d pending=%d", flushed, restarted.PendingCount())
		}
		if len(store.events) != 1 {
			t.Fatalf("expected 1 recorded audit event, got %d", len(store.events))
		}
		got := store.events[0]
		if got.ID != eventID || got.EventType != "auth.refresh_replay" {
			t.Fatalf("unexpected recovered event: %+v", got)
		}
		if got.SessionFamilyID == nil || *got.SessionFamilyID != familyID || got.ActorID == nil || *got.ActorID != userID {
			t.Fatalf("lost actor/family attribution on recovery: %+v", got)
		}
	})

	t.Run("successful savepoint audit does not duplicate event in outbox", func(t *testing.T) {
		outbox, err := NewAuthAuditDurableOutbox("")
		if err != nil {
			t.Fatalf("new memory outbox: %v", err)
		}
		store := &c204RecordingAuditStore{}
		h := &Handlers{Deps: Deps{
			AppEnv:          "test",
			Auth:            &c204AuditOwnedAuthStub{rotateErr: auth.ErrReplayDetected},
			AuthAudit:       store,
			AuthAuditOutbox: outbox,
		}}

		r := gin.New()
		r.POST("/api/auth/refresh", h.AuthRefresh)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/refresh", nil)
		req.AddCookie(&http.Cookie{Name: RefreshCookieName, Value: "replayed-refresh-token"})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %d", w.Code)
		}
		// Non-*auth.Service stubs delegate fallback recording to the handler (1 recorded, 0 spooled).
		if len(store.events) != 1 || outbox.PendingCount() != 0 {
			t.Fatalf("expected handler fallback to record exactly 1 event with 0 spooled (recorded=%d spooled=%d)", len(store.events), outbox.PendingCount())
		}
	})

	t.Run("spool write failure degrades readiness tracker", func(t *testing.T) {
		// Point spoolPath at an existing directory so Enqueue fails with a real filesystem error.
		badSpoolDir := t.TempDir()
		outbox := &AuthAuditDurableOutbox{spoolPath: badSpoolDir}
		readiness := auth.NewAuditReadinessTracker()
		store := &c204RecordingAuditStore{err: errors.New("db temporarily down")}
		h := &Handlers{Deps: Deps{
			AppEnv:             "test",
			Auth:               &c204AuditOwnedAuthStub{rotateErr: lostErr},
			AuthAudit:          store,
			AuthAuditOutbox:    outbox,
			AuthAuditReadiness: readiness,
		}}

		r := gin.New()
		r.POST("/api/auth/refresh", h.AuthRefresh)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/refresh", nil)
		req.AddCookie(&http.Cookie{Name: RefreshCookieName, Value: "replayed-refresh-token"})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 when replay detected despite total audit failure, got %d (body=%s)", w.Code, w.Body.String())
		}
		snap := readiness.Snapshot()
		if snap.Healthy {
			t.Fatalf("expected audit readiness to be degraded after DB+spool failure, got healthy=true")
		}
		if snap.Reason != "total_audit_loss" {
			t.Fatalf("expected degraded reason total_audit_loss, got %q", snap.Reason)
		}
	})
}
