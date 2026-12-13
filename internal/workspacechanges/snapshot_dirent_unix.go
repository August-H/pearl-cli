//go:build darwin || linux || freebsd

package workspacechanges

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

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
