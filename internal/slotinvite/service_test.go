package slotinvite

import (
	"context"
	"errors"
	"testing"
)

func TestService_CreateValidation(t *testing.T) {
	svc := NewService(nil, nil, nil)

	if _, err := svc.Create(context.Background(), CreateInput{RentPaise: 0, DueDay: 5}); err == nil {
		t.Fatal("expected error for zero rent")
	}
	if _, err := svc.Create(context.Background(), CreateInput{RentPaise: 500000, DueDay: 0}); err == nil {
		t.Fatal("expected error for due_day < 1")
	}
	if _, err := svc.Create(context.Background(), CreateInput{RentPaise: 500000, DueDay: 29}); err == nil {
		t.Fatal("expected error for due_day > 28")
	}
}

func TestMapCreateError(t *testing.T) {
	if MapCreateError(nil) != nil {
		t.Fatal("expected nil for nil error")
	}
	if !errors.Is(MapCreateError(ErrRoomFull), ErrRoomFull) {
		t.Fatal("expected ErrRoomFull")
	}
	if !errors.Is(MapCreateError(ErrRoomMasterMissing), ErrRoomMasterMissing) {
		t.Fatal("expected ErrRoomMasterMissing")
	}
	other := errors.New("other")
	if !errors.Is(MapCreateError(other), other) {
		t.Fatal("expected passthrough for unknown error")
	}
}
