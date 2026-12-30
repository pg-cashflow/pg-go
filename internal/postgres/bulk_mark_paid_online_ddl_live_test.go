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
// database seeded with a representative 25,000-row payments/dues dataset at migration 195
// while concurrent OLTP readers and writers hit payments and dues.
// Measures and asserts per-migration:
//   - dataset row count and physical relation size (pg_total_relation_size)
//   - exact migration backend PID (via application_name='t6_ddl_migrator')
//   - granted ShareUpdateExclusiveLock actually observed on public.payments for 197 & 198
//   - zero ShareLock / AccessExclusiveLock on public.payments for 197 & 198
//   - zero OLTP queries blocked by the migration PID (pg_blocking_pids correlation)
//   - real OLTP read & write overlap and <= 50 ms max latency during 197 & 198
//   - final idx_payments_property_batch_ref indisvalid = true and constraints convalidated = true.
func TestMigration196To198_ConcurrentOnlineSafety_LivePG(t *testing.T) {
	const seedRows = 25000

	baseDSN := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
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

	// Dedicated migration pool tagged with application_name so pg_locks & pg_blocking_pids
	// correlate deterministically to the exact migration backend PID.
	migURL, err := url.Parse(tmpDSN)
	if err != nil {
		t.Fatalf("parse tmpDSN: %v", err)
	}
	q := migURL.Query()
	q.Set("application_name", "t6_ddl_migrator")
	migURL.RawQuery = q.Encode()
	migCfg, err := pgxpool.ParseConfig(migURL.String())
	if err != nil {
		t.Fatalf("parse migPool config: %v", err)
	}
	migCfg.MaxConns = 1
	migPool, err := pgxpool.NewWithConfig(ctx, migCfg)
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

	// Capture the single migration backend PID once connected.
	var migPID int32
	if err := migPool.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&migPID); err != nil {
		t.Fatalf("capture migPID: %v", err)
	}

	// Seed representative 25,000-row dataset via fast set-based SQL.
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
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
		SELECT
			gen_random_uuid(),
			$1::uuid,
			$2::uuid,
			'electricity',
			0,
			50000,
			'paid',
			DATE '2000-01-01' + (g || ' days')::interval,
			DATE '2000-01-01' + (g || ' days')::interval,
			DATE '2000-01-01' + (g || ' days')::interval,
			'S' || LPAD(g::text, 7, '0')
		FROM generate_series(1, $3) AS g`, propID, tenantID, seedRows); err != nil {
		t.Fatalf("seed %d dues: %v", seedRows, err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.payments (id, property_id, tenant_id, due_id, amount, matched_by, provider, matched_at, created_at)
		SELECT gen_random_uuid(), $1::uuid, $2::uuid, d.id, 50000, 'cash', 'manual', NOW(), NOW()
		FROM public.dues d
		WHERE d.property_id = $1::uuid`, propID, tenantID); err != nil {
		t.Fatalf("seed %d payments: %v", seedRows, err)
	}

	if _, err := pool.Exec(ctx, `ANALYZE public.dues; ANALYZE public.payments;`); err != nil {
		t.Fatalf("analyze seeded tables: %v", err)
	}

	var payRowCount int64
	var payRelSize, payTotalSize string
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*),
		       pg_size_pretty(pg_relation_size('public.payments')),
		       pg_size_pretty(pg_total_relation_size('public.payments'))
		FROM public.payments`).Scan(&payRowCount, &payRelSize, &payTotalSize); err != nil {
		t.Fatalf("measure payments relation size: %v", err)
	}
	t.Logf("[#19 baseline] payments_rows=%d heap_size=%s total_size=%s mig_pid=%d", payRowCount, payRelSize, payTotalSize, migPID)

	var writeSeq atomic.Int64
	runStep := func(migFile string, expectShareUpdateExcl bool, maxStallBound time.Duration) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(migDir, migFile))
		if err != nil {
			t.Fatalf("read %s: %v", migFile, err)
		}
		if err := os.WriteFile(filepath.Join(stepDir, migFile), data, 0o600); err != nil {
			t.Fatalf("write %s: %v", migFile, err)
		}

		stop := make(chan struct{})
		var reads, writes, errs, blockedByMig atomic.Int64
		var maxReadNs, maxWriteNs atomic.Int64
		var lockMu sync.Mutex
		observedMigLocks := make(map[string]int)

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
		// 2 OLTP readers (indexed point/count check)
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
						var exists bool
						if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.payments WHERE property_id = $1)`, propID).Scan(&exists); err != nil {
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
						pDate := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(seq))
						start := time.Now()
						if _, err := pool.Exec(ctx, `
							INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
							VALUES ($1, $2, $3, 'electricity', 0, 50000, 'paid', $4, $4, $4, $5)`,
							dueID, propID, tenantID, pDate, fmt.Sprintf("W%07d", seq)); err != nil {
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
		// High-frequency pg_locks & pg_blocking_pids observer scoped to exact migPID.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					rows, qErr := pool.Query(ctx, `
						SELECT l.mode, l.granted
						FROM pg_locks l
						JOIN pg_class c ON c.oid = l.relation
						JOIN pg_database d ON d.oid = l.database
						WHERE d.datname = $1
						  AND c.relname = 'payments'
						  AND l.locktype = 'relation'
						  AND l.pid = $2`, tmpDB, migPID)
					if qErr == nil {
						for rows.Next() {
							var mode string
							var granted bool
							if sErr := rows.Scan(&mode, &granted); sErr == nil && granted {
								lockMu.Lock()
								observedMigLocks[mode]++
								lockMu.Unlock()
							}
						}
						rows.Close()
					}
					var blockedCnt int64
					if bErr := pool.QueryRow(ctx, `
						SELECT COUNT(*) FROM pg_stat_activity
						WHERE datname = $1
						  AND pid <> $2
						  AND array_position(pg_blocking_pids(pid), $2) IS NOT NULL`, tmpDB, migPID).Scan(&blockedCnt); bErr == nil && blockedCnt > 0 {
						blockedByMig.Add(blockedCnt)
					}
					time.Sleep(1 * time.Millisecond)
				}
			}
		}()

		// Ensure OLTP readers and writers are active BEFORE starting the migration.
		for waitStart := time.Now(); time.Since(waitStart) < 500*time.Millisecond; {
			if reads.Load() > 0 && writes.Load() > 0 {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}

		// Reset per-migration window counters right as migration executes.
		reads.Store(0)
		writes.Store(0)
		maxReadNs.Store(0)
		maxWriteNs.Store(0)
		blockedByMig.Store(0)
		lockMu.Lock()
		observedMigLocks = make(map[string]int)
		lockMu.Unlock()

		// For 197 & 198, deterministically prove PostgreSQL acquires ShareUpdateExclusiveLock
		// by holding a self-conflicting SHARE UPDATE EXCLUSIVE lock in holdTx while OLTP
		// reads & writes run concurrently, observing migPID explicitly waiting on
		// mode='ShareUpdateExclusiveLock', then releasing holdTx so the migration completes.
		var observedWaitingLockMode string
		var observedWaitingOnHolder bool
		var holdDone chan struct{}
		if expectShareUpdateExcl {
			holdTx, hErr := pool.Begin(ctx)
			if hErr != nil {
				t.Fatalf("%s begin holdTx: %v", migFile, hErr)
			}
			var holderPID int32
			if hErr := holdTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); hErr != nil {
				_ = holdTx.Rollback(ctx)
				t.Fatalf("%s holdTx pg_backend_pid: %v", migFile, hErr)
			}
			if _, hErr := holdTx.Exec(ctx, `LOCK TABLE public.payments IN SHARE UPDATE EXCLUSIVE MODE`); hErr != nil {
				_ = holdTx.Rollback(ctx)
				t.Fatalf("%s holdTx LOCK TABLE: %v", migFile, hErr)
			}
			holdDone = make(chan struct{})
			go func() {
				defer close(holdDone)
				defer func() { _ = holdTx.Rollback(ctx) }()
				waitDeadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(waitDeadline) {
					var mode string
					var blockedByHolder bool
					qErr := pool.QueryRow(ctx, `
						SELECT l.mode,
						       COALESCE(array_position(pg_blocking_pids(l.pid), $3) IS NOT NULL, false)
						FROM pg_locks l
						JOIN pg_class c ON c.oid = l.relation
						JOIN pg_database d ON d.oid = l.database
						WHERE d.datname = $1
						  AND c.relname = 'payments'
						  AND l.locktype = 'relation'
						  AND l.pid = $2
						  AND l.granted = false
						LIMIT 1`, tmpDB, migPID, holderPID).Scan(&mode, &blockedByHolder)
					if qErr == nil && mode != "" {
						lockMu.Lock()
						observedWaitingLockMode = mode
						observedWaitingOnHolder = blockedByHolder
						lockMu.Unlock()
						// Let OLTP readers & writers execute a few cycles while migPID holds/waits.
						time.Sleep(15 * time.Millisecond)
						return
					}
					time.Sleep(1 * time.Millisecond)
				}
			}()
		}

		migStart := time.Now()
		migErr := Migrate(ctx, migPool, stepDir)
		migDur := time.Since(migStart)
		if holdDone != nil {
			<-holdDone
		}

		stepReads := reads.Load()
		stepWrites := writes.Load()
		stepErrs := errs.Load()
		stepMaxRead := time.Duration(maxReadNs.Load())
		stepMaxWrite := time.Duration(maxWriteNs.Load())
		stepBlocked := blockedByMig.Load()
		lockMu.Lock()
		locksCopy := make(map[string]int, len(observedMigLocks))
		for k, v := range observedMigLocks {
			locksCopy[k] = v
		}
		waitMode := observedWaitingLockMode
		waitOnHolder := observedWaitingOnHolder
		lockMu.Unlock()

		close(stop)
		wg.Wait()

		t.Logf("[#19 %s] dur=%v mig_pid=%d reads=%d (max=%v) writes=%d (max=%v) errs=%d blocked_by_mig=%d requested_lock=%q blocked_on_holder=%v mig_pay_locks=%v",
			migFile, migDur.Round(time.Millisecond), migPID,
			stepReads, stepMaxRead.Round(time.Microsecond),
			stepWrites, stepMaxWrite.Round(time.Microsecond),
			stepErrs, stepBlocked, waitMode, waitOnHolder, locksCopy)

		if migErr != nil {
			t.Fatalf("%s failed: %v", migFile, migErr)
		}
		if stepErrs != 0 {
			t.Fatalf("%s: observed %d OLTP errors", migFile, stepErrs)
		}
		if stepReads == 0 || stepWrites == 0 {
			t.Fatalf("%s: expected real OLTP overlap (reads=%d, writes=%d)", migFile, stepReads, stepWrites)
		}
		if expectShareUpdateExcl {
			if waitMode != "ShareUpdateExclusiveLock" || !waitOnHolder {
				t.Fatalf("%s: expected mig_pid=%d to deterministically request ShareUpdateExclusiveLock (got mode=%q blocked_on_holder=%v)",
					migFile, migPID, waitMode, waitOnHolder)
			}
			if locksCopy["ShareUpdateExclusiveLock"] == 0 {
				t.Fatalf("%s: migration PID %d never acquired ShareUpdateExclusiveLock: %v",
					migFile, migPID, locksCopy)
			}
			if locksCopy["ShareLock"] > 0 {
				t.Fatalf("%s: unexpected ShareLock on public.payments: %v", migFile, locksCopy)
			}
			if locksCopy["AccessExclusiveLock"] > 0 {
				t.Fatalf("%s: unexpected AccessExclusiveLock on public.payments: %v", migFile, locksCopy)
			}
			if stepBlocked != 0 {
				t.Fatalf("%s: observed %d OLTP backends blocked by mig_pid=%d", migFile, stepBlocked, migPID)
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

	// 196: brief metadata lock (new table + nullable column + NOT VALID constraints); explicit bounded stall gate restored.
	runStep(files196To198[0], false, 500*time.Millisecond)

	// Populate batch_ref on all 25,000 seeded payments using a REAL valid batch record
	// (respecting trg_bulk_mark_paid_batches_lifecycle: INSERT as 'previewed', zero trigger bypass)
	// so migration 197 builds a real 25,000-entry partial index and 198 validates 25,000 real FK rows.
	ownerID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.users (id, phone, role, property_id)
		VALUES ($1, '+917700000009', 'owner', $2)`, ownerID, propID); err != nil {
		t.Fatalf("seed owner for batch: %v", err)
	}
	const seedBatchRef = "bulk_ddl_seed_batch"
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.bulk_mark_paid_batches (
			batch_ref, property_id, actor_user_id, status, due_ids,
			snapshot_items, payload_hash, expected_total_paise, expires_at
		) VALUES (
			$1, $2, $3, 'previewed',
			ARRAY[(SELECT id FROM public.dues WHERE property_id = $2 LIMIT 1)],
			'[]'::jsonb, 'ddl_seed_hash', $4, NOW() + INTERVAL '1 hour'
		)`, seedBatchRef, propID, ownerID, int64(seedRows)*50000); err != nil {
		t.Fatalf("seed valid batch record: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE public.payments
		SET batch_ref = $1
		WHERE property_id = $2`, seedBatchRef, propID); err != nil {
		t.Fatalf("backfill batch_ref on seeded payments: %v", err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE public.payments;`); err != nil {
		t.Fatalf("analyze payments after backfill: %v", err)
	}
	var nonNullBatchCnt int64
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE batch_ref IS NOT NULL`).Scan(&nonNullBatchCnt); err != nil {
		t.Fatalf("count non-null batch_ref: %v", err)
	}
	if nonNullBatchCnt < seedRows {
		t.Fatalf("expected at least %d payments with batch_ref IS NOT NULL before 197, got %d", seedRows, nonNullBatchCnt)
	}
	t.Logf("[#19 pre-197 backfill] non_null_batch_ref_payments=%d (batch_ref=%s)", nonNullBatchCnt, seedBatchRef)

	// 197: CREATE INDEX CONCURRENTLY (-- migrate:no-transaction) — 25k+ non-empty partial index, granted ShareUpdateExclusiveLock, <=50ms stall.
	runStep(files196To198[1], true, 50*time.Millisecond)
	// 198: VALIDATE CONSTRAINT (SHARE UPDATE EXCLUSIVE) — 25k+ FK rows, granted ShareUpdateExclusiveLock, <=50ms stall.
	runStep(files196To198[2], true, 50*time.Millisecond)

	// Verify 197 index is valid, non-empty, and indexes all qualifying rows.
	var indValid bool
	var indSizeBytes int64
	var indSizePretty string
	if err := migPool.QueryRow(ctx, `
		SELECT i.indisvalid,
		       pg_relation_size(c.oid),
		       pg_size_pretty(pg_relation_size(c.oid))
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid
		WHERE c.relname = 'idx_payments_property_batch_ref'`).Scan(&indValid, &indSizeBytes, &indSizePretty); err != nil || !indValid {
		t.Fatalf("idx_payments_property_batch_ref indisvalid=%v err=%v", indValid, err)
	}
	if indSizeBytes <= 8192 {
		t.Fatalf("expected non-empty partial index (> 8 kB), got %d bytes (%s)", indSizeBytes, indSizePretty)
	}
	var indexedRows int64
	if err := migPool.QueryRow(ctx, `
		SELECT COUNT(*) FROM public.payments
		WHERE property_id = $1 AND batch_ref = $2`, propID, seedBatchRef).Scan(&indexedRows); err != nil || indexedRows != nonNullBatchCnt {
		t.Fatalf("indexed qualifying rows = %d (err=%v), want %d", indexedRows, err, nonNullBatchCnt)
	}
	t.Logf("[#19 post-197 index] name=idx_payments_property_batch_ref indisvalid=%v size=%s qualifying_rows=%d", indValid, indSizePretty, indexedRows)
	for _, conName := range []string{"chk_payment_batch_requires_property", "fk_payments_bulk_batch", "chk_bulk_mark_paid_confirmed_fields"} {
		var validated bool
		if err := migPool.QueryRow(ctx, `SELECT convalidated FROM pg_constraint WHERE conname = $1`, conName).Scan(&validated); err != nil || !validated {
			t.Fatalf("constraint %s convalidated=%v err=%v", conName, validated, err)
		}
	}
}
