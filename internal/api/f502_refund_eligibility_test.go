package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestEvalGatewayRefundEligibility_WindowsAndBoundaries(t *testing.T) {
	t.Run("rejects missing provider payment timestamp (fail closed)", func(t *testing.T) {
		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		res := EvalGatewayRefundEligibility(now, nil, 120)
		if res.Eligible {
			t.Fatalf("expected missing provider_payment_at to fail closed, got eligible=true")
		}
	})

	t.Run("rejects zero provider payment timestamp", func(t *testing.T) {
		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		zero := time.Time{}
		res := EvalGatewayRefundEligibility(now, &zero, 120)
		if res.Eligible {
			t.Fatalf("expected zero provider_payment_at to fail closed, got eligible=true")
		}
	})

	t.Run("enforces 120-day operational window", func(t *testing.T) {
		pt := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
		okAt := pt.Add(120 * 24 * time.Hour)
		if res := EvalGatewayRefundEligibility(okAt, &pt, 120); !res.Eligible {
			t.Fatalf("expected exact 120-day boundary to be eligible, got %+v", res)
		}
		expiredAt := pt.Add(120*24*time.Hour + time.Second)
		if res := EvalGatewayRefundEligibility(expiredAt, &pt, 120); res.Eligible {
			t.Fatalf("expected 120d+1s to be ineligible, got %+v", res)
		}
	})

	t.Run("enforces 6-calendar-month Cashfree limit even when operational window is larger", func(t *testing.T) {
		pt := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
		// 6 calendar months from Jan 15 is Jul 15 (181 days in non-leap year)
		within6Mo := time.Date(2026, 7, 15, 10, 0, 0, 0, time.UTC)
		if res := EvalGatewayRefundEligibility(within6Mo, &pt, 250); !res.Eligible {
			t.Fatalf("expected exact 6-calendar-month boundary to be eligible, got %+v", res)
		}
		after6Mo := time.Date(2026, 7, 15, 10, 0, 1, 0, time.UTC)
		if res := EvalGatewayRefundEligibility(after6Mo, &pt, 250); res.Eligible {
			t.Fatalf("expected >6 calendar months to be ineligible even with 250d operational window, got %+v", res)
		}
	})

	t.Run("clamps month-end dates for 6-calendar-month limit (Aug 31 -> Feb 28)", func(t *testing.T) {
		pt := time.Date(2026, 8, 31, 10, 0, 0, 0, time.UTC)
		onFeb28 := time.Date(2027, 2, 28, 10, 0, 0, 0, time.UTC)
		if res := EvalGatewayRefundEligibility(onFeb28, &pt, 250); !res.Eligible {
			t.Fatalf("expected Feb 28 10:00 to be eligible for Aug 31 payment, got %+v", res)
		}
		afterFeb28 := time.Date(2027, 2, 28, 10, 0, 1, 0, time.UTC)
		if res := EvalGatewayRefundEligibility(afterFeb28, &pt, 250); res.Eligible {
			t.Fatalf("expected Feb 28 10:00:01 to be ineligible for Aug 31 payment, got %+v", res)
		}
	})
}

