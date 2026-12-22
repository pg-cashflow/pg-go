package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type stubJoinListStore struct {
	JoinService
	gotPropID uuid.UUID
	list      []domain.JoinRequest
}

func (s *stubJoinListStore) List(_ context.Context, propertyID uuid.UUID, _ *domain.JoinStatus) ([]domain.JoinRequest, error) {
	s.gotPropID = propertyID
	return s.list, nil
}

func TestC3IDP01_ListJoinRequests_HTTPProjectionMinimizesAndMasksPII(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	reqID := uuid.New()
	userID := uuid.New()
	rawAadhaar := "4321"
	dob := time.Date(2001, 5, 10, 0, 0, 0, 0, time.UTC)

	store := &stubJoinListStore{
		list: []domain.JoinRequest{
			{
				ID:                   reqID,
				PropertyID:           propID,
				UserID:               userID,
				Phone:                "+919876543210",
				Name:                 "Asha Applicant",
				AadhaarLast4:         &rawAadhaar,
				PermanentAddress:     "12 MG Road, Bengaluru",
				CurrentAddress:       "45 HSR Layout",
				ParentName:           "Rao Parent",
				EmergencyPhone:       "+919811122233",
				Status:               domain.JoinPending,
				OccupationType:       domain.OccupationStudent,
				DateOfBirth:          &dob,
				ProfileSchemaVersion: 2,
				OccupationDetails:    json.RawMessage(`{"student_id_text":"STU-SECRET-99","parent_guardian_phone":"+919900011122","reference_contact_phone":"+919933344455"}`),
				EmergencyContactName: "Secret Emergency Name",
				CreatedAt:            time.Now().UTC(),
				UpdatedAt:            time.Now().UTC(),
			},
		},
	}

	h := &Handlers{Deps: Deps{Joins: store}}
	r := gin.New()
	r.GET("/owner/join-requests", func(c *gin.Context) {
		c.Set(auth.ContextClaimsKey, &auth.Claims{UserID: uuid.New(), Role: domain.RoleOwner, PropertyID: &propID})
		c.Next()
	}, h.ListJoinRequests)

	req := httptest.NewRequest(http.MethodGet, "/owner/join-requests", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
	}
	if store.gotPropID != propID {
		t.Fatalf("expected repository scoped to property %s, got %s", propID, store.gotPropID)
	}

	body := w.Body.String()
	// Sensitive raw values and omitted keys MUST NOT appear in HTTP JSON.
	forbidden := []string{
		`"date_of_birth"`,
		`"occupation_details"`,
		`"occupation_type"`,
		`"profile_schema_version"`,
		`"emergency_contact_name"`,
		"STU-SECRET-99",
		"+919900011122",
		"+919933344455",
		"+919811122233",
		"Secret Emergency Name",
		"2001-05-10",
		`"aadhaar_last4":"4321"`,
	}
	for _, needle := range forbidden {
		if strings.Contains(body, needle) {
			t.Fatalf("forbidden PII or unmasked field %q leaked in GET /owner/join-requests response: %s", needle, body)
		}
	}

	// Allowlisted and masked fields MUST be present.
	if !strings.Contains(body, `"aadhaar_last4":"XXXX-XXXX-4321"`) {
		t.Fatalf("expected masked aadhaar_last4 in response, got: %s", body)
	}
	if !strings.Contains(body, `"name":"Asha Applicant"`) {
		t.Fatalf("expected applicant name in response, got: %s", body)
	}
	if !strings.Contains(body, `"emergency_phone":"*********2233"`) {
		t.Fatalf("expected masked emergency_phone in response, got: %s", body)
	}
}

func TestC3IDP01_ListJoinRequests_MissingPropertyClaimForbidden(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &Handlers{Deps: Deps{Joins: &stubJoinListStore{}}}
	r := gin.New()
	r.GET("/owner/join-requests", func(c *gin.Context) {
		c.Set(auth.ContextClaimsKey, &auth.Claims{UserID: uuid.New(), Role: domain.RoleOwner, PropertyID: nil})
		c.Next()
	}, h.ListJoinRequests)

	req := httptest.NewRequest(http.MethodGet, "/owner/join-requests", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden && w.Code != http.StatusBadRequest {
		t.Fatalf("expected 403/400 without property claim, got %d: %s", w.Code, w.Body.String())
	}
}
