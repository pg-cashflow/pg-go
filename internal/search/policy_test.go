package search

import (
	"reflect"
	"testing"

	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestAllowedTypesForCapabilities_Manager(t *testing.T) {
	cases := []struct {
		name string
		caps map[string]bool
		want []EntityType
	}{
		{
			name: "no capabilities",
			caps: map[string]bool{},
			want: []EntityType{},
		},
		{
			name: "unrelated capability only",
			caps: map[string]bool{"kitchen.headcount": true},
			want: []EntityType{},
		},
		{
			name: "tenants.view only",
			caps: map[string]bool{"tenants.view": true},
			want: []EntityType{TypeTenant},
		},
		{
			name: "complaints.respond only",
			caps: map[string]bool{"complaints.respond": true},
			want: []EntityType{TypeHazard},
		},
		{
			name: "inspections.write grants inspection, hazard, violation",
			caps: map[string]bool{"inspections.write": true},
			want: []EntityType{TypeInspection, TypeHazard, TypeViolation},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := AllowedTypesForCapabilities(domain.RoleManager, func(c string) bool {
				return tc.caps[c]
			})
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAllowedDocumentEntityTypesForCapabilities_Manager(t *testing.T) {
	gotNone := AllowedDocumentEntityTypesForCapabilities(domain.RoleManager, func(string) bool { return false })
	if len(gotNone) != 0 {
		t.Fatalf("expected no doc types without capabilities, got %v", gotNone)
	}

	gotComplaints := AllowedDocumentEntityTypesForCapabilities(domain.RoleManager, func(c string) bool {
		return c == "complaints.respond"
	})
	if !reflect.DeepEqual(gotComplaints, []string{"hazard"}) {
		t.Fatalf("got %v, want [hazard]", gotComplaints)
	}

	gotInspections := AllowedDocumentEntityTypesForCapabilities(domain.RoleManager, func(c string) bool {
		return c == "inspections.write"
	})
	if !reflect.DeepEqual(gotInspections, []string{"inspection", "hazard", "violation"}) {
		t.Fatalf("got %v, want [inspection hazard violation]", gotInspections)
	}
}
