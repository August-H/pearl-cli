package cli

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
)

func TestJobsListScreenIsSelectableScrollableAndColored(t *testing.T) {
	now := time.Date(2026, time.August, 19, 17, 30, 0, 0, time.Local)
	statuses := []string{
		store.JobPending,
		store.JobRunning,
		store.JobCompleted,
		store.JobFailed,
		store.JobWaitingInput,
	}
	jobs := make([]store.Job, 0, len(statuses))
	for index, status := range statuses {
		jobs = append(jobs, store.Job{
			ID: fmt.Sprintf("job-%d", index), Status: status,
			Prompt: "prompt for job", CreatedAt: now,
		})
	}

	screen := renderJobsListScreen(jobs, 80, 8, 3, 2, true)
	for _, expected := range []string{
		"Pearl", "ID", "STATUS", "CREATED", "PROMPT",
		"job-2", "job-3", "job-4", "› ",
		ansiRed + jobsListCell(store.JobFailed, 13) + ansiReset,
		"Enter view", "Space retry", "d archive", "4/5",
	} {
		if !strings.Contains(screen.Frame, expected) {
			t.Fatalf("jobs list screen is missing %q:\n%s", expected, screen.Frame)
		}
	}
	if strings.Contains(screen.Frame, "job-0") || strings.Contains(screen.Frame, "job-1") {
		t.Fatalf("jobs list ignored its scroll offset:\n%s", screen.Frame)
	}
}

func BenchmarkJobsListLongPrompts(b *testing.B) {
	jobs := make([]store.Job, 1000)
	prompt := strings.Repeat("Run tests for this project\n", 1000)
	for index := range jobs {
		jobs[index] = store.Job{ID: fmt.Sprintf("job-%d", index), Prompt: prompt, Status: store.JobPending}
	}
	state := newJobsListState(jobs, jobsListMode{})
	b.ReportAllocs()
	for b.Loop() {
		state.screen(90, 24, true)
	}
}

func TestJobsListFilterDropsReplacedAndArchivedRows(t *testing.T) {
	state := newJobsListState([]store.Job{{ID: "old", Prompt: "Match"}}, jobsListMode{
		allowActions: true,
		archiveJob:   func(string) error { return nil },
	})
	state.filter = "match"
	state.applyFilter()
	jobs := []store.Job{
		{ID: "first", Prompt: strings.Repeat("unrelated ", 100) + "MATCH"},
		{ID: "second", Prompt: "other"},
	}
	state.setJobs(jobs, nil)
	if len(state.entries) != 1 || state.entries[0].job != &jobs[0] {
		t.Fatal("filter did not use the full prompt in the new snapshot")
	}
	state.archiveSelected()
	if len(state.entries) != 0 || jobs[1].ID != "" {
		t.Fatal("archive left a visible row or stale backing job")
	}
	state.handle(escapeKey, "", time.Now())
	if len(state.entries) != 1 || state.entries[0].job.ID != "second" || state.entries[0].job != &jobs[0] {
		t.Fatal("clearing the filter restored stale rows")
	}
}

func TestJobsListFooterShowsTheSelectedSpaceAction(t *testing.T) {
	tests := []struct {
		status string
		label  string
	}{
		{status: store.JobWaitingInput, label: "Space answer"},
		{status: store.JobPending, label: "Space run"},
		{status: store.JobFailed, label: "Space retry"},
		{status: store.JobRunning, label: ""},
	}
	for _, test := range tests {
		footer := jobsListFooter([]store.Job{{Status: test.status}}, 0, "Esc back")
		if test.label != "" && !strings.Contains(footer, test.label) {
			t.Fatalf("%s footer = %q, want %q", test.status, footer, test.label)
		}
		if test.label == "" && strings.Contains(footer, "Space ") {
			t.Fatalf("%s footer has an invalid Space action: %q", test.status, footer)
		}
		if !strings.Contains(footer, "d archive") {
			t.Fatalf("%s footer is missing archive: %q", test.status, footer)
		}
	}

	confirmation := renderJobsListScreenWithFooter(
		[]store.Job{{ID: "polar-hare", Status: store.JobFailed}},
		80, 10, 0, 0, false, "Esc back", "Archive polar-hare? y confirm · n cancel",
	)
	if !strings.Contains(confirmation.Frame, "Archive polar-hare? y confirm · n cancel") {
		t.Fatalf("archive confirmation is missing:\n%s", confirmation.Frame)
	}
}

