package workspacechanges

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func syntheticCodeFilePair(numLines, editEvery, editSpan int) (string, string) {
	var before, after strings.Builder
	before.Grow(numLines * 64)
	after.Grow(numLines * 64)

	for i := range numLines {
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

		if editEvery > 0 && i >= 20 && i < numLines-20 && (i-20)%editEvery < editSpan {
			switch ((i - 20) / editEvery) % 3 {
			case 0:
				fmt.Fprintf(&after, "\t// updated at line %d\n\tvalue := computeMetricV2(%d, %d)\n", i, i, (i*37)%997)
			case 1:
				// delete line
			case 2:
				fmt.Fprintf(&after, "\ttraceCheckpoint(%d)\n", i)
				after.WriteString(line)
			}
		} else {
			after.WriteString(line)
		}
	}
	return before.String(), after.String()
}

func countDiffStats(diff string) (changedLines, hunks int) {
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			hunks++
		} else if (strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++ ")) ||
			(strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "--- ")) {
			changedLines++
		}
	}
	return changedLines, hunks
}

func assertGitApplyRoundTrip(t *testing.T, name, before, after string, had, has bool) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.autocrlf")
	t.Setenv("GIT_CONFIG_VALUE_0", "true")

	diff := unifiedDiff(name, before, after, had, has)
	if before == after {
		if diff != "" {
			t.Fatalf("expected empty diff for identical content, got %q", diff)
		}
		return diff
	}
	if diff == "" {
		t.Fatalf("expected non-empty diff for %s", name)
	}

	dir := t.TempDir()
	git(t, dir, "init", "-q")
	if had {
		writeFile(t, dir, name, before)
	}
	cmd := exec.Command("git", "-c", "core.autocrlf=false", "apply", "--whitespace=nowarn", "-")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(diff)
	if output, err := cmd.CombinedOutput(); err != nil {
		preview := diff
		if len(preview) > 2000 {
			preview = preview[:2000] + "\n...<truncated>"
		}
		t.Fatalf("git apply failed for %s: %s (%v)\n%s", name, output, err, preview)
	}
	actual, err := os.ReadFile(filepath.Join(dir, name))
	if has {
		if err != nil || string(actual) != after {
			t.Fatalf("applied content mismatch for %s (err=%v, got len=%d want len=%d)", name, err, len(actual), len(after))
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("expected deleted file %s to not exist, got err=%v", name, err)
	}
	return diff
}

func TestUnifiedDiffQualityAndGitApplyLargeFiles(t *testing.T) {
	cases := []struct {
		name         string
		lines        int
		editEvery    int
		editSpan     int
		minHunks     int
		maxHunks     int
		maxDiffLines int
		maxDiffBytes int
	}{
		{
			name:         "800_scattered",
			lines:        800,
			editEvery:    120,
			editSpan:     1,
			minHunks:     6,
			maxHunks:     10,
			maxDiffLines: 30,
			maxDiffBytes: 2500,
		},
		{
			name:         "2k_scattered",
			lines:        2000,
			editEvery:    200,
			editSpan:     2,
			minHunks:     9,
			maxHunks:     15,
			maxDiffLines: 80,
			maxDiffBytes: 5000,
		},
		{
			name:         "2k_dense",
			lines:        2000,
			editEvery:    25,
			editSpan:     2,
			minHunks:     60,
			maxHunks:     90,
			maxDiffLines: 400,
			maxDiffBytes: 25000,
		},
		{
			name:         "10k_scattered",
			lines:        10000,
			editEvery:    400,
			editSpan:     2,
			minHunks:     20,
			maxHunks:     30,
			maxDiffLines: 200,
			maxDiffBytes: 10000,
		},
		{
			name:         "10k_single_edit",
			lines:        10000,
			editEvery:    10000,
			editSpan:     2,
			minHunks:     1,
			maxHunks:     1,
			maxDiffLines: 10,
			maxDiffBytes: 600,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before, after := syntheticCodeFilePair(tc.lines, tc.editEvery, tc.editSpan)
			diff := assertGitApplyRoundTrip(t, "pkg/service.go", before, after, true, true)
			diffLines, hunks := countDiffStats(diff)
			if hunks < tc.minHunks || hunks > tc.maxHunks {
				t.Fatalf("hunks = %d, want [%d, %d]", hunks, tc.minHunks, tc.maxHunks)
			}
			if diffLines > tc.maxDiffLines {
				t.Fatalf("diffLines = %d, want <= %d", diffLines, tc.maxDiffLines)
			}
			if len(diff) > tc.maxDiffBytes {
				t.Fatalf("diff bytes = %d, want <= %d", len(diff), tc.maxDiffBytes)
			}
		})
	}
}

