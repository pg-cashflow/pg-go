package invite

import (
	"context"
	"errors"
	"testing"
)

func TestResolver_ResolveInvalidCases(t *testing.T) {
	r := NewResolver(nil)

	for _, code := range []string{"", "   ", "ABC123"} {
		_, err := r.Resolve(context.Background(), code)
		if !errors.Is(err, ErrInvalidInvite) {
			t.Fatalf("code %q: expected ErrInvalidInvite, got %v", code, err)
		}
	}

	if got := normalizeInviteCode("  ab-12 "); got != "AB-12" {
		t.Fatalf("normalizeInviteCode: got %q, want %q", got, "AB-12")
	}
}
