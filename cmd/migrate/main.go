package main

//m12:validate-exempt validates DB URL only; needs no app secrets

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/joho/godotenv"
	"github.com/pg-cashflow/pg-go/internal/config"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

func validateMigrateArgs(args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("cmd/migrate is forward-only and rejects unsupported positional arguments %v; use Neon PITR or a forward-fix migration for rollback", args)
	}
	return nil
}

func main() {
	urlFlag := flag.String("url", "", "database URL to run migrations against (overrides environment)")
	bootstrapNoLogin := flag.Bool("bootstrap-nologin-privilege-roles", false, "fresh installs only: create/verify dormant *_login wrappers and set pgapp_app/worker/maint to NOLOGIN before migration 201 (ADR-040)")
	flag.Parse()
	if err := validateMigrateArgs(flag.Args()); err != nil {
		log.Fatal(err)
	}
	if err := godotenv.Load(); err != nil && !os.IsNotExist(err) {
		log.Printf("warning: error loading .env: %v", err)
	}

	dbURL := *urlFlag
	if dbURL == "" {
		dbURL = os.Getenv("DATABASE_URL_UNPOOLED")
	}
	if dbURL == "" {
		dbURL = os.Getenv("DIRECT_URL")
	}
	if dbURL == "" {
		dbURL = os.Getenv("DATABASE_MAINT_URL")
	}
	if dbURL == "" {
		dbURL = os.Getenv("DATABASE_ADMIN_URL")
	}
	if dbURL == "" {
		dbURL = os.Getenv("DATABASE_URL")
	}
	if dbURL == "" {
		cfg, err := config.Load()
		if err != nil {
			log.Fatal(err)
		}
		dbURL = cfg.DatabaseMaintURL
	}
	if dbURL == "" {
		log.Fatal("database URL is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()

	dir := os.Getenv("MIGRATIONS_DIR")
	if dir == "" {
		dir = "migrations"
		if _, err := os.Stat(dir); err != nil {
			dir = filepath.Join("..", "..", "migrations")
		}
	}
	if err := postgres.MigrateWithOptions(ctx, pool, dir, postgres.MigrateOptions{
		BootstrapNoLoginPrivilegeRoles: *bootstrapNoLogin,
	}); err != nil {
		log.Fatal(err)
	}
	fmt.Println("migrations applied")
}
