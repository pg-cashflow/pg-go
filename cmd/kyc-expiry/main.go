package main

import (
	"context"
	"crypto/rsa"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/config"
	"github.com/pg-cashflow/pg-go/internal/crypto"
	"github.com/pg-cashflow/pg-go/internal/jobs"
	"github.com/pg-cashflow/pg-go/internal/kyc"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

func buildCashfreeKYCConfig(cfg *config.Config) (cashfree.Config, error) {
	var kycPubKey *rsa.PublicKey
	if strings.EqualFold(cfg.CashfreeKYCAuthMode, "signature") {
		if strings.TrimSpace(cfg.CashfreeKYCPublicKeyPEM) == "" {
			return cashfree.Config{}, fmt.Errorf("kyc-expiry: CASHFREE_KYC_AUTH_MODE=signature requires CASHFREE_KYC_PUBLIC_KEY")
		}
		parsedKey, err := cashfree.ParseRSAPublicKeyOrCertificate([]byte(cfg.CashfreeKYCPublicKeyPEM))
		if err != nil {
			return cashfree.Config{}, fmt.Errorf("kyc-expiry: failed to parse CASHFREE_KYC_PUBLIC_KEY: %w", err)
		}
		kycPubKey = parsedKey
	}
	return cashfree.Config{
		AppID:        cfg.CashfreeKYCAppID,
		SecretKey:    cfg.CashfreeKYCSecretKey,
		KYCClientID:  cfg.CashfreeKYCAppID,
		KYCSecretKey: cfg.CashfreeKYCSecretKey,
		Env:          cfg.CashfreeEnv,
		KYCAuthMode:  cfg.CashfreeKYCAuthMode,
		KYCPublicKey: kycPubKey,
	}, nil
}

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

	// Overlap guard: acquire distributed resource lease to prevent concurrent executions
	jobCtx, release, acquired, err := jobs.AcquireJobLockFenced(ctx, pool, "kyc_expiry")
	if err != nil {
		return err
	}
	if !acquired {
		slog.Info("kyc-expiry: another instance is already running; skipping sweep")
		return nil
	}
	defer func() {
		_ = release(context.Background())
	}()

	var kycDocKey []byte
	if hex64 := cfg.KYCDocCryptoKey; hex64 != "" {
		decoded, decErr := hex.DecodeString(hex64)
		if decErr != nil || len(decoded) != 32 {
			return fmt.Errorf("kyc-expiry: KYC_DOC_CRYPTO_KEY is set but invalid (must be 64 hex chars / 32 bytes): %w", decErr)
		}
		kycDocKey = decoded
	}
	repo := postgres.NewKYCRepo(pool, kycDocKey).WithTxRole(postgres.DBRoleWorker)
	if len(kycDocKey) == 32 {
		activeDocVersion := cfg.KYCDocCryptoKeyVersion
		if activeDocVersion == 0 {
			activeDocVersion = crypto.CurrentKeyVersion
		}
		if kr, err := crypto.NewKeyRing(activeDocVersion, kycDocKey); err == nil {
			for v, k := range cfg.KYCDocCryptoKeys {
				if v != activeDocVersion {
					_ = kr.AddKey(v, k)
				}
			}
			repo.SetKeyRing(kr)
		}
	}
	activeIdentitySecret := cfg.KYCIdentitySecret
	activeHashVersion := int16(1)
	if len(cfg.KYCIdentitySecrets) > 0 {
		var maxVer int16
		for v, s := range cfg.KYCIdentitySecrets {
			if v > maxVer {
				maxVer = v
				activeIdentitySecret = s
				activeHashVersion = v
			}
		}
		repo.SetIdentitySecrets(cfg.KYCIdentitySecrets)
	}
	var poller jobs.DigiLockerPoller
	if cfg.CashfreeKYCAppID != "" && cfg.CashfreeKYCSecretKey != "" {
		cfKYCConfig, err := buildCashfreeKYCConfig(cfg)
		if err != nil {
			return err
		}
		cfKYCClient := cashfree.NewClient(cfKYCConfig)
		cfAdapter := kyc.NewCashfreeAdapter(cfKYCClient)
		poller = kyc.NewService(repo, cfAdapter, kyc.Config{
			IdentitySecret:           activeIdentitySecret,
			HashKeyVersion:           activeHashVersion,
			VerificationValidityDays: cfg.KYCVerificationValidityDays,
		})
	}
	inboxRepo := postgres.NewKYCInboxRepo(pool, repo).WithTxRole(postgres.DBRoleWorker)
	job := jobs.NewKYCExpiryJob(repo).WithPoller(poller).WithInboxPurger(inboxRepo)

	now := time.Now().UTC()
	// TTL for pending sessions is set to 24h to safely exceed Cashfree's max webhook retry
	// backoff window (~24 hours). This prevents the reaper from prematurely marking a verification
	// 'expired' while a delayed/retrying completion webhook is still in flight.
	pendingTTL := 24 * time.Hour

	if err := job.Run(jobCtx, now, pendingTTL); err != nil {
		slog.Error("kyc-expiry job failed", "err", err)
		return err
	}

	refreshRepo := postgres.NewRefreshTokenRepo(pool)
	if n, err := refreshRepo.PurgeExpiredTokens(jobCtx, 24*time.Hour); err != nil {
		slog.Error("kyc-expiry: refresh token purge failed", "err", err)
	} else if n > 0 {
		slog.Info("kyc-expiry: purged expired refresh tokens", "deleted", n)
	}

	if n, err := jobs.TrimKYCFailureLog(jobCtx, pool); err != nil {
		slog.Error("kyc-expiry: failure log trim failed", "err", err)
	} else if n > 0 {
		slog.Info("kyc-expiry: trimmed kyc failure logs", "deleted", n)
	}

	if n, err := jobs.TrimRateLimitBuckets(jobCtx, pool); err != nil {
		slog.Error("kyc-expiry: rate limit bucket trim failed", "err", err)
	} else if n > 0 {
		slog.Info("kyc-expiry: trimmed rate limit buckets", "deleted", n)
	}

	slog.Info("kyc-expiry job finished successfully")
	return nil
}