func TestRefundHandler_F502_ProviderPaymentAtAndReplay(t *testing.T) {
	propID := uuid.New()
	userID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	cfPayID := "cf_pay_f502_1"

	t.Run("rejects when MatchedAt is recent but ProviderPaymentAt is >120 days", func(t *testing.T) {
		gwRepo := newMockRefundPaymentRepo()
		cfClient := &mockCFClient{}
		tenantStore := &mockRefundTenantStore{t: &domain.Tenant{ID: tenantID, PropertyID: propID}}
		oldProviderAt := time.Now().UTC().Add(-125 * 24 * time.Hour)

		p := &domain.Payment{
			ID:                uuid.New(),
			DueID:             dueID,
			TenantID:          tenantID,
			Amount:            550000,
			MatchedBy:         domain.MatchedByCashfree,
			Provider:          "cashfree",
			CFPaymentID:       &cfPayID,
			ProviderPaymentID: &cfPayID,
			MatchedAt:         time.Now().UTC().Add(-1 * time.Hour), // recent app settlement!
			CreatedAt:         time.Now().UTC().Add(-1 * time.Hour),
			ProviderPaymentAt: &oldProviderAt,
		}
		_ = gwRepo.Create(context.Background(), p)

		fakeRunner := &fakeRefundTxRunner{gwRepo: gwRepo}
		h := &Handlers{Deps: Deps{
			RefundTxRunner:     fakeRunner,
			GatewayPaymentRepo: gwRepo,
			CashfreeClient:     cfClient,
			TenantStore:        tenantStore,
		}}
		r := setupRefundRouter(h, propID, userID)

		body, _ := json.Marshal(map[string]any{"otp": "123456", "amount_paise": 550000, "reason": "Late refund"})
		req := httptest.NewRequest(http.MethodPost, "/api/owner/payments/"+p.ID.String()+"/refund", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request when provider_payment_at is >120d even if matched_at is recent, got %d: %s", rec.Code, rec.Body.String())
		}
		if cfClient.refundCalls != 0 {
			t.Fatalf("expected 0 Cashfree refund calls, got %d", cfClient.refundCalls)
		}
	})

	t.Run("rejects when ProviderPaymentAt is missing on Cashfree payment", func(t *testing.T) {
		gwRepo := newMockRefundPaymentRepo()
		cfClient := &mockCFClient{}
		tenantStore := &mockRefundTenantStore{t: &domain.Tenant{ID: tenantID, PropertyID: propID}}

		p := &domain.Payment{
			ID:                uuid.New(),
			DueID:             dueID,
			TenantID:          tenantID,
			Amount:            550000,
			MatchedBy:         domain.MatchedByCashfree,
			Provider:          "cashfree",
			CFPaymentID:       &cfPayID,
			ProviderPaymentID: &cfPayID,
			MatchedAt:         time.Now().UTC(),
			CreatedAt:         time.Now().UTC(),
			ProviderPaymentAt: nil,
		}
		_ = gwRepo.Create(context.Background(), p)

		fakeRunner := &fakeRefundTxRunner{gwRepo: gwRepo}
		h := &Handlers{Deps: Deps{
			RefundTxRunner:     fakeRunner,
			GatewayPaymentRepo: gwRepo,
			CashfreeClient:     cfClient,
			TenantStore:        tenantStore,
		}}
		r := setupRefundRouter(h, propID, userID)

		body, _ := json.Marshal(map[string]any{"otp": "123456", "amount_paise": 550000, "reason": "Missing ts"})
		req := httptest.NewRequest(http.MethodPost, "/api/owner/payments/"+p.ID.String()+"/refund", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request when provider_payment_at is missing, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("idempotency replay succeeds even after eligibility deadline", func(t *testing.T) {
		gwRepo := newMockRefundPaymentRepo()
		cfClient := &mockCFClient{}
		tenantStore := &mockRefundTenantStore{t: &domain.Tenant{ID: tenantID, PropertyID: propID}}
		oldProviderAt := time.Now().UTC().Add(-130 * 24 * time.Hour)

		p := &domain.Payment{
			ID:                uuid.New(),
			DueID:             dueID,
			TenantID:          tenantID,
			Amount:            550000,
			MatchedBy:         domain.MatchedByCashfree,
			Provider:          "cashfree",
			CFPaymentID:       &cfPayID,
			ProviderPaymentID: &cfPayID,
			MatchedAt:         oldProviderAt,
			CreatedAt:         oldProviderAt,
			ProviderPaymentAt: &oldProviderAt,
		}
		_ = gwRepo.Create(context.Background(), p)
		// Existing refund with same idempotency key created earlier
		idemKey := "idem-replay-after-expiry"
		_ = gwRepo.CreateOrUpdateRefund(context.Background(), &domain.GatewayRefund{
			ID:             uuid.New(),
			PaymentID:      p.ID,
			PropertyID:     propID,
			AmountPaise:    550000,
			Status:         "PENDING",
			Reason:         "Earlier refund",
			IdempotencyKey: &idemKey,
		})

		fakeRunner := &fakeRefundTxRunner{gwRepo: gwRepo}
		h := &Handlers{Deps: Deps{
			RefundTxRunner:     fakeRunner,
			GatewayPaymentRepo: gwRepo,
			CashfreeClient:     cfClient,
			TenantStore:        tenantStore,
		}}
		r := setupRefundRouter(h, propID, userID)

		body, _ := json.Marshal(map[string]any{"otp": "123456", "amount_paise": 550000, "reason": "Earlier refund"})
		req := httptest.NewRequest(http.MethodPost, "/api/owner/payments/"+p.ID.String()+"/refund", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "idem-replay-after-expiry")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 OK for idempotency replay after deadline, got %d: %s", rec.Code, rec.Body.String())
		}
	})
}

type f502FakeRow struct {
	scanFn func(dest ...any) error
}

func (r f502FakeRow) Scan(dest ...any) error {
	return r.scanFn(dest...)
}

type f502FakeRows struct {
	pgx.Rows
}

func (f502FakeRows) Next() bool        { return false }
func (f502FakeRows) Err() error        { return nil }
func (f502FakeRows) Close()            {}
func (f502FakeRows) Scan(...any) error { return nil }

type f502FakeTx struct {
	pgx.Tx
	providerPaymentAt *time.Time
	insertsExecuted   int
}

func (tx *f502FakeTx) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	return f502FakeRows{}, nil
}

func (tx *f502FakeTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "INSERT INTO gateway_refunds") || strings.Contains(sql, "INSERT INTO payment_commands") {
		tx.insertsExecuted++
	}
	return pgconn.CommandTag{}, nil
}

