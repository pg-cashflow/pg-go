package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type capturingBankVerifier struct {
	called   int
	lastReq  cashfree.BankAccountVerificationRequest
	res      *cashfree.BankAccountVerificationResult
	err      error
}

func (c *capturingBankVerifier) VerifyBankAccountSync(_ context.Context, req cashfree.BankAccountVerificationRequest) (*cashfree.BankAccountVerificationResult, error) {
	c.called++
	c.lastReq = req
	return c.res, c.err
}

func TestPhase1B_F_P1_16_KYCBankAccountBinding(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tenantID := uuid.New()
	propID := uuid.New()

	t.Run("verified KYC with legal name passes attested name to penny-drop even if mutable tenants.name differs", func(t *testing.T) {
		verifier := &capturingBankVerifier{
			res: &cashfree.BankAccountVerificationResult{
				AccountStatus:   "VALID",
				NameMatchResult: "DIRECT_MATCH",
				NameMatchScore:  "100",
				BankName:        "HDFC BANK",
			},
		}
		h := &Handlers{
			Deps: Deps{
				PayoutChecksumSecret: "test-payout-checksum-secret-32-chars!",
				KYCSvc: &fakeKYCSvc{statusFn: func(_ context.Context, _ uuid.UUID) (*domain.KYCVerification, *domain.KYCConsent, error) {
					return &domain.KYCVerification{
						Status:            domain.KYCStatusVerified,
						VerifiedLegalName: strPtr("Aarav Sharma"),
					}, nil, nil
				}},
				BankVerifier: verifier,
			},
		}
		r := gin.New()
		r.POST("/tenant/refund-account", func(c *gin.Context) {
			c.Set(auth.ContextTenantKey, &domain.Tenant{
				ID:         tenantID,
				PropertyID: propID,
				Name:       "Mutable Display Alias", // differs from KYC attested name
			})
			h.TenantRegisterRefundAccount(c)
		})
		body, _ := json.Marshal(map[string]string{"account_number": "1234567890", "ifsc": "HDFC0001234"})
		req := httptest.NewRequest(http.MethodPost, "/tenant/refund-account", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if verifier.called != 1 {
			t.Fatalf("expected penny-drop to be called once, got %d (status=%d body=%s)", verifier.called, w.Code, w.Body.String())
		}
		if verifier.lastReq.Name != "Aarav Sharma" {
			t.Fatalf("expected penny-drop Name=%q (immutable KYC attested name), got %q", "Aarav Sharma", verifier.lastReq.Name)
		}
	})

	t.Run("legacy verified KYC row with NULL verified_legal_name fails closed with 403 and never calls bank verifier", func(t *testing.T) {
		verifier := &capturingBankVerifier{
			res: &cashfree.BankAccountVerificationResult{AccountStatus: "VALID", NameMatchResult: "DIRECT_MATCH"},
		}
		h := &Handlers{
			Deps: Deps{
				PayoutChecksumSecret: "test-payout-checksum-secret-32-chars!",
				KYCSvc: &fakeKYCSvc{statusFn: func(_ context.Context, _ uuid.UUID) (*domain.KYCVerification, *domain.KYCConsent, error) {
					return &domain.KYCVerification{
						Status:            domain.KYCStatusVerified,
						VerifiedLegalName: nil, // legacy row
					}, nil, nil
				}},
				BankVerifier: verifier,
			},
		}
		r := gin.New()
		r.POST("/tenant/refund-account", func(c *gin.Context) {
			c.Set(auth.ContextTenantKey, &domain.Tenant{
				ID:         tenantID,
				PropertyID: propID,
				Name:       "Aarav Sharma",
			})
			h.TenantRegisterRefundAccount(c)
		})
		body, _ := json.Marshal(map[string]string{"account_number": "1234567890", "ifsc": "HDFC0001234"})
		req := httptest.NewRequest(http.MethodPost, "/tenant/refund-account", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 Forbidden for NULL verified_legal_name, got %d (body=%s)", w.Code, w.Body.String())
		}
		if verifier.called != 0 {
			t.Fatalf("expected 0 bank verifier calls when verified_legal_name is NULL, got %d", verifier.called)
		}
	})

	t.Run("verified KYC row with NameMismatch fails closed with 403", func(t *testing.T) {
		verifier := &capturingBankVerifier{}
		h := &Handlers{
			Deps: Deps{
				PayoutChecksumSecret: "test-payout-checksum-secret-32-chars!",
				KYCSvc: &fakeKYCSvc{statusFn: func(_ context.Context, _ uuid.UUID) (*domain.KYCVerification, *domain.KYCConsent, error) {
					return &domain.KYCVerification{
						Status:            domain.KYCStatusVerified,
						NameMismatch:      true,
						VerifiedLegalName: strPtr("Aarav Sharma"),
					}, nil, nil
				}},
				BankVerifier: verifier,
			},
		}
		r := gin.New()
		r.POST("/tenant/refund-account", func(c *gin.Context) {
			c.Set(auth.ContextTenantKey, &domain.Tenant{ID: tenantID, PropertyID: propID, Name: "Aarav Sharma"})
			h.TenantRegisterRefundAccount(c)
		})
		body, _ := json.Marshal(map[string]string{"account_number": "1234567890", "ifsc": "HDFC0001234"})
		req := httptest.NewRequest(http.MethodPost, "/tenant/refund-account", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusForbidden || verifier.called != 0 {
			t.Fatalf("expected 403 and 0 verifier calls on NameMismatch, got code=%d calls=%d", w.Code, verifier.called)
		}
	})

	t.Run("third-party bank account name rejected with 422 bank.nameMismatch", func(t *testing.T) {
		verifier := &capturingBankVerifier{
			res: &cashfree.BankAccountVerificationResult{
				AccountStatus:   "VALID",
				NameMatchResult: "NO_MATCH",
				NameMatchScore:  "12",
			},
		}
		h := &Handlers{
			Deps: Deps{
				PayoutChecksumSecret: "test-payout-checksum-secret-32-chars!",
				KYCSvc: &fakeKYCSvc{statusFn: func(_ context.Context, _ uuid.UUID) (*domain.KYCVerification, *domain.KYCConsent, error) {
					return &domain.KYCVerification{
						Status:            domain.KYCStatusVerified,
						VerifiedLegalName: strPtr("Aarav Sharma"),
					}, nil, nil
				}},
				BankVerifier: verifier,
			},
		}
		r := gin.New()
		r.POST("/tenant/refund-account", func(c *gin.Context) {
			c.Set(auth.ContextTenantKey, &domain.Tenant{ID: tenantID, PropertyID: propID, Name: "Aarav Sharma"})
			h.TenantRegisterRefundAccount(c)
		})
		body, _ := json.Marshal(map[string]string{"account_number": "1234567890", "ifsc": "HDFC0001234"})
		req := httptest.NewRequest(http.MethodPost, "/tenant/refund-account", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 on third-party bank account, got %d (body=%s)", w.Code, w.Body.String())
		}
		var env apierr.ErrorEnvelope
		_ = json.Unmarshal(w.Body.Bytes(), &env)
		if env.Code != apierr.CodeBankNameMismatch {
			t.Fatalf("expected error code %s, got %s", apierr.CodeBankNameMismatch, env.Code)
		}
	})

	t.Run("PATCH /tenant/me rejects name change after KYC verification with 409 Conflict", func(t *testing.T) {
		tenant := &domain.Tenant{ID: tenantID, PropertyID: propID, Name: "Aarav Sharma"}
		h := &Handlers{
			Deps: Deps{
				PayoutChecksumSecret: "test-payout-checksum-secret-32-chars!",
				KYCSvc: &fakeKYCSvc{statusFn: func(_ context.Context, _ uuid.UUID) (*domain.KYCVerification, *domain.KYCConsent, error) {
					return &domain.KYCVerification{
						Status:            domain.KYCStatusVerified,
						VerifiedLegalName: strPtr("Aarav Sharma"),
					}, nil, nil
				}},
			},
		}
		r := gin.New()
		r.PATCH("/tenant/me", func(c *gin.Context) {
			c.Set(auth.ContextTenantKey, tenant)
			h.TenantPatchMe(c)
		})
		body, _ := json.Marshal(map[string]string{"name": "Third Party Mule"})
		req := httptest.NewRequest(http.MethodPatch, "/tenant/me", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusConflict {
			t.Fatalf("expected 409 Conflict on post-KYC name mutation, got %d (body=%s)", w.Code, w.Body.String())
		}
		if tenant.Name != "Aarav Sharma" {
			t.Fatalf("tenant.Name must remain unchanged after rejected PATCH, got %q", tenant.Name)
		}
	})

	t.Run("PATCH /tenant/me rejects name change during pending_manual_review (pre-approval name-swap defense)", func(t *testing.T) {
		tenant := &domain.Tenant{ID: tenantID, PropertyID: propID, Name: "Aarav Sharma"}
		h := &Handlers{
			Deps: Deps{
				PayoutChecksumSecret: "test-payout-checksum-secret-32-chars!",
				KYCSvc: &fakeKYCSvc{statusFn: func(_ context.Context, _ uuid.UUID) (*domain.KYCVerification, *domain.KYCConsent, error) {
					return &domain.KYCVerification{Status: domain.KYCStatusPendingManualReview}, nil, nil
				}},
			},
		}
		r := gin.New()
		r.PATCH("/tenant/me", func(c *gin.Context) {
			c.Set(auth.ContextTenantKey, tenant)
			h.TenantPatchMe(c)
		})
		body, _ := json.Marshal(map[string]string{"name": "Mule Accomplice"})
		req := httptest.NewRequest(http.MethodPatch, "/tenant/me", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusConflict {
			t.Fatalf("expected 409 Conflict on pending_manual_review name mutation, got %d (body=%s)", w.Code, w.Body.String())
		}
		if tenant.Name != "Aarav Sharma" {
			t.Fatalf("tenant.Name must remain unchanged, got %q", tenant.Name)
		}
	})

	t.Run("PATCH /tenant/me allows name change before KYC starts", func(t *testing.T) {
		tenant := &domain.Tenant{ID: tenantID, PropertyID: propID, Name: "Aarav S"}
		h := &Handlers{
			Deps: Deps{
				PayoutChecksumSecret: "test-payout-checksum-secret-32-chars!",
				KYCSvc: &fakeKYCSvc{statusFn: func(_ context.Context, _ uuid.UUID) (*domain.KYCVerification, *domain.KYCConsent, error) {
					return nil, nil, nil
				}},
			},
		}
		r := gin.New()
		r.PATCH("/tenant/me", func(c *gin.Context) {
			c.Set(auth.ContextTenantKey, tenant)
			h.TenantPatchMe(c)
		})
		body, _ := json.Marshal(map[string]string{"name": "Aarav Sharma"})
		req := httptest.NewRequest(http.MethodPatch, "/tenant/me", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK for unverified tenant name update, got %d (body=%s)", w.Code, w.Body.String())
		}
		if tenant.Name != "Aarav Sharma" {
			t.Fatalf("expected tenant.Name updated to Aarav Sharma, got %q", tenant.Name)
		}
	})
}
