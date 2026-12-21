package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/finance"
)

// scopeTestPropertyStore is a fixed in-memory PropertyStore.
type scopeTestPropertyStore struct {
	props      map[uuid.UUID]*domain.Property
	owners     map[uuid.UUID]map[uuid.UUID]bool
	isOwnerErr error
}

func (s *scopeTestPropertyStore) IsOwner(_ context.Context, propertyID, userID uuid.UUID) (bool, error) {
	if s.isOwnerErr != nil {
		return false, s.isOwnerErr
	}
	if s.owners == nil {
		return false, nil
	}
	return s.owners[propertyID][userID], nil
}

func (s *scopeTestPropertyStore) CreateWithOwner(_ context.Context, p *domain.Property, ownerUserID uuid.UUID) error {
	if p.ID == uuid.Nil {
		p.ID = uuid.New()
	}
	if s.props == nil {
		s.props = make(map[uuid.UUID]*domain.Property)
	}
	cp := *p
	s.props[p.ID] = &cp
	if s.owners == nil {
		s.owners = make(map[uuid.UUID]map[uuid.UUID]bool)
	}
	if s.owners[p.ID] == nil {
		s.owners[p.ID] = make(map[uuid.UUID]bool)
	}
	s.owners[p.ID][ownerUserID] = true
	return nil
}

func (s *scopeTestPropertyStore) GetByID(_ context.Context, id uuid.UUID) (*domain.Property, error) {
	if p, ok := s.props[id]; ok {
		cp := *p
		return &cp, nil
	}
	return nil, errors.New("property not found")
}
func (s *scopeTestPropertyStore) List(_ context.Context) ([]domain.Property, error) {
	out := make([]domain.Property, 0, len(s.props))
	for _, p := range s.props {
		out = append(out, *p)
	}
	return out, nil
}
func (s *scopeTestPropertyStore) GetByOwnerPhone(_ context.Context, _ string) (*domain.Property, error) {
	return nil, errors.New("not found")
}
func (s *scopeTestPropertyStore) GetByInviteCode(_ context.Context, _ string) (*domain.Property, error) {
	return nil, errors.New("not found")
}
func (s *scopeTestPropertyStore) Create(_ context.Context, _ *domain.Property) error { return nil }

// scopeTestUserStore is a fixed in-memory UserStore.
type scopeTestUserStore struct {
	users map[uuid.UUID]*domain.User
}

func (s *scopeTestUserStore) Create(_ context.Context, _ *domain.User) error { return nil }
func (s *scopeTestUserStore) GetByPhone(_ context.Context, _ string) (*domain.User, error) {
	return nil, errors.New("not found")
}
func (s *scopeTestUserStore) GetByPropertyAndRole(_ context.Context, pid uuid.UUID, role domain.Role) ([]domain.User, error) {
	var out []domain.User
	for _, u := range s.users {
		if u.PropertyID != nil && *u.PropertyID == pid && u.Role == role {
			out = append(out, *u)
		}
	}
	return out, nil
}
func (s *scopeTestUserStore) GetByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	if u, ok := s.users[id]; ok {
		cp := *u
		return &cp, nil
	}
	return nil, errors.New("user not found")
}
func (s *scopeTestUserStore) SetPropertyID(_ context.Context, _, _ uuid.UUID) error      { return nil }
func (s *scopeTestUserStore) IncrementTokenVersion(_ context.Context, _ uuid.UUID) error { return nil }

// seedForeignExpense inserts one expense that belongs to propertyID and returns its ID.
func seedForeignExpense(t *testing.T, store *finance.MemoryStore, propertyID uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	exp := &domain.Expense{
		ID:             id,
		PropertyID:     propertyID,
		IdempotencyKey: "scope-test-" + id.String(),
		AmountPaise:    123400,
	}
	if err := store.InsertExpense(context.Background(), exp); err != nil {
		t.Fatalf("seed expense: %v", err)
	}
	return id
}

