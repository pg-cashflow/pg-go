package notification

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// WhatsAppOutboxRepo claims and updates leased WhatsApp delivery rows in notification_deliveries.
type WhatsAppOutboxRepo interface {
	ClaimPendingWhatsApp(ctx context.Context, workerID string, limit, maxAttempts int, leaseTTL time.Duration) ([]domain.WhatsAppDeliveryJob, error)
	MarkWhatsAppSent(ctx context.Context, deliveryID, claimToken uuid.UUID) error
	MarkWhatsAppSkippedPref(ctx context.Context, deliveryID, claimToken uuid.UUID) error
	MarkWhatsAppSkippedNoContact(ctx context.Context, deliveryID, claimToken uuid.UUID) error
	MarkWhatsAppFailed(ctx context.Context, deliveryID, claimToken uuid.UUID, errMsg string, nextRetryAt *time.Time) error
}

// WhatsAppPollerConfig configures the outbox poller for WhatsApp deliveries.
type WhatsAppPollerConfig struct {
	WorkerID     string
	BatchSize    int
	MaxAttempts  int
	LeaseTTL     time.Duration
	PollInterval time.Duration
	IdleInterval time.Duration
	BaseBackoff  time.Duration
}

func DefaultWhatsAppPollerConfig() WhatsAppPollerConfig {
	host, _ := os.Hostname()
	if host == "" {
		host = "worker"
	}
	return WhatsAppPollerConfig{
		WorkerID:     fmt.Sprintf("%s:%d:%s", host, os.Getpid(), uuid.NewString()[:8]),
		BatchSize:    20,
		MaxAttempts:  5,
		LeaseTTL:     2 * time.Minute,
		PollInterval: 500 * time.Millisecond,
		IdleInterval: 3 * time.Second,
		BaseBackoff:  30 * time.Second,
	}
}

// WhatsAppPoller dispatches committed 'pending'/'failed' WhatsApp delivery intents
// outside of any database transaction using lease-fenced claiming and bounded retries.
type WhatsAppPoller struct {
	repo   WhatsAppOutboxRepo
	sender WhatsAppSender
	users  UserPhoneLookup
	cfg    WhatsAppPollerConfig
	log    *slog.Logger
}

func NewWhatsAppPoller(
	repo WhatsAppOutboxRepo,
	sender WhatsAppSender,
	users UserPhoneLookup,
	cfg WhatsAppPollerConfig,
	log *slog.Logger,
) *WhatsAppPoller {
	def := DefaultWhatsAppPollerConfig()
	if cfg.WorkerID == "" {
		cfg.WorkerID = def.WorkerID
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = def.BatchSize
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = def.MaxAttempts
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = def.LeaseTTL
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = def.PollInterval
	}
	if cfg.IdleInterval <= 0 {
		cfg.IdleInterval = def.IdleInterval
	}
	if cfg.BaseBackoff <= 0 {
		cfg.BaseBackoff = def.BaseBackoff
	}
	if log == nil {
		log = slog.Default()
	}
	return &WhatsAppPoller{
		repo:   repo,
		sender: sender,
		users:  users,
		cfg:    cfg,
		log:    log,
	}
}

// Run polls and processes WhatsApp deliveries until ctx is canceled.
func (p *WhatsAppPoller) Run(ctx context.Context) {
	if p == nil || p.repo == nil || p.sender == nil || p.users == nil {
		return
	}
	p.log.Info("whatsapp outbox poller started", "worker_id", p.cfg.WorkerID, "batch_size", p.cfg.BatchSize)
	for {
		processed := p.ProcessOnce(ctx)
		interval := p.cfg.IdleInterval
		if processed > 0 {
			interval = p.cfg.PollInterval
		}
		select {
		case <-ctx.Done():
			p.log.Info("whatsapp outbox poller stopped", "worker_id", p.cfg.WorkerID)
			return
		case <-time.After(interval):
		}
	}
}

// ProcessOnce claims one batch of eligible WhatsApp deliveries and dispatches them
// outside any database transaction. Returns the number of claimed deliveries processed.
func (p *WhatsAppPoller) ProcessOnce(ctx context.Context) int {
	if p == nil || p.repo == nil || p.sender == nil || p.users == nil {
		return 0
	}
	jobs, err := p.repo.ClaimPendingWhatsApp(ctx, p.cfg.WorkerID, p.cfg.BatchSize, p.cfg.MaxAttempts, p.cfg.LeaseTTL)
	if err != nil {
		if ctx.Err() == nil {
			p.log.Error("whatsapp outbox: ClaimPendingWhatsApp failed", "err", err)
		}
		return 0
	}
	for _, job := range jobs {
		if ctx.Err() != nil {
			return len(jobs)
		}
		p.deliverOne(ctx, job)
	}
	return len(jobs)
}

func (p *WhatsAppPoller) deliverOne(ctx context.Context, job domain.WhatsAppDeliveryJob) {
	u, err := p.users.GetByID(ctx, job.RecipientID)
	if err != nil {
		p.recordFailure(ctx, job, fmt.Errorf("lookup user phone: %w", err))
		return
	}
	if u == nil || strings.TrimSpace(u.Phone) == "" {
		if markErr := p.repo.MarkWhatsAppSkippedNoContact(ctx, job.DeliveryID, job.ClaimToken); markErr != nil {
			p.log.Error("whatsapp outbox: mark skipped_no_contact failed", "delivery_id", job.DeliveryID, "err", markErr)
		}
		return
	}

	msg := job.Title
	if job.DeepLink != "" {
		msg = fmt.Sprintf("%s\nView: %s", job.Title, job.DeepLink)
	}

	if sendErr := p.sender.Send(ctx, u.Phone, msg); sendErr != nil {
		p.recordFailure(ctx, job, sendErr)
		return
	}

	if markErr := p.repo.MarkWhatsAppSent(ctx, job.DeliveryID, job.ClaimToken); markErr != nil {
		p.log.Error("whatsapp outbox: mark sent failed", "delivery_id", job.DeliveryID, "err", markErr)
	}
}

func (p *WhatsAppPoller) recordFailure(ctx context.Context, job domain.WhatsAppDeliveryJob, sendErr error) {
	var nextRetry *time.Time
	if job.AttemptCount < p.cfg.MaxAttempts {
		shift := job.AttemptCount - 1
		if shift < 0 {
			shift = 0
		}
		if shift > 6 {
			shift = 6
		}
		t := time.Now().UTC().Add(p.cfg.BaseBackoff * time.Duration(1<<shift))
		nextRetry = &t
	}
	if markErr := p.repo.MarkWhatsAppFailed(ctx, job.DeliveryID, job.ClaimToken, sendErr.Error(), nextRetry); markErr != nil {
		p.log.Error("whatsapp outbox: mark failed error", "delivery_id", job.DeliveryID, "err", markErr)
	}
}
