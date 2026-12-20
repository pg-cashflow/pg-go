package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/collector"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/gamification"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

// In-memory test stubs for dashboard testing
type dashboardDueStore struct {
	dues map[uuid.UUID]*domain.Due
}

func (s *dashboardDueStore) GetByID(_ context.Context, id uuid.UUID) (*domain.Due, error) {
	d := s.dues[id]
	if d == nil {
		return nil, fmt.Errorf("due not found")
	}
	return d, nil
}

func (s *dashboardDueStore) ListByProperty(_ context.Context, propID uuid.UUID) ([]domain.Due, error) {
	var out []domain.Due
	for _, d := range s.dues {
		if d.PropertyID == propID {
			out = append(out, *d)
		}
	}
	return out, nil
}

func (s *dashboardDueStore) List(_ context.Context, f postgres.DueListFilter) ([]domain.Due, error) {
	var out []domain.Due
	for _, d := range s.dues {
		if d.PropertyID == f.PropertyID {
			out = append(out, *d)
		}
	}
	return out, nil
}

func (s *dashboardDueStore) ListByTenant(context.Context, uuid.UUID) ([]domain.Due, error) {
	return nil, nil
}

type dashboardTenantStore struct {
	tenants map[uuid.UUID]*domain.Tenant
}

func (s *dashboardTenantStore) GetByID(_ context.Context, id uuid.UUID) (*domain.Tenant, error) {
	t := s.tenants[id]
	if t == nil {
		return nil, fmt.Errorf("tenant not found")
	}
	return t, nil
}

func (s *dashboardTenantStore) ListByProperty(_ context.Context, propID uuid.UUID) ([]domain.Tenant, error) {
	var out []domain.Tenant
	for _, t := range s.tenants {
		if t.PropertyID == propID {
			out = append(out, *t)
		}
	}
	return out, nil
}

func (s *dashboardTenantStore) Update(context.Context, *domain.Tenant) error {
	return nil
}

func (s *dashboardTenantStore) GetIDPhoto(context.Context, uuid.UUID) ([]byte, error) {
	return nil, nil
}

type dashboardPropStore struct {
	props    map[uuid.UUID]*domain.Property
	settings map[uuid.UUID]*domain.PropertySettings
	owners   map[uuid.UUID]map[uuid.UUID]bool
}

func (s *dashboardPropStore) IsOwner(_ context.Context, propertyID, userID uuid.UUID) (bool, error) {
	if s.owners == nil {
		return s.props[propertyID] != nil, nil
	}
	return s.owners[propertyID][userID], nil
}

func (s *dashboardPropStore) GetByID(_ context.Context, id uuid.UUID) (*domain.Property, error) {
	p := s.props[id]
	if p == nil {
		return nil, fmt.Errorf("property not found")
	}
	return p, nil
}

func (s *dashboardPropStore) List(context.Context) ([]domain.Property, error) {
	return nil, nil
}

func (s *dashboardPropStore) GetByOwnerPhone(context.Context, string) (*domain.Property, error) {
	return nil, nil
}

func (s *dashboardPropStore) GetByInviteCode(context.Context, string) (*domain.Property, error) {
	return nil, nil
}

func (s *dashboardPropStore) Create(_ context.Context, p *domain.Property) error {
	if s.props == nil {
		s.props = make(map[uuid.UUID]*domain.Property)
	}
	if p.ID == uuid.Nil {
		p.ID = uuid.New()
	}
	s.props[p.ID] = p
	return nil
}

func (s *dashboardPropStore) GetSettings(_ context.Context, pid uuid.UUID) (*domain.PropertySettings, error) {
	if s.settings != nil && s.settings[pid] != nil {
		return s.settings[pid], nil
	}
	st := domain.DefaultPropertySettings(pid)
	return &st, nil
}

func (s *dashboardPropStore) UpsertSettings(_ context.Context, st *domain.PropertySettings) error {
	if s.settings == nil {
		s.settings = make(map[uuid.UUID]*domain.PropertySettings)
	}
	s.settings[st.PropertyID] = st
	return nil
}

func (s *dashboardPropStore) UpdatePaymentMode(_ context.Context, id uuid.UUID, mode string) error {
	if s.props != nil && s.props[id] != nil {
		s.props[id].PaymentMode = mode
	}
	return nil
}

type dashboardGamificationStore struct {
	gamification.Store
	floors []domain.Floor
	rooms  []domain.Room
}

func (s *dashboardGamificationStore) ListFloors(_ context.Context, _ uuid.UUID) ([]domain.Floor, error) {
	return s.floors, nil
}

func (s *dashboardGamificationStore) ListRooms(_ context.Context, _ uuid.UUID) ([]domain.Room, error) {
	return s.rooms, nil
}

