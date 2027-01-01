//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strings"
)

func verifyTrustedParentDir(_ string, info os.FileInfo) error {
	if info.Mode()&os.ModeIrregular != 0 {
		return errors.New("output parent directory has irregular file mode")
	}
	return nil
}

func verifyWindowsACLOutput(out, principal string) error {
	aclText := strings.ToLower(out)
	for _, forbidden := range []string{
		"everyone",
		"builtin\\users",
		"nt authority\\authenticated users",
		"*s-1-1-0",
		"*s-1-5-32-545",
		"*s-1-5-11",
		"s-1-1-0",
		"s-1-5-32-545",
		"s-1-5-11",
	} {
		if strings.Contains(aclText, forbidden) {
			return fmt.Errorf("unexpected broad ACL entry %q on output file", forbidden)
		}
	}
	want := strings.ToLower(strings.TrimSpace(principal))
	ownerFound := false
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		lowerLine := strings.ToLower(trimmed)
		colonIdx := strings.LastIndex(lowerLine, ":(")
		if colonIdx <= 0 {
			continue
		}
		// On the first line icacls prefixes the entry with the file path separated by whitespace.
		acePrincipal := strings.TrimSpace(lowerLine[:colonIdx])
		if acePrincipal == want || strings.HasSuffix(acePrincipal, " "+want) {
			ownerFound = true
			break
		}
	}
	if !ownerFound {
		return errors.New("owner principal missing from verified Windows ACL")
	}
	return nil
}

func applyAndVerifyOwnerOnlyPerms(_ *os.File, path string) error {
	curUser, err := user.Current()
	if err != nil || strings.TrimSpace(curUser.Username) == "" {
		return fmt.Errorf("resolve current windows user for ACL: %w", err)
	}
	principal := curUser.Username
	cmd := exec.Command("icacls", path, "/inheritance:r", "/grant:r", principal+":(R,W)") // #nosec G204 -- Windows icacls ACL hardening with OS-resolved current username
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("apply owner-only Windows ACL failed (%v): %s", err, strings.TrimSpace(string(out)))
	}
	verifyCmd := exec.Command("icacls", path) // #nosec G204 -- Windows icacls ACL verification on owned output file
	out, err := verifyCmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("verify Windows ACL failed: %w", err)
	}
	return verifyWindowsACLOutput(string(out), principal)
}

func preflightInteractiveTTY() error {
	con, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("interactive mode requires a real Windows console (CONOUT$): %w", err)
	}
	defer con.Close()
	info, err := con.Stat()
	if err != nil {
		return fmt.Errorf("stat CONOUT$ failed: %w", err)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return errors.New("CONOUT$ is not a console character device")
	}
	return nil
}

func deliverInteractiveTTY(plainToken string) error {
	con, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open CONOUT$: %w", err)
	}
	defer con.Close()
	info, err := con.Stat()
	if err != nil {
		return fmt.Errorf("stat CONOUT$: %w", err)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return errors.New("CONOUT$ is not a console character device")
	}
	if _, err := fmt.Fprintf(con, "\nSingle-use MFA bootstrap token (expires in 15m):\n%s\n", plainToken); err != nil {
		return fmt.Errorf("write to CONOUT$: %w", err)
	}
	return nil
}
