//go:build windows

package chatgpt

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

func openNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	info, err := os.Lstat(path)
	if err == nil {
		isLink := info.Mode()&os.ModeSymlink != 0
		if data, ok := info.Sys().(*syscall.Win32FileAttributeData); ok && data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			isLink = true
		}
		if isLink {
			return nil, fmt.Errorf("refusing to open symlink %q", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return os.OpenFile(path, flag, perm)
}

func verifyCredentialFileMode(os.FileInfo) error { return nil }