func TestOwnerOccupancy_ComputesCorrectMetrics(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "test_secret_for_occupancy"
	propID := uuid.New()
	userID := uuid.New()

	ownerUser := &domain.User{
		ID:         userID,
		PropertyID: &propID,
		Role:       domain.RoleOwner,
	}
	token, err := issueTestToken(jwtSecret, ownerUser)
	if err != nil {
		t.Fatalf("IssueToken failed: %v", err)
	}

	tenants := map[uuid.UUID]*domain.Tenant{
		uuid.New(): {ID: uuid.New(), PropertyID: propID, Status: domain.TenantStatusActive},
		uuid.New(): {ID: uuid.New(), PropertyID: propID, Status: domain.TenantStatusActive},
		uuid.New(): {ID: uuid.New(), PropertyID: propID, Status: domain.TenantStatusVacated}, // Ignored
	}

	h := &Handlers{
		Deps: Deps{
			JWTSecret:   jwtSecret,
			TenantStore: &dashboardTenantStore{tenants: tenants},
		},
	}

	r := gin.New()
	ownerGroup := r.Group("/owner", auth.RequireOwner(jwtSecret, nil))
	ownerGroup.GET("/occupancy", h.OwnerOccupancy)

	req := httptest.NewRequest(http.MethodGet, "/owner/occupancy", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
	}

	var res struct {
		OccupiedBeds int     `json:"occupied_beds"`
		VacantBeds   int     `json:"vacant_beds"`
		RatePct      float64 `json:"occupancy_rate_pct"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}

	if res.OccupiedBeds != 2 {
		t.Errorf("expected 2 active occupied beds, got %d", res.OccupiedBeds)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"reserved_beds", "over_capacity_beds", "available_normal_beds", "occupancy_revision"} {
		if raw[key] == nil {
			t.Fatalf("response missing admission field %q", key)
		}
	}
}

type errorGamificationStore struct {
	dashboardGamificationStore
	listFloorsErr error
}

func (s *errorGamificationStore) ListFloors(_ context.Context, _ uuid.UUID) ([]domain.Floor, error) {
	if s.listFloorsErr != nil {
		return nil, s.listFloorsErr
	}
	return s.dashboardGamificationStore.ListFloors(context.Background(), uuid.Nil)
}

func TestOwnerOccupancy_FailsClosedOnStoreError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "test_secret_for_occupancy"
	propID := uuid.New()
	userID := uuid.New()

	ownerUser := &domain.User{
		ID:         userID,
		PropertyID: &propID,
		Role:       domain.RoleOwner,
	}
	token, err := issueTestToken(jwtSecret, ownerUser)
	if err != nil {
		t.Fatalf("IssueToken failed: %v", err)
	}

	h := &Handlers{
		Deps: Deps{
			JWTSecret:         jwtSecret,
			GamificationStore: &errorGamificationStore{listFloorsErr: errors.New("db error")},
		},
	}

	r := gin.New()
	ownerGroup := r.Group("/owner", auth.RequireOwner(jwtSecret, nil))
	ownerGroup.GET("/occupancy", h.OwnerOccupancy)

	req := httptest.NewRequest(http.MethodGet, "/owner/occupancy", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 InternalServerError per INV-015, got %d: %s", w.Code, w.Body.String())
	}
}

func TestOwnerOccupancy_FloorWiseAndVacantRoomsTieOut(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "test_secret_for_floor_occupancy"
	propID := uuid.New()
	userID := uuid.New()

	ownerUser := &domain.User{
		ID:         userID,
		PropertyID: &propID,
		Role:       domain.RoleOwner,
	}
	token, err := issueTestToken(jwtSecret, ownerUser)
	if err != nil {
		t.Fatalf("IssueToken failed: %v", err)
	}

	floor1ID := uuid.New()
	floor2ID := uuid.New()

	floors := []domain.Floor{
		{ID: floor1ID, PropertyID: propID, FloorNumber: 1, Name: "Ground Floor"},
		{ID: floor2ID, PropertyID: propID, FloorNumber: 2, Name: "First Floor"},
	}

	r101ID := uuid.New()
	r102ID := uuid.New()
	r103ID := uuid.New()
	r201ID := uuid.New()
	r202ID := uuid.New()

	rooms := []domain.Room{
		{ID: r101ID, PropertyID: propID, FloorId: floor1ID, RoomNumber: "101", Capacity: 2},
		{ID: r102ID, PropertyID: propID, FloorId: floor1ID, RoomNumber: "102", Capacity: 2},
		{ID: r103ID, PropertyID: propID, FloorId: floor1ID, RoomNumber: "103", Capacity: 1}, // Vacant
		{ID: r201ID, PropertyID: propID, FloorId: floor2ID, RoomNumber: "201", Capacity: 3},
		{ID: r202ID, PropertyID: propID, FloorId: floor2ID, RoomNumber: "202", Capacity: 2}, // Vacant
	}

	r101Num := "101"
	r102Num := "102"
	r201Num := "201"

	tenants := map[uuid.UUID]*domain.Tenant{
		uuid.New(): {ID: uuid.New(), PropertyID: propID, Name: "Alice", RoomID: &r101ID, RoomNumber: &r101Num, Status: domain.TenantStatusActive},
		uuid.New(): {ID: uuid.New(), PropertyID: propID, Name: "Bob", RoomID: &r101ID, RoomNumber: &r101Num, Status: domain.TenantStatusActive},
		uuid.New(): {ID: uuid.New(), PropertyID: propID, Name: "Charlie", RoomID: &r102ID, RoomNumber: &r102Num, Status: domain.TenantStatusActive},
		uuid.New(): {ID: uuid.New(), PropertyID: propID, Name: "David", RoomID: &r201ID, RoomNumber: &r201Num, Status: domain.TenantStatusActive},
		uuid.New(): {ID: uuid.New(), PropertyID: propID, Name: "Eva", RoomID: &r201ID, RoomNumber: &r201Num, Status: domain.TenantStatusActive},
	}

	h := &Handlers{
		Deps: Deps{
			JWTSecret:         jwtSecret,
			TenantStore:       &dashboardTenantStore{tenants: tenants},
			GamificationStore: &dashboardGamificationStore{floors: floors, rooms: rooms},
		},
	}

	r := gin.New()
	ownerGroup := r.Group("/owner", auth.RequireOwner(jwtSecret, nil))
	ownerGroup.GET("/occupancy", h.OwnerOccupancy)

	req := httptest.NewRequest(http.MethodGet, "/owner/occupancy", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
	}

	var res struct {
		PropertyID       uuid.UUID        `json:"property_id"`
		TotalRooms       int              `json:"total_rooms"`
		OccupiedRooms    int              `json:"occupied_rooms"`
		VacantRooms      int              `json:"vacant_rooms"`
		CapacityBeds     int              `json:"capacity_beds"`
		OccupiedBeds     int              `json:"occupied_beds"`
		VacantBeds       int              `json:"vacant_beds"`
		OccupancyRatePct float64          `json:"occupancy_rate_pct"`
		Floors           []FloorOccupancy `json:"floors"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}

	// 1. Property-wide tie-out checks
	if res.TotalRooms != 5 {
		t.Errorf("expected 5 total rooms, got %d", res.TotalRooms)
	}
	if res.OccupiedRooms != 3 {
		t.Errorf("expected 3 occupied rooms (101, 102, 201), got %d", res.OccupiedRooms)
	}
	if res.VacantRooms != 2 {
		t.Errorf("expected exactly 2 vacant rooms (103, 202), got %d", res.VacantRooms)
	}
	if res.TotalRooms != res.OccupiedRooms+res.VacantRooms {
		t.Errorf("rooms tie-out failed: total(%d) != occupied(%d) + vacant(%d)", res.TotalRooms, res.OccupiedRooms, res.VacantRooms)
	}
	if res.CapacityBeds != 10 {
		t.Errorf("expected 10 total capacity beds, got %d", res.CapacityBeds)
	}
	if res.OccupiedBeds != 5 {
		t.Errorf("expected 5 occupied beds, got %d", res.OccupiedBeds)
	}
	if res.VacantBeds != 5 {
		t.Errorf("expected 5 vacant beds, got %d", res.VacantBeds)
	}
	if res.OccupancyRatePct != 50.0 {
		t.Errorf("expected 50%% occupancy, got %.2f%%", res.OccupancyRatePct)
	}

	// 2. Floor-wise checks
	if len(res.Floors) != 2 {
		t.Fatalf("expected 2 floors, got %d", len(res.Floors))
	}

	// Floor 1 (Ground Floor)
	f1 := res.Floors[0]
	if f1.FloorNumber != 1 || f1.FloorName != "Ground Floor" {
		t.Errorf("unexpected floor 1: %+v", f1)
	}
	if f1.TotalRooms != 3 || f1.OccupiedRooms != 2 || f1.VacantRooms != 1 {
		t.Errorf("floor 1 room counts mismatch: total=%d, occ=%d, vac=%d (expected 3, 2, 1)", f1.TotalRooms, f1.OccupiedRooms, f1.VacantRooms)
	}
	if f1.CapacityBeds != 5 || f1.OccupiedBeds != 3 || f1.VacantBeds != 2 {
		t.Errorf("floor 1 bed counts mismatch: cap=%d, occ=%d, vac=%d (expected 5, 3, 2)", f1.CapacityBeds, f1.OccupiedBeds, f1.VacantBeds)
	}
	if f1.OccupancyRatePct != 60.0 {
		t.Errorf("floor 1 expected 60%% occupancy, got %.2f%%", f1.OccupancyRatePct)
	}
	// Verify room 103 is vacant
	var found103Vacant bool
	for _, rm := range f1.Rooms {
		if rm.RoomNumber == "103" && rm.IsVacant && rm.VacantBeds == 1 {
			found103Vacant = true
		}
	}
	if !found103Vacant {
		t.Errorf("expected room 103 on floor 1 to be vacant with 1 vacant bed")
	}

	// Floor 2 (First Floor)
	f2 := res.Floors[1]
	if f2.FloorNumber != 2 || f2.FloorName != "First Floor" {
		t.Errorf("unexpected floor 2: %+v", f2)
	}
	if f2.TotalRooms != 2 || f2.OccupiedRooms != 1 || f2.VacantRooms != 1 {
		t.Errorf("floor 2 room counts mismatch: total=%d, occ=%d, vac=%d (expected 2, 1, 1)", f2.TotalRooms, f2.OccupiedRooms, f2.VacantRooms)
	}
	if f2.CapacityBeds != 5 || f2.OccupiedBeds != 2 || f2.VacantBeds != 3 {
		t.Errorf("floor 2 bed counts mismatch: cap=%d, occ=%d, vac=%d (expected 5, 2, 3)", f2.CapacityBeds, f2.OccupiedBeds, f2.VacantBeds)
	}
	if f2.OccupancyRatePct != 40.0 {
		t.Errorf("floor 2 expected 40%% occupancy, got %.2f%%", f2.OccupancyRatePct)
	}
	// Verify room 202 is vacant
	var found202Vacant bool
	for _, rm := range f2.Rooms {
		if rm.RoomNumber == "202" && rm.IsVacant && rm.VacantBeds == 2 {
			found202Vacant = true
		}
	}
	if !found202Vacant {
		t.Errorf("expected room 202 on floor 2 to be vacant with 2 vacant beds")
	}
}

