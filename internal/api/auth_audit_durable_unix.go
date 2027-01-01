//go:build !windows

package api

import (
	"fmt"
	"os"
)

func hardenAndVerifyDirPerms(dir string) error {
	if err := os.Chmod(dir, 0o700); err != nil { // #nosec G302 -- directory requires owner execute bit (0o100) for traversal; 0o700 is strictest owner-only dir mode
		return fmt.Errorf("auth audit outbox chmod dir: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("auth audit outbox lstat dir: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("auth audit outbox dir %q must not be a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("auth audit outbox dir %q is not a directory", dir)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("auth audit outbox dir %q has unsafe permissions %04o", dir, info.Mode().Perm())
	}
	return nil
}

func hardenAndVerifyFilePerms(path string) error {
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("auth audit outbox chmod file: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("auth audit outbox lstat file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("auth audit outbox file %q must not be a symlink", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("auth audit outbox file %q must be a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("auth audit outbox file %q has unsafe permissions %04o", path, info.Mode().Perm())
	}
	return nil
}
