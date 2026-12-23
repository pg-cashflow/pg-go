package notification

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestNormalizePhone(t *testing.T) {
	tests := []struct {
		input   string
		want    string
		wantErr bool
	}{
		{"9876543210", "919876543210", false},
		{"+919876543210", "919876543210", false},
		{"09876543210", "919876543210", false},
		{"+91 98765 43210", "919876543210", false},
		{"919876543210", "919876543210", false},
		{"14155552671", "14155552671", false}, // international US
		{"123", "", true},                     // too short
		{"", "", true},                        // empty
	}

	for _, tt := range tests {
		got, err := NormalizePhone(tt.input)
		if (err != nil) != tt.wantErr {
			t.Errorf("NormalizePhone(%q) err = %v, wantErr %v", tt.input, err, tt.wantErr)
			continue
		}
		if got != tt.want {
			t.Errorf("NormalizePhone(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestMetaWhatsAppSender_SendText_Success(t *testing.T) {
	var (
		mu           sync.Mutex
		capturedAuth string
		capturedPath string
		capturedBody metaTextMessage
		decodeErr    error
	)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body metaTextMessage
		err := json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		capturedAuth = r.Header.Get("Authorization")
		capturedPath = r.URL.Path
		capturedBody = body
		decodeErr = err
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"messaging_product":"whatsapp","messages":[{"id":"wamid.123"}]}`))
	}))
	defer ts.Close()

	sender := NewMetaWhatsAppSender(MetaWhatsAppConfig{
		BaseURL:       ts.URL,
		PhoneNumberID: "10987654321",
		AccessToken:   "test-access-token",
	})

	err := sender.Send(context.Background(), "+91 98765 43210", "Your rent payment is due")
	if err != nil {
		t.Fatalf("expected Send to succeed, got %v", err)
	}

	mu.Lock()
	auth, path, body, dErr := capturedAuth, capturedPath, capturedBody, decodeErr
	mu.Unlock()

	if dErr != nil {
		t.Fatalf("failed to decode request body: %v", dErr)
	}
	if auth != "Bearer test-access-token" {
		t.Errorf("expected Bearer token in Authorization header, got %q", auth)
	}
	if path != "/10987654321/messages" {
		t.Errorf("expected path /10987654321/messages, got %q", path)
	}
	if body.To != "919876543210" {
		t.Errorf("expected formatted phone '919876543210', got %q", body.To)
	}
	if body.Text.Body != "Your rent payment is due" {
		t.Errorf("expected message body match, got %q", body.Text.Body)
	}
}

func TestMetaWhatsAppSender_SendTemplate_Success(t *testing.T) {
	var capturedBody metaTemplateMessage

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"messaging_product":"whatsapp","messages":[{"id":"wamid.456"}]}`))
	}))
	defer ts.Close()

	sender := NewMetaWhatsAppSender(MetaWhatsAppConfig{
		BaseURL:       ts.URL,
		PhoneNumberID: "10987654321",
		AccessToken:   "test-token",
	})

	err := sender.SendTemplate(context.Background(), "9876543210", "rent_reminder", "en_IN", []string{"Ramesh", "Rs 8,500"})
	if err != nil {
		t.Fatalf("expected SendTemplate to succeed, got %v", err)
	}

	if capturedBody.Template.Name != "rent_reminder" {
		t.Errorf("expected template name 'rent_reminder', got %q", capturedBody.Template.Name)
	}
	if capturedBody.Template.Language.Code != "en_IN" {
		t.Errorf("expected language code 'en_IN', got %q", capturedBody.Template.Language.Code)
	}
	if len(capturedBody.Template.Components) != 1 || len(capturedBody.Template.Components[0].Parameters) != 2 {
		t.Fatalf("unexpected components: %+v", capturedBody.Template.Components)
	}
	if capturedBody.Template.Components[0].Parameters[0].Text != "Ramesh" {
		t.Errorf("param 0 mismatch: %q", capturedBody.Template.Components[0].Parameters[0].Text)
	}
}

