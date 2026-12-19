package workspacechanges

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"
)

func TestRevalidatedSnapshotSharesOnlyIdenticalText(t *testing.T) {
	dir := t.TempDir()
	body := strings.Repeat("a", 128<<10)
	writeFile(t, dir, "same", body)
	writeFile(t, dir, "changed", body)
	before := capture(t, dir, nil)
	before.CapturedAtUnixNano = 0 // No stat-cache shortcut for a restored baseline.
	same := before.Files["same"]
	before.Files["same"] = File{Text: same.Text, Hash: "stale"}
	writeFile(t, dir, "changed", "b"+body[1:])
	after := capture(t, dir, &before)
	got := after.Files["same"]
	if got.Hash != same.Hash || got.Size != same.Size || unsafe.StringData(got.Text) != unsafe.StringData(same.Text) {
		t.Fatal("expected freshly verified metadata and shared immutable text")
	}
	if after.Files["changed"].Text != "b"+body[1:] || before.Files["changed"].Text != body {
		t.Fatal("same-size edit was missed or mutated the baseline")
	}
}

func TestRacyImmediateEditSameSizeDetected(t *testing.T) {
	for _, initGit := range []bool{false, true} {
		name := "nogit"
		if initGit {
			name = "git"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if initGit {
				git(t, dir, "init", "-q")
			}
			writeFile(t, dir, "a.txt", "aaaa\n")
			if initGit {
				git(t, dir, "add", "a.txt")
			}
			before := capture(t, dir, nil)
			if before.Files["a.txt"].Text != "aaaa\n" {
				t.Fatalf("unexpected initial text: %q", before.Files["a.txt"].Text)
			}

			// Immediately overwrite with identical length within the same millisecond.
			writeFile(t, dir, "a.txt", "bbbb\n")
			after := capture(t, dir, &before)
			if after.Files["a.txt"].Text != "bbbb\n" {
				t.Fatalf("racy same-size immediate edit was missed: got %q, want %q", after.Files["a.txt"].Text, "bbbb\n")
			}
			report := Compare(before, after)
			if len(report.Changes) != 1 || report.Changes[0].Path != "a.txt" || report.Changes[0].Action != "modified" {
				t.Fatalf("expected modified change for a.txt, got %+v", report.Changes)
			}
		})
	}
}

