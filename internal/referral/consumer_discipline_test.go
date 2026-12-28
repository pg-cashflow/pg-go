package referral

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestReferralEventConsumer_ProcessEventAsync_UsesBoundedContext(t *testing.T) {
	ctx, cancel := newAsyncConsumerContext()
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("expected async consumer context to have a deadline")
	}
	if time.Until(deadline) <= 0 || time.Until(deadline) > time.Minute {
		t.Fatalf("unexpected deadline: %v", time.Until(deadline))
	}

	// Verify ProcessEventAsync tolerates nil logger without crashing.
	c := NewEventConsumer(nil, nil)
	c.ProcessEventAsync(domain.Event{EventType: domain.EvtDuePaidOnTime, DueID: ptrUUID(uuid.New())})
}

func ptrUUID(id uuid.UUID) *uuid.UUID { return &id }
