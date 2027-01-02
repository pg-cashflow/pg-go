package main

import (
	"context"
	"flag"
	"log"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/config"
	"github.com/pg-cashflow/pg-go/internal/finance"
	"github.com/pg-cashflow/pg-go/internal/jobs"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/referral"
)

func buildCashfreePollJob(pool *pgxpool.Pool, cfCfg cashfree.Config) *jobs.CashfreePollJob {
	intentRepo := postgres.NewPaymentIntentRepo(pool).WithTxRole(postgres.DBRoleWorker)
	dueRepo := postgres.NewDueRepo(pool)
	paymentRepo := postgres.NewPaymentRepo(pool).WithTxRole(postgres.DBRoleWorker)
	tenantRepo := postgres.NewTenantRepo(pool)
	eventRepo := postgres.NewEventRepo(pool)
	referralRepo := postgres.NewReferralRepo(pool)
	referralSvc := referral.NewService(referralRepo)
	paySvc := payment.NewServiceWithPool(pool, dueRepo, paymentRepo, tenantRepo, eventRepo, payment.NewSQLSummaryRepository(pool))
	ledgerRepo := postgres.NewLedgerOutboxRepo(pool)

	orderSettler := payment.NewOrderSettlementService(payment.OrderSettlementConfig{
		Pool:               pool,
		TxRole:             postgres.DBRoleWorker,
		GatewayPaymentRepo: paymentRepo,
		IntentStore:        intentRepo,
		LedgerOutboxRepo:   ledgerRepo,
		FinanceEnabled:     true,
		Payments:           paySvc,
	})

	cfClient := cashfree.NewClient(cfCfg)
	financeRepo := postgres.NewFinanceRepo(pool).WithTxRole(postgres.DBRoleWorker)
	financeSvc := finance.NewService(financeRepo, nil)
	settlementRepo := postgres.NewSettlementRepo(pool)
	settlementReconciler := finance.NewSettlementReconciler(settlementRepo, intentRepo, dueRepo, paymentRepo, financeSvc)
	settlementReconciler.OrderFetcher = cfClient

	return &jobs.CashfreePollJob{
		Intents:           intentRepo,
		Dues:              dueRepo,
		Client:            cfClient,
		Settle:            paySvc,
		OrderSettler:      orderSettler,
		Refunds:           paymentRepo,
		UnmatchedReceipts: paymentRepo,
		RefundClient:      cfClient,
		RefundLocker:      postgres.NewRefundOperationLock(pool),
		MissingRefAlerts:  postgres.NewOperationalAlertRepo(pool),
		RefundCommands:    postgres.NewPaymentCommandRepo(pool),
		Referrals:         referralSvc,
		SettlementSyncer:  settlementReconciler,
		Log:               slog.Default(),
	}
}

// Polls stale Cashfree payment_intents and settles successful captures.
// No-op when CASHFREE_* keys are unset (dormant).
func main() {
	flag.Parse()
	_ = godotenv.Load()
	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}
	if err := cfg.ValidateForRealDeployment(); err != nil {
		log.Fatal(err)
	}
	cfCfg := cashfree.Config{AppID: cfg.CashfreeAppID, SecretKey: cfg.CashfreeSecretKey, Env: cfg.CashfreeEnv}
	if !cfCfg.Enabled() {
		slog.Default().Info("cashfree poll skipped: not configured")
		os.Exit(0)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	pool, err := postgres.NewPool(ctx, cfg.DatabaseWorkerURL)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	if err := postgres.ValidateWorkerRole(ctx, pool, cfg.AppEnv); err != nil {
		log.Fatal(err)
	}

	job := buildCashfreePollJob(pool, cfCfg)
	jobCtx, release, acquired, err := jobs.AcquireJobLockFenced(ctx, pool, jobs.CashfreePollLockName)
	if err != nil {
		log.Fatalf("failed to acquire job lock: %v", err)
	}
	if !acquired {
		slog.Default().Info("another cashfree poll job is currently running, exiting gracefully")
		os.Exit(0)
	}

	err = job.Run(jobCtx)
	_ = release(context.Background())
	if err != nil {
		log.Fatal(err)
	}
}
