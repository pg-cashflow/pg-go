package referral

import (
	"context"
	"log/slog"
	"time"

	"github.com/pg-cashflow/pg-go/internal/domain"
)

const asyncConsumerTimeout = 30 * time.Second

func newAsyncConsumerContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), asyncConsumerTimeout)
}

type EventConsumer struct {
	svc    *Service
	logger *slog.Logger
}

func NewEventConsumer(svc *Service, logger *slog.Logger) *EventConsumer {
	return &EventConsumer{svc: svc, logger: logger}
}

func (c *EventConsumer) ProcessEvent(ctx context.Context, e domain.Event) error {
	if c.svc == nil {
		return nil
	}
	logger := c.logger
	if logger == nil {
		logger = slog.Default()
	}
	switch e.EventType {
	case domain.EvtDuePaidOnTime, domain.EvtDuePaidLate:
		if e.DueID == nil {
			return nil
		}
		if err := c.svc.SettleFirstRentPayment(ctx, *e.DueID); err != nil {
			logger.Warn("referral settle failed", "due_id", e.DueID, "err", err)
		}
	}
	return nil
}

func (c *EventConsumer) ProcessEventAsync(e domain.Event) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger := c.logger
				if logger == nil {
					logger = slog.Default()
				}
				logger.Error("referral async consumer panic recovered", "event_type", e.EventType, "panic", r)
			}
		}()
		ctx, cancel := newAsyncConsumerContext()
		defer cancel()
		_ = c.ProcessEvent(ctx, e)
	}()
}
