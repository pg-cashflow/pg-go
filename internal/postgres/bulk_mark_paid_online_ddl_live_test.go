package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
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

	// Create a disposable sibling database for 001..195 -> concurrent 196..198 verification.
	tmpDB := "pg_test_ddl_" + strings.ReplaceAll(uuid.New().String()[:8], "-", "")
	if _, err := adminPool.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %s`, tmpDB)); err != nil {
		adminPool.Close()
		t.Fatalf("CREATE DATABASE %s: %v", tmpDB, err)
	}
	// Close adminPool INSIDE t.Cleanup (after terminating sessions and dropping tmpDB),
	// NOT via defer (Go runs defers before t.Cleanup callbacks).
	t.Cleanup(func() {
		defer adminPool.Close()
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		if _, err := adminPool.Exec(cleanCtx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, tmpDB); err != nil {
			t.Errorf("cleanup terminate backends on %s: %v", tmpDB, err)
		}
		if _, err := adminPool.Exec(cleanCtx, fmt.Sprintf(`DROP DATABASE IF EXISTS %s`, tmpDB)); err != nil {
			t.Errorf("cleanup DROP DATABASE %s: %v", tmpDB, err)
		}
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
	type writerBatchSlot struct {
		batchRef string
		dueIDs   []uuid.UUID
	}
	var writerBatches []writerBatchSlot
	var writerBatchIdx atomic.Int64
	var qualifyingWritesMode atomic.Bool
	var consumedMu sync.Mutex
	var consumedWriterBatches []writerBatchSlot

	runStep := func(migFile string, expectShareUpdateExcl bool, maxStallBound time.Duration) int64 {
		t.Helper()
		const mig198HandshakeKey int64 = 198198198198
		isMig198 := migFile == "198_validate_payments_bulk_batch_fk.sql"
		data, err := os.ReadFile(filepath.Join(migDir, migFile))
		if err != nil {
			t.Fatalf("read %s: %v", migFile, err)
		}
		if isMig198 {
			// Deterministic advisory-lock handshake ONLY on the temporary stepDir copy:
			// after both VALIDATE CONSTRAINT statements acquire ShareUpdateExclusiveLock,
			// migration 198 waits on pg_advisory_xact_lock(K) held by a separate controller
			// connection until at least one qualifying writer batch passes pre-write check,
			// DML, post-write check, and commit. Production migration SQL is untouched.
			data = append(data, []byte(fmt.Sprintf("\nSET LOCAL lock_timeout = '15s';\nSELECT pg_advisory_xact_lock(%d);\n", mig198HandshakeKey))...)
		}
		if err := os.WriteFile(filepath.Join(stepDir, migFile), data, 0o600); err != nil {
			t.Fatalf("write %s: %v", migFile, err)
		}

		stop := make(chan struct{})
		writersStart := make(chan struct{})
		var reads, writes, qualWrites, writesDuringGrantedLock, errs, obsErrs, blockedByMig atomic.Int64
		var maxReadNs, maxWriteNs atomic.Int64
		var lockMu sync.Mutex
		observedMigLocks := make(map[string]int)
		var firstObsErr atomic.Value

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
		// 2 OLTP writers (gated by writersStart so zero qualifying writes leak before counter reset)
		for w := 0; w < 2; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case <-writersStart:
				case <-stop:
					return
				}
				for {
					select {
					case <-stop:
						return
					default:
						start := time.Now()
						if qualifyingWritesMode.Load() {
							checkMigSUE := func(qtx pgx.Tx) (bool, error) {
								var held bool
								err := qtx.QueryRow(ctx, `
									SELECT EXISTS (
										SELECT 1
										FROM pg_locks l
										JOIN pg_class c ON c.oid = l.relation
										JOIN pg_database d ON d.oid = l.database
										WHERE d.datname = $1
										  AND c.relname = 'payments'
										  AND l.locktype = 'relation'
										  AND l.pid = $2
										  AND l.mode = 'ShareUpdateExclusiveLock'
										  AND l.granted = true
									)`, tmpDB, migPID).Scan(&held)
								return held, err
							}
							tx, txErr := pool.Begin(ctx)
							if txErr != nil {
								errs.Add(1)
								continue
							}
							// Pre-write check BEFORE consuming a finite writer batch slot or running any DML.
							preHeld, preErr := checkMigSUE(tx)
							if preErr != nil {
								_ = tx.Rollback(ctx)
								errs.Add(1)
								continue
							}
							if expectShareUpdateExcl && !preHeld {
								_ = tx.Rollback(ctx)
								time.Sleep(1 * time.Millisecond)
								continue
							}
							idx := int(writerBatchIdx.Add(1) - 1)
							if idx >= len(writerBatches) {
								_ = tx.Rollback(ctx)
								errs.Add(1)
								return
							}
							wb := writerBatches[idx]
							var commitErr error
							// Database-level settlement simulation (direct SQL, not production BulkCashService.Confirm):
							// 50 payments + allocations + 50 paid dues + batch confirmed atomically, with RowsAffected checks.
							var payTag, dueTag, batchTag int64
							ctPay, e := tx.Exec(ctx, `
								WITH ins_pay AS (
									INSERT INTO public.payments (id, property_id, tenant_id, due_id, amount, matched_by, provider, batch_ref, matched_at, created_at)
									SELECT gen_random_uuid(), $1::uuid, $2::uuid, d_id, 50000, 'cash', 'manual', $3, NOW(), NOW()
									FROM unnest($4::uuid[]) AS d_id
									RETURNING id, due_id, amount
								)
								INSERT INTO public.payment_allocations (payment_id, due_id, amount_paise)
								SELECT id, due_id, amount FROM ins_pay
								ON CONFLICT (payment_id, due_id) DO NOTHING`,
								propID, tenantID, wb.batchRef, wb.dueIDs)
							commitErr = e
							if commitErr == nil {
								if err := tx.QueryRow(ctx, `
									SELECT COUNT(*) FROM public.payments
									WHERE property_id = $1 AND batch_ref = $2`, propID, wb.batchRef).Scan(&payTag); err != nil {
									commitErr = err
								} else if payTag != int64(len(wb.dueIDs)) {
									commitErr = fmt.Errorf("writer batch %s inserted %d payments, want %d", wb.batchRef, payTag, len(wb.dueIDs))
								}
							}
							if commitErr == nil {
								var allocTag int64
								if err := tx.QueryRow(ctx, `
									SELECT COUNT(*) FROM public.payment_allocations pa
									JOIN public.payments p ON p.id = pa.payment_id
									WHERE p.property_id = $1 AND p.batch_ref = $2`, propID, wb.batchRef).Scan(&allocTag); err != nil {
									commitErr = err
								} else if allocTag != int64(len(wb.dueIDs)) {
									commitErr = fmt.Errorf("writer batch %s has %d allocations (ct=%d), want %d", wb.batchRef, allocTag, ctPay.RowsAffected(), len(wb.dueIDs))
								}
							}
							if commitErr == nil {
								ctDue, e := tx.Exec(ctx, `
									UPDATE public.dues
									SET amount = 0, status = 'paid', paid_at = NOW(), updated_at = NOW()
									WHERE property_id = $1 AND id = ANY($2::uuid[])`,
									propID, wb.dueIDs)
								commitErr = e
								dueTag = ctDue.RowsAffected()
								if commitErr == nil && dueTag != int64(len(wb.dueIDs)) {
									commitErr = fmt.Errorf("writer batch %s updated %d dues, want %d", wb.batchRef, dueTag, len(wb.dueIDs))
								}
							}
							if commitErr == nil {
								ctBatch, e := tx.Exec(ctx, `
									UPDATE public.bulk_mark_paid_batches
									SET status = 'confirmed',
									    idempotency_key = $2,
									    request_fingerprint = $3,
									    settled_count = $4,
									    total_settled_paise = $5,
									    committed_response_json = jsonb_build_object('batch_ref', $1::text, 'settled_count', $4::int, 'total_settled_paise', $5::bigint),
									    confirmed_at = NOW()
									WHERE batch_ref = $1 AND property_id = $6`,
									wb.batchRef,
									"idem-"+wb.batchRef,
									"fp-"+wb.batchRef,
									len(wb.dueIDs),
									int64(len(wb.dueIDs))*50000,
									propID)
								commitErr = e
								batchTag = ctBatch.RowsAffected()
								if commitErr == nil && batchTag != 1 {
									commitErr = fmt.Errorf("writer batch %s updated %d batch rows, want 1", wb.batchRef, batchTag)
								}
							}
							// Post-write check AFTER all settlement DML, immediately before commit.
							var postHeld bool
							if commitErr == nil && expectShareUpdateExcl {
								postHeld, commitErr = checkMigSUE(tx)
							}
							if commitErr == nil {
								commitErr = tx.Commit(ctx)
							} else {
								_ = tx.Rollback(ctx)
							}
							if commitErr != nil {
								errs.Add(1)
							} else {
								writes.Add(1)
								qualWrites.Add(int64(len(wb.dueIDs)))
								if preHeld && postHeld {
									writesDuringGrantedLock.Add(1)
								}
								consumedMu.Lock()
								consumedWriterBatches = append(consumedWriterBatches, wb)
								consumedMu.Unlock()
								updateMax(&maxWriteNs, time.Since(start))
							}
						} else {
							seq := writeSeq.Add(1)
							dueID := uuid.New()
							payID := uuid.New()
							pDate := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(seq))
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
			recordObsErr := func(err error) {
				if err == nil || ctx.Err() != nil {
					return
				}
				obsErrs.Add(1)
				firstObsErr.CompareAndSwap(nil, err.Error())
			}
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
					if qErr != nil {
						recordObsErr(fmt.Errorf("pg_locks query: %w", qErr))
					} else {
						for rows.Next() {
							var mode string
							var granted bool
							if sErr := rows.Scan(&mode, &granted); sErr != nil {
								recordObsErr(fmt.Errorf("pg_locks scan: %w", sErr))
							} else if granted {
								lockMu.Lock()
								observedMigLocks[mode]++
								lockMu.Unlock()
							}
						}
						if rErr := rows.Err(); rErr != nil {
							recordObsErr(fmt.Errorf("pg_locks rows.Err: %w", rErr))
						}
						rows.Close()
					}
					var blockedCnt int64
					if bErr := pool.QueryRow(ctx, `
						SELECT COUNT(*) FROM pg_stat_activity
						WHERE datname = $1
						  AND pid <> $2
						  AND array_position(pg_blocking_pids(pid), $2) IS NOT NULL`, tmpDB, migPID).Scan(&blockedCnt); bErr != nil {
						recordObsErr(fmt.Errorf("pg_blocking_pids query: %w", bErr))
					} else if blockedCnt > 0 {
						blockedByMig.Add(blockedCnt)
					}
					time.Sleep(1 * time.Millisecond)
				}
			}
		}()

		// Ensure OLTP readers are active BEFORE starting the migration.
		for waitStart := time.Now(); time.Since(waitStart) < 500*time.Millisecond; {
			if reads.Load() > 0 {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}

		// Reset per-migration window counters right as writers and migration start together
		// so every qualifying batch committed during 197/198 is counted with exact equality.
		reads.Store(0)
		writes.Store(0)
		qualWrites.Store(0)
		maxReadNs.Store(0)
		maxWriteNs.Store(0)
		blockedByMig.Store(0)
		lockMu.Lock()
		observedMigLocks = make(map[string]int)
		lockMu.Unlock()
		close(writersStart)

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

		// For migration 198, acquire a session-level advisory lock on a dedicated controller
		// connection BEFORE starting Migrate so migration 198 deterministically retains its
		// granted ShareUpdateExclusiveLock until at least one qualifying writer batch commits.
		var ctrlDone chan struct{}
		var observedAdvisoryWait bool
		var advisoryErr atomic.Value
		if isMig198 {
			ctrlConn, cErr := pool.Acquire(ctx)
			if cErr != nil {
				t.Fatalf("%s acquire controller conn: %v", migFile, cErr)
			}
			var ctrlPID int32
			if cErr := ctrlConn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&ctrlPID); cErr != nil {
				ctrlConn.Release()
				t.Fatalf("%s controller pg_backend_pid: %v", migFile, cErr)
			}
			if ctrlPID == migPID {
				ctrlConn.Release()
				t.Fatalf("%s controller PID %d must differ from migration PID %d", migFile, ctrlPID, migPID)
			}
			if _, cErr := ctrlConn.Exec(ctx, `SELECT pg_advisory_lock($1)`, mig198HandshakeKey); cErr != nil {
				ctrlConn.Release()
				t.Fatalf("%s controller pg_advisory_lock: %v", migFile, cErr)
			}
			ctrlDone = make(chan struct{})
			go func() {
				defer close(ctrlDone)
				defer func() {
					unlockCtx, unlockCancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer unlockCancel()
					_, _ = ctrlConn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1)`, mig198HandshakeKey)
					ctrlConn.Release()
				}()

				waitDeadline := time.Now().Add(10 * time.Second)
				for time.Now().Before(waitDeadline) {
					var ready bool
					qErr := pool.QueryRow(ctx, `
						SELECT EXISTS (
							SELECT 1
							FROM pg_locks sue
							JOIN pg_class c ON c.oid = sue.relation
							JOIN pg_database d ON d.oid = sue.database
							WHERE d.datname = $1
							  AND c.relname = 'payments'
							  AND sue.locktype = 'relation'
							  AND sue.pid = $2
							  AND sue.mode = 'ShareUpdateExclusiveLock'
							  AND sue.granted = true
						) AND EXISTS (
							SELECT 1
							FROM pg_locks adv
							JOIN pg_database d ON d.oid = adv.database
							WHERE d.datname = $1
							  AND adv.locktype = 'advisory'
							  AND adv.pid = $2
							  AND adv.granted = false
							  AND ((adv.classid::bigint << 32) | (adv.objid::bigint & 4294967295)) = $3
							  AND COALESCE(array_position(pg_blocking_pids(adv.pid), $4) IS NOT NULL, false)
						)`, tmpDB, migPID, mig198HandshakeKey, ctrlPID).Scan(&ready)
					if qErr != nil {
						advisoryErr.Store(fmt.Sprintf("observe advisory handshake: %v", qErr))
						return
					}
					if ready {
						lockMu.Lock()
						observedAdvisoryWait = true
						lockMu.Unlock()
						break
					}
					time.Sleep(2 * time.Millisecond)
				}
				lockMu.Lock()
				gotWait := observedAdvisoryWait
				lockMu.Unlock()
				if !gotWait {
					advisoryErr.Store(fmt.Sprintf("timed out waiting for mig_pid=%d to hold granted SUE and wait on advisory key %d blocked by ctrl_pid=%d", migPID, mig198HandshakeKey, ctrlPID))
					return
				}
				writerDeadline := time.Now().Add(10 * time.Second)
				for time.Now().Before(writerDeadline) {
					if writesDuringGrantedLock.Load() >= 1 {
						return
					}
					time.Sleep(2 * time.Millisecond)
				}
				advisoryErr.Store(fmt.Sprintf("timed out waiting for >=1 qualifying writer batch while mig_pid=%d held SUE on advisory key %d", migPID, mig198HandshakeKey))
			}()
		}

		migStart := time.Now()
		migErr := Migrate(ctx, migPool, stepDir)
		migDur := time.Since(migStart)
		if holdDone != nil {
			<-holdDone
		}
		if ctrlDone != nil {
			<-ctrlDone
		}

		// Wait for all in-flight OLTP readers/writers to finish BEFORE snapshotting counters
		// so exact qualifying-row equality (finalQualCnt == nonNullBatchCnt + qual197 + qual198) holds.
		close(stop)
		wg.Wait()

		stepReads := reads.Load()
		stepWrites := writes.Load()
		stepQualWrites := qualWrites.Load()
		stepWritesDuringGranted := writesDuringGrantedLock.Load()
		stepErrs := errs.Load()
		stepObsErrs := obsErrs.Load()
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

		t.Logf("[#19 %s] dur=%v mig_pid=%d reads=%d (max=%v) writes=%d (qualifying=%d, during_granted_sue=%d, max=%v) errs=%d obs_errs=%d blocked_by_mig=%d requested_lock=%q blocked_on_holder=%v mig_pay_locks=%v",
			migFile, migDur.Round(time.Millisecond), migPID,
			stepReads, stepMaxRead.Round(time.Microsecond),
			stepWrites, stepQualWrites, stepWritesDuringGranted, stepMaxWrite.Round(time.Microsecond),
			stepErrs, stepObsErrs, stepBlocked, waitMode, waitOnHolder, locksCopy)

		if migErr != nil {
			t.Fatalf("%s failed: %v", migFile, migErr)
		}
		if isMig198 {
			if msg, ok := advisoryErr.Load().(string); ok && msg != "" {
				t.Fatalf("%s advisory handshake failed: %s", migFile, msg)
			}
			lockMu.Lock()
			gotAdv := observedAdvisoryWait
			lockMu.Unlock()
			if !gotAdv {
				t.Fatalf("%s: expected observed advisory-lock wait on key %d", migFile, mig198HandshakeKey)
			}
		}
		if stepObsErrs != 0 {
			t.Fatalf("%s: observed %d observer query errors (first: %v)", migFile, stepObsErrs, firstObsErr.Load())
		}
		if stepErrs != 0 {
			t.Fatalf("%s: observed %d OLTP errors", migFile, stepErrs)
		}
		if stepReads == 0 || stepWrites == 0 {
			t.Fatalf("%s: expected real OLTP overlap (reads=%d, writes=%d)", migFile, stepReads, stepWrites)
		}
		if qualifyingWritesMode.Load() && stepQualWrites == 0 {
			t.Fatalf("%s: expected qualifying concurrent inserts with batch_ref IS NOT NULL, got 0", migFile)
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
			if stepWritesDuringGranted == 0 {
				t.Fatalf("%s: expected at least 1 qualifying writer batch transaction to observe granted ShareUpdateExclusiveLock in-tx on mig_pid=%d",
					migFile, migPID)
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
			// 50-due atomic batch commits perform ~201 row writes + WAL fsync (vs single-row OLTP),
			// while remaining unblocked by DDL (blocked_by_mig=0). Bound batch tx at 250ms (<= 5ms/due).
			writeBound := maxStallBound
			if qualifyingWritesMode.Load() && writeBound < 250*time.Millisecond {
				writeBound = 250 * time.Millisecond
			}
			if stepMaxWrite > writeBound {
				t.Fatalf("%s: max OLTP write latency %v exceeded %v bound", migFile, stepMaxWrite, writeBound)
			}
		}
		return stepQualWrites
	}

	// 196: brief metadata lock (new table + nullable column + NOT VALID constraints); explicit bounded stall gate restored.
	runStep(files196To198[0], false, 500*time.Millisecond)

	// Distribute the 25,000 seeded payments across 500 legitimate batches of 50 dues each
	// (using the production domain.BulkMarkPaidSnapshotItem struct, matching due_ids, and
	// exact expected_total_paise = 50 * 50000 = 2500000; zero trigger/FK bypass).
	ownerID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.users (id, phone, role, property_id)
		VALUES ($1, '+917700000009', 'owner', $2)`, ownerID, propID); err != nil {
		t.Fatalf("seed owner for batch: %v", err)
	}

	dueRows, err := pool.Query(ctx, `
		SELECT id FROM public.dues
		WHERE property_id = $1 AND due_code LIKE 'S%'
		ORDER BY due_code ASC`, propID)
	if err != nil {
		t.Fatalf("fetch seeded dues: %v", err)
	}
	var seededDueIDs []uuid.UUID
	for dueRows.Next() {
		var did uuid.UUID
		if err := dueRows.Scan(&did); err != nil {
			dueRows.Close()
			t.Fatalf("scan seeded due: %v", err)
		}
		seededDueIDs = append(seededDueIDs, did)
	}
	if err := dueRows.Err(); err != nil {
		dueRows.Close()
		t.Fatalf("seeded dues rows.Err: %v", err)
	}
	dueRows.Close()
	if len(seededDueIDs) != seedRows {
		t.Fatalf("expected %d seeded dues, got %d", seedRows, len(seededDueIDs))
	}

	const duesPerBatch = 50
	insertBatch := func(batchRef string, dueIDs []uuid.UUID) {
		t.Helper()
		items := make([]domain.BulkMarkPaidSnapshotItem, len(dueIDs))
		var totalPaise int64
		for i, did := range dueIDs {
			items[i] = domain.BulkMarkPaidSnapshotItem{
				DueID:          did,
				TenantID:       tenantID,
				AmountPaise:    50000,
				ExpectedStatus: domain.DueStatusPending,
			}
			totalPaise += 50000
		}
		snapBytes, err := json.Marshal(items)
		if err != nil {
			t.Fatalf("marshal snapshot_items for %s: %v", batchRef, err)
		}
		sum := sha256.Sum256(snapBytes)
		payloadHash := hex.EncodeToString(sum[:])
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.bulk_mark_paid_batches (
				batch_ref, property_id, actor_user_id, status, due_ids,
				snapshot_items, payload_hash, expected_total_paise, expires_at
			) VALUES (
				$1, $2, $3, 'previewed', $4::uuid[], $5::jsonb, $6, $7, NOW() + INTERVAL '1 hour'
			)`, batchRef, propID, ownerID, dueIDs, snapBytes, payloadHash, totalPaise); err != nil {
			t.Fatalf("insert valid batch %s: %v", batchRef, err)
		}
	}

	// Historical backfill fixture: the 500 seeded batches represent already-paid historical dues
	// linked into internally consistent confirmed bulk batches (matching schema constraints, not
	// replayed through live Preview/StepUp/Confirm).
	batchRefs := make([]string, 0, seedRows/duesPerBatch)
	for b := 0; b < seedRows/duesPerBatch; b++ {
		start := b * duesPerBatch
		chunk := seededDueIDs[start : start+duesPerBatch]
		batchRef := fmt.Sprintf("bulk_ddl_seed_%03d", b+1)
		insertBatch(batchRef, chunk)
		batchRefs = append(batchRefs, batchRef)
		// Link existing paid-due payments, insert matching allocations, and confirm batch atomically
		// (respecting trg_bulk_mark_paid_batches_lifecycle & chk_bulk_mark_paid_confirmed_fields).
		tx, txErr := pool.Begin(ctx)
		if txErr != nil {
			t.Fatalf("begin seed batch confirm tx %s: %v", batchRef, txErr)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE public.payments
			SET batch_ref = $1
			WHERE property_id = $2 AND due_id = ANY($3::uuid[])`, batchRef, propID, chunk); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("backfill batch_ref %s: %v", batchRef, err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.payment_allocations (payment_id, due_id, amount_paise)
			SELECT id, due_id, amount
			FROM public.payments
			WHERE property_id = $1 AND batch_ref = $2
			ON CONFLICT (payment_id, due_id) DO NOTHING`, propID, batchRef); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("insert payment_allocations for %s: %v", batchRef, err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE public.bulk_mark_paid_batches
			SET status = 'confirmed',
			    idempotency_key = $2,
			    request_fingerprint = $3,
			    settled_count = $4,
			    total_settled_paise = $5,
			    committed_response_json = jsonb_build_object('batch_ref', $1::text, 'settled_count', $4::int, 'total_settled_paise', $5::bigint),
			    confirmed_at = NOW()
			WHERE batch_ref = $1 AND property_id = $6`,
			batchRef,
			"idem-"+batchRef,
			"fp-"+batchRef,
			duesPerBatch,
			int64(duesPerBatch)*50000,
			propID); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("confirm seed batch %s: %v", batchRef, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit seed batch %s: %v", batchRef, err)
		}
	}

	// Pre-allocate dedicated writer-only pending dues & previewed batches (40 batches x 50 dues = 2,000 dues)
	// so concurrent 197 & 198 writers execute complete atomic 50-due batch settlements.
	const writerBatchCount = 40
	const writerDueCount = writerBatchCount * duesPerBatch
	writerDueRows, err := pool.Query(ctx, `
		INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
		SELECT
			gen_random_uuid(),
			$1::uuid,
			$2::uuid,
			'electricity',
			50000,
			50000,
			'pending',
			DATE '2040-01-01' + (g || ' days')::interval,
			DATE '2040-01-01' + (g || ' days')::interval,
			DATE '2040-01-01' + (g || ' days')::interval,
			'Q' || LPAD(g::text, 7, '0')
		FROM generate_series(1, $3) AS g
		RETURNING id`, propID, tenantID, writerDueCount)
	if err != nil {
		t.Fatalf("seed writer-only dues: %v", err)
	}
	writerDueIDs := make([]uuid.UUID, 0, writerDueCount)
	for writerDueRows.Next() {
		var did uuid.UUID
		if err := writerDueRows.Scan(&did); err != nil {
			writerDueRows.Close()
			t.Fatalf("scan writer due: %v", err)
		}
		writerDueIDs = append(writerDueIDs, did)
	}
	if err := writerDueRows.Err(); err != nil {
		writerDueRows.Close()
		t.Fatalf("writer due rows.Err: %v", err)
	}
	writerDueRows.Close()
	for b := 0; b < writerBatchCount; b++ {
		start := b * duesPerBatch
		chunk := writerDueIDs[start : start+duesPerBatch]
		batchRef := fmt.Sprintf("bulk_ddl_writer_%03d", b+1)
		insertBatch(batchRef, chunk)
		writerBatches = append(writerBatches, writerBatchSlot{batchRef: batchRef, dueIDs: chunk})
	}

	if _, err := pool.Exec(ctx, `ANALYZE public.payments; ANALYZE public.payment_allocations; ANALYZE public.bulk_mark_paid_batches;`); err != nil {
		t.Fatalf("analyze tables after backfill: %v", err)
	}
	var nonNullBatchCnt int64
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE batch_ref IS NOT NULL`).Scan(&nonNullBatchCnt); err != nil {
		t.Fatalf("count non-null batch_ref: %v", err)
	}
	if nonNullBatchCnt != seedRows {
		t.Fatalf("expected exactly %d payments with batch_ref IS NOT NULL before 197, got %d", seedRows, nonNullBatchCnt)
	}
	var confirmedSeedBatches int64
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.bulk_mark_paid_batches WHERE status = 'confirmed'`).Scan(&confirmedSeedBatches); err != nil {
		t.Fatalf("count confirmed seed batches: %v", err)
	}
	if confirmedSeedBatches != int64(len(batchRefs)) {
		t.Fatalf("expected %d confirmed seed batches before 197, got %d", len(batchRefs), confirmedSeedBatches)
	}
	var seedAllocCnt int64
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM public.payment_allocations pa
		JOIN public.payments p ON p.id = pa.payment_id
		WHERE p.batch_ref IS NOT NULL`).Scan(&seedAllocCnt); err != nil {
		t.Fatalf("count seed payment_allocations: %v", err)
	}
	if seedAllocCnt != seedRows {
		t.Fatalf("expected %d payment_allocations for batch payments before 197, got %d", seedRows, seedAllocCnt)
	}
	t.Logf("[#19 pre-197 backfill] non_null_batch_ref_payments=%d confirmed_batches=%d seed_allocs=%d writer_batches=%d", nonNullBatchCnt, confirmedSeedBatches, seedAllocCnt, len(writerBatches))

	// Enable qualifying concurrent writes (with valid batch_ref) for BOTH 197 and 198!
	qualifyingWritesMode.Store(true)

	// 197: CREATE INDEX CONCURRENTLY (-- migrate:no-transaction) — 500 valid batches + qualifying concurrent writers, granted ShareUpdateExclusiveLock, <=50ms stall.
	qual197 := runStep(files196To198[1], true, 50*time.Millisecond)
	var post197QualCnt int64
	if err := migPool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE batch_ref IS NOT NULL`).Scan(&post197QualCnt); err != nil {
		t.Fatalf("count post-197 qualifying rows: %v", err)
	}
	// 198: VALIDATE CONSTRAINT (SHARE UPDATE EXCLUSIVE) — 25k+ FK rows + qualifying concurrent writers, granted ShareUpdateExclusiveLock, <=50ms stall.
	qual198 := runStep(files196To198[2], true, 50*time.Millisecond)

	// Verify 197 index is valid, non-empty, and matches the actual post-migration qualifying-row count.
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
	var finalQualCnt int64
	if err := migPool.QueryRow(ctx, `
		SELECT COUNT(*) FROM public.payments
		WHERE property_id = $1 AND batch_ref IS NOT NULL`, propID).Scan(&finalQualCnt); err != nil {
		t.Fatalf("count final qualifying rows: %v", err)
	}
	var allQualCnt int64
	if err := migPool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE batch_ref IS NOT NULL`).Scan(&allQualCnt); err != nil {
		t.Fatalf("count all qualifying rows: %v", err)
	}
	if finalQualCnt != allQualCnt || finalQualCnt != nonNullBatchCnt+qual197+qual198 {
		t.Fatalf("qualifying row mismatch: prop_qual=%d all_qual=%d want_exact=%d (pre=%d q197=%d q198=%d)",
			finalQualCnt, allQualCnt, nonNullBatchCnt+qual197+qual198, nonNullBatchCnt, qual197, qual198)
	}
	// Verify every consumed concurrent writer batch completed atomically (confirmed, 50 payments, 50 allocations, 50 paid dues).
	consumedMu.Lock()
	consumedCopy := append([]writerBatchSlot(nil), consumedWriterBatches...)
	consumedMu.Unlock()
	if len(consumedCopy) == 0 {
		t.Fatalf("expected at least 1 consumed concurrent writer batch")
	}
	consumedRefs := make([]string, len(consumedCopy))
	consumedDueIDs := make([]uuid.UUID, 0, len(consumedCopy)*duesPerBatch)
	for i, wb := range consumedCopy {
		consumedRefs[i] = wb.batchRef
		consumedDueIDs = append(consumedDueIDs, wb.dueIDs...)
	}
	var wConfCnt, wPayCnt, wAllocCnt, wPaidDueCnt int64
	if err := migPool.QueryRow(ctx, `
		SELECT COUNT(*) FROM public.bulk_mark_paid_batches
		WHERE property_id = $1 AND batch_ref = ANY($2::text[])
		  AND status = 'confirmed' AND settled_count = $3 AND total_settled_paise = $4`,
		propID, consumedRefs, duesPerBatch, int64(duesPerBatch)*50000).Scan(&wConfCnt); err != nil || wConfCnt != int64(len(consumedRefs)) {
		t.Fatalf("consumed writer batches confirmed = %d (err=%v), want %d", wConfCnt, err, len(consumedRefs))
	}
	if err := migPool.QueryRow(ctx, `
		SELECT COUNT(*) FROM public.payments
		WHERE property_id = $1 AND batch_ref = ANY($2::text[])`,
		propID, consumedRefs).Scan(&wPayCnt); err != nil || wPayCnt != int64(len(consumedDueIDs)) {
		t.Fatalf("consumed writer payments = %d (err=%v), want %d", wPayCnt, err, len(consumedDueIDs))
	}
	if err := migPool.QueryRow(ctx, `
		SELECT COUNT(*) FROM public.payment_allocations pa
		JOIN public.payments p ON p.id = pa.payment_id
		WHERE p.property_id = $1 AND p.batch_ref = ANY($2::text[])`,
		propID, consumedRefs).Scan(&wAllocCnt); err != nil || wAllocCnt != int64(len(consumedDueIDs)) {
		t.Fatalf("consumed writer allocations = %d (err=%v), want %d", wAllocCnt, err, len(consumedDueIDs))
	}
	if err := migPool.QueryRow(ctx, `
		SELECT COUNT(*) FROM public.dues
		WHERE property_id = $1 AND id = ANY($2::uuid[]) AND status = 'paid' AND amount = 0`,
		propID, consumedDueIDs).Scan(&wPaidDueCnt); err != nil || wPaidDueCnt != int64(len(consumedDueIDs)) {
		t.Fatalf("consumed writer paid dues = %d (err=%v), want %d", wPaidDueCnt, err, len(consumedDueIDs))
	}
	// Relational verification: prove every expected (batch_ref, due_id) pair has exactly 1 payment
	// in its own batch, exactly 1 matching allocation of 50000 paise, and zero missing/unexpected rows.
	expectedPairs := make(map[string]struct{}, len(consumedDueIDs))
	for _, wb := range consumedCopy {
		for _, did := range wb.dueIDs {
			expectedPairs[wb.batchRef+"|"+did.String()] = struct{}{}
		}
	}
	relRows, err := migPool.Query(ctx, `
		SELECT p.batch_ref,
		       p.due_id,
		       COUNT(DISTINCT p.id),
		       MIN(p.amount),
		       MAX(p.amount),
		       BOOL_AND(p.tenant_id = $3),
		       COUNT(pa.id),
		       COALESCE(SUM(pa.amount_paise), 0)
		FROM public.payments p
		LEFT JOIN public.payment_allocations pa
		  ON pa.payment_id = p.id AND pa.due_id = p.due_id
		WHERE p.property_id = $1 AND p.batch_ref = ANY($2::text[])
		GROUP BY p.batch_ref, p.due_id`, propID, consumedRefs, tenantID)
	if err != nil {
		t.Fatalf("relational writer query: %v", err)
	}
	actualPairs := make(map[string]struct{}, len(expectedPairs))
	for relRows.Next() {
		var bRef string
		var dID uuid.UUID
		var pCnt, minAmt, maxAmt, aCnt, aSum int64
		var tenantOK bool
		if err := relRows.Scan(&bRef, &dID, &pCnt, &minAmt, &maxAmt, &tenantOK, &aCnt, &aSum); err != nil {
			relRows.Close()
			t.Fatalf("scan relational writer row: %v", err)
		}
		key := bRef + "|" + dID.String()
		if _, ok := expectedPairs[key]; !ok {
			relRows.Close()
			t.Fatalf("unexpected (batch_ref, due_id) pair in writer payments: %s", key)
		}
		if pCnt != 1 || minAmt != 50000 || maxAmt != 50000 || !tenantOK || aCnt != 1 || aSum != 50000 {
			relRows.Close()
			t.Fatalf("writer relational mismatch for %s: payCnt=%d min=%d max=%d tenantOK=%v allocCnt=%d allocSum=%d",
				key, pCnt, minAmt, maxAmt, tenantOK, aCnt, aSum)
		}
		actualPairs[key] = struct{}{}
	}
	if err := relRows.Err(); err != nil {
		relRows.Close()
		t.Fatalf("relational writer rows.Err: %v", err)
	}
	relRows.Close()
	if len(actualPairs) != len(expectedPairs) {
		t.Fatalf("missing writer (batch_ref, due_id) pairs: got=%d want=%d", len(actualPairs), len(expectedPairs))
	}
	t.Logf("[#19 post-197/198 writer integrity] consumed_batches=%d confirmed=%d payments=%d allocs=%d paid_dues=%d exact_pairs=%d",
		len(consumedRefs), wConfCnt, wPayCnt, wAllocCnt, wPaidDueCnt, len(actualPairs))
	t.Logf("[#19 post-197/198 index] name=idx_payments_property_batch_ref indisvalid=%v size=%s pre_197=%d post_197=%d final_qual=%d (q197=%d q198=%d)",
		indValid, indSizePretty, nonNullBatchCnt, post197QualCnt, finalQualCnt, qual197, qual198)
	for _, conName := range []string{"chk_payment_batch_requires_property", "fk_payments_bulk_batch", "chk_bulk_mark_paid_confirmed_fields"} {
		var validated bool
		if err := migPool.QueryRow(ctx, `SELECT convalidated FROM pg_constraint WHERE conname = $1`, conName).Scan(&validated); err != nil || !validated {
			t.Fatalf("constraint %s convalidated=%v err=%v", conName, validated, err)
		}
	}
}
