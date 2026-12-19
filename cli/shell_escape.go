package cli

import (
	"runtime"
	"strings"
)

func shellEscapeArgument(value string) string {
	if runtime.GOOS == "windows" {
		return shellEscapeArgumentWindows(value)
	}
	return shellEscapeArgumentPOSIX(value)
}

// Close the quoted fragment around each literal apostrophe.
func shellEscapeArgumentPOSIX(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// PowerShell treats smart double quotes as delimiters too.
func shellEscapeArgumentWindows(value string) string {
	var escaped strings.Builder
	escaped.Grow(len(value) + 2)
	escaped.WriteByte('"')
	for _, character := range value {
		switch character {
		case '"', '“', '”', '„', '$', '`':
			escaped.WriteByte('`')
		}
		escaped.WriteRune(character)
	}
	escaped.WriteByte('"')
	return escaped.String()
}

// cmd.exe can expand variables even inside quotes and does not recognize
// PowerShell's backtick escapes. Check the finished command before preloading.
func requiresPowerShell(command string) bool {
	return strings.ContainsAny(command, "%!`")
}

func shellJobHint(action, id string) string {
	command := "pearl " + action + " " + shellEscapeArgument(id)
	if runtime.GOOS == "windows" && requiresPowerShell(command) {
		return "(PowerShell) " + command
	}
	return command
}
