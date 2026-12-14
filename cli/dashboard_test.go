package cli

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
)

func TestRenderDashboardShowsOnlyActiveJobs(t *testing.T) {
	now := time.Date(2026, time.August, 18, 12, 30, 0, 0, time.UTC)
	started := now.Add(-45 * time.Second)
	jobs := []store.Job{
		{
			ID:            "job_running",
			Status:        store.JobRunning,
			Prompt:        "run tests",
			WorkspaceRoot: "/work/pearl-cli",
			CreatedAt:     now.Add(-time.Minute),
			StartedAt:     &started,
		},
		{
			ID:            "job_waiting",
			Status:        store.JobWaitingInput,
			Prompt:        "deploy app",
			Question:      "Which region?",
			WorkspaceRoot: "/work/app",
			CreatedAt:     now.Add(-2 * time.Minute),
		},
		{
			ID:            "job_queued",
			Status:        store.JobQueued,
			Prompt:        "format files",
			WorkspaceRoot: "/work/tools",
			CreatedAt:     now.Add(-10 * time.Second),
		},
		{
			ID:            "job_finished",
			Status:        store.JobCompleted,
			Prompt:        "do not show this",
			WorkspaceRoot: "/work/old",
			CreatedAt:     now.Add(-time.Hour),
		},
	}

	output := renderDashboard(jobs, now, 100, true, nil)
	for _, expected := range []string{
		"Pearl", "1 running", "1 queued", "1 waiting",
		"● Daemon active", "job_running", "job_waiting", "job_queued", "Which region?",
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("dashboard is missing %q:\n%s", expected, output)
		}
	}
	if strings.Contains(output, "Pearl jobs") {
		t.Fatalf("dashboard still uses the old title:\n%s", output)
	}
	if strings.Contains(output, "job_finished") || strings.Contains(output, "Recent work") || strings.Contains(output, "do not show this") {
		t.Fatalf("dashboard still shows recent work:\n%s", output)
	}
	if !strings.Contains(output, ansiGreen) || !strings.Contains(output, ansiYellow) ||
		!strings.Contains(output, ansiMagenta) {
		t.Fatalf("dashboard is missing status colors:\n%q", output)
	}
	if !strings.Contains(output, ansiGreen+"● Daemon active"+ansiReset) {
		t.Fatalf("dashboard daemon indicator is not green:\n%q", output)
	}

	offline := renderDashboard(nil, now, 100, true, fmt.Errorf("disconnected"))
	if !strings.Contains(offline, ansiRed+"● Daemon not active"+ansiReset) {
		t.Fatalf("offline daemon indicator is not red:\n%q", offline)
	}
}

func TestDashboardTerminalFrameUsesRawModeLineEndings(t *testing.T) {
	frame := "Pearl\n──────────\n"
	want := "Pearl\r\n──────────\r\n"
	if got := dashboardTerminalFrame(frame); got != want {
		t.Fatalf("dashboardTerminalFrame() = %q, want %q", got, want)
	}
}

func TestDashboardInvalidCommandNoticeIsShort(t *testing.T) {
	want := `Invalid command "frobnicate". Use "pearl help" for more information.`
	if got := dashboardInvalidCommandNotice("frobnicate"); got != want {
		t.Fatalf("dashboard invalid command notice = %q, want %q", got, want)
	}
}

func TestDashboardJobsViewNavigatesAndUsesDashboardBackLabel(t *testing.T) {
	view := dashboardJobsView{open: true, bodyHeight: 5}
	dashboardApplyJobsViewAction(&view, "next", 10)
	if view.selected != 1 {
		t.Fatalf("next selected %d, want 1", view.selected)
	}
	dashboardApplyJobsViewAction(&view, "page_down", 10)
	if view.selected != 5 {
		t.Fatalf("page down selected %d, want 5", view.selected)
	}
	dashboardApplyJobsViewAction(&view, "end", 10)
	if view.selected != 9 {
		t.Fatalf("end selected %d, want 9", view.selected)
	}
	dashboardApplyJobsViewAction(&view, "next", 10)
	if view.selected != 9 {
		t.Fatalf("selection escaped the jobs list: %d", view.selected)
	}

	screen := renderJobsListScreenWithQuitLabel([]store.Job{{
		ID: "swift-delta", Status: store.JobCompleted, Prompt: "explain this folder",
		CreatedAt: time.Now(),
	}}, 80, 10, 0, 0, false, "Esc back")
	for _, expected := range []string{"› swift-delta", "Enter view", "Esc back"} {
		if !strings.Contains(screen.Frame, expected) {
			t.Fatalf("dashboard jobs list is missing %q:\n%s", expected, screen.Frame)
		}
	}
	if strings.Contains(screen.Frame, "Esc exit") {
		t.Fatalf("dashboard jobs list still says Esc exits:\n%s", screen.Frame)
	}
}

func TestDashboardJobDetailsActionsKeepExpandableView(t *testing.T) {
	view := dashboardJobDetailsView{
		sections: []jobViewSection{
			{Title: "Overview", Expanded: true},
			{Title: "Transcript"},
		},
		bodyHeight: 5,
		totalLines: 12,
	}
	dashboardApplyJobDetailsAction(&view, "next")
	dashboardApplyJobDetailsAction(&view, "toggle")
	if view.selected != 1 || !view.sections[1].Expanded || !view.keepSelected {
		t.Fatalf("job details action state = %#v", view)
	}
	dashboardApplyJobDetailsAction(&view, "page_down")
	if view.scroll != 4 {
		t.Fatalf("job details page down scroll = %d, want 4", view.scroll)
	}
	dashboardApplyJobDetailsAction(&view, "collapse_all")
	for _, section := range view.sections {
		if section.Expanded {
			t.Fatalf("collapse all left a section expanded: %#v", view.sections)
		}
	}
}

func TestDashboardJobsViewMouseNavigation(t *testing.T) {
	view := dashboardJobsView{open: true, bodyHeight: 3}
	now := time.Date(2026, time.October, 10, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		sequence string
		count    int
		selected int
	}{
		{"\x1b[<64;10;4M", 5, 0},
		{"\x1b[<65;10;4M", 5, 1},
		{"\x1b[<65;10;4M", 5, 2},
		{"\x1b[<0;10;4M", 5, 2},
		{"\x1b[<64;10;4M", 5, 1},
		{"\x1b[<65;10;4M", 2, 1},
		{"\x1b[<65;10;4M", 0, 0},
	} {
		action, _ := jobViewEscapeAction(test.sequence)
		dashboardApplyJobsViewActionAt(&view, action, test.count, now)
		now = now.Add(200 * time.Millisecond)
		if view.selected != test.selected {
			t.Fatalf("after %q selected %d, want %d", test.sequence, view.selected, test.selected)
		}
	}
	view.confirmArchive = true
	dashboardApplyJobsViewAction(&view, "scroll_down", 5)
	if view.selected != 0 || !view.confirmArchive {
		t.Fatalf("wheel changed the archive confirmation: %#v", view)
	}
}

func TestDashboardJobsWheelBurstsCanReachEveryJob(t *testing.T) {
	view := dashboardJobsView{open: true, bodyHeight: 3}
	now := time.Date(2026, time.October, 10, 12, 0, 0, 0, time.UTC)
	for selected := 1; selected < 10; selected++ {
		for _, delay := range []time.Duration{0, 3 * time.Millisecond, 10 * time.Millisecond, 25 * time.Millisecond} {
			action, _ := jobViewEscapeAction("\x1b[<65;10;4M")
			redraw := dashboardApplyJobsViewActionAt(&view, action, 10, now.Add(delay))
			if redraw != (delay == 0) {
				t.Fatalf("wheel burst at %s redraw = %v", delay, redraw)
			}
			if view.selected != selected {
				t.Fatalf("wheel burst skipped job %d: selected %d", selected, view.selected)
			}
		}
		now = now.Add(150 * time.Millisecond)
	}
	for selected := 8; selected >= 0; selected-- {
		for _, delay := range []time.Duration{0, 3 * time.Millisecond, 10 * time.Millisecond} {
			action, _ := jobViewEscapeAction("\x1b[<64;10;4M")
			dashboardApplyJobsViewActionAt(&view, action, 10, now.Add(delay))
			if view.selected != selected {
				t.Fatalf("reverse wheel burst skipped job %d: selected %d", selected, view.selected)
			}
		}
		now = now.Add(150 * time.Millisecond)
	}
}

func TestDashboardJobsWheelDoesNotDelayKeyboardOrDirectionChanges(t *testing.T) {
	view := dashboardJobsView{open: true, bodyHeight: 3}
	now := time.Date(2026, time.October, 10, 12, 0, 0, 0, time.UTC)
	for index, test := range []struct {
		action   string
		selected int
	}{
		{"scroll_down", 1},
		{"scroll_down", 1},
		{"scroll_up", 0},
		{"scroll_down", 1},
		{"next", 2},
		{"scroll_down", 3},
		{"previous", 2},
	} {
		dashboardApplyJobsViewActionAt(&view, test.action, 10, now.Add(time.Duration(index)*time.Millisecond))
		if view.selected != test.selected {
			t.Fatalf("after %q selected %d, want %d", test.action, view.selected, test.selected)
		}
	}
}

func TestRenderDashboardSupportsNoColorAndSanitizesControlCharacters(t *testing.T) {
	now := time.Now()
	output := renderDashboard([]store.Job{{
		ID:            "job_queued",
		Status:        store.JobQueued,
		Prompt:        "safe\x1b[31m text\nnext line",
		WorkspaceRoot: "/work/project",
		CreatedAt:     now,
	}}, now, 80, false, nil)
	if strings.Contains(output, "\x1b[") {
		t.Fatalf("no-color dashboard contains ANSI escapes: %q", output)
	}
	if !strings.Contains(output, "safe [31m text next line") {
		t.Fatalf("dashboard did not sanitize job text: %q", output)
	}
}

func TestParseDashboardCommand(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "plain arguments",
			input: "cancel job_123",
			want:  []string{"cancel", "job_123"},
		},
		{
			name:  "double quoted job ID",
			input: `run "fix login"`,
			want:  []string{"run", "fix login"},
		},
		{
			name:  "single quoted answer",
			input: `respond job_123 'use us west'`,
			want:  []string{"respond", "job_123", "use us west"},
		},
		{
			name:  "escaped spaces",
			input: `run release\ prep`,
			want:  []string{"run", "release prep"},
		},
		{
			name:  "empty quoted argument",
			input: `respond job_123 ""`,
			want:  []string{"respond", "job_123", ""},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseDashboardCommand(test.input)
			if err != nil {
				t.Fatalf("parseDashboardCommand returned an error: %v", err)
			}
			if strings.Join(got, "\x00") != strings.Join(test.want, "\x00") {
				t.Fatalf("parseDashboardCommand(%q) = %#v, want %#v", test.input, got, test.want)
			}
		})
	}
}