func TestUnifiedDiffAlgorithmPathsApply(t *testing.T) {
	t.Run("moved_blocks_non_monotone_LIS", func(t *testing.T) {
		var blocks []string
		for i := range 20 {
			var b strings.Builder
			fmt.Fprintf(&b, "func block_%02d() int {\n", i)
			for j := range 12 {
				fmt.Fprintf(&b, "\tx%d := %d + %d\n", j, i, j)
			}
			b.WriteString("\treturn 0\n}\n\n")
			blocks = append(blocks, b.String())
		}
		before := strings.Join(blocks, "")
		// Swap blocks 3 and 15, and edit block 10.
		reordered := append([]string(nil), blocks...)
		reordered[3], reordered[15] = reordered[15], reordered[3]
		reordered[10] = strings.Replace(reordered[10], "return 0", "return 42", 1)
		after := strings.Join(reordered, "")

		diff := assertGitApplyRoundTrip(t, "moved.go", before, after, true, true)
		diffLines, _ := countDiffStats(diff)
		if diffLines > 100 {
			t.Fatalf("moved blocks diff too large: %d changed lines", diffLines)
		}
	})

	t.Run("duplicated_file_histogram_fallback", func(t *testing.T) {
		// Repeating the exact same 300-line file twice ensures zero unique lines
		// exist, exercising the low-frequency Histogram anchor fallback.
		unit, _ := syntheticCodeFilePair(300, 0, 0)
		before := unit + unit
		afterUnit1 := strings.Replace(unit, "computeMetric(44,", "computeMetricV2(44,", 1)
		afterUnit2 := strings.Replace(unit, "computeMetric(184,", "computeMetricV2(184,", 1)
		after := afterUnit1 + afterUnit2

		diff := assertGitApplyRoundTrip(t, "dup.go", before, after, true, true)
		diffLines, hunks := countDiffStats(diff)
		if hunks != 2 || diffLines != 4 {
			t.Fatalf("duplicated file: got hunks=%d diffLines=%d, want 2, 4", hunks, diffLines)
		}
	})

	t.Run("dense_edits_every_4_lines_patience_path", func(t *testing.T) {
		// Edits every 4 lines prevent >= 7-line byte resyncs, directly exercising
		// full Patience + Myers on the whole file.
		before, after := syntheticCodeFilePair(500, 4, 1)
		diff := assertGitApplyRoundTrip(t, "very_dense.go", before, after, true, true)
		diffLines, _ := countDiffStats(diff)
		if diffLines > 400 {
			t.Fatalf("very dense diff too large: %d changed lines", diffLines)
		}
	})

	t.Run("partial_resync_then_large_tail_refactor", func(t *testing.T) {
		// First 1200 lines have scattered edits (resynced), final 400 lines have
		// edits every 4 lines (falls back to Patience + Myers tail).
		headBefore, headAfter := syntheticCodeFilePair(1200, 200, 2)
		tailBefore, tailAfter := syntheticCodeFilePair(400, 4, 1)
		before := headBefore + tailBefore
		after := headAfter + tailAfter

		diff := assertGitApplyRoundTrip(t, "mixed_tail.go", before, after, true, true)
		diffLines, hunks := countDiffStats(diff)
		if hunks < 6 {
			t.Fatalf("expected >= 6 hunks in mixed resync+tail diff, got %d", hunks)
		}
		if diffLines > 450 {
			t.Fatalf("mixed resync+tail diff too large: %d changed lines", diffLines)
		}
	})

	t.Run("repeated_lines_small_and_linear_myers", func(t *testing.T) {
		// Alternating repeated lines shifted by 1 line (minimal edit distance 2).
		before := strings.Repeat("alpha\nbeta\n", 1000)
		after := strings.Repeat("beta\nalpha\n", 1000)
		diff := assertGitApplyRoundTrip(t, "shifted.txt", before, after, true, true)
		diffLines, _ := countDiffStats(diff)
		if diffLines != 2 {
			t.Fatalf("shifted alternating file: got %d changed lines, want 2", diffLines)
		}
	})

	t.Run("repetitive_blocks_moderate_edits_linear_myers", func(t *testing.T) {
		// Zero unique lines and > 128 edits exercises linear-space Myers.
		var before, after strings.Builder
		for i := range 600 {
			before.WriteString("common_a\ncommon_b\n")
			if i%3 == 0 {
				after.WriteString("common_a\ninserted\ncommon_b\n")
			} else {
				after.WriteString("common_a\ncommon_b\n")
			}
		}
		assertGitApplyRoundTrip(t, "linear_myers.txt", before.String(), after.String(), true, true)
	})

	t.Run("completely_different_large_files_bounded_fallback", func(t *testing.T) {
		var before, after strings.Builder
		for i := range 2500 {
			fmt.Fprintf(&before, "old_unique_line_%05d\n", i)
			fmt.Fprintf(&after, "new_unique_line_%05d\n", i)
		}
		assertGitApplyRoundTrip(t, "replaced.txt", before.String(), after.String(), true, true)
	})
}