func TestArchivedJobsListHasNoRunOrArchiveActions(t *testing.T) {
	jobs := []store.Job{{ID: "polar-hare", Status: store.JobFailed}}
	footer := archivedJobsListFooter(jobs, 0, "Esc back")
	if footer != "Esc back · ↑/↓ navigate · Enter view" {
		t.Fatalf("archive footer = %q", footer)
	}
	screen := renderJobsListScreenWithTitleAndFooter(
		jobs, 80, 10, 0, 0, false, "Esc back", footer, "Pearl archive",
	)
	for _, expected := range []string{"Pearl archive", "polar-hare", "Enter view"} {
		if !strings.Contains(screen.Frame, expected) {
			t.Fatalf("archive list is missing %q:\n%s", expected, screen.Frame)
		}
	}
	if strings.Contains(screen.Frame, "Space ") || strings.Contains(screen.Frame, "d archive") {
		t.Fatalf("archive list exposes active-job actions:\n%s", screen.Frame)
	}
}

func TestJobsListUsesCompactColumnsInNarrowTerminal(t *testing.T) {
	layout := calculateJobsListLayout(30)
	if layout.CreatedWidth != 0 || layout.PromptWidth != 0 ||
		layout.IDWidth+layout.StatusWidth+4 != 30 {
		t.Fatalf("narrow jobs layout = %#v", layout)
	}
	screen := renderJobsListScreen([]store.Job{{
		ID: "small-job", Status: store.JobPending, Prompt: "hidden prompt",
		CreatedAt: time.Now(),
	}}, 30, 8, 0, 0, false)
	if !strings.Contains(screen.Frame, "small-job") || strings.Contains(screen.Frame, "PROMPT") {
		t.Fatalf("narrow jobs screen =\n%s", screen.Frame)
	}
}

func TestJobsListSpaceBuildsTerminalPromptCommands(t *testing.T) {
	tests := []struct {
		status  string
		command string
	}{
		{status: store.JobPending, command: "run release\\ prep"},
		{status: store.JobCompleted, command: "retry release\\ prep"},
		{status: store.JobFailed, command: "retry release\\ prep"},
		{status: store.JobCancelled, command: "retry release\\ prep"},
		{status: store.JobInterrupted, command: "retry release\\ prep"},
		{status: store.JobWaitingInput, command: "respond release\\ prep"},
		{status: store.JobRunning, command: ""},
	}
	for _, test := range tests {
		job := store.Job{ID: "release prep", Status: test.status}
		if got := jobsListPreloadCommand(job); got != test.command {
			t.Fatalf("%s dashboard preload = %q, want %q", test.status, got, test.command)
		}
	}
}

func TestJobsListShellPreloadQuotesMetacharacters(t *testing.T) {
	job := store.Job{ID: "a;id$(reboot)`x`", Status: store.JobPending}
	got := jobsListShellPreloadCommand(job)
	want := "run " + shellEscapeArgument(job.ID)
	if got != want {
		t.Fatalf("shell preload = %q, want %q", got, want)
	}
	folder := jobsListShellFolderJobCommand(`docs;rm -rf /`)
	if folder != "job --folder "+shellEscapeArgument(`docs;rm -rf /`)+" " {
		t.Fatalf("shell folder preload = %q", folder)
	}
}

func TestJobsWheelNavigationCombinesReportsFromOneTick(t *testing.T) {
	var wheel listWheelNavigation
	now := time.Date(2026, time.October, 10, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		after  time.Duration
		action string
		want   string
	}{
		{0, "scroll_down", "scroll_down"},
		{2 * time.Millisecond, "scroll_down", ""},
		{8 * time.Millisecond, "scroll_down", ""},
		{20 * time.Millisecond, "scroll_down", ""},
		{150 * time.Millisecond, "scroll_down", "scroll_down"},
		{152 * time.Millisecond, "scroll_down", ""},
		{153 * time.Millisecond, "scroll_up", "scroll_up"},
		{154 * time.Millisecond, "scroll_up", ""},
		{155 * time.Millisecond, "next", "next"},
		{156 * time.Millisecond, "scroll_up", "scroll_up"},
		{157 * time.Millisecond, "", ""},
		{158 * time.Millisecond, "scroll_up", ""},
	} {
		if got := wheel.filter(test.action, now.Add(test.after)); got != test.want {
			t.Fatalf("at %s filter(%q) = %q, want %q", test.after, test.action, got, test.want)
		}
	}
}