func TestUnchangedStatCacheReuseAndBackdatedEditDetection(t *testing.T) {
	past := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)

	for _, initGit := range []bool{false, true} {
		name := "nogit"
		if initGit {
			name = "git"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if initGit {
				git(t, dir, "init", "-q")
			}
			writeFile(t, dir, "pkg/cached.txt", "original content\n")
			filePath := filepath.Join(dir, "pkg", "cached.txt")
			if err := os.Chtimes(filePath, past, past); err != nil {
				t.Fatal(err)
			}
			if initGit {
				git(t, dir, "add", "pkg/cached.txt")
			}

			before := capture(t, dir, nil)
			if before.CapturedAtUnixNano == 0 {
				t.Fatal("expected CapturedAtUnixNano to be populated")
			}
			prevFile := before.Files["pkg/cached.txt"]
			if prevFile.ModTimeUnixNano == 0 {
				t.Fatal("expected ModTimeUnixNano to be populated")
			}

			// Sentinel: inject a custom Text into prevFile and simulate a steady-state
			// baseline (>2s after creation so both mtime and ctime are outside the
			// racy-git window) to prove stat-cache reuse skips disk reads when metadata matches.
			sentinel := Snapshot{
				Files:              map[string]File{"pkg/cached.txt": prevFile},
				CapturedAtUnixNano: time.Now().Add(5 * time.Second).UnixNano(),
			}
			f := sentinel.Files["pkg/cached.txt"]
			f.Text = "CACHED-SENTINEL"
			sentinel.Files["pkg/cached.txt"] = f

			reused := capture(t, dir, &sentinel)
			if reused.Files["pkg/cached.txt"].Text != "CACHED-SENTINEL" {
				t.Fatalf("expected stat-cache reuse, got %q", reused.Files["pkg/cached.txt"].Text)
			}

			// Immediate backdated-mtime edit WITHOUT any sleep (within the same tick
			// as before.CapturedAtUnixNano): because ctime is inside the racy window,
			// the stat cache MUST NOT falsely reuse even if mtime is restored to past!
			if runtime.GOOS != "windows" {
				racySentinel := Snapshot{
					Files:              map[string]File{"pkg/cached.txt": f},
					CapturedAtUnixNano: before.CapturedAtUnixNano,
				}
				writeFile(t, dir, "pkg/cached.txt", "modified content\n")
				if err := os.Chtimes(filePath, past, past); err != nil {
					t.Fatal(err)
				}
				afterImmediateBackdate := capture(t, dir, &racySentinel)
				if afterImmediateBackdate.Files["pkg/cached.txt"].Text != "modified content\n" {
					t.Fatalf("immediate backdated mtime edit was missed: got %q", afterImmediateBackdate.Files["pkg/cached.txt"].Text)
				}

				// Even against a steady-state sentinel whose ctime was recorded earlier,
				// overwriting changes ctime so the edit is still detected.
				time.Sleep(15 * time.Millisecond)
				writeFile(t, dir, "pkg/cached.txt", "modified again!!\n")
				if err := os.Chtimes(filePath, past, past); err != nil {
					t.Fatal(err)
				}
				afterBackdate := capture(t, dir, &sentinel)
				if afterBackdate.Files["pkg/cached.txt"].Text != "modified again!!\n" {
					t.Fatalf("steady-state backdated mtime edit was not detected: got %q", afterBackdate.Files["pkg/cached.txt"].Text)
				}
			}

			// Legacy / synthetic previous snapshot without CapturedAtUnixNano must never falsely reuse.
			legacy := Snapshot{
				Files: map[string]File{
					"pkg/cached.txt": {
						Hash: prevFile.Hash,
						Text: "LEGACY-SENTINEL",
						Mode: prevFile.Mode,
						Size: prevFile.Size,
					},
				},
			}
			fromLegacy := capture(t, dir, &legacy)
			if fromLegacy.Files["pkg/cached.txt"].Text == "LEGACY-SENTINEL" {
				t.Fatal("legacy snapshot without CapturedAtUnixNano must not reuse cached text")
			}

			// JSON round-trip compatibility: marshaled/unmarshaled snapshot stays valid and reusable.
			raw, err := json.Marshal(before)
			if err != nil {
				t.Fatal(err)
			}
			var decoded Snapshot
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			afterJSON := capture(t, dir, &decoded)
			if afterJSON.Files["pkg/cached.txt"].Hash == "" {
				t.Fatal("expected valid hash after JSON round-trip capture")
			}
		})
	}
}

func TestTraversalRejectsSymlinksHardlinksProtectedAndSpecials(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink/hardlink/FIFO test requires unix")
	}
	outside := t.TempDir()
	writeFile(t, outside, "secret.txt", "outside secret\n")
	writeFile(t, outside, "dir/nested.txt", "nested outside\n")

	for _, initGit := range []bool{false, true} {
		name := "nogit"
		if initGit {
			name = "git"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, "sub/ok.txt", "inside\n")
			writeFile(t, dir, ".env", "SECRET=1\n")
			writeFile(t, dir, ".env.production", "SECRET=2\n")
			writeFile(t, dir, ".claude/settings.json", "{}\n")
			writeFile(t, dir, ".mcp.json", "{}\n")
			writeFile(t, dir, "sub/.env.local", "SECRET=3\n")

			if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "sub", "filelink.txt")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(outside, "dir"), filepath.Join(dir, "dirlink")); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "sub", "hardlink.txt")); err != nil {
				t.Fatal(err)
			}

			if initGit {
				git(t, dir, "init", "-q")
				git(t, dir, "add", "-A")
			}

			// Include sneaky paths in previous to test path-list validation too.
			prev := &Snapshot{
				Files: map[string]File{
					"../outside.txt":      {Text: "escape"},
					"dirlink/nested.txt":  {Text: "via-link"},
					".git/config":         {Text: "git-config"},
					".env":                {Text: "env"},
					"sub/filelink.txt":    {Text: "symlink"},
					"sub/nonexistent.txt": {Text: "gone"},
				},
			}

			snap := capture(t, dir, prev)
			if snap.Files["sub/ok.txt"].Text != "inside\n" {
				t.Fatalf("expected sub/ok.txt to be captured, got %+v", snap.Files["sub/ok.txt"])
			}
			for _, forbidden := range []string{
				"../outside.txt",
				"dirlink/nested.txt",
				".git/config",
				".env",
				".env.production",
				".claude/settings.json",
				".mcp.json",
				"sub/.env.local",
				"sub/filelink.txt",
				"sub/nonexistent.txt",
			} {
				if _, ok := snap.Files[forbidden]; ok {
					t.Fatalf("forbidden or missing path captured: %s", forbidden)
				}
			}

			hl, ok := snap.Files["sub/hardlink.txt"]
			if !ok {
				t.Fatal("expected hardlink entry with omission note")
			}
			if hl.Omitted != omitHardLinked || hl.Text != "" || hl.Hash != "" {
				t.Fatalf("unexpected hardlink entry: %+v", hl)
			}
			foundNote := false
			for _, note := range snap.Notes {
				if note == "sub/hardlink.txt: "+omitHardLinked {
					foundNote = true
				}
			}
			if !foundNote {
				t.Fatalf("missing hardlink note in %v", snap.Notes)
			}
		})
	}
}

