package api

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

const (
	maxViolationRequestBodyBytes = 3 << 20 // 3 MiB before JSON decoding
	maxViolationEvidenceB64Bytes = 2796204 // 4 * ceil(2 MiB / 3)
	maxViolationEvidenceRawBytes = 2 << 20 // 2 MiB decoded image

	maxViolationSearchRawEncodedBytes = 1024 // accommodates 64 Indic UTF-8 runes percent-encoded (~576 bytes)
	maxViolationSearchDecodedBytes    = 256  // UTF-8 byte cap on decoded q
	minViolationSearchRunes           = 2
	maxViolationSearchRunes           = 64
	maxViolationSearchResults         = 20
)

// resolveVerifiedPropertyScope resolves the authoritative property ID via propertyIDFromClaims(c)
// (which consumes ResolveOwnerPropertyScope() context for Owners and claims.PropertyID for Managers)
// and verifies that any client-supplied X-Property-ID header or property_id query param matches.
func resolveVerifiedPropertyScope(c *gin.Context) (uuid.UUID, bool) {
	pid, ok := propertyIDFromClaims(c)
	if !ok {
		return uuid.Nil, false
	}

	hdrStr := strings.TrimSpace(c.GetHeader("X-Property-ID"))
	qryStr := strings.TrimSpace(c.Query("property_id"))

	var hdrID, qryID uuid.UUID
	var hasHdr, hasQry bool

	if hdrStr != "" {
		parsed, err := uuid.Parse(hdrStr)
		if err != nil || parsed == uuid.Nil {
			apierr.Abort(c, http.StatusForbidden, "not authorized for this property", apierr.CodeAuthForbidden)
			return uuid.Nil, false
		}
		hdrID = parsed
		hasHdr = true
	}
	if qryStr != "" {
		parsed, err := uuid.Parse(qryStr)
		if err != nil || parsed == uuid.Nil {
			apierr.Abort(c, http.StatusForbidden, "not authorized for this property", apierr.CodeAuthForbidden)
			return uuid.Nil, false
		}
		qryID = parsed
		hasQry = true
	}

	if hasHdr && hasQry && hdrID != qryID {
		apierr.Abort(c, http.StatusForbidden, "not authorized for this property", apierr.CodeAuthForbidden)
		return uuid.Nil, false
	}
	if hasHdr && hdrID != pid {
		apierr.Abort(c, http.StatusForbidden, "not authorized for this property", apierr.CodeAuthForbidden)
		return uuid.Nil, false
	}
	if hasQry && qryID != pid {
		apierr.Abort(c, http.StatusForbidden, "not authorized for this property", apierr.CodeAuthForbidden)
		return uuid.Nil, false
	}
	return pid, true
}

type managerRoomDTO struct {
	ID         uuid.UUID `json:"id"`
	Label      string    `json:"label"`
	FloorID    uuid.UUID `json:"floor_id"`
	RoomNumber string    `json:"room_number"`
}

type managerFloorDTO struct {
	ID    uuid.UUID `json:"id"`
	Label string    `json:"label"`
}

type managerViolationTenantDTO struct {
	ID        uuid.UUID `json:"id"`
	FullName  string    `json:"full_name"`
	RoomLabel string    `json:"room_label"`
}

// ManagerListRooms handles GET /api/manager/rooms (minimal field-ops DTO).
func (h *Handlers) ManagerListRooms(c *gin.Context) {
	pid, ok := resolveVerifiedPropertyScope(c)
	if !ok {
		return
	}
	if h.GamificationStore == nil {
		c.JSON(http.StatusOK, gin.H{"rooms": []managerRoomDTO{}})
		return
	}
	rooms, err := h.GamificationStore.ListRooms(c.Request.Context(), pid)
	if err != nil {
		respondErr(c, err)
		return
	}
	out := make([]managerRoomDTO, 0, len(rooms))
	for _, rm := range rooms {
		out = append(out, managerRoomDTO{
			ID:         rm.ID,
			Label:      fmt.Sprintf("Room %s", rm.RoomNumber),
			FloorID:    rm.FloorId,
			RoomNumber: rm.RoomNumber,
		})
	}
	c.JSON(http.StatusOK, gin.H{"rooms": out})
}

