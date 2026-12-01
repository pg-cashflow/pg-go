package search

import "github.com/pg-cashflow/pg-go/internal/domain"

// AllowedTypes returns entity types visible for a role.
func AllowedTypes(role domain.Role) []EntityType {
	switch role {
	case domain.RoleOwner:
		return []EntityType{
			TypeTenant, TypeDue, TypePayment, TypePaymentReport, TypeJoinRequest, TypeEvent, TypeInspection, TypeHazard, TypeViolation,
			TypeBankTransaction, TypeSettlement, TypePayout, TypeRefund,
		}
	case domain.RoleManager:
		return []EntityType{
			TypeTenant, TypeInspection, TypeHazard, TypeViolation,
		}
	case domain.RoleTenant:
		return []EntityType{TypeDue, TypePayment}
	default:
		return nil
	}
}

// ManagerEntityCapabilities returns the manager capability grants (any-of)
// required to search a given entity type.
func ManagerEntityCapabilities(t EntityType) []string {
	switch t {
	case TypeTenant:
		return []string{"tenants.view"}
	case TypeInspection, TypeViolation:
		return []string{"inspections.write"}
	case TypeHazard:
		return []string{"complaints.respond", "inspections.write"}
	default:
		return nil
	}
}

// ManagerDocumentCapabilities returns the manager capability grants (any-of)
// required to search a given document entity type in search_documents.
func ManagerDocumentCapabilities(docType string) []string {
	switch docType {
	case "inspection", "violation":
		return []string{"inspections.write"}
	case "hazard":
		return []string{"complaints.respond", "inspections.write"}
	default:
		return nil
	}
}

// AllowedTypesForCapabilities narrows AllowedTypes(role) for a manager using
// the provided capability predicate. Non-manager roles are returned as-is.
func AllowedTypesForCapabilities(role domain.Role, hasCap func(string) bool) []EntityType {
	base := AllowedTypes(role)
	if role != domain.RoleManager {
		return base
	}
	if hasCap == nil {
		return nil
	}
	out := make([]EntityType, 0, len(base))
	for _, t := range base {
		for _, capName := range ManagerEntityCapabilities(t) {
			if hasCap(capName) {
				out = append(out, t)
				break
			}
		}
	}
	return out
}

// AllowedDocumentEntityTypesForCapabilities narrows AllowedDocumentEntityTypes(role)
// for a manager using the provided capability predicate.
func AllowedDocumentEntityTypesForCapabilities(role domain.Role, hasCap func(string) bool) []string {
	base := AllowedDocumentEntityTypes(role)
	if role != domain.RoleManager {
		return base
	}
	if hasCap == nil {
		return nil
	}
	out := make([]string, 0, len(base))
	for _, docType := range base {
		for _, capName := range ManagerDocumentCapabilities(docType) {
			if hasCap(capName) {
				out = append(out, docType)
				break
			}
		}
	}
	return out
}

// AllowedDocumentEntityTypes returns document entity types visible for a role.
// Strictly scopes search_documents queries to prevent privilege escalation.
func AllowedDocumentEntityTypes(role domain.Role) []string {
	switch role {
	case domain.RoleOwner:
		return []string{"inspection", "hazard", "violation", "payment_note"}
	case domain.RoleManager:
		return []string{"inspection", "hazard", "violation"}
	case domain.RoleTenant:
		return []string{"hazard", "violation"}
	default:
		return nil
	}
}

func filterTypes(allowed []EntityType, requested []EntityType) []EntityType {
	if len(requested) == 0 {
		return allowed
	}
	set := make(map[EntityType]bool, len(allowed))
	for _, t := range allowed {
		set[t] = true
	}
	out := make([]EntityType, 0, len(requested))
	for _, t := range requested {
		if set[t] {
			out = append(out, t)
		}
	}
	return out
}
