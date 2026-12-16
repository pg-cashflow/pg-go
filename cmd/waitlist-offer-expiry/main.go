package main

import (
	"context"
	"flag"
	"log"
	"log/slog"
	"time"

	"github.com/joho/godotenv"
	"github.com/pg-cashflow/pg-go/internal/config"
	"github.com/pg-cashflow/pg-go/internal/jobs"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/waitlist"
)

func main() {
	flag.Parse()
	_ = godotenv.Load()
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := cfg.ValidateForRealDeployment(); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	pool, err := postgres.NewPool(ctx, cfg.DatabaseWorkerURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := postgres.ValidateWorkerRole(ctx, pool, cfg.AppEnv); err != nil {
		return err
	}

	jobCtx, release, acquired, err := jobs.AcquireJobLockFenced(ctx, pool, "waitlist_offer_expiry")
	if err != nil {
		return err
	}
	if !acquired {
		slog.Info("waitlist-offer-expiry: another instance is already running; skipping")
		return nil
	}
	defer func() {
		_ = release(context.Background())
	}()

	waitlistRepo := postgres.NewWaitlistRepo(pool)
	slotRepo := postgres.NewSlotInviteRepo(pool)
	settings := postgres.NewOnboardingSettingsRepo(pool)
	svc := waitlist.NewService(pool, waitlistRepo, slotRepo, settings)
	job := jobs.NewWaitlistOfferExpiryJob(svc)

	n, err := job.Run(jobCtx)
	if err != nil {
		slog.Error("waitlist-offer-expiry job failed", "err", err)
		return err
	}
	slog.Info("waitlist-offer-expiry job finished", "expired_offers", n)
	return nil
}
