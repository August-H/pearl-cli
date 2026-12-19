//go:build !darwin && !linux && !windows

package cli

import (
	"fmt"
	"os"
)

func preloadTerminalInput(_ *os.File, value string) error {
	if err := validatePreloadInput(value); err != nil {
		return err
	}
	return fmt.Errorf("preloading the terminal prompt is not supported on this platform")
}
