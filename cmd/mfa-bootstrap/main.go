// Command mfa-bootstrap issues a single-use, 15-minute TOTP enrollment bootstrap token
// for an owner or platform_ops account (enforcing two-person approval for platform_ops).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/config"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

func main() {
	userIDStr := flag.String("user-id", "", "Target privileged user UUID")
	issuer := flag.String("issuer", "", "Issuing administrator identifier")
	approver := flag.String("approver", "", "Second-person approver identifier (required and != issuer for platform_ops)")
	flag.Parse()

	uid, err := uuid.Parse(strings.TrimSpace(*userIDStr))
	if err != nil {
		fmt.Fprintln(os.Stderr, "mfa-bootstrap: valid -user-id UUID is required")
		os.Exit(2)
	}
	iss := strings.TrimSpace(*issuer)
	if iss == "" {
		fmt.Fprintln(os.Stderr, "mfa-bootstrap: -issuer is required")
		os.Exit(2)
	}
	app := strings.TrimSpace(*approver)

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: config load failed: %v\n", err)
		os.Exit(1)
	}
	dbURL := cfg.DatabaseMaintURL
	if dbURL == "" {
		dbURL = cfg.DatabaseURL
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: db connect failed: %v\n", err)
		os.Exit(1)
	}
	defer pool.Close()

	var roleStr string
	var propID *uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT role::text, property_id FROM users WHERE id = $1`, uid).Scan(&roleStr, &propID); err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: user lookup failed: %v\n", err)
		os.Exit(1)
	}
	role := domain.Role(roleStr)
	if !auth.IsPrivilegedRole(role) {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: user role %q is not privileged\n", roleStr)
		os.Exit(1)
	}
	var approvedBy *string
	if role == domain.RolePlatformOps {
		if app == "" || strings.EqualFold(app, iss) {
			fmt.Fprintln(os.Stderr, "mfa-bootstrap: platform_ops requires -approver distinct from -issuer (two-person approval)")
			os.Exit(2)
		}
		approvedBy = &app
	} else if app != "" {
		approvedBy = &app
	}

	plain, hash, err := auth.GenerateBootstrapToken()
	if err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: generate token failed: %v\n", err)
		os.Exit(1)
	}
	exp := time.Now().UTC().Add(15 * time.Minute)
	if err := postgres.NewMFARepo(pool).CreateBootstrapToken(ctx, uid, roleStr, propID, hash, iss, approvedBy, exp); err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: persist token failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("user_id=%s role=%s expires_at=%s bootstrap_token=%s\n", uid, roleStr, exp.Format(time.RFC3339), plain)
}
