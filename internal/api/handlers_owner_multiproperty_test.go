package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type multiPropMemStore struct {
	props       map[uuid.UUID]*domain.Property
	owners      map[uuid.UUID]map[uuid.UUID]bool
	isOwnerErr  error
	addOwnerErr error
}

func newMultiPropMemStore() *multiPropMemStore {
	return &multiPropMemStore{
		props:  make(map[uuid.UUID]*domain.Property),
		owners: make(map[uuid.UUID]map[uuid.UUID]bool),
	}
}

func (m *multiPropMemStore) IsOwner(_ context.Context, propertyID, userID uuid.UUID) (bool, error) {
	if m.isOwnerErr != nil {
		return false, m.isOwnerErr
	}
	return m.owners[propertyID][userID], nil
}

func (m *multiPropMemStore) AddOwner(_ context.Context, propertyID, userID uuid.UUID) error {
	if m.addOwnerErr != nil {
		return m.addOwnerErr
	}
	if m.owners[propertyID] == nil {
		m.owners[propertyID] = make(map[uuid.UUID]bool)
	}
	m.owners[propertyID][userID] = true
	return nil
}

func (m *multiPropMemStore) CreateWithOwner(ctx context.Context, p *domain.Property, ownerUserID uuid.UUID) error {
	if err := m.Create(ctx, p); err != nil {
		return err
	}
	if err := m.AddOwner(ctx, p.ID, ownerUserID); err != nil {
		delete(m.props, p.ID)
		return err
	}
	return nil
}

func (m *multiPropMemStore) GetByID(_ context.Context, id uuid.UUID) (*domain.Property, error) {
	p, ok := m.props[id]
	if !ok {
		return nil, postgres.ErrPropertyNotFound
	}
	cp := *p
	return &cp, nil
}

func (m *multiPropMemStore) List(_ context.Context) ([]domain.Property, error) {
	out := make([]domain.Property, 0, len(m.props))
	for _, p := range m.props {
		out = append(out, *p)
	}
	return out, nil
}

func (m *multiPropMemStore) ListByOwnerUser(_ context.Context, userID uuid.UUID) ([]domain.Property, error) {
	var out []domain.Property
	for _, p := range m.props {
		if m.owners[p.ID][userID] {
			out = append(out, *p)
		}
	}
	return out, nil
}

func (m *multiPropMemStore) GetByOwnerPhone(_ context.Context, phone string) (*domain.Property, error) {
	for _, p := range m.props {
		if p.OwnerPhone == phone {
			cp := *p
			return &cp, nil
		}
	}
	return nil, postgres.ErrPropertyNotFound
}

func (m *multiPropMemStore) GetByInviteCode(_ context.Context, code string) (*domain.Property, error) {
	for _, p := range m.props {
		if p.InviteCode == code {
			cp := *p
			return &cp, nil
		}
	}
	return nil, postgres.ErrPropertyNotFound
}

func (m *multiPropMemStore) Create(_ context.Context, p *domain.Property) error {
	if p.ID == uuid.Nil {
		p.ID = uuid.New()
	}
	p.CreatedAt = time.Now().UTC()
	cp := *p
	m.props[p.ID] = &cp
	return nil
}

type multiPropUserStore struct {
	users map[uuid.UUID]*domain.User
}

func newMultiPropUserStore() *multiPropUserStore {
	return &multiPropUserStore{users: make(map[uuid.UUID]*domain.User)}
}

func (m *multiPropUserStore) Create(_ context.Context, u *domain.User) error {
	m.users[u.ID] = u
	return nil
}

var errTestUserNotFound = errors.New("user not found")

func (m *multiPropUserStore) GetByPhone(_ context.Context, phone string) (*domain.User, error) {
	for _, u := range m.users {
		if u.Phone == phone {
			return u, nil
		}
	}
	return nil, errTestUserNotFound
}

func (m *multiPropUserStore) GetByPropertyAndRole(_ context.Context, propID uuid.UUID, role domain.Role) ([]domain.User, error) {
	var out []domain.User
	for _, u := range m.users {
		if u.PropertyID != nil && *u.PropertyID == propID && u.Role == role {
			out = append(out, *u)
		}
	}
	return out, nil
}

func (m *multiPropUserStore) GetByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	u, ok := m.users[id]
	if !ok {
		return nil, errTestUserNotFound
	}
	return u, nil
}

