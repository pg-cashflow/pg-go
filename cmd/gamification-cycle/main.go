package main

import (
	"context"
	"flag"
	"log"
	"log/slog"
	"time"

	"github.com/joho/godotenv"
	"github.com/pg-cashflow/pg-go/internal/config"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/events"
	"github.com/pg-cashflow/pg-go/internal/gamification"
	"github.com/pg-cashflow/pg-go/internal/jobs"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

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

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pool, err := postgres.NewPool(ctx, cfg.DatabaseWorkerURL)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	if err := postgres.ValidateWorkerRole(ctx, pool, cfg.AppEnv); err != nil {
		log.Fatal(err)
	}

	jobCtx, release, acquired, err := jobs.AcquireJobLockFenced(ctx, pool, "gamification_cycle")
	if err != nil {
		log.Fatalf("gamification-cycle: acquire lock: %v", err)
	}
	if !acquired {
		slog.Info("gamification-cycle: another instance is already running; skipping")
		return
	}
	defer func() {
		_ = release(context.Background())
	}()
	ctx = jobCtx

	logger := slog.Default()
	propertyRepo := postgres.NewPropertyRepo(pool).WithTxRole(postgres.DBRoleWorker)
	tenantRepo := postgres.NewTenantRepo(pool)
	dueRepo := postgres.NewDueRepo(pool)
	eventRepo := postgres.NewEventRepo(pool)
	gamificationRepo := postgres.NewGamificationRepo(pool)
	pub := events.NewPostgresPublisher(eventRepo)

	svc := gamification.NewService(gamificationRepo, tenantRepo, dueRepo, pub, gamification.NewBlobStore())

	properties, err := propertyRepo.List(ctx)
	if err != nil {
		log.Fatal(err)
	}

	// Month to process: previous calendar month
	now := time.Now().UTC()
	prevMonth := now.AddDate(0, -1, 0).Format("2006-01")
	logger.Info("starting monthly gamification cycle", "month", prevMonth, "properties", len(properties))

	for _, p := range properties {
		logger.Info("processing property gamification cycle", "property_id", p.ID, "name", p.Name)

		// 1. Floor cleanliness multiplier
		awarded, err := svc.EvaluateFloorMultipliers(ctx, p.ID, prevMonth)
		if err != nil {
			logger.Error("failed to evaluate floor multipliers", "property_id", p.ID, "err", err)
		} else {
			logger.Info("floor multipliers evaluated", "property_id", p.ID, "floors_awarded", len(awarded))
		}

		// 2. Zero-incident floor bonuses
		floors, err := gamificationRepo.ListFloors(ctx, p.ID)
		if err == nil {
			for _, fl := range floors {
				// Query if any safety violations occurred on this floor
				tenants, err := tenantRepo.ListByProperty(ctx, p.ID)
				if err != nil {
					continue
				}

				incidentCount := 0
				var floorTenants []domain.Tenant
				for _, t := range tenants {
					if t.RoomID == nil {
						continue
					}
					rm, err := gamificationRepo.GetRoomByID(ctx, *t.RoomID)
					if err != nil {
						logger.Warn("gamification-cycle: failed to load room", "room_id", *t.RoomID, "err", err)
						continue
					}
					if rm != nil && rm.FloorId == fl.ID {
						floorTenants = append(floorTenants, t)
						viols, err := gamificationRepo.ListViolationsByTenant(ctx, t.ID)
						if err != nil {
							logger.Warn("gamification-cycle: failed to load violations", "tenant_id", t.ID, "err", err)
							continue
						}
						for _, v := range viols {
							if v.Severity == "safety" && v.CreatedAt.Format("2006-01") == prevMonth {
								incidentCount++
							}
						}
					}
				}

				if incidentCount == 0 && len(floorTenants) > 0 {
					refType := "zero_incident"
					refID := fl.ID.String() + "-" + prevMonth
					for _, t := range floorTenants {
						if _, err := svc.AwardPoints(ctx, t.ID, "NO_INCIDENT_MONTH", &refType, &refID, nil); err != nil {
							logger.Error("gamification-cycle: failed to award zero-incident bonus", "tenant_id", t.ID, "floor_id", fl.ID, "err", err)
						}
					}
					logger.Info("zero-incident bonus awarded to floor", "floor_id", fl.ID, "tenants", len(floorTenants))
				}
			}
		}
	}

	logger.Info("monthly gamification cycle completed successfully")
}