func TestBulkMarkCashPaid_PreviewFiltersEligible(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "test_secret_bulk_preview"
	propID := uuid.New()
	userID := uuid.New()

	ownerUser := &domain.User{ID: userID, PropertyID: &propID, Role: domain.RoleOwner}
	token, _ := issueTestToken(jwtSecret, ownerUser)

	due1 := uuid.New()
	due2 := uuid.New()
	due3 := uuid.New()
	tenant1 := uuid.New()

	dues := map[uuid.UUID]*domain.Due{
		due1: {ID: due1, PropertyID: propID, TenantID: tenant1, Amount: 100000, Status: domain.DueStatusPending, DueDate: time.Now()},
		due2: {ID: due2, PropertyID: propID, TenantID: tenant1, Amount: 50000, Status: domain.DueStatusPartial, DueDate: time.Now()},
		due3: {ID: due3, PropertyID: propID, TenantID: tenant1, Amount: 75000, Status: domain.DueStatusPaid, DueDate: time.Now()}, // Already paid
	}

	h := &Handlers{
		Deps: Deps{
			JWTSecret:   jwtSecret,
			DueStore:    &dashboardDueStore{dues: dues},
			TenantStore: &dashboardTenantStore{tenants: map[uuid.UUID]*domain.Tenant{tenant1: {ID: tenant1, Name: "Test Tenant"}}},
		},
	}

	r := gin.New()
	ownerGroup := r.Group("/owner", auth.RequireOwner(jwtSecret, nil))
	ownerGroup.POST("/dues/bulk-mark-paid/preview", h.BulkMarkCashPaidPreview)

	body := fmt.Sprintf(`{"due_ids":["%s", "%s", "%s"]}`, due1, due2, due3)
	req := httptest.NewRequest(http.MethodPost, "/owner/dues/bulk-mark-paid/preview", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
	}

	var res struct {
		EligibleCount     int     `json:"eligible_count"`
		TotalAmountPaise  int64   `json:"total_amount_paise"`
		TotalAmountRupees float64 `json:"total_amount_rupees"`
		SkippedDues       []struct {
			DueID  string `json:"due_id"`
			Reason string `json:"reason"`
		} `json:"skipped_dues"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if res.EligibleCount != 2 {
		t.Errorf("expected 2 eligible dues, got %d", res.EligibleCount)
	}
	if res.TotalAmountPaise != 150000 {
		t.Errorf("expected 150000 paise (100000+50000), got %d", res.TotalAmountPaise)
	}
	expectedRupees := float64(res.TotalAmountPaise) / 100.0
	if res.TotalAmountRupees != expectedRupees || res.TotalAmountRupees != 1500.0 {
		t.Errorf("expected %.2f rupees, got %.2f (paise: %d)", expectedRupees, res.TotalAmountRupees, res.TotalAmountPaise)
	}
	if len(res.SkippedDues) != 1 || res.SkippedDues[0].Reason != "paid" {
		t.Errorf("expected 1 skipped paid due, got %+v", res.SkippedDues)
	}
}

func TestBulkMarkCashPaid_ConfirmRejectsMismatchedTotal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "test_secret_bulk_confirm_err"
	propID := uuid.New()
	userID := uuid.New()

	ownerUser := &domain.User{ID: userID, PropertyID: &propID, Role: domain.RoleOwner}
	token, _ := issueTestToken(jwtSecret, ownerUser)

	dueID := uuid.New()
	dues := map[uuid.UUID]*domain.Due{
		dueID: {ID: dueID, PropertyID: propID, Amount: 100000, Status: domain.DueStatusPending},
	}

	h := &Handlers{
		Deps: Deps{
			JWTSecret: jwtSecret,
			DueStore:  &dashboardDueStore{dues: dues},
		},
	}

	r := gin.New()
	ownerGroup := r.Group("/owner", auth.RequireOwner(jwtSecret, nil))
	ownerGroup.POST("/dues/bulk-mark-paid/confirm", h.BulkMarkCashPaidConfirm)

	// User types 90,000 instead of 100,000 -> mismatch protection must trigger
	body := fmt.Sprintf(`{"due_ids":["%s"], "confirmed_total_paise": 90000}`, dueID)
	req := httptest.NewRequest(http.MethodPost, "/owner/dues/bulk-mark-paid/confirm", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for mismatched total, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "total amount mismatch") {
		t.Errorf("expected mismatch error message, got %s", w.Body.String())
	}
}

func TestBulkMarkCashPaid_ConfirmAppliesPayments(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "test_secret_bulk_confirm_ok"
	propID := uuid.New()
	userID := uuid.New()

	ownerUser := &domain.User{ID: userID, PropertyID: &propID, Role: domain.RoleOwner}
	token, _ := issueTestToken(jwtSecret, ownerUser)

	due1 := uuid.New()
	due2 := uuid.New()
	dues := map[uuid.UUID]*domain.Due{
		due1: {ID: due1, PropertyID: propID, Amount: 50000, Status: domain.DueStatusPending},
		due2: {ID: due2, PropertyID: propID, Amount: 75000, Status: domain.DueStatusPending},
	}

	var paidCount int
	// Override MarkCashPaid
	payStub := &testMarkCashPaidService{
		onMarkPaid: func(dueID uuid.UUID, amt int64, uid uuid.UUID, note string) (*domain.Payment, error) {
			paidCount++
			return &domain.Payment{ID: uuid.New(), DueID: dueID, Amount: amt, MatchedBy: domain.MatchedByCash}, nil
		},
	}

	h := &Handlers{
		Deps: Deps{
			JWTSecret: jwtSecret,
			DueStore:  &dashboardDueStore{dues: dues},
			Payments:  payStub,
		},
	}

	r := gin.New()
	ownerGroup := r.Group("/owner", auth.RequireOwner(jwtSecret, nil))
	ownerGroup.POST("/dues/bulk-mark-paid/confirm", h.BulkMarkCashPaidConfirm)

	body := fmt.Sprintf(`{"due_ids":["%s", "%s"], "confirmed_total_paise": 125000, "note": "Cash handover"}`, due1, due2)
	req := httptest.NewRequest(http.MethodPost, "/owner/dues/bulk-mark-paid/confirm", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
	}

	var res struct {
		BatchRef          string `json:"batch_ref"`
		SettledCount      int    `json:"settled_count"`
		TotalSettledPaise int64  `json:"total_settled_paise"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if res.SettledCount != 2 || paidCount != 2 {
		t.Errorf("expected 2 settled dues, got %d (paidCount: %d)", res.SettledCount, paidCount)
	}
	if res.TotalSettledPaise != 125000 {
		t.Errorf("expected total 125000 paise, got %d", res.TotalSettledPaise)
	}
	if !strings.HasPrefix(res.BatchRef, "bulk_cash_") {
		t.Errorf("expected batch ref starting with bulk_cash_, got %s", res.BatchRef)
	}
}

type testMarkCashPaidService struct {
	*sandboxPaymentService
	onMarkPaid func(dueID uuid.UUID, amt int64, uid uuid.UUID, note string) (*domain.Payment, error)
}

func (s *testMarkCashPaidService) MarkCashPaid(_ context.Context, dueID uuid.UUID, amt int64, uid uuid.UUID, note string) (*domain.Payment, error) {
	if s.onMarkPaid != nil {
		return s.onMarkPaid(dueID, amt, uid, note)
	}
	return &domain.Payment{DueID: dueID, Amount: amt}, nil
}

type mockCalendarTokenStore struct {
	tokens        map[string]time.Time
	revokedTokens map[string]time.Time
	insertErr     error
	lookupErr     error
	revokeErr     error
}

func newMockCalendarTokenStore() *mockCalendarTokenStore {
	return &mockCalendarTokenStore{
		tokens:        make(map[string]time.Time),
		revokedTokens: make(map[string]time.Time),
	}
}

func (m *mockCalendarTokenStore) InsertToken(_ context.Context, _ uuid.UUID, tokenHash string, expiresAt time.Time) error {
	if m.insertErr != nil {
		return m.insertErr
	}
	m.tokens[tokenHash] = expiresAt
	return nil
}

func (m *mockCalendarTokenStore) GetActiveToken(_ context.Context, _ uuid.UUID) (bool, time.Time, error) {
	if m.lookupErr != nil {
		return false, time.Time{}, m.lookupErr
	}
	now := time.Now().UTC()
	for h, exp := range m.tokens {
		if _, revoked := m.revokedTokens[h]; revoked {
			continue
		}
		if exp.IsZero() || exp.After(now) {
			return true, exp, nil
		}
	}
	return false, time.Time{}, nil
}

func (m *mockCalendarTokenStore) GetTokenRevocation(_ context.Context, _ uuid.UUID, tokenHash string) (bool, bool, error) {
	if m.lookupErr != nil {
		return false, false, m.lookupErr
	}
	if _, ok := m.tokens[tokenHash]; !ok {
		return false, false, nil
	}
	_, isRevoked := m.revokedTokens[tokenHash]
	return isRevoked, true, nil
}

func (m *mockCalendarTokenStore) RevokeTokens(_ context.Context, _ uuid.UUID) (int64, error) {
	if m.revokeErr != nil {
		return 0, m.revokeErr
	}
	count := int64(0)
	for h := range m.tokens {
		if _, already := m.revokedTokens[h]; !already {
			m.revokedTokens[h] = time.Now()
			count++
		}
	}
	return count, nil
}

func TestOwnerCalendar_TokenAndFeedGeneration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "calendar_test_secret_123"
	propID := uuid.New()
	userID := uuid.New()

	ownerUser := &domain.User{ID: userID, PropertyID: &propID, Role: domain.RoleOwner}
	token, _ := issueTestToken(jwtSecret, ownerUser)

	dueID1 := uuid.New()
	dueID2 := uuid.New()
	dueDate := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)

	dues := map[uuid.UUID]*domain.Due{
		dueID1: {ID: dueID1, PropertyID: propID, TenantID: uuid.New(), Amount: 1500000, Status: domain.DueStatusPending, DueDate: dueDate},
		dueID2: {ID: dueID2, PropertyID: propID, TenantID: uuid.New(), Amount: 1200000, Status: domain.DueStatusPending, DueDate: dueDate},
	}
	props := map[uuid.UUID]*domain.Property{
		propID: {ID: propID, Name: "Green View Residency"},
	}

	mockStore := newMockCalendarTokenStore()

	h := &Handlers{
		Deps: Deps{
			JWTSecret:          jwtSecret,
			MagicLinkBaseURL:   "https://pay.pgcashflow.com",
			PropertyStore:      &dashboardPropStore{props: props},
			DueStore:           &dashboardDueStore{dues: dues},
			CalendarTokenStore: mockStore,
		},
	}

	r := gin.New()
	ownerGroup := r.Group("/owner", auth.RequireOwner(jwtSecret, nil))
	ownerGroup.POST("/calendar/token", h.OwnerGetCalendarToken)
	ownerGroup.POST("/calendar/revoke", h.OwnerRevokeCalendarToken)
	r.GET("/api/owner/calendar.ics", h.OwnerCalendarICS)

	// 1. Create calendar subscription URL via POST
	reqToken := httptest.NewRequest(http.MethodPost, "/owner/calendar/token", nil)
	reqToken.Header.Set("Authorization", "Bearer "+token)
	wToken := httptest.NewRecorder()
	r.ServeHTTP(wToken, reqToken)

	if wToken.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for calendar token, got %d: %s", wToken.Code, wToken.Body.String())
	}

	var tokenRes struct {
		Token       string `json:"token"`
		CalendarURL string `json:"calendar_url"`
		Active      bool   `json:"active"`
		Reused      bool   `json:"reused"`
	}
	_ = json.Unmarshal(wToken.Body.Bytes(), &tokenRes)

	if tokenRes.Token == "" || !strings.Contains(tokenRes.CalendarURL, "/api/owner/calendar.ics?token=") {
		t.Fatalf("unexpected token response: %+v", tokenRes)
	}
	if !tokenRes.Active || tokenRes.Reused {
		t.Fatalf("expected active=true, reused=false on first create, got %+v", tokenRes)
	}

	// 1b. Repeating POST without rotate=true must reuse the active token without inserting a new row
	reqReuse := httptest.NewRequest(http.MethodPost, "/owner/calendar/token", nil)
	reqReuse.Header.Set("Authorization", "Bearer "+token)
	wReuse := httptest.NewRecorder()
	r.ServeHTTP(wReuse, reqReuse)
	if wReuse.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on repeated calendar token POST, got %d: %s", wReuse.Code, wReuse.Body.String())
	}
	var reuseRes struct {
		Active bool `json:"active"`
		Reused bool `json:"reused"`
	}
	_ = json.Unmarshal(wReuse.Body.Bytes(), &reuseRes)
	if !reuseRes.Active || !reuseRes.Reused {
		t.Fatalf("expected active=true, reused=true on repeat POST, got %+v", reuseRes)
	}
	if len(mockStore.tokens) != 1 {
		t.Fatalf("expected 1 stored calendar token after repeat POST, got %d", len(mockStore.tokens))
	}

	// 2. Access feed without token -> 401 Unauthorized
	reqNoTok := httptest.NewRequest(http.MethodGet, "/api/owner/calendar.ics", nil)
	wNoTok := httptest.NewRecorder()
	r.ServeHTTP(wNoTok, reqNoTok)
	if wNoTok.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing calendar token, got %d", wNoTok.Code)
	}

	// 3. Access feed with tampered token -> 401 Unauthorized
	reqBadTok := httptest.NewRequest(http.MethodGet, "/api/owner/calendar.ics?token=bad.tampered.token", nil)
	wBadTok := httptest.NewRecorder()
	r.ServeHTTP(wBadTok, reqBadTok)
	if wBadTok.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid calendar token, got %d", wBadTok.Code)
	}

	// 4. Access feed with valid token -> 200 OK text/calendar
	reqFeed := httptest.NewRequest(http.MethodGet, "/api/owner/calendar.ics?token="+tokenRes.Token, nil)
	wFeed := httptest.NewRecorder()
	r.ServeHTTP(wFeed, reqFeed)

	if wFeed.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for calendar feed, got %d: %s", wFeed.Code, wFeed.Body.String())
	}

	contentType := wFeed.Header().Get("Content-Type")
	if !strings.Contains(contentType, "text/calendar") {
		t.Errorf("expected text/calendar content type, got %s", contentType)
	}

	feedBody := wFeed.Body.String()
	if !strings.Contains(feedBody, "BEGIN:VCALENDAR") || !strings.Contains(feedBody, "END:VCALENDAR") {
		t.Errorf("malformed iCalendar body: %s", feedBody)
	}
	if !strings.Contains(feedBody, "DTSTART;VALUE=DATE:20261005") {
		t.Errorf("missing event date in calendar: %s", feedBody)
	}
	if !strings.Contains(feedBody, "SUMMARY:Rent Due: 2 dues (₹27000)") {
		t.Errorf("expected aggregated summary (2 dues totaling ₹27,000), got:\n%s", feedBody)
	}

	// Verify privacy/anonymity: no tenant sensitive info in calendar
	if strings.Contains(feedBody, "tenant") || strings.Contains(feedBody, "phone") {
		t.Errorf("feed leaked sensitive personal data: %s", feedBody)
	}

	// 5. Revoke calendar token
	reqRevoke := httptest.NewRequest(http.MethodPost, "/owner/calendar/revoke", nil)
	reqRevoke.Header.Set("Authorization", "Bearer "+token)
	wRevoke := httptest.NewRecorder()
	r.ServeHTTP(wRevoke, reqRevoke)
	if wRevoke.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for calendar revoke, got %d: %s", wRevoke.Code, wRevoke.Body.String())
	}

	// 6. Security Check: Access feed AGAIN with revoked token -> 401 Unauthorized
	reqFeedRevoked := httptest.NewRequest(http.MethodGet, "/api/owner/calendar.ics?token="+tokenRes.Token, nil)
	wFeedRevoked := httptest.NewRecorder()
	r.ServeHTTP(wFeedRevoked, reqFeedRevoked)
	if wFeedRevoked.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized for revoked token, got %d: %s", wFeedRevoked.Code, wFeedRevoked.Body.String())
	}
	if !strings.Contains(wFeedRevoked.Body.String(), "calendar token revoked") {
		t.Fatalf("expected 'calendar token revoked' response body, got %s", wFeedRevoked.Body.String())
	}

	// 7. Security Check: Access feed with validly signed but unrecorded token -> 401 Unauthorized
	unrecordedTok := generateCalendarToken(propID, deriveCalendarFeedSecret(jwtSecret), time.Now().UTC().Add(20*24*time.Hour))
	reqFeedUnrecorded := httptest.NewRequest(http.MethodGet, "/api/owner/calendar.ics?token="+unrecordedTok, nil)
	wFeedUnrecorded := httptest.NewRecorder()
	r.ServeHTTP(wFeedUnrecorded, reqFeedUnrecorded)
	if wFeedUnrecorded.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized for unrecorded token, got %d: %s", wFeedUnrecorded.Code, wFeedUnrecorded.Body.String())
	}
	if !strings.Contains(wFeedUnrecorded.Body.String(), "calendar token not found or invalid") {
		t.Fatalf("expected 'calendar token not found or invalid' response, got %s", wFeedUnrecorded.Body.String())
	}

	// 8. Security Check: Database lookup error -> 503 Service Unavailable (fail-closed)
	mockStore.lookupErr = errors.New("simulated database connection failure")
	reqFeedDBErr := httptest.NewRequest(http.MethodGet, "/api/owner/calendar.ics?token="+tokenRes.Token, nil)
	wFeedDBErr := httptest.NewRecorder()
	r.ServeHTTP(wFeedDBErr, reqFeedDBErr)
	if wFeedDBErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 Service Unavailable on DB error, got %d: %s", wFeedDBErr.Code, wFeedDBErr.Body.String())
	}
	mockStore.lookupErr = nil

	// 9. Security Check: Database insert failure on token generation/rotation -> 500 Internal Server Error
	mockStore.insertErr = errors.New("simulated database insert failure")
	reqTokenFail := httptest.NewRequest(http.MethodPost, "/owner/calendar/token?rotate=true", nil)
	reqTokenFail.Header.Set("Authorization", "Bearer "+token)
	wTokenFail := httptest.NewRecorder()
	r.ServeHTTP(wTokenFail, reqTokenFail)
	if wTokenFail.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 Internal Server Error when token insert fails, got %d: %s", wTokenFail.Code, wTokenFail.Body.String())
	}
	mockStore.insertErr = nil
}

