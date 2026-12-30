package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

// AuthAuditDurableOutbox provides crash-safe, idempotent durable buffering for
// authentication audit events when the primary audit database is temporarily unavailable.
// Events are persisted to an append-only JSONL spool file (if spoolPath is configured)
// and replayed with their original Event ID so database writes remain idempotent.
type AuthAuditDurableOutbox struct {
	mu          sync.Mutex
	spoolPath   string
	pending     []postgres.AuthAuditEvent
	orphanGrace time.Duration
	readiness   auth.AuthAuditReadiness
}

// AuthAuditReceiptStore checks and cleans up transactional spool receipts during Flush.
type AuthAuditReceiptStore interface {
	HasSpoolReceipt(ctx context.Context, eventID uuid.UUID) (bool, error)
	DeleteSpoolReceipt(ctx context.Context, eventID uuid.UUID) error
}

// SetReadiness attaches a shared runtime readiness tracker to the outbox.
func (o *AuthAuditDurableOutbox) SetReadiness(r auth.AuthAuditReadiness) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.readiness = r
	o.mu.Unlock()
}

// SetOrphanGrace configures how long an uncommitted PREPARED event is retained before
// being discarded as orphaned. Defaults to 60s.
func (o *AuthAuditDurableOutbox) SetOrphanGrace(d time.Duration) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.orphanGrace = d
	o.mu.Unlock()
}

// NewAuthAuditDurableOutbox creates a durable outbox, reloading any uncommitted
// events from spoolPath if it exists on disk. Passing an empty spoolPath creates
// an in-memory-only buffer (useful for unit tests that do not test crash recovery).
func NewAuthAuditDurableOutbox(spoolPath string) (*AuthAuditDurableOutbox, error) {
	trimmed := strings.TrimSpace(spoolPath)
	if trimmed != "" {
		absPath, err := filepath.Abs(trimmed)
		if err != nil {
			return nil, fmt.Errorf("auth audit outbox resolve path: %w", err)
		}
		trimmed = filepath.Clean(absPath)
		base := filepath.Base(trimmed)
		if base == "." || base == ".." || base == string(filepath.Separator) || base == "" {
			return nil, fmt.Errorf("auth audit outbox invalid spool path %q", spoolPath)
		}
	}
	o := &AuthAuditDurableOutbox{
		spoolPath:   trimmed,
		orphanGrace: 60 * time.Second,
	}
	if o.spoolPath != "" {
		if err := ensureSecureSpoolDir(filepath.Dir(o.spoolPath)); err != nil {
			return nil, err
		}
		if err := validateExistingSpoolFile(o.spoolPath); err != nil {
			return nil, err
		}
		if err := o.loadFromDisk(); err != nil {
			return nil, err
		}
		if err := o.verifySpoolWritable(); err != nil {
			return nil, err
		}
	}
	return o, nil
}

func ensureSecureSpoolDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("auth audit outbox mkdir: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("auth audit outbox lstat dir: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("auth audit outbox dir %q must not be a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("auth audit outbox dir %q is not a directory", dir)
	}
	return hardenAndVerifyDirPerms(dir)
}

func validateExistingSpoolFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("auth audit outbox lstat file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("auth audit outbox file %q must not be a symlink", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("auth audit outbox file %q must be a regular file", path)
	}
	return nil
}

func (o *AuthAuditDurableOutbox) verifySpoolWritable() error {
	if err := validateExistingSpoolFile(o.spoolPath); err != nil {
		return err
	}
	f, err := os.OpenFile(o.spoolPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("auth audit outbox verify open: %w", err)
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil {
		return fmt.Errorf("auth audit outbox verify sync: %w", syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("auth audit outbox verify close: %w", closeErr)
	}
	if err := hardenAndVerifyFilePerms(o.spoolPath); err != nil {
		return err
	}
	return syncParentDir(o.spoolPath)
}

func syncParentDir(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("auth audit outbox open dir: %w", err)
	}
	syncErr := dir.Sync()
	closeErr := dir.Close()
	if syncErr != nil {
		return fmt.Errorf("auth audit outbox sync dir: %w", syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("auth audit outbox close dir: %w", closeErr)
	}
	return nil
}

func (o *AuthAuditDurableOutbox) loadFromDisk() error {
	f, err := os.Open(o.spoolPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("auth audit outbox open spool: %w", err)
	}
	defer func() { _ = f.Close() }()

	seen := make(map[uuid.UUID]struct{})
	scanner := bufio.NewScanner(f)
	// Allow up to 1 MiB per audit line.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev postgres.AuthAuditEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return fmt.Errorf("auth audit outbox decode spool: %w", err)
		}
		if ev.ID != uuid.Nil {
			if _, dup := seen[ev.ID]; dup {
				continue
			}
			seen[ev.ID] = struct{}{}
		}
		o.pending = append(o.pending, ev)
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("auth audit outbox scan spool: %w", err)
	}
	return nil
}

// Prepare appends and fsyncs a PREPARED audit event before a database transaction inserts
// its matching receipt into auth_audit_spool_receipts.
func (o *AuthAuditDurableOutbox) Prepare(ev postgres.AuthAuditEvent) (uuid.UUID, error) {
	if o == nil {
		return uuid.Nil, errors.New("auth audit outbox is nil")
	}
	if ev.ID == uuid.Nil {
		ev.ID = uuid.New()
	}
	ev.Prepared = true
	ev.PreparedAt = time.Now().UTC()
	if err := o.Enqueue(ev); err != nil {
		return uuid.Nil, err
	}
	return ev.ID, nil
}