func TestUnifiedDiffEdgeCases(t *testing.T) {
	t.Run("identical_returns_empty", func(t *testing.T) {
		for _, text := range []string{"", "a", "a\n", "a\r\nb\r\n", strings.Repeat("line\n", 1000)} {
			if got := unifiedDiff("same.txt", text, text, true, true); got != "" {
				t.Fatalf("expected empty diff for identical %q, got %q", text, got)
			}
		}
	})

	t.Run("header_quoting_and_injection_prevention", func(t *testing.T) {
		name := "tricky\n+++ forged\n\"quoted\"\tname"
		diff := unifiedDiff(name, "a\n", "b\n", true, true)
		wantHeader := fmt.Sprintf("--- %q\n+++ %q\n", "a/"+name, "b/"+name)
		if !strings.HasPrefix(diff, wantHeader) {
			t.Fatalf("header mismatch:\ngot:  %q\nwant: %q", diff[:min(len(diff), len(wantHeader)+20)], wantHeader)
		}
		lines := strings.Split(diff, "\n")
		if len(lines) < 3 || !strings.HasPrefix(lines[0], "--- ") || !strings.HasPrefix(lines[1], "+++ ") || !strings.HasPrefix(lines[2], "@@ ") {
			t.Fatalf("unexpected header structure: %q", diff)
		}

		// /dev/null must remain unquoted when !had or !has.
		created := unifiedDiff("file with spaces.txt", "", "hello\n", false, true)
		if !strings.HasPrefix(created, "--- /dev/null\n+++ \"b/file with spaces.txt\"\n") {
			t.Fatalf("unexpected create header: %q", created)
		}
		deleted := unifiedDiff("file with spaces.txt", "hello\n", "", true, false)
		if !strings.HasPrefix(deleted, "--- \"a/file with spaces.txt\"\n+++ /dev/null\n") {
			t.Fatalf("unexpected delete header: %q", deleted)
		}
	})

	t.Run("empty_existing_file_modified_and_truncated", func(t *testing.T) {
		assertGitApplyRoundTrip(t, "empty_to_text.txt", "", "line1\nline2", true, true)
		assertGitApplyRoundTrip(t, "text_to_empty.txt", "line1\nline2", "", true, true)
		assertGitApplyRoundTrip(t, "create_no_nl.txt", "", "single", false, true)
		assertGitApplyRoundTrip(t, "delete_no_nl.txt", "single", "", true, false)
	})

	t.Run("missing_trailing_newline_variants", func(t *testing.T) {
		cases := []struct {
			name, before, after string
		}{
			{"add_nl_multiline", "a\nb\nc", "a\nb\nc\n"},
			{"remove_nl_multiline", "a\nb\nc\n", "a\nb\nc"},
			{"shared_last_no_nl_in_ctx", "a\nb\nc", "x\nb\nc"},
			{"shared_last_no_nl_outside_ctx", "a\n1\n2\n3\n4\nc", "x\n1\n2\n3\n4\nc"},
			{"insert_before_no_nl_last", "a", "x\na"},
			{"delete_before_no_nl_last", "x\na", "a"},
			{"both_no_nl_modified", "1\n2\n3\nold", "1\n2\n3\nnew"},
			{"crlf_mixed_lf", "a\r\nb\r\nc\r\n", "a\nb\r\nc\r\n"},
			{"crlf_no_final_nl", "a\r\nb\r\nc\r", "a\r\nx\r\nc\r"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				assertGitApplyRoundTrip(t, tc.name+".txt", tc.before, tc.after, true, true)
			})
		}
	})

	t.Run("hunk_merge_at_6_split_at_7_unchanged_lines", func(t *testing.T) {
		makeLines := func(n int) []string {
			out := make([]string, n)
			for i := range n {
				out[i] = fmt.Sprintf("line_%02d\n", i)
			}
			return out
		}
		// 6 unchanged lines between line 5 and line 12 (lines 6,7,8,9,10,11) -> 1 hunk.
		a6 := makeLines(20)
		b6 := append([]string(nil), a6...)
		b6[5] = "changed_05\n"
		b6[12] = "changed_12\n"
		diff6 := assertGitApplyRoundTrip(t, "gap6.txt", strings.Join(a6, ""), strings.Join(b6, ""), true, true)
		if _, hunks := countDiffStats(diff6); hunks != 1 {
			t.Fatalf("gap=6 unchanged lines: got %d hunks, want 1\n%s", hunks, diff6)
		}

		// 7 unchanged lines between line 5 and line 13 (lines 6..12) -> 2 hunks.
		a7 := makeLines(20)
		b7 := append([]string(nil), a7...)
		b7[5] = "changed_05\n"
		b7[13] = "changed_13\n"
		diff7 := assertGitApplyRoundTrip(t, "gap7.txt", strings.Join(a7, ""), strings.Join(b7, ""), true, true)
		if _, hunks := countDiffStats(diff7); hunks != 2 {
			t.Fatalf("gap=7 unchanged lines: got %d hunks, want 2\n%s", hunks, diff7)
		}
	})

	t.Run("boundary_shift_clean_function_insert", func(t *testing.T) {
		before := "func a() {\n\treturn\n}\n\nfunc c() {\n\treturn\n}\n"
		after := "func a() {\n\treturn\n}\n\nfunc b() {\n\treturn\n}\n\nfunc c() {\n\treturn\n}\n"
		diff := assertGitApplyRoundTrip(t, "shift.go", before, after, true, true)
		if strings.Contains(diff, "+}\n+\n+func b()") {
			t.Fatalf("expected inserted function not to split previous closing brace:\n%s", diff)
		}
	})
}

