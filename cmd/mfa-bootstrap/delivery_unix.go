//go:build !windows

package main

import (
	"errors"
	"fmt"
	"math"
	"os"
	"syscall"
)

func verifyTrustedParentDir(_ string, info os.FileInfo) error {
	perm := info.Mode().Perm()
	// Reject world-writable directories without sticky bit (e.g. non-sticky 0777).
	if perm&0o002 != 0 && info.Mode()&os.ModeSticky == 0 {
		return errors.New("output parent directory is world-writable without sticky bit")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		euid := os.Geteuid()
		if euid < 0 || int64(euid) > math.MaxUint32 {
			return errors.New("effective uid out of uint32 range")
		}
		uid := uint32(euid) // #nosec G115 -- bounded to [0, math.MaxUint32] above
		if st.Uid != uid && st.Uid != 0 && perm&0o020 != 0 {
			return errors.New("output parent directory is group-writable by a non-owner")
		}
	}
	return nil
}

func applyAndVerifyOwnerOnlyPerms(f *os.File, _ string) error {
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("chmod 0600 failed: %w", err)
	}
	st, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat output file failed: %w", err)
	}
	if st.Mode().Perm() != 0o600 {
		return fmt.Errorf("expected 0600 permissions, got %o", st.Mode().Perm())
	}
	return nil
}

func preflightInteractiveTTY() error {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("interactive mode requires a controlling terminal (/dev/tty): %w", err)
	}
	defer tty.Close()
	info, err := tty.Stat()
	if err != nil {
		return fmt.Errorf("stat /dev/tty failed: %w", err)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return errors.New("/dev/tty is not a character device")
	}
	return nil
}

func deliverInteractiveTTY(plainToken string) error {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open /dev/tty: %w", err)
	}
	defer tty.Close()
	info, err := tty.Stat()
	if err != nil {
		return fmt.Errorf("stat /dev/tty: %w", err)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return errors.New("/dev/tty is not a character device")
	}
	if _, err := fmt.Fprintf(tty, "\nSingle-use MFA bootstrap token (expires in 15m):\n%s\n", plainToken); err != nil {
		return fmt.Errorf("write to /dev/tty: %w", err)
	}
	return nil
}