func TestListWheelNavigationAcceleratesDuringSustainedScrolling(t *testing.T) {
	var wheel listWheelNavigation
	now := time.Date(2026, time.October, 10, 12, 0, 0, 0, time.UTC)
	earlySteps, lateSteps := 0, 0
	for elapsed := time.Duration(0); elapsed < time.Second; elapsed += 5 * time.Millisecond {
		if wheel.filter("scroll_down", now.Add(elapsed)) != "" {
			if elapsed < 250*time.Millisecond {
				earlySteps++
			} else if elapsed >= 750*time.Millisecond {
				lateSteps++
			}
		}
	}
	if earlySteps < 5 || lateSteps <= earlySteps || lateSteps < 12 {
		t.Fatalf("swipe did not accelerate smoothly: early steps %d, late steps %d", earlySteps, lateSteps)
	}
	// An isolated tick after a pause must remain a single step even after a
	// fast swipe, so every item can still be reached deliberately.
	if wheel.filter("scroll_down", now.Add(2*time.Second)) == "" {
		t.Fatal("paused swipe did not reset immediately")
	}
	if wheel.filter("scroll_down", now.Add(2*time.Second+20*time.Millisecond)) != "" {
		t.Fatal("isolated tick repeated at the accelerated rate")
	}
}

func TestJobsListFilterAndEscapeClearOrder(t *testing.T) {
	now := time.Now()
	jobs := []store.Job{
		{ID: "alpha-job", Status: store.JobCompleted, Verification: "failed", Prompt: "refactor parser", WorkspaceRoot: "/work/app", CreatedAt: now},
		{ID: "beta-job", Status: store.JobWaitingInput, Prompt: "pick database", WorkspaceRoot: "/work/api", CreatedAt: now},
		{ID: "gamma-job", Status: store.JobRunning, Prompt: "run tests", WorkspaceRoot: "/work/app", Folder: "docs", CreatedAt: now},
	}
	folders := []store.Folder{{Name: "docs", WorkspaceRoot: "/work/app", CreatedAt: now}}
	state := newJobsListState(jobs, jobsListMode{
		title: "Pearl", allowActions: true, showWorkspace: true, folders: folders,
	})

	// Press / and type "waiting api" -> matches only beta-job.
	state.handle('/', "", now)
	for _, ch := range "waiting api" {
		state.handle(ch, "", now)
	}
	if len(state.entries) != 1 || state.entries[0].job.ID != "beta-job" {
		t.Fatalf("filtered entries = %+v, want only beta-job", state.entries)
	}
	// Lock filter with Enter.
	state.handle('\r', "", now)
	if state.filtering || state.filter != "waiting api" {
		t.Fatalf("after Enter filtering=%v filter=%q", state.filtering, state.filter)
	}
	frame := state.screen(80, 10, false).Frame
	if !strings.Contains(frame, "Pearl · /waiting api") || !strings.Contains(frame, "Esc clear") {
		t.Fatalf("locked filter frame missing indicators:\n%s", frame)
	}

	// First Esc clears filter instead of exiting.
	if _, done, redraw := state.handle(escapeKey, "", now); done || !redraw || state.filter != "" {
		t.Fatalf("Esc should clear filter first: done=%v redraw=%v filter=%q", done, redraw, state.filter)
	}
	if len(state.entries) != 3 {
		t.Fatalf("entries after clearing filter = %d, want 3", len(state.entries))
	}

	// Filter with no matches displays actionable empty message.
	state.handle('/', "", now)
	for _, ch := range "zzzzz" {
		state.handle(ch, "", now)
	}
	emptyFrame := state.screen(80, 10, false).Frame
	if !strings.Contains(emptyFrame, `No matches for "zzzzz"`) {
		t.Fatalf("missing no-match empty state:\n%s", emptyFrame)
	}
}

