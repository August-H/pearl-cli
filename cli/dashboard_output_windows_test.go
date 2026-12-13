package cli

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestDashboardOutputEnablesAndRestoresConsoleMode(t *testing.T) {
	output, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no attached Windows console: %v", err)
	}
	defer output.Close()
	handle := windows.Handle(output.Fd())
	readMode := func() uint32 {
		t.Helper()
		var mode uint32
		if err := windows.GetConsoleMode(handle, &mode); err != nil {
			t.Fatal(err)
		}
		return mode
	}
	original := readMode()
	initial := original &^ windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING
	if err := windows.SetConsoleMode(handle, initial); err != nil {
		t.Fatal(err)
	}
	defer windows.SetConsoleMode(handle, original)

	restore, err := enableDashboardOutput(output)
	if err != nil {
		t.Fatal(err)
	}
	required := initial | windows.ENABLE_PROCESSED_OUTPUT | windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING
	if mode := readMode(); mode&required != required {
		t.Errorf("console mode %#x missing required flags %#x", mode, required)
	}
	restore()
	if mode := readMode(); mode != initial {
		t.Errorf("restored console mode %#x, want %#x", mode, initial)
	}
}