// TestManagerRoutes_OwnerWithoutPropertyClaim_CannotReadForeignProperty is the
// regression test for the scope-binding authorization bug. An owner whose token
// carries no property_id must not be able to pick an arbitrary property with the
// X-Property-ID header and read that property's data through a manager route.
func TestManagerRoutes_OwnerWithoutPropertyClaim_CannotReadForeignProperty(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "test-secret-key-with-sufficient-length-32"

	victim := uuid.New()
	victimOwnerPhone := "+919000000002"
	attacker := &domain.User{ID: uuid.New(), Role: domain.RoleOwner, Phone: "+919000000001"} // no PropertyID

	memStore := finance.NewMemoryStore()
	victimExpense := seedForeignExpense(t, memStore, victim)

	deps := Deps{
		JWTSecret:      secret,
		Finance:        finance.NewService(memStore, nil),
		FinanceEnabled: true,
		PropertyStore: &scopeTestPropertyStore{props: map[uuid.UUID]*domain.Property{
			victim: {ID: victim, OwnerPhone: victimOwnerPhone},
		}},
		UserStore: &scopeTestUserStore{users: map[uuid.UUID]*domain.User{attacker.ID: attacker}},
	}
	router := NewRouter(deps)

	token, err := issueTestToken(secret, attacker)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/manager/finance/expenses", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Property-ID", victim.String())
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("owner without property claim read a foreign property via manager route: status %d, want 403 (body: %s)", w.Code, w.Body.String())
	}
	if body := w.Body.String(); strings.Contains(body, victimExpense.String()) {
		t.Fatalf("foreign expense %s leaked in response body: %s", victimExpense, body)
	}
}

// TestManagerRoutes_OwnerOfPropertyViaHeader_StillWorks is the positive
// counterpart: an owner without a property claim who genuinely owns the property
// named by X-Property-ID keeps access, now through the verified resolution path.
func TestManagerRoutes_OwnerOfPropertyViaHeader_StillWorks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "test-secret-key-with-sufficient-length-32"

	prop := uuid.New()
	owner := &domain.User{ID: uuid.New(), Role: domain.RoleOwner, Phone: "+919000000003"} // no PropertyID

	memStore := finance.NewMemoryStore()
	expID := seedForeignExpense(t, memStore, prop)

	deps := Deps{
		JWTSecret:      secret,
		Finance:        finance.NewService(memStore, nil),
		FinanceEnabled: true,
		PropertyStore: &scopeTestPropertyStore{
			props: map[uuid.UUID]*domain.Property{
				prop: {ID: prop, OwnerPhone: owner.Phone},
			},
			owners: map[uuid.UUID]map[uuid.UUID]bool{
				prop: {owner.ID: true},
			},
		},
		UserStore: &scopeTestUserStore{users: map[uuid.UUID]*domain.User{owner.ID: owner}},
	}
	router := NewRouter(deps)

	token, err := issueTestToken(secret, owner)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/manager/finance/expenses", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Property-ID", prop.String())
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("owner of property denied on manager route: status %d (body: %s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), expID.String()) {
		t.Fatalf("expected owned property's expense %s in response, got: %s", expID, w.Body.String())
	}
}

