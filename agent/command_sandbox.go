package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/August-H/pearl-cli/internal/workspacepath"
)

// commandPolicy comes from the user's own settings only. A repository's
// settings.json can't enable commands or loosen the sandbox.
type commandPolicy struct {
	AllowedCommands   []string `json:"allowed_commands"`
	MergeCheckCommand []string `json:"merge_check_command"`
	// AllowUnsandboxed runs commands without a sandbox where none is available.
	AllowUnsandboxed bool `json:"allow_unsandboxed_commands"`
	// AllowNetwork lets sandboxed commands reach the network.
	AllowNetwork bool `json:"allow_command_network"`
	// AllowedEnv names extra environment variables commands may see.
	AllowedEnv []string `json:"allowed_command_env"`
}

func loadCommandPolicy() (commandPolicy, error) {
	for _, path := range pearlConfigFiles("settings.json", false) {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return commandPolicy{}, err
		}
		var policy commandPolicy
		if err := json.Unmarshal(data, &policy); err != nil {
			return commandPolicy{}, err
		}
		return policy, nil
	}
	return commandPolicy{}, nil
}

// commandSandbox describes what a command may touch.
type commandSandbox struct {
	Writable []string
	Readable []string
	Denied   []string
	Network  bool
	// Terminals lets the process open pseudo-terminals. Linux's sandbox gives
	// each process private ones already.
	Terminals bool
}

var errNoSandbox = errors.New("Pearl can't sandbox commands on this system; install bubblewrap (Linux), or set allow_unsandboxed_commands to true in Pearl's user settings to run them unsandboxed")

func newCommandSandbox(workspace string, extraWritable []string, network bool) commandSandbox {
	writable := []string{workspacepath.CanonicalPath(workspace)}
	for _, path := range extraWritable {
		writable = append(writable, workspacepath.CanonicalPath(path))
	}
	var kept []string
	seen := map[string]bool{}
	for _, path := range writable {
		if path == "" || seen[path] || workspacepath.WriteDenied(path) {
			continue
		}
		seen[path] = true
		kept = append(kept, path)
	}
	return commandSandbox{Writable: kept, Denied: workspacepath.DeniedRoots(), Network: network}
}

func executePolicyCommand(ctx context.Context, sandbox commandSandbox, program string, args []string, directory string, policy commandPolicy) (commandResult, error) {
	scratch, err := os.MkdirTemp("", "pearl-command-*")
	if err != nil {
		return commandResult{}, err
	}
	defer os.RemoveAll(scratch)
	scratch = workspacepath.CanonicalPath(scratch)
	if workspacepath.WriteDenied(scratch) {
		return commandResult{}, errors.New("command scratch directory overlaps a protected path")
	}
	sandbox.Writable = append(sandbox.Writable, scratch)
	wrapped, arguments, err := sandbox.wrap(program, args, directory)
	if err != nil {
		if !errors.Is(err, errNoSandbox) || !policy.AllowUnsandboxed {
			return commandResult{}, err
		}
		wrapped, arguments = program, args
	}
	environment := commandEnvironment(os.Environ(), policy.AllowedEnv)
	return executeWithEnvironment(ctx, wrapped, arguments, directory, PrivateCommandEnvironment(environment, scratch))
}

func PrivateCommandEnvironment(environment []string, scratch string) []string {
	private := []string{"HOME", "TMPDIR", "TMP", "TEMP", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "GOCACHE", "GOTMPDIR", "GOMODCACHE", "GOPATH", "CARGO_HOME", "npm_config_cache"}
	result := make([]string, 0, len(environment)+len(private))
	for _, entry := range environment {
		name, _, _ := strings.Cut(entry, "=")
		if !slices.ContainsFunc(private, func(key string) bool { return strings.EqualFold(name, key) }) {
			result = append(result, entry)
		}
	}
	for _, name := range private {
		path := scratch
		switch name {
		case "HOME", "TMPDIR", "TMP", "TEMP", "GOTMPDIR":
		default:
			path = filepath.Join(scratch, name)
		}
		result = append(result, name+"="+path)
	}
	return result
}

