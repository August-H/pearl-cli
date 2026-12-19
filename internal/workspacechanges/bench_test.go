package workspacechanges

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// benchRepoFiles creates a deterministic nested directory tree of n realistic
// source files with fixed timestamps in the past.
func benchRepoFiles(b *testing.B, dir string, n int, initGit bool) {
	b.Helper()
	// Fixed timestamp well in the past so unchanged re-capture benchmarks test
	// steady-state repos rather than same-millisecond writes.
	mtime := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)

	const dirsPerLevel = 10
	createdDirs := make(map[string]struct{}, 128)
	var contentBuf strings.Builder
	contentBuf.Grow(1200)

	for i := range n {
		pkg := i % dirsPerLevel
		sub := (i / dirsPerLevel) % dirsPerLevel
		relDir := filepath.Join(fmt.Sprintf("pkg%02d", pkg), fmt.Sprintf("sub%02d", sub))
		fullDir := filepath.Join(dir, relDir)
		if _, ok := createdDirs[relDir]; !ok {
			if err := os.MkdirAll(fullDir, 0o755); err != nil {
				b.Fatal(err)
			}
			createdDirs[relDir] = struct{}{}
		}
		contentBuf.Reset()
		fmt.Fprintf(&contentBuf, "package sub%02d\n\n// File %05d deterministic fixture.\n", sub, i)
		for line := range 24 {
			fmt.Fprintf(&contentBuf, "const item_%05d_%02d = \"value-%05d-%02d-payload-padding-for-realistic-size\"\n", i, line, i, line)
		}
		filePath := filepath.Join(fullDir, fmt.Sprintf("file_%05d.go", i))
		if err := os.WriteFile(filePath, []byte(contentBuf.String()), 0o644); err != nil {
			b.Fatal(err)
		}
		if err := os.Chtimes(filePath, mtime, mtime); err != nil {
			b.Fatal(err)
		}
	}

	if initGit {
		if _, err := exec.LookPath("git"); err != nil {
			b.Skip("git unavailable")
		}
		for _, args := range [][]string{
			{"init", "-q"},
			{"add", "-A"},
		} {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				b.Fatalf("git %v: %s (%v)", args, out, err)
			}
		}
	}
}

func benchFilePair(numLines int, editEvery int, editSpan int) (string, string) {
	var before, after strings.Builder
	before.Grow(numLines * 64)
	after.Grow(numLines * 64)

	for i := range numLines {
		// Mix realistic Go-like lines: unique function headers, comments, and
		// repeated structural lines (braces, returns, blank lines).
		var line string
		switch i % 10 {
		case 0:
			line = fmt.Sprintf("func handleRecord_%05d(ctx context.Context, id int) error {\n", i)
		case 1:
			line = "\tif ctx.Err() != nil {\n"
		case 2:
			line = "\t\treturn ctx.Err()\n"
		case 3:
			line = "\t}\n"
		case 4:
			line = fmt.Sprintf("\tvalue := computeMetric(%d, %d)\n", i, (i*31)%997)
		case 5:
			line = "\tif value < 0 {\n"
		case 6:
			line = fmt.Sprintf("\t\treturn fmt.Errorf(\"invalid metric at line %d: %%d\", value)\n", i)
		case 7:
			line = "\t}\n"
		case 8:
			line = "\treturn nil\n"
		default:
			line = "}\n\n"
		}
		before.WriteString(line)

		// Apply deterministic scattered edits away from very start/end.
		if editEvery > 0 && i >= 20 && i < numLines-20 && (i-20)%editEvery < editSpan {
			switch ((i - 20) / editEvery) % 3 {
			case 0: // modify line
				fmt.Fprintf(&after, "\t// updated at line %d\n\tvalue := computeMetricV2(%d, %d)\n", i, i, (i*37)%997)
			case 1: // delete line
				// omit line
			case 2: // insert extra line before original
				fmt.Fprintf(&after, "\ttraceCheckpoint(%d)\n", i)
				after.WriteString(line)
			}
		} else {
			after.WriteString(line)
		}
	}
	return before.String(), after.String()
}

func diffQualityStats(diff string) (diffLines, hunks int) {
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			hunks++
		} else if (strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++ ")) ||
			(strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "--- ")) {
			diffLines++
		}
	}
	return diffLines, hunks
}

func BenchmarkCaptureCold(b *testing.B) {
	cases := []struct {
		name    string
		files   int
		initGit bool
	}{
		{"git_1k", 1000, true},
		{"git_5k", 5000, true},
		{"nogit_1k", 1000, false},
		{"nogit_5k", 5000, false},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			dir := b.TempDir()
			benchRepoFiles(b, dir, tc.files, tc.initGit)
			ctx := context.Background()

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				snap, err := Capture(ctx, dir, nil)
				if err != nil {
					b.Fatal(err)
				}
				if len(snap.Files) != tc.files {
					b.Fatalf("got %d files, want %d", len(snap.Files), tc.files)
				}
			}
		})
	}
}

