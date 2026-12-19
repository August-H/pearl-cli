package cli

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
	"github.com/August-H/pearl-cli/internal/workspacechanges"
)

func jobViewDisplayLines(sections []jobViewSection, width, selected int, color bool) ([]string, []int) {
	body := layoutJobViewBody(sections, width, selected, 0, math.MaxInt, color, "")
	return body.lines, body.headers
}

func TestJobViewTranscriptReader(t *testing.T) {
	data := `[
		{"role":" User ","content":"  hello\n\nworld\u001b  "},
		{},
		{"role":"assistant","reasoning":" thinking ","content":"done","tool_calls":[
			{"function":{"name":"read_file","arguments":"{\"relative_path\":\"file.txt\"}"}}]},
		{"role":"tool","name":"read_file","content":"{\"success\":true,\"result\":\"\"}"},
		{"role":"assistant","tool_calls":[{"function":{"name":"end  \n"}}]}
	]  `
	lines, count, err := readJobTranscriptLines(iotest.OneByteReader(strings.NewReader(data)))
	want := []string{
		"[user]", "  hello", "  ", "  world", "",
		"[assistant reasoning]", "  thinking", "", "[assistant]", "  done", "",
		"[tool call] read_file file.txt", "", "[tool result: read_file]", "  None", "", "[tool call] end",
	}
	if err != nil || count != 5 || !slices.Equal(lines, want) {
		t.Fatalf("transcript = %q, count = %d, err = %v", lines, count, err)
	}
	for _, input := range []string{"", "null", "[]"} {
		sections, err := buildJobViewSections(jobDetails{Job: store.Job{Result: "fallback"}, Transcript: []byte(input)})
		if err != nil || sections[len(sections)-1].Title != "Result" {
			t.Fatalf("fallback for %q: sections = %#v, err = %v", input, sections, err)
		}
	}
	for _, input := range []string{" ", "{}", "[{}", "[{},]", "[{}] []", "null!", `[{"content":1}]`} {
		if _, _, err := readJobTranscriptLines(strings.NewReader(input)); err == nil {
			t.Errorf("accepted malformed transcript %q", input)
		}
	}
}

func TestJobViewWrapLineBoundaries(t *testing.T) {
	for _, test := range []struct {
		text  string
		width int
		want  []string
	}{
		{"", 4, []string{""}},
		{"a τβγ  ok", 4, []string{"a", "τβγ", "ok"}},
		{"中xéλ", 2, []string{"中x", "éλ"}},
		{"\tword", 3, []string{"\two", "rd"}},
		{"word   ", 4, []string{"word", ""}},
		{"a\xffb", 2, []string{"a�", "b"}},
	} {
		if got := jobViewWrapLine(test.text, test.width); !slices.Equal(got, test.want) {
			t.Errorf("wrap %q at %d = %q, want %q", test.text, test.width, got, test.want)
		}
	}
}

func TestJobViewViewportKeepsOffscreenContext(t *testing.T) {
	sections := []jobViewSection{{Title: "Transcript", Expanded: true, Lines: []string{
		"[assistant reasoning]", "  before", "  Tu\tβETA", "  more", "  after", "[assistant]", "  βeta", "  done",
	}}, {Title: "βeta"}}
	body := layoutJobViewBody(sections, 40, 0, 3, 2, true, "βeta")
	if body.total != 10 || len(body.lines) != 2 || !slices.Equal(body.headers, []int{0, 9}) || !slices.Equal(body.matches, []int{3, 7, 9}) {
		t.Fatalf("viewport = %#v", body)
	}
	if !strings.Contains(body.lines[0], ansiDim+"  Tu    "+jobViewHighlightOn+"βETA") || !strings.Contains(body.lines[0], jobViewHighlightOff) {
		t.Fatalf("missing reasoning style or highlight: %q", body.lines[0])
	}
	screen := renderJobViewScreenWithSearch(store.Job{}, sections, 40, 8, 0, 1000, false, "Esc exit", jobViewSearchState{Query: "βeta"})
	if !strings.Contains(screen.Frame, "  [assistant]\n    βeta\n    done\n▸ βeta\n") || !strings.Contains(screen.Frame, "7-10/10") {
		t.Fatalf("scroll did not clamp to the final page: %q", screen.Frame)
	}
}