// wrap returns the program and arguments that run executable inside the
// sandbox. It returns errNoSandbox when the system has none.
func (s commandSandbox) wrap(executable string, args []string, directory string) (string, []string, error) {
	if !filepath.IsAbs(executable) {
		return "", nil, fmt.Errorf("cannot sandbox relative executable %q", executable)
	}
	resolved, err := workspacepath.Canonical(executable)
	if err != nil {
		return "", nil, fmt.Errorf("resolve sandbox executable %q: %w", executable, err)
	}
	if !filepath.IsAbs(resolved) || workspacepath.Denied(resolved) {
		return "", nil, fmt.Errorf("cannot sandbox executable %q", executable)
	}
	s.Readable = append(s.Readable, resolved)
	if filepath.Base(resolved) == "go" && filepath.Base(filepath.Dir(resolved)) == "bin" {
		root := filepath.Dir(filepath.Dir(resolved))
		if _, err := os.Stat(filepath.Join(root, "src", "runtime")); err == nil {
			for _, name := range []string{"src", "pkg", "lib", "bin", "VERSION", "go.env"} {
				path := filepath.Join(root, name)
				if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink == 0 {
					s.Readable = append(s.Readable, path)
				}
			}
		}
	}
	for _, group := range [][]string{s.Writable, s.Readable, s.Denied} {
		for _, path := range group {
			if !filepath.IsAbs(path) || strings.ContainsAny(path, "\x00\r\n") {
				return "", nil, errors.New("invalid sandbox path")
			}
		}
	}
	return sandboxCommand(s, resolved, args, directory)
}

// ErrNoSandbox means this system has no way to sandbox a process.
var ErrNoSandbox = errNoSandbox

// CommandPermissions are the user's settings for what agent commands may do.
type CommandPermissions struct {
	AllowUnsandboxed bool
	AllowNetwork     bool
	OutsideAccess    string
}

// LoadCommandPermissions reads them from the user's own settings only.
func LoadCommandPermissions() (CommandPermissions, error) {
	policy, err := loadCommandPolicy()
	if err != nil {
		return CommandPermissions{}, err
	}
	return CommandPermissions{AllowUnsandboxed: policy.AllowUnsandboxed, AllowNetwork: policy.AllowNetwork, OutsideAccess: outsideAccessPolicy()}, nil
}

