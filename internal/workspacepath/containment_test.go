package workspacepath

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestJobDirectoriesMustBeNarrowAndOutsideProtectedFolders(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	config := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", config)

	project := t.TempDir()
	if err := CheckJobDirectory(project); err != nil {
		t.Fatalf("ordinary project rejected: %v", err)
	}
	for _, rejected := range []string{
		string(filepath.Separator),
		home,
		filepath.Dir(home),
		filepath.Join(home, ".ssh"),
		filepath.Join(home, ".aws", "nested"),
		config,
		filepath.Join(config, "jobs"),
		filepath.Dir(config),
	} {
		if err := CheckJobDirectory(rejected); err == nil {
			t.Errorf("CheckJobDirectory(%q) accepted", rejected)
		}
	}
}

func TestDeniedCoversCredentialsAndPearlConfig(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	config := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", config)
	for _, path := range []string{
		filepath.Join(home, ".ssh", "id_ed25519"),
		filepath.Join(home, ".config", "gh", "hosts.yml"),
		filepath.Join(config, "credentials.json"),
	} {
		if !Denied(path) {
			t.Errorf("Denied(%q) = false", path)
		}
	}
	for _, path := range []string{t.TempDir(), filepath.Join(home, ".sshfoo")} {
		if Denied(path) {
			t.Errorf("Denied(%q) = true", path)
		}
	}
	// User PATH binary directories are write-denied but remain readable/executable.
	for _, path := range []string{
		filepath.Join(home, ".local", "bin", "pearl"),
		filepath.Join(home, "bin", "pearl"),
		filepath.Join(home, "go", "bin", "gopls"),
		filepath.Join(home, ".cargo", "bin", "cargo"),
		filepath.Join(home, ".pearl", "tools", "antigravity", "darwin-arm64", "antigravity"),
	} {
		if !WriteDenied(path) {
			t.Errorf("WriteDenied(%q) = false", path)
		}
		if Denied(path) {
			t.Errorf("Denied(%q) = true; executables should stay readable", path)
		}
	}
}

func TestCustomProviderDirectoriesArePrivate(t *testing.T) {
	for _, name := range []string{"PEARL_ANTIGRAVITY_HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		directory := filepath.Join(t.TempDir(), "provider")
		t.Setenv(name, directory)
		if !Denied(filepath.Join(directory, "credentials.json")) || !WriteDenied(directory) {
			t.Errorf("%s is not protected", name)
		}
		parent := CanonicalPath(filepath.Dir(directory))
		if !DeniedCanonical(parent, true) || DeniedCanonical(parent, false) {
			t.Errorf("%s ancestor must block recursive access only", name)
		}
	}
}

func TestDanglingSymlinkIntoDeniedRootIsDenied(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need extra privileges on Windows")
	}
	config := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", config)
	project := t.TempDir()
	// Absolute dangling link to a not-yet-existing file inside Pearl's config.
	absLink := filepath.Join(project, "abs-link")
	if err := os.Symlink(filepath.Join(config, "not-yet", "credentials.json"), absLink); err != nil {
		t.Fatal(err)
	}
	if !Denied(absLink) || !Denied(filepath.Join(absLink, "child")) {
		t.Fatal("dangling absolute symlink into denied root was not denied")
	}
	// Relative dangling link chain.
	relative, err := filepath.Rel(project, filepath.Join(config, "missing.db"))
	if err != nil {
		t.Fatal(err)
	}
	relLink := filepath.Join(project, "rel-link")
	if err := os.Symlink(relative, relLink); err != nil {
		t.Fatal(err)
	}
	chained := filepath.Join(project, "chained")
	if err := os.Symlink("rel-link", chained); err != nil {
		t.Fatal(err)
	}
	if !Denied(relLink) || !Denied(chained) {
		t.Fatal("dangling relative symlink chain into denied root was not denied")
	}
	if err := CheckJobDirectory(chained); err == nil {
		t.Fatal("job directory through dangling symlink into config accepted")
	}
	// Symlink loops must terminate.
	loopA, loopB := filepath.Join(project, "loop-a"), filepath.Join(project, "loop-b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatal(err)
	}
	_ = CanonicalPath(filepath.Join(loopA, "x"))
}

func TestDeniedCoversAgentConfigAndSocket(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	config := t.TempDir()
	socketDir := t.TempDir()
	agHome := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", config)
	t.Setenv("PEARL_SOCKET", filepath.Join(socketDir, "pearl.sock"))
	t.Setenv("PEARL_ANTIGRAVITY_HOME", agHome)
	for _, path := range []string{
		filepath.Join(home, ".gemini", "settings.json"),
		filepath.Join(home, ".claude", "settings.json"),
		filepath.Join(home, ".claude.json"),
		filepath.Join(socketDir, "pearl.sock"),
		filepath.Join(agHome, "state"),
	} {
		if !Denied(path) {
			t.Errorf("Denied(%q) = false", path)
		}
	}
	if Denied(filepath.Join(socketDir, "other")) {
		t.Error("socket sibling denied; only the socket itself should be")
	}
}

func TestLinkCountSeesHardLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hard link counts aren't read on Windows")
	}
	directory := t.TempDir()
	original := filepath.Join(directory, "original")
	if err := os.WriteFile(original, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(original)
	if LinkCount(info) != 1 {
		t.Fatalf("LinkCount = %d", LinkCount(info))
	}
	if err := os.Link(original, filepath.Join(directory, "copy")); err != nil {
		t.Fatal(err)
	}
	info, _ = os.Stat(original)
	if LinkCount(info) != 2 {
		t.Fatalf("LinkCount after link = %d", LinkCount(info))
	}
}

func TestFileLinkCountSeesHardLinksOnOpenHandle(t *testing.T) {
	directory := t.TempDir()
	original := filepath.Join(directory, "original")
	if err := os.WriteFile(original, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(original)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if count, err := FileLinkCount(file); err != nil || count != 1 {
		t.Fatalf("initial link count = %d, %v", count, err)
	}
	if err := os.Link(original, filepath.Join(directory, "alias")); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	if count, err := FileLinkCount(file); err != nil || count != 2 {
		t.Fatalf("linked handle count = %d, %v", count, err)
	}
}
