package pearlpaths

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	configDirectoryEnvironment = "PEARL_CONFIG_DIR"
	socketPathEnvironment      = "PEARL_SOCKET"
)

type Paths struct {
	Directory string
	Database  string
	Socket    string
	Log       string
	Goal      string
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		if strings.EqualFold(a, b) {
			return true
		}
	} else if a == b {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA == nil && errB == nil {
		if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
			return strings.EqualFold(ra, rb)
		}
		return ra == rb
	}
	return false
}

func Resolve() (Paths, error) {
	rawDirectory := os.Getenv(configDirectoryEnvironment)
	if hasControlChar(rawDirectory) {
		return Paths{}, fmt.Errorf("%s contains invalid control characters", configDirectoryEnvironment)
	}
	rawSocket := os.Getenv(socketPathEnvironment)
	if hasControlChar(rawSocket) {
		return Paths{}, fmt.Errorf("%s contains invalid control characters", socketPathEnvironment)
	}

	directory := strings.TrimSpace(rawDirectory)
	if directory == "" {
		userConfigDirectory, err := os.UserConfigDir()
		if err != nil {
			return Paths{}, errors.New("could not determine the user config directory; set PEARL_CONFIG_DIR")
		}
		directory = filepath.Join(userConfigDirectory, "pearl")
	}

	directory, err := filepath.Abs(directory)
	if err != nil {
		return Paths{}, err
	}
	if filepath.Dir(directory) == directory {
		return Paths{}, fmt.Errorf("%s cannot be the filesystem root", configDirectoryEnvironment)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if absHome, err := filepath.Abs(home); err == nil && samePath(directory, absHome) {
			return Paths{}, fmt.Errorf("%s cannot be the home directory", configDirectoryEnvironment)
		}
	}

	socket := strings.TrimSpace(rawSocket)
	if socket == "" {
		socket = filepath.Join(directory, "pearl.sock")
	} else {
		socket, err = filepath.Abs(socket)
		if err != nil {
			return Paths{}, err
		}
	}

	return Paths{
		Directory: directory,
		Database:  filepath.Join(directory, "pearl.db"),
		Socket:    socket,
		Log:       filepath.Join(directory, "pearl.log"),
		Goal:      filepath.Join(directory, "goal.json"),
	}, nil
}

func Ensure(paths Paths) error {
	if paths.Directory == "" {
		return errors.New("pearl config directory is empty")
	}
	info, err := os.Lstat(paths.Directory)
	if err == nil {
		if isReparseOrSymlink(info) {
			return fmt.Errorf("pearl config directory %q must not be a symlink", paths.Directory)
		}
		if !info.IsDir() {
			return fmt.Errorf("pearl config directory %q is not a directory", paths.Directory)
		}
		if err := verifyOwner(info); err != nil {
			return err
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(paths.Directory, 0o700); err != nil {
			return err
		}
		info, err = os.Lstat(paths.Directory)
		if err != nil {
			return err
		}
		if isReparseOrSymlink(info) {
			return fmt.Errorf("pearl config directory %q must not be a symlink", paths.Directory)
		}
		if !info.IsDir() {
			return fmt.Errorf("pearl config directory %q is not a directory", paths.Directory)
		}
		if err := verifyOwner(info); err != nil {
			return err
		}
	} else {
		return err
	}

	if paths.Socket != "" {
		socketDir := filepath.Dir(paths.Socket)
		if filepath.Clean(socketDir) != filepath.Clean(paths.Directory) {
			sockInfo, err := os.Lstat(socketDir)
			if err == nil {
				if isReparseOrSymlink(sockInfo) {
					return fmt.Errorf("pearl socket directory %q must not be a symlink", socketDir)
				}
				if !sockInfo.IsDir() {
					return fmt.Errorf("pearl socket directory %q is not a directory", socketDir)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}

	if err := os.Chmod(paths.Directory, 0o700); err != nil {
		return err
	}
	return RestrictPath(paths.Directory)
}