func TestParseDashboardCommandRejectsIncompleteInput(t *testing.T) {
	for _, input := range []string{`run "unfinished`, `run unfinished\`} {
		if _, err := parseDashboardCommand(input); err == nil {
			t.Fatalf("parseDashboardCommand(%q) did not return an error", input)
		}
	}
}

func TestParseDashboardAutonomousCommand(t *testing.T) {
	tests := []struct {
		name      string
		arguments []string
		want      dashboardAutonomousCommand
	}{
		{name: "empty form"},
		{name: "latest", arguments: []string{"--latest"}, want: dashboardAutonomousCommand{latest: true}},
		{
			name: "new goal", arguments: []string{"audit", "the", "release"},
			want: dashboardAutonomousCommand{goal: "audit the release"},
		},
		{
			name: "resume", arguments: []string{"--resume", "auto_123"},
			want: dashboardAutonomousCommand{resumeID: "auto_123"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseDashboardAutonomousCommand(test.arguments)
			if err != nil || got != test.want {
				t.Fatalf("autonomous command = %#v, err=%v, want %#v", got, err, test.want)
			}
		})
	}
	for _, arguments := range [][]string{{"--resume"}, {"--resume", "one", "two"}, {"--bad"}} {
		if _, err := parseDashboardAutonomousCommand(arguments); err == nil {
			t.Fatalf("invalid autonomous arguments were accepted: %#v", arguments)
		}
	}
}

func TestRenderDashboardShowsCommandPromptAndNotice(t *testing.T) {
	output := renderDashboardWithInput(
		nil,
		time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC),
		80,
		false,
		nil,
		`respond job_123 "use us west"`,
		"Omit the pearl prefix. Type the command directly.",
	)
	for _, expected := range []string{
		"╭", "│ › respond job_123 \"use us west\"█", "Omit the pearl prefix",
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("dashboard command prompt is missing %q:\n%s", expected, output)
		}
	}
	for _, unwanted := range []string{"Enter to run · Ctrl-C to exit", "omit pearl prefix"} {
		if strings.Contains(output, unwanted) {
			t.Fatalf("dashboard still shows the idle hint %q:\n%s", unwanted, output)
		}
	}
	idle := renderDashboardWithInput(
		nil, time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC), 80, false, nil, "", "",
	)
	for _, unwanted := range []string{"Enter to run", "newline", "Ctrl+E editor"} {
		if strings.Contains(idle, unwanted) {
			t.Fatalf("idle dashboard still shows the key hint %q:\n%s", unwanted, idle)
		}
	}
}

func TestDashboardHistoryRecallsSentCommandsNewestFirst(t *testing.T) {
	var history dashboardHistory
	if _, ok := history.previous(); ok {
		t.Fatal("empty history recalled a command")
	}
	for _, command := range []string{"jobs", "  ", "model", "model", "run \"fix it\""} {
		history.add(command)
	}
	for _, want := range []string{"run \"fix it\"", "model", "jobs", "jobs"} {
		if got, ok := history.previous(); !ok || got != want {
			t.Fatalf("previous = %q, %v; want %q", got, ok, want)
		}
	}
	for _, want := range []string{"model", "run \"fix it\"", ""} {
		if got, ok := history.next(); !ok || got != want {
			t.Fatalf("next = %q, %v; want %q", got, ok, want)
		}
	}
	if _, ok := history.next(); ok || history.browsing {
		t.Fatal("next past the newest command kept browsing")
	}
	for index := range dashboardHistoryLimit + 5 {
		history.add(fmt.Sprintf("command %d", index))
	}
	if len(history.entries) != dashboardHistoryLimit || history.entries[0] != "command 5" {
		t.Fatalf("history kept %d entries starting at %q", len(history.entries), history.entries[0])
	}
}

func TestDashboardHistoryEvictsOldCommands(t *testing.T) {
	var history dashboardHistory
	for index := range dashboardHistoryLimit + 3 {
		history.add(fmt.Sprintf("job %d", index))
	}
	for index := dashboardHistoryLimit + 2; index >= 3; index-- {
		if command, ok := history.previous(); !ok || command != fmt.Sprintf("job %d", index) {
			t.Fatalf("history at %d = %q, %v", index, command, ok)
		}
	}
	if command, _ := history.previous(); command != "job 3" {
		t.Fatalf("oldest retained command = %q", command)
	}
}

func TestDashboardWorkspaceJobsScopesWithoutMutatingSnapshot(t *testing.T) {
	root := resolveWorkspacePath(t.TempDir())
	jobs := []store.Job{
		{ID: "one", WorkspaceRoot: root},
		{ID: "two", WorkspaceRoot: t.TempDir()},
		{ID: "three", WorkspaceRoot: filepath.Join(root, "nested")},
		{ID: "four", WorkspaceRoot: root},
	}
	scoped := filterJobsForWorkspace(jobs, root)
	if len(scoped) != 3 || scoped[0].ID != "one" || scoped[1].ID != "three" || scoped[2].ID != "four" || jobs[1].ID != "two" {
		t.Fatalf("unexpected scoped jobs: %+v", scoped)
	}
	if all := filterJobsForWorkspace(scoped, root); &all[0] != &scoped[0] {
		t.Fatal("a fully scoped snapshot should not be copied")
	}
}

func TestDashboardTextPrefixPreservesDisplayTruncation(t *testing.T) {
	value := "\x1b\t こんにちは\n\u2003  world\x00🌏  "
	plain := "こんにちは world 🌏"
	if got := dashboardText(value); got != plain {
		t.Fatalf("normalized text = %q", got)
	}
	runes := []rune(plain)
	for width := 0; width <= len(runes)+1; width++ {
		want := plain
		if width < len(runes) {
			want = string(runes[:width])
			if width > 3 {
				want = string(runes[:width-3]) + "..."
			}
		}
		if got := dashboardTruncate(dashboardTextPrefix(value, width+1), width); got != want {
			t.Fatalf("width %d: got %q, want %q", width, got, want)
		}
	}
}

func TestRenderDashboardComposerShowsModelBelowInputBox(t *testing.T) {
	for _, color := range []bool{false, true} {
		output := renderDashboardComposer(nil, "", "", 80, color, 0, false,
			false, "anthropic/claude-opus-5.5", "", 0, 0, 0, true)
		lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
		modelLine := lines[len(lines)-1]
		if modelLine != "  Model: anthropic/claude-opus-5.5" || !strings.Contains(lines[len(lines)-2], "╯") {
			t.Fatalf("color %v: model line is not plain text below the box:\n%q", color, lines)
		}
	}
	output := renderDashboardComposer(nil, "", "", 80, false, 0, false,
		false, "gpt-6.1-sol", "codex", 0, 0, 0, true)
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	if last := lines[len(lines)-1]; last != "  Model: gpt-6.1-sol · Harness: Codex" {
		t.Fatalf("model and harness line = %q", last)
	}
}

func TestRenderDashboardComposerHidesSuggestionsWhileRecalling(t *testing.T) {
	render := func(recalling bool) string {
		return renderDashboardComposer(nil, "respond", "", 80, false, 0, false,
			recalling, "", "", 0, 0, 0, true)
	}
	if browsing := render(false); !strings.Contains(browsing, "Open the answer editor") {
		t.Fatalf("typed command is missing suggestions:\n%s", browsing)
	}
	recalled := render(true)
	if strings.Contains(recalled, "Open the answer editor") || !strings.Contains(recalled, "↑/↓ history") {
		t.Fatalf("recalled command shows suggestions or lacks the history hint:\n%s", recalled)
	}
}

func TestDashboardCommandSuggestionsFilterNavigateAndFill(t *testing.T) {
	suggestions := dashboardCommandSuggestions("r")
	want := []string{"run", "respond", "retry"}
	if len(suggestions) != len(want) {
		t.Fatalf("dashboardCommandSuggestions(\"r\") returned %d suggestions, want %d", len(suggestions), len(want))
	}
	for index, usage := range want {
		if suggestions[index].usage != usage {
			t.Fatalf("suggestion %d = %q, want %q", index, suggestions[index].usage, usage)
		}
	}
	if got := dashboardMoveSuggestion("r", 0, -1); got != 2 {
		t.Fatalf("moving up from the first suggestion selected %d, want 2", got)
	}
	if got := dashboardFillSuggestion("r", 1); got != "respond" {
		t.Fatalf("filling the selected suggestion returned %q, want %q", got, "respond")
	}
	if got := dashboardFillSuggestion("respond job_123", 0); got != "respond job_123" {
		t.Fatalf("filling a command with arguments returned %q", got)
	}
	if got := dashboardFillSuggestion("respond job_123 ", 0); got != "respond job_123 " {
		t.Fatalf("filling after an argument returned %q", got)
	}
	detached := dashboardCommandSuggestions("run --")
	if len(detached) != 1 || detached[0].usage != "--detach <job-id>" {
		t.Fatalf("dashboardCommandSuggestions(\"run --\") = %#v, want run --detach", detached)
	}
	runItems := dashboardCommandSuggestions("run ")
	if len(runItems) != 2 || runItems[0].usage != "<job-id>" ||
		runItems[1].usage != "--detach <job-id>" {
		t.Fatalf("dashboardCommandSuggestions(\"run \") = %#v", runItems)
	}
	if got := dashboardFillSuggestion("run ", 1); got != "run --detach " {
		t.Fatalf("filling a detached run item returned %q", got)
	}
	jobItems := dashboardCommandSuggestions("job ")
	if len(jobItems) != 4 || jobItems[0].usage != "<prompt>" ||
		jobItems[0].description != "Create a job in the current directory" ||
		jobItems[1].usage != "<prompt> -n <name>" ||
		jobItems[2].usage != "<prompt> [-n name] --directory" ||
		jobItems[3].usage != "<prompt> --folder <name>" {
		t.Fatalf("dashboardCommandSuggestions(\"job \") = %#v", jobItems)
	}
	if got := dashboardFillSuggestion("job ", 2); got != "job " {
		t.Fatalf("filling the directory picker item returned %q", got)
	}
	daemonItems := dashboardCommandSuggestions("daemon re")
	if len(daemonItems) != 1 || daemonItems[0].usage != "restart" ||
		daemonItems[0].completion != "daemon restart" {
		t.Fatalf("dashboard daemon restart suggestions = %#v", daemonItems)
	}
	all := dashboardCommandSuggestions(" ")
	if len(all) != len(dashboardCommandDescriptions) {
		t.Fatalf("typing a space returned %d commands, want %d", len(all), len(dashboardCommandDescriptions))
	}
	if got := dashboardFillSuggestion(" ", 2); got != "jobs" {
		t.Fatalf("filling from the full command list returned %q, want jobs", got)
	}
	for _, suggestion := range all {
		if suggestion.usage == "goal" {
			t.Fatalf("full command list still includes goal: %#v", all)
		}
	}
	archive := dashboardCommandSuggestions("arc")
	if len(archive) != 1 || archive[0].usage != "archive" ||
		archive[0].completion != "archive" {
		t.Fatalf("archive suggestions = %#v", archive)
	}
	if got := dashboardMoveSuggestion(" ", 0, -1); got != len(all)-1 {
		t.Fatalf("moving above the full command list selected %d, want %d", got, len(all)-1)
	}
	autonomous := dashboardCommandSuggestions("aut")
	if len(autonomous) != 2 || autonomous[0].usage != "autonomous" || autonomous[1].usage != "auth" {
		t.Fatalf("autonomous top-level suggestions = %#v", autonomous)
	}
	resume := dashboardCommandSuggestions("autonomous --")
	if len(resume) != 2 || resume[0].completion != "autonomous --latest" ||
		resume[1].usage != "--resume <session-id>" || resume[1].completion != "autonomous --resume " {
		t.Fatalf("autonomous resume suggestions = %#v", resume)
	}
}

func TestRunAutocompleteUsesRunnableAndRetryableJobIDs(t *testing.T) {
	workspace := t.TempDir()
	jobs := []store.Job{
		{
			ID:            "amber-fox",
			Status:        store.JobPending,
			Prompt:        "fix the tests",
			WorkspaceRoot: workspace,
		},
		{ID: "release prep", Status: store.JobPending, Prompt: "prepare the release"},
		{ID: "failed-job", Status: store.JobFailed, Prompt: "try this again"},
		{ID: "finished-job", Status: store.JobCompleted, Prompt: "already done"},
		{ID: "active-job", Status: store.JobRunning, Prompt: "still running"},
		{ID: "waiting-job", Status: store.JobWaitingInput, Prompt: "needs an answer"},
	}
	suggestions := dashboardCommandSuggestionsWithJobs("run ", jobs)
	if len(suggestions) != 5 || suggestions[0].usage != "amber-fox" ||
		suggestions[1].usage != "release prep" || suggestions[2].usage != "failed-job" ||
		suggestions[3].usage != "finished-job" || suggestions[4].usage != "--detach <job-id>" {
		t.Fatalf("run suggestions = %#v", suggestions)
	}
	wantDescription := "fix the tests  " + displayJobDirectory(workspace)
	if suggestions[0].description != wantDescription {
		t.Fatalf("run suggestion description = %q, want %q",
			suggestions[0].description, wantDescription)
	}
	filtered := dashboardCommandSuggestionsWithJobs("run rel", jobs)
	if len(filtered) != 1 || filtered[0].usage != "release prep" {
		t.Fatalf("filtered run suggestions = %#v", filtered)
	}
	if got := dashboardFillSuggestionWithJobs(
		"run rel", 0, jobs,
	); got != `run release\ prep` {
		t.Fatalf("filled custom job ID = %q", got)
	}
	detached := dashboardCommandSuggestionsWithJobs("run --detach ", jobs)
	if len(detached) != 4 || detached[0].completion != "run --detach amber-fox" ||
		detached[1].completion != `run --detach release\ prep` ||
		detached[2].completion != "run --detach failed-job" ||
		detached[3].completion != "run --detach finished-job" {
		t.Fatalf("detached run suggestions = %#v", detached)
	}

	output := renderDashboardWithSelection(
		jobs[:4],
		time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC),
		240,
		false,
		nil,
		"run ",
		"",
		0,
	)
	for _, expected := range []string{
		"amber-fox", "release prep", "failed-job", "finished-job",
		"fix the tests", displayJobDirectory(workspace),
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("run autocomplete is missing %q:\n%s", expected, output)
		}
	}
	if strings.Contains(output, "active-job") || strings.Contains(output, "still running") {
		t.Fatalf("run autocomplete included an active job:\n%s", output)
	}
}

func TestJobsViewAutocompleteUsesEveryJobID(t *testing.T) {
	jobs := []store.Job{
		{ID: "amber-fox", Status: store.JobPending, Prompt: "fix tests", WorkspaceRoot: "/work/app"},
		{ID: "release prep", Status: store.JobCompleted, Prompt: "ship it", WorkspaceRoot: "/work/release"},
	}
	command := dashboardCommandSuggestionsWithJobs("jobs ", jobs)
	if len(command) != 2 || command[0].usage != "view <job-id>" ||
		command[0].completion != "jobs view " ||
		command[1].usage != "--all" || command[1].completion != "jobs --all" {
		t.Fatalf("jobs suggestions = %#v", command)
	}
	jobIDs := dashboardCommandSuggestionsWithJobs("jobs view ", jobs)
	if len(jobIDs) != 2 || jobIDs[0].completion != "jobs view amber-fox" ||
		jobIDs[1].completion != `jobs view release\ prep` {
		t.Fatalf("jobs view suggestions = %#v", jobIDs)
	}
	filtered := dashboardCommandSuggestionsWithJobs("jobs view rel", jobs)
	if len(filtered) != 1 || filtered[0].usage != "release prep" ||
		!strings.Contains(filtered[0].description, store.JobCompleted) {
		t.Fatalf("filtered jobs view suggestions = %#v", filtered)
	}
}

func TestDashboardCommandSuggestionsShowItemsAfterEveryCommand(t *testing.T) {
	for _, command := range dashboardCommandSuggestions(" ") {
		expectedItems := 0
		for _, option := range dashboardCommandOptions {
			if strings.HasPrefix(option.usage, command.usage+" ") {
				expectedItems++
			}
		}
		items := dashboardCommandSuggestions(command.usage + " ")
		if len(items) != expectedItems {
			t.Fatalf("%q has %d item suggestions, want %d", command.usage, len(items), expectedItems)
		}
		for _, item := range items {
			if strings.HasPrefix(item.usage, command.usage+" ") {
				t.Fatalf("%q item still includes its top-level command: %q", command.usage, item.usage)
			}
		}
	}
}

func TestRenderDashboardShowsAutocompleteDropdown(t *testing.T) {
	output := renderDashboardWithSelection(
		nil,
		time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC),
		80,
		false,
		nil,
		"r",
		"",
		1,
	)
	for _, expected := range []string{
		"├", "│ › respond  Open the answer editor", "Tab to fill", "↑/↓ choose",
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("dashboard autocomplete is missing %q:\n%s", expected, output)
		}
	}
}

func TestRenderDashboardScrollsTheFullCommandListAfterSpace(t *testing.T) {
	output := renderDashboardWithSelection(
		nil,
		time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC),
		80,
		false,
		nil,
		" ",
		"",
		len(dashboardCommandDescriptions)-1,
	)
	for _, expected := range []string{
		"│ › exit  Close the dashboard",
		fmt.Sprintf("↑/↓ choose %d/%d", len(dashboardCommandDescriptions), len(dashboardCommandDescriptions)),
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("full command dropdown is missing %q:\n%s", expected, output)
		}
	}
	visibleSuggestions := 0
	inDropdown := false
	for _, line := range strings.Split(output, "\n") {
		switch {
		case strings.HasPrefix(line, "├"):
			inDropdown = true
		case strings.HasPrefix(line, "╰"):
			inDropdown = false
		case inDropdown && strings.HasPrefix(line, "│"):
			visibleSuggestions++
		}
	}
	if visibleSuggestions != dashboardSuggestionLimit {
		t.Fatalf("dropdown shows %d suggestions, want %d:\n%s",
			visibleSuggestions, dashboardSuggestionLimit, output)
	}
}

func TestRenderDashboardShowsCommandOutput(t *testing.T) {
	output := renderDashboardState(
		nil,
		time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC),
		80,
		false,
		nil,
		"",
		"",
		0,
		dashboardCommandView{
			command:  "jobs",
			output:   "first line\nsecond line\n",
			exitCode: 0,
		},
	)
	for _, expected := range []string{"$ pearl jobs", "done", "first line", "second line"} {
		if !strings.Contains(output, expected) {
			t.Fatalf("dashboard command output is missing %q:\n%s", expected, output)
		}
	}
}

func TestDashboardCommandOutputWrapsTranscriptByWord(t *testing.T) {
	output := renderDashboardCommandOutput(dashboardCommandView{
		command: "run docs",
		output:  "[assistant] the quick brown fox jumps over the lazy dog\n",
	}, 20, false)
	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")[2:]
	want := []string{"[assistant] the", "quick brown fox", "jumps over the lazy", "dog"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("wrapped transcript = %q, want %q", lines, want)
	}

	table := renderDashboardCommandOutput(dashboardCommandView{
		command: "jobs",
		output:  "ID        STATUS   PROMPT that runs past the edge\n",
	}, 20, false)
	if !strings.Contains(table, "ID        STATUS ...") {
		t.Fatalf("job table should stay on one line:\n%s", table)
	}
}

func TestDashboardShowsThinkingUntilTheModelResponds(t *testing.T) {
	render := func(command, output string, running bool) string {
		return renderDashboardCommandOutput(dashboardCommandView{
			command: command, output: output, running: running,
		}, 60, false)
	}
	for _, test := range []struct {
		command  string
		output   string
		running  bool
		thinking bool
	}{
		{"run docs", "", true, true},
		{"run docs", "Job: docs\n", true, true},
		{"retry docs", "Job: docs\n", true, true},
		{"respond docs yes", "Job: docs\n", true, true},
		{"run docs", "Job: docs\n[reasoning]\nLooking", true, false},
		{"run docs", "Job: docs\n[answer]\nDone", true, false},
		{"run docs", "Job: docs\n[tool] read_file\n", true, false},
		{"run docs", "Job: docs\n", false, false},
		{"run --detach docs", "", true, false},
		{"status", "", true, false},
	} {
		output := render(test.command, test.output, test.running)
		if strings.Contains(output, "Thinking...") != test.thinking {
			t.Fatalf("%q with output %q running=%v:\n%s",
				test.command, test.output, test.running, output)
		}
	}
	output := render("run docs", "Job: docs\n", true)
	if !strings.HasSuffix(output, "Job: docs\nThinking...\n") {
		t.Fatalf("Thinking should follow the job line:\n%s", output)
	}
}

func TestDashboardPaintsTheModelLineBelowTheTranscript(t *testing.T) {
	if got := attachModelLine([]string{"a/one:free"}); got != "[model] a/one:free" {
		t.Fatalf("attachModelLine(one) = %q", got)
	}
	if got := attachModelLine([]string{"a/one:free", "b/two:free"}); got != "[models] a/one:free, b/two:free" {
		t.Fatalf("attachModelLine(two) = %q", got)
	}

	output := renderDashboardCommandOutput(dashboardCommandView{
		command: "run docs",
		output:  "Job: docs\n[answer]\nDone.\n\n[model] a/one:free\n",
	}, 60, true)
	want := "Done.\n\n" + ansiBlue + "[model] a/one:free" + ansiReset + "\n"
	if !strings.HasSuffix(output, want) {
		t.Fatalf("model line should be blue after a blank line:\n%q", output)
	}
}

func TestRenderDashboardColorsJobsCommandStatuses(t *testing.T) {
	output := renderDashboardState(
		nil,
		time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC),
		100,
		true,
		nil,
		"",
		"",
		0,
		dashboardCommandView{
			command: "jobs",
			output: "ID      STATUS   CREATED\njob_1  running  August 19 1:05pm\n" +
				"job_2  failed   August 19 1:06pm\n" +
				"job_3  pending  August 19 1:07pm\n",
		},
	)
	for _, expected := range []string{
		ansiBold + ansiCyan + "STATUS",
		ansiGreen + "running",
		ansiRed + "failed",
		ansiYellow + "pending",
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("dashboard jobs output is missing color %q:\n%q", expected, output)
		}
	}
}

func TestRenderDashboardKeepsJobCountsAboveCommandBox(t *testing.T) {
	output := renderDashboardState(
		nil,
		time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC),
		80,
		false,
		nil,
		"r",
		"",
		0,
		dashboardCommandView{command: "jobs", output: "No jobs.\n"},
	)
	lines := strings.Split(output, "\n")
	countsLine := "0 running, 0 queued, 0 waiting  ● Daemon active"
	countsIndex := -1
	composerIndex := -1
	for index, line := range lines {
		if line == countsLine {
			countsIndex = index
		}
		if strings.HasPrefix(line, "╭") {
			composerIndex = index
		}
	}
	if countsIndex == -1 || composerIndex != countsIndex+1 {
		t.Fatalf("job counts are not directly above the command box:\n%s", output)
	}
	if strings.Count(output, countsLine) != 1 {
		t.Fatalf("job counts appear more than once:\n%s", output)
	}
}

func TestRenderDashboardLimitsVisibleCommandOutput(t *testing.T) {
	untruncatedLines := make([]string, dashboardCommandOutputLimit)
	for index := range untruncatedLines {
		untruncatedLines[index] = fmt.Sprintf("line %d", index+1)
	}
	untruncated := dashboardCommandOutputLines(strings.Join(untruncatedLines, "\n"))
	if len(untruncated) != dashboardCommandOutputLimit || untruncated[0] != "line 1" {
		t.Fatalf("output at the %d-line limit was truncated", dashboardCommandOutputLimit)
	}

	lines := make([]string, dashboardCommandOutputLimit+3)
	for index := range lines {
		lines[index] = fmt.Sprintf("line %d", index+1)
	}
	visible := dashboardCommandOutputLines(strings.Join(lines, "\n"))
	if len(visible) != dashboardCommandOutputLimit+1 {
		t.Fatalf("visible command output has %d lines, want %d", len(visible), dashboardCommandOutputLimit+1)
	}
	if visible[0] != "... 3 earlier lines" || visible[1] != "line 4" {
		t.Fatalf("visible command output starts with %#v", visible[:2])
	}
}

func BenchmarkDashboardOutputLinesDense(b *testing.B) {
	output := strings.Repeat("x\n", dashboardCommandBufferLimit/2)
	b.ReportAllocs()
	for b.Loop() {
		dashboardCommandOutputLines(output)
	}
}

func TestDashboardOutputRetainsTailAndBlankLines(t *testing.T) {
	chunk := strings.Repeat("x", dashboardCommandBufferLimit)
	if got := dashboardAppendCommandOutput("old", "prefix"+chunk); got != chunk {
		t.Fatal("oversized write did not retain the last bufferful")
	}
	if got := dashboardAppendCommandOutput(chunk, "end"); got != chunk[3:]+"end" {
		t.Fatal("append did not retain the newest bytes across writes")
	}
	output := strings.Repeat("hidden\r\n", 7) + "\r" + strings.Repeat("line\n", dashboardCommandOutputLimit-1) + "\r\n"
	lines := dashboardCommandOutputLines(output)
	if len(lines) != dashboardCommandOutputLimit+1 || lines[0] != "... 7 earlier lines" || lines[1] != "" || lines[2] != "line" {
		t.Fatalf("visible tail = %q", lines)
	}
}

func TestRenderDashboardUsesTheRequestedWidth(t *testing.T) {
	for _, width := range []int{48, 91, 180} {
		output := renderDashboardWithInput(
			nil,
			time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC),
			width,
			false,
			nil,
			"jobs",
			"",
		)
		lines := strings.Split(output, "\n")
		dividerFound := false
		composerTopFound := false
		composerBottomFound := false
		for _, line := range lines {
			switch {
			case line != "" && strings.Trim(line, "─") == "":
				dividerFound = true
				if len([]rune(line)) != width {
					t.Fatalf("divider width = %d, want %d: %q", len([]rune(line)), width, line)
				}
			case strings.HasPrefix(line, "╭"):
				composerTopFound = true
				if len([]rune(line)) != width {
					t.Fatalf("composer top width = %d, want %d: %q", len([]rune(line)), width, line)
				}
			case strings.HasPrefix(line, "╰"):
				composerBottomFound = true
				if len([]rune(line)) != width {
					t.Fatalf("composer bottom width = %d, want %d: %q", len([]rune(line)), width, line)
				}
			case strings.HasPrefix(line, "│"):
				if len([]rune(line)) != width {
					t.Fatalf("composer body width = %d, want %d: %q", len([]rune(line)), width, line)
				}
			}
		}
		if !dividerFound || !composerTopFound || !composerBottomFound {
			t.Fatalf("dashboard at width %d is missing a divider or composer border:\n%s", width, output)
		}
	}
}

func TestRenderDashboardComposerShowsPlaceholder(t *testing.T) {
	output := renderDashboardWithInput(
		nil,
		time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC),
		80,
		false,
		nil,
		"",
		"",
	)
	if !strings.Contains(output, "│ › Type a Pearl command") {
		t.Fatalf("dashboard composer is missing its placeholder:\n%s", output)
	}
	if strings.Contains(output, "├") {
		t.Fatalf("empty dashboard command unexpectedly shows suggestions:\n%s", output)
	}
}

func TestDashboardHeaderDrawsADiamondBesideTheTitle(t *testing.T) {
	now := time.Date(2026, 10, 11, 18, 30, 0, 0, time.Local)
	frame := renderDashboardState(nil, now, 60, false, nil, "", "", 0, dashboardCommandView{})
	t.Log("\n" + frame)
	lines := strings.Split(frame, "\n")
	if !strings.HasPrefix(lines[0], dashboardArt[0]) || !strings.HasSuffix(lines[0], "18:30:00") ||
		len([]rune(lines[0])) != 60 {
		t.Fatalf("first row = %q, want art with the clock at the right edge", lines[0])
	}
	if lines[2] != "  `.  \\    /  ,'    Pearl" || lines[4] != dashboardArt[4] ||
		!strings.HasPrefix(lines[5], "─") {
		t.Fatalf("header rows = %q", lines[:6])
	}
	narrow := renderDashboardState(nil, now, 30, false, nil, "", "", 0, dashboardCommandView{})
	if strings.Contains(narrow, `\/`) || !strings.HasPrefix(narrow, "Pearl") {
		t.Fatalf("narrow header should skip the art:\n%s", narrow)
	}
}

func TestDashboardRespondSuggestsPausedJobsAndTheirQuestions(t *testing.T) {
	jobs := []store.Job{
		{ID: "quiet-otter", Status: store.JobWaitingInput, Question: "Which port?"},
		{ID: "quick-fox", Status: store.JobCompleted},
		{ID: "fix tests", Status: store.JobWaitingInput, Question: "Run all tests?"},
	}
	items := dashboardCommandSuggestionsWithJobs("respond ", jobs)
	if len(items) != 3 || items[0].usage != "quiet-otter" ||
		items[0].completion != "respond quiet-otter" || items[0].description != "Asks: Which port?" ||
		items[1].completion != `respond fix\ tests` || items[2].usage != "quick-fox" ||
		!strings.HasPrefix(items[2].description, "Follow up on completed job") {
		t.Fatalf("respond suggestions = %#v", items)
	}
	if followUp := dashboardCommandSuggestionsWithJobs("respond quick-fox ", jobs); len(followUp) != 0 {
		t.Fatalf("follow-up suggestions = %#v", followUp)
	}
	if got := dashboardFillSuggestionWithJobs(
		"respond qu", 0, jobs,
	); got != "respond quiet-otter" {
		t.Fatalf("Tab filled %q", got)
	}
	answer := dashboardCommandSuggestionsWithJobs("respond quiet-otter 80", jobs)
	if len(answer) != 0 {
		t.Fatalf("answer suggestions = %#v", answer)
	}
	if got := dashboardFillSuggestionWithJobs(
		"respond quiet-otter 80", 0, jobs,
	); got != "respond quiet-otter 80" {
		t.Fatalf("Tab changed the answer to %q", got)
	}
	pending := []store.Job{{ID: "new-job", Status: store.JobPending}}
	if none := dashboardCommandSuggestionsWithJobs("respond ", pending); len(none) != 1 ||
		none[0].description != "No paused or finished jobs" {
		t.Fatalf("no respondable jobs = %#v", none)
	}
	if missing := dashboardCommandSuggestionsWithJobs("respond zz", jobs); len(missing) != 0 {
		t.Fatalf("unknown prefix = %#v", missing)
	}
}

func TestDashboardJobIDCommandsSuggestTheJobsTheyAccept(t *testing.T) {
	jobs := []store.Job{
		{ID: "done-docs", Status: store.JobCompleted, Prompt: "write docs"},
		{ID: "new-job", Status: store.JobPending},
		{ID: "busy bee", Status: store.JobRunning},
		{ID: "broke", Status: store.JobFailed},
	}
	usages := func(value string) []string {
		var result []string
		for _, item := range dashboardCommandSuggestionsWithJobs(value, jobs) {
			result = append(result, item.usage)
		}
		return result
	}
	for value, want := range map[string][]string{
		"attach ":  {"busy bee", "done-docs", "new-job", "broke"},
		"cancel ":  {"busy bee", "new-job"},
		"retry ":   {"done-docs", "broke"},
		"retry b":  {"broke"},
		"cancel b": {"busy bee"},
	} {
		if got := usages(value); !slices.Equal(got, want) {
			t.Errorf("%q suggestions = %q, want %q", value, got, want)
		}
	}
	if got := dashboardFillSuggestionWithJobs(
		"attach bu", 0, jobs,
	); got != `attach busy\ bee` {
		t.Fatalf("Tab filled %q", got)
	}
	if got := usages(`cancel busy\ `); !slices.Equal(got, []string{"busy bee"}) {
		t.Fatalf("escaped space suggestions = %q", got)
	}
	if got := usages("retry broke "); len(got) != 0 {
		t.Fatalf("suggestions after the ID = %q", got)
	}
	none := dashboardCommandSuggestionsWithJobs("retry ", jobs[1:3])
	if len(none) != 1 || none[0].description != "No finished jobs to retry" {
		t.Fatalf("no retryable jobs = %#v", none)
	}
	if !strings.HasPrefix(dashboardCommandSuggestionsWithJobs("attach d", jobs)[0].description, "completed") {
		t.Fatal("attach suggestions should show the job status")
	}
}

func TestDashboardFrameNeverOutgrowsTheTerminal(t *testing.T) {
	if got := dashboardFitHeight("a\nb\nc\nd\n", 2); got != "c\nd" {
		t.Fatalf("tall frame = %q, want the bottom rows", got)
	}
	if got := dashboardFitHeight("a\nb\n", 5); got != "a\nb" {
		t.Fatalf("short frame = %q", got)
	}
}

func TestDashboardUnifiesAuthCommands(t *testing.T) {
	usages := func(input string) string {
		var found []string
		for _, suggestion := range dashboardCommandSuggestions(input) {
			found = append(found, suggestion.usage)
		}
		return strings.Join(found, "\n")
	}
	for input, want := range map[string][]string{
		"auth login ":  {"chatgpt", "claude", "antigravity"},
		"auth status ": {"codex", "claude", "antigravity"},
		"auth logout ": {"chatgpt", "claude", "antigravity"},
	} {
		items := usages(input)
		for _, item := range want {
			if !strings.Contains(items, item) {
				t.Errorf("suggestions for %q = %q, missing %q", input, items, item)
			}
		}
	}
	for _, removed := range []string{"codex", "claude", "antigravity", "harness"} {
		if _, known := dashboardCommandDescriptions[removed]; known {
			t.Errorf("the %q command should be gone", removed)
		}
		for _, suggestion := range dashboardCommandSuggestions(removed) {
			if strings.HasPrefix(suggestion.usage, removed) {
				t.Errorf("unexpected top-level suggestion %q for %q", suggestion.usage, removed)
			}
		}
	}
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"auth", "login", "antigravity"}, true},
		{[]string{"auth", "login", "gemini"}, true},
		{[]string{"auth", "login", "claude"}, true},
		{[]string{"auth", "login", "chatgpt"}, false},
		{[]string{"auth", "status", "antigravity"}, false},
		{[]string{"auth", "login", "--help"}, false},
	} {
		if got := dashboardNeedsInteractiveTerminal(tc.args); got != tc.want {
			t.Errorf("dashboardNeedsInteractiveTerminal(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestDashboardAuthLoginAutocompleteProgressiveProviders(t *testing.T) {
	usages := func(input string) []string {
		suggestions := dashboardCommandSuggestions(input)
		out := make([]string, len(suggestions))
		for i, s := range suggestions {
			out[i] = s.usage
		}
		return out
	}

	// Before typing the final "n" of "login", only "login" is suggested for login
	// (no login provider options yet).
	for _, input := range []string{"auth ", "pearl auth ", "/auth ", "auth l", "pearl auth lo", "pearl auth log"} {
		got := usages(input)
		if len(got) == 0 || got[0] != "login" {
			t.Fatalf("dashboardCommandSuggestions(%q) = %#v, want first item \"login\"", input, got)
		}
		for _, item := range got {
			if strings.HasPrefix(item, "login ") || strings.HasPrefix(item, "logout ") || item == "chatgpt" || item == "claude" || item == "antigravity" {
				t.Fatalf("dashboardCommandSuggestions(%q) leaked auth provider %q: %#v", input, item, got)
			}
		}
	}

	for _, input := range []string{"auth logi", "pearl auth logi", "/auth logi"} {
		got := usages(input)
		if !slices.Equal(got, []string{"login"}) {
			t.Fatalf("dashboardCommandSuggestions(%q) = %#v, want [\"login\"]", input, got)
		}
	}

	// Filling "login" before typing "n" completes to "... auth login ".
	for input, want := range map[string]string{
		"auth logi":       "auth login ",
		"pearl auth logi": "pearl auth login ",
		"/auth logi":      "/auth login ",
		"pearl auth l":    "pearl auth login ",
	} {
		if got := dashboardFillSuggestion(input, 0); got != want {
			t.Errorf("dashboardFillSuggestion(%q, 0) = %q, want %q", input, got, want)
		}
	}

	// As soon as the final "n" of "login" is typed (with or without trailing space),
	// the available provider options appear.
	wantProviders := []string{"chatgpt", "claude", "antigravity"}
	for _, input := range []string{
		"auth login",
		"auth login ",
		"pearl auth login",
		"pearl auth login ",
		"/auth login",
		"/auth login ",
		"pearl auth LOGIN",
	} {
		if got := usages(input); !slices.Equal(got, wantProviders) {
			t.Fatalf("dashboardCommandSuggestions(%q) = %#v, want %#v", input, got, wantProviders)
		}
	}

	// Tab completion fills the selected provider both right after "login" and after "login ".
	for _, tc := range []struct {
		input    string
		selected int
		want     string
	}{
		{"pearl auth login", 0, "pearl auth login chatgpt"},
		{"pearl auth login", 1, "pearl auth login claude"},
		{"pearl auth login", 2, "pearl auth login antigravity"},
		{"pearl auth login ", 1, "pearl auth login claude"},
		{"auth login", 2, "auth login antigravity"},
		{"/auth login", 0, "/auth login chatgpt"},
		{"pearl auth login c", 0, "pearl auth login chatgpt"},
		{"pearl auth login c", 1, "pearl auth login claude"},
		{"pearl auth login cl", 0, "pearl auth login claude"},
		{"pearl auth login gpt", 0, "pearl auth login chatgpt"},
		{"pearl auth login a", 0, "pearl auth login antigravity"},
	} {
		if got := dashboardFillSuggestion(tc.input, tc.selected); got != tc.want {
			t.Errorf("dashboardFillSuggestion(%q, %d) = %q, want %q", tc.input, tc.selected, got, tc.want)
		}
	}

	// Provider filtering and termination once a provider argument is complete.
	if got := usages("pearl auth login c"); !slices.Equal(got, []string{"chatgpt", "claude"}) {
		t.Fatalf("pearl auth login c = %#v", got)
	}
	if got := usages("pearl auth login cl"); !slices.Equal(got, []string{"claude"}) {
		t.Fatalf("pearl auth login cl = %#v", got)
	}
	if got := usages("pearl auth login gpt"); !slices.Equal(got, []string{"chatgpt"}) {
		t.Fatalf("pearl auth login gpt = %#v", got)
	}
	if got := usages("pearl auth login a"); !slices.Equal(got, []string{"antigravity"}) {
		t.Fatalf("pearl auth login a = %#v", got)
	}
	for _, input := range []string{
		"pearl auth login unknown",
		"pearl auth login claude ",
		"pearl auth login chatgpt --no-browser",
	} {
		if got := usages(input); len(got) != 0 {
			t.Fatalf("dashboardCommandSuggestions(%q) = %#v, want empty", input, got)
		}
	}

	// Same progressive autocomplete for auth logout: only "logout" until the final "t",
	// then the provider options appear.
	for _, input := range []string{"auth logo", "auth logou", "pearl auth logo", "pearl auth logou", "/auth logou"} {
		if got := usages(input); !slices.Equal(got, []string{"logout"}) {
			t.Fatalf("dashboardCommandSuggestions(%q) = %#v, want [\"logout\"]", input, got)
		}
	}
	for input, want := range map[string]string{
		"auth logou":       "auth logout ",
		"pearl auth logou": "pearl auth logout ",
		"/auth logou":      "/auth logout ",
		"pearl auth logo":  "pearl auth logout ",
	} {
		if got := dashboardFillSuggestion(input, 0); got != want {
			t.Errorf("dashboardFillSuggestion(%q, 0) = %q, want %q", input, got, want)
		}
	}
	for _, input := range []string{
		"auth logout",
		"auth logout ",
		"pearl auth logout",
		"pearl auth logout ",
		"/auth logout",
		"/auth logout ",
		"pearl auth LOGOUT",
	} {
		if got := usages(input); !slices.Equal(got, wantProviders) {
			t.Fatalf("dashboardCommandSuggestions(%q) = %#v, want %#v", input, got, wantProviders)
		}
	}
	for _, tc := range []struct {
		input    string
		selected int
		want     string
	}{
		{"pearl auth logout", 0, "pearl auth logout chatgpt"},
		{"pearl auth logout", 1, "pearl auth logout claude"},
		{"pearl auth logout", 2, "pearl auth logout antigravity"},
		{"pearl auth logout ", 0, "pearl auth logout chatgpt"},
		{"auth logout", 1, "auth logout claude"},
		{"/auth logout", 2, "/auth logout antigravity"},
		{"pearl auth logout c", 0, "pearl auth logout chatgpt"},
		{"pearl auth logout c", 1, "pearl auth logout claude"},
		{"pearl auth logout cl", 0, "pearl auth logout claude"},
		{"pearl auth logout gpt", 0, "pearl auth logout chatgpt"},
		{"pearl auth logout a", 0, "pearl auth logout antigravity"},
	} {
		if got := dashboardFillSuggestion(tc.input, tc.selected); got != tc.want {
			t.Errorf("dashboardFillSuggestion(%q, %d) = %q, want %q", tc.input, tc.selected, got, tc.want)
		}
	}
	for _, input := range []string{
		"pearl auth logout unknown",
		"pearl auth logout chatgpt ",
		"pearl auth logout claude extra",
	} {
		if got := usages(input); len(got) != 0 {
			t.Fatalf("dashboardCommandSuggestions(%q) = %#v, want empty", input, got)
		}
	}
}

func numberedBody(count int) string {
	var body strings.Builder
	for line := 1; line <= count; line++ {
		fmt.Fprintf(&body, "line %d\n", line)
	}
	return body.String()
}

func TestDashboardBodyScrollShowsTheBottomThenScrollsUp(t *testing.T) {
	var scroll dashboardBodyScroll
	composer := "input\nstatus\n"
	frame := scroll.fit(numberedBody(30), composer, 80, 10, false)
	lines := strings.Split(frame, "\n")
	if len(lines) != 10 {
		t.Fatalf("frame has %d lines:\n%s", len(lines), frame)
	}
	if lines[0] != "line 24" || lines[6] != "line 30" || lines[8] != "input" || lines[9] != "status" {
		t.Fatalf("frame =\n%s", frame)
	}
	if !strings.Contains(lines[7], "↑ 23 above") || strings.Contains(lines[7], "below") || !strings.Contains(lines[7], "PgUp") {
		t.Fatalf("hint = %q", lines[7])
	}

	if !scroll.apply("scroll_up") {
		t.Fatal("the wheel didn't scroll")
	}
	lines = strings.Split(scroll.fit(numberedBody(30), composer, 80, 10, false), "\n")
	if lines[0] != "line 21" || !strings.Contains(lines[7], "↓ 3 below") || lines[8] != "input" {
		t.Fatalf("after the wheel: %q", lines)
	}

	scroll.apply("home")
	lines = strings.Split(scroll.fit(numberedBody(30), composer, 80, 10, false), "\n")
	if lines[0] != "line 1" || strings.Contains(lines[7], "above") {
		t.Fatalf("after home: %q", lines)
	}
	scroll.apply("scroll_up")
	if scroll.offset != 23 {
		t.Fatalf("scrolled past the top: %d", scroll.offset)
	}

	scroll.apply("page_down")
	lines = strings.Split(scroll.fit(numberedBody(30), composer, 80, 10, false), "\n")
	if lines[0] != "line 7" {
		t.Fatalf("after page down: %q", lines)
	}

	scroll.apply("end")
	lines = strings.Split(scroll.fit(numberedBody(30), composer, 80, 10, false), "\n")
	if lines[6] != "line 30" {
		t.Fatalf("after end: %q", lines)
	}
	scroll.apply("scroll_down")
	if scroll.offset != 0 {
		t.Fatalf("scrolled past the bottom: %d", scroll.offset)
	}
	if scroll.apply("previous") || scroll.apply("") {
		t.Fatal("arrow keys must stay with history and suggestions")
	}
}

func TestDashboardBodyScrollFollowsNewOutputUnlessScrolledUp(t *testing.T) {
	var scroll dashboardBodyScroll
	composer := "input\n"
	scroll.fit(numberedBody(30), composer, 80, 10, false)
	lines := strings.Split(scroll.fit(numberedBody(40), composer, 80, 10, false), "\n")
	if lines[7] != "line 40" {
		t.Fatalf("at the bottom, new output should stay in view: %q", lines)
	}
	scroll.apply("page_up")
	before := strings.Split(scroll.fit(numberedBody(40), composer, 80, 10, false), "\n")
	after := strings.Split(scroll.fit(numberedBody(55), composer, 80, 10, false), "\n")
	if before[0] != after[0] || before[7] != after[7] {
		t.Fatalf("new output moved what you were reading:\n%q\n%q", before, after)
	}
	scroll.toBottom()
	lines = strings.Split(scroll.fit(numberedBody(55), composer, 80, 10, false), "\n")
	if lines[7] != "line 55" {
		t.Fatalf("a new command should go back to the bottom: %q", lines)
	}
}

func TestDashboardBodyScrollFitsShortAndTinyScreens(t *testing.T) {
	var scroll dashboardBodyScroll
	frame := scroll.fit(numberedBody(3), "input\n", 80, 10, false)
	if frame != "line 1\nline 2\nline 3\n\n\n\n\n\n\ninput" {
		t.Fatalf("short frame = %q", frame)
	}
	scroll.apply("scroll_up")
	if scroll.offset != 0 {
		t.Fatalf("nothing to scroll, offset = %d", scroll.offset)
	}
	frame = scroll.fit(numberedBody(30), "a\nb\nc\n", 80, 4, false)
	if !strings.HasSuffix(frame, "a\nb\nc") || len(strings.Split(frame, "\n")) != 4 {
		t.Fatalf("tiny frame = %q", frame)
	}
	if frame = scroll.fit(numberedBody(3), "input\n", 80, 0, false); frame != "line 1\nline 2\nline 3\ninput" {
		t.Fatalf("no height = %q", frame)
	}
}

func TestDashboardComposerStaysAtBottomWhenSendingCommand(t *testing.T) {
	now := time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC)
	const width, height = 80, 32

	jobSets := []struct {
		name string
		jobs []store.Job
	}{
		{name: "empty inbox", jobs: nil},
		{
			name: "active inbox",
			jobs: []store.Job{
				{ID: "job-1", Status: store.JobRunning, Prompt: "Run checks", CreatedAt: now},
			},
		},
	}

	states := []struct {
		name  string
		draft string
		view  dashboardCommandView
	}{
		{name: "idle", view: dashboardCommandView{model: "gpt-5", harness: "codex"}},
		{name: "typing", draft: "status", view: dashboardCommandView{model: "gpt-5", harness: "codex"}},
		{name: "running command", view: dashboardCommandView{command: "status", running: true, model: "gpt-5", harness: "codex"}},
		{name: "short command output", view: dashboardCommandView{command: "status", output: "Daemon running\n", model: "gpt-5", harness: "codex"}},
		{name: "long command output", view: dashboardCommandView{command: "help", output: numberedBody(50), model: "gpt-5", harness: "codex"}},
	}

	for _, jobSet := range jobSets {
		for _, state := range states {
			t.Run(jobSet.name+"/"+state.name, func(t *testing.T) {
				inbox := newDashboardInbox(jobSet.jobs, "")
				body, composer := inbox.parts(
					jobSet.jobs, now, width, height, false, nil, state.draft, "", 0, state.view,
				)
				var scroll dashboardBodyScroll
				frame := scroll.fit(body, composer, width, height, false)
				lines := strings.Split(frame, "\n")
				if len(lines) != height {
					t.Fatalf("frame has %d lines, want %d:\n%s", len(lines), height, frame)
				}
				composerLines := strings.Split(strings.TrimSuffix(composer, "\n"), "\n")
				bottom := lines[height-len(composerLines):]
				if !slices.Equal(bottom, composerLines) {
					t.Fatalf("composer is not pinned to bottom:\ngot bottom:\n%s\nwant composer:\n%s",
						strings.Join(bottom, "\n"), strings.Join(composerLines, "\n"))
				}
			})
		}
	}
}

func TestDashboardSequentialCommandOutputs(t *testing.T) {
	now := time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC)
	var view dashboardCommandView
	view.model = "gpt-5"
	view.harness = "codex"

	// First command completes cleanly.
	view.start("status", "")
	view.output = "Daemon running\n"
	view.running = false
	view.exitCode = 0

	// Second command exits with a non-zero status.
	view.start("usage", "")
	view.output = "Rate limit reached\n"
	view.running = false
	view.exitCode = 1

	// Third command is still running.
	view.start("accounts", "")
	view.output = "Checking accounts...\n"

	output := renderDashboardState(nil, now, 80, false, nil, "", "", 0, view)
	firstIdx := strings.Index(output, "$ pearl status")
	secondIdx := strings.Index(output, "$ pearl usage")
	thirdIdx := strings.Index(output, "$ pearl accounts")
	if firstIdx < 0 || secondIdx < 0 || thirdIdx < 0 {
		t.Fatalf("missing sequential command headers:\n%s", output)
	}
	if !(firstIdx < secondIdx && secondIdx < thirdIdx) {
		t.Fatalf("commands are not in sequential order (%d, %d, %d):\n%s", firstIdx, secondIdx, thirdIdx, output)
	}
	for _, want := range []string{"Daemon running", "done", "Rate limit reached", "exit 1", "Checking accounts...", "running"} {
		if !strings.Contains(output, want) {
			t.Fatalf("missing %q in sequential output:\n%s", want, output)
		}
	}

	// Composer stays pinned at the bottom with sequential messages.
	inbox := newDashboardInbox(nil, "")
	body, composer := inbox.parts(nil, now, 80, 36, false, nil, "", "", 0, view)
	var scroll dashboardBodyScroll
	frame := scroll.fit(body, composer, 80, 36, false)
	lines := strings.Split(frame, "\n")
	composerLines := strings.Split(strings.TrimSuffix(composer, "\n"), "\n")
	if len(lines) != 36 || !slices.Equal(lines[36-len(composerLines):], composerLines) {
		t.Fatalf("composer not pinned at bottom:\n%s", frame)
	}

	// Esc must not dismiss while the latest command is still running.
	var input composerBuffer
	var history dashboardHistory
	selected := 0
	var notice dashboardNotice
	dashboardHandleEscape(&input, &history, &view, &selected, &notice)
	if !view.hasOutput() || len(view.entries) != 2 || view.command != "accounts" {
		t.Fatalf("Esc dismissed running sequential command: %+v", view)
	}

	// Discarding the current temporary command preserves prior entries and keeps inbox unfocused.
	view.discardCurrent()
	if !view.hasOutput() || len(view.entries) != 2 || view.command != "" {
		t.Fatalf("discardCurrent failed: %+v", view)
	}
	activeInbox := newDashboardInbox([]store.Job{{ID: "j1", Status: store.JobRunning}}, "")
	if activeInbox.focused(view, "") {
		t.Fatal("inbox should not be focused while previous command entries are displayed")
	}

	// Starting another command after discardCurrent does not insert an empty entry.
	view.start("help", "")
	if len(view.entries) != 2 {
		t.Fatalf("unexpected entries count after discard+start: %d", len(view.entries))
	}
	view.running = false

	// Esc once completed clears all sequential entries.
	dashboardHandleEscape(&input, &history, &view, &selected, &notice)
	if view.hasOutput() || len(view.entries) != 0 || view.command != "" {
		t.Fatalf("Esc did not clear sequential entries: %+v", view)
	}

	// Entry cap evicts the oldest entries while keeping the newest ones.
	for i := range dashboardCommandEntriesLimit + 5 {
		view.start(fmt.Sprintf("cmd-%d", i), "")
		view.running = false
	}
	if len(view.entries) != dashboardCommandEntriesLimit {
		t.Fatalf("entries len = %d, want %d", len(view.entries), dashboardCommandEntriesLimit)
	}
	if view.entries[0].command != "cmd-4" || view.entries[len(view.entries)-1].command != fmt.Sprintf("cmd-%d", dashboardCommandEntriesLimit+3) {
		t.Fatalf("unexpected retained entries: first=%q last=%q", view.entries[0].command, view.entries[len(view.entries)-1].command)
	}
}

