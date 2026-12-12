//go:build windows

package agent_functions

import (
	"os"

	"github.com/August-H/pearl-cli/internal/workspacepath"
)

// Windows FileInfo from os.Root cannot always load file IDs, so identity is
// checked best effort; reparse points are still refused by Lstat checks.
func sameFile(a, b os.FileInfo) bool {
	return a.IsDir() == b.IsDir() && !workspacepath.IsLink(b)
}

// openRegularNoFollow refuses reparse points and non-regular files, then
// confirms the opened handle is a regular file with a single link.
func openRegularNoFollow(parent *os.Root, name string) (*os.File, error) {
	if name == "." {
		return nil, ErrNotRegularFile
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if workspacepath.IsLink(info) {
		return nil, &os.PathError{Op: "open", Path: name, Err: ErrLinkNotAllowed}
	}
	if !info.Mode().IsRegular() {
		return nil, &os.PathError{Op: "open", Path: name, Err: ErrNotRegularFile}
	}
	file, err := parent.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() {
		_ = file.Close()
		if err != nil {
			return nil, err
		}
		return nil, &os.PathError{Op: "open", Path: name, Err: ErrNotRegularFile}
	}
	if links, err := workspacepath.FileLinkCount(file); err != nil || links != 1 {
		_ = file.Close()
		if err != nil {
			return nil, err
		}
		return nil, &os.PathError{Op: "open", Path: name, Err: ErrHardLinkedFile}
	}
	return file, nil
}
