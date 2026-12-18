package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

type mfaElevationRow struct {
	elevated bool
	err      error
}

func (r mfaElevationRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) > 0 {
		if ptr, ok := dest[0].(*bool); ok {
			*ptr = r.elevated
		}
	}
	return nil
}

type mfaElevationScopedDB struct {
	lastUserID uuid.UUID
	lastSQL    string
	row        mfaElevationRow
}

func (f *mfaElevationScopedDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (f *mfaElevationScopedDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, nil
}

func (f *mfaElevationScopedDB) QueryRow(ctx context.Context, sql string, _ ...any) pgx.Row {
	if uid, ok := requestscope.UserIDFromContext(ctx); ok {
		f.lastUserID = uid
	}
	f.lastSQL = sql
	return f.row
}

func TestAuthIdentityRepo_IsFamilyMFAElevated(t *testing.T) {
	userID := uuid.New()
	familyID := uuid.New()

	t.Run("nil repo or nil scopedDB returns error", func(t *testing.T) {
		var nilRepo *AuthIdentityRepo
		if _, err := nilRepo.IsFamilyMFAElevated(context.Background(), userID, familyID); err == nil {
			t.Fatal("expected error for nil AuthIdentityRepo")
		}
		emptyRepo := &AuthIdentityRepo{}
		if _, err := emptyRepo.IsFamilyMFAElevated(context.Background(), userID, familyID); err == nil {
			t.Fatal("expected error for nil scopedDB")
		}
	})

	t.Run("sets user scope on scopedDB and returns elevated status", func(t *testing.T) {
		db := &mfaElevationScopedDB{row: mfaElevationRow{elevated: true}}
		repo := NewAuthIdentityRepo(db, nil)
		elevated, err := repo.IsFamilyMFAElevated(context.Background(), userID, familyID)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !elevated {
			t.Fatal("expected elevated=true")
		}
		if db.lastUserID != userID {
			t.Fatalf("expected scoped userID %s, got %s", userID, db.lastUserID)
		}
	})

	t.Run("returns false when not elevated", func(t *testing.T) {
		db := &mfaElevationScopedDB{row: mfaElevationRow{elevated: false}}
		repo := NewAuthIdentityRepo(db, nil)
		elevated, err := repo.IsFamilyMFAElevated(context.Background(), userID, familyID)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if elevated {
			t.Fatal("expected elevated=false")
		}
	})

	t.Run("propagates database errors", func(t *testing.T) {
		wantErr := errors.New("rls query failed")
		db := &mfaElevationScopedDB{row: mfaElevationRow{err: wantErr}}
		repo := NewAuthIdentityRepo(db, nil)
		elevated, err := repo.IsFamilyMFAElevated(context.Background(), userID, familyID)
		if !errors.Is(err, wantErr) {
			t.Fatalf("got err=%v, want %v", err, wantErr)
		}
		if elevated {
			t.Fatal("expected elevated=false on error")
		}
	})
}
