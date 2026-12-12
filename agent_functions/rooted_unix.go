//go:build !windows

package agent_functions

import (
	"errors"
	"os"

	"github.com/August-H/pearl-cli/internal/workspacepath"
	"golang.org/x/sys/unix"
)

func sameFile(a, b os.FileInfo) bool { return os.SameFile(a, b) }

// openRegularNoFollow opens name in parent with O_NOFOLLOW and O_NONBLOCK so
// a symlink is never followed and a FIFO cannot block the caller, then
// confirms it is a regular file with a single link.
func openRegularNoFollow(parent *os.Root, name string) (*os.File, error) {
	if name == "." {
		return nil, ErrNotRegularFile
	}
	dir, err := parent.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	var fd int
	for {
		fd, err = unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EMLINK) {
			return nil, &os.PathError{Op: "open", Path: name, Err: ErrLinkNotAllowed}
		}
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if workspacepath.IsLink(info) {
		_ = file.Close()
		return nil, &os.PathError{Op: "open", Path: name, Err: ErrLinkNotAllowed}
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, &os.PathError{Op: "open", Path: name, Err: ErrNotRegularFile}
	}
	if links, err := workspacepath.FileLinkCount(file); err != nil || links != 1 {
		_ = file.Close()
		if err != nil {
			return nil, err
		}
		return nil, &os.PathError{Op: "open", Path: name, Err: ErrHardLinkedFile}
	}
	_ = unix.SetNonblock(fd, false)
	return file, nil
}