func (m *multiPropUserStore) SetPropertyID(_ context.Context, userID, propertyID uuid.UUID) error {
	u, ok := m.users[userID]
	if !ok {
		return errTestUserNotFound
	}
	u.PropertyID = &propertyID
	return nil
}

func (m *multiPropUserStore) IncrementTokenVersion(_ context.Context, id uuid.UUID) error {
	u, ok := m.users[id]
	if !ok {
		return errTestUserNotFound
	}
	u.TokenVersion++
	return nil
}

func setupMultiPropRouter() (*gin.Engine, *Handlers, *domain.User, uuid.UUID, uuid.UUID, uuid.UUID) {
	gin.SetMode(gin.TestMode)
	propStore := newMultiPropMemStore()
	userStore := newMultiPropUserStore()

	ownerPhone := "+919876543210"
	ownerEmail := "owner@test.com"

	p1ID := uuid.New()
	prop1 := &domain.Property{
		ID:         p1ID,
		Name:       "Sunrise PG",
		OwnerPhone: ownerPhone,
		OwnerEmail: ownerEmail,
		OwnerName:  "Sun Owner",
	}
	_ = propStore.Create(context.Background(), prop1)

	p2ID := uuid.New()
	prop2 := &domain.Property{
		ID:         p2ID,
		Name:       "Sunset PG",
		OwnerPhone: ownerPhone,
		OwnerEmail: ownerEmail,
		OwnerName:  "Sun Owner",
	}
	_ = propStore.Create(context.Background(), prop2)

	p3ID := uuid.New()
	prop3 := &domain.Property{
		ID:         p3ID,
		Name:       "Other PG",
		OwnerPhone: "+911111111111",
		OwnerEmail: "other@test.com",
		OwnerName:  "Other Owner",
	}
	_ = propStore.Create(context.Background(), prop3)

	userID := uuid.New()
	user := &domain.User{
		ID:           userID,
		Phone:        ownerPhone,
		Email:        ownerEmail,
		Role:         domain.RoleOwner,
		PropertyID:   &p1ID,
		TokenVersion: 1,
	}
	_ = userStore.Create(context.Background(), user)
	_ = propStore.AddOwner(context.Background(), p1ID, userID)
	_ = propStore.AddOwner(context.Background(), p2ID, userID)

	jwtSecret := "test-secret-key-multi-property-test-32bytes"

	mockGam := &mockGamificationStore{}
	h := &Handlers{
		Deps: Deps{
			PropertyStore:     propStore,
			UserStore:         userStore,
			AuthUserRepo:      userStore,
			GamificationStore: mockGam,
		},
	}

	r := gin.New()
	owner := r.Group("/owner", auth.RequireOwner(jwtSecret, userStore), h.ResolveOwnerPropertyScope())
	{
		owner.GET("/properties", h.ListProperties)
		owner.POST("/properties", h.CreateProperty)
		owner.POST("/properties/:id/switch", h.OwnerSwitchProperty)
		owner.GET("/floors", h.OwnerListFloors)
		owner.POST("/floors/bulk", h.OwnerBulkGenerateFloorsRooms)
		owner.GET("/rooms", h.OwnerListRooms)
		owner.GET("/test-scope", func(c *gin.Context) {
			pid, ok := propertyIDFromClaims(c)
			if !ok {
				return
			}
			c.JSON(http.StatusOK, gin.H{"property_id": pid})
		})
	}

	return r, h, user, p1ID, p2ID, p3ID
}