func TestSnapshot32MiBBudgetDeterminismWithConcurrentWorkers(t *testing.T) {
	// Create 45 files of 900 KiB each (~39.5 MiB total > 32 MiB limit) across
	// multiple directories so concurrent workers process them out of order.
	// 32 MiB / 900 KiB = 36 full files (32,400 KiB = 33,177,600 bytes <= 33,554,432),
	// leaving 376,832 bytes remaining: file #36..#43 (900 KiB each) must be omitted,
	// while a small trailing file "zz/tiny.txt" (100 bytes) MUST still be captured!
	payload := strings.Repeat("a", 900<<10)
	tiny := strings.Repeat("z", 100)

	for _, initGit := range []bool{false, true} {
		name := "nogit"
		if initGit {
			name = "git"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for i := range 44 {
				rel := fmt.Sprintf("d%02d/file_%02d.txt", i%8, i)
				writeFile(t, dir, rel, payload)
			}
			writeFile(t, dir, "zz/tiny.txt", tiny)
			if initGit {
				git(t, dir, "init", "-q")
				git(t, dir, "add", "-A")
			}

			first := capture(t, dir, nil)

			// Verify exact total captured bytes <= 32 MiB and exact count of omitted files.
			capturedBytes := 0
			omittedCount := 0
			for _, f := range first.Files {
				if f.Omitted == "" {
					capturedBytes += len(f.Text)
				} else {
					omittedCount++
				}
			}
			if capturedBytes > maxSnapshotBytes {
				t.Fatalf("capturedBytes = %d > maxSnapshotBytes (%d)", capturedBytes, maxSnapshotBytes)
			}
			if omittedCount != 8 {
				t.Fatalf("omittedCount = %d, want 8", omittedCount)
			}
			if first.Files["zz/tiny.txt"].Text != tiny || first.Files["zz/tiny.txt"].Omitted != "" {
				t.Fatalf("expected small trailing file to fit in remaining budget, got %+v", first.Files["zz/tiny.txt"])
			}
			if len(first.Notes) != 8 {
				t.Fatalf("len(notes) = %d, want 8: %v", len(first.Notes), first.Notes)
			}
			// Verify notes are strictly sorted.
			for i := 1; i < len(first.Notes); i++ {
				if first.Notes[i] <= first.Notes[i-1] {
					t.Fatalf("notes not strictly sorted: %v", first.Notes)
				}
			}

			// Re-run several times to verify 100% determinism across concurrent worker schedules.
			for run := range 4 {
				next := capture(t, dir, nil)
				if !reflect.DeepEqual(first.Notes, next.Notes) {
					t.Fatalf("run %d: non-deterministic notes:\nfirst=%v\nnext=%v", run, first.Notes, next.Notes)
				}
				if len(first.Files) != len(next.Files) {
					t.Fatalf("run %d: file count mismatch: %d vs %d", run, len(first.Files), len(next.Files))
				}
				for k, f1 := range first.Files {
					f2, ok := next.Files[k]
					if !ok || f1.Hash != f2.Hash || f1.Omitted != f2.Omitted || f1.Size != f2.Size {
						t.Fatalf("run %d: mismatch for %s: %+v vs %+v", run, k, f1, f2)
					}
				}
			}
		})
	}
}

