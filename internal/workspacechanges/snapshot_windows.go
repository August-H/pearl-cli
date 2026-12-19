//go:build windows

package workspacechanges

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"
	"unsafe"

	"github.com/August-H/pearl-cli/internal/workspacepath"
	"golang.org/x/sys/windows"
)

type fileBasicInfo struct {
	CreationTime   windows.Filetime
	LastAccessTime windows.Filetime
	LastWriteTime  windows.Filetime
	ChangeTime     windows.Filetime
	FileAttributes uint32
	_              uint32
}

func handleChangeTimeNano(handle windows.Handle) int64 {
	var basic fileBasicInfo
	if err := windows.GetFileInformationByHandleEx(
		handle,
		windows.FileBasicInfo,
		(*byte)(unsafe.Pointer(&basic)),
		uint32(unsafe.Sizeof(basic)),
	); err != nil {
		return 0
	}
	return basic.ChangeTime.Nanoseconds()
}

const isWindowsOS = true

func isWindowsUnsafeSegment(part string) bool {
	return strings.Contains(part, ":") || strings.TrimRight(part, ". ") != part
}

func isENOTDIR(err error) bool {
	return errors.Is(err, syscall.ENOTDIR) || errors.Is(err, windows.ERROR_DIRECTORY)
}

type verifiedDir struct {
	root     *os.Root
	fullPath string
	ownsRoot bool
}

func openRootDir(root *os.Root, directory string) (verifiedDir, error) {
	canon, err := workspacepath.Canonical(directory)
	if err != nil {
		return verifiedDir{}, err
	}
	return verifiedDir{
		root:     root,
		fullPath: canon,
		ownsRoot: false,
	}, nil
}

func (d *verifiedDir) close() {
	if d.ownsRoot && d.root != nil {
		_ = d.root.Close()
		d.root = nil
	}
}

func (d *verifiedDir) forEachEntry(_ []byte, fn func(name []byte, kind entryKind) bool) error {
	f, err := d.root.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Type()&fs.ModeSymlink != 0 {
			continue
		}
		name := entry.Name()
		info, err := d.root.Lstat(name)
		if err != nil || workspacepath.IsLink(info) {
			continue
		}
		var kind entryKind
		switch {
		case info.IsDir():
			kind = kindDir
		case info.Mode().IsRegular():
			kind = kindRegular
		default:
			continue
		}
		if !fn([]byte(name), kind) {
			return nil
		}
	}
	return nil
}

func openChildDir(parent *verifiedDir, part string) (verifiedDir, error) {
	if isWindowsUnsafeSegment(part) {
		return verifiedDir{}, fs.ErrPermission
	}
	info, err := parent.root.Lstat(part)
	if err != nil {
		return verifiedDir{}, err
	}
	if workspacepath.IsLink(info) {
		return verifiedDir{}, errLinkNotAllowed
	}
	if !info.IsDir() {
		return verifiedDir{}, errNotDir
	}
	nextRoot, err := parent.root.OpenRoot(part)
	if err != nil {
		return verifiedDir{}, err
	}
	dirFile, err := nextRoot.Open(".")
	if err != nil {
		_ = nextRoot.Close()
		return verifiedDir{}, err
	}
	handle := windows.Handle(dirFile.Fd())
	fileType, err := windows.GetFileType(handle)
	if err != nil || fileType != windows.FILE_TYPE_DISK {
		_ = dirFile.Close()
		_ = nextRoot.Close()
		return verifiedDir{}, errLinkNotAllowed
	}
	var bhfi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &bhfi); err != nil ||
		bhfi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 ||
		bhfi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = dirFile.Close()
		_ = nextRoot.Close()
		return verifiedDir{}, errLinkNotAllowed
	}
	realPath, err := finalPathByHandle(handle)
	_ = dirFile.Close()
	if err != nil {
		_ = nextRoot.Close()
		return verifiedDir{}, err
	}
	realBase := filepath.Base(realPath)
	if workspacepath.Protected(realBase) || isWindowsUnsafeSegment(realBase) {
		_ = nextRoot.Close()
		return verifiedDir{}, fs.ErrPermission
	}
	if strings.Contains(part, "~") && !strings.EqualFold(realBase, part) {
		_ = nextRoot.Close()
		return verifiedDir{}, errLinkNotAllowed
	}
	return verifiedDir{
		root:     nextRoot,
		fullPath: realPath,
		ownsRoot: true,
	}, nil
}

