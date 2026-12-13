//go:build freebsd

package workspacechanges

import (
	"encoding/binary"
	"errors"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

func (d *verifiedDir) forEachEntry(buf []byte, fn func(name []byte, kind entryKind) bool) error {
	const (
		inoOff    = int(unsafe.Offsetof(unix.Dirent{}.Fileno))
		reclenOff = int(unsafe.Offsetof(unix.Dirent{}.Reclen))
		namlenOff = int(unsafe.Offsetof(unix.Dirent{}.Namlen))
		typeOff   = int(unsafe.Offsetof(unix.Dirent{}.Type))
		nameOff   = int(unsafe.Offsetof(unix.Dirent{}.Name))
	)
	for {
		n, err := unix.ReadDirent(d.fd, buf)
		runtime.KeepAlive(d.file)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return err
		}
		if n <= 0 {
			return nil
		}
		b := buf[:n]
		for len(b) >= nameOff {
			reclen := int(binary.NativeEndian.Uint16(b[reclenOff:]))
			if reclen < nameOff || reclen > len(b) {
				break
			}
			rec := b[:reclen]
			b = b[reclen:]

			if binary.NativeEndian.Uint64(rec[inoOff:]) == 0 {
				continue
			}
			namlen := int(binary.NativeEndian.Uint16(rec[namlenOff:]))
			if nameOff+namlen > reclen {
				namlen = reclen - nameOff
			}
			name := rec[nameOff : nameOff+namlen]
			if len(name) == 0 || isDotOrDotDot(name) {
				continue
			}
			kind := classifyDType(d, name, rec[typeOff])
			if kind == kindSkip {
				continue
			}
			if !fn(name, kind) {
				return nil
			}
		}
	}
}