func TestHasGitAncestorDetectsSubdirAndWorktreeGitFile(t *testing.T) {
	// Non-git directory.
	plain := t.TempDir()
	if hasGitAncestor(plain) {
		t.Fatalf("expected hasGitAncestor(%q) == false", plain)
	}

	// Subdirectory inside a git repo.
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	sub := filepath.Join(repo, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if !hasGitAncestor(sub) {
		t.Fatalf("expected hasGitAncestor(%q) == true for git subdir", sub)
	}

	// Worktree / submodule style where .git is a regular file.
	wt := t.TempDir()
	writeFile(t, wt, ".git", "gitdir: /tmp/fake-gitdir\n")
	if !hasGitAncestor(wt) {
		t.Fatalf("expected hasGitAncestor(%q) == true for .git file", wt)
	}
}

func TestFlatLargeDirectoryChunking(t *testing.T) {
	for _, initGit := range []bool{false, true} {
		name := "nogit"
		if initGit {
			name = "git"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			const n = 300 // > fileChunkSize (128)
			for i := range n {
				writeFile(t, dir, fmt.Sprintf("f_%03d.txt", i), fmt.Sprintf("content %d\n", i))
			}
			if initGit {
				git(t, dir, "init", "-q")
				git(t, dir, "add", "-A")
			}
			snap := capture(t, dir, nil)
			if len(snap.Files) != n {
				t.Fatalf("got %d files, want %d", len(snap.Files), n)
			}
			if snap.Files["f_299.txt"].Text != "content 299\n" {
				t.Fatalf("unexpected content: %q", snap.Files["f_299.txt"].Text)
			}
		})
	}
}

func TestCompareCorrectness(t *testing.T) {
	before := Snapshot{
		Files: map[string]File{
			"unchanged.txt": {Hash: "h1", Text: "same\n", Mode: 0o644, Size: 5},
			"modified.txt":  {Hash: "h2", Text: "old\n", Mode: 0o644, Size: 4},
			"deleted.txt":   {Hash: "h3", Text: "bye\n", Mode: 0o644, Size: 4},
			"chmod.txt":     {Hash: "h4", Text: "run\n", Mode: 0o644, Size: 4},
			"bin.dat":       {Hash: "h5", Binary: true, Mode: 0o644, Size: 4},
			"big.txt":       {Omitted: omitExceedsFileLimit, Mode: 0o644, Size: maxFileBytes + 1},
		},
		Notes: []string{"note-a", "note-b"},
	}
	after := Snapshot{
		Files: map[string]File{
			"unchanged.txt": {Hash: "h1", Text: "same\n", Mode: 0o644, Size: 5},
			"modified.txt":  {Hash: "h2b", Text: "new\n", Mode: 0o644, Size: 4},
			"created.txt":   {Hash: "h6", Text: "hello\n", Mode: 0o644, Size: 6},
			"chmod.txt":     {Hash: "h4", Text: "run\n", Mode: 0o755, Size: 4},
			"bin.dat":       {Hash: "h5b", Binary: true, Mode: 0o644, Size: 8},
			"big.txt":       {Omitted: omitExceedsFileLimit, Mode: 0o644, Size: maxFileBytes + 2},
		},
		Notes: []string{"note-b", "note-c"},
	}

	report := Compare(before, after)
	wantNotes := []string{"note-a", "note-b", "note-c"}
	if !reflect.DeepEqual(report.Notes, wantNotes) {
		t.Fatalf("notes = %v, want %v", report.Notes, wantNotes)
	}

	wantOrder := []string{"big.txt", "bin.dat", "chmod.txt", "created.txt", "deleted.txt", "modified.txt"}
	if len(report.Changes) != len(wantOrder) {
		t.Fatalf("got %d changes (%+v), want %d", len(report.Changes), report.Changes, len(wantOrder))
	}
	byPath := make(map[string]Change, len(report.Changes))
	for i, ch := range report.Changes {
		if ch.Path != wantOrder[i] {
			t.Fatalf("change[%d].Path = %q, want %q", i, ch.Path, wantOrder[i])
		}
		byPath[ch.Path] = ch
	}

	if byPath["created.txt"].Action != "created" || !strings.Contains(byPath["created.txt"].Diff, "+hello\n") {
		t.Fatalf("created change = %+v", byPath["created.txt"])
	}
	if byPath["deleted.txt"].Action != "deleted" || !strings.Contains(byPath["deleted.txt"].Diff, "-bye\n") {
		t.Fatalf("deleted change = %+v", byPath["deleted.txt"])
	}
	if byPath["modified.txt"].Action != "modified" || !strings.Contains(byPath["modified.txt"].Diff, "-old\n+new\n") {
		t.Fatalf("modified change = %+v", byPath["modified.txt"])
	}
	if byPath["chmod.txt"].Action != "modified" || byPath["chmod.txt"].Diff != "" || !strings.Contains(byPath["chmod.txt"].Note, "0644 -> 0755") {
		t.Fatalf("chmod change = %+v", byPath["chmod.txt"])
	}
	if !strings.Contains(byPath["bin.dat"].Note, "Binary") || byPath["bin.dat"].Diff != "" {
		t.Fatalf("binary change = %+v", byPath["bin.dat"])
	}
	if !strings.Contains(byPath["big.txt"].Note, "Contents unavailable") || byPath["big.txt"].Diff != "" {
		t.Fatalf("omitted change = %+v", byPath["big.txt"])
	}

	// Identical snapshots return non-nil empty Changes slice and nil Notes.
	empty := Compare(Snapshot{Files: before.Files}, Snapshot{Files: before.Files})
	if empty.Changes == nil || len(empty.Changes) != 0 || empty.Notes != nil {
		t.Fatalf("empty report = %#v", empty)
	}
}