// Enqueue appends an audit event to the durable spool and in-memory queue.
func (o *AuthAuditDurableOutbox) Enqueue(ev postgres.AuthAuditEvent) error {
	if o == nil {
		return errors.New("auth audit outbox is nil")
	}
	if ev.ID == uuid.Nil {
		ev.ID = uuid.New()
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	for _, existing := range o.pending {
		if existing.ID == ev.ID {
			return nil
		}
	}

	if o.spoolPath != "" {
		if err := os.MkdirAll(filepath.Dir(o.spoolPath), 0o700); err != nil {
			return fmt.Errorf("auth audit outbox mkdir: %w", err)
		}
		line, err := json.Marshal(ev)
		if err != nil {
			return fmt.Errorf("auth audit outbox marshal: %w", err)
		}
		f, err := os.OpenFile(o.spoolPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return fmt.Errorf("auth audit outbox append open: %w", err)
		}
		_, writeErr := f.Write(append(line, '\n'))
		syncErr := f.Sync()
		closeErr := f.Close()
		if writeErr != nil {
			return fmt.Errorf("auth audit outbox write: %w", writeErr)
		}
		if syncErr != nil {
			return fmt.Errorf("auth audit outbox sync: %w", syncErr)
		}
		if closeErr != nil {
			return fmt.Errorf("auth audit outbox close: %w", closeErr)
		}
		if err := syncParentDir(o.spoolPath); err != nil {
			return err
		}
	}

	o.pending = append(o.pending, ev)
	return nil
}

// Flush replays buffered events to store in FIFO order. Returns the number of
// recovered events and the first error encountered (remaining events stay queued).
func (o *AuthAuditDurableOutbox) Flush(ctx context.Context, store AuthAuditStore) (int, error) {
	if o == nil || store == nil {
		return 0, nil
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	if len(o.pending) == 0 {
		return 0, nil
	}

	recovered := 0
	dirty := false
	var firstErr error
	var remaining []postgres.AuthAuditEvent
	receiptStore, hasReceiptStore := store.(AuthAuditReceiptStore)
	grace := o.orphanGrace
	if grace <= 0 {
		grace = 60 * time.Second
	}

	for i, ev := range o.pending {
		if ev.Prepared {
			if !hasReceiptStore {
				if !ev.PreparedAt.IsZero() && time.Since(ev.PreparedAt) >= grace {
					dirty = true
					continue
				}
				remaining = append(remaining, ev)
				continue
			}
			hasReceipt, rErr := receiptStore.HasSpoolReceipt(ctx, ev.ID)
			if rErr != nil {
				firstErr = rErr
				remaining = append(remaining, o.pending[i:]...)
				break
			}
			if !hasReceipt {
				if !ev.PreparedAt.IsZero() && time.Since(ev.PreparedAt) >= grace {
					dirty = true
					continue
				}
				remaining = append(remaining, ev)
				continue
			}
		}

		RecordAuthAuditDeliveryRetry()
		if err := store.Record(ctx, ev); err != nil {
			firstErr = err
			remaining = append(remaining, o.pending[i:]...)
			break
		}
		if ev.Prepared && hasReceiptStore {
			_ = receiptStore.DeleteSpoolReceipt(ctx, ev.ID)
		}
		recovered++
		dirty = true
		RecordAuthAuditDeliveryRecovered()
		RecordAuthAuditEvent(ev.EventType, ev.Outcome)
	}

	if dirty {
		o.pending = remaining
		if o.spoolPath != "" {
			if rwErr := o.rewriteSpoolLocked(); rwErr != nil {
				slog.Error("security.auth.audit_spool_rewrite_failed", "err", rwErr)
				if firstErr != nil {
					return recovered, errors.Join(firstErr, fmt.Errorf("auth audit outbox rewrite spool: %w", rwErr))
				}
				return recovered, fmt.Errorf("auth audit outbox rewrite spool: %w", rwErr)
			}
		}
	}
	if firstErr == nil && recovered > 0 && o.readiness != nil {
		o.readiness.MarkHealthy("spool_flush")
	}

	return recovered, firstErr
}

func (o *AuthAuditDurableOutbox) rewriteSpoolLocked() error {
	dir := filepath.Dir(o.spoolPath)
	base := filepath.Base(o.spoolPath)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	if len(o.pending) == 0 {
		if err := root.Remove(base); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return syncParentDir(o.spoolPath)
	}
	tmpPath := o.spoolPath + ".tmp"
	if err := validateExistingSpoolFile(tmpPath); err != nil {
		return err
	}
	f, err := root.OpenFile(base+".tmp", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	for _, ev := range o.pending {
		line, err := json.Marshal(ev)
		if err != nil {
			_ = f.Close()
			return err
		}
		if _, err := f.Write(append(line, '\n')); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, o.spoolPath); err != nil {
		return err
	}
	if err := hardenAndVerifyFilePerms(o.spoolPath); err != nil {
		return err
	}
	return syncParentDir(o.spoolPath)
}

// PendingCount returns the number of buffered audit events awaiting delivery.
func (o *AuthAuditDurableOutbox) PendingCount() int {
	if o == nil {
		return 0
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.pending)
}