func TestDashboardPartsMakeTheSameScreen(t *testing.T) {
	view := dashboardCommandView{command: "help", output: numberedBody(5), model: "x", harness: "codex"}
	now := time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC)
	body, composer := renderDashboardParts(nil, now, 80, false, nil, "", "", 0, view)
	if whole := renderDashboardState(nil, now, 80, false, nil, "", "", 0, view); whole != body+composer {
		t.Fatal("the parts don't add up to the dashboard")
	}
	if strings.Contains(body, "Harness:") || !strings.Contains(body, "line 5") || !strings.Contains(composer, "Harness:") {
		t.Fatalf("body=%q composer=%q", body, composer)
	}
}

func TestStripDashboardPearlPrefix(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{name: "pearl prefix with command", input: "pearl status", want: []string{"status"}},
		{name: "capitalized pearl prefix", input: `Pearl run "fix login"`, want: []string{"run", "fix login"}},
		{name: "pearl respond", input: "pearl respond job_123", want: []string{"respond", "job_123"}},
		{name: "bare pearl", input: "pearl", want: nil},
		{name: "no pearl prefix", input: "status", want: []string{"status"}},
		{name: "double pearl strips once", input: "pearl pearl status", want: []string{"pearl", "status"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			parsed, err := parseDashboardCommand(test.input)
			if err != nil {
				t.Fatalf("parseDashboardCommand(%q) error = %v", test.input, err)
			}
			got := stripDashboardPearlPrefix(parsed)
			if !slices.Equal(got, test.want) {
				t.Fatalf("stripDashboardPearlPrefix(%q) = %#v, want %#v", test.input, got, test.want)
			}
		})
	}
}

