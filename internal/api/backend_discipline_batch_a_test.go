package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

type batchAPropStore struct {
	PropertyStore
	props  map[uuid.UUID]*domain.Property
	owners map[string]bool // key: propID:userID
	getErr error
	ownErr error
}

func (s *batchAPropStore) GetByID(_ context.Context, id uuid.UUID) (*domain.Property, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.props[id], nil
}
func (s *batchAPropStore) GetBySlug(_ context.Context, _ string) (*domain.Property, error) {
	return nil, nil
}
func (s *batchAPropStore) GetByOwnerUserID(_ context.Context, _ uuid.UUID) (*domain.Property, error) {
	return nil, nil
}
func (s *batchAPropStore) ListByOwnerUserID(_ context.Context, _ uuid.UUID) ([]domain.Property, error) {
	return nil, nil
}
func (s *batchAPropStore) IsOwner(_ context.Context, propID, userID uuid.UUID) (bool, error) {
	if s.ownErr != nil {
		return false, s.ownErr
	}
	return s.owners[propID.String()+":"+userID.String()], nil
}
func (s *batchAPropStore) ListActivePropertyIDs(_ context.Context) ([]uuid.UUID, error) {
	return nil, nil
}
func (s *batchAPropStore) Update(_ context.Context, _ *domain.Property) error { return nil }
func (s *batchAPropStore) UpdateBillingSettings(_ context.Context, _ uuid.UUID, _ int, _ int64, _ int) error {
	return nil
}

type batchAUserStore struct {
	UserStore
	users          map[uuid.UUID]*domain.User
	lastScopedProp uuid.UUID
}

func (s *batchAUserStore) GetByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	return s.users[id], nil
}
func (s *batchAUserStore) GetByPhone(_ context.Context, _ string) (*domain.User, error) {
	return nil, nil
}
func (s *batchAUserStore) GetByEmail(_ context.Context, _ string) (*domain.User, error) {
	return nil, nil
}
func (s *batchAUserStore) GetByFirebaseUID(_ context.Context, _ string) (*domain.User, error) {
	return nil, nil
}
func (s *batchAUserStore) Create(_ context.Context, u *domain.User) error {
	s.users[u.ID] = u
	return nil
}
func (s *batchAUserStore) Update(_ context.Context, _ *domain.User) error { return nil }
func (s *batchAUserStore) ListByPropertyAndRole(ctx context.Context, _ uuid.UUID, _ string) ([]domain.User, error) {
	if pid, ok := requestscope.PropertyIDFromContext(ctx); ok {
		s.lastScopedProp = pid
	}
	return nil, nil
}
func (s *batchAUserStore) IncrementTokenVersion(_ context.Context, _ uuid.UUID) error { return nil }
func (s *batchAUserStore) SetDisabled(_ context.Context, _ uuid.UUID, _ bool) error   { return nil }

func TestOwnerCreateManager_BodyPropertyID_RejectsLegacyPhoneBypass(t *testing.T) {
	gin.SetMode(gin.TestMode)

	ownerID := uuid.New()
	propA := uuid.New()
	propB := uuid.New()

	// Former owner has matching legacy OwnerPhone/OwnerEmail on propB,
	// but is NOT in property_owners (IsOwner returns false).
	propStore := &batchAPropStore{
		props: map[uuid.UUID]*domain.Property{
			propA: {ID: propA, Name: "Prop A", OwnerPhone: "+919999999999", OwnerEmail: "former@example.com"},
			propB: {ID: propB, Name: "Prop B", OwnerPhone: "+919999999999", OwnerEmail: "former@example.com"},
		},
		owners: map[string]bool{
			propA.String() + ":" + ownerID.String(): true,
			// propB intentionally NOT owned in property_owners
		},
	}
	userStore := &batchAUserStore{
		users: map[uuid.UUID]*domain.User{
			ownerID: {ID: ownerID, Role: domain.RoleOwner, Phone: "+919999999999", Email: "former@example.com"},
		},
	}

	h := &Handlers{
		Deps: Deps{
			PropertyStore: propStore,
			UserStore:     userStore,
		},
	}

	r := gin.New()
	r.POST("/owner/managers", func(c *gin.Context) {
		c.Set("claims", &auth.Claims{
			UserID:     ownerID,
			Role:       domain.RoleOwner,
			PropertyID: &propA,
		})
		c.Request = c.Request.WithContext(requestscope.WithPropertyID(c.Request.Context(), propA))
		h.OwnerCreateManager(c)
	})

	payload, _ := json.Marshal(map[string]any{
		"property_id": propB.String(),
		"phone":       "+919876543210",
		"profile":     "front_desk",
	})
	req := httptest.NewRequest(http.MethodPost, "/owner/managers", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for legacy phone/email match not in property_owners, got %d: %s", w.Code, w.Body.String())
	}
}

