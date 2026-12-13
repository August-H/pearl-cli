package workspacepath

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/August-H/pearl-cli/internal/pearlpaths"
)

// deniedHomePaths hold credentials, other apps' private data, or files that
// run code when you log in or open a shell. No agent may read or write them,
// even with an approved outside-access request.
var deniedHomePaths = []string{
	".ssh", ".aws", ".azure", ".gnupg", ".kube", ".docker", ".netrc",
	".git-credentials", ".npmrc", ".pypirc", ".codex", ".cursor",
	".gemini", ".claude", ".claude.json",
	".config/gcloud", ".config/gh", ".config/op", ".password-store",
	".zshrc", ".zprofile", ".zshenv", ".bashrc", ".bash_profile", ".profile",
	".config/fish",
	"Library/Keychains", "Library/Cookies", "Library/LaunchAgents", "Library/Mail",
	"Library/Messages", "Library/Application Support/Google/Chrome",
	"Library/Application Support/Firefox", "Library/Application Support/com.apple.TCC",
	"AppData/Roaming/Microsoft/Credentials", "AppData/Local/Google/Chrome",
}

// deniedWriteHomePaths hold user-installed executables on PATH (including Pearl
// itself). Agents may still read and execute tools from these folders, but may
// never write to them or receive an outside write grant covering them.
var deniedWriteHomePaths = []string{
	".local/bin", "bin", "go/bin", ".cargo/bin", ".pearl/tools",
}

// DeniedRoots returns every path no agent may touch: the list above plus
// Pearl's own config folder, which holds its API key, settings, and database.
func DeniedRoots() []string {
	var roots []string
	if paths, err := pearlpaths.Resolve(); err == nil {
		dir := canonicalOrClean(paths.Directory)
		roots = append(roots, dir)
		if socket := strings.TrimSpace(paths.Socket); socket != "" {
			canonSocket := canonicalOrClean(socket)
			if !containsFold(dir, canonSocket) {
				roots = append(roots, canonSocket)
			}
		}
	}
	for _, name := range []string{"PEARL_ANTIGRAVITY_HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		if directory := strings.TrimSpace(os.Getenv(name)); directory != "" {
			roots = append(roots, canonicalOrClean(directory))
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, relative := range deniedHomePaths {
			if strings.HasPrefix(relative, "Library/") && runtime.GOOS != "darwin" ||
				strings.HasPrefix(relative, "AppData/") && runtime.GOOS != "windows" {
				continue
			}
			roots = append(roots, canonicalOrClean(filepath.Join(home, filepath.FromSlash(relative))))
		}
	}
	return roots
}

// DeniedWriteRoots returns every path no agent may write to: DeniedRoots plus
// user executable directories on PATH.
func DeniedWriteRoots() []string {
	roots := DeniedRoots()
	if home, err := os.UserHomeDir(); err == nil {
		for _, relative := range deniedWriteHomePaths {
			roots = append(roots, canonicalOrClean(filepath.Join(home, filepath.FromSlash(relative))))
		}
	}
	return roots
}

// Denied reports whether path is, or is inside, a denied root.
func Denied(path string) bool {
	return DeniedCanonical(canonicalOrClean(path), false)
}

func DeniedCanonical(path string, recursive bool) bool {
	for _, root := range DeniedRoots() {
		if containsFold(root, path) || recursive && containsFold(path, root) {
			return true
		}
	}
	return false
}

// WriteDenied reports whether path is, or is inside, a write-denied root.
func WriteDenied(path string) bool {
	path = canonicalOrClean(path)
	for _, root := range DeniedWriteRoots() {
		if containsFold(root, path) {
			return true
		}
	}
	return false
}

// CheckJobDirectory rejects job directories that are too broad to contain an
// agent: the filesystem root, the home folder, or any folder holding a denied
// path such as Pearl's own settings.
func CheckJobDirectory(path string) error {
	path = canonicalOrClean(path)
	if filepath.Dir(path) == path {
		return errors.New("Pearl won't run jobs in the filesystem root; choose a project folder")
	}
	if home, err := os.UserHomeDir(); err == nil {
		home = canonicalOrClean(home)
		if containsFold(path, home) {
			return errors.New("Pearl won't run jobs in your home folder or above it; choose a project folder")
		}
	}
	for _, root := range DeniedWriteRoots() {
		if containsFold(root, path) {
			return fmt.Errorf("Pearl won't run jobs in %s because it is inside %s, which holds credentials, executables, or Pearl's own settings; choose a project folder", path, root)
		}
		if containsFold(path, root) {
			return fmt.Errorf("Pearl won't run jobs in %s because it contains %s, which holds credentials, executables, or Pearl's own settings; choose a project folder", path, root)
		}
	}
	return nil
}

const maxSymlinkHops = 40

// canonicalOrClean resolves links in the longest existing part of path, so
// paths that do not exist yet still compare correctly. Dangling symlinks are
// also followed up to maxSymlinkHops so a link pointing to a not-yet-created
// file inside a denied root cannot bypass containment checks.
func canonicalOrClean(path string) string {
	return canonicalOrCleanDepth(path, maxSymlinkHops)
}

func canonicalOrCleanDepth(path string, remainingHops int) string {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	existing, rest := absolute, ""
	for {
		if resolved, err := Canonical(existing); err == nil {
			if rest == "" {
				return resolved
			}
			return filepath.Join(resolved, rest)
		}
		if remainingHops > 0 {
			if info, lerr := os.Lstat(existing); lerr == nil && IsLink(info) {
				if target, rerr := os.Readlink(existing); rerr == nil {
					if !filepath.IsAbs(target) {
						dir := filepath.Dir(existing)
						if canonDir, cerr := Canonical(dir); cerr == nil {
							dir = canonDir
						}
						target = filepath.Join(dir, target)
					}
					if rest != "" {
						target = filepath.Join(target, rest)
					}
					return canonicalOrCleanDepth(target, remainingHops-1)
				}
			}
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return absolute
		}
		if rest == "" {
			rest = filepath.Base(existing)
		} else {
			rest = filepath.Join(filepath.Base(existing), rest)
		}
		existing = parent
	}
}

// containsFold is Contains, ignoring case where the filesystem usually does.
func containsFold(root, target string) bool {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		root, target = strings.ToLower(root), strings.ToLower(target)
	}
	return Contains(root, target)
}

// CanonicalPath resolves links in the existing part of path.
func CanonicalPath(path string) string {
	return canonicalOrClean(path)
}

// ContainsPath reports whether target is root or inside it.
func ContainsPath(root, target string) bool {
	return containsFold(canonicalOrClean(root), canonicalOrClean(target))
}