func BenchmarkCaptureUnchanged(b *testing.B) {
	cases := []struct {
		name    string
		files   int
		initGit bool
	}{
		{"git_1k", 1000, true},
		{"git_5k", 5000, true},
		{"nogit_5k", 5000, false},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			dir := b.TempDir()
			benchRepoFiles(b, dir, tc.files, tc.initGit)
			ctx := context.Background()
			prev, err := Capture(ctx, dir, nil)
			if err != nil {
				b.Fatal(err)
			}
			if len(prev.Files) != tc.files {
				b.Fatalf("got %d files, want %d", len(prev.Files), tc.files)
			}
			// Simulate a steady-state repo captured well after file creation
			// so POSIX ctime is also outside the 2s racy-git safety window.
			prev.CapturedAtUnixNano = time.Now().Add(5 * time.Second).UnixNano()

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				snap, err := Capture(ctx, dir, &prev)
				if err != nil {
					b.Fatal(err)
				}
				if len(snap.Files) != tc.files {
					b.Fatalf("got %d files, want %d", len(snap.Files), tc.files)
				}
			}
		})
	}
}

// A persisted baseline can lack stat-cache metadata, forcing every file to
// be read and verified again while the baseline is still live.
func BenchmarkCaptureRevalidated(b *testing.B) {
	dir := b.TempDir()
	content := []byte(strings.Repeat("x", maxFileBytes))
	const files = maxSnapshotBytes / maxFileBytes
	for i := range files {
		sub := filepath.Join(dir, fmt.Sprintf("pkg%02d", i%maxWorkers))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("file%d", i)), content, 0o644); err != nil {
			b.Fatal(err)
		}
	}
	ctx := context.Background()
	prev, err := Capture(ctx, dir, nil)
	if err != nil {
		b.Fatal(err)
	}
	prev.CapturedAtUnixNano = 0
	b.ReportAllocs()
	for b.Loop() {
		snap, err := Capture(ctx, dir, &prev)
		if err != nil || len(snap.Files) != files {
			b.Fatalf("capture returned %d files, err %v", len(snap.Files), err)
		}
	}
}

func BenchmarkCompareLarge(b *testing.B) {
	const files = maxSnapshotBytes / maxFileBytes
	before := Snapshot{Files: make(map[string]File, files)}
	after := Snapshot{Files: make(map[string]File, files)}
	oldText := strings.Repeat("a", maxFileBytes)
	newText := strings.Repeat("b", maxFileBytes)
	for i := range files {
		name := fmt.Sprintf("file%02d.txt", i)
		before.Files[name] = File{Hash: "old", Text: oldText, Size: maxFileBytes}
		after.Files[name] = File{Hash: "new", Text: newText, Size: maxFileBytes}
	}
	for _, tc := range []struct {
		name   string
		before Snapshot
	}{
		{"created", Snapshot{}},
		{"modified", before},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				report := Compare(tc.before, after)
				if len(report.Changes) != files || len(report.Changes[files-1].Diff) != 64<<10 {
					b.Fatal("unexpected diff coverage")
				}
			}
		})
	}
}

func BenchmarkCompare(b *testing.B) {
	b.Run("unchanged_5k", func(b *testing.B) {
		dir := b.TempDir()
		benchRepoFiles(b, dir, 5000, false)
		snap, err := Capture(context.Background(), dir, nil)
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			report := Compare(snap, snap)
			if len(report.Changes) != 0 {
				b.Fatalf("unexpected changes: %d", len(report.Changes))
			}
		}
	})

	b.Run("few_changes_5k", func(b *testing.B) {
		dir := b.TempDir()
		benchRepoFiles(b, dir, 5000, false)
		before, err := Capture(context.Background(), dir, nil)
		if err != nil {
			b.Fatal(err)
		}
		after := Snapshot{Files: make(map[string]File, len(before.Files))}
		for k, v := range before.Files {
			after.Files[k] = v
		}
		// Mutate 5 files deterministically.
		for i := range 5 {
			key := fmt.Sprintf("pkg%02d/sub00/file_%05d.go", i, i)
			f := after.Files[key]
			f.Text = strings.Replace(f.Text, "item_", "changed_", 1)
			f.Hash = fmt.Sprintf("changed-%d", i)
			f.Size = int64(len(f.Text))
			after.Files[key] = f
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			report := Compare(before, after)
			if len(report.Changes) != 5 {
				b.Fatalf("got %d changes, want 5", len(report.Changes))
			}
		}
	})
}

func BenchmarkUnifiedDiff(b *testing.B) {
	cases := []struct {
		name      string
		lines     int
		editEvery int
		editSpan  int
	}{
		{"lines_800_scattered", 800, 120, 1},
		{"lines_2k_scattered", 2000, 200, 2},
		{"lines_2k_dense", 2000, 25, 2},
		{"lines_10k_scattered", 10000, 400, 2},
		{"lines_10k_single_edit", 10000, 10000, 2},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			before, after := benchFilePair(tc.lines, tc.editEvery, tc.editSpan)
			var lastDiff string
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				lastDiff = unifiedDiff("pkg/service.go", before, after, true, true)
			}
			b.StopTimer()
			if lastDiff == "" {
				b.Fatal("expected non-empty diff")
			}
			diffLines, hunks := diffQualityStats(lastDiff)
			b.ReportMetric(float64(len(lastDiff)), "diff-B/op")
			b.ReportMetric(float64(diffLines), "diff-lines/op")
			b.ReportMetric(float64(hunks), "hunks/op")
		})
	}
}
