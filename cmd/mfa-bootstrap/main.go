// Command mfa-bootstrap issues a single-use, 15-minute TOTP enrollment bootstrap token
// for an owner or platform_ops account using Firebase ID-token authentication on stdin.
//m12:validate-maintenance privileged one-shot bootstrap CLI requiring explicit DATABASE_MAINT_URL, ValidateMaintBootstrapRole, Firebase auth freshness, admin allowlist, and two-person approval for platform_ops
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/config"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

const maxAuthFreshness = 5 * time.Minute

type bootstrapAuthVerifier interface {
	IdentityFromIDToken(ctx context.Context, idToken string) (auth.FirebaseIdentity, error)
}

type adminLookup interface {
	LookupActiveAdminByUID(ctx context.Context, uid string) (userID uuid.UUID, email string, role domain.Role, active bool, err error)
}

type pgAdminLookup struct {
	repo      *postgres.MFARepo
	projectID string
}

func (l pgAdminLookup) LookupActiveAdminByUID(ctx context.Context, uid string) (uuid.UUID, string, domain.Role, bool, error) {
	id, email, roleStr, active, err := l.repo.LookupAdminByFirebaseUID(ctx, l.projectID, uid)
	if err != nil {
		return uuid.Nil, "", "", false, err
	}
	return id, strings.ToLower(strings.TrimSpace(email)), domain.Role(roleStr), active, nil
}

func parseAllowlist(raw string) map[string]bool {
	out := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		if e := strings.ToLower(strings.TrimSpace(part)); e != "" {
			out[e] = true
		}
	}
	return out
}

func verifyAdminIdentity(
	ctx context.Context,
	verifier bootstrapAuthVerifier,
	admins adminLookup,
	idToken string,
	allowlist map[string]bool,
	requirePlatformOps bool,
	allowInitialOwnerBootstrap bool,
	now time.Time,
) (auth.FirebaseIdentity, bool, error) {
	if admins == nil {
		return auth.FirebaseIdentity{}, false, errors.New("admin lookup is required")
	}
	if strings.TrimSpace(idToken) == "" {
		return auth.FirebaseIdentity{}, false, errors.New("empty firebase id token")
	}
	ident, err := verifier.IdentityFromIDToken(ctx, strings.TrimSpace(idToken))
	if err != nil {
		return auth.FirebaseIdentity{}, false, fmt.Errorf("firebase token verification failed: %w", err)
	}
	if ident.UID == "" {
		return auth.FirebaseIdentity{}, false, errors.New("firebase token missing uid")
	}
	if !ident.EmailVerified || strings.TrimSpace(ident.Email) == "" {
		return auth.FirebaseIdentity{}, false, errors.New("verified email is required")
	}
	if ident.AuthTime.IsZero() || now.Sub(ident.AuthTime) > maxAuthFreshness || ident.AuthTime.After(now.Add(1*time.Minute)) {
		return auth.FirebaseIdentity{}, false, errors.New("authentication is not fresh (must reauthenticate within 5 minutes)")
	}
	email := strings.ToLower(strings.TrimSpace(ident.Email))
	if len(allowlist) == 0 || !allowlist[email] {
		return auth.FirebaseIdentity{}, false, fmt.Errorf("email %q is not in MFA_BOOTSTRAP_ADMIN_EMAILS", email)
	}

	_, dbEmail, dbRole, active, err := admins.LookupActiveAdminByUID(ctx, ident.UID)
	if err != nil {
		if !errors.Is(err, postgres.ErrAdminIdentityNotFound) {
			return auth.FirebaseIdentity{}, false, fmt.Errorf("administrator database lookup failed: %w", err)
		}
		if requirePlatformOps || !allowInitialOwnerBootstrap {
			return auth.FirebaseIdentity{}, false, fmt.Errorf("registered administrator account required for uid %s", ident.UID)
		}
		// Explicitly authorized initial-owner bootstrap (atomic one-time eligibility enforced by DB).
		return ident, true, nil
	}
	if !active {
		return auth.FirebaseIdentity{}, false, errors.New("administrator account is disabled")
	}
	if dbEmail != "" && !strings.EqualFold(dbEmail, email) {
		return auth.FirebaseIdentity{}, false, errors.New("token email does not match registered administrator email")
	}
	if requirePlatformOps && dbRole != domain.RolePlatformOps {
		return auth.FirebaseIdentity{}, false, fmt.Errorf("account role %q is not platform_ops", dbRole)
	}
	return ident, false, nil
}