// ManagerListFloors handles GET /api/manager/floors (minimal field-ops DTO).
func (h *Handlers) ManagerListFloors(c *gin.Context) {
	pid, ok := resolveVerifiedPropertyScope(c)
	if !ok {
		return
	}
	if h.GamificationStore == nil {
		c.JSON(http.StatusOK, gin.H{"floors": []managerFloorDTO{}})
		return
	}
	floors, err := h.GamificationStore.ListFloors(c.Request.Context(), pid)
	if err != nil {
		respondErr(c, err)
		return
	}
	out := make([]managerFloorDTO, 0, len(floors))
	for _, fl := range floors {
		label := strings.TrimSpace(fl.Name)
		if label == "" {
			label = fmt.Sprintf("Floor %d", fl.FloorNumber)
		}
		out = append(out, managerFloorDTO{
			ID:    fl.ID,
			Label: label,
		})
	}
	c.JSON(http.StatusOK, gin.H{"floors": out})
}

// extractRawQueryParam finds the raw (percent-encoded) value for key in rawQuery.
func extractRawQueryParam(rawQuery, key string) (string, bool) {
	if rawQuery == "" {
		return "", false
	}
	for _, part := range strings.Split(rawQuery, "&") {
		if part == "" {
			continue
		}
		k, v, found := strings.Cut(part, "=")
		if !found {
			k = part
			v = ""
		}
		if k == key {
			return v, true
		}
	}
	return "", false
}

// ManagerViolationTenants handles GET /api/manager/violation-tenants?q=...
// Least-privilege active-tenant picker returning strictly { id, full_name, room_label }, max 20 rows.
func (h *Handlers) ManagerViolationTenants(c *gin.Context) {
	pid, ok := resolveVerifiedPropertyScope(c)
	if !ok {
		return
	}

	rawQ, hasQ := extractRawQueryParam(c.Request.URL.RawQuery, "q")
	if !hasQ || rawQ == "" {
		c.JSON(http.StatusOK, gin.H{"tenants": []managerViolationTenantDTO{}})
		return
	}
	if len(rawQ) > maxViolationSearchRawEncodedBytes {
		apierr.Abort(c, http.StatusBadRequest, "search query too long", apierr.CodeRequestInvalidBody)
		return
	}
	decodedQ, err := url.QueryUnescape(rawQ)
	if err != nil {
		apierr.Abort(c, http.StatusBadRequest, "invalid query encoding", apierr.CodeRequestInvalidBody)
		return
	}
	if !utf8.ValidString(decodedQ) || len(decodedQ) > maxViolationSearchDecodedBytes {
		apierr.Abort(c, http.StatusBadRequest, "invalid search query", apierr.CodeRequestInvalidBody)
		return
	}
	trimmed := strings.TrimSpace(decodedQ)
	runeCount := utf8.RuneCountInString(trimmed)
	if runeCount < minViolationSearchRunes {
		c.JSON(http.StatusOK, gin.H{"tenants": []managerViolationTenantDTO{}})
		return
	}
	if runeCount > maxViolationSearchRunes {
		apierr.Abort(c, http.StatusBadRequest, "search query exceeds 64 characters", apierr.CodeRequestInvalidBody)
		return
	}

	if h.TenantStore == nil {
		c.JSON(http.StatusOK, gin.H{"tenants": []managerViolationTenantDTO{}})
		return
	}
	tenants, err := h.TenantStore.ListByProperty(c.Request.Context(), pid)
	if err != nil {
		respondErr(c, err)
		return
	}

	needle := strings.ToLower(trimmed)
	out := make([]managerViolationTenantDTO, 0, maxViolationSearchResults)
	for _, t := range tenants {
		if t.PropertyID != pid || t.Status != domain.TenantStatusActive {
			continue
		}
		roomLabel := ""
		if t.RoomNumber != nil && strings.TrimSpace(*t.RoomNumber) != "" {
			roomLabel = fmt.Sprintf("Room %s", strings.TrimSpace(*t.RoomNumber))
		}
		if strings.Contains(strings.ToLower(t.Name), needle) ||
			strings.Contains(strings.ToLower(roomLabel), needle) ||
			(t.RoomNumber != nil && strings.Contains(strings.ToLower(*t.RoomNumber), needle)) {
			out = append(out, managerViolationTenantDTO{
				ID:        t.ID,
				FullName:  t.Name,
				RoomLabel: roomLabel,
			})
			if len(out) >= maxViolationSearchResults {
				break
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"tenants": out})
}