func TestDashboardSuggestionsAndFillWorkWithPearlPrefix(t *testing.T) {
	all := dashboardCommandSuggestions(" ")
	for _, input := range []string{"pearl", "pearl ", "Pearl", "  pearl  "} {
		got := dashboardCommandSuggestions(input)
		if !slices.Equal(got, all) {
			t.Fatalf("dashboardCommandSuggestions(%q) = %#v, want full top-level list", input, got)
		}
	}
	if got := dashboardCommandSuggestions("pearls"); len(got) != 0 {
		t.Fatalf("dashboardCommandSuggestions(\"pearls\") = %#v, want none", got)
	}
	for _, input := range []string{"pearl r", "Pearl r"} {
		got := dashboardCommandSuggestions(input)
		want := dashboardCommandSuggestions("r")
		if !slices.Equal(got, want) {
			t.Fatalf("dashboardCommandSuggestions(%q) = %#v, want %#v", input, got, want)
		}
	}
	if got := dashboardCommandSuggestions("pearl daemon re"); !slices.Equal(got, dashboardCommandSuggestions("daemon re")) {
		t.Fatalf("dashboardCommandSuggestions(\"pearl daemon re\") = %#v", got)
	}
	if got := dashboardMoveSuggestion("pearl r", 0, -1); got != 2 {
		t.Fatalf("dashboardMoveSuggestion(\"pearl r\", 0, -1) = %d, want 2", got)
	}
	for input, test := range map[string]struct {
		selected int
		want     string
	}{
		"pearl":                 {selected: 0, want: "pearl run"},
		"pearl ":                {selected: 2, want: "pearl jobs"},
		"pearl r":               {selected: 1, want: "pearl respond"},
		"Pearl r":               {selected: 1, want: "Pearl respond"},
		"pearl run ":            {selected: 1, want: "pearl run --detach "},
		"pearl respond job_123": {selected: 0, want: "pearl respond job_123"},
	} {
		if got := dashboardFillSuggestion(input, test.selected); got != test.want {
			t.Fatalf("dashboardFillSuggestion(%q, %d) = %q, want %q", input, test.selected, got, test.want)
		}
	}

	jobs := []store.Job{
		{ID: "release prep", Status: store.JobPending, Prompt: "prepare release"},
		{ID: "quiet-otter", Status: store.JobWaitingInput, Question: "Which port?"},
	}
	if got := dashboardCommandSuggestionsWithJobs("pearl run rel", jobs); len(got) != 1 || got[0].usage != "release prep" {
		t.Fatalf("pearl run suggestions = %#v", got)
	}
	if got := dashboardFillSuggestionWithJobs("pearl run rel", 0, jobs); got != `pearl run release\ prep` {
		t.Fatalf("filled pearl run suggestion = %q", got)
	}
	if got := dashboardCommandSuggestionsWithJobs("pearl respond ", jobs); len(got) != 1 || got[0].usage != "quiet-otter" {
		t.Fatalf("pearl respond suggestions = %#v", got)
	}
	if got := dashboardFillSuggestionWithJobs("pearl respond qu", 0, jobs); got != "pearl respond quiet-otter" {
		t.Fatalf("filled pearl respond suggestion = %q", got)
	}
	if got := dashboardCommandSuggestionsWithJobs("pearl jobs view rel", jobs); len(got) != 1 || got[0].usage != "release prep" {
		t.Fatalf("pearl jobs view suggestions = %#v", got)
	}

	output := renderDashboardWithSelection(
		jobs,
		time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC),
		80,
		false,
		nil,
		"pearl r",
		"",
		1,
	)
	for _, expected := range []string{"├", "│ › respond  Open the answer editor", "Tab to fill"} {
		if !strings.Contains(output, expected) {
			t.Fatalf("dashboard with pearl prefix is missing %q:\n%s", expected, output)
		}
	}
	bareOutput := renderDashboardWithSelection(
		jobs,
		time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC),
		80,
		false,
		nil,
		"pearl",
		"",
		0,
	)
	if !strings.Contains(bareOutput, "├") || !strings.Contains(bareOutput, "│ › run  Run or retry a job") {
		t.Fatalf("dashboard with bare pearl is missing suggestions:\n%s", bareOutput)
	}
}