func validateTargetAndAuthorize(
	ctx context.Context,
	targetRole domain.Role,
	verifier bootstrapAuthVerifier,
	admins adminLookup,
	issuerToken, approverToken string,
	allowlist map[string]bool,
	allowInitialOwnerBootstrap bool,
	now time.Time,
) (issuer auth.FirebaseIdentity, approver *auth.FirebaseIdentity, usedInitialOwnerException bool, err error) {
	if targetRole != domain.RoleOwner && targetRole != domain.RolePlatformOps {
		return auth.FirebaseIdentity{}, nil, false, fmt.Errorf("CLI bootstrap is restricted to owner and platform_ops (got %q; managers must use owner API)", targetRole)
	}
	if allowInitialOwnerBootstrap && targetRole != domain.RoleOwner {
		return auth.FirebaseIdentity{}, nil, false, fmt.Errorf("-allow-initial-owner-bootstrap is restricted to owner target role (got %q)", targetRole)
	}
	reqOps := targetRole == domain.RolePlatformOps
	issuer, usedInitialOwnerException, err = verifyAdminIdentity(ctx, verifier, admins, issuerToken, allowlist, reqOps, allowInitialOwnerBootstrap && targetRole == domain.RoleOwner, now)
	if err != nil {
		return auth.FirebaseIdentity{}, nil, false, fmt.Errorf("issuer authorization failed: %w", err)
	}
	if targetRole == domain.RolePlatformOps {
		appIdent, _, err := verifyAdminIdentity(ctx, verifier, admins, approverToken, allowlist, true, false, now)
		if err != nil {
			return auth.FirebaseIdentity{}, nil, false, fmt.Errorf("approver authorization failed: %w", err)
		}
		if appIdent.UID == issuer.UID {
			return auth.FirebaseIdentity{}, nil, false, errors.New("two-person approval requires distinct issuer and approver Firebase UIDs")
		}
		approver = &appIdent
	}
	return issuer, approver, usedInitialOwnerException, nil
}

func readStdinLines(r io.Reader, count int) ([]string, error) {
	scanner := bufio.NewScanner(r)
	lines := make([]string, 0, count)
	for len(lines) < count && scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" {
			lines = append(lines, line)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(lines) < count {
		return nil, fmt.Errorf("expected %d token line(s) on stdin, got %d", count, len(lines))
	}
	return lines, nil
}

func requireExplicitMaintDBURL() (string, error) {
	raw, ok := os.LookupEnv("DATABASE_MAINT_URL")
	if !ok || strings.TrimSpace(raw) == "" {
		return "", errors.New("DATABASE_MAINT_URL is required (fallback to DATABASE_URL is prohibited)")
	}
	return strings.TrimSpace(raw), nil
}

