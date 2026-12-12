//go:build !windows

package pearlpaths

import (
	"fmt"
	"os"
	"syscall"
)

func isReparseOrSymlink(info os.FileInfo) bool {
	return info.Mode()&os.ModeSymlink != 0
}

func verifyOwner(info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	uid := os.Getuid()
	if uid < 0 || uint32(uid) != stat.Uid {
		return fmt.Errorf("pearl config directory is owned by uid %d, expected uid %d", stat.Uid, uid)
	}
	return nil
}

// RestrictPath is a no-op on non-Windows platforms where POSIX permissions apply.
func RestrictPath(string) error { return nil }