func TestResolveOwnerPropertyScope_AUTH03RegressionMatrix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "test-secret-key-with-sufficient-length-32"

	propA := uuid.New()
	propB := uuid.New()
	ownerA := &domain.User{ID: uuid.New(), Role: domain.RoleOwner, Phone: "+919000000010", PropertyID: &propA}
	ownerUnscoped := &domain.User{ID: uuid.New(), Role: domain.RoleOwner, Phone: "+919000000011"} // nil PropertyID

	memStore := finance.NewMemoryStore()
	expA := seedForeignExpense(t, memStore, propA)

	t.Run("existing PropertyID with nil PropertyStore fails closed 403", func(t *testing.T) {
		router := NewRouter(Deps{
			JWTSecret:      secret,
			Finance:        finance.NewService(memStore, nil),
			FinanceEnabled: true,
			PropertyStore:  nil,
			UserStore:      &scopeTestUserStore{users: map[uuid.UUID]*domain.User{ownerA.ID: ownerA}},
		})
		token, _ := issueTestToken(secret, ownerA)
		req := httptest.NewRequest(http.MethodGet, "/api/manager/finance/expenses", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 when PropertyStore is nil and claims.PropertyID is set, got %d: %s", w.Code, w.Body.String())
		}
	})

	t.Run("existing PropertyID with IsOwner DB error fails closed 503", func(t *testing.T) {
		router := NewRouter(Deps{
			JWTSecret:      secret,
			Finance:        finance.NewService(memStore, nil),
			FinanceEnabled: true,
			PropertyStore: &scopeTestPropertyStore{
				props:      map[uuid.UUID]*domain.Property{propA: {ID: propA}},
				owners:     map[uuid.UUID]map[uuid.UUID]bool{propA: {ownerA.ID: true}},
				isOwnerErr: errors.New("db unavailable"),
			},
			UserStore: &scopeTestUserStore{users: map[uuid.UUID]*domain.User{ownerA.ID: ownerA}},
		})
		token, _ := issueTestToken(secret, ownerA)
		req := httptest.NewRequest(http.MethodGet, "/api/manager/finance/expenses", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 on IsOwner DB error, got %d: %s", w.Code, w.Body.String())
		}
		if w.Header().Get("Retry-After") == "" {
			t.Fatalf("expected Retry-After header on 503 response")
		}
	})

	t.Run("existing PropertyID with non-owner fails closed 403 without X-Property-ID", func(t *testing.T) {
		router := NewRouter(Deps{
			JWTSecret:      secret,
			Finance:        finance.NewService(memStore, nil),
			FinanceEnabled: true,
			PropertyStore: &scopeTestPropertyStore{
				props:  map[uuid.UUID]*domain.Property{propA: {ID: propA}},
				owners: map[uuid.UUID]map[uuid.UUID]bool{},
			},
			UserStore: &scopeTestUserStore{users: map[uuid.UUID]*domain.User{ownerA.ID: ownerA}},
		})
		token, _ := issueTestToken(secret, ownerA)
		req := httptest.NewRequest(http.MethodGet, "/api/manager/finance/expenses", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for non-owner JWT PropertyID, got %d: %s", w.Code, w.Body.String())
		}
	})

	t.Run("existing PropertyID with verified owner succeeds without X-Property-ID", func(t *testing.T) {
		router := NewRouter(Deps{
			JWTSecret:      secret,
			Finance:        finance.NewService(memStore, nil),
			FinanceEnabled: true,
			PropertyStore: &scopeTestPropertyStore{
				props:  map[uuid.UUID]*domain.Property{propA: {ID: propA}},
				owners: map[uuid.UUID]map[uuid.UUID]bool{propA: {ownerA.ID: true}},
			},
			UserStore: &scopeTestUserStore{users: map[uuid.UUID]*domain.User{ownerA.ID: ownerA}},
		})
		token, _ := issueTestToken(secret, ownerA)
		req := httptest.NewRequest(http.MethodGet, "/api/manager/finance/expenses", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), expA.String()) {
			t.Fatalf("expected 200 with expense %s, got %d: %s", expA, w.Code, w.Body.String())
		}
	})

	t.Run("nil PropertyID without header continues unscoped to property listing and creation", func(t *testing.T) {
		store := &scopeTestPropertyStore{
			props: map[uuid.UUID]*domain.Property{
				propA: {ID: propA, Name: "Owned PG"},
				propB: {ID: propB, Name: "Foreign PG"},
			},
			owners: map[uuid.UUID]map[uuid.UUID]bool{
				propA: {ownerUnscoped.ID: true},
			},
		}
		router := NewRouter(Deps{
			JWTSecret:     secret,
			PropertyStore: store,
			UserStore:     &scopeTestUserStore{users: map[uuid.UUID]*domain.User{ownerUnscoped.ID: ownerUnscoped}},
		})
		token, _ := issueTestToken(secret, ownerUnscoped)

		// List returns only owned property
		reqList := httptest.NewRequest(http.MethodGet, "/api/owner/properties", nil)
		reqList.Header.Set("Authorization", "Bearer "+token)
		wList := httptest.NewRecorder()
		router.ServeHTTP(wList, reqList)
		if wList.Code != http.StatusOK {
			t.Fatalf("expected 200 on ListProperties, got %d: %s", wList.Code, wList.Body.String())
		}
		if !strings.Contains(wList.Body.String(), "Owned PG") || strings.Contains(wList.Body.String(), "Foreign PG") {
			t.Fatalf("ListProperties leaked foreign property or missed owned property: %s", wList.Body.String())
		}

		// Create establishes property_owners membership
		reqCreate := httptest.NewRequest(http.MethodPost, "/api/owner/properties", strings.NewReader(`{"name":"New PG"}`))
		reqCreate.Header.Set("Authorization", "Bearer "+token)
		reqCreate.Header.Set("Content-Type", "application/json")
		wCreate := httptest.NewRecorder()
		router.ServeHTTP(wCreate, reqCreate)
		if wCreate.Code != http.StatusCreated {
			t.Fatalf("expected 201 on CreateProperty, got %d: %s", wCreate.Code, wCreate.Body.String())
		}
		if len(store.owners) != 2 {
			t.Fatalf("expected owner membership created for new property, got owners map: %+v", store.owners)
		}
	})

	t.Run("nil PropertyID with nil PropertyStore returns 503 on ListProperties and CreateProperty", func(t *testing.T) {
		router := NewRouter(Deps{
			JWTSecret:     secret,
			PropertyStore: nil,
			UserStore:     &scopeTestUserStore{users: map[uuid.UUID]*domain.User{ownerUnscoped.ID: ownerUnscoped}},
		})
		token, _ := issueTestToken(secret, ownerUnscoped)

		reqList := httptest.NewRequest(http.MethodGet, "/api/owner/properties", nil)
		reqList.Header.Set("Authorization", "Bearer "+token)
		wList := httptest.NewRecorder()
		router.ServeHTTP(wList, reqList)
		if wList.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 on ListProperties with nil store, got %d: %s", wList.Code, wList.Body.String())
		}

		reqCreate := httptest.NewRequest(http.MethodPost, "/api/owner/properties", strings.NewReader(`{"name":"New PG"}`))
		reqCreate.Header.Set("Authorization", "Bearer "+token)
		reqCreate.Header.Set("Content-Type", "application/json")
		wCreate := httptest.NewRecorder()
		router.ServeHTTP(wCreate, reqCreate)
		if wCreate.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 on CreateProperty with nil store, got %d: %s", wCreate.Code, wCreate.Body.String())
		}
	})

	t.Run("nil PropertyID on property-scoped endpoint rejects missing scope", func(t *testing.T) {
		router := NewRouter(Deps{
			JWTSecret:      secret,
			Finance:        finance.NewService(memStore, nil),
			FinanceEnabled: true,
			PropertyStore: &scopeTestPropertyStore{
				props:  map[uuid.UUID]*domain.Property{propA: {ID: propA}},
				owners: map[uuid.UUID]map[uuid.UUID]bool{propA: {ownerUnscoped.ID: true}},
			},
			UserStore: &scopeTestUserStore{users: map[uuid.UUID]*domain.User{ownerUnscoped.ID: ownerUnscoped}},
		})
		token, _ := issueTestToken(secret, ownerUnscoped)
		req := httptest.NewRequest(http.MethodGet, "/api/manager/finance/expenses", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest && w.Code != http.StatusForbidden {
			t.Fatalf("expected 400 or 403 for unscoped owner on property-scoped endpoint, got %d: %s", w.Code, w.Body.String())
		}
	})
}