func BenchmarkJobViewLargeTranscript(bench *testing.B) {
	message := jobTranscriptMessage{Role: "assistant", Content: strings.Repeat("Some output to wrap and search for a needle in the transcript.\n", 32)}
	messages := make([]jobTranscriptMessage, 2048)
	for index := range messages {
		messages[index] = message
	}
	data, err := json.Marshal(messages)
	if err != nil {
		bench.Fatal(err)
	}
	details := jobDetails{Transcript: data}
	bench.Run("Build", func(bench *testing.B) {
		for bench.Loop() {
			if _, err := buildJobViewSections(details); err != nil {
				bench.Fatal(err)
			}
		}
	})
	sections, err := buildJobViewSections(details)
	if err != nil {
		bench.Fatal(err)
	}
	sections[len(sections)-1].Expanded = true
	for _, test := range []struct{ name, query string }{{"Scroll", ""}, {"Search", "needle"}} {
		bench.Run(test.name, func(bench *testing.B) {
			search := jobViewSearchState{Query: test.query}
			for bench.Loop() {
				renderJobViewScreenWithSearch(details.Job, sections, 56, 24, 0, 50000, true, "Esc exit", search)
			}
		})
	}
}

func TestJobViewUsesExpandableSectionsWithoutDroppingTranscript(t *testing.T) {
	now := time.Date(2026, time.August, 19, 16, 30, 0, 0, time.Local)
	details := jobDetails{
		Job: store.Job{
			ID: "swift-delta", Status: store.JobCompleted,
			Prompt: "explain this folder", WorkspaceRoot: "/work/pearl-cli",
			CreatedAt: now, StartedAt: &now, FinishedAt: &now,
		},
		Transcript: []byte(`[
  {"role":"user","content":"explain this folder"},
  {"role":"assistant","content":"Here is the complete answer."}
]`),
	}
	sections, err := buildJobViewSections(details)
	if err != nil {
		t.Fatal(err)
	}
	if len(sections) != 5 || !sections[0].Expanded {
		t.Fatalf("job view sections = %#v", sections)
	}
	for _, section := range sections[1:] {
		if section.Expanded {
			t.Fatalf("section %q starts expanded", section.Title)
		}
	}

	collapsed, _ := jobViewDisplayLines(sections, 80, 0, false)
	if strings.Contains(strings.Join(collapsed, "\n"), "complete answer") {
		t.Fatalf("collapsed transcript leaked into compact view: %q", collapsed)
	}
	colored, _ := jobViewDisplayLines(sections, 80, 0, true)
	if !strings.Contains(
		strings.Join(colored, "\n"),
		"Status: "+ansiGreen+store.JobCompleted+ansiReset,
	) {
		t.Fatalf("completed status is not green: %q", colored)
	}
	transcriptIndex := len(sections) - 1
	sections[transcriptIndex].Expanded = true
	expanded, headers := jobViewDisplayLines(sections, 80, transcriptIndex, false)
	joined := strings.Join(expanded, "\n")
	if !strings.Contains(joined, "complete answer") || headers[transcriptIndex] <= 0 {
		t.Fatalf("expanded transcript is incomplete: %q", expanded)
	}

	screen := renderJobViewScreen(
		details.Job, sections, 60, 12, transcriptIndex, headers[transcriptIndex], false,
	)
	for _, expected := range []string{"Pearl job: swift-delta", "Transcript", "Esc exit"} {
		if !strings.Contains(screen.Frame, expected) {
			t.Fatalf("job view screen is missing %q:\n%s", expected, screen.Frame)
		}
	}
}

func TestJobViewShowsRoutedModelsUnderTranscript(t *testing.T) {
	details := jobDetails{
		Job:        store.Job{ID: "routed-job", Status: store.JobCompleted, Prompt: "hi"},
		Transcript: []byte(`[{"role":"user","content":"hi"}]`),
	}
	sections, err := buildJobViewSections(details)
	if err != nil {
		t.Fatal(err)
	}
	if sections[len(sections)-1].Title != "Transcript" {
		t.Fatalf("job without routed models has a model section: %#v", sections)
	}
	for _, test := range []struct {
		models         []string
		title, summary string
	}{
		{[]string{"meta/routed-a"}, "Model used", "meta/routed-a"},
		{[]string{"meta/routed-a", "qwen/routed-b"}, "Models used", "meta/routed-a, qwen/routed-b"},
	} {
		details.Models = test.models
		sections, err := buildJobViewSections(details)
		if err != nil {
			t.Fatal(err)
		}
		last := sections[len(sections)-1]
		if sections[len(sections)-2].Title != "Transcript" || last.Title != test.title ||
			last.Summary != test.summary || len(last.Lines) != len(test.models) {
			t.Fatalf("model section = %#v", sections)
		}
	}
}

