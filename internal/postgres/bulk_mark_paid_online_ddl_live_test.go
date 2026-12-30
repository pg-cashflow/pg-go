package postgres

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

// TestMigration196To198_ConcurrentOnlineSafety_LivePG covers Verification Matrix #19:
// Applies migrations 196, 197 (-- migrate:no-transaction CONCURRENTLY), and 198
// (VALIDATE CONSTRAINT under SHARE UPDATE EXCLUSIVE) step-by-step on a fresh isolated
// database seeded at migration 195 while concurrent OLTP readers and writers hit
// payments and dues. Measures and asserts per-migration:
//   - real OLTP read & write overlap during each migration window
//   - observed relation lock modes on public.payments via pg_locks
//   - bounded lock-wait / operation stalls (<= 50 ms max stall on 197 & 198; no ShareLock/AccessExclusive stalls)
//   - final idx_payments_property_batch_ref indisvalid = true and constraints convalidated = true.
func TestMigration196To198_ConcurrentOnlineSafety_LivePG(t *testing.T) {
	baseDSN := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	adminPool, err := pgxpool.New(ctx, baseDSN)
	if err != nil {
		t.Fatalf("connect admin pool: %v", err)
	}
	defer adminPool.Close()

	// Create a disposable sibling database for 001..195 -> concurrent 196..198 verification.
	tmpDB := "pg_test_ddl_" + strings.ReplaceAll(uuid.New().String()[:8], "-", "")
	if _, err := adminPool.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %s`, tmpDB)); err != nil {
		t.Fatalf("CREATE DATABASE %s: %v", tmpDB, err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_, _ = adminPool.Exec(cleanCtx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, tmpDB)
		_, _ = adminPool.Exec(cleanCtx, fmt.Sprintf(`DROP DATABASE IF EXISTS %s`, tmpDB))
	})

	u, err := url.Parse(baseDSN)
	if err != nil {
		t.Fatalf("parse baseDSN: %v", err)
	}
	u.Path = "/" + tmpDB
	tmpDSN := u.String()

	pool, err := pgxpool.New(ctx, tmpDSN)
	if err != nil {
		t.Fatalf("connect tmpDB pool: %v", err)
	}
	defer pool.Close()

	// Separate pool for migration & pg_locks observer so OLTP contention never starves observation.
	migPool, err := pgxpool.New(ctx, tmpDSN)
	if err != nil {
		t.Fatalf("connect migPool: %v", err)
	}
	defer migPool.Close()

	migDir := "../../migrations"
	entries, err := os.ReadDir(migDir)
	if err != nil {
		t.Fatalf("ReadDir migrations: %v", err)
	}
	stepDir := t.TempDir()
	var files196To198 []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		if len(e.Name()) >= 4 && e.Name()[:3] >= "196" && e.Name()[3] == '_' {
			files196To198 = append(files196To198, e.Name())
			continue
		}
		data, err := os.ReadFile(filepath.Join(migDir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		if err := os.WriteFile(filepath.Join(stepDir, e.Name()), data, 0o600); err != nil {
			t.Fatalf("write %s: %v", e.Name(), err)
		}
	}
	sort.Strings(files196To198)
	if len(files196To198) != 3 {
		t.Fatalf("expected 3 migration files (196..198), found %v", files196To198)
	}

	if err := Migrate(ctx, migPool, stepDir); err != nil {
		t.Fatalf("Migrate(001..195): %v", err)
	}

	// Seed baseline OLTP data (property, tenant, dues, payments) before applying 196..198.
	propID := uuid.New()
	tenantID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.properties (id, name, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'OnlineDDLProp', '+917700000001', 'ddl@upi', 'DDLOwner', 'ddl@example.com', 'DDL001')`, propID); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, 'DDLTenant', '+917700000002', '101', 50000, 5, 'active')`, tenantID, propID); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	for i := 0; i < 200; i++ {
		dueID := uuid.New()
		payID := uuid.New()
		pStart := time.Date(2005+(i/12), time.Month((i%12)+1), 1, 0, 0, 0, 0, time.UTC)
		pEnd := pStart.AddDate(0, 1, -1)
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
			VALUES ($1, $2, $3, 'rent', 0, 50000, 'paid', $4, $5, $4, $6)`,
			dueID, propID, tenantID, pStart, pEnd, fmt.Sprintf("DL%04d", i)); err != nil {
			t.Fatalf("seed due %d: %v", i, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.payments (id, property_id, tenant_id, due_id, amount, matched_by, provider, matched_at, created_at)
			VALUES ($1, $2, $3, $4, 50000, 'cash', 'manual', NOW(), NOW())`,
			payID, propID, tenantID, dueID); err != nil {
			t.Fatalf("seed payment %d: %v", i, err)
		}
	}

	var writeSeq atomic.Int64
	runStep := func(migFile string, enforceNoShareLock bool, maxStallBound time.Duration) {
		t.Helper()
		// Add this single migration file into stepDir so Migrate applies exactly it.
		data, err := os.ReadFile(filepath.Join(migDir, migFile))
		if err != nil {
			t.Fatalf("read %s: %v", migFile, err)
		}
		if err := os.WriteFile(filepath.Join(stepDir, migFile), data, 0o600); err != nil {
			t.Fatalf("write %s: %v", migFile, err)
		}

		stop := make(chan struct{})
		var reads, writes, errs, ungrantedWaits atomic.Int64
		var maxReadNs, maxWriteNs atomic.Int64
		var lockMu sync.Mutex
		observedPayLocks := make(map[string]int)

		updateMax := func(dst *atomic.Int64, d time.Duration) {
			ns := d.Nanoseconds()
			for {
				cur := dst.Load()
				if ns <= cur || dst.CompareAndSwap(cur, ns) {
					return
				}
			}
		}

		var wg sync.WaitGroup
		// 2 OLTP readers
		for w := 0; w < 2; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						start := time.Now()
						var cnt int
						if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE property_id = $1`, propID).Scan(&cnt); err != nil {
							errs.Add(1)
						} else {
							reads.Add(1)
							updateMax(&maxReadNs, time.Since(start))
						}
						time.Sleep(2 * time.Millisecond)
					}
				}
			}()
		}
		// 2 OLTP writers
		for w := 0; w < 2; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						seq := writeSeq.Add(1)
						dueID := uuid.New()
						payID := uuid.New()
						pStart := time.Date(2030+int(seq/12), time.Month((seq%12)+1), 1, 0, 0, 0, 0, time.UTC)
						pEnd := pStart.AddDate(0, 1, -1)
						start := time.Now()
						if _, err := pool.Exec(ctx, `
							INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
							VALUES ($1, $2, $3, 'rent', 0, 50000, 'paid', $4, $5, $4, $6)`,
							dueID, propID, tenantID, pStart, pEnd, fmt.Sprintf("W%05d", seq)); err != nil {
							errs.Add(1)
						} else if _, err := pool.Exec(ctx, `
							INSERT INTO public.payments (id, property_id, tenant_id, due_id, amount, matched_by, provider, matched_at, created_at)
							VALUES ($1, $2, $3, $4, 50000, 'cash', 'manual', NOW(), NOW())`,
							payID, propID, tenantID, dueID); err != nil {
							errs.Add(1)
						} else {
							writes.Add(1)
							updateMax(&maxWriteNs, time.Since(start))
						}
						time.Sleep(3 * time.Millisecond)
					}
				}
			}()
		}
		// High-frequency pg_locks observer on public.payments
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					rows, qErr := adminPool.Query(ctx, `
						SELECT l.mode, l.granted
						FROM pg_locks l
						JOIN pg_class c ON c.oid = l.relation
						JOIN pg_database d ON d.oid = l.database
						WHERE d.datname = $1 AND c.relname = 'payments' AND l.locktype = 'relation'`, tmpDB)
					if qErr == nil {
						for rows.Next() {
							var mode string
							var granted bool
							if sErr := rows.Scan(&mode, &granted); sErr == nil {
								lockMu.Lock()
								observedPayLocks[mode]++
								lockMu.Unlock()
								if !granted {
									ungrantedWaits.Add(1)
								}
							}
						}
						rows.Close()
					}
					time.Sleep(2 * time.Millisecond)
				}
			}
		}()

		// Give OLTP workers a moment to be actively running BEFORE migration starts.
		for waitStart := time.Now(); time.Since(waitStart) < 500*time.Millisecond; {
			if reads.Load() > 0 && writes.Load() > 0 {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}

		// Reset per-migration latency & overlap counters right as migration executes.
		reads.Store(0)
		writes.Store(0)
		maxReadNs.Store(0)
		maxWriteNs.Store(0)
		ungrantedWaits.Store(0)
		lockMu.Lock()
		observedPayLocks = make(map[string]int)
		lockMu.Unlock()

		migStart := time.Now()
		migErr := Migrate(ctx, migPool, stepDir)
		migDur := time.Since(migStart)

		// Capture window metrics immediately at migration completion.
		stepReads := reads.Load()
		stepWrites := writes.Load()
		stepErrs := errs.Load()
		stepMaxRead := time.Duration(maxReadNs.Load())
		stepMaxWrite := time.Duration(maxWriteNs.Load())
		stepUngranted := ungrantedWaits.Load()
		lockMu.Lock()
		locksCopy := make(map[string]int, len(observedPayLocks))
		for k, v := range observedPayLocks {
			locksCopy[k] = v
		}
		lockMu.Unlock()

		close(stop)
		wg.Wait()

		t.Logf("[#19 %s] dur=%v reads=%d (max=%v) writes=%d (max=%v) errs=%d ungranted_locks=%d pay_locks=%v",
			migFile, migDur.Round(time.Millisecond),
			stepReads, stepMaxRead.Round(time.Microsecond),
			stepWrites, stepMaxWrite.Round(time.Microsecond),
			stepErrs, stepUngranted, locksCopy)

		if migErr != nil {
			t.Fatalf("%s failed: %v", migFile, migErr)
		}
		if stepErrs != 0 {
			t.Fatalf("%s: observed %d OLTP errors", migFile, stepErrs)
		}
		if stepReads == 0 || stepWrites == 0 {
			t.Fatalf("%s: expected real OLTP overlap (reads=%d, writes=%d)", migFile, stepReads, stepWrites)
		}
		if enforceNoShareLock {
			if locksCopy["ShareLock"] > 0 {
				t.Fatalf("%s: unexpected ShareLock on public.payments: %v", migFile, locksCopy)
			}
			if locksCopy["AccessExclusiveLock"] > 0 {
				t.Fatalf("%s: unexpected AccessExclusiveLock on public.payments: %v", migFile, locksCopy)
			}
		}
		if maxStallBound > 0 {
			if stepMaxRead > maxStallBound {
				t.Fatalf("%s: max OLTP read latency %v exceeded %v bound", migFile, stepMaxRead, maxStallBound)
			}
			if stepMaxWrite > maxStallBound {
				t.Fatalf("%s: max OLTP write latency %v exceeded %v bound", migFile, stepMaxWrite, maxStallBound)
			}
		}
	}

	// 196: brief metadata lock (new table + nullable column + NOT VALID constraints).
	runStep(files196To198[0], false, 200*time.Millisecond)
	// 197: CREATE INDEX CONCURRENTLY (-- migrate:no-transaction) — no ShareLock/AccessExclusive, <=50ms stall.
	runStep(files196To198[1], true, 50*time.Millisecond)
	// 198: VALIDATE CONSTRAINT (SHARE UPDATE EXCLUSIVE) — no ShareLock/AccessExclusive, <=50ms stall.
	runStep(files196To198[2], true, 50*time.Millisecond)

	// Verify 197 index is valid and 198 constraints are validated.
	var indValid bool
	if err := migPool.QueryRow(ctx, `
		SELECT i.indisvalid
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid
		WHERE c.relname = 'idx_payments_property_batch_ref'`).Scan(&indValid); err != nil || !indValid {
		t.Fatalf("idx_payments_property_batch_ref indisvalid=%v err=%v", indValid, err)
	}
	for _, conName := range []string{"chk_payment_batch_requires_property", "fk_payments_bulk_batch", "chk_bulk_mark_paid_confirmed_fields"} {
		var validated bool
		if err := migPool.QueryRow(ctx, `SELECT convalidated FROM pg_constraint WHERE conname = $1`, conName).Scan(&validated); err != nil || !validated {
			t.Fatalf("constraint %s convalidated=%v err=%v", conName, validated, err)
		}
	}
}