func TestVerifyCalendarToken_SecurityEdgeCases(t *testing.T) {
	secret := "calendar_super_secret_key_456"
	propA := uuid.New()
	propB := uuid.New()

	// 1. Valid token
	validTok := generateCalendarToken(propA, secret)
	gotPID, ok := verifyCalendarToken(validTok, secret)
	if !ok || gotPID != propA {
		t.Fatalf("expected valid token to verify for propA (%s), got (%s, %v)", propA, gotPID, ok)
	}

	// 2. Expired token
	past := time.Now().UTC().Add(-2 * time.Hour)
	expiredTok := generateCalendarToken(propA, secret, past)
	if gotPID, ok := verifyCalendarToken(expiredTok, secret); ok || gotPID != uuid.Nil {
		t.Fatalf("expected expired token to be rejected, got (%s, %v)", gotPID, ok)
	}

	// 3. Tampered property ID (cross-property attack: replace propA with propB in payload)
	parts := strings.Split(validTok, ".")
	if len(parts) != 3 {
		t.Fatalf("unexpected token format: %s", validTok)
	}
	tamperedPropTok := fmt.Sprintf("%s.%s.%s", propB.String(), parts[1], parts[2])
	if gotPID, ok := verifyCalendarToken(tamperedPropTok, secret); ok || gotPID != uuid.Nil {
		t.Fatalf("expected tampered property ID to be rejected by signature check, got (%s, %v)", gotPID, ok)
	}

	// 4. Forged/tampered signature
	tamperedSigTok := fmt.Sprintf("%s.%s.abcdef1234567890abcdef1234567890", propA.String(), parts[1])
	if gotPID, ok := verifyCalendarToken(tamperedSigTok, secret); ok || gotPID != uuid.Nil {
		t.Fatalf("expected tampered signature to be rejected, got (%s, %v)", gotPID, ok)
	}

	// 5. Wrong secret
	wrongSecret := "another_secret_entirely_789"
	if gotPID, ok := verifyCalendarToken(validTok, wrongSecret); ok || gotPID != uuid.Nil {
		t.Fatalf("expected token verified against wrong secret to fail, got (%s, %v)", gotPID, ok)
	}

	// 6. Malformed token formats
	malformedCases := []string{
		"",
		"singlepart",
		"two.parts",
		"four.parts.in.token",
		"not-a-valid-uuid." + parts[1] + "." + parts[2],
		propA.String() + ".not-a-timestamp." + parts[2],
	}
	for _, tc := range malformedCases {
		if gotPID, ok := verifyCalendarToken(tc, secret); ok || gotPID != uuid.Nil {
			t.Errorf("expected malformed token %q to be rejected, got (%s, %v)", tc, gotPID, ok)
		}
	}

	// 7. Endpoint refusal for expired token
	r := gin.New()
	h := &Handlers{
		Deps: Deps{
			JWTSecret: secret,
		},
	}
	r.GET("/api/owner/calendar.ics", h.OwnerCalendarICS)
	reqExpired := httptest.NewRequest(http.MethodGet, "/api/owner/calendar.ics?token="+expiredTok, nil)
	wExpired := httptest.NewRecorder()
	r.ServeHTTP(wExpired, reqExpired)
	if wExpired.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 for expired token, got %d", wExpired.Code)
	}
}

