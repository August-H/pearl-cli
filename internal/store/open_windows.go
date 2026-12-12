//go:build windows

package store

import (
	"fmt"
	"os"
)

func prepareDatabaseDirectory(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("inspect database directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("database directory %q must not be a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("database parent path %q is not a directory", dir)
	}
	return nil
}

func precreateDatabaseFile(path string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open database file: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return fmt.Errorf("stat database file: %w", err)
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return fmt.Errorf("database file %q must be a regular file", path)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return fmt.Errorf("secure database file: %w", err)
	}
	return file.Close()
}
