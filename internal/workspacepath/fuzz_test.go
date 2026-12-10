package workspacepath

import (
	"path/filepath"
	"strings"
	"testing"
)

func FuzzResolveContainment(f *testing.F) {
	f.Add("main.go")
	f.Add("nested/dir/file.txt")
	f.Add("../outside")
	f.Add("a/b/../../../outside")
	f.Add(".git/config")
	f.Add("sub/.git/HEAD")
	f.Add(".env")
	f.Add(".env.local")
	f.Add("/etc/passwd")
	f.Add("C:\\Windows\\System32")
	f.Add("file\x00.txt")
	f.Add("   ")

	root := f.TempDir()
	canonicalRoot, err := Canonical(root)
	if err != nil {
		f.Fatal(err)
	}

	f.Fuzz(func(t *testing.T, input string) {
		if len(input) > 4096 {
			return
		}
		resolved, err := Resolve(root, input)
		if err != nil {
			return
		}
		if !Contains(canonicalRoot, resolved) {
			t.Fatalf("Resolve(%q) escaped root %q -> %q", input, canonicalRoot, resolved)
		}
		rel, err := filepath.Rel(canonicalRoot, resolved)
		if err != nil {
			t.Fatalf("Rel(%q, %q) failed: %v", canonicalRoot, resolved, err)
		}
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			if Protected(part) {
				t.Fatalf("Resolve(%q) allowed protected segment %q in %q", input, part, resolved)
			}
		}
	})
}
