//go:build darwin

package cli

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func preloadTerminalInput(terminal *os.File, value string) error {
	if err := validatePreloadInput(value); err != nil {
		return err
	}
	if terminal == nil {
		return fmt.Errorf("terminal input is unavailable")
	}
	fd := int(terminal.Fd())
	for _, ch := range []byte(value) {
		if err := unix.IoctlSetPointerInt(fd, unix.TIOCSTI, int(ch)); err != nil {
			return fmt.Errorf("write to the terminal prompt: %w", err)
		}
	}
	return nil
}