func TestJobViewKeyboardSequences(t *testing.T) {
	tests := map[string]string{
		"\x1b[A":  "previous",
		"\x1b[B":  "next",
		"\x1b[C":  "expand",
		"\x1b[D":  "collapse",
		"\x1b[5~": "page_up",
		"\x1b[6~": "page_down",
	}
	for sequence, want := range tests {
		got, complete := jobViewEscapeAction(sequence)
		if !complete || got != want {
			t.Fatalf("jobViewEscapeAction(%q) = %q, %v; want %q, true",
				sequence, got, complete, want)
		}
	}
	if _, complete := jobViewEscapeAction("\x1b["); complete {
		t.Fatal("partial escape sequence was treated as complete")
	}
}

func TestJobViewMouseSequences(t *testing.T) {
	tests := []struct {
		name, sequence, action string
	}{
		{"wheel up", "\x1b[<64;20;5M", "scroll_up"},
		{"wheel down", "\x1b[<65;20;5M", "scroll_down"},
		{"modified wheel up", "\x1b[<92;300;50M", "scroll_up"},
		{"modified wheel down", "\x1b[<93;300;50M", "scroll_down"},
		{"click", "\x1b[<0;20;5M", ""},
		{"release", "\x1b[<0;20;5m", ""},
		{"wheel release", "\x1b[<65;20;5m", ""},
		{"horizontal wheel", "\x1b[<66;20;5M", ""},
		{"drag", "\x1b[<32;20;5M", ""},
		{"missing coordinate", "\x1b[<65;20M", ""},
		{"zero coordinate", "\x1b[<65;0;5M", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for end := 1; end < len(test.sequence); end++ {
				if action, complete := jobViewEscapeAction(test.sequence[:end]); complete || action != "" {
					t.Fatalf("partial report %q = %q, %v", test.sequence[:end], action, complete)
				}
			}
			action, complete := jobViewEscapeAction(test.sequence)
			if !complete || action != test.action {
				t.Fatalf("mouse report %q = %q, %v; want %q, true", test.sequence, action, complete, test.action)
			}
		})
	}
}

func TestJobViewArrowKeysDoNotTeleportWhenScrolledInEdgeSections(t *testing.T) {
	longOverview := make([]string, 20)
	longTranscript := make([]string, 40)
	for i := range longOverview {
		longOverview[i] = fmt.Sprintf("Overview line %d", i)
	}
	for i := range longTranscript {
		longTranscript[i] = fmt.Sprintf("Transcript line %d", i)
	}
	sections := []jobViewSection{
		{Title: "Overview", Lines: longOverview, Expanded: true},
		{Title: "Transcript", Lines: longTranscript, Expanded: true},
	}
	state := newJobViewState(store.Job{ID: "scroll-job", Status: store.JobCompleted}, sections, "Esc back")
	state.screen(80, 12, false)

	// Scroll down inside Overview (first section); Up should scroll up 1 line, not jump to 0.
	state.scroll = 10
	state.screen(80, 12, false)
	if _, redraw := state.handle(0, "previous"); !redraw || state.scroll != 9 || state.selected != 0 {
		t.Fatalf("Up at first section = scroll %d selected %d, want 9 / 0", state.scroll, state.selected)
	}
	state.screen(80, 12, false)
	if state.scroll != 9 {
		t.Fatalf("render snapped scroll back to %d, want 9", state.scroll)
	}

	// Move to Transcript (last section), scroll deep into it, then press Down.
	state.handle('\t', "")
	state.screen(80, 12, false)
	if state.selected != 1 {
		t.Fatalf("Tab did not advance section: selected=%d", state.selected)
	}
	state.scroll = 35
	state.screen(80, 12, false)
	if _, redraw := state.handle(0, "next"); !redraw || state.scroll != 36 || state.selected != 1 {
		t.Fatalf("Down at last section = scroll %d selected %d, want 36 / 1", state.scroll, state.selected)
	}
	state.screen(80, 12, false)
	if state.scroll != 36 {
		t.Fatalf("render teleported scroll back to %d, want 36", state.scroll)
	}

	// Right arrow on an already-expanded section must not teleport back to header.
	if _, redraw := state.handle(0, "expand"); redraw {
		t.Fatal("expand on already-expanded section triggered redraw")
	}
	state.screen(80, 12, false)
	if state.scroll != 36 {
		t.Fatalf("expand on already-expanded section changed scroll to %d", state.scroll)
	}

	// Shift+Tab (previous_field) moves back to Overview.
	if _, redraw := state.handle(0, "previous_field"); !redraw || state.selected != 0 {
		t.Fatalf("Shift+Tab selected = %d, want 0", state.selected)
	}
}

