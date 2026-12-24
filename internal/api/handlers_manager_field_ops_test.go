package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/gamification"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

type w12CapStore struct {
	ManagerCapabilityStore
	grants map[string]bool
}

func (s *w12CapStore) HasActive(_ context.Context, propID, userID uuid.UUID, capName string) (bool, error) {
	return s.grants[propID.String()+"|"+userID.String()+"|"+capName], nil
}

func (s *w12CapStore) ListActive(_ context.Context, propID, userID uuid.UUID) ([]string, error) {
	prefix := propID.String() + "|" + userID.String() + "|"
	var out []string
	for k, ok := range s.grants {
		if ok && strings.HasPrefix(k, prefix) {
			out = append(out, strings.TrimPrefix(k, prefix))
		}
	}
	return out, nil
}

type w12GamificationStore struct {
	gamification.Store
	rooms   []domain.Room
	floors  []domain.Floor
	hazards map[uuid.UUID]*domain.HazardReport
}

func (s *w12GamificationStore) ListRooms(_ context.Context, propID uuid.UUID) ([]domain.Room, error) {
	var out []domain.Room
	for _, r := range s.rooms {
		if r.PropertyID == propID {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *w12GamificationStore) ListFloors(_ context.Context, propID uuid.UUID) ([]domain.Floor, error) {
	var out []domain.Floor
	for _, f := range s.floors {
		if f.PropertyID == propID {
			out = append(out, f)
		}
	}
	return out, nil
}

func (s *w12GamificationStore) GetHazardByID(_ context.Context, id uuid.UUID) (*domain.HazardReport, error) {
	h, ok := s.hazards[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *h
	return &cp, nil
}

func (s *w12GamificationStore) CreateInspection(_ context.Context, insp *domain.Inspection) error {
	if insp.ID == uuid.Nil {
		insp.ID = uuid.New()
	}
	return nil
}

func (s *w12GamificationStore) GetSettings(_ context.Context, propID uuid.UUID) (*domain.PropertyGamificationSettings, error) {
	return &domain.PropertyGamificationSettings{
		PropertyID: propID,
	}, nil
}

func (s *w12GamificationStore) GetRoomByID(_ context.Context, id uuid.UUID) (*domain.Room, error) {
	for _, r := range s.rooms {
		if r.ID == id {
			cp := r
			return &cp, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (s *w12GamificationStore) GetLatestMeterReading(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ *uuid.UUID, _ string) (*domain.MeterReading, error) {
	return nil, nil
}

func (s *w12GamificationStore) CreateMeterReading(_ context.Context, m *domain.MeterReading) error {
	if m.ID == uuid.Nil {
		m.ID = uuid.New()
	}
	return nil
}

func (s *w12GamificationStore) ListMeterReadingsByProperty(_ context.Context, _ uuid.UUID, _ int) ([]domain.MeterReading, error) {
	return nil, nil
}

func (s *w12GamificationStore) CountFloorActiveTenants(_ context.Context, _ uuid.UUID) (int, error) {
	return 0, nil
}


type w12TenantStore struct {
	TenantStore
	tenants map[uuid.UUID]domain.Tenant
}

func (s *w12TenantStore) GetByID(_ context.Context, id uuid.UUID) (*domain.Tenant, error) {
	t, ok := s.tenants[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := t
	return &cp, nil
}

func (s *w12TenantStore) ListByProperty(_ context.Context, propID uuid.UUID) ([]domain.Tenant, error) {
	var out []domain.Tenant
	for _, t := range s.tenants {
		if t.PropertyID == propID {
			out = append(out, t)
		}
	}
	return out, nil
}

func withClaimsMiddleware(role domain.Role, uid uuid.UUID, propID *uuid.UUID, scopePID *uuid.UUID) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(auth.ContextClaimsKey, &auth.Claims{
			UserID:     uid,
			Role:       role,
			PropertyID: propID,
		})
		if scopePID != nil {
			c.Request = c.Request.WithContext(requestscope.WithPropertyID(c.Request.Context(), *scopePID))
		}
		c.Next()
	}
}

func TestW12_ManagerCapabilities_OwnerAndManager(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propA := uuid.New()
	propB := uuid.New()
	ownerID := uuid.New()
	mgrID := uuid.New()
	caps := &w12CapStore{grants: map[string]bool{
		propA.String() + "|" + mgrID.String() + "|kitchen.headcount": true,
	}}
	h := &Handlers{Deps: Deps{CapabilityStore: caps}}

	// Owner with nil claims.PropertyID and resolved requestscope = propA
	rOwner := gin.New()
	rOwner.Use(withClaimsMiddleware(domain.RoleOwner, ownerID, nil, &propA))
	rOwner.GET("/manager/me/capabilities", h.ManagerMyCapabilities)

	req := httptest.NewRequest(http.MethodGet, "/manager/me/capabilities", nil)
	req.Header.Set("X-Property-ID", propA.String())
	w := httptest.NewRecorder()
	rOwner.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("owner expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var body struct {
		Capabilities []string `json:"capabilities"`
		IsOwner      bool     `json:"is_owner"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.IsOwner || len(body.Capabilities) != 0 {
		t.Fatalf("expected is_owner=true and empty capabilities, got %+v", body)
	}

	// Owner header mismatch
	reqMismatch := httptest.NewRequest(http.MethodGet, "/manager/me/capabilities", nil)
	reqMismatch.Header.Set("X-Property-ID", propB.String())
	wMismatch := httptest.NewRecorder()
	rOwner.ServeHTTP(wMismatch, reqMismatch)
	if wMismatch.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on mismatched X-Property-ID, got %d", wMismatch.Code)
	}

	// Owner with no property scope at all fails closed
	rNoScope := gin.New()
	rNoScope.Use(withClaimsMiddleware(domain.RoleOwner, ownerID, nil, nil))
	rNoScope.GET("/manager/me/capabilities", h.ManagerMyCapabilities)
	wNoScope := httptest.NewRecorder()
	rNoScope.ServeHTTP(wNoScope, httptest.NewRequest(http.MethodGet, "/manager/me/capabilities", nil))
	if wNoScope.Code != http.StatusForbidden || !strings.Contains(wNoScope.Body.String(), string(apierr.CodeAuthNoPropertyScope)) {
		t.Fatalf("expected 403 auth.noPropertyScope, got %d: %s", wNoScope.Code, wNoScope.Body.String())
	}

	// Manager gets is_owner=false + granted caps
	rMgr := gin.New()
	rMgr.Use(withClaimsMiddleware(domain.RoleManager, mgrID, &propA, nil))
	rMgr.GET("/manager/me/capabilities", h.ManagerMyCapabilities)
	wMgr := httptest.NewRecorder()
	rMgr.ServeHTTP(wMgr, httptest.NewRequest(http.MethodGet, "/manager/me/capabilities", nil))
	if wMgr.Code != http.StatusOK {
		t.Fatalf("manager expected 200, got %d", wMgr.Code)
	}
	var mgrBody struct {
		Capabilities []string `json:"capabilities"`
		IsOwner      bool     `json:"is_owner"`
	}
	_ = json.Unmarshal(wMgr.Body.Bytes(), &mgrBody)
	if mgrBody.IsOwner || len(mgrBody.Capabilities) != 1 || mgrBody.Capabilities[0] != "kitchen.headcount" {
		t.Fatalf("unexpected manager caps: %+v", mgrBody)
	}
}

func TestW12_RoomsAndFloors_ORCapabilityAndMinimalDTO(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propA := uuid.New()
	floorID := uuid.New()
	roomID := uuid.New()
	mgrInsp := uuid.New()
	mgrMeter := uuid.New()
	mgrNone := uuid.New()

	caps := &w12CapStore{grants: map[string]bool{
		propA.String() + "|" + mgrInsp.String() + "|inspections.write": true,
		propA.String() + "|" + mgrMeter.String() + "|meters.write":     true,
	}}
	h := &Handlers{Deps: Deps{
		CapabilityStore: caps,
		GamificationStore: &w12GamificationStore{
			floors: []domain.Floor{{ID: floorID, PropertyID: propA, FloorNumber: 1, Name: "First Floor"}},
			rooms:  []domain.Room{{ID: roomID, PropertyID: propA, FloorId: floorID, RoomNumber: "101", Capacity: 3}},
		},
	}}

	makeRouter := func(uid uuid.UUID) *gin.Engine {
		r := gin.New()
		r.Use(withClaimsMiddleware(domain.RoleManager, uid, &propA, nil))
		r.GET("/manager/rooms", auth.RequireAnyCapability(caps, "inspections.write", "meters.write"), h.ManagerListRooms)
		r.GET("/manager/floors", auth.RequireAnyCapability(caps, "inspections.write", "meters.write"), h.ManagerListFloors)
		return r
	}

	for _, tc := range []struct {
		name string
		uid  uuid.UUID
		want int
	}{
		{"inspections.write only", mgrInsp, http.StatusOK},
		{"meters.write only", mgrMeter, http.StatusOK},
		{"neither", mgrNone, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			makeRouter(tc.uid).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/manager/rooms", nil))
			if w.Code != tc.want {
				t.Fatalf("rooms status=%d want=%d body=%s", w.Code, tc.want, w.Body.String())
			}
			if tc.want == http.StatusForbidden && !strings.Contains(w.Body.String(), string(apierr.CodeAuthCapabilityDenied)) {
				t.Fatalf("expected auth.capabilityDenied error code, got %s", w.Body.String())
			}
			if tc.want == http.StatusOK {
				var raw struct {
					Rooms []map[string]any `json:"rooms"`
				}
				_ = json.Unmarshal(w.Body.Bytes(), &raw)
				if len(raw.Rooms) != 1 || len(raw.Rooms[0]) != 4 {
					t.Fatalf("expected minimal 4-key room DTO, got %+v", raw.Rooms)
				}
			}
		})
	}
}

func TestW12_ViolationTenants_UnicodeAndValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propA := uuid.New()
	propB := uuid.New()
	mgr := uuid.New()
	room101 := "101"
	tenants := map[uuid.UUID]domain.Tenant{}
	for i := 0; i < 25; i++ {
		id := uuid.New()
		tenants[id] = domain.Tenant{
			ID:         id,
			PropertyID: propA,
			Name:       fmt.Sprintf("Arjun Resident %d", i),
			RoomNumber: &room101,
			Status:     domain.TenantStatusActive,
		}
	}
	vacID := uuid.New()
	tenants[vacID] = domain.Tenant{ID: vacID, PropertyID: propA, Name: "Arjun Vacated", RoomNumber: &room101, Status: domain.TenantStatusVacated}
	otherID := uuid.New()
	tenants[otherID] = domain.Tenant{ID: otherID, PropertyID: propB, Name: "Arjun Other", RoomNumber: &room101, Status: domain.TenantStatusActive}

	h := &Handlers{Deps: Deps{TenantStore: &w12TenantStore{tenants: tenants}}}
	r := gin.New()
	r.Use(withClaimsMiddleware(domain.RoleManager, mgr, &propA, nil))
	r.GET("/manager/violation-tenants", h.ManagerViolationTenants)

	// < 2 runes returns empty
	wShort := httptest.NewRecorder()
	r.ServeHTTP(wShort, httptest.NewRequest(http.MethodGet, "/manager/violation-tenants?q=a", nil))
	if wShort.Code != http.StatusOK || !strings.Contains(wShort.Body.String(), `"tenants":[]`) {
		t.Fatalf("expected empty list for 1 rune, got %d: %s", wShort.Code, wShort.Body.String())
	}

	// Normal match capped at 20 and minimal 3 keys
	wCap := httptest.NewRecorder()
	r.ServeHTTP(wCap, httptest.NewRequest(http.MethodGet, "/manager/violation-tenants?q=arjun", nil))
	var res struct {
		Tenants []map[string]any `json:"tenants"`
	}
	_ = json.Unmarshal(wCap.Body.Bytes(), &res)
	if len(res.Tenants) != 20 || len(res.Tenants[0]) != 3 {
		t.Fatalf("expected 20 minimal 3-key results, got len=%d first=%+v", len(res.Tenants), res.Tenants)
	}

	// 64 Telugu runes percent-encoded (576 encoded bytes / 192 UTF-8 bytes) accepted
	telugu64 := strings.Repeat("అ", 64)
	wTe := httptest.NewRecorder()
	r.ServeHTTP(wTe, httptest.NewRequest(http.MethodGet, "/manager/violation-tenants?q="+url.QueryEscape(telugu64), nil))
	if wTe.Code != http.StatusOK {
		t.Fatalf("64 Telugu runes should be accepted, got %d: %s", wTe.Code, wTe.Body.String())
	}

	// 65 runes rejected
	telugu65 := strings.Repeat("అ", 65)
	wTe65 := httptest.NewRecorder()
	r.ServeHTTP(wTe65, httptest.NewRequest(http.MethodGet, "/manager/violation-tenants?q="+url.QueryEscape(telugu65), nil))
	if wTe65.Code != http.StatusBadRequest {
		t.Fatalf("65 Telugu runes should be 400, got %d", wTe65.Code)
	}

	// Malformed percent encoding rejected
	for _, bad := range []string{"%ZZ", "abc%", "%E0%A4%A"} {
		wBad := httptest.NewRecorder()
		r.ServeHTTP(wBad, httptest.NewRequest(http.MethodGet, "/manager/violation-tenants?q="+bad, nil))
		if wBad.Code != http.StatusBadRequest {
			t.Fatalf("bad query %q expected 400, got %d", bad, wBad.Code)
		}
	}

	// > 1024 raw encoded bytes rejected
	wTooLong := httptest.NewRecorder()
	r.ServeHTTP(wTooLong, httptest.NewRequest(http.MethodGet, "/manager/violation-tenants?q="+strings.Repeat("a", 1025), nil))
	if wTooLong.Code != http.StatusBadRequest {
		t.Fatalf("1025-byte raw query expected 400, got %d", wTooLong.Code)
	}
}

func TestW12_LogViolation_LimitsAndEligibility(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propA := uuid.New()
	propB := uuid.New()
	mgr := uuid.New()
	activeID := uuid.New()
	vacatedID := uuid.New()
	otherID := uuid.New()

	h := &Handlers{Deps: Deps{
		TenantStore: &w12TenantStore{tenants: map[uuid.UUID]domain.Tenant{
			activeID:  {ID: activeID, PropertyID: propA, Status: domain.TenantStatusActive},
			vacatedID: {ID: vacatedID, PropertyID: propA, Status: domain.TenantStatusVacated},
			otherID:   {ID: otherID, PropertyID: propB, Status: domain.TenantStatusActive},
		}},
	}}
	r := gin.New()
	r.Use(withClaimsMiddleware(domain.RoleManager, mgr, &propA, nil))
	r.POST("/manager/violations", h.ManagerLogViolation)

	// > 3 MiB valid JSON request body returns 413
	huge := append([]byte(`{"tenant_id":"`+activeID.String()+`","description":"`), bytes.Repeat([]byte("a"), maxViolationRequestBodyBytes+1)...)
	huge = append(huge, []byte(`"}`)...)
	w413 := httptest.NewRecorder()
	r.ServeHTTP(w413, httptest.NewRequest(http.MethodPost, "/manager/violations", bytes.NewReader(huge)))
	if w413.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for >3MiB body, got %d: %s", w413.Code, w413.Body.String())
	}

	// Vacated & cross-property tenant both return generic 404
	for _, tid := range []uuid.UUID{vacatedID, otherID} {
		payload := fmt.Sprintf(`{"tenant_id":"%s","rule_code":"R1","severity":"lifestyle","description":"noise"}`, tid)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/manager/violations", strings.NewReader(payload)))
		if w.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for ineligible tenant %s, got %d: %s", tid, w.Code, w.Body.String())
		}
	}

	// Encoded base64 > 2,796,204 bytes returns 413
	bigB64 := strings.Repeat("A", maxViolationEvidenceB64Bytes+1)
	payloadBig := fmt.Sprintf(`{"tenant_id":"%s","rule_code":"R1","severity":"lifestyle","description":"noise","evidence_base64":"%s"}`, activeID, bigB64)
	wBig := httptest.NewRecorder()
	r.ServeHTTP(wBig, httptest.NewRequest(http.MethodPost, "/manager/violations", strings.NewReader(payloadBig)))
	if wBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized base64, got %d", wBig.Code)
	}

	// Non-image bytes rejected with 400
	notImg := base64.StdEncoding.EncodeToString([]byte("hello world not an image"))
	payloadNotImg := fmt.Sprintf(`{"tenant_id":"%s","rule_code":"R1","severity":"lifestyle","description":"noise","evidence_base64":"%s"}`, activeID, notImg)
	wNotImg := httptest.NewRecorder()
	r.ServeHTTP(wNotImg, httptest.NewRequest(http.MethodPost, "/manager/violations", strings.NewReader(payloadNotImg)))
	if wNotImg.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-image bytes, got %d: %s", wNotImg.Code, wNotImg.Body.String())
	}
}

func TestW12_SubmitInspectionAndMeterReading_OwnerPropertyScope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propA := uuid.New()
	propB := uuid.New()
	ownerID := uuid.New()
	mgrID := uuid.New()
	h := &Handlers{}

	// Owner with nil claims.PropertyID and resolved requestscope = propA
	rOwner := gin.New()
	rOwner.Use(withClaimsMiddleware(domain.RoleOwner, ownerID, nil, &propA))
	rOwner.POST("/manager/inspections", h.ManagerSubmitInspection)
	rOwner.POST("/manager/meter-readings", h.ManagerRecordMeterReading)

	// Selecting unowned propB via body or header must return 403
	for _, path := range []string{"/manager/inspections", "/manager/meter-readings"} {
		wBodyMismatch := httptest.NewRecorder()
		reqBodyMismatch := httptest.NewRequest(http.MethodPost, path, strings.NewReader(fmt.Sprintf(`{"property_id":"%s"}`, propB)))
		reqBodyMismatch.Header.Set("Content-Type", "application/json")
		reqBodyMismatch.Header.Set("X-Property-ID", propA.String())
		rOwner.ServeHTTP(wBodyMismatch, reqBodyMismatch)
		if wBodyMismatch.Code != http.StatusForbidden {
			t.Fatalf("%s owner propB body expected 403, got %d: %s", path, wBodyMismatch.Code, wBodyMismatch.Body.String())
		}

		wHdrMismatch := httptest.NewRecorder()
		reqHdrMismatch := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		reqHdrMismatch.Header.Set("Content-Type", "application/json")
		reqHdrMismatch.Header.Set("X-Property-ID", propB.String())
		rOwner.ServeHTTP(wHdrMismatch, reqHdrMismatch)
		if wHdrMismatch.Code != http.StatusForbidden {
			t.Fatalf("%s owner propB header expected 403, got %d: %s", path, wHdrMismatch.Code, wHdrMismatch.Body.String())
		}
	}

	// Owner with no property scope at all fails closed with 403 auth.noPropertyScope
	rNoScope := gin.New()
	rNoScope.Use(withClaimsMiddleware(domain.RoleOwner, ownerID, nil, nil))
	rNoScope.POST("/manager/inspections", h.ManagerSubmitInspection)
	rNoScope.POST("/manager/meter-readings", h.ManagerRecordMeterReading)
	for _, path := range []string{"/manager/inspections", "/manager/meter-readings"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rNoScope.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), string(apierr.CodeAuthNoPropertyScope)) {
			t.Fatalf("%s owner nil scope expected 403 auth.noPropertyScope, got %d: %s", path, w.Code, w.Body.String())
		}
	}

	// Manager with claims.PropertyID = propA passes scope check (reaches handler validation, not 403)
	// and gets 403 when attempting propB.
	rMgr := gin.New()
	rMgr.Use(withClaimsMiddleware(domain.RoleManager, mgrID, &propA, nil))
	rMgr.POST("/manager/inspections", h.ManagerSubmitInspection)
	rMgr.POST("/manager/meter-readings", h.ManagerRecordMeterReading)
	for _, path := range []string{"/manager/inspections", "/manager/meter-readings"} {
		wB := httptest.NewRecorder()
		reqB := httptest.NewRequest(http.MethodPost, path, strings.NewReader(fmt.Sprintf(`{"property_id":"%s"}`, propB)))
		reqB.Header.Set("Content-Type", "application/json")
		rMgr.ServeHTTP(wB, reqB)
		if wB.Code != http.StatusForbidden {
			t.Fatalf("%s manager propB expected 403, got %d: %s", path, wB.Code, wB.Body.String())
		}
	}
}

