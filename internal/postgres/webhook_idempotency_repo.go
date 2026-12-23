package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// WebhookClaimState classifies the atomic outcome of Claim.
type WebhookClaimState string

const (
	WebhookClaimAcquired  WebhookClaimState = "acquired"
	WebhookClaimInFlight  WebhookClaimState = "in_flight"
	WebhookClaimCompleted WebhookClaimState = "completed"
	WebhookClaimConflict  WebhookClaimState = "conflict"
)

// ErrStaleWebhookClaim is returned when Complete or ReleaseFailed is attempted with a stale fence token.
var ErrStaleWebhookClaim = errors.New("postgres: webhook idempotency claim fence token mismatch or not processing")

// WebhookClaimResult carries the outcome of an atomic idempotency claim attempt.
type WebhookClaimResult struct {
	State          WebhookClaimState
	FenceToken     uuid.UUID
	StoredHash     string
	IncomingHash   string
	ResponseStatus int
}

// WebhookIdempotencyRepo coordinates atomic lease-backed webhook idempotency claims in PostgreSQL.
type WebhookIdempotencyRepo struct {
	pool *pgxpool.Pool
}

// NewWebhookIdempotencyRepo constructs a WebhookIdempotencyRepo backed by pool.
func NewWebhookIdempotencyRepo(pool *pgxpool.Pool) *WebhookIdempotencyRepo {
	return &WebhookIdempotencyRepo{pool: pool}
}

// Claim atomically acquires, rejects on payload conflict, returns completed status, or reports in-flight.
func (r *WebhookIdempotencyRepo) Claim(
	ctx context.Context,
	provider string,
	idempotencyKey string,
	payloadHash string,
	leaseDuration time.Duration,
) (WebhookClaimResult, error) {
	if provider == "" {
		provider = "cashfree"
	}
	if idempotencyKey == "" || payloadHash == "" {
		return WebhookClaimResult{}, errors.New("postgres: idempotency key and payload hash are required")
	}
	if leaseDuration <= 0 {
		leaseDuration = 2 * time.Minute
	}
	newFence := uuid.New()
	leaseMicros := leaseDuration.Microseconds()

	var fence uuid.UUID
	err := r.pool.QueryRow(ctx, `
		INSERT INTO webhook_idempotency_claims (
			provider, idempotency_key, payload_hash, status, fence_token, lease_expires_at, created_at, updated_at
		) VALUES (
			$1, $2, $3, 'processing', $4, NOW() + ($5 * INTERVAL '1 microsecond'), NOW(), NOW()
		)
		ON CONFLICT (provider, idempotency_key) DO UPDATE SET
			status = 'processing',
			fence_token = EXCLUDED.fence_token,
			lease_expires_at = EXCLUDED.lease_expires_at,
			last_error = NULL,
			updated_at = NOW()
		WHERE webhook_idempotency_claims.payload_hash = EXCLUDED.payload_hash
		  AND (
			webhook_idempotency_claims.status = 'failed'
			OR (
				webhook_idempotency_claims.status = 'processing'
				AND webhook_idempotency_claims.lease_expires_at <= NOW()
			)
		  )
		RETURNING fence_token
	`, provider, idempotencyKey, payloadHash, newFence, leaseMicros).Scan(&fence)
	if err == nil {
		return WebhookClaimResult{
			State:        WebhookClaimAcquired,
			FenceToken:   fence,
			StoredHash:   payloadHash,
			IncomingHash: payloadHash,
		}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return WebhookClaimResult{}, fmt.Errorf("postgres: claim webhook idempotency: %w", err)
	}

	var storedHash, status string
	var respStatus *int
	err = r.pool.QueryRow(ctx, `
		SELECT payload_hash, status, response_status
		FROM webhook_idempotency_claims
		WHERE provider = $1 AND idempotency_key = $2
	`, provider, idempotencyKey).Scan(&storedHash, &status, &respStatus)
	if err != nil {
		return WebhookClaimResult{}, fmt.Errorf("postgres: inspect existing webhook idempotency claim: %w", err)
	}
	if storedHash != payloadHash {
		return WebhookClaimResult{
			State:        WebhookClaimConflict,
			StoredHash:   storedHash,
			IncomingHash: payloadHash,
		}, nil
	}
	if status == "completed" {
		code := 200
		if respStatus != nil && *respStatus > 0 {
			code = *respStatus
		}
		return WebhookClaimResult{
			State:          WebhookClaimCompleted,
			StoredHash:     storedHash,
			IncomingHash:   payloadHash,
			ResponseStatus: code,
		}, nil
	}
	return WebhookClaimResult{
		State:        WebhookClaimInFlight,
		StoredHash:   storedHash,
		IncomingHash: payloadHash,
	}, nil
}

// Complete marks an actively claimed idempotency row completed only if fenceToken still matches.
func (r *WebhookIdempotencyRepo) Complete(
	ctx context.Context,
	provider string,
	idempotencyKey string,
	fenceToken uuid.UUID,
	responseStatus int,
) error {
	if provider == "" {
		provider = "cashfree"
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE webhook_idempotency_claims
		SET status = 'completed',
		    response_status = $4,
		    completed_at = NOW(),
		    updated_at = NOW()
		WHERE provider = $1
		  AND idempotency_key = $2
		  AND fence_token = $3
		  AND status = 'processing'
	`, provider, idempotencyKey, fenceToken, responseStatus)
	if err != nil {
		return fmt.Errorf("postgres: complete webhook idempotency claim: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrStaleWebhookClaim
	}
	return nil
}

// ReleaseFailed marks an actively claimed row failed so retries can re-acquire immediately.
func (r *WebhookIdempotencyRepo) ReleaseFailed(
	ctx context.Context,
	provider string,
	idempotencyKey string,
	fenceToken uuid.UUID,
	errMsg string,
) error {
	if provider == "" {
		provider = "cashfree"
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE webhook_idempotency_claims
		SET status = 'failed',
		    last_error = $4,
		    lease_expires_at = NOW(),
		    updated_at = NOW()
		WHERE provider = $1
		  AND idempotency_key = $2
		  AND fence_token = $3
		  AND status = 'processing'
	`, provider, idempotencyKey, fenceToken, errMsg)
	if err != nil {
		return fmt.Errorf("postgres: release failed webhook idempotency claim: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrStaleWebhookClaim
	}
	return nil
}
