package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestSessionStillValid_RejectsTokenWithoutFamilyInNonTestMode(t *testing.T) {
	prevMode := gin.Mode()
	gin.SetMode(gin.ReleaseMode)
	t.Cleanup(func() { gin.SetMode(prevMode) })

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/owner/profile", nil)

	claims := &Claims{
		UserID:   uuid.New(),
		Role:     domain.RoleOwner,
		FamilyID: nil,
	}

	if sessionStillValid(c, nil, claims) {
		t.Fatal("expected sessionStillValid to reject claims without FamilyID in release mode")
	}
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized, got %d", w.Code)
	}
}
