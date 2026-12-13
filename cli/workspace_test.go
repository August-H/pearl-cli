package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPathContains(t *testing.T) {
	tests := []struct {
		root   string
		target string
		want   bool
	}{
		{root: "/repo", target: "/repo", want: true},
		{root: "/repo", target: "/repo/sub/dir", want: true},
		{root: "/repo", target: "/repository", want: false},
		{root: "/repo", target: "/other/repo", want: false},
		{root: "/repo", target: "/Repo", want: true},
	}
	for _, test := range tests {
		if got := pathContains(test.root, test.target); got != test.want {
			t.Fatalf("pathContains(%q, %q) = %v, want %v",
				test.root, test.target, got, test.want)
		}
	}
}

func TestWorkspaceBoardLabelKeepsTailWithinLimit(t *testing.T) {
	label := workspaceBoardLabel("/very/long/path/that/exceeds/the/board/limit/project")
	runes := []rune(label)
	if len(runes) > workspaceBoardLabelLimit {
		t.Fatalf("workspace label length = %d, want at most %d",
			len(runes), workspaceBoardLabelLimit)
	}
	if !strings.HasSuffix(label, "project") {
		t.Fatalf("workspace label = %q, want the directory name preserved", label)
	}
}

func TestExplicitWorkspaceExpandsHomeAndHumanizesMissingPath(t *testing.T) {
	home := t.TempDir()
	project := filepath.Join(home, "repo")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	gotHome, err := explicitWorkspace("~")
	if err != nil || gotHome != resolveWorkspacePath(home) {
		t.Fatalf("explicitWorkspace(~) = %q, %v; want %q", gotHome, err, resolveWorkspacePath(home))
	}
	gotProject, err := explicitWorkspace("~/repo")
	if err != nil || gotProject != resolveWorkspacePath(project) {
		t.Fatalf("explicitWorkspace(~/repo) = %q, %v; want %q", gotProject, err, resolveWorkspacePath(project))
	}

	missing := filepath.Join(home, "does-not-exist")
	_, err = explicitWorkspace(missing)
	if err == nil || !strings.Contains(err.Error(), "does not exist") || strings.Contains(err.Error(), "stat ") {
		t.Fatalf("missing workspace error = %v, want clean 'does not exist' message", err)
	}
}
