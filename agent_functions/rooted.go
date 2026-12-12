package agent_functions

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/August-H/pearl-cli/internal/workspacepath"
)

// The *In functions do all file access through an os.Root, which refuses at
// open time to follow any link out of the root. Names are relative to it.
// They additionally walk the path one component at a time, refusing protected
// names and links at every level, so a link swapped in inside the workspace
// cannot redirect the operation to another file (such as .git/config).

var ErrHardLinkedFile = errors.New("file has multiple hard links")

// ErrNotRegularFile reports that a path names a directory, device, FIFO, or
// other non-regular file.
var ErrNotRegularFile = errors.New("not a regular file")

// ErrLinkNotAllowed reports that a path component is a symbolic link or
// junction.
var ErrLinkNotAllowed = errors.New("links and junctions are not allowed")

// walkToParent opens each directory component of name in turn and returns the
// root for its parent directory and the final component. done closes every
// intermediate root and must always be called.
func walkToParent(root *os.Root, name string) (parent *os.Root, base string, done func(), err error) {
	done = func() {}
	clean := filepath.Clean(filepath.FromSlash(name))
	if clean == "." {
		return root, ".", done, nil
	}
	if !filepath.IsLocal(clean) {
		return nil, "", done, &os.PathError{Op: "open", Path: name, Err: errors.New("path escapes the root")}
	}
	parts := strings.Split(clean, string(filepath.Separator))
	for _, part := range parts {
		if workspacepath.Protected(part) {
			return nil, "", done, &os.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
		}
	}
	var opened []*os.Root
	done = func() {
		for i := len(opened) - 1; i >= 0; i-- {
			_ = opened[i].Close()
		}
	}
	cur := root
	for _, part := range parts[:len(parts)-1] {
		info, err := cur.Lstat(part)
		if err != nil {
			done()
			return nil, "", func() {}, err
		}
		if workspacepath.IsLink(info) {
			done()
			return nil, "", func() {}, &os.PathError{Op: "open", Path: name, Err: ErrLinkNotAllowed}
		}
		if !info.IsDir() {
			done()
			return nil, "", func() {}, &os.PathError{Op: "open", Path: name, Err: errors.New("not a directory")}
		}
		next, err := cur.OpenRoot(part)
		if err != nil {
			done()
			return nil, "", func() {}, err
		}
		opened = append(opened, next)
		// The directory may have been swapped for a link between Lstat and
		// OpenRoot; make sure we opened the directory we inspected.
		if after, err := next.Stat("."); err != nil || !sameFile(info, after) {
			done()
			return nil, "", func() {}, &os.PathError{Op: "open", Path: name, Err: ErrLinkNotAllowed}
		}
		cur = next
	}
	return cur, parts[len(parts)-1], done, nil
}

// ReadFileIn reads a regular file. Files with more than one hard link are
// refused, because the other link may be a file outside the root. FIFOs and
// devices are refused without blocking, and links are never followed.
func ReadFileIn(root *os.Root, name string, maxBytes int64) (string, error) {
	parent, base, done, err := walkToParent(root, name)
	defer done()
	if err != nil {
		return "", err
	}
	file, err := openRegularNoFollow(parent, base)
	if err != nil {
		return "", err
	}
	defer file.Close()
	return readOpenFile(file, maxBytes)
}

func readOpenFile(file fs.File, maxBytes int64) (string, error) {
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", ErrNotRegularFile
	}
	links := workspacepath.LinkCount(info)
	if opened, ok := file.(*os.File); ok {
		links, err = workspacepath.FileLinkCount(opened)
		if err != nil {
			return "", fmt.Errorf("check file hard links: %w", err)
		}
	}
	if links > 1 {
		return "", fmt.Errorf("%w (%d), so it may be a file from outside the workspace; Pearl won't read it", ErrHardLinkedFile, links)
	}
	if info.Size() > maxBytes {
		return "", fmt.Errorf("%w: file is %d bytes; maximum readable size is %d", ErrFileTooLarge, info.Size(), maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > maxBytes {
		return "", fmt.Errorf("%w: file exceeds the readable size limit", ErrFileTooLarge)
	}
	return string(data), nil
}

// ErrFileTooLarge reports that a file exceeds the caller's byte limit.
var ErrFileTooLarge = errors.New("file too large")

// CreateFileIn creates an empty file and reports whether it already existed.
func CreateFileIn(root *os.Root, name string) (bool, error) {
	parent, base, done, err := walkToParent(root, name)
	defer done()
	if err != nil {
		return false, err
	}
	file, err := parent.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, file.Close()
}

// WriteFileIn replaces an existing regular file. It writes a temporary file
// and renames it into place, so it never writes through a link.
func WriteFileIn(root *os.Root, name, content string) error {
	parent, base, done, err := walkToParent(root, name)
	defer done()
	if err != nil {
		return err
	}
	info, err := parent.Lstat(base)
	if err != nil {
		return err
	}
	if workspacepath.IsLink(info) {
		return &os.PathError{Op: "write", Path: name, Err: ErrLinkNotAllowed}
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", name)
	}
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	temporary := ".pearl-write-" + hex.EncodeToString(suffix)
	file, err := parent.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	defer parent.Remove(temporary)
	if _, err := file.WriteString(content); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return parent.Rename(temporary, base)
}
