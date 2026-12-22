package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestPostCommitQueue_F09_LifecycleAndPanicSafety(t *testing.T) {
	t.Run("executes queued callbacks once in FIFO order", func(t *testing.T) {
		q := &PostCommitQueue{}
		var order []int
		q.Add(func() { order = append(order, 1) })
		q.Add(func() { order = append(order, 2) })
		q.Add(nil)

		q.Run()
		q.Run() // duplicate Run must be a no-op
		q.Add(func() { order = append(order, 3) })

		if len(order) != 2 || order[0] != 1 || order[1] != 2 {
			t.Fatalf("expected [1 2] executed once, got %v", order)
		}
	})

	t.Run("panic in one callback does not prevent subsequent callbacks", func(t *testing.T) {
		q := &PostCommitQueue{}
		secondRan := false
		q.Add(func() { panic("boom") })
		q.Add(func() { secondRan = true })

		q.Run()
		if !secondRan {
			t.Fatal("expected second callback to run after panic in first")
		}
	})
}

func TestWithinTx_F09_NestedCallbackDeferral(t *testing.T) {
	ctx := context.Background()

	t.Run("nested WithinTx defers callback to outer ContextWithTx queue and does not execute early", func(t *testing.T) {
		outerTx := &atomicTestTx{
			queryRowFn: func(string, ...any) pgx.Row {
				return fakeStringRow{val: DBRoleApp}
			},
		}
		q := &PostCommitQueue{}
		wrappedOuter := &postCommitTx{Tx: outerTx, queue: q}
		outerCtx := ContextWithTxRole(ContextWithTx(ctx, wrappedOuter), DBRoleApp)

		called := false
		err := WithinTx(outerCtx, nil, func(tx pgx.Tx) error {
			if tx != wrappedOuter {
				t.Fatal("expected nested WithinTx to reuse outer tx")
			}
			if !AddPostCommit(outerCtx, tx, func() { called = true }) {
				t.Fatal("expected AddPostCommit to attach to outer PostCommitQueue")
			}
			return nil
		})
		if err != nil {
			t.Fatalf("nested WithinTx error: %v", err)
		}
		if called {
			t.Fatal("F-09 violation: callback executed when nested WithinTx returned before outer commit")
		}

		// Simulate outer commit succeeding
		q.Run()
		if !called {
			t.Fatal("expected callback to run once outer queue runs after commit")
		}
	})

	t.Run("nested WithinTx failure leaves callback unexecuted", func(t *testing.T) {
		outerTx := &atomicTestTx{
			queryRowFn: func(string, ...any) pgx.Row {
				return fakeStringRow{val: DBRoleApp}
			},
		}
		q := &PostCommitQueue{}
		wrappedOuter := &postCommitTx{Tx: outerTx, queue: q}
		outerCtx := ContextWithTxRole(ContextWithTx(ctx, wrappedOuter), DBRoleApp)

		called := false
		wantErr := errors.New("inner failure")
		err := WithinTx(outerCtx, nil, func(tx pgx.Tx) error {
			AddPostCommit(outerCtx, tx, func() { called = true })
			return wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("want %v, got %v", wantErr, err)
		}
		if called {
			t.Fatal("callback must not execute on nested failure")
		}
	})

	t.Run("external raw pgx.Tx returns false from AddPostCommit so repo returns callback to caller", func(t *testing.T) {
		rawTx := &atomicTestTx{}
		if AddPostCommit(ctx, rawTx, func() {}) {
			t.Fatal("expected AddPostCommit to return false for raw external tx without PostCommitQueue")
		}
		repo := NewUserRepo(rawTx)
		called := false
		onCommit, err := repo.LinkUserIdentityAtomic(ctx, uuid.New(), "proj", "uid", "firebase", "link", func(context.Context, pgx.Tx) (func(), error) {
			return func() { called = true }, nil
		})
		if err != nil {
			t.Fatalf("LinkUserIdentityAtomic error: %v", err)
		}
		if called {
			t.Fatal("F-09 violation: onCommit executed before external tx committed")
		}
		if onCommit == nil {
			t.Fatal("expected non-nil onCommit returned to external tx owner")
		}
		onCommit()
		if !called {
			t.Fatal("expected onCommit to execute when invoked by external tx owner")
		}
	})
}
