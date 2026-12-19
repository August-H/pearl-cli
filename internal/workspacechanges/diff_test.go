package workspacechanges

import (
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnifiedDiffLimitedMatchesFullPrefix(t *testing.T) {
	before, after := syntheticCodeFilePair(150, 25, 2)
	for _, tc := range []struct {
		name, before, after string
		had, has            bool
	}{
		{"unchanged", "a", "a", true, true},
		{"created\nquoted", "", "a\r\nβ", false, true},
		{"deleted", "abc", "", true, false},
		{"insert", "a\nz\n", "a\nb\nc\nz\n", true, true},
		{"replace", "a\nb\nc", "a\nβ\nc", true, true},
		{"scattered", before, after, true, true},
		{"scattered-and-tail", before + strings.Repeat("old\n", 20), after + strings.Repeat("new\n", 20), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full := unifiedDiff(tc.name, tc.before, tc.after, tc.had, tc.has)
			for limit := 0; limit <= len(full)+1; limit++ {
				got, truncated := unifiedDiffLimited(tc.name, tc.before, tc.after, tc.had, tc.has, limit)
				if got != full[:min(limit, len(full))] || truncated != (limit < len(full)) {
					t.Fatalf("limit %d, full length %d, got length %d, truncated %v", limit, len(full), len(got), truncated)
				}
			}
		})
	}
}

func TestLargeDiffRetainsOnlyBudgetedOutput(t *testing.T) {
	const limit = 64 << 10
	body := strings.Repeat("a", maxFileBytes)
	for _, before := range []string{"", strings.Repeat("b", maxFileBytes)} {
		out := diffOutput{limit: limit}
		out.generate("large.txt", before, body, before != "", true)
		if !out.truncated || len(out.buf) != limit || cap(out.buf) > limit {
			t.Fatalf("diff length %d, capacity %d, truncated %v", len(out.buf), cap(out.buf), out.truncated)
		}
	}
}

func TestCompareTruncatedUTF8AndReportBudget(t *testing.T) {
	const perFile = 64 << 10
	const count = (4 << 20) / perFile
	after := Snapshot{Files: make(map[string]File)}
	// Start a multi-byte rune one byte before the first file's cutoff. The
	// unused byte must still be available when the total budget runs out.
	header := strings.TrimSuffix(unifiedDiff("00", "", "x\n", false, true), "x\n")
	pad := strings.Repeat("a", perFile-len(header)-1)
	after.Files["00"] = File{Text: pad + "🍐\n"}
	body := strings.Repeat("x", perFile)
	for i := 1; i <= count+1; i++ {
		after.Files[fmt.Sprintf("%02d", i)] = File{Text: body}
	}
	changes := Compare(Snapshot{}, after).Changes
	if len(changes) != count+2 || changes[0].Diff != header+pad || !strings.Contains(changes[0].Note, "truncated") {
		t.Fatal("expected first diff to end before the split rune")
	}
	if changes[count].Diff != "-" || !strings.Contains(changes[count].Note, "truncated") {
		t.Fatal("expected the final byte of report space to be used")
	}
	if changes[count+1].Diff != "" || !strings.Contains(changes[count+1].Note, "omitted") {
		t.Fatal("expected an omission note after exhausting the report budget")
	}
}

func TestUnifiedDiffAppliesToOriginalContents(t *testing.T) {
	// Reproduce Git for Windows' default without changing the host's config.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.autocrlf")
	t.Setenv("GIT_CONFIG_VALUE_0", "true")
	long := ""
	for i := range 40 {
		long += fmt.Sprintf("line %d\n", i)
	}
	for _, test := range []struct {
		name, before, after string
		had, has            bool
	}{
		{"modify", "first\nold\nlast\n", "first\nnew\nlast\n", true, true},
		{"create", "", "new\n", false, true},
		{"delete", "old\n", "", true, false},
		{"no-newline", "before", "after", true, true},
		{"add-newline", "line", "line\n", true, true},
		{"crlf", "first\r\nold\r\n", "first\r\nnew\r\n", true, true},
		{"truncate", "old\n", "", true, true},
		{"separate-hunks", long, strings.ReplaceAll(strings.ReplaceAll(long, "line 4\n", "changed 4\n"), "line 35\n", "changed 35\n"), true, true},
		{"fallback", strings.Repeat("old\n", 1100), strings.Repeat("new\n", 1100), true, true},
		{"path with spaces", "old\n", "new\n", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			git(t, directory, "init", "-q")
			if test.had {
				writeFile(t, directory, test.name, test.before)
			}
			diff := unifiedDiff(test.name, test.before, test.after, test.had, test.has)
			command := exec.Command("git", "-c", "core.autocrlf=false", "apply", "--whitespace=nowarn", "-")
			command.Dir = directory
			command.Stdin = strings.NewReader(diff)
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("apply diff: %s %v\n%s", output, err, diff)
			}
			actual, err := os.ReadFile(filepath.Join(directory, test.name))
			if test.has {
				if err != nil || string(actual) != test.after {
					t.Fatalf("applied content = %q, %v", actual, err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("deleted file exists: %v", err)
			}
		})
	}
}

func TestUnifiedDiffRandomEditsApply(t *testing.T) {
	directory := t.TempDir()
	git(t, directory, "init", "-q")
	random := rand.New(rand.NewSource(42))
	for iteration := range 40 {
		var a, b strings.Builder
		for i := range 50 {
			line := fmt.Sprintf("line %d\n", i)
			a.WriteString(line)
			switch random.Intn(8) {
			case 0:
				b.WriteString("inserted\n" + line)
			case 1:
			case 2:
				b.WriteString("replaced\n")
			default:
				b.WriteString(line)
			}
		}
		writeFile(t, directory, "file.txt", a.String())
		command := exec.Command("git", "-c", "core.autocrlf=false", "apply", "--whitespace=nowarn", "-")
		command.Dir = directory
		command.Stdin = strings.NewReader(unifiedDiff("file.txt", a.String(), b.String(), true, true))
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("iteration %d: %s, %v", iteration, output, err)
		}
		actual, err := os.ReadFile(filepath.Join(directory, "file.txt"))
		if err != nil || string(actual) != b.String() {
			t.Fatalf("iteration %d: applied content differs: %v", iteration, err)
		}
	}
}