func TestJobViewExpandsTabsToStayWithinTerminalWidth(t *testing.T) {
	sections := []jobViewSection{{
		Title:    "Diffs",
		Expanded: true,
		Lines: []string{
			"+\t\t\t\treturn veryLongFunctionNameWithManyArguments(alpha, beta, gamma)",
		},
	}}
	const width = 50
	lines, _ := jobViewDisplayLines(sections, width, 0, false)
	for _, line := range lines {
		if strings.ContainsRune(line, '\t') {
			t.Fatalf("rendered line still contains raw tab: %q", line)
		}
		if len([]rune(line)) > width {
			t.Fatalf("rendered line exceeded width %d (%d runes): %q", width, len([]rune(line)), line)
		}
	}
}

func TestJobViewColorizesDiffsToolsChangedFilesOverviewAndTranscript(t *testing.T) {
	now := time.Date(2026, time.August, 19, 16, 30, 0, 0, time.Local)
	details := jobDetails{
		Job: store.Job{
			ID:           "rich-job",
			Status:       store.JobFailed,
			Prompt:       "fix bug",
			Question:     "Proceed with rollback?",
			Error:        "build failed",
			Verification: "failed",
			MergeStatus:  store.MergeConflict,
			MergeError:   "conflict in main.go",
			CreatedAt:    now,
		},
		ChangeRuns: []store.JobChangeRun{{
			StartedAt:  now,
			FinishedAt: &now,
			Report: workspacechanges.Report{
				Changes: []workspacechanges.Change{{
					Path:   "main.go",
					Action: "modified",
					Diff:   "--- a/main.go\n+++ b/main.go\n@@ -1,2 +1,2 @@\n-oldLine()\n+newLine()\n",
				}},
			},
		}},
		ToolExecutions: []store.ToolExecution{
			{ToolName: "read_file", Arguments: `{"relative_path":"main.go"}`, Result: `{"success":true}`},
			{ToolName: "run_command", Arguments: `{"command":"go","args":["test"]}`, Result: `{"success":false,"error":"exit 1"}`},
		},
		Transcript: []byte(`[
  {"role":"user","content":"fix bug"},
  {"role":"assistant","reasoning":"Checking tests first.","tool_calls":[{"id":"c1","function":{"name":"run_command","arguments":"{\"command\":\"go\"}"}}]},
  {"role":"tool","name":"run_command","tool_call_id":"c1","content":"{\"success\":false,\"error\":\"exit 1\"}"},
  {"role":"assistant","content":"Tests failed."}
]`),
	}
	sections, err := buildJobViewSections(details)
	if err != nil {
		t.Fatal(err)
	}
	// Waiting for input and Error should start expanded automatically.
	var sawQuestionExpanded, sawErrorExpanded bool
	for index := range sections {
		if sections[index].Title == "Waiting for input" {
			sawQuestionExpanded = sections[index].Expanded
		}
		if sections[index].Title == "Error" {
			sawErrorExpanded = sections[index].Expanded
		}
		sections[index].Expanded = true
	}
	if !sawQuestionExpanded || !sawErrorExpanded {
		t.Fatalf("auto-expand flags: question=%v error=%v", sawQuestionExpanded, sawErrorExpanded)
	}

	colored, _ := jobViewDisplayLines(sections, 100, 0, true)
	joinedColor := strings.Join(colored, "\n")
	for _, want := range []string{
		"Tests: " + ansiRed + "failed" + ansiReset,
		"Merge: " + ansiRed + store.MergeConflict + ansiReset,
		ansiMagenta + "Proceed with rollback?" + ansiReset,
		ansiRed + "build failed" + ansiReset,
		ansiYellow + "modified" + ansiReset,
		ansiBold + "--- a/main.go" + ansiReset,
		ansiBold + "+++ b/main.go" + ansiReset,
		ansiCyan + "@@ -1,2 +1,2 @@" + ansiReset,
		ansiRed + "-oldLine()" + ansiReset,
		ansiGreen + "+newLine()" + ansiReset,
		"  " + ansiGreen + "ok" + ansiReset,
		"  " + ansiRed + "failed" + ansiReset,
		ansiBold + ansiBlue + "[user]" + ansiReset,
		ansiDim + ansiYellow + "[assistant reasoning]" + ansiReset,
		ansiDim + "  Checking tests first." + ansiReset,
		ansiBold + ansiCyan + "[tool call] run_command go" + ansiReset,
		ansiBold + ansiYellow + "[tool result: run_command]" + ansiReset,
		ansiBold + ansiGreen + "[assistant]" + ansiReset,
	} {
		if !strings.Contains(joinedColor, want) {
			t.Fatalf("colored job view missing %q:\n%s", want, joinedColor)
		}
	}

	plain, _ := jobViewDisplayLines(sections, 100, 0, false)
	joinedPlain := strings.Join(plain, "\n")
	if strings.Contains(joinedPlain, "\x1b[") {
		t.Fatalf("plain job view leaked ANSI escapes:\n%q", joinedPlain)
	}
}