type w12NoopPub struct{}

func (w12NoopPub) Publish(_ context.Context, _ domain.Event) error { return nil }

func TestW12_OwnerNilClaims_PositiveInspectionAndMeterThroughRealMiddleware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propA := uuid.New()
	propB := uuid.New()
	floorA := uuid.New()
	roomA := uuid.New()
	ownerID := uuid.New()

	gStore := &w12GamificationStore{
		floors: []domain.Floor{{ID: floorA, PropertyID: propA, FloorNumber: 1, Name: "First Floor"}},
		rooms:  []domain.Room{{ID: roomA, PropertyID: propA, FloorId: floorA, RoomNumber: "101", Capacity: 2, IncludedUnits: 100}},
	}
	h := &Handlers{Deps: Deps{
		Gamification:      gamification.NewService(gStore, nil, nil, w12NoopPub{}, nil),
		GamificationStore: gStore,
		PropertyStore: &scopeTestPropertyStore{
			props: map[uuid.UUID]*domain.Property{
				propA: {ID: propA},
				propB: {ID: propB},
			},
			owners: map[uuid.UUID]map[uuid.UUID]bool{
				propA: {ownerID: true},
			},
		},
	}}

	// Real Owner property-scope middleware (claims.PropertyID == nil)
	r := gin.New()
	r.Use(withClaimsMiddleware(domain.RoleOwner, ownerID, nil, nil))
	r.Use(h.ResolveOwnerPropertyScope())
	r.POST("/manager/inspections", h.ManagerSubmitInspection)
	r.POST("/manager/meter-readings", h.ManagerRecordMeterReading)

	// 1. Positive: Owner with nil claims submits inspection for owned propA -> 200 OK
	inspBody := fmt.Sprintf(`{"property_id":"%s","room_id":"%s","inspection_type":"room","items":[{"item_key":"bed","description":"clean","passed":true}]}`, propA, roomA)
	reqInsp := httptest.NewRequest(http.MethodPost, "/manager/inspections", strings.NewReader(inspBody))
	reqInsp.Header.Set("Content-Type", "application/json")
	reqInsp.Header.Set("X-Property-ID", propA.String())
	wInsp := httptest.NewRecorder()
	r.ServeHTTP(wInsp, reqInsp)
	if wInsp.Code != http.StatusOK {
		t.Fatalf("owner positive inspection expected 200, got %d: %s", wInsp.Code, wInsp.Body.String())
	}

	// 2. Positive: Owner with nil claims records meter reading for owned propA -> 200 OK
	meterBody := fmt.Sprintf(`{"property_id":"%s","room_id":"%s","kind":"electricity","reading_value":120}`, propA, roomA)
	reqMeter := httptest.NewRequest(http.MethodPost, "/manager/meter-readings", strings.NewReader(meterBody))
	reqMeter.Header.Set("Content-Type", "application/json")
	reqMeter.Header.Set("X-Property-ID", propA.String())
	wMeter := httptest.NewRecorder()
	r.ServeHTTP(wMeter, reqMeter)
	if wMeter.Code != http.StatusOK {
		t.Fatalf("owner positive meter reading expected 200, got %d: %s", wMeter.Code, wMeter.Body.String())
	}

	// 3. Negative through real middleware: Owner selects unowned propB -> 403
	for _, path := range []string{"/manager/inspections", "/manager/meter-readings"} {
		reqUnowned := httptest.NewRequest(http.MethodPost, path, strings.NewReader(fmt.Sprintf(`{"property_id":"%s"}`, propB)))
		reqUnowned.Header.Set("Content-Type", "application/json")
		reqUnowned.Header.Set("X-Property-ID", propB.String())
		wUnowned := httptest.NewRecorder()
		r.ServeHTTP(wUnowned, reqUnowned)
		if wUnowned.Code != http.StatusForbidden {
			t.Fatalf("%s owner unowned propB expected 403, got %d: %s", path, wUnowned.Code, wUnowned.Body.String())
		}
	}
}
