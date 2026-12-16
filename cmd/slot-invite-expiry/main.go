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
	"github.com/pg-cashflow/pg-go/internal/slotinvite"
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

	jobCtx, release, acquired, err := jobs.AcquireJobLockFenced(ctx, pool, "slot_invite_expiry")
	if err != nil {
		return err
	}
	if !acquired {
		slog.Info("slot-invite-expiry: another instance is already running; skipping")
		return nil
	}
	defer func() {
		_ = release(context.Background())
	}()

	repo := postgres.NewSlotInviteRepo(pool)
	settings := postgres.NewOnboardingSettingsRepo(pool)
	svc := slotinvite.NewService(pool, repo, settings)
	job := jobs.NewSlotInviteExpiryJob(svc)

	n, err := job.Run(jobCtx)
	if err != nil {
		slog.Error("slot-invite-expiry job failed", "err", err)
		return err
	}
	slog.Info("slot-invite-expiry job finished", "expired", n)
	return nil
}
