package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type recordingDBTX struct {
	execCalls     int
	queryCalls    int
	queryRowCalls int
}

func (d *recordingDBTX) Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	d.execCalls++
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func (d *recordingDBTX) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	d.queryCalls++
	return nil, nil
}

func (d *recordingDBTX) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	d.queryRowCalls++
	return errRow{err: pgx.ErrNoRows}
}

type errRow struct{ err error }

func (r errRow) Scan(dest ...any) error { return r.err }

func TestAttendanceRepo_AcceptsScopedDBAndUsesDBTX(t *testing.T) {
	// Compile-time check that *ScopedDB satisfies DBTX for NewAttendanceRepo wiring in bootstrap.go.
	var _ DBTX = (*ScopedDB)(nil)
	var _ *AttendanceRepo = NewAttendanceRepo((*ScopedDB)(nil))

	db := &recordingDBTX{}
	repo := NewAttendanceRepo(db)

	if err := repo.UpdateStaffStatus(context.Background(), uuid.New(), uuid.New(), "inactive", nil); err != nil {
		t.Fatalf("UpdateStaffStatus unexpected error: %v", err)
	}
	if db.execCalls != 1 {
		t.Fatalf("expected UpdateStaffStatus to delegate Exec through DBTX, got %d calls", db.execCalls)
	}

	_, err := repo.GetLeavePolicy(context.Background(), uuid.New())
	if err != ErrLeavePolicyNotFound {
		t.Fatalf("expected ErrLeavePolicyNotFound, got %v", err)
	}
	if db.queryRowCalls != 1 {
		t.Fatalf("expected GetLeavePolicy to delegate QueryRow through DBTX, got %d calls", db.queryRowCalls)
	}
}