func TestJobsListFilterFindsJobsInVisibleFolders(t *testing.T) {
	jobs, folders := testFolderBoard()
	jobs = append(jobs, store.Job{ID: "remote", Folder: "elsewhere", WorkspaceRoot: "/other", Prompt: "write"})
	state := newJobsListState(jobs, jobsListMode{
		title: "Pearl", allowActions: true, workspace: "/work/site", folders: folders,
	})
	now := time.Now()
	if frame := state.screen(80, 10, false).Frame; !strings.Contains(frame, "/ filter") {
		t.Fatalf("missing filter shortcut on a folder row:\n%s", frame)
	}
	state.handle('/', "", now)
	if frame := state.screen(80, 10, false).Frame; !strings.Contains(frame, "includes jobs in folders") {
		t.Fatalf("missing filter scope hint:\n%s", frame)
	}
	for _, ch := range "write" {
		state.handle(ch, "", now)
	}
	if got := strings.Join(entryNames(state.entries), ","); got != "docs-one" {
		t.Fatalf("workspace matches = %s", got)
	}
	if frame := state.screen(80, 10, false).Frame; !strings.Contains(frame, "[docs] write") {
		t.Fatalf("missing folder context:\n%s", frame)
	}
	state.handle('\r', "", now)
	if result, done, _ := state.handle('\r', "", now); !done || result.JobID != "docs-one" {
		t.Fatalf("opening a nested match = %+v, done=%v", result, done)
	}
	state.handle(escapeKey, "", now)
	if got := strings.Join(entryNames(state.entries), ","); got != "docs/,loose-job,orphan" {
		t.Fatalf("clearing filter left folders expanded: %s", got)
	}
	state.handle('\r', "", now)
	for _, ch := range "/fix" {
		state.handle(ch, "", now)
	}
	if len(state.entries) != 0 || state.openFolder != "docs" {
		t.Fatalf("search inside docs escaped the folder: %v", entryNames(state.entries))
	}

	all := newJobsListState(jobs, jobsListMode{showWorkspace: true, folders: folders})
	for _, ch := range "/write" {
		all.handle(ch, "", now)
	}
	if got := strings.Join(entryNames(all.entries), ","); got != "docs-one,remote" {
		t.Fatalf("all-workspace matches = %s", got)
	}
}

func TestJobsListFolderFilterFollowsRefreshAndArchive(t *testing.T) {
	jobs, folders := testFolderBoard()
	state := newJobsListState(jobs, jobsListMode{
		allowActions: true, showWorkspace: true, folders: folders,
		archiveJob: func(string) error { return nil },
	})
	now := time.Now()
	for _, ch := range "/docs pending\r" {
		state.handle(ch, "", now)
	}
	if got := strings.Join(entryNames(state.entries), ","); got != "docs-one" {
		t.Fatalf("folder and status matches = %s", got)
	}
	updated := append([]store.Job{{ID: "new", Folder: "docs", Status: store.JobPending}}, jobs...)
	state.setJobs(updated, folders)
	if entry, ok := state.current(); !ok || entry.job == nil || entry.job.ID != "docs-one" {
		t.Fatal("refresh lost the selected folder job")
	}
	state.handle('d', "", now)
	state.handle('y', "", now)
	if got := strings.Join(entryNames(state.entries), ","); got != "new" {
		t.Fatalf("matches after archiving = %s", got)
	}
	state.handle('/', "", now)
	state.handle(21, "", now)
	if got := strings.Join(entryNames(state.entries), ","); got != "docs/,elsewhere/,loose-job,far-job,orphan" {
		t.Fatalf("Ctrl+U did not restore collapsed rows: %s", got)
	}
}

func TestJobsListRefreshShiftTabAndSetJobsPreservesSelection(t *testing.T) {
	now := time.Now()
	jobs := []store.Job{
		{ID: "job-a", Status: store.JobRunning, Prompt: "first", CreatedAt: now},
		{ID: "job-b", Status: store.JobPending, Prompt: "second", CreatedAt: now},
		{ID: "job-c", Status: store.JobCompleted, Prompt: "third", CreatedAt: now},
	}
	refreshCalls := 0
	var refreshErr error
	updated := []store.Job{
		{ID: "job-new", Status: store.JobQueued, Prompt: "newest", CreatedAt: now},
		{ID: "job-a", Status: store.JobCompleted, Prompt: "first", CreatedAt: now},
		{ID: "job-b", Status: store.JobRunning, Prompt: "second", CreatedAt: now},
		{ID: "job-c", Status: store.JobCompleted, Prompt: "third", CreatedAt: now},
	}
	state := newJobsListState(jobs, jobsListMode{
		title:        "Pearl",
		allowActions: true,
		refreshJobs: func() ([]store.Job, []store.Folder, error) {
			refreshCalls++
			if refreshErr != nil {
				return nil, nil, refreshErr
			}
			return updated, nil, nil
		},
	})
	// Move down twice to job-c, then Shift+Tab back to job-b.
	state.handle('j', "", now)
	state.handle('j', "", now)
	if entry, _ := state.current(); entry.job.ID != "job-c" {
		t.Fatalf("selected = %q, want job-c", entry.job.ID)
	}
	state.handle(0, "previous_field", now)
	if entry, _ := state.current(); entry.job.ID != "job-b" {
		t.Fatalf("after Shift+Tab selected = %q, want job-b", entry.job.ID)
	}

	// Press r to refresh: job-b should remain selected even after job-new is inserted above it.
	state.handle('r', "", now)
	if refreshCalls != 1 || state.notice != "Refreshed" {
		t.Fatalf("refresh calls=%d notice=%q", refreshCalls, state.notice)
	}
	if entry, _ := state.current(); entry.job.ID != "job-b" {
		t.Fatalf("after refresh selected = %q, want job-b", entry.job.ID)
	}

	// Refresh failure reports an error notice without losing current entries.
	refreshErr = errors.New("daemon unavailable")
	state.handle('r', "", now)
	if !strings.Contains(state.notice, "Refresh failed: daemon unavailable") {
		t.Fatalf("error notice = %q", state.notice)
	}
}

