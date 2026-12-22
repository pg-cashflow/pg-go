package main

import (
	"context"
	"flag"
	"log"
	"log/slog"
	"time"

	"github.com/joho/godotenv"
	"github.com/pg-cashflow/pg-go/internal/app"
	"github.com/pg-cashflow/pg-go/internal/config"
	"github.com/pg-cashflow/pg-go/internal/events"
	"github.com/pg-cashflow/pg-go/internal/jobs"
	"github.com/pg-cashflow/pg-go/internal/magiclink"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/push"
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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	pool, err := postgres.NewPool(ctx, cfg.DatabaseWorkerURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := postgres.ValidateWorkerRole(ctx, pool, cfg.AppEnv); err != nil {
		return err
	}

	tenantRepo := postgres.NewTenantRepo(pool)
	dueRepo := postgres.NewDueRepo(pool)
	propertyRepo := postgres.NewPropertyRepo(pool).WithTxRole(postgres.DBRoleWorker)
	tokenRepo := postgres.NewTokenRepo(pool)
	eventRepo := postgres.NewEventRepo(pool)
	pushRepo := postgres.NewPushRepo(pool)
	reminderRepo := postgres.NewReminderRepo(pool)
	importRepo := postgres.NewImportRepo(pool)
	pub := events.NewPostgresPublisher(eventRepo)

	magicSvc := magiclink.NewService(tokenRepo, dueRepo, propertyRepo, tenantRepo, cfg.MagicLinkHMACSecret)

	channels := app.OpenChannels(cfg)
	mail := channels.Mail
	gateway := channels.Gateway

	pushSvc := push.NewService(push.RepoAdapter{Inner: pushRepo}, push.Config{
		VAPIDPublicKey:  cfg.VAPIDPublicKey,
		VAPIDPrivateKey: cfg.VAPIDPrivateKey,
		Subject:         cfg.VAPIDSubject,
	}, slog.Default())

	job := &jobs.ReminderJob{
		Dues:        dueRepo,
		Tenants:     tenantRepo,
		Properties:  propertyRepo,
		Reminders:   reminderRepo,
		Imports:     importRepo,
		Intents:     postgres.NewPaymentIntentRepo(pool).WithTxRole(postgres.DBRoleWorker),
		Reports:     postgres.NewPaymentReportRepo(pool),
		MagicLink:   magicSvc,
		SMS:         gateway,
		Push:        pushSvc,
		Mailer:      mail,
		Events:      pub,
		BaseURL:     cfg.MagicLinkBaseURL,
		Log:         slog.Default(),
		CatchUpDays: 2,
	}

	jobCtx, release, acquired, err := jobs.AcquireJobLockFenced(ctx, pool, "rent_reminders")
	if err != nil {
		return err
	}
	if !acquired {
		slog.Info("another rent reminder job is currently running, exiting gracefully")
		return nil
	}
	defer func() {
		_ = release(context.Background())
	}()

	return job.Run(jobCtx)
}