func TestOwner_ListMultipleProperties(t *testing.T) {
	jwtSecret := "test-secret-key-multi-property-test-32bytes"
	r, _, user, p1ID, p2ID, p3ID := setupMultiPropRouter()

	token, err := issueTestToken(jwtSecret, user)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	req := httptest.NewRequest("GET", "/owner/properties", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Properties []domain.Property `json:"properties"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if len(resp.Properties) != 2 {
		t.Fatalf("expected 2 properties, got %d", len(resp.Properties))
	}

	ids := map[uuid.UUID]bool{}
	for _, p := range resp.Properties {
		ids[p.ID] = true
	}
	if !ids[p1ID] || !ids[p2ID] {
		t.Errorf("expected properties %s and %s, got %v", p1ID, p2ID, ids)
	}
	if ids[p3ID] {
		t.Errorf("unowned property %s should NOT be listed", p3ID)
	}
}

func TestOwner_PropertyScoping_XPropertyIDHeader(t *testing.T) {
	jwtSecret := "test-secret-key-multi-property-test-32bytes"
	r, _, user, p1ID, p2ID, p3ID := setupMultiPropRouter()

	token, err := issueTestToken(jwtSecret, user)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	// 1. Without header -> defaults to Primary (p1ID)
	reqDefault := httptest.NewRequest("GET", "/owner/test-scope", nil)
	reqDefault.Header.Set("Authorization", "Bearer "+token)
	wDefault := httptest.NewRecorder()
	r.ServeHTTP(wDefault, reqDefault)

	if wDefault.Code != http.StatusOK {
		t.Fatalf("default scope: expected 200, got %d", wDefault.Code)
	}
	var resDefault struct {
		PropertyID uuid.UUID `json:"property_id"`
	}
	_ = json.Unmarshal(wDefault.Body.Bytes(), &resDefault)
	if resDefault.PropertyID != p1ID {
		t.Errorf("default scope: got %s, want %s", resDefault.PropertyID, p1ID)
	}

	// 2. With X-Property-ID pointing to owned p2ID -> switches scope to p2ID
	reqP2 := httptest.NewRequest("GET", "/owner/test-scope", nil)
	reqP2.Header.Set("Authorization", "Bearer "+token)
	reqP2.Header.Set("X-Property-ID", p2ID.String())
	wP2 := httptest.NewRecorder()
	r.ServeHTTP(wP2, reqP2)

	if wP2.Code != http.StatusOK {
		t.Fatalf("p2 scope: expected 200, got %d: %s", wP2.Code, wP2.Body.String())
	}
	var resP2 struct {
		PropertyID uuid.UUID `json:"property_id"`
	}
	_ = json.Unmarshal(wP2.Body.Bytes(), &resP2)
	if resP2.PropertyID != p2ID {
		t.Errorf("p2 scope: got %s, want %s", resP2.PropertyID, p2ID)
	}

	// 3. With X-Property-ID pointing to UNOWNED p3ID -> rejected with 403 Forbidden
	reqP3 := httptest.NewRequest("GET", "/owner/test-scope", nil)
	reqP3.Header.Set("Authorization", "Bearer "+token)
	reqP3.Header.Set("X-Property-ID", p3ID.String())
	wP3 := httptest.NewRecorder()
	r.ServeHTTP(wP3, reqP3)

	if wP3.Code != http.StatusForbidden {
		t.Fatalf("unowned p3 scope: expected 403, got %d: %s", wP3.Code, wP3.Body.String())
	}
}

func TestOwner_SwitchPropertyEndpoint(t *testing.T) {
	jwtSecret := "test-secret-key-multi-property-test-32bytes"
	r, _, user, _, p2ID, p3ID := setupMultiPropRouter()

	token, err := issueTestToken(jwtSecret, user)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	// Switch to owned property p2
	req := httptest.NewRequest("POST", "/owner/properties/"+p2ID.String()+"/switch", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("switch to p2: expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var res struct {
		OK       bool            `json:"ok"`
		Property domain.Property `json:"property"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if res.Property.ID != p2ID {
		t.Errorf("switch property: got %s, want %s", res.Property.ID, p2ID)
	}

	// Try to switch to unowned property p3 -> 403
	reqBad := httptest.NewRequest("POST", "/owner/properties/"+p3ID.String()+"/switch", nil)
	reqBad.Header.Set("Authorization", "Bearer "+token)
	wBad := httptest.NewRecorder()
	r.ServeHTTP(wBad, reqBad)

	if wBad.Code != http.StatusForbidden {
		t.Fatalf("switch to unowned p3: expected 403, got %d: %s", wBad.Code, wBad.Body.String())
	}
}

func TestOwner_CreateProperty(t *testing.T) {
	jwtSecret := "test-secret-key-multi-property-test-32bytes"
	r, _, user, _, _, _ := setupMultiPropRouter()

	token, err := issueTestToken(jwtSecret, user)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	body := map[string]string{
		"name":       "Horizon PG",
		"address":    "123 MG Road, Bangalore",
		"owner_name": "Sun Owner",
	}
	raw, _ := json.Marshal(body)

	req := httptest.NewRequest("POST", "/owner/properties", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("create property: expected 201, got %d: %s", w.Code, w.Body.String())
	}

	var res struct {
		Property domain.Property `json:"property"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if res.Property.Name != "Horizon PG" {
		t.Errorf("created name: got %q, want 'Horizon PG'", res.Property.Name)
	}
	if res.Property.OwnerPhone != user.Phone {
		t.Errorf("created owner_phone: got %q, want %q", res.Property.OwnerPhone, user.Phone)
	}
}

func TestOwner_CreateProperty_WithFloorsAndRooms(t *testing.T) {
	jwtSecret := "test-secret-key-multi-property-test-32bytes"
	r, _, user, _, _, _ := setupMultiPropRouter()

	token, err := issueTestToken(jwtSecret, user)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	// 3 floors, 12 rooms, capacity 2, start floor 1
	startFloor := 1
	body := createPropertyBody{
		Name:            "Silver PG",
		Address:         "456 Indiranagar, Bangalore",
		OwnerName:       "Sun Owner",
		FloorsCount:     3,
		TotalRoomsCount: 12,
		RoomCapacity:    2,
		StartFloor:      &startFloor,
	}
	raw, _ := json.Marshal(body)

	req := httptest.NewRequest("POST", "/owner/properties", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("create property with layout: expected 201, got %d: %s", w.Code, w.Body.String())
	}

	var res struct {
		Property      domain.Property `json:"property"`
		FloorsCreated int             `json:"floors_created"`
		RoomsCreated  int             `json:"rooms_created"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if res.Property.Name != "Silver PG" {
		t.Errorf("property name: got %q, want 'Silver PG'", res.Property.Name)
	}
	if res.FloorsCreated != 3 {
		t.Errorf("floors created: got %d, want 3", res.FloorsCreated)
	}
	if res.RoomsCreated != 12 {
		t.Errorf("rooms created: got %d, want 12", res.RoomsCreated)
	}
}

func TestOwner_BulkGenerateFloorsRooms(t *testing.T) {
	jwtSecret := "test-secret-key-multi-property-test-32bytes"
	r, _, user, p1ID, _, _ := setupMultiPropRouter()

	token, err := issueTestToken(jwtSecret, user)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	startFloor := 0 // Ground floor start
	body := bulkGenerateFloorsRoomsBody{
		PropertyID:      p1ID.String(),
		FloorsCount:     2,
		TotalRoomsCount: 6,
		RoomCapacity:    3,
		StartFloor:      &startFloor,
	}
	raw, _ := json.Marshal(body)

	req := httptest.NewRequest("POST", "/owner/floors/bulk", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("bulk generate: expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var res struct {
		Ok            bool `json:"ok"`
		FloorsCreated int  `json:"floors_created"`
		RoomsCreated  int  `json:"rooms_created"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !res.Ok || res.FloorsCreated != 2 || res.RoomsCreated != 6 {
		t.Errorf("bulk generate result: got %+v, want floors=2, rooms=6", res)
	}
}

func TestOwner_ExplicitPropertyOwnersAuthoritative(t *testing.T) {
	jwtSecret := "test-secret-key-multi-property-test-32bytes"
	r, h, user, p1ID, _, p3ID := setupMultiPropRouter()
	propStore := h.PropertyStore.(*multiPropMemStore)

	// Give prop3 matching phone AND email of `user`, WITHOUT property_owners membership.
	propStore.props[p3ID].OwnerPhone = user.Phone
	propStore.props[p3ID].OwnerEmail = user.Email

	token, err := issueTestToken(jwtSecret, user)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	// 1. Matching phone/email without membership must NOT appear in ListProperties.
	reqList := httptest.NewRequest(http.MethodGet, "/owner/properties", nil)
	reqList.Header.Set("Authorization", "Bearer "+token)
	wList := httptest.NewRecorder()
	r.ServeHTTP(wList, reqList)
	if wList.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", wList.Code, wList.Body.String())
	}
	var listRes struct {
		Properties []domain.Property `json:"properties"`
	}
	if err := json.Unmarshal(wList.Body.Bytes(), &listRes); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, p := range listRes.Properties {
		if p.ID == p3ID {
			t.Fatalf("prop3 with matching contact but no membership leaked into ListProperties")
		}
	}

	// 2. Matching phone/email without membership must be denied on OwnerSwitchProperty.
	reqSwitch := httptest.NewRequest(http.MethodPost, "/owner/properties/"+p3ID.String()+"/switch", nil)
	reqSwitch.Header.Set("Authorization", "Bearer "+token)
	wSwitch := httptest.NewRecorder()
	r.ServeHTTP(wSwitch, reqSwitch)
	if wSwitch.Code != http.StatusForbidden {
		t.Fatalf("expected 403 switching to unowned prop3 with matching contact, got %d body=%s", wSwitch.Code, wSwitch.Body.String())
	}

	// 3. Matching phone/email without membership must be denied on ResolveOwnerPropertyScope (X-Property-ID).
	reqScope := httptest.NewRequest(http.MethodPost, "/owner/floors/bulk", bytes.NewReader([]byte(`{"floors_count":1,"total_rooms_count":1}`)))
	reqScope.Header.Set("Authorization", "Bearer "+token)
	reqScope.Header.Set("Content-Type", "application/json")
	reqScope.Header.Set("X-Property-ID", p3ID.String())
	wScope := httptest.NewRecorder()
	r.ServeHTTP(wScope, reqScope)
	if wScope.Code != http.StatusForbidden {
		t.Fatalf("expected 403 scoping to unowned prop3 with matching contact, got %d body=%s", wScope.Code, wScope.Body.String())
	}

	// 4. IsOwner DB error must fail closed with 503 + Retry-After, even for p1ID.
	propStore.isOwnerErr = errors.New("db unavailable")
	reqErr := httptest.NewRequest(http.MethodPost, "/owner/properties/"+p1ID.String()+"/switch", nil)
	reqErr.Header.Set("Authorization", "Bearer "+token)
	wErr := httptest.NewRecorder()
	r.ServeHTTP(wErr, reqErr)
	if wErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on IsOwner DB error, got %d body=%s", wErr.Code, wErr.Body.String())
	}
	if wErr.Header().Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header on 503 response")
	}
	propStore.isOwnerErr = nil

	// 5. AddOwner failure during CreateProperty must fail and roll back property creation.
	beforeCount := len(propStore.props)
	propStore.addOwnerErr = errors.New("insert property_owners failed")
	createBody, _ := json.Marshal(map[string]any{"name": "Rollback PG"})
	reqCreate := httptest.NewRequest(http.MethodPost, "/owner/properties", bytes.NewReader(createBody))
	reqCreate.Header.Set("Authorization", "Bearer "+token)
	reqCreate.Header.Set("Content-Type", "application/json")
	wCreate := httptest.NewRecorder()
	r.ServeHTTP(wCreate, reqCreate)
	if wCreate.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on AddOwner failure, got %d body=%s", wCreate.Code, wCreate.Body.String())
	}
	if len(propStore.props) != beforeCount {
		t.Fatalf("expected property creation rolled back (count=%d, want=%d)", len(propStore.props), beforeCount)
	}
	propStore.addOwnerErr = nil

	// 6. Multiple legitimate owners of one property remain supported.
	coOwnerID := uuid.New()
	coOwner := &domain.User{
		ID:           coOwnerID,
		Phone:        "+919999888877",
		Email:        "coowner@test.com",
		Role:         domain.RoleOwner,
		TokenVersion: 1,
	}
	userStore := h.UserStore.(*multiPropUserStore)
	_ = userStore.Create(context.Background(), coOwner)
	_ = propStore.AddOwner(context.Background(), p1ID, coOwnerID)
	coTok, err := issueTestToken(jwtSecret, coOwner)
	if err != nil {
		t.Fatalf("issue co-owner token: %v", err)
	}
	reqCo := httptest.NewRequest(http.MethodPost, "/owner/properties/"+p1ID.String()+"/switch", nil)
	reqCo.Header.Set("Authorization", "Bearer "+coTok)
	wCo := httptest.NewRecorder()
	r.ServeHTTP(wCo, reqCo)
	if wCo.Code != http.StatusOK {
		t.Fatalf("expected 200 for co-owner switching to shared property, got %d body=%s", wCo.Code, wCo.Body.String())
	}
}

func TestOwner_SwitchProperty_DoesNotMutateUserPropertyID_AndKeepsJWTValid(t *testing.T) {
	jwtSecret := "test-secret-key-multi-property-test-32bytes"
	r, h, user, p1ID, p2ID, p3ID := setupMultiPropRouter()
	userStore := h.UserStore.(*multiPropUserStore)
	propStore := h.PropertyStore.(*multiPropMemStore)

	token, err := issueTestToken(jwtSecret, user)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	// Switch P1 -> P2
	reqSwitch := httptest.NewRequest(http.MethodPost, "/owner/properties/"+p2ID.String()+"/switch", nil)
	reqSwitch.Header.Set("Authorization", "Bearer "+token)
	wSwitch := httptest.NewRecorder()
	r.ServeHTTP(wSwitch, reqSwitch)
	if wSwitch.Code != http.StatusOK {
		t.Fatalf("switch to p2: expected 200, got %d body=%s", wSwitch.Code, wSwitch.Body.String())
	}

	// users.property_id MUST remain unchanged (still p1ID).
	storedUser, err := userStore.GetByID(context.Background(), user.ID)
	if err != nil {
		t.Fatalf("get user: %v", err)
	}
	if storedUser.PropertyID == nil || *storedUser.PropertyID != p1ID {
		t.Fatalf("users.property_id mutated on switch: got %v, want %s", storedUser.PropertyID, p1ID)
	}

	// Existing access JWT MUST remain valid without rotation.
	reqDefault := httptest.NewRequest(http.MethodGet, "/owner/test-scope", nil)
	reqDefault.Header.Set("Authorization", "Bearer "+token)
	wDefault := httptest.NewRecorder()
	r.ServeHTTP(wDefault, reqDefault)
	if wDefault.Code != http.StatusOK {
		t.Fatalf("existing JWT after switch: expected 200, got %d body=%s", wDefault.Code, wDefault.Body.String())
	}

	// Concurrent requests selecting P1 and P2 MUST NOT leak scope across requests.
	errs := make(chan error, 20)
	done := make(chan struct{}, 20)
	for i := 0; i < 20; i++ {
		want := p1ID
		if i%2 == 1 {
			want = p2ID
		}
		go func(expected uuid.UUID) {
			defer func() { done <- struct{}{} }()
			req := httptest.NewRequest(http.MethodGet, "/owner/test-scope", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Property-ID", expected.String())
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				errs <- errors.New("unexpected status: " + w.Body.String())
				return
			}
			var res struct {
				PropertyID uuid.UUID `json:"property_id"`
			}
			if uerr := json.Unmarshal(w.Body.Bytes(), &res); uerr != nil {
				errs <- uerr
				return
			}
			if res.PropertyID != expected {
				errs <- errors.New("scope leaked: got " + res.PropertyID.String() + " want " + expected.String())
			}
		}(want)
	}
	for i := 0; i < 20; i++ {
		<-done
	}
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Uniform 403 body for missing property vs unowned property (A2-05).
	missingID := uuid.New()
	reqMissing := httptest.NewRequest(http.MethodPost, "/owner/properties/"+missingID.String()+"/switch", nil)
	reqMissing.Header.Set("Authorization", "Bearer "+token)
	wMissing := httptest.NewRecorder()
	r.ServeHTTP(wMissing, reqMissing)

	reqUnowned := httptest.NewRequest(http.MethodPost, "/owner/properties/"+p3ID.String()+"/switch", nil)
	reqUnowned.Header.Set("Authorization", "Bearer "+token)
	wUnowned := httptest.NewRecorder()
	r.ServeHTTP(wUnowned, reqUnowned)

	if wMissing.Code != http.StatusForbidden || wUnowned.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for both missing (%d) and unowned (%d)", wMissing.Code, wUnowned.Code)
	}
	if wMissing.Body.String() != wUnowned.Body.String() {
		t.Fatalf("existence oracle detected: missing body=%q != unowned body=%q", wMissing.Body.String(), wUnowned.Body.String())
	}

	// Revoking owner membership from P2 MUST deny subsequent P2 access.
	delete(propStore.owners[p2ID], user.ID)
	reqRevoked := httptest.NewRequest(http.MethodGet, "/owner/test-scope", nil)
	reqRevoked.Header.Set("Authorization", "Bearer "+token)
	reqRevoked.Header.Set("X-Property-ID", p2ID.String())
	wRevoked := httptest.NewRecorder()
	r.ServeHTTP(wRevoked, reqRevoked)
	if wRevoked.Code != http.StatusForbidden {
		t.Fatalf("expected 403 after membership revocation, got %d body=%s", wRevoked.Code, wRevoked.Body.String())
	}

	// Same uniform 403 vs 503 behavior on ResolveOwnerPropertyScope.
	propStore.isOwnerErr = errors.New("db unavailable")
	reqScopeErr := httptest.NewRequest(http.MethodGet, "/owner/test-scope", nil)
	reqScopeErr.Header.Set("Authorization", "Bearer "+token)
	reqScopeErr.Header.Set("X-Property-ID", p1ID.String())
	wScopeErr := httptest.NewRecorder()
	r.ServeHTTP(wScopeErr, reqScopeErr)
	if wScopeErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on ResolveOwnerPropertyScope IsOwner DB error, got %d body=%s", wScopeErr.Code, wScopeErr.Body.String())
	}
	if wScopeErr.Header().Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header on scope 503 response")
	}
}
