package api

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type audit4EvidenceKYCSvc struct {
	fakeKYCSvc
	evidenceCalls []string
	docBytes      []byte
	photoBytes    []byte
}

func (s *audit4EvidenceKYCSvc) GetAttestedPhoto(_ context.Context, _ uuid.UUID) ([]byte, error) {
	return s.photoBytes, nil
}

func (s *audit4EvidenceKYCSvc) GetKYCDocument(_ context.Context, _ uuid.UUID, _ uuid.UUID) ([]byte, string, error) {
	return s.docBytes, "image/png", nil
}

func (s *audit4EvidenceKYCSvc) RecordEvidenceAccess(_ context.Context, _ uuid.UUID, _ uuid.UUID, actor, accessType string) error {
	s.evidenceCalls = append(s.evidenceCalls, actor+"|"+accessType)
	return nil
}

func TestOwnerKYCEvidence_LogsAuthenticatedOwnerActor(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "audit4-evidence-secret-32-bytes!!"
	propID := uuid.New()
	ownerID := uuid.New()
	tenantID := uuid.New()
	verifID := uuid.New()

	// Valid minimal PNG header + payload so http.DetectContentType and SniffDocumentMIME succeed.
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}

	svc := &audit4EvidenceKYCSvc{
		photoBytes: pngBytes,
		docBytes:   pngBytes,
	}
	tenantRepo := &isolationTenantRepo{
		tenants: map[uuid.UUID]*domain.Tenant{
			tenantID: {ID: tenantID, PropertyID: propID, Name: "Tenant A", Status: domain.TenantStatusActive},
		},
	}

	h := &Handlers{Deps: Deps{
		JWTSecret:   jwtSecret,
		KYCSvc:      svc,
		TenantStore: tenantRepo,
		PropertyStore: &scopeTestPropertyStore{
			props:  map[uuid.UUID]*domain.Property{propID: {ID: propID}},
			owners: map[uuid.UUID]map[uuid.UUID]bool{propID: {ownerID: true}},
		},
	}}

	r := gin.New()
	r.GET("/api/owner/tenants/:id/kyc/photo", auth.RequireOwner(jwtSecret, nil), h.ResolveOwnerPropertyScope(), h.OwnerTenantKYCPhoto)
	r.GET("/api/owner/kyc/:id/document", auth.RequireOwner(jwtSecret, nil), h.ResolveOwnerPropertyScope(), h.OwnerKYCDocument)

	ownerTok, err := issueTestToken(jwtSecret, &domain.User{
		ID:           ownerID,
		Role:         domain.RoleOwner,
		PropertyID:   &propID,
		TokenVersion: 1,
	})
	if err != nil {
		t.Fatalf("issue owner token: %v", err)
	}

	var logBuf bytes.Buffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	for _, tc := range []struct {
		path       string
		accessType string
	}{
		{"/api/owner/tenants/" + tenantID.String() + "/kyc/photo", "attested_photo"},
		{"/api/owner/kyc/" + verifID.String() + "/document", "kyc_document"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+ownerTok)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d (%s)", tc.path, w.Code, w.Body.String())
		}
	}

	wantActor := "owner:" + ownerID.String()
	if len(svc.evidenceCalls) != 2 ||
		svc.evidenceCalls[0] != wantActor+"|attested_photo" ||
		svc.evidenceCalls[1] != wantActor+"|kyc_document" {
		t.Fatalf("unexpected evidenceCalls: %+v", svc.evidenceCalls)
	}

	logged := logBuf.String()
	if !strings.Contains(logged, "actor="+wantActor) {
		t.Fatalf("expected slog output to contain actor=%s, got %s", wantActor, logged)
	}
	if strings.Contains(logged, `actor=""`) {
		t.Fatalf("slog output must not contain empty actor, got %s", logged)
	}
}
