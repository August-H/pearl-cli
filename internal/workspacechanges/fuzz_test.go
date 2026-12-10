package workspacechanges

import (
	"strings"
	"testing"
)

func FuzzUnifiedDiff(f *testing.F) {
	f.Add("file.txt", "first\nold\nlast\n", "first\nnew\nlast\n", true, true)
	f.Add("new.txt", "", "hello\n", false, true)
	f.Add("gone.txt", "old\n", "", true, false)
	f.Add("no-newline.txt", "before", "after", true, true)
	f.Add("crlf.txt", "a\r\nb\r\n", "a\r\nc\r\n", true, true)
	f.Add("path with spaces.go", "x\n", "y\n", true, true)
	f.Add("tricky\n+++ forged\nname", "a\n", "b\n", true, true)
	f.Add("same.txt", "identical\n", "identical\n", true, true)

	f.Fuzz(func(t *testing.T, name, before, after string, had, has bool) {
		if len(before) > 64<<10 || len(after) > 64<<10 || len(name) > 1024 {
			return
		}
		diff := unifiedDiff(name, before, after, had, has)
		if before == after {
			if diff != "" {
				t.Fatalf("expected empty diff when before == after, got %q", diff)
			}
			return
		}
		if !strings.HasPrefix(diff, "--- ") {
			t.Fatalf("diff missing --- header: %q", diff)
		}
		lines := strings.Split(diff, "\n")
		if len(lines) < 3 || !strings.HasPrefix(lines[1], "+++ ") {
			t.Fatalf("diff missing +++ header on second line: %q", diff)
		}
		if !strings.Contains(diff, "\n@@ ") {
			t.Fatalf("diff missing hunk header: %q", diff)
		}
	})
}
