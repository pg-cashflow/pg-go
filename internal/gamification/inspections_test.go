package gamification

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/events"
)

type inspectionStoreStub struct {
	Store
	created []*domain.Inspection
}

func (s *inspectionStoreStub) CreateInspection(_ context.Context, insp *domain.Inspection) error {
	s.created = append(s.created, insp)
	return nil
}

type noopEventPub struct{}

func (noopEventPub) Publish(context.Context, domain.Event) error { return nil }

var _ events.Publisher = noopEventPub{}

// Minimal valid 1x1 PNG header + bytes recognized by http.DetectContentType as image/png.
var validPNGStub = []byte{
	0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
	0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
}

func newInspectionTestSvc() (*Service, *inspectionStoreStub) {
	st := &inspectionStoreStub{}
	svc := NewService(st, nil, nil, noopEventPub{}, NewBlobStore())
	return svc, st
}

func TestSubmitInspection_WardenEvidencePolicy(t *testing.T) {
	propID := uuid.New()
	inspectorID := uuid.New()

	tests := []struct {
		name        string
		items       []domain.InspectionItem
		wantErr     error
		wantInvalid bool
		wantCreated int
	}{
		{
			name: "failed item with valid photo only is accepted",
			items: []domain.InspectionItem{
				{ItemKey: "bed", Description: "Bed", Passed: false, PhotoBytes: validPNGStub},
			},
			wantCreated: 1,
		},
		{
			name: "failed item with non-empty notes only is rejected",
			items: []domain.InspectionItem{
				{ItemKey: "bed", Description: "Bed", Passed: false, Notes: "Mattress torn"},
			},
			wantErr:     ErrEvidenceRequiredOnFail,
			wantCreated: 0,
		},
		{
			name: "failed item with both photo and notes is accepted",
			items: []domain.InspectionItem{
				{ItemKey: "bed", Description: "Bed", Passed: false, PhotoBytes: validPNGStub, Notes: "Mattress torn"},
			},
			wantCreated: 1,
		},
		{
			name: "failed item with neither photo nor notes is rejected",
			items: []domain.InspectionItem{
				{ItemKey: "bed", Description: "Bed", Passed: false},
			},
			wantErr:     ErrEvidenceRequiredOnFail,
			wantCreated: 0,
		},
		{
			name: "failed item with whitespace-only notes and no photo is rejected",
			items: []domain.InspectionItem{
				{ItemKey: "bed", Description: "Bed", Passed: false, Notes: "   \t\n  "},
			},
			wantErr:     ErrEvidenceRequiredOnFail,
			wantCreated: 0,
		},
		{
			name: "failed item with invalid image bytes is rejected even with notes",
			items: []domain.InspectionItem{
				{ItemKey: "bed", Description: "Bed", Passed: false, PhotoBytes: []byte("not-an-image"), Notes: "Some note"},
			},
			wantInvalid: true,
			wantCreated: 0,
		},
		{
			name: "atomic validation rejects entire inspection if any failed item lacks evidence",
			items: []domain.InspectionItem{
				{ItemKey: "floor", Description: "Floor", Passed: true},
				{ItemKey: "fan", Description: "Fan", Passed: false, Notes: "Dusty blades"},
				{ItemKey: "window", Description: "Window", Passed: false, Notes: "   "},
			},
			wantErr:     ErrEvidenceRequiredOnFail,
			wantCreated: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc, st := newInspectionTestSvc()
			insp := &domain.Inspection{
				PropertyID:      propID,
				InspectorUserID: inspectorID,
				InspectionType:  "floor",
				Items:           tc.items,
			}

			_, err := svc.SubmitInspection(context.Background(), insp)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v, got %v", tc.wantErr, err)
				}
			} else if tc.wantInvalid {
				if err == nil {
					t.Fatal("expected invalid photo error, got nil")
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(st.created) != tc.wantCreated {
				t.Fatalf("expected CreateInspection calls=%d, got %d", tc.wantCreated, len(st.created))
			}
		})
	}
}