// SandboxedTerminalProcess returns the program and arguments that run executable
// in the same sandbox as agent commands, able to open a pseudo-terminal. It
// returns ErrNoSandbox when there is none.
func SandboxedTerminalProcess(workspace string, extraWritable []string, network bool, executable string, args []string, directory string, extraReadable ...string) (string, []string, error) {
	sandbox := newCommandSandbox(workspace, extraWritable, network)
	sandbox.Terminals = true
	for _, path := range extraReadable {
		if path == "" {
			continue
		}
		resolved, err := workspacepath.Canonical(path)
		if err != nil {
			return "", nil, fmt.Errorf("resolve sandbox helper %q: %w", path, err)
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() || workspacepath.Denied(resolved) {
			return "", nil, fmt.Errorf("cannot sandbox helper %q", path)
		}
		sandbox.Readable = append(sandbox.Readable, resolved)
	}
	return sandbox.wrap(executable, args, directory)
}

// StartProcessGroup starts command so that cancelling it, or calling the
// returned function, also stops every process it started.
func StartProcessGroup(command *exec.Cmd) (func(), error) {
	return startCommandProcess(command)
}

func seatbeltString(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	return `"` + strings.ReplaceAll(value, `"`, `\"`) + `"`
}

func seatbeltProfile(s commandSandbox) string {
	var profile strings.Builder
	profile.WriteString(`(version 1)
(deny default)
(allow process-exec process-fork sysctl-read file-read-metadata)
(allow signal (target self))
(allow file-read* file-map-executable
  (literal "/") (subpath "/System") (subpath "/usr") (subpath "/bin") (subpath "/sbin")
  (subpath "/Library/Developer") (subpath "/Applications/Xcode.app") (subpath "/opt/homebrew")
  (subpath "/private/var/db/timezone") (literal "/private/etc/localtime")
  (literal "/dev/random") (literal "/dev/urandom")
`)
	for _, path := range s.Readable {
		profile.WriteString("  (subpath " + seatbeltString(path) + ")\n")
	}
	profile.WriteString(")\n")
	if s.Network {
		profile.WriteString(`(allow network-outbound (remote ip))
(allow mach-lookup (global-name "com.apple.system.opendirectoryd.libinfo") (global-name "com.apple.SystemConfiguration.DNSConfiguration"))
(allow file-read* (subpath "/private/etc/ssl") (literal "/private/etc/hosts") (literal "/private/etc/resolv.conf"))
`)
	}
	profile.WriteString("(allow file-read* file-map-executable file-write*\n")
	for _, path := range s.Writable {
		profile.WriteString("  (subpath " + seatbeltString(path) + ")\n")
	}
	profile.WriteString("  (literal \"/dev/null\") (literal \"/dev/zero\") (literal \"/dev/tty\") (literal \"/dev/dtracehelper\") (regex #\"^/dev/fd/\")")
	if s.Terminals {
		profile.WriteString(" (literal \"/dev/ptmx\") (regex #\"^/dev/ttys[0-9]+$\")")
	}
	profile.WriteString(")\n")
	profile.WriteString(`(deny file-read* file-write* file-map-executable (regex #"/([.][gG][iI][tT]|[.][cC][lL][aA][uU][dD][eE]|[.][mM][cC][pP][.][jJ][sS][oO][nN]|[.][eE][nN][vV][^/]*)(/|$)"))
`)
	if len(s.Denied) > 0 {
		profile.WriteString("(deny file-read* file-write* file-map-executable\n")
		for _, path := range s.Denied {
			profile.WriteString("  (subpath " + seatbeltString(path) + ")\n")
		}
		profile.WriteString(")\n")
	}
	return profile.String()
}

func bubblewrapArguments(s commandSandbox, executable string, args []string, directory string) ([]string, error) {
	arguments := []string{"--dev", "/dev", "--unshare-pid", "--proc", "/proc", "--tmpfs", "/tmp", "--tmpfs", "/var/tmp", "--tmpfs", "/run",
		"--die-with-parent", "--new-session", "--unshare-ipc", "--cap-drop", "ALL"}
	system := []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc/ld.so.cache", "/etc/localtime", "/etc/alternatives"}
	if !s.Network {
		arguments = append(arguments, "--unshare-net")
	} else {
		system = append(system, "/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf", "/etc/ssl/certs", "/etc/pki/tls/certs")
	}
	for _, path := range system {
		arguments = append(arguments, "--ro-bind-try", path, path)
	}
	covered := func(paths []string, target string) bool {
		return slices.ContainsFunc(paths, func(root string) bool { return workspacepath.Contains(root, target) })
	}
	for _, path := range s.Readable {
		if !covered(system, path) && !covered(s.Writable, path) {
			arguments = append(arguments, "--ro-bind", path, path)
		}
	}
	var masks []string
	for _, root := range s.Writable {
		arguments = append(arguments, "--bind", root, root)
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !workspacepath.Protected(entry.Name()) && entry.Type()&os.ModeSocket == 0 {
				return nil
			}
			if entry.Type()&os.ModeSymlink != 0 || len(masks) >= 4096 {
				return fmt.Errorf("cannot safely mask sandbox path %q", path)
			}
			masks = append(masks, path)
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("prepare sandbox mounts: %w", err)
		}
	}
	for _, path := range s.Denied {
		if covered(system, path) || covered(s.Readable, path) || covered(s.Writable, path) {
			masks = append(masks, path)
		}
	}
	for _, path := range masks {
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("cannot mask sandbox path %q", path)
		}
		if info.IsDir() {
			arguments = append(arguments, "--tmpfs", path, "--remount-ro", path)
		} else {
			arguments = append(arguments, "--ro-bind", "/dev/null", path)
		}
	}
	arguments = append(arguments, "--chdir", directory, "--", executable)
	return append(arguments, args...), nil
}
