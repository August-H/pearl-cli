package cli

import (
	"fmt"
	"os"
	"path/filepath"
)

// A service or updater must target the installed frontend, never the private
// worker executable. The original Go entry point does not set frontendPath.
var frontendPath string

func frontendExecutable() (string, error) {
	if frontendPath != "" {
		return frontendPath, nil
	}
	return os.Executable()
}

// RunEngine intentionally has no general command fallback. The public CLI,
// job protocol and user interfaces live in Rust.
func RunEngine(frontend string, args []string) int {
	if !filepath.IsAbs(frontend) || len(args) == 0 {
		return 2
	}
	frontendPath = frontend
	switch args[0] {
	case "daemon":
		if len(args) == 2 && args[1] == "run" {
			return runDaemonCommand(args[1:])
		}
	case "provider-bridge":
		return ProviderBridge(args[1:])
	case "auth":
		return runAuth(args[1:])
	case "startup-update":
		if handled, code := runStartupUpdate(); handled {
			if code == 0 {
				return 10
			}
			return code
		}
		return 0
	case "update":
		return runUpdate(args[1:])
	}
	fmt.Fprintln(os.Stderr, "unknown engine request")
	return 2
}
