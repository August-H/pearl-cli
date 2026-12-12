package workspacepath

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestRejectProtectedAliases(t *testing.T) {
	root := t.TempDir()
	protected := filepath.Join(root, ".git")
	if err := os.Mkdir(protected, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(protected, "config"), []byte("synthetic data"), 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if runtime.GOOS == "windows" {
		t.Setenv("PEARL_TEST_ALIAS", alias)
		t.Setenv("PEARL_TEST_TARGET", protected)
		command := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", "New-Item -ItemType Junction -Path $env:PEARL_TEST_ALIAS -Target $env:PEARL_TEST_TARGET | Out-Null")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("junction: %v %s", err, output)
		}
	} else if err := os.Symlink(protected, alias); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"alias/config", "alias/new.txt", ".git/config", ".env.local", "../outside",
		".claude/settings.json", ".CLAUDE/hooks.json", ".mcp.json", "sub/.mcp.json"} {
		if resolved, err := Resolve(root, path); err == nil {
			t.Errorf("accepted %s: %s", path, resolved)
		}
	}
	if _, err := Resolve(root, "nested/new/file.txt"); err != nil {
		t.Fatal(err)
	}
	resolved, err := Canonical(alias)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := Canonical(protected)
	if resolved != want {
		t.Fatalf("canonical alias=%s want=%s", resolved, want)
	}
}

func TestHasProtectedSegmentCoversAgentConfig(t *testing.T) {
	for _, path := range []string{".claude/settings.json", "a/.mcp.json", ".git", "x/.env.prod"} {
		if !HasProtectedSegment(path) {
			t.Errorf("HasProtectedSegment(%q) = false", path)
		}
	}
	for _, path := range []string{"src/main.go", "claude/notes.md", "mcp.json"} {
		if HasProtectedSegment(path) {
			t.Errorf("HasProtectedSegment(%q) = true", path)
		}
	}
	if runtime.GOOS == "windows" {
		for _, path := range []string{`a\file.txt:stream`, `a\.git.`, `a\.git `} {
			if !HasProtectedSegment(path) {
				t.Errorf("HasProtectedSegment(%q) = false on Windows", path)
			}
		}
		if HasProtectedSegment(`C:\Users\me\project\main.go`) {
			t.Error("volume name treated as an ADS segment")
		}
	}
}

func TestProtectedCoversAgentConfigFiles(t *testing.T) {
	for _, name := range []string{".git", ".GIT", ".env", ".env.local", ".claude", ".Claude", ".mcp.json", ".MCP.JSON"} {
		if !Protected(name) {
			t.Errorf("Protected(%q) = false", name)
		}
	}
	for _, name := range []string{"claude", ".claudeignore", "mcp.json", "src"} {
		if Protected(name) {
			t.Errorf("Protected(%q) = true", name)
		}
	}
	for _, path := range []string{".claude/settings.json", "sub/.mcp.json", "a/.git/config"} {
		if !HasProtectedSegment(path) {
			t.Errorf("HasProtectedSegment(%q) = false", path)
		}
	}
	root := t.TempDir()
	for _, path := range []string{".claude/settings.json", ".mcp.json", "nested/.claude/hooks.json"} {
		if _, err := Resolve(root, path); err == nil {
			t.Errorf("Resolve accepted %s", path)
		}
	}
	if runtime.GOOS == "windows" {
		for _, path := range []string{`file.txt:stream`, `C:\x\file.txt::$DATA`, `dir.\file`, `dir \file`} {
			if !HasProtectedSegment(path) {
				t.Errorf("HasProtectedSegment(%q) = false on Windows", path)
			}
		}
	}
}