func TestNonGitIgnoreRulesAndPreviousPreservation(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, ".gitignore", "# comment\n!keep.log\n*.log\n/rootonly.txt\nsub/ignored.txt\nonlydir/\n")
	writeFile(t, dir, ".pearlignore", "secret/\n*.tmp\n")
	writeFile(t, dir, "keep.txt", "ok\n")
	writeFile(t, dir, "debug.log", "ignored\n")
	writeFile(t, dir, "rootonly.txt", "ignored\n")
	writeFile(t, dir, "sub/rootonly.txt", "ignored-by-basename-match\n")
	writeFile(t, dir, "sub/ignored.txt", "ignored-by-slash\n")
	writeFile(t, dir, "sub/kept.txt", "kept\n")
	writeFile(t, dir, "onlydir/inside.txt", "ignored-dir\n")
	writeFile(t, dir, "secret/key.txt", "ignored-pearl\n")
	writeFile(t, dir, "temp.tmp", "ignored-tmp\n")
	writeFile(t, dir, "node_modules/pkg/index.js", "default-ignored\n")
	writeFile(t, dir, "dist/bundle.js", "default-ignored\n")

	before := capture(t, dir, nil)
	for _, want := range []string{".gitignore", ".pearlignore", "keep.txt", "sub/kept.txt"} {
		if _, ok := before.Files[want]; !ok {
			t.Fatalf("missing expected file %s in %v", want, before.Files)
		}
	}
	for _, excluded := range []string{
		"debug.log",
		"rootonly.txt",
		"sub/rootonly.txt",
		"sub/ignored.txt",
		"onlydir/inside.txt",
		"secret/key.txt",
		"temp.tmp",
		"node_modules/pkg/index.js",
		"dist/bundle.js",
	} {
		if _, ok := before.Files[excluded]; ok {
			t.Fatalf("unexpectedly captured excluded file %s", excluded)
		}
	}

	// Now add sub/kept.txt to .pearlignore; capturing with previous must keep it.
	writeFile(t, dir, ".pearlignore", "secret/\n*.tmp\nsub/kept.txt\n")
	writeFile(t, dir, "sub/kept.txt", "updated\n")
	after := capture(t, dir, &before)
	if after.Files["sub/kept.txt"].Text != "updated\n" {
		t.Fatalf("previously captured file lost after ignore update: %+v", after.Files["sub/kept.txt"])
	}
}

func TestNonGitPreviousDeletionDoesNotDuplicateNotesOrDoubleCount(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", "keep\n")
	writeFile(t, dir, "gone.txt", "delete me\n")
	writeFile(t, dir, "large.bin", strings.Repeat("x", maxFileBytes+1))

	before := capture(t, dir, nil)
	if len(before.Notes) != 1 {
		t.Fatalf("before.Notes = %v, want 1 note", before.Notes)
	}
	if err := os.Remove(filepath.Join(dir, "gone.txt")); err != nil {
		t.Fatal(err)
	}

	after := capture(t, dir, &before)
	if _, ok := after.Files["gone.txt"]; ok {
		t.Fatal("deleted file still present")
	}
	if len(after.Notes) != 1 {
		t.Fatalf("after.Notes = %v, want exactly 1 note (no duplicates)", after.Notes)
	}
	if !strings.Contains(after.Notes[0], "large.bin") {
		t.Fatalf("unexpected note: %v", after.Notes)
	}
}

