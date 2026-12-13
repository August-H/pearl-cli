package cli

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

func enableDashboardOutput(output *os.File) (func(), error) {
	handle := windows.Handle(output.Fd())
	var original uint32
	if err := windows.GetConsoleMode(handle, &original); err != nil {
		return nil, fmt.Errorf("read console output mode: %w", err)
	}
	mode := original | windows.ENABLE_PROCESSED_OUTPUT | windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING
	if err := windows.SetConsoleMode(handle, mode|windows.DISABLE_NEWLINE_AUTO_RETURN); err != nil {
		if err := windows.SetConsoleMode(handle, mode); err != nil {
			return nil, fmt.Errorf("enable ANSI output (try Windows Terminal): %w", err)
		}
	}
	return func() { _ = windows.SetConsoleMode(handle, original) }, nil
}