func TestJobsListFooterReservesPositionAt80ColumnsAndShowsEmptyHints(t *testing.T) {
	now := time.Now()
	jobs := []store.Job{
		{ID: "alpha", Status: store.JobWaitingInput, Prompt: "answer me", WorkspaceRoot: "/work/repo", CreatedAt: now},
		{ID: "beta", Status: store.JobPending, Prompt: "next", WorkspaceRoot: "/work/repo", CreatedAt: now},
	}
	state := newJobsListState(jobs, jobsListMode{
		title:        "Pearl",
		allowActions: true,
		workspace:    "/work/repo",
		refreshJobs:  func() ([]store.Job, []store.Folder, error) { return jobs, nil, nil },
	})
	state.notice = "Archived previous-long-job-id"
	frame := state.screen(80, 10, false).Frame
	lines := strings.Split(strings.TrimSuffix(frame, "\n"), "\n")
	footer := lines[len(lines)-1]
	if !strings.HasSuffix(footer, "1/2") {
		t.Fatalf("80-col footer dropped position counter: %q", footer)
	}
	if len([]rune(footer)) > 80 {
		t.Fatalf("80-col footer overflowed (%d runes): %q", len([]rune(footer)), footer)
	}

	emptyLocal := newJobsListState(nil, jobsListMode{title: "Pearl", allowActions: true, workspace: "/work/repo"}).screen(80, 10, false).Frame
	if !strings.Contains(emptyLocal, "pearl jobs --all") || !strings.Contains(emptyLocal, `pearl job "..."`) {
		t.Fatalf("workspace empty hint missing:\n%s", emptyLocal)
	}
	emptyArchive := newJobsListState(nil, jobsListMode{title: "Pearl archive", workspace: "/work/repo"}).screen(80, 10, false).Frame
	if !strings.Contains(emptyArchive, "pearl archive --all") {
		t.Fatalf("archive empty hint missing:\n%s", emptyArchive)
	}
}

func TestJobsListMarksCompletedJobsWithFailedTests(t *testing.T) {
	now := time.Date(2026, time.August, 19, 17, 30, 0, 0, time.Local)
	jobs := []store.Job{
		{ID: "broken-tests", Status: store.JobCompleted, Verification: "failed", Prompt: "update handler", CreatedAt: now},
		{ID: "green-tests", Status: store.JobCompleted, Verification: "passed", Prompt: "clean refactor", CreatedAt: now},
	}
	colored := renderJobsListScreen(jobs, 90, 8, 0, 0, true).Frame
	if !strings.Contains(colored, ansiGreen+"completed"+ansiReset+" "+ansiRed+"!"+ansiReset) {
		t.Fatalf("missing red ! marker on completed job with failed tests:\n%q", colored)
	}
	if !strings.Contains(colored, ansiRed+"tests failed · "+ansiReset) {
		t.Fatalf("missing red tests failed prompt prefix:\n%q", colored)
	}

	plain := renderJobsListScreen(jobs, 90, 8, 0, 0, false).Frame
	if strings.Contains(plain, "\x1b[") {
		t.Fatalf("plain jobs list leaked ANSI escapes:\n%q", plain)
	}
	if !strings.Contains(plain, "completed !") || !strings.Contains(plain, "tests failed · update handler") {
		t.Fatalf("plain jobs list missing failed-tests marker:\n%s", plain)
	}
	// Passing job must not get the failed-tests marker.
	for _, line := range strings.Split(plain, "\n") {
		if strings.Contains(line, "green-tests") && strings.Contains(line, "tests failed") {
			t.Fatalf("passing job was marked tests failed: %q", line)
		}
	}
}