func (tx *f502FakeTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "FROM tenants WHERE id"):
		return f502FakeRow{scanFn: func(dest ...any) error {
			*(dest[0].(*uuid.UUID)) = uuid.New()
			return nil
		}}
	case strings.Contains(sql, "FROM dues WHERE"):
		return f502FakeRow{scanFn: func(dest ...any) error { return nil }}
	case strings.Contains(sql, "FROM payments"):
		return f502FakeRow{scanFn: func(dest ...any) error {
			*(dest[0].(*int)) = 550000
			*(dest[1].(*bool)) = false
			*(dest[2].(**time.Time)) = tx.providerPaymentAt
			return nil
		}}
	case strings.Contains(sql, "FROM payment_allocations"):
		return f502FakeRow{scanFn: func(dest ...any) error {
			*(dest[0].(*int)) = 550000
			return nil
		}}
	case strings.Contains(sql, "FROM gateway_refunds") && strings.Contains(sql, "idempotency_key"):
		return f502FakeRow{scanFn: func(dest ...any) error { return pgx.ErrNoRows }}
	case strings.Contains(sql, "COALESCE(SUM(amount_paise)"):
		return f502FakeRow{scanFn: func(dest ...any) error {
			*(dest[0].(*int)) = 0
			return nil
		}}
	default:
		return f502FakeRow{scanFn: func(dest ...any) error { return nil }}
	}
}

func TestPrepareRefundTx_EnforcesEligibilityTransactionally(t *testing.T) {
	oldPT := time.Now().UTC().Add(-125 * 24 * time.Hour)
	for _, tc := range []struct {
		name string
		pt   *time.Time
	}{
		{name: "expired provider_payment_at", pt: &oldPT},
		{name: "missing provider_payment_at", pt: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &f502FakeTx{providerPaymentAt: tc.pt}
			propID := uuid.New()
			p := &domain.Payment{
				ID:       uuid.New(),
				DueID:    uuid.New(),
				TenantID: uuid.New(),
				Amount:   550000,
				Provider: "cashfree",
			}
			idem := "idem-1"
			rfRow := &domain.GatewayRefund{
				ID:             uuid.New(),
				PaymentID:      p.ID,
				PropertyID:     propID,
				AmountPaise:    550000,
				Reason:         "reason",
				IdempotencyKey: &idem,
			}
			req := OwnerRefundRequest{AmountPaise: 550000, Reason: "reason"}
			err := prepareRefundTx(context.Background(), tx, propID, p, req, rfRow)
			if err == nil {
				t.Fatalf("expected prepareRefundTx to reject %s", tc.name)
			}
			if tx.insertsExecuted != 0 {
				t.Fatalf("expected 0 refund/command inserts when rejected, got %d", tx.insertsExecuted)
			}
		})
	}
}
