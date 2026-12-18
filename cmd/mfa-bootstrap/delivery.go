package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

type deliveryMethod string

const (
	deliveryFile        deliveryMethod = "output-file"
	deliveryInteractive deliveryMethod = "interactive"
)

type bootstrapTokenStore interface {
	RevokeAdminBootstrapToken(ctx context.Context, tokenID uuid.UUID, reason string) (bool, error)
	RecordBootstrapDeliveryAudit(ctx context.Context, tokenID uuid.UUID, deliveryMethod, deliveryOutcome, revocationOutcome string) error
}

func resolveDeliveryMethod(outputFile string, interactive bool) (deliveryMethod, string, error) {
	trimmed := strings.TrimSpace(outputFile)
	hasFile := trimmed != ""
	if !hasFile && !interactive {
		return "", "", errors.New("exactly one delivery flag is required: -output-file <path> or -interactive")
	}
	if hasFile && interactive {
		return "", "", errors.New("-output-file and -interactive are mutually exclusive")
	}
	if hasFile {
		return deliveryFile, trimmed, nil
	}
	return deliveryInteractive, "", nil
}

func preflightDelivery(method deliveryMethod, outputPath string) error {
	switch method {
	case deliveryFile:
		return preflightOutputFile(outputPath)
	case deliveryInteractive:
		return preflightInteractiveTTY()
	default:
		return fmt.Errorf("unsupported delivery method %q", method)
	}
}

func preflightOutputFile(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("output-file path cannot be empty")
	}
	clean := filepath.Clean(path)
	parent := filepath.Dir(clean)
	parentInfo, err := os.Lstat(parent)
	if err != nil {
		return fmt.Errorf("output parent directory check failed: %w", err)
	}
	if parentInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("output parent directory must not be a symlink")
	}
	if !parentInfo.IsDir() {
		return errors.New("output parent path is not a directory")
	}
	if err := verifyTrustedParentDir(parent, parentInfo); err != nil {
		return err
	}
	if _, err := os.Lstat(clean); err == nil {
		return errors.New("output file or symlink already exists; refusing to overwrite")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("output file check failed: %w", err)
	}
	return nil
}

func deliverSecretFile(path, token string) error {
	if err := preflightOutputFile(path); err != nil {
		return err
	}
	clean := filepath.Clean(path)
	f, err := os.OpenFile(clean, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("exclusive create failed: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(clean)
		}
	}()

	if err := applyAndVerifyOwnerOnlyPerms(f, clean); err != nil {
		return err
	}
	if _, err := f.WriteString(token); err != nil {
		return fmt.Errorf("write bootstrap token: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync bootstrap token file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close bootstrap token file: %w", err)
	}
	cleanup = false
	return nil
}

// ErrDeliveryAuditFailed indicates the bootstrap token was delivered to the recipient
// (and must NOT be revoked), but recording the delivery audit event failed.
var ErrDeliveryAuditFailed = errors.New("delivery succeeded but audit persistence failed")

// deliverWithRevocation executes secure token delivery and revokes + audits the DB record if delivery fails.
func deliverWithRevocation(
	ctx context.Context,
	store bootstrapTokenStore,
	tokenID uuid.UUID,
	method deliveryMethod,
	outputPath string,
	plainToken string,
	deliverFn func(deliveryMethod, string, string) error,
	alertOut func(format string, args ...any),
) error {
	err := deliverFn(method, outputPath, plainToken)
	if err == nil {
		auditCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if auditErr := store.RecordBootstrapDeliveryAudit(auditCtx, tokenID, string(method), "success", "not_applicable"); auditErr != nil {
			if alertOut != nil {
				alertOut("CRITICAL: Bootstrap token delivered successfully.\nCRITICAL: Delivery audit persistence failed (%v).\nCRITICAL: Token remains active until consumption or expiry (issuance_id=%s).\nACTION: Reconcile audit records. Do not reissue automatically.\n",
					auditErr, tokenID)
			}
			return fmt.Errorf("%w: %v", ErrDeliveryAuditFailed, auditErr)
		}
		return nil
	}

	revCtx, revCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer revCancel()
	revoked, revErr := store.RevokeAdminBootstrapToken(revCtx, tokenID, "delivery_failed")
	revOutcome := "revoked"
	if revErr != nil || !revoked {
		revOutcome = "revocation_failed"
		if alertOut != nil {
			alertOut("CRITICAL: bootstrap token delivery failed (%v) AND revocation failed for issuance_id=%s (revoked=%v, err=%v)\n",
				err, tokenID, revoked, revErr)
		}
	}
	auditCtx, auditCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer auditCancel()
	if auditErr := store.RecordBootstrapDeliveryAudit(auditCtx, tokenID, string(method), "failure", revOutcome); auditErr != nil && alertOut != nil {
		alertOut("CRITICAL: Delivery failure audit persistence failed for issuance_id=%s (%v)\n", tokenID, auditErr)
	}
	return fmt.Errorf("secure delivery failed (token revoked=%v): %w", revErr == nil && revoked, err)
}

func defaultDeliverToken(method deliveryMethod, outputPath, plainToken string) error {
	switch method {
	case deliveryFile:
		return deliverSecretFile(outputPath, plainToken)
	case deliveryInteractive:
		return deliverInteractiveTTY(plainToken)
	default:
		return fmt.Errorf("unsupported delivery method %q", method)
	}
}
