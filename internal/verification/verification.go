// Package verification recognizes test commands, never claims in model prose.
package verification

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

type Check struct {
	Status  string `json:"status"`
	Command string `json:"command"`
}

func Event(status, command string) string {
	data, _ := json.Marshal(Check{status, command})
	return string(data)
}

func AffectsTests(path string) bool {
	if path == "" {
		return false
	}
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(path, "\\", "/")))
	switch strings.ToLower(filepath.Ext(base)) {
	case ".md", ".rst":
		return false
	case ".txt":
		if base == "cmakelists.txt" ||
			strings.HasPrefix(base, "requirements") ||
			strings.HasPrefix(base, "constraints") {
			return true
		}
		return false
	}
	return true
}

func Command(program string, args []string) bool {
	if !isBareExecutable(program) {
		return false
	}
	if !safeArgs(args) {
		return false
	}
	name := strings.TrimSuffix(strings.ToLower(program), ".exe")
	if pythonName.MatchString(name) {
		return len(args) >= 2 && args[0] == "-m" && (args[1] == "unittest" || args[1] == "pytest")
	}
	switch name {
	case "pytest", "pytest-3":
		return true
	case "go", "cargo", "dotnet", "make":
		return len(args) > 0 && args[0] == "test"
	case "npm", "pnpm", "yarn", "bun":
		return len(args) > 0 && (args[0] == "test" || len(args) > 1 && args[0] == "run" && args[1] == "test")
	}
	return false
}

var pythonName = regexp.MustCompile(`^python(?:[0-9]+(?:\.[0-9]+)*)?$`)

func isBareExecutable(program string) bool {
	if program == "" || program == "." || program == ".." {
		return false
	}
	if strings.ContainsAny(program, "/\\:") {
		return false
	}
	for _, r := range program {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return filepath.Base(program) == program
}

var blockedFlags = map[string]bool{
	// Dangerous execution and escape flags.
	"exec":          true,
	"toolexec":      true,
	"C":             true,
	"f":             true,
	"file":          true,
	"makefile":      true,
	"manifest-path": true,
	"prefix":        true,
	"config":        true,
	"c":             true,
	"eval":          true,
	"e":             true,
	// Non-executing and dry-run flags.
	"h":            true,
	"help":         true,
	"V":            true,
	"version":      true,
	"collect-only": true,
	"co":           true,
	"no-run":       true,
	"list":         true,
	"n":            true,
	"dry-run":      true,
	"just-print":   true,
	"q":            true,
	"question":     true,
}

var blockedArgAssignments = []string{
	"SHELL=",
	"MAKE=",
	"CC=",
	"CXX=",
}

func safeArgs(args []string) bool {
	for _, arg := range args {
		if !safeArg(arg) {
			return false
		}
	}
	return true
}

func safeArg(arg string) bool {
	if strings.HasPrefix(arg, "-") {
		if arg == "-" || arg == "--" {
			return true
		}
		// Reject attached -C<dir> forms (e.g. make -C/tmp or go test -C..).
		if strings.HasPrefix(arg, "-C") {
			return false
		}
		trimmed := strings.TrimPrefix(arg, "--")
		if trimmed == arg {
			trimmed = strings.TrimPrefix(arg, "-")
		}
		flagName, flagVal, hasEq := strings.Cut(trimmed, "=")
		if blockedFlags[flagName] {
			return false
		}
		// Reject attached path forms like -f/tmp/evil.mk, -c../evil.ini, -e/tmp.
		if !strings.HasPrefix(arg, "--") && len(trimmed) > 1 &&
			(trimmed[0] == 'f' || trimmed[0] == 'c' || trimmed[0] == 'e') &&
			isDangerousPathArg(trimmed[1:]) {
			return false
		}
		if hasEq && isDangerousPathArg(flagVal) {
			return false
		}
		return true
	}
	for _, prefix := range blockedArgAssignments {
		if strings.HasPrefix(arg, prefix) {
			return false
		}
	}
	return !isDangerousPathArg(arg)
}

func isDangerousPathArg(val string) bool {
	if val == "" {
		return false
	}
	if filepath.IsAbs(val) {
		return true
	}
	if strings.HasPrefix(val, "/") || strings.HasPrefix(val, "\\") {
		return true
	}
	if val == "~" || strings.HasPrefix(val, "~/") || strings.HasPrefix(val, "~\\") {
		return true
	}
	if hasWindowsDrivePrefix(val) {
		return true
	}
	for _, seg := range strings.FieldsFunc(val, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." || strings.HasPrefix(seg, "..::") {
			return true
		}
	}
	return false
}

func hasWindowsDrivePrefix(s string) bool {
	if len(s) < 2 || s[1] != ':' {
		return false
	}
	c := s[0]
	if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')) {
		return false
	}
	return len(s) == 2 || s[2] != ':'
}