func TestOwnerCreateManager_BodyPropertyID_AllowsCoOwnerAndUpdatesRequestScope(t *testing.T) {
	gin.SetMode(gin.TestMode)

	coOwnerID := uuid.New()
	propA := uuid.New()
	propB := uuid.New()

	// Co-owner IS in property_owners for propB, even though legacy OwnerPhone/Email belongs to someone else.
	propStore := &batchAPropStore{
		props: map[uuid.UUID]*domain.Property{
			propA: {ID: propA, Name: "Prop A", OwnerPhone: "+911111111111", OwnerEmail: "other@example.com"},
			propB: {ID: propB, Name: "Prop B", OwnerPhone: "+911111111111", OwnerEmail: "other@example.com"},
		},
		owners: map[string]bool{
			propA.String() + ":" + coOwnerID.String(): true,
			propB.String() + ":" + coOwnerID.String(): true,
		},
	}
	userStore := &batchAUserStore{
		users: map[uuid.UUID]*domain.User{
			coOwnerID: {ID: coOwnerID, Role: domain.RoleOwner, Phone: "+912222222222", Email: "coowner@example.com"},
		},
	}

	h := &Handlers{
		Deps: Deps{
			PropertyStore: propStore,
			UserStore:     userStore,
		},
	}

	var finalScopedProp uuid.UUID
	r := gin.New()
	r.POST("/owner/managers", func(c *gin.Context) {
		c.Set("claims", &auth.Claims{
			UserID:     coOwnerID,
			Role:       domain.RoleOwner,
			PropertyID: &propA,
		})
		c.Request = c.Request.WithContext(requestscope.WithPropertyID(c.Request.Context(), propA))
		h.OwnerCreateManager(c)
		if pid, ok := requestscope.PropertyIDFromContext(c.Request.Context()); ok {
			finalScopedProp = pid
		}
	})

	payload, _ := json.Marshal(map[string]any{
		"property_id": propB.String(),
		"phone":       "+919876543210",
		"profile":     "front_desk",
	})
	req := httptest.NewRequest(http.MethodPost, "/owner/managers", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code == http.StatusForbidden {
		t.Fatalf("expected co-owner in property_owners to be authorized for propB, got 403: %s", w.Body.String())
	}
	if finalScopedProp != propB {
		t.Fatalf("expected requestscope property ID to be updated to %s, got %s", propB, finalScopedProp)
	}
}

func TestGamificationClientErr_HidesInternalDBErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name           string
		err            error
		wantStatus     int
		wantNoLeakText string
	}{
		{
			name:           "pgconn error maps to 500 without SQL details",
			err:            &pgconn.PgError{Code: "42P01", Message: "relation secret_table does not exist"},
			wantStatus:     http.StatusInternalServerError,
			wantNoLeakText: "secret_table",
		},
		{
			name:           "context deadline exceeded maps to 500",
			err:            context.DeadlineExceeded,
			wantStatus:     http.StatusInternalServerError,
			wantNoLeakText: "deadline",
		},
		{
			name:       "user-facing constraint error stays 400",
			err:        errors.New("reward already redeemed"),
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/test", nil)

			respondErr(c, gamificationClientErr(http.StatusBadRequest, tc.err))

			if w.Code != tc.wantStatus {
				t.Fatalf("got status %d, want %d (body: %s)", w.Code, tc.wantStatus, w.Body.String())
			}
			if tc.wantNoLeakText != "" && strings.Contains(w.Body.String(), tc.wantNoLeakText) {
				t.Fatalf("response leaked internal error detail %q: %s", tc.wantNoLeakText, w.Body.String())
			}
		})
	}
}