func TestOwnerPropertySettings_GetAndPatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "test_secret_for_settings"
	propID := uuid.New()
	userID := uuid.New()

	ownerUser := &domain.User{
		ID:         userID,
		PropertyID: &propID,
		Role:       domain.RoleOwner,
	}
	token, err := issueTestToken(jwtSecret, ownerUser)
	if err != nil {
		t.Fatalf("IssueToken failed: %v", err)
	}

	propStore := &dashboardPropStore{
		props: map[uuid.UUID]*domain.Property{
			propID: {
				ID:   propID,
				Name: "Settings Test PG",
			},
		},
	}

	d := Deps{
		PropertyStore: propStore,
		JWTSecret:     jwtSecret,
	}
	r := NewRouter(d)

	// 1. GET /api/owner/settings -> returns default settings
	reqGet := httptest.NewRequest(http.MethodGet, "/api/owner/settings", nil)
	reqGet.Header.Set("Authorization", "Bearer "+token)
	wGet := httptest.NewRecorder()
	r.ServeHTTP(wGet, reqGet)

	if wGet.Code != http.StatusOK {
		t.Fatalf("expected 200 OK getting settings, got %d: %s", wGet.Code, wGet.Body.String())
	}
	var getRes struct {
		Settings domain.PropertySettings `json:"settings"`
	}
	if err := json.Unmarshal(wGet.Body.Bytes(), &getRes); err != nil {
		t.Fatalf("unmarshal settings: %v", err)
	}
	if getRes.Settings.PayoutAutoDispatch != false {
		t.Errorf("expected default PayoutAutoDispatch to be false, got true")
	}
	if getRes.Settings.ReminderCatchUpDays != 2 {
		t.Errorf("expected default ReminderCatchUpDays to be 2, got %d", getRes.Settings.ReminderCatchUpDays)
	}

	// 2. PATCH /api/owner/settings -> update settings
	patchBody := `{"payout_auto_dispatch": true, "reminder_catch_up_days": 4}`
	reqPatch := httptest.NewRequest(http.MethodPatch, "/api/owner/settings", strings.NewReader(patchBody))
	reqPatch.Header.Set("Authorization", "Bearer "+token)
	reqPatch.Header.Set("Content-Type", "application/json")
	wPatch := httptest.NewRecorder()
	r.ServeHTTP(wPatch, reqPatch)

	if wPatch.Code != http.StatusOK {
		t.Fatalf("expected 200 OK updating settings, got %d: %s", wPatch.Code, wPatch.Body.String())
	}
	var patchRes struct {
		Settings domain.PropertySettings `json:"settings"`
	}
	if err := json.Unmarshal(wPatch.Body.Bytes(), &patchRes); err != nil {
		t.Fatalf("unmarshal patch settings: %v", err)
	}
	if patchRes.Settings.PayoutAutoDispatch != true {
		t.Errorf("expected updated PayoutAutoDispatch to be true, got false")
	}
	if patchRes.Settings.ReminderCatchUpDays != 4 {
		t.Errorf("expected updated ReminderCatchUpDays to be 4, got %d", patchRes.Settings.ReminderCatchUpDays)
	}

	// 3. Subsequent GET /api/owner/settings -> reflects persisted update
	reqGet2 := httptest.NewRequest(http.MethodGet, "/api/owner/settings", nil)
	reqGet2.Header.Set("Authorization", "Bearer "+token)
	wGet2 := httptest.NewRecorder()
	r.ServeHTTP(wGet2, reqGet2)

	if wGet2.Code != http.StatusOK {
		t.Fatalf("expected 200 OK getting updated settings, got %d: %s", wGet2.Code, wGet2.Body.String())
	}
	var getRes2 struct {
		Settings domain.PropertySettings `json:"settings"`
	}
	_ = json.Unmarshal(wGet2.Body.Bytes(), &getRes2)
	if getRes2.Settings.PayoutAutoDispatch != true || getRes2.Settings.ReminderCatchUpDays != 4 {
		t.Errorf("persisted settings mismatch: %+v", getRes2.Settings)
	}
}