func TestJobViewSearchRevealsMatchingSectionsOnEnter(t *testing.T) {
	transcript := make([]string, 150)
	transcript[137] = "  result:\tΒETA"
	sections := []jobViewSection{
		{Title: "Overview", Expanded: true, Lines: []string{"completed"}},
		{Title: "Diffs", Lines: []string{"+βeta change"}},
		{Title: "Tool activity", Lines: []string{"read_file"}},
		{Title: "Transcript", Lines: transcript},
	}
	state := newJobViewState(store.Job{}, sections, "Esc back")
	state.screen(64, 10, false)
	for _, ch := range "/βeta" {
		state.handle(ch, "")
	}
	preview := state.screen(64, 10, false)
	if len(preview.MatchLines) != 0 || sections[1].Expanded || sections[3].Expanded ||
		!strings.Contains(preview.Frame, "0 visible") || !strings.Contains(preview.Frame, "Enter search all") {
		t.Fatalf("unexpected search preview:\n%s", preview.Frame)
	}

	state.handle('\r', "")
	first := state.screen(64, 10, true)
	if !sections[0].Expanded || !sections[1].Expanded || sections[2].Expanded || !sections[3].Expanded {
		t.Fatalf("unexpected expansion: %v", state.cache.expanded)
	}
	if state.searching || state.selected != 1 || !strings.Contains(first.Frame, "/βeta (1/2)") ||
		!strings.Contains(first.Frame, jobViewHighlightOn+"βeta"+jobViewHighlightOff) {
		t.Fatalf("expected first diff hit:\n%s", first.Frame)
	}
	state.handle('n', "")
	second := state.screen(64, 10, false)
	if state.selected != 3 || !strings.Contains(second.Frame, "result:    ΒETA") ||
		!strings.Contains(second.Frame, "/βeta (2/2)") {
		t.Fatalf("expected offscreen transcript hit:\n%s", second.Frame)
	}
	state.handle('N', "")
	state.handle(escapeKey, "")
	state.handle(' ', "")
	if sections[1].Expanded || !sections[0].Expanded || !sections[3].Expanded {
		t.Fatal("toggle after clearing search should close the matched diff only")
	}
}

