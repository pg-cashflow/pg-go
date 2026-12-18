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
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type mockManagerUserStore struct {
	createdUsers   []*domain.User
	getByPhoneUser *domain.User
}

func (m *mockManagerUserStore) Create(_ context.Context, u *domain.User) error {
	m.createdUsers = append(m.createdUsers, u)
	return nil
}
func (m *mockManagerUserStore) GetByPhone(_ context.Context, _ string) (*domain.User, error) {
	if m.getByPhoneUser != nil {
		return m.getByPhoneUser, nil
	}
	return nil, domain.ErrNotFound
}
func (m *mockManagerUserStore) GetByID(_ context.Context, _ uuid.UUID) (*domain.User, error) {
	return nil, domain.ErrNotFound
}
func (m *mockManagerUserStore) GetByPropertyAndRole(_ context.Context, _ uuid.UUID, _ domain.Role) ([]domain.User, error) {
	return nil, nil
}
func (m *mockManagerUserStore) SetPropertyID(_ context.Context, _, _ uuid.UUID) error {
	return nil
}
func (m *mockManagerUserStore) IncrementTokenVersion(_ context.Context, _ uuid.UUID) error {
	return nil
}

func TestOwnerCreateManager_PhoneNormalization(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "test-secret-key-with-sufficient-length-32"
	propID := uuid.New()
	ownerID := uuid.New()

	ownerToken, err := issueTestToken(jwtSecret, &domain.User{
		ID:         ownerID,
		Role:       domain.RoleOwner,
		PropertyID: &propID,
	})
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	tests := []struct {
		name          string
		inputPhone    string
		inputEmail    string
		propertyID    string
		wantStatus    int
		wantNormPhone string
		wantEmail     string
		wantErrSubstr string
	}{
		{
			name:          "10-digit Indian phone gets normalized to +91",
			inputPhone:    "9876543210",
			propertyID:    propID.String(),
			wantStatus:    http.StatusOK,
			wantNormPhone: "+919876543210",
		},
		{
			name:          "11-digit phone with leading 0 gets normalized",
			inputPhone:    "09876543210",
			propertyID:    propID.String(),
			wantStatus:    http.StatusOK,
			wantNormPhone: "+919876543210",
		},
		{
			name:          "E.164 phone preserved",
			inputPhone:    "+919876543210",
			propertyID:    propID.String(),
			wantStatus:    http.StatusOK,
			wantNormPhone: "+919876543210",
		},
		{
			name:          "Valid optional email is stored",
			inputPhone:    "+919876543210",
			inputEmail:    "Manager@PGBooks.com",
			propertyID:    propID.String(),
			wantStatus:    http.StatusOK,
			wantNormPhone: "+919876543210",
			wantEmail:     "manager@pgbooks.com",
		},
		{
			name:          "Invalid email format rejected with 400",
			inputPhone:    "+919876543210",
			inputEmail:    "invalid-email",
			propertyID:    propID.String(),
			wantStatus:    http.StatusBadRequest,
			wantErrSubstr: "invalid email format",
		},
		{
			name:          "Malformed short phone rejected with 400",
			inputPhone:    "12345",
			propertyID:    propID.String(),
			wantStatus:    http.StatusBadRequest,
			wantErrSubstr: "invalid phone number format",
		},
		{
			name:          "Foreign property rejected with 403",
			inputPhone:    "9876543210",
			propertyID:    uuid.New().String(),
			wantStatus:    http.StatusForbidden,
			wantErrSubstr: "not authorized for this property",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &mockManagerUserStore{}
			router := gin.New()
			h := &Handlers{Deps: Deps{
				JWTSecret: jwtSecret,
				UserStore: store,
				PropertyStore: &scopeTestPropertyStore{
					props:  map[uuid.UUID]*domain.Property{propID: {ID: propID}},
					owners: map[uuid.UUID]map[uuid.UUID]bool{propID: {ownerID: true}},
				},
			}}

			// Mount route with owner auth
			owner := router.Group("/api/owner", auth.RequireOwner(jwtSecret, nil), h.ResolveOwnerPropertyScope())
			owner.POST("/managers", h.OwnerCreateManager)

			payload := map[string]any{
				"phone":       tt.inputPhone,
				"property_id": tt.propertyID,
			}
			if tt.inputEmail != "" {
				payload["email"] = tt.inputEmail
			}
			body, _ := json.Marshal(payload)
			req := httptest.NewRequest(http.MethodPost, "/api/owner/managers", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+ownerToken)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != tt.wantStatus {
				t.Fatalf("expected status %d, got %d body=%s", tt.wantStatus, w.Code, w.Body.String())
			}

			if tt.wantErrSubstr != "" && !strings.Contains(w.Body.String(), tt.wantErrSubstr) {
				t.Fatalf("expected error body to contain %q, got %s", tt.wantErrSubstr, w.Body.String())
			}

			if tt.wantNormPhone != "" {
				if len(store.createdUsers) != 1 {
					t.Fatalf("expected 1 user created, got %d", len(store.createdUsers))
				}
				if store.createdUsers[0].Phone != tt.wantNormPhone {
					t.Errorf("expected stored phone %q, got %q", tt.wantNormPhone, store.createdUsers[0].Phone)
				}
				if tt.wantEmail != "" && store.createdUsers[0].Email != tt.wantEmail {
					t.Errorf("expected stored email %q, got %q", tt.wantEmail, store.createdUsers[0].Email)
				}
			}
		})
	}
}

