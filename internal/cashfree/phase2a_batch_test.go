package cashfree

import (
	"strings"
	"testing"
)

func TestPhase2A_F_P2_23_SanitizeProviderErrorBodies(t *testing.T) {
	if got := parseProviderErrorCode([]byte(`{"code":"INVALID_REQ<script>alert(1)</script>"}`)); strings.Contains(got, "<") || strings.Contains(got, ">") {
		t.Fatalf("expected sanitized provider code without HTML chars, got %q", got)
	}
	if got := parseProviderErrorCode([]byte(`{"code":"` + strings.Repeat("A", 120) + `"}`)); len(got) > 64 {
		t.Fatalf("expected provider code capped at 64 chars, got len=%d", len(got))
	}
	if code := parseProviderErrorCode([]byte(`{"code":"GATEWAY_DOWN","message":"secret_pii_account_9876543210"}`)); code != "GATEWAY_DOWN" {
		t.Fatalf("expected GATEWAY_DOWN, got %q", code)
	}
}