func TestIndexLinesHashConsistencyAcrossOffsetsAndTail(t *testing.T) {
	// Identical lines at any byte offset (including within the last 1..16 bytes
	// of the string where the SWAR loop hands off to the byte tail) must hash identically.
	samples := []string{
		"\n",
		"}\n",
		"\t}\n",
		"1234567\n",
		"12345678\n",
		"123456789\n",
		"func handleRecord_00001(ctx context.Context) error {\n",
	}

	for _, line := range samples {
		ref := indexLines(line+strings.Repeat("padding_line_for_swar_loop\n", 4), nil)[0].hash
		for padLen := range 16 {
			prefix := strings.Repeat("x", padLen) + "\n"
			for suffixLen := range 16 {
				suffix := strings.Repeat("y", suffixLen)
				text := prefix + line + suffix
				spans := indexLines(text, nil)
				if len(spans) < 2 {
					t.Fatalf("expected >= 2 spans for %q", text)
				}
				gotSpan := spans[1]
				if text[gotSpan.start:gotSpan.end] != line {
					t.Fatalf("span text mismatch: got %q want %q", text[gotSpan.start:gotSpan.end], line)
				}
				if gotSpan.hash != ref {
					t.Fatalf("hash mismatch for %q (pad=%d, suffix=%d): got %x want %x", line, padLen, suffixLen, gotSpan.hash, ref)
				}
			}
		}
	}
}

