package agent_functions

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestReadFileInRefusesIntraWorkspaceLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need extra privileges on Windows")
	}
	root, directory := openTestRoot(t)
	if err := os.MkdirAll(filepath.Join(directory, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(directory, "real", "secret.txt"), "secret")
	if err := os.Symlink("real", filepath.Join(directory, "dirlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real/secret.txt", filepath.Join(directory, "filelink")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"dirlink/secret.txt", "filelink"} {
		if content, err := ReadFileIn(root, name, 1024); err == nil {
			t.Errorf("ReadFileIn(%q) followed a link: %q", name, content)
		}
		if err := WriteFileIn(root, name, "changed"); err == nil {
			t.Errorf("WriteFileIn(%q) followed a link", name)
		}
	}
	if _, err := CreateFileIn(root, "dirlink/new.txt"); err == nil {
		t.Error("CreateFileIn followed a directory link")
	}
	if _, err := os.Stat(filepath.Join(directory, "real", "new.txt")); !os.IsNotExist(err) {
		t.Error("file created through a directory link")
	}
	if content, _ := os.ReadFile(filepath.Join(directory, "real", "secret.txt")); string(content) != "secret" {
		t.Fatalf("target changed through link: %q", content)
	}
	// Dangling links are refused too.
	if err := os.Symlink("missing.txt", filepath.Join(directory, "dangling")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFileIn(root, "dangling", 1024); err == nil {
		t.Error("read through a dangling link")
	}
	// Nested real directories still work.
	content, err := ReadFileIn(root, "real/secret.txt", 1024)
	if err != nil || content != "secret" {
		t.Fatalf("nested read = %q, %v", content, err)
	}
	if err := WriteFileIn(root, filepath.Join("real", "secret.txt"), "updated"); err != nil {
		t.Fatal(err)
	}
	if existed, err := CreateFileIn(root, filepath.Join("real", "created.txt")); err != nil || existed {
		t.Fatalf("nested create = %v, %v", existed, err)
	}
}

func TestRootedHelpersRefuseProtectedComponents(t *testing.T) {
	root, directory := openTestRoot(t)
	if err := os.MkdirAll(filepath.Join(directory, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(directory, ".git", "config"), "[core]\n")
	writeTestFile(t, filepath.Join(directory, ".env"), "TOKEN=x\n")
	for _, name := range []string{".git/config", ".env", ".claude/settings.json", "sub/.mcp.json"} {
		if _, err := ReadFileIn(root, name, 1024); err == nil {
			t.Errorf("ReadFileIn(%q) allowed", name)
		}
		if _, err := CreateFileIn(root, name); err == nil {
			t.Errorf("CreateFileIn(%q) allowed", name)
		}
		if err := WriteFileIn(root, name, "x"); err == nil {
			t.Errorf("WriteFileIn(%q) allowed", name)
		}
	}
	if content, _ := os.ReadFile(filepath.Join(directory, ".git", "config")); string(content) != "[core]\n" {
		t.Fatalf(".git/config changed: %q", content)
	}
}
