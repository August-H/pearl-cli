package cli

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestShellEscapeArgumentPOSIX(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"", "''"},
		{"plain", "'plain'"},
		{"release prep", "'release prep'"},
		{"a;id", "'a;id'"},
		{"$(reboot)", "'$(reboot)'"},
		{"x`id`y", "'x`id`y'"},
		{"it's", `'it'\''s'`},
		{`a"b`, `'a"b'`},
	}
	for _, test := range tests {
		if got := shellEscapeArgumentPOSIX(test.in); got != test.want {
			t.Fatalf("shellEscapeArgumentPOSIX(%q) = %q, want %q", test.in, got, test.want)
		}
	}
}

func TestShellEscapeArgumentWindows(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"", `""`},
		{"plain", `"plain"`},
		{"release prep", `"release prep"`},
		{"a&whoami", `"a&whoami"`},
		{`say "hi"`, "\"say `\"hi`\"\""},
		{"100%", `"100%"`},
		{"%PATH%", `"%PATH%"`},
		{"“hi”", "\"`“hi`”\""},
		{"$HOME", "\"`$HOME\""},
		{"x`id`y", "\"x``id``y\""},
	}
	for _, test := range tests {
		if got := shellEscapeArgumentWindows(test.in); got != test.want {
			t.Fatalf("shellEscapeArgumentWindows(%q) = %q, want %q", test.in, got, test.want)
		}
	}
}

func TestShellEscapeArgumentPOSIXRoundTripsDashboardParser(t *testing.T) {
	for _, value := range []string{
		"plain",
		"release prep",
		"a;id",
		"$(reboot)",
		"x`id`y",
		"it's",
		`mixed "quotes" and;seps`,
	} {
		line := "run " + shellEscapeArgumentPOSIX(value)
		args, err := parseDashboardCommand(line)
		if err != nil {
			t.Fatalf("parseDashboardCommand(%q): %v", line, err)
		}
		if len(args) != 2 || args[0] != "run" || args[1] != value {
			t.Fatalf("parseDashboardCommand(%q) = %#v, want [run %q]", line, args, value)
		}
	}
}

func TestValidatePreloadInputRejectsControls(t *testing.T) {
	for _, value := range []string{"ok", "run 'a;id'", `job --folder "docs"`} {
		if err := validatePreloadInput(value); err != nil {
			t.Fatalf("validatePreloadInput(%q) = %v", value, err)
		}
	}
	for _, value := range []string{"a\nb", "a\rb", "a\x00b", "a\x1b[0mb", "a\x7fb"} {
		if err := validatePreloadInput(value); err == nil {
			t.Fatalf("validatePreloadInput(%q) accepted control characters", value)
		}
	}
}

func TestPreloadTerminalInputRejectsControls(t *testing.T) {
	if err := preloadTerminalInput(nil, "cmd\n"); err == nil || !strings.Contains(err.Error(), "control") {
		t.Fatalf("preloadTerminalInput control rejection = %v", err)
	}
}

func TestRequiresPowerShell(t *testing.T) {
	for _, value := range []string{"%PATH%", "!var!", "$HOME", "say \"hi\"", "a`b", "“hi”"} {
		if !requiresPowerShell("pearl run " + shellEscapeArgumentWindows(value)) {
			t.Errorf("missing PowerShell guard for %q", value)
		}
	}
	if requiresPowerShell("pearl run " + shellEscapeArgumentWindows("ship & review")) {
		t.Error("common quoted argument should also work in cmd.exe")
	}
}

func TestShellEscapeArgumentRoundTripsShell(t *testing.T) {
	const name = "it's \"ready\" & $HOME; $(echo changed) `echo changed` %PATH%!"
	arg := shellEscapeArgument(name)
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		path, err := exec.LookPath("pwsh.exe")
		if err != nil {
			path = "powershell.exe"
		}
		cmd = exec.Command(path, "-NoProfile", "-NonInteractive", "-Command", "[Console]::Write("+arg+")")
	} else {
		cmd = exec.Command("sh", "-c", "printf '%s' "+arg)
	}
	output, err := cmd.CombinedOutput()
	if err != nil || string(output) != name {
		t.Fatalf("shell returned %q, %v, want %q", output, err, name)
	}
}