type mockDashboardEventsPublisher struct {
	events []domain.Event
}

func (m *mockDashboardEventsPublisher) Publish(_ context.Context, e domain.Event) error {
	m.events = append(m.events, e)
	return nil
}

func TestOwnerUpdatePropertySettings_AuditAndKYCProtection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	jwtSecret := "test-secret-key-32-bytes-long!!"
	ownerID := uuid.New()
	ownerUser := &domain.User{ID: ownerID, PropertyID: &propID, Role: domain.RoleOwner}
	token, _ := issueTestToken(jwtSecret, ownerUser)

	propStore := &dashboardPropStore{
		props: map[uuid.UUID]*domain.Property{
			propID: {ID: propID, Name: "Test PG"},
		},
		settings: map[uuid.UUID]*domain.PropertySettings{
			propID: {
				PropertyID: propID,
				ActiveModules: map[string]bool{
					"gamification": true,
					"kyc":          true,
					"meal_rsvp":    true,
				},
			},
		},
	}
	evPub := &mockDashboardEventsPublisher{}

	d := Deps{
		PropertyStore: propStore,
		JWTSecret:     jwtSecret,
		Events:        evPub,
	}
	r := NewRouter(d)

	// Owner attempts to disable KYC and meal_rsvp
	patchBody := `{"active_modules": {"kyc": false, "meal_rsvp": false}}`
	reqPatch := httptest.NewRequest(http.MethodPatch, "/api/owner/settings", strings.NewReader(patchBody))
	reqPatch.Header.Set("Authorization", "Bearer "+token)
	reqPatch.Header.Set("Content-Type", "application/json")
	wPatch := httptest.NewRecorder()
	r.ServeHTTP(wPatch, reqPatch)

	if wPatch.Code != http.StatusOK {
		t.Fatalf("expected 200 OK updating settings, got %d: %s", wPatch.Code, wPatch.Body.String())
	}
	var patchRes struct {
		Settings domain.PropertySettings `json:"settings"`
	}
	if err := json.Unmarshal(wPatch.Body.Bytes(), &patchRes); err != nil {
		t.Fatalf("unmarshal patch settings: %v", err)
	}

	// KYC must remain true per ADR-032 D6
	if patchRes.Settings.ActiveModules["kyc"] != true {
		t.Errorf("expected kyc module to remain true, got %v", patchRes.Settings.ActiveModules["kyc"])
	}
	// meal_rsvp must be disabled
	if patchRes.Settings.ActiveModules["meal_rsvp"] != false {
		t.Errorf("expected meal_rsvp module to be false, got %v", patchRes.Settings.ActiveModules["meal_rsvp"])
	}

	// Verify audit event published
	if len(evPub.events) != 1 {
		t.Fatalf("expected 1 audit event published, got %d", len(evPub.events))
	}
	if evPub.events[0].EventType != domain.EvtPropertySettingsChanged {
		t.Errorf("expected event type %s, got %s", domain.EvtPropertySettingsChanged, evPub.events[0].EventType)
	}
	if evPub.events[0].PropertyID != propID {
		t.Errorf("expected property ID %s, got %s", propID, evPub.events[0].PropertyID)
	}
}

func TestOwnerPaymentModeAndCashfreeReadiness(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	jwtSecret := "test-secret-key-32-bytes-long!!"
	ownerID := uuid.New()
	ownerUser := &domain.User{ID: ownerID, PropertyID: &propID, Role: domain.RoleOwner}
	token, _ := issueTestToken(jwtSecret, ownerUser)

	propStore := &dashboardPropStore{
		props: map[uuid.UUID]*domain.Property{
			propID: {ID: propID, Name: "Test PG", PaymentMode: domain.PaymentModeManual},
		},
	}

	d := Deps{
		PropertyStore: propStore,
		JWTSecret:     jwtSecret,
		CashfreeEnv:   "sandbox",
	}
	r := NewRouter(d)

	// 1. GET /api/owner/settings/cashfree-readiness when Collector has no cashfree
	reqReadiness := httptest.NewRequest(http.MethodGet, "/api/owner/settings/cashfree-readiness", nil)
	reqReadiness.Header.Set("Authorization", "Bearer "+token)
	wReadiness := httptest.NewRecorder()
	r.ServeHTTP(wReadiness, reqReadiness)

	if wReadiness.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", wReadiness.Code, wReadiness.Body.String())
	}
	var readyRes struct {
		Ready       bool   `json:"ready"`
		PaymentMode string `json:"payment_mode"`
		Reason      string `json:"reason"`
	}
	_ = json.Unmarshal(wReadiness.Body.Bytes(), &readyRes)
	if readyRes.Ready {
		t.Errorf("expected ready=false when Collector has no cashfree, got true")
	}
	if readyRes.PaymentMode != domain.PaymentModeManual {
		t.Errorf("expected payment_mode=manual, got %s", readyRes.PaymentMode)
	}

	// 2. PATCH /api/owner/settings with invalid payment_mode -> 400
	reqBad := httptest.NewRequest(http.MethodPatch, "/api/owner/settings", strings.NewReader(`{"payment_mode": "crypto"}`))
	reqBad.Header.Set("Authorization", "Bearer "+token)
	reqBad.Header.Set("Content-Type", "application/json")
	wBad := httptest.NewRecorder()
	r.ServeHTTP(wBad, reqBad)
	if wBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid payment mode, got %d", wBad.Code)
	}

	// 3. PATCH /api/owner/settings to cashfree when not ready -> 422
	reqCfBlocked := httptest.NewRequest(http.MethodPatch, "/api/owner/settings", strings.NewReader(`{"payment_mode": "cashfree"}`))
	reqCfBlocked.Header.Set("Authorization", "Bearer "+token)
	reqCfBlocked.Header.Set("Content-Type", "application/json")
	wCfBlocked := httptest.NewRecorder()
	r.ServeHTTP(wCfBlocked, reqCfBlocked)
	if wCfBlocked.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 when cashfree is dormant, got %d: %s", wCfBlocked.Code, wCfBlocked.Body.String())
	}

	// 4. Now configure mock collector with cashfree enabled
	collectorSvc := collector.New(nil, &fakeCashfreeOrders{})
	dReady := Deps{
		PropertyStore: propStore,
		JWTSecret:     jwtSecret,
		Collector:     collectorSvc,
		CashfreeEnv:   "sandbox",
	}
	rReady := NewRouter(dReady)

	// Verify readiness check is now true
	wReady2 := httptest.NewRecorder()
	rReady.ServeHTTP(wReady2, reqReadiness)
	_ = json.Unmarshal(wReady2.Body.Bytes(), &readyRes)
	if !readyRes.Ready {
		t.Errorf("expected ready=true when cashfree client is present, got false")
	}

	// 5. PATCH /api/owner/settings to cashfree now succeeds
	reqCfOk := httptest.NewRequest(http.MethodPatch, "/api/owner/settings", strings.NewReader(`{"payment_mode": "cashfree"}`))
	reqCfOk.Header.Set("Authorization", "Bearer "+token)
	reqCfOk.Header.Set("Content-Type", "application/json")
	wCfOk := httptest.NewRecorder()
	rReady.ServeHTTP(wCfOk, reqCfOk)
	if wCfOk.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", wCfOk.Code, wCfOk.Body.String())
	}
	if propStore.props[propID].PaymentMode != domain.PaymentModeCashfree {
		t.Errorf("expected prop payment_mode updated to cashfree, got %s", propStore.props[propID].PaymentMode)
	}

	// 6. PATCH /api/owner/properties/:id/payment-mode to switch back to manual
	reqSwitchManual := httptest.NewRequest(http.MethodPatch, "/api/owner/properties/"+propID.String()+"/payment-mode", strings.NewReader(`{"payment_mode": "manual"}`))
	reqSwitchManual.Header.Set("Authorization", "Bearer "+token)
	reqSwitchManual.Header.Set("Content-Type", "application/json")
	wSwitchManual := httptest.NewRecorder()
	rReady.ServeHTTP(wSwitchManual, reqSwitchManual)
	if wSwitchManual.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", wSwitchManual.Code, wSwitchManual.Body.String())
	}
	if propStore.props[propID].PaymentMode != domain.PaymentModeManual {
		t.Errorf("expected prop payment_mode reverted to manual, got %s", propStore.props[propID].PaymentMode)
	}
}