func main() {
	userIDStr := flag.String("target-user", "", "Target privileged user UUID")
	targetRoleFlag := flag.String("target-role", "", "Expected target role (owner or platform_ops)")
	issuerStdin := flag.Bool("issuer-id-token-stdin", false, "Read issuer Firebase ID token from stdin")
	approverStdin := flag.Bool("approver-id-token-stdin", false, "Read second-person approver Firebase ID token from stdin (required for platform_ops)")
	outputFile := flag.String("output-file", "", "Write plaintext bootstrap token to a new owner-only file (mutually exclusive with -interactive)")
	interactive := flag.Bool("interactive", false, "Display plaintext bootstrap token on the interactive terminal only (mutually exclusive with -output-file)")
	allowInitialOwner := flag.Bool("allow-initial-owner-bootstrap", false, "Explicitly authorize one-time initial owner bootstrap for an unregistered allowlisted admin")
	flag.Parse()

	method, outPath, err := resolveDeliveryMethod(*outputFile, *interactive)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: %v\n", err)
		os.Exit(2)
	}
	if err := preflightDelivery(method, outPath); err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: delivery preflight failed: %v\n", err)
		os.Exit(2)
	}

	uid, err := uuid.Parse(strings.TrimSpace(*userIDStr))
	if err != nil {
		fmt.Fprintln(os.Stderr, "mfa-bootstrap: valid -target-user UUID is required")
		os.Exit(2)
	}
	if !*issuerStdin {
		fmt.Fprintln(os.Stderr, "mfa-bootstrap: -issuer-id-token-stdin is required")
		os.Exit(2)
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: config load failed: %v\n", err)
		os.Exit(1)
	}
	if cfg.FirebaseProjectID == "" {
		fmt.Fprintln(os.Stderr, "mfa-bootstrap: FIREBASE_PROJECT_ID is required")
		os.Exit(1)
	}
	allowlist := parseAllowlist(os.Getenv("MFA_BOOTSTRAP_ADMIN_EMAILS"))
	if len(allowlist) == 0 {
		fmt.Fprintln(os.Stderr, "mfa-bootstrap: MFA_BOOTSTRAP_ADMIN_EMAILS is required")
		os.Exit(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	verifier, err := auth.NewFirebaseVerifier(ctx, cfg.FirebaseProjectID, cfg.FirebaseCredentials)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: firebase init failed: %v\n", err)
		os.Exit(1)
	}

	dbURL, err := requireExplicitMaintDBURL()
	if err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: %v\n", err)
		os.Exit(2)
	}
	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, "mfa-bootstrap: db connect failed")
		os.Exit(1)
	}
	defer pool.Close()

	if err := postgres.ValidateMaintBootstrapRole(ctx, pool); err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: database role validation failed: %v\n", err)
		os.Exit(1)
	}

	mfaRepo := postgres.NewMFARepo(pool)
	roleStr, propID, err := mfaRepo.LookupBootstrapTarget(ctx, uid)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: active target user lookup failed: %v\n", err)
		os.Exit(1)
	}
	if *targetRoleFlag != "" && *targetRoleFlag != roleStr {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: target role mismatch (flag=%q, db=%q)\n", *targetRoleFlag, roleStr)
		os.Exit(2)
	}
	targetRole := domain.Role(roleStr)
	neededTokens := 1
	if targetRole == domain.RolePlatformOps {
		if !*approverStdin {
			fmt.Fprintln(os.Stderr, "mfa-bootstrap: -approver-id-token-stdin is required for platform_ops")
			os.Exit(2)
		}
		neededTokens = 2
	}

	tokens, err := readStdinLines(os.Stdin, neededTokens)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: read stdin failed: %v\n", err)
		os.Exit(2)
	}
	var approverTok string
	if neededTokens == 2 {
		approverTok = tokens[1]
	}

	issuer, approver, usedInitialOwner, err := validateTargetAndAuthorize(ctx, targetRole, verifier, pgAdminLookup{repo: mfaRepo, projectID: cfg.FirebaseProjectID}, tokens[0], approverTok, allowlist, *allowInitialOwner, time.Now().UTC())
	if err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: %v\n", err)
		os.Exit(1)
	}

	plain, hash, err := auth.GenerateBootstrapToken()
	if err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: generate token failed: %v\n", err)
		os.Exit(1)
	}
	exp := time.Now().UTC().Add(15 * time.Minute)
	in := postgres.BootstrapTokenInput{
		UserID:                     uid,
		TargetRole:                 roleStr,
		PropertyID:                 propID,
		TokenHash:                  hash,
		FirebaseProjectID:          cfg.FirebaseProjectID,
		IssuerUID:                  issuer.UID,
		IssuerEmail:                strings.ToLower(strings.TrimSpace(issuer.Email)),
		ExpiresAt:                  exp,
		AllowInitialOwnerBootstrap: usedInitialOwner,
	}
	if approver != nil {
		u := approver.UID
		e := strings.ToLower(strings.TrimSpace(approver.Email))
		in.ApproverUID = &u
		in.ApproverEmail = &e
	}
	tokenID, err := mfaRepo.CreateAdminBootstrapTokenWithID(ctx, in)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mfa-bootstrap: persist token failed: %v\n", err)
		os.Exit(1)
	}
	deliveryErr := deliverWithRevocation(ctx, mfaRepo, tokenID, method, outPath, plain, defaultDeliverToken, func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, format, args...)
	})
	auditRecorded := true
	exitCode := 0
	if deliveryErr != nil {
		if errors.Is(deliveryErr, ErrDeliveryAuditFailed) {
			auditRecorded = false
			exitCode = 3
		} else {
			fmt.Fprintf(os.Stderr, "mfa-bootstrap: %v\n", deliveryErr)
			os.Exit(1)
		}
	}
	meta, _ := json.Marshal(map[string]any{
		"issuance_id":     tokenID.String(),
		"user_id":         uid.String(),
		"role":            roleStr,
		"issuer_uid":      issuer.UID,
		"delivery_method": string(method),
		"delivery_status": "delivered",
		"audit_recorded":  auditRecorded,
		"expires_at":      exp.Format(time.RFC3339),
	})
	fmt.Println(string(meta))
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}