func TestDashboardHistorySavesDraftAndStepsAcrossWrappedMultilineEntries(t *testing.T) {
	var history dashboardHistory
	history.add("status")
	history.add("job \"line one\nline two that wraps past narrow width\"")
	history.add("jobs")

	var input composerBuffer
	input.set("wip draft")
	var scroll dashboardBodyScroll
	selected := 0
	var notice dashboardNotice

	apply := func(action string) {
		dashboardApplyComposerAction(action, 20, &input, &history, &scroll, &selected, &notice, nil)
	}

	// Entering history from a non-empty draft with no suggestions saves it.
	apply("previous")
	if input.text != "jobs" || !history.browsing {
		t.Fatalf("first previous = %q browsing=%v", input.text, history.browsing)
	}
	// Stepping onto a multiline/wrapped entry must not trap Up/Down.
	apply("previous")
	if !strings.HasPrefix(input.text, "job \"line one\n") || !history.browsing {
		t.Fatalf("second previous = %q browsing=%v", input.text, history.browsing)
	}
	apply("previous")
	if input.text != "status" || !history.browsing {
		t.Fatalf("third previous was trapped by multiline entry: %q", input.text)
	}
	// Stepping down past newest restores the saved draft.
	apply("next")
	apply("next")
	apply("next")
	if input.text != "wip draft" || history.browsing {
		t.Fatalf("next past newest did not restore draft: %q browsing=%v", input.text, history.browsing)
	}

	// Moving cursor left exits history browsing so edits apply to the recalled command.
	apply("previous")
	apply("collapse")
	if history.browsing || input.text != "jobs" || input.cursor != 3 {
		t.Fatalf("cursor edit did not exit history browsing: %#v browsing=%v", input, history.browsing)
	}
}

