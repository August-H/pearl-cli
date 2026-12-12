//go:build darwin

package workspacepath

import (
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

func Canonical(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	fd, err := unix.Open(resolved, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_SYMLINK, 0)
	if err != nil {
		fd, err = unix.Open(resolved, unix.O_EVTONLY|unix.O_SYMLINK, 0)
		if err != nil {
			return resolved, nil
		}
	}
	defer unix.Close(fd)
	var buf [4096]byte
	_, _, errno := unix.Syscall(unix.SYS_FCNTL, uintptr(fd), uintptr(unix.F_GETPATH), uintptr(unsafe.Pointer(&buf[0])))
	if errno == 0 {
		if realPath := unix.ByteSliceToString(buf[:]); realPath != "" {
			return filepath.Clean(realPath), nil
		}
	}
	return resolved, nil
}