// classifyWalkEntry is superseded by forEachEntry on Windows.

func readHandleLimited(f *os.File, expectedSize, maxBytes int64, scratch *[]byte) (int, error) {
	limit := maxBytes + 1
	buf := *scratch
	if int64(cap(buf)) < limit {
		need := max(expectedSize+1, int64(8<<10))
		if need > limit {
			need = limit
		}
		if int64(cap(buf)) < need {
			buf = make([]byte, need)
			*scratch = buf
		}
	}
	if int64(cap(buf)) > limit {
		buf = buf[:limit]
	} else {
		buf = buf[:cap(buf)]
	}
	total := 0
	for {
		if total == len(buf) {
			if int64(total) >= limit {
				return total, errFileTooLarge
			}
			newCap := min(int64(len(buf))*2, limit)
			grown := make([]byte, newCap)
			copy(grown, buf[:total])
			buf = grown
			*scratch = buf
		}
		n, err := f.Read(buf[total:])
		total += n
		if int64(total) > maxBytes {
			return total, errFileTooLarge
		}
		if err == io.EOF {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}

func finalPathByHandle(handle windows.Handle) (string, error) {
	var stackBuf [1024]uint16
	buf := stackBuf[:]
	for range 4 {
		n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if n == 0 {
			return "", syscall.EINVAL
		}
		if n < uint32(len(buf)) {
			resolved := windows.UTF16ToString(buf[:n])
			if strings.HasPrefix(resolved, `\\?\UNC\`) {
				return `\\` + strings.TrimPrefix(resolved, `\\?\UNC\`), nil
			}
			return strings.TrimPrefix(resolved, `\\?\`), nil
		}
		if n > 32768 {
			return "", syscall.ENAMETOOLONG
		}
		buf = make([]uint16, n+1)
	}
	return "", syscall.ENAMETOOLONG
}

func finalPathBase(handle windows.Handle) (string, error) {
	resolved, err := finalPathByHandle(handle)
	if err != nil {
		return "", err
	}
	return filepath.Base(resolved), nil
}

func canonicalPathBaseAllowed(dir *verifiedDir, base string) bool {
	realPath, err := workspacepath.Canonical(filepath.Join(dir.fullPath, base))
	if err != nil {
		return false
	}
	realBase := filepath.Base(realPath)
	if workspacepath.Protected(realBase) || isWindowsUnsafeSegment(realBase) {
		return false
	}
	if strings.Contains(base, "~") && !strings.EqualFold(realBase, base) {
		return false
	}
	return true
}

func inspectAndCaptureFile(
	dir *verifiedDir,
	base string,
	prev *File,
	prevCapturedAt int64,
	maxReadBytes int64,
	deferRead bool,
	scratch *[]byte,
	slab *stringSlab,
) fileResult {
	if isWindowsUnsafeSegment(base) {
		return fileResult{status: resultSkip}
	}
	info, err := dir.root.Lstat(base)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fileResult{status: resultSkip}
		}
		return fileResult{status: resultErr, err: err}
	}
	if workspacepath.IsLink(info) || !info.Mode().IsRegular() {
		return fileResult{status: resultSkip}
	}
	mode := uint32(info.Mode().Perm())
	size := info.Size()
	if size > maxFileBytes {
		if !canonicalPathBaseAllowed(dir, base) {
			return fileResult{status: resultSkip}
		}
		return fileResult{
			file:   File{Mode: mode, Size: size, Omitted: omitExceedsFileLimit},
			status: resultOK,
		}
	}

	// Open handle to verify FileLinkCount (Windows Lstat omits hard-link count),
	// disk file type, canonical name, and stat-cache identity.
	f, err := dir.root.OpenFile(base, os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fileResult{status: resultSkip}
		}
		if errors.Is(err, fs.ErrPermission) {
			if !canonicalPathBaseAllowed(dir, base) {
				return fileResult{status: resultSkip}
			}
			return fileResult{
				file:   File{Mode: mode, Size: size, Omitted: omitPermissionDenied},
				status: resultOK,
			}
		}
		return fileResult{status: resultErr, err: err}
	}
	defer f.Close()

	handle := windows.Handle(f.Fd())
	fileType, err := windows.GetFileType(handle)
	if err != nil || fileType != windows.FILE_TYPE_DISK {
		return fileResult{status: resultSkip}
	}
	if realBase, err := finalPathBase(handle); err != nil {
		return fileResult{status: resultSkip}
	} else if workspacepath.Protected(realBase) || isWindowsUnsafeSegment(realBase) || (strings.Contains(base, "~") && !strings.EqualFold(realBase, base)) {
		return fileResult{status: resultSkip}
	}

	var bhfi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &bhfi); err != nil {
		return fileResult{status: resultErr, err: err}
	}
	if bhfi.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		return fileResult{status: resultSkip}
	}
	if bhfi.NumberOfLinks == 0 {
		return fileResult{status: resultSkip}
	}
	if bhfi.NumberOfLinks > 1 {
		return fileResult{
			file:   File{Mode: mode, Size: size, Omitted: omitHardLinked},
			status: resultOK,
		}
	}

	hSize := (int64(bhfi.FileSizeHigh) << 32) | int64(bhfi.FileSizeLow)
	if hSize > maxFileBytes {
		return fileResult{
			file:   File{Mode: mode, Size: hSize, Omitted: omitExceedsFileLimit},
			status: resultOK,
		}
	}
	if deferRead {
		return fileResult{
			file:   File{Mode: mode, Size: hSize},
			status: resultDeferred,
		}
	}

	mtime := bhfi.LastWriteTime.Nanoseconds()
	ctime := handleChangeTimeNano(handle)
	ino := (uint64(bhfi.FileIndexHigh) << 32) | uint64(bhfi.FileIndexLow)
	dev := uint64(bhfi.VolumeSerialNumber)
	racyCutoff := prevCapturedAt - racyWindowNanos

	if prev != nil &&
		prevCapturedAt > 0 &&
		prev.Hash != "" &&
		prev.Omitted == "" &&
		prev.ModTimeUnixNano != 0 &&
		prev.ChangeTimeUnixNano != 0 &&
		hSize == prev.Size &&
		mode == prev.Mode &&
		mtime == prev.ModTimeUnixNano &&
		ctime != 0 && ctime == prev.ChangeTimeUnixNano &&
		ino != 0 && ino == prev.Inode &&
		dev == prev.Device &&
		mtime < racyCutoff &&
		ctime < racyCutoff {
		return fileResult{
			file:       *prev,
			status:     resultOK,
			contentLen: int(prev.Size),
		}
	}

	if hSize > maxReadBytes {
		return fileResult{
			file:   File{Mode: mode, Size: hSize, Omitted: omitSnapshotLimit},
			status: resultOK,
		}
	}

	n, err := readHandleLimited(f, hSize, maxReadBytes, scratch)
	if err != nil {
		if errors.Is(err, errFileTooLarge) {
			return fileResult{
				file:   File{Mode: mode, Size: hSize, Omitted: omitFileGrew},
				status: resultOK,
			}
		}
		if errors.Is(err, fs.ErrPermission) {
			return fileResult{
				file:   File{Mode: mode, Size: hSize, Omitted: omitPermissionDenied},
				status: resultOK,
			}
		}
		return fileResult{status: resultErr, err: err}
	}

	data := (*scratch)[:n]
	sum := sha256.Sum256(data)
	binary := bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data)
	actualSize := int64(n)
	if actualSize != hSize {
		mtime, ctime = 0, 0
	}
	out := File{
		Hash:               slab.allocHex(sum),
		Mode:               mode,
		Size:               actualSize,
		Binary:             binary,
		ModTimeUnixNano:    mtime,
		ChangeTimeUnixNano: ctime,
		Inode:              ino,
		Device:             dev,
	}
	if !binary {
		out.Text = slab.captureText(data, prev)
	}
	return fileResult{
		file:       out,
		status:     resultOK,
		contentLen: n,
	}
}
