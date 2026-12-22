//go:build windows

package main

import (
	"strings"
	"testing"
)

func TestVerifyWindowsACLOutput_AUTHA2(t *testing.T) {
	principal := `HOST\operator`

	cases := []struct {
		name    string
		output  string
		wantErr string
	}{
		{
			name:   "owner-only ACL passes",
			output: "secret.txt HOST\\operator:(R,W)\n",
		},
		{
			name:    "BUILTIN\\Users is rejected (fixes built-in typo)",
			output:  "secret.txt HOST\\operator:(R,W)\n           BUILTIN\\Users:(I)(RX)\n",
			wantErr: `unexpected broad ACL entry "builtin\\users"`,
		},
		{
			name:    "Everyone is rejected",
			output:  "secret.txt HOST\\operator:(R,W)\n           Everyone:(R)\n",
			wantErr: `unexpected broad ACL entry "everyone"`,
		},
		{
			name:    "Authenticated Users is rejected",
			output:  "secret.txt HOST\\operator:(R,W)\n           NT AUTHORITY\\Authenticated Users:(M)\n",
			wantErr: `unexpected broad ACL entry "nt authority\\authenticated users"`,
		},
		{
			name:    "well-known SID S-1-5-32-545 is rejected",
			output:  "secret.txt HOST\\operator:(R,W)\n           *S-1-5-32-545:(R)\n",
			wantErr: "unexpected broad ACL entry",
		},
		{
			name:    "missing owner principal is rejected",
			output:  "secret.txt HOST\\other:(R,W)\n",
			wantErr: "owner principal missing",
		},
		{
			name:    "prefix-matching longer principal is rejected",
			output:  "secret.txt HOST\\operator2:(R,W)\n",
			wantErr: "owner principal missing",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyWindowsACLOutput(tc.output, principal)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected nil error, got: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}