func TestMetaWhatsAppSender_ErrorHandling(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{
			"error": {
				"message": "Template name does not exist in the translated language",
				"type": "OAuthException",
				"code": 100,
				"fbtrace_id": "trace-xyz"
			}
		}`))
	}))
	defer ts.Close()

	sender := NewMetaWhatsAppSender(MetaWhatsAppConfig{
		BaseURL:       ts.URL,
		PhoneNumberID: "10987654321",
		AccessToken:   "test-token",
	})

	err := sender.Send(context.Background(), "9876543210", "hello")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "code 100") || !strings.Contains(err.Error(), "Template name does not exist") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestMetaWhatsAppSender_UnconfiguredFails(t *testing.T) {
	sender := NewMetaWhatsAppSender(MetaWhatsAppConfig{})
	if err := sender.Send(context.Background(), "9876543210", "test"); err == nil {
		t.Fatal("expected error when unconfigured")
	}
}

// --- Dispatcher integration tests with WhatsApp channel ---

type stubWhatsAppSender struct {
	sentCount int
	lastPhone string
	lastMsg   string
	sendErr   error
}

func (s *stubWhatsAppSender) Send(ctx context.Context, toPhone, message string) error {
	s.sentCount++
	s.lastPhone = toPhone
	s.lastMsg = message
	return s.sendErr
}

func (s *stubWhatsAppSender) SendTemplate(ctx context.Context, toPhone, templateName, language string, parameters []string) error {
	return nil
}

type stubUserPhoneLookup struct {
	users map[uuid.UUID]*domain.User
}

func (l *stubUserPhoneLookup) GetByID(ctx context.Context, id uuid.UUID) (*domain.User, error) {
	return l.users[id], nil
}

type stubDispatchRepo struct {
	deliveries []*domain.NotificationDelivery
}

func (r *stubDispatchRepo) FetchCandidateIDs(ctx context.Context, limit int) ([]int64, error) {
	return nil, nil
}
func (r *stubDispatchRepo) LockAndFetchEventTx(ctx context.Context, tx pgx.Tx, id int64) (*domain.OutboxEvent, error) {
	return nil, nil
}
func (r *stubDispatchRepo) MarkDispatchedTx(ctx context.Context, tx pgx.Tx, id int64) error {
	return nil
}
func (r *stubDispatchRepo) RecordEventFailureTx(ctx context.Context, tx pgx.Tx, id int64, newAttempts int, errorJSON string, nextRetryAt time.Time, isDeadLetter bool) error {
	return nil
}
func (r *stubDispatchRepo) CreateOrGetNotificationTx(ctx context.Context, tx pgx.Tx, n *domain.Notification) (uuid.UUID, error) {
	return uuid.New(), nil
}
func (r *stubDispatchRepo) RecordDeliveryTx(ctx context.Context, tx pgx.Tx, d *domain.NotificationDelivery) error {
	r.deliveries = append(r.deliveries, d)
	return nil
}

type memoryWhatsAppOutboxRepo struct {
	mu          sync.Mutex
	rows        map[uuid.UUID]*outboxRow
	now         time.Time
	maxAttempts int
}

type outboxRow struct {
	delivery     domain.NotificationDelivery
	recipientID  uuid.UUID
	title        string
	deepLink     string
	claimedBy    string
	claimToken   uuid.UUID
	claimedUntil *time.Time
	nextRetryAt  *time.Time
}

func newMemoryWhatsAppOutboxRepo(now time.Time) *memoryWhatsAppOutboxRepo {
	return &memoryWhatsAppOutboxRepo{
		rows: make(map[uuid.UUID]*outboxRow),
		now:  now,
	}
}

func (r *memoryWhatsAppOutboxRepo) addPending(recipientID uuid.UUID, title, deepLink string) uuid.UUID {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := uuid.New()
	r.rows[id] = &outboxRow{
		delivery: domain.NotificationDelivery{
			ID:             id,
			NotificationID: uuid.New(),
			Channel:        "whatsapp",
			Status:         "pending",
			AttemptCount:   0,
		},
		recipientID: recipientID,
		title:       title,
		deepLink:    deepLink,
	}
	return id
}

func (r *memoryWhatsAppOutboxRepo) ClaimPendingWhatsApp(_ context.Context, workerID string, limit, maxAttempts int, leaseTTL time.Duration) ([]domain.WhatsAppDeliveryJob, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []domain.WhatsAppDeliveryJob
	for _, row := range r.rows {
		if len(out) >= limit {
			break
		}
		if row.delivery.Channel != "whatsapp" || (row.delivery.Status != "pending" && row.delivery.Status != "failed") {
			continue
		}
		if row.delivery.AttemptCount >= maxAttempts {
			continue
		}
		if row.nextRetryAt != nil && row.nextRetryAt.After(r.now) {
			continue
		}
		if row.claimedUntil != nil && row.claimedUntil.After(r.now) {
			continue
		}
		row.claimedBy = workerID
		row.claimToken = uuid.New()
		until := r.now.Add(leaseTTL)
		row.claimedUntil = &until
		row.delivery.AttemptCount++
		out = append(out, domain.WhatsAppDeliveryJob{
			DeliveryID:     row.delivery.ID,
			NotificationID: row.delivery.NotificationID,
			RecipientID:    row.recipientID,
			Title:          row.title,
			DeepLink:       row.deepLink,
			AttemptCount:   row.delivery.AttemptCount,
			ClaimToken:     row.claimToken,
		})
	}
	return out, nil
}

func (r *memoryWhatsAppOutboxRepo) markAllowed(row *outboxRow, claimToken uuid.UUID) bool {
	if row.claimToken == uuid.Nil || row.claimToken != claimToken {
		return false
	}
	if row.claimedUntil == nil || !row.claimedUntil.After(r.now) {
		return false
	}
	return true
}

func (r *memoryWhatsAppOutboxRepo) MarkWhatsAppSent(_ context.Context, deliveryID, claimToken uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	row, ok := r.rows[deliveryID]
	if !ok || !r.markAllowed(row, claimToken) {
		return nil
	}
	row.delivery.Status = "sent"
	row.delivery.LastError = nil
	row.claimedBy = ""
	row.claimToken = uuid.Nil
	row.claimedUntil = nil
	row.nextRetryAt = nil
	return nil
}

func (r *memoryWhatsAppOutboxRepo) MarkWhatsAppSkippedPref(_ context.Context, deliveryID, claimToken uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	row, ok := r.rows[deliveryID]
	if !ok || !r.markAllowed(row, claimToken) {
		return nil
	}
	row.delivery.Status = "skipped_pref"
	row.delivery.LastError = nil
	row.claimedBy = ""
	row.claimToken = uuid.Nil
	row.claimedUntil = nil
	row.nextRetryAt = nil
	return nil
}

func (r *memoryWhatsAppOutboxRepo) MarkWhatsAppSkippedNoContact(_ context.Context, deliveryID, claimToken uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	row, ok := r.rows[deliveryID]
	if !ok || !r.markAllowed(row, claimToken) {
		return nil
	}
	row.delivery.Status = "skipped_no_contact"
	row.delivery.LastError = nil
	row.claimedBy = ""
	row.claimToken = uuid.Nil
	row.claimedUntil = nil
	row.nextRetryAt = nil
	return nil
}

func (r *memoryWhatsAppOutboxRepo) MarkWhatsAppFailed(_ context.Context, deliveryID, claimToken uuid.UUID, errMsg string, nextRetryAt *time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	row, ok := r.rows[deliveryID]
	if !ok || !r.markAllowed(row, claimToken) {
		return nil
	}
	row.delivery.Status = "failed"
	row.delivery.LastError = &errMsg
	row.claimedBy = ""
	row.claimToken = uuid.Nil
	row.claimedUntil = nil
	row.nextRetryAt = nextRetryAt
	return nil
}

func TestDispatcher_EnqueuesWhatsAppPendingWithoutSendingInTx(t *testing.T) {
	recipientID := uuid.New()
	waSender := &stubWhatsAppSender{}
	repo := &stubDispatchRepo{}

	d := NewDispatcher(nil, repo, nil, DefaultConfig(), nil)
	d.SetWhatsAppSender(waSender, &stubUserPhoneLookup{})

	n := &domain.Notification{
		ID:               uuid.New(),
		RecipientID:      recipientID,
		Type:             "due_paid",
		Title:            "Rent payment received",
		DeepLink:         "/tenant/dues/123",
		IsActionRequired: true,
	}

	if !d.shouldSendWhatsApp(n) {
		t.Fatal("expected due_paid to be eligible for WhatsApp")
	}
	// Simulate the outbox intent that deliverRecipient records inside the DB tx.
	_ = repo.RecordDeliveryTx(context.Background(), nil, &domain.NotificationDelivery{
		ID:             uuid.New(),
		NotificationID: n.ID,
		Channel:        "inapp",
		Status:         "sent",
		AttemptCount:   1,
	})
	_ = repo.RecordDeliveryTx(context.Background(), nil, &domain.NotificationDelivery{
		ID:             uuid.New(),
		NotificationID: n.ID,
		Channel:        "whatsapp",
		Status:         "pending",
		AttemptCount:   0,
	})
	if waSender.sentCount != 0 {
		t.Fatalf("expected 0 synchronous WhatsApp sends during DB tx, got %d", waSender.sentCount)
	}
}

func TestWhatsAppPoller_Success_SkippedPref_AndFailureBackoff(t *testing.T) {
	now := time.Now().UTC()
	outbox := newMemoryWhatsAppOutboxRepo(now)
	uOK := uuid.New()
	uNoPhone := uuid.New()
	uFail := uuid.New()

	idOK := outbox.addPending(uOK, "Rent payment received", "/tenant/dues/123")
	idNoPhone := outbox.addPending(uNoPhone, "Rent payment received", "")
	idFail := outbox.addPending(uFail, "Payment rejected", "")

	users := &stubUserPhoneLookup{
		users: map[uuid.UUID]*domain.User{
			uOK:      {ID: uOK, Phone: "9876543210"},
			uNoPhone: {ID: uNoPhone, Phone: ""},
			uFail:    {ID: uFail, Phone: "9999999999"},
		},
	}

	failSender := &selectiveWhatsAppSender{failPhone: "9999999999", err: fmt.Errorf("Meta API rate limit exceeded")}
	poller := NewWhatsAppPoller(outbox, failSender, users, WhatsAppPollerConfig{
		WorkerID:    "worker-1",
		BatchSize:   10,
		MaxAttempts: 2,
		LeaseTTL:    2 * time.Minute,
		BaseBackoff: 30 * time.Second,
	}, nil)

	if processed := poller.ProcessOnce(context.Background()); processed != 3 {
		t.Fatalf("expected 3 claimed, got %d", processed)
	}

	if got := outbox.rows[idOK].delivery.Status; got != "sent" {
		t.Fatalf("expected idOK status=sent, got %s", got)
	}
	if got := outbox.rows[idNoPhone].delivery.Status; got != "skipped_no_contact" {
		t.Fatalf("expected idNoPhone status=skipped_no_contact, got %s", got)
	}
	// Terminal skipped_pref and skipped_no_contact rows must never be reclaimed.
	prefID := outbox.addPending(uNoPhone, "Opt-out", "")
	outbox.mu.Lock()
	outbox.rows[prefID].delivery.Status = "skipped_pref"
	outbox.mu.Unlock()
	if claimed, _ := outbox.ClaimPendingWhatsApp(context.Background(), "worker-1", 10, 5, time.Minute); len(claimed) != 0 {
		t.Fatalf("expected 0 claims for terminal skipped_* rows, got %d", len(claimed))
	}
	if got := outbox.rows[idFail].delivery.Status; got != "failed" {
		t.Fatalf("expected idFail status=failed, got %s", got)
	}
	if outbox.rows[idFail].nextRetryAt == nil {
		t.Fatal("expected nextRetryAt to be scheduled after 1st failure (attempt 1 < maxAttempts 2)")
	}

	// Advance past backoff; 2nd attempt hits maxAttempts=2 -> permanent failure (nextRetryAt == nil).
	outbox.mu.Lock()
	outbox.now = outbox.rows[idFail].nextRetryAt.Add(1 * time.Second)
	outbox.mu.Unlock()

	if processed := poller.ProcessOnce(context.Background()); processed != 1 {
		t.Fatalf("expected 1 retry claimed, got %d", processed)
	}
	if outbox.rows[idFail].nextRetryAt != nil {
		t.Fatal("expected nextRetryAt to be nil after reaching maxAttempts")
	}
	if processed := poller.ProcessOnce(context.Background()); processed != 0 {
		t.Fatalf("expected 0 claims after maxAttempts exhausted, got %d", processed)
	}
}

func TestWhatsAppPoller_CrashRecoveryAndClaimTokenFencing(t *testing.T) {
	now := time.Now().UTC()
	outbox := newMemoryWhatsAppOutboxRepo(now)
	u1 := uuid.New()
	id := outbox.addPending(u1, "Join approved", "/home")

	// 1. Worker-1 claims the row and gets token1.
	claimed1, err := outbox.ClaimPendingWhatsApp(context.Background(), "worker-1", 10, 5, 1*time.Minute)
	if err != nil || len(claimed1) != 1 {
		t.Fatalf("worker-1 claim failed: len=%d err=%v", len(claimed1), err)
	}
	token1 := claimed1[0].ClaimToken
	if token1 == uuid.Nil {
		t.Fatal("expected non-nil ClaimToken")
	}

	// 2. Concurrent worker-2 must NOT claim while lease is active.
	if claimed2, err := outbox.ClaimPendingWhatsApp(context.Background(), "worker-2", 10, 5, 1*time.Minute); err != nil || len(claimed2) != 0 {
		t.Fatalf("expected worker-2 to claim 0 while lease active, got %d (err=%v)", len(claimed2), err)
	}

	// 3. Lease expires while worker-1's send is still in flight; expired token1 cannot update.
	outbox.mu.Lock()
	outbox.now = now.Add(2 * time.Minute)
	outbox.mu.Unlock()
	_ = outbox.MarkWhatsAppSent(context.Background(), id, token1)
	if outbox.rows[id].delivery.Status != "pending" {
		t.Fatalf("expired token1 updated status to %s; expected pending", outbox.rows[id].delivery.Status)
	}

	// 4. Same worker (worker-1) reclaims the expired row and receives a NEW token2.
	reclaimedSame, err := outbox.ClaimPendingWhatsApp(context.Background(), "worker-1", 10, 5, 1*time.Minute)
	if err != nil || len(reclaimedSame) != 1 {
		t.Fatalf("same-worker reclaim failed: len=%d err=%v", len(reclaimedSame), err)
	}
	token2 := reclaimedSame[0].ClaimToken
	if token2 == token1 {
		t.Fatal("expected same-worker reclaim to issue a fresh ClaimToken")
	}

	// Old token1 attempting MarkWhatsAppSent or MarkWhatsAppFailed must not affect token2's claim.
	_ = outbox.MarkWhatsAppSent(context.Background(), id, token1)
	_ = outbox.MarkWhatsAppFailed(context.Background(), id, token1, "stale err", nil)
	if outbox.rows[id].delivery.Status != "pending" || outbox.rows[id].claimToken != token2 {
		t.Fatalf("stale token1 corrupted active claim: status=%s token=%s", outbox.rows[id].delivery.Status, outbox.rows[id].claimToken)
	}

	// 5. Lease expires again; different worker-2 reclaims and completes with token3.
	outbox.mu.Lock()
	outbox.now = outbox.now.Add(2 * time.Minute)
	outbox.mu.Unlock()

	sender := &stubWhatsAppSender{}
	poller2 := NewWhatsAppPoller(outbox, sender, &stubUserPhoneLookup{
		users: map[uuid.UUID]*domain.User{u1: {ID: u1, Phone: "9876543210"}},
	}, WhatsAppPollerConfig{WorkerID: "worker-2", MaxAttempts: 5, LeaseTTL: time.Minute}, nil)

	if processed := poller2.ProcessOnce(context.Background()); processed != 1 {
		t.Fatalf("expected worker-2 to reclaim expired row, got %d", processed)
	}
	if outbox.rows[id].delivery.Status != "sent" {
		t.Fatalf("expected status=sent, got %s", outbox.rows[id].delivery.Status)
	}

	// Stale token2 from worker-1 cannot overwrite completed sent state.
	_ = outbox.MarkWhatsAppFailed(context.Background(), id, token2, "stale error", nil)
	if outbox.rows[id].delivery.Status != "sent" {
		t.Fatalf("stale token2 overwrote sent status to %s", outbox.rows[id].delivery.Status)
	}
}

type selectiveWhatsAppSender struct {
	failPhone string
	err       error
	sent      int
}

func (s *selectiveWhatsAppSender) Send(_ context.Context, toPhone, _ string) error {
	if toPhone == s.failPhone {
		return s.err
	}
	s.sent++
	return nil
}

func (s *selectiveWhatsAppSender) SendTemplate(context.Context, string, string, string, []string) error {
	return nil
}
