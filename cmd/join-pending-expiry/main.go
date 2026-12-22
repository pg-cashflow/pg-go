package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/joho/godotenv"
	"github.com/pg-cashflow/pg-go/internal/config"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/jobs"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

const defaultJoinPendingTTLDays = 30

type joinExpiryPropertyLister interface {
	List(ctx context.Context) ([]domain.Property, error)
}

type joinExpirySettingsGetter interface {
	Get(ctx context.Context, propertyID uuid.UUID) (*domain.PropertyOnboardingSettings, error)
}

type joinExpiryRejector interface {
	RejectStalePendingForProperty(ctx context.Context, propertyID uuid.UUID, olderThan time.Time) (int64, error)
}

func runJoinPendingExpiry(
	ctx context.Context,
	now time.Time,
	properties joinExpiryPropertyLister,
	settings joinExpirySettingsGetter,
	joins joinExpiryRejector,
) (int64, error) {
	props, err := properties.List(ctx)
	if err != nil {
		return 0, err
	}
	var total int64
	var errs []error
	for _, p := range props {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		ttlDays := defaultJoinPendingTTLDays
		s, err := settings.Get(ctx, p.ID)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				slog.Warn("join-pending-expiry: settings lookup failed; skipping property", "property_id", p.ID, "err", err)
				continue
			}
		} else if s != nil && s.JoinPendingTTLDays > 0 {
			ttlDays = s.JoinPendingTTLDays
		}
		cutoff := now.AddDate(0, 0, -ttlDays)
		n, err := joins.RejectStalePendingForProperty(ctx, p.ID, cutoff)
		if err != nil {
			slog.Warn("join-pending-expiry: reject stale pending failed; continuing", "property_id", p.ID, "err", err)
			errs = append(errs, err)
			continue
		}
		total += n
	}
	return total, errors.Join(errs...)
}

func run() error {
	flag.Parse()
	_ = godotenv.Load()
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
	jobCtx, release, acquired, err := jobs.AcquireJobLockFenced(ctx, pool, "join_pending_expiry")
	if err != nil {
		return err
	}
	if !acquired {
		slog.Info("join-pending-expiry: another instance is already running; skipping")
		return nil
	}
	defer func() {
		_ = release(context.Background())
	}()

	properties := postgres.NewPropertyRepo(pool).WithTxRole(postgres.DBRoleWorker)
	settings := postgres.NewOnboardingSettingsRepo(pool)
	joins := postgres.NewJoinRepo(pool)
	n, err := runJoinPendingExpiry(jobCtx, time.Now().UTC(), properties, settings, joins)
	if err != nil {
		return err
	}
	slog.Info("join-pending-expiry done", "rejected", n)
	return nil
}

func main() {
	if err := run(); err != nil {
		slog.Error("join-pending-expiry failed", "err", err)
		log.Fatal(err)
	}
}
