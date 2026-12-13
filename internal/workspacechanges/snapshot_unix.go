//go:build !windows

package workspacechanges

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"runtime"
	"syscall"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/unix"
)

func statTimesNano(st *unix.Stat_t) (mtime, ctime int64) {
	return st.Mtim.Nano(), st.Ctim.Nano()
}

func isDotOrDotDot(name []byte) bool {
	return (len(name) == 1 && name[0] == '.') || (len(name) == 2 && name[0] == '.' && name[1] == '.')
}

func classifyDType(dir *verifiedDir, name []byte, dType uint8) entryKind {
	switch dType {
	case unix.DT_REG:
		return kindRegular
	case unix.DT_DIR:
		return kindDir
	case unix.DT_UNKNOWN:
		var st unix.Stat_t
		nameStr := unsafe.String(unsafe.SliceData(name), len(name))
		err := fstatatNoFollow(dir.fd, nameStr, &st)
		runtime.KeepAlive(dir.file)
		if err != nil {
			return kindSkip
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFREG:
			return kindRegular
		case unix.S_IFDIR:
			return kindDir
		default:
			return kindSkip
		}
	default:
		// DT_LNK, DT_FIFO, DT_SOCK, DT_BLK, DT_CHR, DT_WHT
		return kindSkip
	}
}

const isWindowsOS = false

func isWindowsUnsafeSegment(string) bool { return false }

func isENOTDIR(err error) bool {
	return errors.Is(err, syscall.ENOTDIR) || errors.Is(err, unix.ENOTDIR)
}

type verifiedDir struct {
	root     *os.Root
	file     *os.File
	fd       int
	ownsRoot bool
}

func openRootDir(root *os.Root, _ string) (verifiedDir, error) {
	dirFile, err := root.Open(".")
	if err != nil {
		return verifiedDir{}, err
	}
	return verifiedDir{
		root:     root,
		file:     dirFile,
		fd:       int(dirFile.Fd()),
		ownsRoot: false,
	}, nil
}

func (d *verifiedDir) close() {
	if d.file != nil {
		_ = d.file.Close()
		d.file = nil
		d.fd = -1
	}
	if d.ownsRoot && d.root != nil {
		_ = d.root.Close()
		d.root = nil
	}
}

// readDir is superseded by forEachEntry on Unix.