func TestJobViewSearchIncludesHiddenHitsAlongsideVisibleHits(t *testing.T) {
	sections := []jobViewSection{
		{Title: "Overview", Expanded: true, Lines: []string{"test failed"}},
		{Title: "Prompt", Summary: "test", Lines: []string{"unrelated"}},
		{Title: "Transcript", Lines: []string{"TEST output"}},
	}
	state := newJobViewState(store.Job{}, sections, "")
	state.screen(80, 10, false)
	for _, ch := range "/test\n" {
		state.handle(ch, "")
	}
	screen := state.screen(80, 10, false)
	if sections[1].Expanded || !sections[2].Expanded || !slices.Equal(screen.MatchLines, []int{1, 2, 4}) {
		t.Fatalf("expected visible and hidden hits without expanding a header-only match:\n%s", screen.Frame)
	}
}

func TestJobViewSearchLeavesUnmatchedSectionsClosed(t *testing.T) {
	for _, keys := range []string{"/\r", "/missing\r", "/needle"} {
		sections := []jobViewSection{{Title: "Transcript", Lines: []string{"needle"}}}
		state := newJobViewState(store.Job{}, sections, "")
		state.screen(80, 10, false)
		for _, ch := range keys {
			state.handle(ch, "")
		}
		if state.searching {
			state.handle(escapeKey, "")
		}
		frame := state.screen(80, 10, false).Frame
		if sections[0].Expanded || strings.Contains(frame, "expand all") {
			t.Fatalf("unexpected expansion or hint after %q:\n%s", keys, frame)
		}
		if keys == "/missing\r" && !strings.Contains(frame, "no matches") {
			t.Fatalf("missing final search status:\n%s", frame)
		}
	}
}

func TestJobViewSearchHighlightsAndJumpsMatches(t *testing.T) {
	lines := make([]string, 30)
	for i := range lines {
		lines[i] = fmt.Sprintf("+line %d normal", i)
	}
	lines[2] = "+needle first match"
	lines[18] = "+NEEDLE second match"
	lines[27] = "+needle third match"

	sections := []jobViewSection{{Title: "Diffs", Lines: lines, Expanded: true}}
	state := newJobViewState(store.Job{ID: "search-job", Status: store.JobCompleted}, sections, "Esc back")
	state.screen(80, 10, true)

	// Start search with / and type "needle".
	state.handle('/', "")
	for _, ch := range "needle" {
		state.handle(ch, "")
	}
	if len(state.matchLines) != 3 || state.matchIndex != 0 {
		t.Fatalf("matches = %v, idx = %d", state.matchLines, state.matchIndex)
	}
	// Lock search with Enter.
	state.handle('\r', "")
	if state.searching || state.query != "needle" {
		t.Fatalf("after Enter searching=%v query=%q", state.searching, state.query)
	}
	// Jump next with n, verify scroll moves toward line 18 (index 19 with header).
	state.handle('n', "")
	if state.matchIndex != 1 {
		t.Fatalf("after n matchIndex = %d, want 1", state.matchIndex)
	}
	coloredScreen := state.screen(80, 10, true)
	if !strings.Contains(coloredScreen.Frame, jobViewHighlightOn+"NEEDLE"+jobViewHighlightOff) {
		t.Fatalf("colored search frame missing reverse-video highlight:\n%q", coloredScreen.Frame)
	}
	plainScreen := state.screen(80, 10, false)
	if strings.Contains(plainScreen.Frame, "\x1b[") {
		t.Fatalf("no-color search frame leaked ANSI escapes:\n%q", plainScreen.Frame)
	}
	if !strings.Contains(plainScreen.Frame, "/needle (2/3)") {
		t.Fatalf("search footer missing match counter:\n%s", plainScreen.Frame)
	}

	// N jumps back to match 0, and another N wraps to match 2.
	state.handle('N', "")
	if state.matchIndex != 0 {
		t.Fatalf("after N matchIndex = %d, want 0", state.matchIndex)
	}
	state.handle('N', "")
	if state.matchIndex != 2 {
		t.Fatalf("after wrap N matchIndex = %d, want 2", state.matchIndex)
	}

	// First Esc clears search without exiting; second Esc exits.
	if done, redraw := state.handle(escapeKey, ""); done || !redraw || state.query != "" {
		t.Fatalf("first Esc: done=%v redraw=%v query=%q", done, redraw, state.query)
	}
	if done, _ := state.handle(escapeKey, ""); !done {
		t.Fatal("second Esc did not exit")
	}
}