type paymentModeAuthzPropStore struct {
	*dashboardPropStore
	owners map[uuid.UUID]map[uuid.UUID]bool
}

func (s *paymentModeAuthzPropStore) IsOwner(_ context.Context, propertyID, userID uuid.UUID) (bool, error) {
	if s.owners == nil {
		return false, nil
	}
	return s.owners[propertyID][userID], nil
}

func TestOwnerUpdatePropertyPaymentMode_RequiresPropertyOwnersMembership(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "test-secret-key-with-sufficient-length-32"
	propID := uuid.New()
	otherOwnedPropID := uuid.New()
	revokedOwnerID := uuid.New()
	validOwnerID := uuid.New()

	baseStore := &dashboardPropStore{
		props: map[uuid.UUID]*domain.Property{
			propID: {
				ID:          propID,
				Name:        "Test PG",
				PaymentMode: domain.PaymentModeManual,
			},
			otherOwnedPropID: {
				ID:          otherOwnedPropID,
				Name:        "Other PG",
				PaymentMode: domain.PaymentModeManual,
			},
		},
	}
	propStore := &paymentModeAuthzPropStore{
		dashboardPropStore: baseStore,
		owners: map[uuid.UUID]map[uuid.UUID]bool{
			propID: {
				validOwnerID: true,
			},
			otherOwnedPropID: {
				revokedOwnerID: true,
			},
		},
	}

	collectorSvc := collector.New(nil, &fakeCashfreeOrders{})
	r := NewRouter(Deps{
		PropertyStore: propStore,
		JWTSecret:     jwtSecret,
		Collector:     collectorSvc,
		CashfreeEnv:   "sandbox",
	})

	// 1. Revoked owner holding a JWT with claims.PropertyID == propID, bypassing ResolveOwnerPropertyScope
	// via X-Property-ID=otherOwnedPropID, must still be rejected (403) on PATCH /properties/:propID/payment-mode.
	revokedToken, _ := issueTestToken(jwtSecret, &domain.User{
		ID:         revokedOwnerID,
		Role:       domain.RoleOwner,
		PropertyID: &propID,
	})
	reqDenied := httptest.NewRequest(http.MethodPatch, "/api/owner/properties/"+propID.String()+"/payment-mode", strings.NewReader(`{"payment_mode": "cashfree"}`))
	reqDenied.Header.Set("Authorization", "Bearer "+revokedToken)
	reqDenied.Header.Set("X-Property-ID", otherOwnedPropID.String())
	reqDenied.Header.Set("Content-Type", "application/json")
	wDenied := httptest.NewRecorder()
	r.ServeHTTP(wDenied, reqDenied)
	if wDenied.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for owner without property_owners membership, got %d: %s", wDenied.Code, wDenied.Body.String())
	}

	// 2. Active property_owners member succeeds (200).
	validToken, _ := issueTestToken(jwtSecret, &domain.User{
		ID:         validOwnerID,
		Role:       domain.RoleOwner,
		PropertyID: &propID,
	})
	reqAllowed := httptest.NewRequest(http.MethodPatch, "/api/owner/properties/"+propID.String()+"/payment-mode", strings.NewReader(`{"payment_mode": "cashfree"}`))
	reqAllowed.Header.Set("Authorization", "Bearer "+validToken)
	reqAllowed.Header.Set("Content-Type", "application/json")
	wAllowed := httptest.NewRecorder()
	r.ServeHTTP(wAllowed, reqAllowed)
	if wAllowed.Code != http.StatusOK {
		t.Fatalf("expected 200 for active property_owners member, got %d: %s", wAllowed.Code, wAllowed.Body.String())
	}
}

type noIsOwnerPropStore struct {
	prop *domain.Property
}

func (s *noIsOwnerPropStore) GetByID(_ context.Context, id uuid.UUID) (*domain.Property, error) {
	if s.prop != nil && s.prop.ID == id {
		return s.prop, nil
	}
	return nil, fmt.Errorf("not found")
}

func (s *noIsOwnerPropStore) List(context.Context) ([]domain.Property, error) {
	return nil, nil
}

func (s *noIsOwnerPropStore) Create(context.Context, *domain.Property) error { return nil }
func (s *noIsOwnerPropStore) GetByInviteCode(context.Context, string) (*domain.Property, error) {
	return nil, fmt.Errorf("not found")
}
func (s *noIsOwnerPropStore) GetByOwnerPhone(context.Context, string) (*domain.Property, error) {
	return nil, fmt.Errorf("not found")
}
func (s *noIsOwnerPropStore) UpdateSettings(context.Context, uuid.UUID, *domain.PropertySettings) error {
	return nil
}
func (s *noIsOwnerPropStore) IsOwner(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return false, nil
}

func TestOwnerUpdatePropertyPaymentMode_MissingIsOwnerCapabilityFailsClosed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "test-secret-key-with-sufficient-length-32"
	propID := uuid.New()
	ownerID := uuid.New()

	r := NewRouter(Deps{
		PropertyStore: &noIsOwnerPropStore{
			prop: &domain.Property{
				ID:          propID,
				Name:        "Test PG",
				PaymentMode: domain.PaymentModeManual,
			},
		},
		JWTSecret:   jwtSecret,
		Collector:   collector.New(nil, &fakeCashfreeOrders{}),
		CashfreeEnv: "sandbox",
	})

	token, _ := issueTestToken(jwtSecret, &domain.User{
		ID:         ownerID,
		Role:       domain.RoleOwner,
		PropertyID: &propID,
	})
	req := httptest.NewRequest(http.MethodPatch, "/api/owner/properties/"+propID.String()+"/payment-mode", strings.NewReader(`{"payment_mode": "cashfree"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 fail-closed when PropertyStore lacks IsOwner, got %d: %s", w.Code, w.Body.String())
	}
}

type fakeCashfreeOrders struct{}

func (f *fakeCashfreeOrders) CreateUPIOrder(_ context.Context, _ string, _ int64, _, _ string, _ ...string) (string, *time.Time, error) {
	return "sess_test", nil, nil
}

func (f *fakeCashfreeOrders) GetOrder(_ context.Context, _ string) (*cashfree.OrderDetails, error) {
	return nil, nil
}

func TestOwnerDashboardSummaryAndMonthlyCashFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	jwtSecret := "test-secret-key-32-bytes-long!!"
	ownerID := uuid.New()
	ownerUser := &domain.User{ID: ownerID, PropertyID: &propID, Role: domain.RoleOwner}
	token, _ := issueTestToken(jwtSecret, ownerUser)

	propStore := &dashboardPropStore{
		props: map[uuid.UUID]*domain.Property{
			propID: {ID: propID, Name: "Test PG"},
		},
	}
	tenantStore := &dashboardTenantStore{
		tenants: map[uuid.UUID]*domain.Tenant{
			uuid.New(): {ID: uuid.New(), PropertyID: propID, Status: domain.TenantStatusActive},
		},
	}

	d := Deps{
		PropertyStore: propStore,
		TenantStore:   tenantStore,
		JWTSecret:     jwtSecret,
	}
	r := NewRouter(d)

	t.Run("GET /api/owner/dashboard/summary returns single aggregated payload with integer paise", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/owner/dashboard/summary", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
		}

		var res OwnerDashboardSummaryResponse
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatalf("unmarshal response failed: %v", err)
		}

		if res.PropertyID != propID {
			t.Errorf("expected property_id %v, got %v", propID, res.PropertyID)
		}
		if res.Period == "" {
			t.Errorf("expected non-empty period")
		}
		if len(res.MonthlyCashFlow) != 6 {
			t.Errorf("expected 6 months in monthly cash flow, got %d", len(res.MonthlyCashFlow))
		}
	})

	t.Run("GET /api/owner/dashboard/monthly-cashflow returns periodic cash flow breakdown", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/owner/dashboard/monthly-cashflow?months=3", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
		}

		var res struct {
			PropertyID uuid.UUID             `json:"property_id"`
			CashFlow   []MonthlyCashFlowItem `json:"cash_flow"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatalf("unmarshal response failed: %v", err)
		}

		if res.PropertyID != propID {
			t.Errorf("expected property_id %v, got %v", propID, res.PropertyID)
		}
		if len(res.CashFlow) != 3 {
			t.Errorf("expected 3 months returned, got %d", len(res.CashFlow))
		}
	})
}

