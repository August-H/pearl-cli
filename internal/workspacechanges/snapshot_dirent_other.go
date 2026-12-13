//go:build !windows && !darwin && !linux && !freebsd

package workspacechanges

import "io/fs"

func (d *verifiedDir) forEachEntry(_ []byte, fn func(name []byte, kind entryKind) bool) error {
	entries, err := d.file.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		typ := entry.Type()
		var kind entryKind
		switch {
		case typ == 0:
			kind = kindRegular
		case typ == fs.ModeDir:
			kind = kindDir
		default:
			continue
		}
		if !fn([]byte(entry.Name()), kind) {
			return nil
		}
	}
	return nil
}