func isSafeRelativeDir(dir string) bool {
	if dir == "" || dir == "-" {
		return false
	}
	if strings.HasPrefix(dir, "/") || strings.HasPrefix(dir, "\\") ||
		strings.HasPrefix(dir, "~") || strings.HasPrefix(dir, "$") {
		return false
	}
	if hasWindowsDrivePrefix(dir) || filepath.IsAbs(dir) {
		return false
	}
	for _, seg := range strings.FieldsFunc(dir, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return false
		}
	}
	return true
}

func isDangerousEnvVar(name string) bool {
	upper := strings.ToUpper(name)
	switch upper {
	case "PATH", "PYTHONPATH", "PYTHONSTARTUP", "NODE_OPTIONS",
		"RUBYOPT", "PERL5OPT", "BASH_ENV", "ENV", "IFS",
		"SHELL", "GOCACHE", "GOMODCACHE", "CC", "CXX", "MAKEFLAGS":
		return true
	}
	for _, prefix := range []string{"LD_", "DYLD_", "GIT_", "CGO_"} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// FormatCommand serializes a program and argument list into a command string
// that ParseCommand round-trips cleanly without argument splitting or injection.
func FormatCommand(program string, args []string) string {
	if program == "" {
		return ""
	}
	parts := make([]string, 0, 1+len(args))
	parts = append(parts, formatArg(program))
	for _, arg := range args {
		parts = append(parts, formatArg(arg))
	}
	return strings.Join(parts, " ")
}

func formatArg(arg string) string {
	if arg == "" {
		return "''"
	}
	needsQuote := false
	for _, r := range arg {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			needsQuote = true
			break
		}
		switch r {
		case '\'', '"', '\\', '&', '|', ';', '<', '>', '$', '`', '(', ')', '#':
			needsQuote = true
		}
		if needsQuote {
			break
		}
	}
	if !needsQuote {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// Shell accepts simple test commands joined with &&, optionally preceded by cd.
// Pipelines, conditionals, heredocs and other shell programs cannot establish a
// test's exit status from the overall command result, so leave those unverified.
func Shell(command string) bool {
	var words []string
	var word strings.Builder
	quote := rune(0)
	escaped := false
	flush := func() {
		if word.Len() > 0 {
			words = append(words, word.String())
			word.Reset()
		}
	}
	check := func(final bool) bool {
		flush()
		if len(words) == 0 {
			return false
		}
		if !final && words[0] == "cd" && len(words) == 2 {
			if !isSafeRelativeDir(words[1]) {
				return false
			}
			words = nil
			return true
		}
		if words[0] == "env" {
			words = words[1:]
		}
		for len(words) > 0 && assignment.MatchString(words[0]) {
			key, _, _ := strings.Cut(words[0], "=")
			if isDangerousEnvVar(key) {
				return false
			}
			words = words[1:]
		}
		if len(words) == 0 || !Command(words[0], words[1:]) {
			return false
		}
		words = nil
		return true
	}
	runes := []rune(strings.TrimSpace(command))
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if escaped {
			word.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				if quote == '"' && (r == '$' || r == '`') {
					return false
				}
				word.WriteRune(r)
			}
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
		case ' ', '\t':
			flush()
		case '&':
			if i+1 >= len(runes) || runes[i+1] != '&' || !check(false) {
				return false
			}
			i++
		case '|', ';', '<', '>', '$', '`', '\n', '(', ')', '#':
			return false
		default:
			word.WriteRune(r)
		}
	}
	return quote == 0 && !escaped && check(true)
}

var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*=`)

// ParseCommand parses a single recognized test command into its executable and
// arguments without invoking a shell. Compound commands, shell metacharacters,
// environment assignments, and unrecognized programs return ok=false.
func ParseCommand(command string) (program string, args []string, ok bool) {
	var words []string
	var word strings.Builder
	hasWord := false
	quote := rune(0)
	escaped := false
	flush := func() {
		if hasWord {
			words = append(words, word.String())
			word.Reset()
			hasWord = false
		}
	}
	for _, r := range strings.TrimSpace(command) {
		if escaped {
			word.WriteRune(r)
			hasWord = true
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				if quote == '"' && (r == '$' || r == '`') {
					return "", nil, false
				}
				word.WriteRune(r)
			}
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
			hasWord = true
		case ' ', '\t':
			flush()
		case '&', '|', ';', '<', '>', '$', '`', '\n', '(', ')', '#':
			return "", nil, false
		default:
			word.WriteRune(r)
			hasWord = true
		}
	}
	if quote != 0 || escaped {
		return "", nil, false
	}
	flush()
	if len(words) == 0 || assignment.MatchString(words[0]) || words[0] == "env" || words[0] == "cd" {
		return "", nil, false
	}
	if !Command(words[0], words[1:]) {
		return "", nil, false
	}
	return words[0], words[1:], true
}
