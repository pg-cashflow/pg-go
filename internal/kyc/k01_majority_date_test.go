package kyc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestK01_SmartOCR_PersistsDerivedMajorityDateWithoutRawDOB(t *testing.T) {
	cases := []struct {
		name             string
		dob              string
		wantMajorityDate string
		wantHasMajority  bool
		forbiddenSubstrs []string
	}{
		{
			name:             "adult full DOB populates majority_date without raw DOB",
			dob:              "15-05-1995",
			wantMajorityDate: "2013-05-15",
			wantHasMajority:  true,
			forbiddenSubstrs: []string{`"dob"`, "15-05-1995", "1995-05-15", "Ravi Kumar", `"gender"`},
		},
		{
			name:             "minor full DOB populates future majority_date without raw DOB",
			dob:              "2015-01-10",
			wantMajorityDate: "2033-01-10",
			wantHasMajority:  true,
			forbiddenSubstrs: []string{`"dob"`, "2015-01-10", "Ravi Kumar", `"gender"`},
		},
		{
			name:             "year-only DOB omits majority_date",
			dob:              "1995",
			wantHasMajority:  false,
			forbiddenSubstrs: []string{`"dob"`, `"majority_date"`, "Ravi Kumar"},
		},
		{
			name:             "missing DOB omits majority_date and proceeds to manual review",
			dob:              "",
			wantHasMajority:  false,
			forbiddenSubstrs: []string{`"dob"`, `"majority_date"`, "Ravi Kumar"},
		},
		{
			name:             "invalid DOB omits majority_date and proceeds to manual review",
			dob:              "not-a-date",
			wantHasMajority:  false,
			forbiddenSubstrs: []string{`"dob"`, `"majority_date"`, "not-a-date", "Ravi Kumar"},
		},
	}

	// Minimal valid JPEG header so image/jpeg validation passes.
	jpegStub := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{0x00}, 32)...)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tenantID := uuid.New()
			repo := &fakeRepo{
				tenantName: "Ravi Kumar",
				consent:    &domain.KYCConsent{ID: uuid.New(), TenantID: tenantID},
			}
			cf := &fakeCashfree{
				ocrResp: &cashfree.SmartOCRResponse{
					ReferenceID:        "ref_k01_" + uuid.NewString()[:8],
					Status:             "VALID",
					Name:               "Ravi Kumar",
					DOB:                tc.dob,
					Gender:             "M",
					MaskedUID:          "xxxxxxxx1234",
					ImageQualityPassed: true,
				},
			}
			svc := newTestService(repo, cf)

			v, err := svc.VerifyDocument(context.Background(), tenantID, bytes.NewReader(jpegStub), "aadhaar.jpg", "image/jpeg", "aadhaar", "tenant:test")
			if err != nil {
				t.Fatalf("VerifyDocument: %v", err)
			}
			if v.Status != domain.KYCStatusPendingManualReview {
				t.Fatalf("expected status pending_manual_review, got %s", v.Status)
			}
			if v.OCRData == nil {
				t.Fatal("expected non-nil OCRData")
			}

			ocrJSON := *v.OCRData
			for _, bad := range tc.forbiddenSubstrs {
				if strings.Contains(ocrJSON, bad) {
					t.Fatalf("privacy/contract violation: OCRData contains forbidden %q: %s", bad, ocrJSON)
				}
			}

			var parsed map[string]any
			if err := json.Unmarshal([]byte(ocrJSON), &parsed); err != nil {
				t.Fatalf("unmarshal OCRData: %v", err)
			}
			gotMD, hasMD := parsed["majority_date"]
			if tc.wantHasMajority {
				if !hasMD || gotMD != tc.wantMajorityDate {
					t.Fatalf("expected majority_date=%q, got %v (present=%v) in %s", tc.wantMajorityDate, gotMD, hasMD, ocrJSON)
				}
			} else if hasMD {
				t.Fatalf("expected majority_date to be omitted, got %v in %s", gotMD, ocrJSON)
			}
		})
	}
}