func TestUnifiedDiffHashCollisionSafety(t *testing.T) {
	// Force EVERY line in midA and midB to have the exact same hash value to
	// prove that Patience anchors, zoomForward, Myers, and shiftEdits always
	// verify exact line text and never corrupt diffs on hash collisions.
	before, after := syntheticCodeFilePair(300, 30, 2)
	sc := getDiffScratch()
	defer putDiffScratch(sc)

	sc.aLines = indexLines(before, sc.aLines[:0])
	sc.bLines = indexLines(after, sc.bLines[:0])
	for i := range sc.aLines {
		sc.aLines[i].hash = 0xdeadbeefcafebabe
	}
	for i := range sc.bLines {
		sc.bLines[i].hash = 0xdeadbeefcafebabe
	}

	eng := diffEngine{
		midA:   before,
		midB:   after,
		a:      sc.aLines,
		b:      sc.bLines,
		s:      sc,
		budget: diffMaxBudget,
	}
	eng.diffRange(0, len(sc.aLines), 0, len(sc.bLines), 0)
	eng.shiftEdits()

	buf := make([]byte, 0, 8192)
	buf = appendHeader(buf, "collide.go", true, true)
	buf = appendHunks(buf, 0, 0, "", 0, before, after, sc.aLines, sc.bLines, sc.edits, "", 0)
	diff := bytesToString(buf)

	dir := t.TempDir()
	git(t, dir, "init", "-q")
	writeFile(t, dir, "collide.go", before)
	cmd := exec.Command("git", "-c", "core.autocrlf=false", "apply", "--whitespace=nowarn", "-")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(diff)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git apply failed under forced hash collisions: %s (%v)", output, err)
	}
	actual, err := os.ReadFile(filepath.Join(dir, "collide.go"))
	if err != nil || string(actual) != after {
		t.Fatalf("applied content mismatch under forced hash collisions: err=%v", err)
	}
}

