package worktree

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/August-H/pearl-cli/internal/workspacepath"
)

func workspaceCanonical(path string) string { return workspacepath.CanonicalPath(path) }

func TestConflictExcerptsRefuseLinksEscapesAndHugeFiles(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("TOP SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ok.txt"), []byte("<<<<<<< ours\nok\n=======\nother\n>>>>>>> theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, maxConflictReadBytes+1)
	for i := range big {
		big[i] = 'x'
	}
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "config"), []byte("[core]\nSECRETCONFIG\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	files := []string{"../" + filepath.Base(filepath.Dir(outside)) + "/secret.txt", ".git/config", "big.txt", "ok.txt", "missing.txt"}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(outside, filepath.Join(dir, "link.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, "real"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Dir(outside), filepath.Join(dir, "linkdir")); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(outside, filepath.Join(dir, "hard.txt")); err == nil {
			files = append(files, "hard.txt")
		}
		files = append(files, "link.txt", "linkdir/secret.txt")
	}
	excerpts := readConflictExcerpts(dir, files)
	if strings.Contains(excerpts, "TOP SECRET") || strings.Contains(excerpts, "SECRETCONFIG") {
		t.Fatalf("excerpts leaked protected or outside content:\n%s", excerpts)
	}
	if !strings.Contains(excerpts, "=== ok.txt ===") || !strings.Contains(excerpts, "<<<<<<< ours") {
		t.Fatalf("excerpts missing ok.txt:\n%s", excerpts)
	}
	if strings.Count(excerpts, "x") > maxFileExcerptBytes+64 {
		t.Fatal("huge file excerpt was not bounded")
	}
	if len(excerpts) > maxConflictExcerptBytes+4096 {
		t.Fatalf("excerpts exceed budget: %d bytes", len(excerpts))
	}
}