type mockFailingCapabilityStore struct {
	grantErr error
}

func (m *mockFailingCapabilityStore) HasActive(ctx context.Context, propertyID, userID uuid.UUID, capability string) (bool, error) {
	return false, nil
}
func (m *mockFailingCapabilityStore) ListActive(ctx context.Context, propertyID, userID uuid.UUID) ([]string, error) {
	return nil, nil
}
func (m *mockFailingCapabilityStore) Grant(ctx context.Context, propertyID, userID uuid.UUID, capability string, grantedBy uuid.UUID) error {
	return m.grantErr
}
func (m *mockFailingCapabilityStore) Revoke(ctx context.Context, propertyID, userID uuid.UUID, capability string) error {
	return nil
}
func (m *mockFailingCapabilityStore) RevokeAll(ctx context.Context, propertyID, userID uuid.UUID) error {
	return nil
}

func TestOwnerCreateManager_CapabilityGrantFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "test-secret-key-with-sufficient-length-32"
	propID := uuid.New()
	ownerID := uuid.New()

	ownerToken, err := issueTestToken(jwtSecret, &domain.User{
		ID:         ownerID,
		Role:       domain.RoleOwner,
		PropertyID: &propID,
	})
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	store := &mockManagerUserStore{}
	capStore := &mockFailingCapabilityStore{grantErr: errors.New("db insert grant failed")}
	router := gin.New()
	h := &Handlers{Deps: Deps{
		JWTSecret:       jwtSecret,
		UserStore:       store,
		CapabilityStore: capStore,
		PropertyStore: &scopeTestPropertyStore{
			props:  map[uuid.UUID]*domain.Property{propID: {ID: propID}},
			owners: map[uuid.UUID]map[uuid.UUID]bool{propID: {ownerID: true}},
		},
	}}

	owner := router.Group("/api/owner", auth.RequireOwner(jwtSecret, nil), h.ResolveOwnerPropertyScope())
	owner.POST("/managers", h.OwnerCreateManager)

	payload := map[string]any{
		"phone":       "9876543210",
		"property_id": propID.String(),
	}
	body, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/api/owner/managers", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+ownerToken)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected status 500 when capability grant fails, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestOwnerCreateManager_RoleAndPropertyProtection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "test-secret-key-with-sufficient-length-32"
	propID := uuid.New()
	otherPropID := uuid.New()

	ownerID := uuid.New()
	ownerToken, err := issueTestToken(jwtSecret, &domain.User{
		ID:         ownerID,
		Role:       domain.RoleOwner,
		PropertyID: &propID,
	})
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	t.Run("Existing tenant account returns 409 Conflict", func(t *testing.T) {
		tenantUser := &domain.User{
			ID:         uuid.New(),
			Phone:      "+919876543210",
			Role:       domain.RoleTenant,
			PropertyID: &propID,
		}
		store := &mockManagerUserStore{getByPhoneUser: tenantUser}
		capStore := &mockFailingCapabilityStore{}
		router := gin.New()
		h := &Handlers{Deps: Deps{
			JWTSecret:       jwtSecret,
			UserStore:       store,
			CapabilityStore: capStore,
			PropertyStore: &scopeTestPropertyStore{
				props:  map[uuid.UUID]*domain.Property{propID: {ID: propID}},
				owners: map[uuid.UUID]map[uuid.UUID]bool{propID: {ownerID: true}},
			},
		}}
		owner := router.Group("/api/owner", auth.RequireOwner(jwtSecret, nil), h.ResolveOwnerPropertyScope())
		owner.POST("/managers", h.OwnerCreateManager)

		payload := map[string]any{
			"phone":       "9876543210",
			"property_id": propID.String(),
		}
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/owner/managers", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+ownerToken)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)

		if w.Code != http.StatusConflict {
			t.Fatalf("expected status 409 for role mismatch, got %d body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "automatic conversion is denied") {
			t.Fatalf("expected error message to mention automatic conversion denied, got %s", w.Body.String())
		}
	})

	t.Run("Existing manager on different property returns 409 Conflict", func(t *testing.T) {
		otherMgr := &domain.User{
			ID:         uuid.New(),
			Phone:      "+919876543210",
			Role:       domain.RoleManager,
			PropertyID: &otherPropID,
		}
		store := &mockManagerUserStore{getByPhoneUser: otherMgr}
		capStore := &mockFailingCapabilityStore{}
		router := gin.New()
		h := &Handlers{Deps: Deps{
			JWTSecret:       jwtSecret,
			UserStore:       store,
			CapabilityStore: capStore,
			PropertyStore: &scopeTestPropertyStore{
				props:  map[uuid.UUID]*domain.Property{propID: {ID: propID}},
				owners: map[uuid.UUID]map[uuid.UUID]bool{propID: {ownerID: true}},
			},
		}}
		owner := router.Group("/api/owner", auth.RequireOwner(jwtSecret, nil), h.ResolveOwnerPropertyScope())
		owner.POST("/managers", h.OwnerCreateManager)

		payload := map[string]any{
			"phone":       "9876543210",
			"property_id": propID.String(),
		}
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/owner/managers", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+ownerToken)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)

		if w.Code != http.StatusConflict {
			t.Fatalf("expected status 409 for cross-property transfer, got %d body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "cross-property transfer is denied") {
			t.Fatalf("expected error message to mention cross-property transfer denied, got %s", w.Body.String())
		}
	})

	t.Run("Existing manager on same property returns 200 without re-granting", func(t *testing.T) {
		sameMgr := &domain.User{
			ID:         uuid.New(),
			Phone:      "+919876543210",
			Role:       domain.RoleManager,
			PropertyID: &propID,
		}
		store := &mockManagerUserStore{getByPhoneUser: sameMgr}
		// If grant is called, it would fail
		capStore := &mockFailingCapabilityStore{grantErr: errors.New("should not call grant for existing")}
		router := gin.New()
		h := &Handlers{Deps: Deps{
			JWTSecret:       jwtSecret,
			UserStore:       store,
			CapabilityStore: capStore,
			PropertyStore: &scopeTestPropertyStore{
				props:  map[uuid.UUID]*domain.Property{propID: {ID: propID}},
				owners: map[uuid.UUID]map[uuid.UUID]bool{propID: {ownerID: true}},
			},
		}}
		owner := router.Group("/api/owner", auth.RequireOwner(jwtSecret, nil), h.ResolveOwnerPropertyScope())
		owner.POST("/managers", h.OwnerCreateManager)

		payload := map[string]any{
			"phone":       "9876543210",
			"property_id": propID.String(),
		}
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/owner/managers", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+ownerToken)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected status 200 for existing manager on same property, got %d body=%s", w.Code, w.Body.String())
		}
	})
}