func TestDashboardEmptyComposerDelegatesHomeAndEndToBodyScroll(t *testing.T) {
	var scroll dashboardBodyScroll
	scroll.fit(numberedBody(30), "input\nstatus\n", 80, 10, false)
	var input composerBuffer
	var history dashboardHistory
	selected := 0
	var notice dashboardNotice

	dashboardApplyComposerAction("home", 73, &input, &history, &scroll, &selected, &notice, nil)
	if scroll.offset != 23 {
		t.Fatalf("empty composer Home did not scroll body to top: offset=%d", scroll.offset)
	}
	dashboardApplyComposerAction("end", 73, &input, &history, &scroll, &selected, &notice, nil)
	if scroll.offset != 0 {
		t.Fatalf("empty composer End did not scroll body to bottom: offset=%d", scroll.offset)
	}

	// Non-empty composer keeps Home/End for cursor navigation.
	input.set("status")
	dashboardApplyComposerAction("home", 73, &input, &history, &scroll, &selected, &notice, nil)
	if input.cursor != 0 || scroll.offset != 0 {
		t.Fatalf("non-empty Home moved scroll instead of cursor: cursor=%d offset=%d", input.cursor, scroll.offset)
	}
}

func TestDashboardEscapeTiers(t *testing.T) {
	var history dashboardHistory
	history.add("jobs")
	var input composerBuffer
	input.set("draft in progress")
	commandView := dashboardCommandView{command: "status", output: "ok\n"}
	selected := 2
	notice := errorNotice("some notice")

	// Tier 1: while browsing history, Esc restores the saved draft.
	recalled, ok := history.previousFrom(input.text)
	if !ok {
		t.Fatal("expected history recall")
	}
	input.set(recalled)
	dashboardHandleEscape(&input, &history, &commandView, &selected, &notice)
	if input.text != "draft in progress" || history.browsing || selected != 0 || notice.text != "" {
		t.Fatalf("tier 1 Esc failed: text=%q browsing=%v selected=%d notice=%q", input.text, history.browsing, selected, notice.text)
	}
	if commandView.command == "" {
		t.Fatal("tier 1 Esc prematurely dismissed command output")
	}

	// Tier 2: with non-empty draft, Esc clears the draft.
	dashboardHandleEscape(&input, &history, &commandView, &selected, &notice)
	if input.text != "" || commandView.command == "" {
		t.Fatalf("tier 2 Esc failed: text=%q command=%q", input.text, commandView.command)
	}

	// Tier 3: with empty draft and completed command output, Esc dismisses output.
	dashboardHandleEscape(&input, &history, &commandView, &selected, &notice)
	if commandView.command != "" {
		t.Fatalf("tier 3 Esc did not dismiss completed output: %#v", commandView)
	}

	// Running command output must not be dismissed by Esc.
	runningView := dashboardCommandView{command: "run docs", running: true}
	dashboardHandleEscape(&input, &history, &runningView, &selected, &notice)
	if runningView.command == "" || !runningView.running {
		t.Fatalf("Esc dismissed running command output: %#v", runningView)
	}
}

