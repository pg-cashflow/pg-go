package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type m2FakeDB struct {
	execSQL      string
	queryRowSQLs []string
	execTag      pgconn.CommandTag
	execErr      error
	updateErr    error
	updateVal    int64
	existsErr    error
	existsVal    int
}

func (db *m2FakeDB) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	db.execSQL = sql
	return db.execTag, db.execErr
}

func (db *m2FakeDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, nil
}

func (db *m2FakeDB) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	db.queryRowSQLs = append(db.queryRowSQLs, sql)
	norm := normalizeSQL(sql)
	if strings.HasPrefix(norm, "select 1 from tenants") {
		return pgUnitRow{scanFn: func(dest ...any) error {
			if db.existsErr != nil {
				return db.existsErr
			}
			*(dest[0].(*int)) = db.existsVal
			return nil
		}}
	}
	return pgUnitRow{scanFn: func(dest ...any) error {
		if db.updateErr != nil {
			return db.updateErr
		}
		*(dest[0].(*int64)) = db.updateVal
		return nil
	}}
}

func TestM2_AddCreditContract(t *testing.T) {
	ctx := context.Background()
	tid := uuid.New()

	t.Run("sufficient credit succeeds without GREATEST", func(t *testing.T) {
		db := &m2FakeDB{execTag: pgconn.NewCommandTag("UPDATE 1")}
		repo := &TenantRepo{db: db}
		if err := repo.AddCredit(ctx, tid, -200); err != nil {
			t.Fatalf("AddCredit: %v", err)
		}
		norm := normalizeSQL(db.execSQL)
		if strings.Contains(norm, "greatest(") {
			t.Fatalf("AddCredit must not use GREATEST clamping: %s", db.execSQL)
		}
		if !strings.Contains(norm, "credit_balance_paise + $2 >= 0") {
			t.Fatalf("AddCredit must enforce credit_balance_paise + $2 >= 0 in WHERE: %s", db.execSQL)
		}
	})

	t.Run("insufficient credit returns ErrInsufficientCredit", func(t *testing.T) {
		db := &m2FakeDB{execTag: pgconn.NewCommandTag("UPDATE 0"), existsVal: 1}
		repo := &TenantRepo{db: db}
		err := repo.AddCredit(ctx, tid, -500)
		if !errors.Is(err, domain.ErrInsufficientCredit) {
			t.Fatalf("got %v, want ErrInsufficientCredit", err)
		}
	})

	t.Run("missing tenant returns ErrTenantNotFound", func(t *testing.T) {
		db := &m2FakeDB{execTag: pgconn.NewCommandTag("UPDATE 0"), existsErr: pgx.ErrNoRows}
		repo := &TenantRepo{db: db}
		err := repo.AddCredit(ctx, tid, -500)
		if !errors.Is(err, domain.ErrTenantNotFound) {
			t.Fatalf("got %v, want ErrTenantNotFound", err)
		}
	})

	t.Run("unexpected DB error is wrapped and preserved", func(t *testing.T) {
		boom := errors.New("connection reset")
		db := &m2FakeDB{execErr: boom}
		repo := &TenantRepo{db: db}
		err := repo.AddCredit(ctx, tid, 100)
		if !errors.Is(err, boom) {
			t.Fatalf("got %v, want wrapped %v", err, boom)
		}
	})

	t.Run("unexpected DB error in existence check is wrapped and preserved", func(t *testing.T) {
		boom := errors.New("select timeout")
		db := &m2FakeDB{execTag: pgconn.NewCommandTag("UPDATE 0"), existsErr: boom}
		repo := &TenantRepo{db: db}
		err := repo.AddCredit(ctx, tid, -500)
		if !errors.Is(err, boom) {
			t.Fatalf("got %v, want wrapped %v", err, boom)
		}
	})
}

func TestM2_DeductCreditContract(t *testing.T) {
	ctx := context.Background()
	tid := uuid.New()

	t.Run("sufficient and exact-balance deduction succeeds without GREATEST", func(t *testing.T) {
		db := &m2FakeDB{updateVal: 0}
		repo := &TenantRepo{db: db}
		rem, err := repo.DeductCredit(ctx, tid, 500)
		if err != nil {
			t.Fatalf("DeductCredit: %v", err)
		}
		if rem != 0 {
			t.Fatalf("got remaining=%d, want 0", rem)
		}
		if len(db.queryRowSQLs) == 0 {
			t.Fatal("expected UPDATE query")
		}
		norm := normalizeSQL(db.queryRowSQLs[0])
		if strings.Contains(norm, "greatest(") {
			t.Fatalf("DeductCredit must not use GREATEST clamping: %s", db.queryRowSQLs[0])
		}
		if !strings.Contains(norm, "and $2 > 0") || !strings.Contains(norm, "credit_balance_paise >= $2") {
			t.Fatalf("DeductCredit must enforce $2 > 0 and credit_balance_paise >= $2 in WHERE: %s", db.queryRowSQLs[0])
		}
	})

	t.Run("zero deduction returns ErrInvalidAmount without hitting DB", func(t *testing.T) {
		db := &m2FakeDB{}
		repo := &TenantRepo{db: db}
		if _, err := repo.DeductCredit(ctx, tid, 0); !errors.Is(err, domain.ErrInvalidAmount) {
			t.Fatalf("got %v, want ErrInvalidAmount", err)
		}
		if len(db.queryRowSQLs) != 0 {
			t.Fatalf("expected no DB call for zero deduction, got %d", len(db.queryRowSQLs))
		}
	})

	t.Run("negative deduction returns ErrInvalidAmount without hitting DB", func(t *testing.T) {
		db := &m2FakeDB{}
		repo := &TenantRepo{db: db}
		if _, err := repo.DeductCredit(ctx, tid, -100); !errors.Is(err, domain.ErrInvalidAmount) {
			t.Fatalf("got %v, want ErrInvalidAmount", err)
		}
		if len(db.queryRowSQLs) != 0 {
			t.Fatalf("expected no DB call for negative deduction, got %d", len(db.queryRowSQLs))
		}
	})

	t.Run("insufficient credit returns ErrInsufficientCredit", func(t *testing.T) {
		db := &m2FakeDB{updateErr: pgx.ErrNoRows, existsVal: 1}
		repo := &TenantRepo{db: db}
		if _, err := repo.DeductCredit(ctx, tid, 500); !errors.Is(err, domain.ErrInsufficientCredit) {
			t.Fatalf("got %v, want ErrInsufficientCredit", err)
		}
	})

	t.Run("missing tenant returns ErrTenantNotFound", func(t *testing.T) {
		db := &m2FakeDB{updateErr: pgx.ErrNoRows, existsErr: pgx.ErrNoRows}
		repo := &TenantRepo{db: db}
		if _, err := repo.DeductCredit(ctx, tid, 500); !errors.Is(err, domain.ErrTenantNotFound) {
			t.Fatalf("got %v, want ErrTenantNotFound", err)
		}
	})

	t.Run("unexpected DB error is wrapped and preserved", func(t *testing.T) {
		boom := errors.New("deadlock detected")
		db := &m2FakeDB{updateErr: boom}
		repo := &TenantRepo{db: db}
		if _, err := repo.DeductCredit(ctx, tid, 100); !errors.Is(err, boom) {
			t.Fatalf("got %v, want wrapped %v", err, boom)
		}
	})
}
