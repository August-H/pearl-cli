package pearlpaths

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestHardeningResolveRejectsControlCharacters(t *testing.T) {
	// NUL cannot be placed in an environment variable; the check also covers it.
	for _, value := range []string{"bad\ndir", "bad\x7fdir", "bad\x1bdir", "bad\x01dir"} {
		t.Setenv(configDirectoryEnvironment, value)
		t.Setenv(socketPathEnvironment, "")
		if _, err := Resolve(); err == nil {
			t.Errorf("PEARL_CONFIG_DIR %q accepted", value)
		}
		t.Setenv(configDirectoryEnvironment, t.TempDir())
		t.Setenv(socketPathEnvironment, value)
		if _, err := Resolve(); err == nil {
			t.Errorf("PEARL_SOCKET %q accepted", value)
		}
	}
}

func TestHardeningResolveRejectsRootAndHome(t *testing.T) {
	t.Setenv(socketPathEnvironment, "")
	root := string(filepath.Separator)
	if runtime.GOOS == "windows" {
		root = filepath.VolumeName(os.TempDir()) + `\`
	}
	t.Setenv(configDirectoryEnvironment, root)
	if _, err := Resolve(); err == nil {
		t.Error("filesystem root accepted as config directory")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	t.Setenv(configDirectoryEnvironment, home)
	if _, err := Resolve(); err == nil {
		t.Error("home directory accepted as config directory")
	}
	t.Setenv(configDirectoryEnvironment, home+string(filepath.Separator))
	if _, err := Resolve(); err == nil {
		t.Error("home directory with trailing separator accepted")
	}
}

func TestHardeningResolveMakesSocketAbsolute(t *testing.T) {
	t.Setenv(configDirectoryEnvironment, t.TempDir())
	t.Setenv(socketPathEnvironment, "relative/pearl.sock")
	paths, err := Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(paths.Socket) || !strings.HasSuffix(paths.Socket, filepath.Join("relative", "pearl.sock")) {
		t.Fatalf("socket = %q", paths.Socket)
	}
}

func TestHardeningEnsureRejectsSymlinkedDirectory(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "pearl")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := Ensure(Paths{Directory: link}); err == nil {
		t.Fatal("Ensure accepted a symlinked config directory")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("Ensure changed symlink target permissions to %o", info.Mode().Perm())
		}
	}
}

func TestHardeningEnsureRejectsNonDirectory(t *testing.T) {
	if !hasControlChar("a\x00b") {
		t.Fatal("NUL not detected")
	}
	file := filepath.Join(t.TempDir(), "pearl")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Ensure(Paths{Directory: file}); err == nil {
		t.Fatal("Ensure accepted a regular file as the config directory")
	}
}

func TestHardeningEnsureRejectsSymlinkedSocketDirectory(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "sockets")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	paths := Paths{Directory: filepath.Join(base, "pearl"), Socket: filepath.Join(link, "pearl.sock")}
	if err := Ensure(paths); err == nil {
		t.Fatal("Ensure accepted a symlinked socket directory")
	}
}