func TestBinaryStatCacheReuseAccountsForSnapshotBudget(t *testing.T) {
	past := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	binPayload := "\x00" + strings.Repeat("b", (900<<10)-1)
	for i := range 36 {
		rel := fmt.Sprintf("b%02d.bin", i)
		writeFile(t, dir, rel, binPayload)
		if err := os.Chtimes(filepath.Join(dir, rel), past, past); err != nil {
			t.Fatal(err)
		}
	}
	// 36 * 900 KiB = 32,400 KiB (376,832 bytes remaining); 37th 900 KiB file must be omitted.
	writeFile(t, dir, "z99.bin", binPayload)
	if err := os.Chtimes(filepath.Join(dir, "z99.bin"), past, past); err != nil {
		t.Fatal(err)
	}

	first := capture(t, dir, nil)
	if first.Files["z99.bin"].Omitted != omitSnapshotLimit {
		t.Fatalf("cold z99.bin = %+v, want snapshot limit omission", first.Files["z99.bin"])
	}
	first.CapturedAtUnixNano = time.Now().Add(5 * time.Second).UnixNano()

	second := capture(t, dir, &first)
	if second.Files["z99.bin"].Omitted != omitSnapshotLimit {
		t.Fatalf("cached z99.bin = %+v, want snapshot limit omission", second.Files["z99.bin"])
	}
	if !reflect.DeepEqual(first.Notes, second.Notes) {
		t.Fatalf("notes mismatch: cold=%v cached=%v", first.Notes, second.Notes)
	}
}

func TestAdversarialPreviousKeysAndFailedDirPrefix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires unix")
	}
	outside := t.TempDir()
	writeFile(t, outside, "a.txt", "outside\n")

	dir := t.TempDir()
	writeFile(t, dir, "dirlink2/a.txt", "valid sibling\n")
	if err := os.Symlink(outside, filepath.Join(dir, "dirlink")); err != nil {
		t.Fatal(err)
	}

	prev := &Snapshot{
		Files: map[string]File{
			"bad\x00name.txt": {Text: "nul"},
			"\u00a0":          {Text: "nbsp"},
			"   ":             {Text: "spaces"},
			"a//b.txt":        {Text: "double-slash"},
			"a/./b.txt":       {Text: "dot"},
			"a/../b.txt":      {Text: "dotdot"},
			"dirlink/a.txt":   {Text: "via-link"},
			"dirlink2/a.txt":  {Text: "old-sibling"},
		},
	}

	snap := capture(t, dir, prev)
	if snap.Files["dirlink2/a.txt"].Text != "valid sibling\n" {
		t.Fatalf("dirlink2/a.txt lost due to dirlink failedDir prefix: %+v", snap.Files)
	}
	for _, bad := range []string{"bad\x00name.txt", "\u00a0", "   ", "dirlink/a.txt"} {
		if _, ok := snap.Files[bad]; ok {
			t.Fatalf("adversarial key %q was captured", bad)
		}
	}
}

func TestNonGitPermissionDeniedNearBudgetReportsSnapshotLimit(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission bits not enforced")
	}
	dir := t.TempDir()
	payload := strings.Repeat("a", 900<<10)
	// 36 * 900 KiB = 32,400 KiB, leaving ~368 KiB remaining.
	for i := range 36 {
		writeFile(t, dir, fmt.Sprintf("a%02d.txt", i), payload)
	}
	// Trailing unreadable 900 KiB file exceeds remaining budget -> must report omitSnapshotLimit.
	writeFile(t, dir, "zz_locked.txt", payload)
	locked := filepath.Join(dir, "zz_locked.txt")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o600) })

	snap := capture(t, dir, nil)
	if got := snap.Files["zz_locked.txt"].Omitted; got != omitSnapshotLimit {
		t.Fatalf("zz_locked.txt omitted = %q, want %q", got, omitSnapshotLimit)
	}
}