func fstatatNoFollow(dirfd int, name string, st *unix.Stat_t) error {
	for {
		err := unix.Fstatat(dirfd, name, st, unix.AT_SYMLINK_NOFOLLOW)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func fstatFD(fd int, st *unix.Stat_t) error {
	for {
		err := unix.Fstat(fd, st)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func openatNoFollow(dirfd int, name string) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

// openChildDir opens a single child directory component under parent,
// verifying via Lstat + OpenRoot + Fstat(Dev, Ino) that it is a real directory
// and was not swapped for a symlink between Lstat and OpenRoot.
func openChildDir(parent *verifiedDir, part string) (verifiedDir, error) {
	var lstat unix.Stat_t
	err := fstatatNoFollow(parent.fd, part, &lstat)
	runtime.KeepAlive(parent.file)
	if err != nil {
		return verifiedDir{}, err
	}
	modeType := lstat.Mode & unix.S_IFMT
	if modeType == unix.S_IFLNK {
		return verifiedDir{}, errLinkNotAllowed
	}
	if modeType != unix.S_IFDIR {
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
	var fstat unix.Stat_t
	err = fstatFD(int(dirFile.Fd()), &fstat)
	runtime.KeepAlive(dirFile)
	if err != nil || fstat.Dev != lstat.Dev || fstat.Ino != lstat.Ino || (fstat.Mode&unix.S_IFMT) != unix.S_IFDIR {
		_ = dirFile.Close()
		_ = nextRoot.Close()
		return verifiedDir{}, errLinkNotAllowed
	}
	return verifiedDir{
		root:     nextRoot,
		file:     dirFile,
		fd:       int(dirFile.Fd()),
		ownsRoot: true,
	}, nil
}

// classifyWalkEntry is superseded by classifyDType + forEachEntry on Unix.

func readFDLimited(fd int, expectedSize, maxBytes int64, scratch *[]byte) (int, error) {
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
	clearedNonblock := false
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
		n, err := unix.Read(fd, buf[total:])
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if (errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK)) && !clearedNonblock {
				clearedNonblock = true
				_ = unix.SetNonblock(fd, false)
				continue
			}
			return total, err
		}
		if n == 0 {
			return total, nil
		}
		total += n
		if int64(total) > maxBytes {
			return total, errFileTooLarge
		}
	}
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
	// Stat-cache fast path when previous metadata is available and eligible.
	if prev != nil && prevCapturedAt > 0 && prev.Hash != "" && prev.Omitted == "" && prev.ModTimeUnixNano != 0 && prev.ChangeTimeUnixNano != 0 && prev.Inode != 0 {
		var st unix.Stat_t
		err := fstatatNoFollow(dir.fd, base, &st)
		runtime.KeepAlive(dir.file)
		if err != nil {
			if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
				return fileResult{status: resultSkip}
			}
			return fileResult{status: resultErr, err: &os.PathError{Op: "lstat", Path: base, Err: err}}
		}
		if (st.Mode & unix.S_IFMT) != unix.S_IFREG {
			return fileResult{status: resultSkip}
		}
		mode := uint32(st.Mode) & 0o777
		size := int64(st.Size)
		nlink := uint64(st.Nlink)
		if nlink > 1 {
			return fileResult{
				file:   File{Mode: mode, Size: size, Omitted: omitHardLinked},
				status: resultOK,
			}
		}
		if size > maxFileBytes {
			return fileResult{
				file:   File{Mode: mode, Size: size, Omitted: omitExceedsFileLimit},
				status: resultOK,
			}
		}
		mtime, ctime := statTimesNano(&st)
		racyCutoff := prevCapturedAt - racyWindowNanos
		if nlink == 1 &&
			size == prev.Size &&
			mode == prev.Mode &&
			mtime == prev.ModTimeUnixNano &&
			ctime == prev.ChangeTimeUnixNano &&
			uint64(st.Ino) == prev.Inode &&
			uint64(st.Dev) == prev.Device &&
			mtime < racyCutoff &&
			ctime < racyCutoff {
			return fileResult{
				file:       *prev,
				status:     resultOK,
				contentLen: int(prev.Size),
			}
		}
		if deferRead {
			return fileResult{
				file:   File{Mode: mode, Size: size},
				status: resultDeferred,
			}
		}
	} else if deferRead {
		var st unix.Stat_t
		err := fstatatNoFollow(dir.fd, base, &st)
		runtime.KeepAlive(dir.file)
		if err != nil {
			if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
				return fileResult{status: resultSkip}
			}
			return fileResult{status: resultErr, err: &os.PathError{Op: "lstat", Path: base, Err: err}}
		}
		if (st.Mode & unix.S_IFMT) != unix.S_IFREG {
			return fileResult{status: resultSkip}
		}
		mode := uint32(st.Mode) & 0o777
		size := int64(st.Size)
		if uint64(st.Nlink) > 1 {
			return fileResult{
				file:   File{Mode: mode, Size: size, Omitted: omitHardLinked},
				status: resultOK,
			}
		}
		if size > maxFileBytes {
			return fileResult{
				file:   File{Mode: mode, Size: size, Omitted: omitExceedsFileLimit},
				status: resultOK,
			}
		}
		return fileResult{
			file:   File{Mode: mode, Size: size},
			status: resultDeferred,
		}
	}

	// Direct non-blocking, no-follow openat + fstat + read + close.
	fd, err := openatNoFollow(dir.fd, base)
	runtime.KeepAlive(dir.file)
	if err != nil {
		if errors.Is(err, unix.ENOENT) ||
			errors.Is(err, unix.ENOTDIR) ||
			errors.Is(err, unix.ELOOP) ||
			errors.Is(err, unix.EMLINK) ||
			errors.Is(err, unix.EISDIR) ||
			errors.Is(err, unix.ENXIO) ||
			errors.Is(err, unix.EOPNOTSUPP) {
			return fileResult{status: resultSkip}
		}
		if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
			var st unix.Stat_t
			lerr := fstatatNoFollow(dir.fd, base, &st)
			runtime.KeepAlive(dir.file)
			if lerr != nil {
				if errors.Is(lerr, unix.ENOENT) || errors.Is(lerr, unix.ENOTDIR) {
					return fileResult{status: resultSkip}
				}
				return fileResult{status: resultErr, err: &os.PathError{Op: "lstat", Path: base, Err: lerr}}
			}
			if (st.Mode & unix.S_IFMT) != unix.S_IFREG {
				return fileResult{status: resultSkip}
			}
			mode := uint32(st.Mode) & 0o777
			size := int64(st.Size)
			switch {
			case uint64(st.Nlink) > 1:
				return fileResult{file: File{Mode: mode, Size: size, Omitted: omitHardLinked}, status: resultOK}
			case size > maxFileBytes:
				return fileResult{file: File{Mode: mode, Size: size, Omitted: omitExceedsFileLimit}, status: resultOK}
			default:
				return fileResult{file: File{Mode: mode, Size: size, Omitted: omitPermissionDenied}, status: resultOK}
			}
		}
		return fileResult{status: resultErr, err: &os.PathError{Op: "open", Path: base, Err: err}}
	}

	var st unix.Stat_t
	if err := fstatFD(fd, &st); err != nil {
		_ = unix.Close(fd)
		return fileResult{status: resultErr, err: &os.PathError{Op: "fstat", Path: base, Err: err}}
	}
	if (st.Mode & unix.S_IFMT) != unix.S_IFREG {
		_ = unix.Close(fd)
		return fileResult{status: resultSkip}
	}
	mode := uint32(st.Mode) & 0o777
	size := int64(st.Size)
	nlink := uint64(st.Nlink)
	if nlink == 0 {
		_ = unix.Close(fd)
		return fileResult{status: resultSkip}
	}
	if nlink > 1 {
		_ = unix.Close(fd)
		return fileResult{
			file:   File{Mode: mode, Size: size, Omitted: omitHardLinked},
			status: resultOK,
		}
	}
	if size > maxFileBytes {
		_ = unix.Close(fd)
		return fileResult{
			file:   File{Mode: mode, Size: size, Omitted: omitExceedsFileLimit},
			status: resultOK,
		}
	}
	if size > maxReadBytes {
		_ = unix.Close(fd)
		return fileResult{
			file:   File{Mode: mode, Size: size, Omitted: omitSnapshotLimit},
			status: resultOK,
		}
	}

	n, err := readFDLimited(fd, size, maxReadBytes, scratch)
	_ = unix.Close(fd)
	if err != nil {
		if errors.Is(err, errFileTooLarge) {
			return fileResult{
				file:   File{Mode: mode, Size: size, Omitted: omitFileGrew},
				status: resultOK,
			}
		}
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
			return fileResult{
				file:   File{Mode: mode, Size: size, Omitted: omitPermissionDenied},
				status: resultOK,
			}
		}
		return fileResult{status: resultErr, err: &os.PathError{Op: "read", Path: base, Err: err}}
	}

	data := (*scratch)[:n]
	sum := sha256.Sum256(data)
	binary := bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data)
	mtime, ctime := statTimesNano(&st)
	actualSize := int64(n)
	if actualSize != size {
		// File size changed concurrently between fstat and read; do not populate
		// stat-cache timestamps so the next capture re-reads to be safe.
		mtime, ctime = 0, 0
	}
	f := File{
		Hash:               slab.allocHex(sum),
		Mode:               mode,
		Size:               actualSize,
		Binary:             binary,
		ModTimeUnixNano:    mtime,
		ChangeTimeUnixNano: ctime,
		Inode:              uint64(st.Ino),
		Device:             uint64(st.Dev),
	}
	if !binary {
		f.Text = slab.allocString(data)
	}
	return fileResult{
		file:       f,
		status:     resultOK,
		contentLen: n,
	}
}