func TestDashboardValidateCommandPreservesDraftOnRejection(t *testing.T) {
	for _, test := range []struct {
		name       string
		input      string
		running    bool
		wantAccept bool
		wantClear  bool
		wantNotice string
		wantLevel  dashboardNoticeLevel
	}{
		{name: "blocked while running", input: "status", running: true, wantNotice: "Wait for the running command", wantLevel: noticeError},
		{name: "parse error", input: `job "unclosed`, wantNotice: "missing closing", wantLevel: noticeError},
		{name: "unknown command", input: `jbo "long prompt"`, wantNotice: "Invalid command", wantLevel: noticeError},
		{name: "invalid jobs subcommand", input: "jobs bad", wantNotice: "Invalid command", wantLevel: noticeError},
		{name: "invalid archive flag", input: "archive --nope", wantNotice: "Usage: archive [--all]", wantLevel: noticeError},
		{name: "invalid autonomous flag", input: "autonomous --nope", wantNotice: "Usage: autonomous", wantLevel: noticeError},
		{name: "invalid respond args", input: "respond", wantNotice: "Usage: respond <job-id>", wantLevel: noticeError},
		{name: "invalid clear args", input: "clear extra", wantNotice: "Usage: clear", wantLevel: noticeError},
		{name: "clear blocked while running", input: "clear", running: true, wantNotice: "Wait for the running command", wantLevel: noticeError},
		{name: "bare slash rejected", input: "/", wantNotice: "Invalid command", wantLevel: noticeError},
		{name: "bare pearl clears", input: "pearl", wantClear: true, wantNotice: "already open", wantLevel: noticeInfo},
		{name: "dashboard clears", input: "dashboard", wantClear: true, wantNotice: "already open", wantLevel: noticeInfo},
		{name: "valid status accepted", input: "status", wantAccept: true},
		{name: "valid jobs --all accepted", input: "jobs --all", wantAccept: true},
		{name: "valid clear accepted", input: "clear", wantAccept: true},
		{name: "slash command accepted", input: "/jobs --all", wantAccept: true},
		{name: "slash clear accepted", input: "/clear", wantAccept: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, notice, clearInput, accepted := dashboardValidateCommand(test.input, test.running)
			if accepted != test.wantAccept || clearInput != test.wantClear {
				t.Fatalf("validate(%q, running=%v) = accept:%v clear:%v notice:%+v",
					test.input, test.running, accepted, clearInput, notice)
			}
			if test.wantNotice != "" {
				if !strings.Contains(notice.text, test.wantNotice) {
					t.Fatalf("notice = %q, want substring %q", notice.text, test.wantNotice)
				}
				if notice.level != test.wantLevel {
					t.Fatalf("notice level = %d, want %d", notice.level, test.wantLevel)
				}
			}
		})
	}
}