func TestUnifiedDiffConcurrentRaceSafety(t *testing.T) {
	b1, a1 := syntheticCodeFilePair(2000, 200, 2)
	b2, a2 := syntheticCodeFilePair(2000, 25, 2)
	b3, a3 := syntheticCodeFilePair(500, 4, 1)
	b4 := strings.Repeat("\n", 8000)
	a4 := strings.Repeat("x\n", 8000)

	want1 := unifiedDiff("f1.go", b1, a1, true, true)
	want2 := unifiedDiff("f2.go", b2, a2, true, true)
	want3 := unifiedDiff("f3.go", b3, a3, true, true)
	want4 := unifiedDiff("f4.go", b4, a4, true, true)

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 20 {
				switch (id + i) % 4 {
				case 0:
					if got := unifiedDiff("f1.go", b1, a1, true, true); got != want1 {
						t.Errorf("concurrent mismatch f1")
					}
				case 1:
					if got := unifiedDiff("f2.go", b2, a2, true, true); got != want2 {
						t.Errorf("concurrent mismatch f2")
					}
				case 2:
					if got := unifiedDiff("f3.go", b3, a3, true, true); got != want3 {
						t.Errorf("concurrent mismatch f3")
					}
				case 3:
					if got := unifiedDiff("f4.go", b4, a4, true, true); got != want4 {
						t.Errorf("concurrent mismatch f4")
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestUnifiedDiffAuditEdgeCases(t *testing.T) {
	t.Run("resync_chunk_followed_by_pure_insert_or_delete_tail", func(t *testing.T) {
		var base strings.Builder
		for i := range 30 {
			fmt.Fprintf(&base, "line_%02d_payload_padding_for_resync_bytes\n", i)
		}
		orig := base.String()
		mod1 := strings.Replace(orig, "line_03_payload_padding_for_resync_bytes\n", "changed_03_payload_padding_for_resync_bytes\n", 1)
		// Append a pure insertion tail > resyncMaxWindow lines.
		var insertTail strings.Builder
		insertTail.WriteString(mod1)
		for i := range 15 {
			fmt.Fprintf(&insertTail, "inserted_tail_%02d\n", i)
		}
		assertGitApplyRoundTrip(t, "resync_insert_tail.go", orig, insertTail.String(), true, true)
		// Reverse: pure deletion tail.
		assertGitApplyRoundTrip(t, "resync_delete_tail.go", insertTail.String(), orig, true, true)
	})

	t.Run("gap_6_vs_7_in_large_resync_file", func(t *testing.T) {
		makeLong := func(n int) []string {
			out := make([]string, n)
			for i := range n {
				out[i] = fmt.Sprintf("record_%04d_with_enough_bytes_to_trigger_resync_threshold\n", i)
			}
			return out
		}
		// 6 unchanged lines between line 10 and line 17 -> must merge into 1 hunk.
		a6 := makeLong(40)
		b6 := append([]string(nil), a6...)
		b6[10] = "changed_10_with_enough_bytes\n"
		b6[17] = "changed_17_with_enough_bytes\n"
		diff6 := assertGitApplyRoundTrip(t, "resync_gap6.go", strings.Join(a6, ""), strings.Join(b6, ""), true, true)
		if _, hunks := countDiffStats(diff6); hunks != 1 {
			t.Fatalf("large file gap=6: got %d hunks, want 1\n%s", hunks, diff6)
		}
		// 7 unchanged lines between line 10 and line 18 -> must split into 2 hunks.
		a7 := makeLong(40)
		b7 := append([]string(nil), a7...)
		b7[10] = "changed_10_with_enough_bytes\n"
		b7[18] = "changed_18_with_enough_bytes\n"
		diff7 := assertGitApplyRoundTrip(t, "resync_gap7.go", strings.Join(a7, ""), strings.Join(b7, ""), true, true)
		if _, hunks := countDiffStats(diff7); hunks != 2 {
			t.Fatalf("large file gap=7: got %d hunks, want 2\n%s", hunks, diff7)
		}
	})

	t.Run("no_trailing_newline_swar_lengths", func(t *testing.T) {
		for _, length := range []int{7, 8, 9, 15, 16, 17} {
			before := "head\n" + strings.Repeat("a", length)
			after := "head\n" + strings.Repeat("b", length)
			assertGitApplyRoundTrip(t, fmt.Sprintf("nonl_%d.txt", length), before, after, true, true)
		}
	})

	t.Run("header_quoting_matches_sprintf_q_for_invalid_utf8", func(t *testing.T) {
		for _, name := range []string{"\xff\xfe", "\x80a", "dir/\xff\n+++ forged\nfile.txt", "normal \"quote\" \\slash"} {
			got := unifiedDiff(name, "old\n", "new\n", true, true)
			wantPrefix := fmt.Sprintf("--- %q\n+++ %q\n", "a/"+name, "b/"+name)
			if !strings.HasPrefix(got, wantPrefix) {
				t.Fatalf("header mismatch for %q:\ngot:  %q\nwant: %q", name, got[:min(len(got), len(wantPrefix)+10)], wantPrefix)
			}
		}
	})

	t.Run("tryAnchors_single_unique_hash_collision_falls_back_cleanly", func(t *testing.T) {
		sc := getDiffScratch()
		defer putDiffScratch(sc)
		midA := "alpha\n"
		midB := "omega\n"
		sc.aLines = []lineSpan{{start: 0, end: uint32(len(midA)), hash: 0x123456789abcdef0}}
		sc.bLines = []lineSpan{{start: 0, end: uint32(len(midB)), hash: 0x123456789abcdef0}}
		eng := diffEngine{midA: midA, midB: midB, a: sc.aLines, b: sc.bLines, s: sc, budget: diffMaxBudget}
		if eng.tryAnchors(0, 1, 0, 1, 0) {
			t.Fatal("tryAnchors returned true when only candidate failed exact equality")
		}
	})
}