type testFailingPaymentService struct {
	*sandboxPaymentService
	buildSummaryErr error
}

func (s *testFailingPaymentService) BuildSummary(_ context.Context, _ uuid.UUID, _ string) (*payment.ReconciliationSummary, error) {
	if s.buildSummaryErr != nil {
		return nil, s.buildSummaryErr
	}
	return &payment.ReconciliationSummary{}, nil
}

func TestOwnerDashboard_InternalErrorsAreNotEchoed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "test_secret_for_error_sanitization"
	propID := uuid.New()
	userID := uuid.New()

	ownerUser := &domain.User{
		ID:         userID,
		PropertyID: &propID,
		Role:       domain.RoleOwner,
	}
	token, err := issueTestToken(jwtSecret, ownerUser)
	if err != nil {
		t.Fatalf("IssueToken failed: %v", err)
	}

	propStore := &dashboardPropStore{
		props: map[uuid.UUID]*domain.Property{
			propID: {
				ID:         propID,
				OwnerEmail: "owner@test.com",
				OwnerPhone: "+919876543210",
			},
		},
	}
	tenantStore := &dashboardTenantStore{
		tenants: map[uuid.UUID]*domain.Tenant{
			uuid.New(): {ID: uuid.New(), PropertyID: propID, Status: domain.TenantStatusActive},
		},
	}

	sensitiveErrorMsg := "SENSITIVE_INTERNAL_DATABASE_TIMEOUT_TRACE_9876"
	paySvc := &testFailingPaymentService{
		sandboxPaymentService: newSandboxPaymentService(),
		buildSummaryErr:       errors.New(sensitiveErrorMsg),
	}

	d := Deps{
		PropertyStore: propStore,
		TenantStore:   tenantStore,
		Payments:      paySvc,
		JWTSecret:     jwtSecret,
	}
	r := NewRouter(d)

	t.Run("GET /api/owner/dashboard/summary does not echo raw internal error", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/owner/dashboard/summary", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 Internal Server Error, got %d: %s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), sensitiveErrorMsg) {
			t.Fatalf("expected sensitive error not to be echoed in response body, got: %s", w.Body.String())
		}
	})

	t.Run("GET /api/owner/dashboard/monthly-cashflow does not echo raw internal error", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/owner/dashboard/monthly-cashflow", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 Internal Server Error, got %d: %s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), sensitiveErrorMsg) {
			t.Fatalf("expected sensitive error not to be echoed in response body, got: %s", w.Body.String())
		}
	})
}

type stubQuarantineStore struct {
	needsReviewCount int
	items            []domain.PaymentIntentQuarantine
	listErr          error
	countErr         error
}

func (s *stubQuarantineStore) CountNeedsReviewByProperty(_ context.Context, _ uuid.UUID) (int, error) {
	if s.countErr != nil {
		return 0, s.countErr
	}
	return s.needsReviewCount, nil
}

func (s *stubQuarantineStore) ListByProperty(_ context.Context, _ uuid.UUID, status string, limit int) ([]domain.PaymentIntentQuarantine, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	var res []domain.PaymentIntentQuarantine
	for _, it := range s.items {
		if status == "" || it.Status == status {
			res = append(res, it)
		}
	}
	if limit > 0 && len(res) > limit {
		res = res[:limit]
	}
	return res, nil
}

func TestOwnerDashboard_PaymentQuarantineVisibility(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "test_secret_for_quarantine_visibility"
	propID := uuid.New()
	userID := uuid.New()

	ownerUser := &domain.User{
		ID:         userID,
		PropertyID: &propID,
		Role:       domain.RoleOwner,
	}
	token, err := issueTestToken(jwtSecret, ownerUser)
	if err != nil {
		t.Fatalf("IssueToken failed: %v", err)
	}

	propStore := &dashboardPropStore{
		props: map[uuid.UUID]*domain.Property{
			propID: {
				ID:         propID,
				OwnerEmail: "owner@test.com",
				OwnerPhone: "+919876543210",
			},
		},
	}
	tenantStore := &dashboardTenantStore{
		tenants: map[uuid.UUID]*domain.Tenant{
			uuid.New(): {ID: uuid.New(), PropertyID: propID, Status: domain.TenantStatusActive},
		},
	}

	quarantine := &stubQuarantineStore{
		needsReviewCount: 3,
		items: []domain.PaymentIntentQuarantine{
			{
				ID:               1,
				PaymentIntentID:  uuid.New(),
				PropertyID:       propID,
				ProviderOrderID:  "order_1",
				AmountPaise:      100000,
				Status:           "needs_review",
				QuarantineReason: "superseded_replacement_order",
			},
			{
				ID:               2,
				PaymentIntentID:  uuid.New(),
				PropertyID:       propID,
				ProviderOrderID:  "order_2",
				AmountPaise:      150000,
				Status:           "pending",
				QuarantineReason: "gateway_timeout_quarantine",
			},
		},
	}

	d := Deps{
		PropertyStore:           propStore,
		TenantStore:             tenantStore,
		PaymentIntentQuarantine: quarantine,
		JWTSecret:               jwtSecret,
	}
	r := NewRouter(d)

	t.Run("GET /api/owner/dashboard/summary populates payment_quarantine_needs_review_count", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/owner/dashboard/summary", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
		}
		var resp OwnerDashboardSummaryResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		if resp.PaymentQuarantineNeedsReviewCount != 3 {
			t.Fatalf("expected payment_quarantine_needs_review_count=3, got %d", resp.PaymentQuarantineNeedsReviewCount)
		}
	})

	t.Run("GET /api/owner/payments/quarantine lists quarantined items", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/owner/payments/quarantine", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
		}
		var body struct {
			Items []domain.PaymentIntentQuarantine `json:"items"`
			Count int                              `json:"count"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("failed to unmarshal list: %v", err)
		}
		if body.Count != 2 || len(body.Items) != 2 {
			t.Fatalf("expected 2 items, got count=%d len=%d", body.Count, len(body.Items))
		}
	})

	t.Run("GET /api/owner/payments/quarantine filters by status and limit", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/owner/payments/quarantine?status=needs_review&limit=1", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
		}
		var body struct {
			Items []domain.PaymentIntentQuarantine `json:"items"`
			Count int                              `json:"count"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("failed to unmarshal list: %v", err)
		}
		if body.Count != 1 || len(body.Items) != 1 {
			t.Fatalf("expected 1 item, got count=%d len=%d", body.Count, len(body.Items))
		}
		if body.Items[0].Status != "needs_review" {
			t.Fatalf("expected status=needs_review, got %s", body.Items[0].Status)
		}
	})

	t.Run("GET /api/owner/payments/quarantine anonymous returns 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/owner/payments/quarantine", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 Unauthorized, got %d", w.Code)
		}
	})
}