func TestRenderDashboardNoticeSeverityColors(t *testing.T) {
	now := time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC)
	for _, test := range []struct {
		name      string
		notice    string
		level     dashboardNoticeLevel
		wantColor string
	}{
		{name: "error", notice: "Invalid command", level: noticeError, wantColor: ansiRed},
		{name: "success", notice: "Model: claude-opus-4-6", level: noticeSuccess, wantColor: ansiGreen},
		{name: "info", notice: "Model unchanged: claude-opus-4-6", level: noticeInfo, wantColor: ansiCyan},
	} {
		t.Run(test.name, func(t *testing.T) {
			colored := renderDashboardState(nil, now, 80, true, nil, "", test.notice, 0, dashboardCommandView{noticeLevel: test.level})
			want := test.wantColor + test.notice + ansiReset
			if !strings.Contains(colored, want) {
				t.Fatalf("colored notice missing %q:\n%q", want, colored)
			}
			plain := renderDashboardState(nil, now, 80, false, nil, "", test.notice, 0, dashboardCommandView{noticeLevel: test.level})
			if strings.Contains(plain, "\x1b[") || !strings.Contains(plain, test.notice) {
				t.Fatalf("plain notice invalid:\n%q", plain)
			}
		})
	}
}

func TestRenderDashboardWorkspaceEmptyAndWaitingInputHints(t *testing.T) {
	now := time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, "pearl-cli")

	// True first run: 0 jobs in workspace.
	firstRun := renderDashboardState(nil, now, 100, false, nil, "", "", 0, dashboardCommandView{
		model:     "gpt-5.4",
		workspace: root,
	})
	for _, want := range []string{
		"No active jobs. Pearl is waiting for work.",
		`Try "job <prompt>", "autonomous", "model", or press Space for all commands`,
		"Workspace: " + displayJobDirectory(root),
	} {
		if !strings.Contains(firstRun, want) {
			t.Fatalf("first-run dashboard missing %q:\n%s", want, firstRun)
		}
	}

	// Idle workspace with pending and finished jobs shows counts without leaking job IDs.
	idleJobs := []store.Job{
		{ID: "pending-one", Status: store.JobPending, WorkspaceRoot: root, Prompt: "secret pending"},
		{ID: "done-one", Status: store.JobCompleted, WorkspaceRoot: root, Prompt: "secret done"},
		{ID: "failed-one", Status: store.JobFailed, WorkspaceRoot: root, Prompt: "secret failed"},
	}
	idleWithHistory := renderDashboardState(idleJobs, now, 100, false, nil, "", "", 0, dashboardCommandView{
		workspace: root,
	})
	if !strings.Contains(idleWithHistory, `1 pending · 2 finished — type "jobs" to browse or Space for commands`) {
		t.Fatalf("idle summary hint missing:\n%s", idleWithHistory)
	}
	if strings.Contains(idleWithHistory, "pending-one") || strings.Contains(idleWithHistory, "done-one") {
		t.Fatalf("idle summary leaked inactive job IDs:\n%s", idleWithHistory)
	}

	// Active waiting_input job shows respond command hint below Question.
	waitingJobs := []store.Job{
		{ID: "deploy prod", Status: store.JobWaitingInput, Question: "Which region?", WorkspaceRoot: root, CreatedAt: now},
	}
	waitingOutput := renderDashboardState(waitingJobs, now, 100, false, nil, "", "", 0, dashboardCommandView{
		workspace: root,
	})
	if !strings.Contains(waitingOutput, "Question: Which region?\n  → respond deploy\\ prod\n") {
		t.Fatalf("waiting job missing respond hint below question:\n%s", waitingOutput)
	}
}

func TestDashboardAutocompleteNormalizationProgressiveTabSlashAndClear(t *testing.T) {
	jobs := []store.Job{
		{ID: "release prep", Status: store.JobPending, Prompt: "prepare release"},
		{ID: "fix-auth-bug", Status: store.JobPending, Prompt: "fix auth"},
		{ID: "auth-api", Status: store.JobPending, Prompt: "auth api"},
	}

	// Leading/double spaces and quotes normalize cleanly on Tab fill.
	for input, want := range map[string]string{
		"  r":         "run",
		"run  rel":    `run release\ prep`,
		`run "rel`:    `run release\ prep`,
		`/run  "rel`:  `/run release\ prep`,
		"run auth":    "run auth-api",
		"run bug":     "run fix-auth-bug",
		"/m":          "/model",
		"/":           "/run",
		"/jobs --a":   "/jobs --all",
		"archive --a": "archive --all",
		"cle":         "clear",
		"run":         "run ",
		"respond":     "respond ",
		"jobs":        "jobs ",
		"folder":      "folder ",
		"pearl run":   "pearl run ",
		"/run":        "/run ",
		"status":      "status",
		"clear":       "clear",
	} {
		if got := dashboardFillSuggestionWithJobs(input, 0, jobs); got != want {
			t.Errorf("dashboardFillSuggestionWithJobs(%q, 0) = %q, want %q", input, got, want)
		}
	}

	// Slash prefix lists all top-level commands on bare "/".
	all := dashboardCommandSuggestions(" ")
	if got := dashboardCommandSuggestions("/"); !slices.Equal(got, all) {
		t.Fatalf("dashboardCommandSuggestions(\"/\") did not return all top-level commands: %#v", got)
	}
	if got := dashboardCommandSuggestions("/r"); !slices.Equal(got, dashboardCommandSuggestions("r")) {
		t.Fatalf("dashboardCommandSuggestions(\"/r\") = %#v", got)
	}
	if got := dashboardCommandSuggestions("archive "); len(got) != 1 || got[0].usage != "--all" {
		t.Fatalf("archive suggestions = %#v", got)
	}
}

func TestDashboardAutocompleteFoldersAndSubstringJobMatching(t *testing.T) {
	jobs := []store.Job{
		{ID: "fix-auth-bug", Status: store.JobPending, Prompt: "fix auth"},
		{ID: "auth-api", Status: store.JobPending, Prompt: "auth api"},
		{ID: "billing-auth", Status: store.JobWaitingInput, Question: "Retry?"},
		{ID: "auth-waiting", Status: store.JobWaitingInput, Question: "Proceed?"},
	}
	folders := []store.Folder{
		{Name: "api-backend", WorkspaceRoot: "/work/api"},
		{Name: "backend", WorkspaceRoot: "/work/backend"},
		{Name: "my app", WorkspaceRoot: "/work/my-app"},
	}

	// Prefix matches rank before substring matches across run, jobs view, and respond.
	runMatches := dashboardCommandSuggestionsWithJobs("run auth", jobs)
	if len(runMatches) != 2 || runMatches[0].usage != "auth-api" || runMatches[1].usage != "fix-auth-bug" {
		t.Fatalf("run substring ranking = %#v", runMatches)
	}
	viewMatches := dashboardCommandSuggestionsWithJobs("jobs view auth", jobs)
	if len(viewMatches) != 4 || viewMatches[0].usage != "auth-api" || viewMatches[1].usage != "auth-waiting" {
		t.Fatalf("jobs view substring ranking = %#v", viewMatches)
	}
	respondMatches := dashboardCommandSuggestionsWithJobs("respond auth", jobs)
	if len(respondMatches) != 2 || respondMatches[0].usage != "auth-waiting" || respondMatches[1].usage != "billing-auth" {
		t.Fatalf("respond substring ranking = %#v", respondMatches)
	}

	// Folder autocomplete for folder edit/remove and job ... --folder.
	editMatches := dashboardCommandSuggestionsWithContext("folder edit back", jobs, folders)
	if len(editMatches) != 2 || editMatches[0].usage != "backend" || editMatches[1].usage != "api-backend" {
		t.Fatalf("folder edit suggestions = %#v", editMatches)
	}
	if got := dashboardFillSuggestionWithContext("folder edit back", 0, jobs, folders); got != "folder edit backend" {
		t.Fatalf("folder edit fill = %q", got)
	}
	if got := dashboardFillSuggestionWithContext("folder remove my", 0, jobs, folders); got != `folder remove my\ app` {
		t.Fatalf("folder remove fill = %q", got)
	}

	jobFolderMatches := dashboardCommandSuggestionsWithContext(`job "fix tests" --folder back`, jobs, folders)
	if len(jobFolderMatches) != 2 || jobFolderMatches[0].usage != "backend" || jobFolderMatches[1].usage != "api-backend" {
		t.Fatalf("job --folder suggestions = %#v", jobFolderMatches)
	}
	if got := dashboardFillSuggestionWithContext(`job "fix tests" --folder "my`, 0, jobs, folders); got != `job "fix tests" --folder my\ app` {
		t.Fatalf("job --folder fill = %q", got)
	}
	if got := dashboardFillSuggestionWithContext(`job "fix tests" --folder back`, 1, jobs, folders); got != `job "fix tests" --folder api-backend` {
		t.Fatalf("job --folder substring fill = %q", got)
	}
}

func TestRenderDashboardDropdownStylesUsageAndDescriptionInColor(t *testing.T) {
	now := time.Date(2026, time.August, 19, 12, 30, 0, 0, time.UTC)
	colored := renderDashboardState(nil, now, 80, true, nil, "r", "", 1, dashboardCommandView{})
	if !strings.Contains(colored, ansiBold+ansiCyan+"› respond"+ansiReset+ansiCyan+"  Open the answer editor") {
		t.Fatalf("selected suggestion missing bold-cyan usage + cyan description:\n%q", colored)
	}
	if !strings.Contains(colored, "  run"+ansiDim+"  Run or retry a job"+ansiReset) {
		t.Fatalf("unselected suggestion missing bright usage + dim description:\n%q", colored)
	}
	// Stripping ANSI escapes from colored dropdown rows must preserve exact terminal width.
	for _, line := range strings.Split(strings.TrimSuffix(colored, "\n"), "\n") {
		plain := dashboardOutputText(line)
		if strings.HasPrefix(plain, "│") && len([]rune(plain)) != 80 {
			t.Fatalf("colored composer row width = %d, want 80: %q", len([]rune(plain)), plain)
		}
	}
}
