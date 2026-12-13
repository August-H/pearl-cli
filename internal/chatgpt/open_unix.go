//go:build !windows

package chatgpt

import (
	"fmt"
	"os"
	"syscall"
)

func openNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag|syscall.O_NOFOLLOW, perm)
}

func verifyCredentialFileMode(info os.FileInfo) error {
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("ChatGPT credentials file has insecure permissions %04o; expected 0600", perm)
	}
	return nil
}

func replaceFile(src, dst string) error {
	return os.Rename(src, dst)
}
