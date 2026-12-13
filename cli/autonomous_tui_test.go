package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
)

var autonomousTestTime = time.Date(2026, time.August, 20, 12, 0, 0, 0, time.UTC)

func autonomousTestDetails() store.AutonomousDetails {
	return store.AutonomousDetails{
		Session: store.AutonomousSession{
			ID: "auto_1", Goal: "ship", Status: store.AutonomousRunning, WorkspaceRoot: "/work/pearl",
			Orchestrator: store.AutonomousModel{Provider: "claude", ID: "opus", Name: "Opus 5.5"},
			AllModels:    true, MaxSubagents: 4, CreatedAt: autonomousTestTime,
		},
	}
}

func TestActivityComesFromWhatsSavedNotWhenTheScreenOpened(t *testing.T) {
	details := autonomousTestDetails()
	finished := autonomousTestTime.Add(5 * time.Second)
	details.Turns = []store.AutonomousTurn{{Turn: 1, Outcome: "Started 1 job", StartedAt: autonomousTestTime, FinishedAt: &finished}}
	details.Jobs = []store.Job{{ID: "amber-otter", Status: store.JobCompleted, AssignedModel: "claude-opus-5-5"}}
	details.Events = []store.Event{
		{Sequence: 1, JobID: "amber-otter", Data: store.JobQueued, CreatedAt: autonomousTestTime.Add(4 * time.Second)},
		{Sequence: 2, JobID: "amber-otter", Data: store.JobRunning, CreatedAt: autonomousTestTime.Add(6 * time.Second)},
		{Sequence: 3, JobID: "amber-otter", Data: store.JobCompleted, CreatedAt: autonomousTestTime.Add(9 * time.Second)},
	}
	var text []string
	activity := buildAutonomousActivity(details)
	for _, entry := range activity {
		text = append(text, entry.Text)
	}
	want := []string{
		"session started", "created amber-otter · queued · Opus 5.5", "orchestrator · Started 1 job",
		"amber-otter · queued → running", "amber-otter · running → completed",
	}
	if strings.Join(text, "|") != strings.Join(want, "|") {
		t.Fatalf("activity = %q", text)
	}
	if !activity[0].At.Equal(autonomousTestTime) {
		t.Errorf("session started at %v", activity[0].At)
	}
	end := autonomousTestTime.Add(time.Minute)
	details.Session.FinishedAt = &end
	details.Session.Status = store.AutonomousCancelled
	if last := buildAutonomousActivity(details); last[len(last)-1].Text != "session cancelled" {
		t.Errorf("last = %+v", last[len(last)-1])
	}
}

func TestStatsCountJobsAndTime(t *testing.T) {
	details := autonomousTestDetails()
	details.Jobs = []store.Job{
		{Status: store.JobCompleted, Verification: "passed"},
		{Status: store.JobCompleted, Verification: "failed"},
		{Status: store.JobRunning}, {Status: store.JobQueued}, {Status: store.JobFailed},
		{Status: store.JobInterrupted}, {Status: store.JobWaitingInput}, {Status: store.JobCancelled},
	}
	details.Turns = []store.AutonomousTurn{{Turn: 3}}
	got := autonomousStats(details, autonomousTestTime.Add(64*time.Second))
	for _, want := range []string{
		"Elapsed 1m 04s", "8 created", "2 completed", "1 running", "1 queued", "1 need your answer",
		"2 failed", "1 cancelled", "1 tests passed", "1 tests failed", "Turn 3",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	finished := autonomousTestTime.Add(5 * time.Second)
	details.Session.FinishedAt = &finished
	if got := autonomousStats(details, autonomousTestTime.Add(time.Hour)); !strings.Contains(got, "Elapsed 5s") {
		t.Errorf("a finished session's clock kept going: %q", got)
	}
	for _, test := range []struct {
		elapsed time.Duration
		want    string
	}{{-time.Second, "0s"}, {42 * time.Second, "42s"}, {64 * time.Second, "1m 04s"}, {125 * time.Minute, "2h 05m"}} {
		if got := autonomousDuration(test.elapsed); got != test.want {
			t.Errorf("%v = %q", test.elapsed, got)
		}
	}
}

func TestScreenShowsReasoningWhileTheOrchestratorThinks(t *testing.T) {
	details := autonomousTestDetails()
	now := autonomousTestTime.Add(42 * time.Second)
	details.Turns = []store.AutonomousTurn{{Turn: 1, StartedAt: autonomousTestTime}}
	output := renderAutonomousScreen(details, nil, 80, 24, false, now)
	for _, want := range []string{"Opus 5.5 is thinking · turn 1 · 42s", "Waiting for the model's first words", "Elapsed 42s", "hasn't started any yet"} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q:\n%s", want, output)
		}
	}
	details.Turns[0].Reasoning = "The game needs sprites first, so I'll start there."
	output = renderAutonomousScreen(details, nil, 80, 24, false, now)
	if !strings.Contains(output, "The game needs sprites first") {
		t.Errorf("the reasoning isn't shown:\n%s", output)
	}
	details.Turns[0].DecisionBytes = 4300
	output = renderAutonomousScreen(details, nil, 80, 24, false, now)
	if !strings.Contains(output, "writing jobs · 4.2 KB") {
		t.Errorf("the decision's progress isn't shown:\n%s", output)
	}
	finished := autonomousTestTime.Add(50 * time.Second)
	details.Turns[0].FinishedAt = &finished
	details.Jobs = []store.Job{{ID: "a", Status: store.JobRunning}}
	output = renderAutonomousScreen(details, nil, 80, 24, false, now)
	if !strings.Contains(output, "Waiting for a job to report back · 1 still going") || !strings.Contains(output, "The game needs sprites first") {
		t.Errorf("between turns:\n%s", output)
	}
}

func TestScreenSaysWhenTheModelHasGoneQuiet(t *testing.T) {
	details := autonomousTestDetails()
	spoke := autonomousTestTime.Add(10 * time.Second)
	details.Turns = []store.AutonomousTurn{{Turn: 2, StartedAt: autonomousTestTime, UpdatedAt: &spoke, DecisionBytes: 300}}
	output := renderAutonomousScreen(details, nil, 80, 24, false, spoke.Add(30*time.Second))
	if strings.Contains(output, "quiet") {
		t.Errorf("30 seconds isn't worth mentioning:\n%s", output)
	}
	output = renderAutonomousScreen(details, nil, 80, 24, false, spoke.Add(90*time.Second))
	if !strings.Contains(output, "Opus 5.5 has been quiet for 1m 30s · turn 2") {
		t.Errorf("the silence isn't shown:\n%s", output)
	}
}

func TestReasoningPanelShowsTheEndOfLongText(t *testing.T) {
	details := autonomousTestDetails()
	details.Turns = []store.AutonomousTurn{{Turn: 1, StartedAt: autonomousTestTime, Reasoning: "FIRST " + strings.Repeat("word ", 800) + "LAST"}}
	output := renderAutonomousScreen(details, nil, 80, 24, false, autonomousTestTime)
	if !strings.Contains(output, "LAST") || strings.Contains(output, "FIRST") {
		t.Errorf("the panel should follow the newest words:\n%s", output)
	}
}

func TestScreenStaysOnOneScreenAndKeepsItsFooter(t *testing.T) {
	details := autonomousTestDetails()
	details.Session.Plan = strings.Repeat("plan ", 100)
	for range 40 {
		details.Jobs = append(details.Jobs, store.Job{ID: "job", Status: store.JobRunning, Prompt: "p"})
	}
	details.Turns = []store.AutonomousTurn{{Turn: 1, StartedAt: autonomousTestTime, Reasoning: strings.Repeat("word ", 500)}}
	for _, size := range [][2]int{{80, 24}, {80, 12}, {32, 16}, {120, 50}} {
		output := renderAutonomousScreenAt(details, nil, size[0], size[1], false, "THE-HINT", autonomousTestTime)
		lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
		if len(lines) != size[1] {
			t.Errorf("%v: %d lines", size, len(lines))
		}
		if !strings.Contains(lines[len(lines)-1], "THE-HINT") {
			t.Errorf("%v lost the footer:\n%s", size, output)
		}
		if !strings.Contains(lines[0], "Pearl autonomous") {
			t.Errorf("%v lost the title:\n%s", size, output)
		}
		for _, line := range lines {
			if width := len([]rune(line)); width > max(32, size[0]) {
				t.Errorf("%v: line is %d wide: %q", size, width, line)
			}
		}
	}
}

// The frame ends without a new line, so the screen can't scroll its title away.
func TestScreenFrameDoesntScrollTheTerminal(t *testing.T) {
	details := autonomousTestDetails()
	frame := listTerminalFrame(renderAutonomousScreen(details, nil, 80, 24, false, autonomousTestTime))
	if strings.HasSuffix(frame, "\n") || strings.Count(frame, "\r\n") != 23 {
		t.Fatalf("%d line breaks, ends with a break: %v", strings.Count(frame, "\r\n"), strings.HasSuffix(frame, "\n"))
	}
}

func TestVisibleJobsPutWorkInProgressFirst(t *testing.T) {
	var jobs []store.Job
	for _, entry := range [][2]string{{"a", store.JobCompleted}, {"b", store.JobRunning}, {"c", store.JobCompleted}, {"d", store.JobQueued}, {"e", store.JobCompleted}} {
		jobs = append(jobs, store.Job{ID: entry[0], Status: entry[1]})
	}
	var ids []string
	for _, job := range autonomousVisibleJobs(jobs, 3) {
		ids = append(ids, job.ID)
	}
	if strings.Join(ids, "") != "bde" {
		t.Fatalf("ids = %v", ids)
	}
	if len(autonomousVisibleJobs(jobs, 9)) != 5 {
		t.Fatal("jobs that fit were dropped")
	}
}

func TestJobRowShowsTimeModelAndCurrentStep(t *testing.T) {
	started := autonomousTestTime
	job := store.Job{ID: "amber", Status: store.JobRunning, AssignedModel: "claude-opus-5-5", Prompt: "fix the parser\nmore", StartedAt: &started}
	row := renderAutonomousJob(job, "shell: go test", 100, false, autonomousTestTime.Add(62*time.Second))
	for _, want := range []string{"amber", "running", "1m 02s", "Opus 5.5 · shell: go test"} {
		if !strings.Contains(row, want) {
			t.Errorf("missing %q in %q", want, row)
		}
	}
	if strings.Contains(row, "fix the parser") {
		t.Errorf("a running job should show its step: %q", row)
	}
	finished := autonomousTestTime.Add(10 * time.Second)
	job.Status, job.FinishedAt, job.Verification = store.JobCompleted, &finished, "failed"
	row = renderAutonomousJob(job, "shell: go test", 100, false, autonomousTestTime.Add(time.Hour))
	for _, want := range []string{"10s", "tests failed", "fix the parser"} {
		if !strings.Contains(row, want) {
			t.Errorf("missing %q in %q", want, row)
		}
	}
	if strings.Contains(row, "more") {
		t.Errorf("only the prompt's first line: %q", row)
	}
	if width := len([]rune(renderAutonomousJob(job, "x", 40, false, autonomousTestTime))); width > 40 {
		t.Errorf("row is %d wide", width)
	}
}

func TestFullReasoningViewScrollsThroughEveryTurn(t *testing.T) {
	finished := autonomousTestTime.Add(30 * time.Second)
	screen := autonomousScreen{details: autonomousTestDetails()}
	screen.details.Session.Plan = "my plan"
	screen.details.Turns = []store.AutonomousTurn{
		{Turn: 1, Trigger: "Session started", Reasoning: "START " + strings.Repeat("word ", 400), Outcome: "Started 2 jobs", StartedAt: autonomousTestTime, FinishedAt: &finished},
		{Turn: 2, Trigger: "amber completed", Reasoning: "Now the docs. END", StartedAt: finished},
	}
	if result := screen.handleKey('t'); result != autonomousScreenRefresh || !screen.showReasoning {
		t.Fatalf("t = %v", result)
	}
	output := screen.frame("Esc back", 80, 24, false, finished)
	if !strings.Contains(output, "Now the docs. END") || strings.Contains(output, "START") {
		t.Errorf("it should open on the newest words:\n%s", output)
	}
	if lines := strings.Count(output, "\n"); lines != 24 {
		t.Errorf("%d lines", lines)
	}
	if !screen.applyAction("home") {
		t.Fatal("home wasn't handled")
	}
	output = screen.frame("Esc back", 80, 24, false, finished)
	for _, want := range []string{"Current plan", "my plan", "Turn 1", "Session started", "START"} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q at the top:\n%s", want, output)
		}
	}
	screen.applyAction("next")
	screen.applyAction("end")
	output = screen.frame("Esc back", 80, 24, false, finished)
	if !strings.Contains(output, "END") || !strings.Contains(output, "t or Esc back") {
		t.Errorf("at the end:\n%s", output)
	}
	if result := screen.handleKey(escapeKey); result != autonomousScreenRefresh || screen.showReasoning {
		t.Fatalf("Esc = %v, still showing %v", result, screen.showReasoning)
	}
	if result := screen.handleKey(escapeKey); result != autonomousScreenLeave {
		t.Fatalf("second Esc = %v", result)
	}
}

func TestStopNeedsTwoPresses(t *testing.T) {
	screen := autonomousScreen{details: autonomousTestDetails()}
	if result := screen.handleKey('x'); result != autonomousScreenRefresh || !screen.confirmStop {
		t.Fatalf("first x = %v", result)
	}
	if !strings.Contains(screen.frame("Esc back", 100, 24, false, autonomousTestTime), "Press x again") {
		t.Error("the confirmation isn't shown")
	}
	screen.handleKey('z')
	if screen.confirmStop {
		t.Fatal("another key should cancel it")
	}
	screen.handleKey('x')
	if result := screen.handleKey('x'); result != autonomousScreenStop {
		t.Fatalf("second x = %v", result)
	}
	screen.details.Session.Status = store.AutonomousCompleted
	if result := screen.handleKey('x'); result != autonomousScreenStay {
		t.Fatalf("x on a finished session = %v", result)
	}
}

func TestScreenShowsGoalSettingsAndSummary(t *testing.T) {
	details := autonomousTestDetails()
	details.Session.Status = store.AutonomousCompleted
	details.Session.Summary = "Release checks passed."
	output := renderAutonomousScreen(details, nil, 100, 24, false, autonomousTestTime)
	for _, want := range []string{
		"Pearl autonomous", "COMPLETED", "Goal: ship", "pearl", "Orchestrator: Opus 5.5", "Subagents: all models", "Max 4 at once", "Release checks passed.",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q:\n%s", want, output)
		}
	}
	if strings.Contains(output, "\x1b[") {
		t.Errorf("no-color screen has ANSI escapes: %q", output)
	}
	if strings.Contains(output, "x stop") {
		t.Error("a finished session still offers to stop")
	}
	if !strings.Contains(output, "r refresh") {
		t.Errorf("footer hint is missing r refresh:\n%s", output)
	}
}

func TestAutonomousOutcomeBannerWrapsAndAppearsInReasoningView(t *testing.T) {
	longError := "orchestrator failed because the upstream provider returned 503 after three retries while scheduling final verification jobs"
	details := autonomousTestDetails()
	details.Session.Status = store.AutonomousFailed
	details.Session.Error = longError

	for _, size := range [][2]int{{80, 24}, {80, 12}, {32, 16}} {
		output := renderAutonomousScreen(details, nil, size[0], size[1], false, autonomousTestTime)
		lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
		if len(lines) != size[1] {
			t.Fatalf("%v: got %d lines, want %d", size, len(lines), size[1])
		}
		footer := lines[len(lines)-1]
		if !strings.Contains(footer, "Esc detach") || strings.Contains(footer, "upstream provider") {
			t.Fatalf("%v: footer mixed hint and error: %q", size, footer)
		}
	}

	colored := renderAutonomousScreen(details, nil, 80, 24, true, autonomousTestTime)
	if !strings.Contains(colored, ansiBold+ansiRed+"Error:") || !strings.Contains(colored, "final verification jobs") {
		t.Fatalf("error banner not wrapped and red:\n%s", colored)
	}

	var scroll dashboardBodyScroll
	reasoning := renderAutonomousReasoningAt(details, &scroll, 80, 24, false, autonomousTestTime)
	if !strings.Contains(reasoning, "Session error") || !strings.Contains(reasoning, "final verification jobs") {
		t.Fatalf("full reasoning view omitted session error:\n%s", reasoning)
	}

	details.Session.Status = store.AutonomousCompleted
	details.Session.Error = ""
	details.Session.Summary = "Implemented the full feature set and verified every test suite across packages."
	summaryColored := renderAutonomousScreen(details, nil, 80, 24, true, autonomousTestTime)
	if !strings.Contains(summaryColored, ansiBold+ansiGreen+"Summary:") || !strings.Contains(summaryColored, "every test suite") {
		t.Fatalf("summary banner not wrapped and green/bold:\n%s", summaryColored)
	}
	scroll = dashboardBodyScroll{}
	summaryReasoning := renderAutonomousReasoningAt(details, &scroll, 80, 24, false, autonomousTestTime)
	if !strings.Contains(summaryReasoning, "Session summary") || !strings.Contains(summaryReasoning, "every test suite") {
		t.Fatalf("full reasoning view omitted session summary:\n%s", summaryReasoning)
	}
}

func TestAutonomousJobsOverflowCountAndPausedQuestion(t *testing.T) {
	details := autonomousTestDetails()
	details.Session.Status = store.AutonomousWaitingInput
	for index := range 12 {
		status := store.JobCompleted
		question := ""
		if index == 11 {
			status = store.JobWaitingInput
			question = "Should we keep the legacy flag?\nMore details."
		}
		details.Jobs = append(details.Jobs, store.Job{
			ID:       "job-" + string(rune('a'+index)),
			Status:   status,
			Prompt:   "work item",
			Question: question,
		})
	}
	output := renderAutonomousScreen(details, nil, 100, 24, false, autonomousTestTime)
	if !strings.Contains(output, "JOBS (showing ") || !strings.Contains(output, " of 12)") {
		t.Fatalf("missing jobs overflow count:\n%s", output)
	}
	if !strings.Contains(output, `Paused: job-l asks "Should we keep the legacy flag? More details."`) {
		t.Fatalf("paused status missing waiting job ID and question:\n%s", output)
	}
	if !strings.Contains(output, "asks: Should we keep the legacy flag?") {
		t.Fatalf("waiting job row missing question:\n%s", output)
	}
}

func TestAutonomousReasoningVimScrollRedrawsLocally(t *testing.T) {
	screen := autonomousScreen{details: autonomousTestDetails(), showReasoning: true}
	screen.details.Turns = []store.AutonomousTurn{
		{Turn: 1, StartedAt: autonomousTestTime, Reasoning: strings.Repeat("word ", 400)},
	}
	screen.frame("Esc detach", 80, 24, false, autonomousTestTime)
	for _, key := range []rune{'k', 'j', 'g', 'G'} {
		if result := screen.handleKey(key); result != autonomousScreenRedraw {
			t.Fatalf("reasoning key %q returned %v, want autonomousScreenRedraw", key, result)
		}
	}
}

func TestAutonomousJobSelectionAndInlineSubViews(t *testing.T) {
	details := autonomousTestDetails()
	details.Jobs = []store.Job{
		{ID: "job-one", Status: store.JobRunning, Prompt: "first task"},
		{ID: "job-two", Status: store.JobWaitingInput, Prompt: "second task", Question: "Which branch?"},
	}
	screen := autonomousScreen{details: details, allowJobActions: true}

	firstFrame := screen.frame("Esc detach", 100, 24, false, autonomousTestTime)
	if !strings.Contains(firstFrame, "› job-one") || !strings.Contains(firstFrame, "Enter view") || strings.Contains(firstFrame, "Space answer") {
		t.Fatalf("initial selection frame wrong:\n%s", firstFrame)
	}
	if result := screen.handleKey(' '); result != autonomousScreenStay {
		t.Fatalf("Space on running job = %v, want stay", result)
	}

	// Move down to waiting job with j and verify Space answer appears.
	if result := screen.handleKey('j'); result != autonomousScreenRedraw {
		t.Fatalf("j = %v, want redraw", result)
	}
	secondFrame := screen.frame("Esc detach", 100, 24, false, autonomousTestTime)
	if !strings.Contains(secondFrame, "› job-two") || !strings.Contains(secondFrame, "Space answer") {
		t.Fatalf("waiting job selection frame wrong:\n%s", secondFrame)
	}
	if result := screen.handleKey('\r'); result != autonomousScreenViewJob {
		t.Fatalf("Enter = %v, want autonomousScreenViewJob", result)
	}
	if result := screen.handleKey(' '); result != autonomousScreenRespondJob {
		t.Fatalf("Space on waiting job = %v, want autonomousScreenRespondJob", result)
	}

	// Inline job details sub-view.
	sections, err := buildJobViewSections(jobDetails{Job: details.Jobs[1]})
	if err != nil {
		t.Fatal(err)
	}
	screen.jobView = &autonomousJobDetailsView{job: details.Jobs[1], sections: sections, keepSelected: true}
	jobFrame := screen.frame("Esc detach", 80, 24, false, autonomousTestTime)
	if !strings.Contains(jobFrame, "Pearl job: job-two") || !strings.Contains(jobFrame, "Esc back") {
		t.Fatalf("inline job view frame wrong:\n%s", jobFrame)
	}
	if result := screen.handleKey(escapeKey); result != autonomousScreenRefresh || screen.jobView != nil {
		t.Fatalf("Esc from job view = %v, jobView=%v", result, screen.jobView)
	}

	// Inline response editor sub-view.
	screen.responseView = &responseEditor{job: details.Jobs[1]}
	respFrame := screen.frame("Esc detach", 80, 24, false, autonomousTestTime)
	if !strings.Contains(respFrame, "Respond to job-two") || !strings.Contains(respFrame, "Which branch?") {
		t.Fatalf("inline response view frame wrong:\n%s", respFrame)
	}
	for _, key := range "main" {
		if result := screen.handleKey(key); result != autonomousScreenRedraw {
			t.Fatalf("typing %q in response view = %v", key, result)
		}
	}
	if result := screen.handleKey('\r'); result != autonomousScreenSubmitResponse || screen.responseView.answer.text != "main" {
		t.Fatalf("Enter in response view = %v, text=%q", result, screen.responseView.answer.text)
	}
	if result := screen.handleKey(escapeKey); result != autonomousScreenRedraw || screen.responseView == nil || !screen.responseView.confirmDiscard || screen.responseView.answer.text != "main" {
		t.Fatalf("first Esc should preserve the draft and request confirmation: result=%v, responseView=%v", result, screen.responseView)
	}
	if result := screen.handleKey(escapeKey); result != autonomousScreenRefresh || screen.responseView != nil {
		t.Fatalf("second Esc in response view = %v, responseView=%v", result, screen.responseView)
	}
}

func TestAutonomousPasteBufferTerminatesEvenWhenOversized(t *testing.T) {
	var paste autonomousPasteBuffer
	paste.start()
	var got string
	var tooBig, done bool
	for _, ch := range "hello\nworld\x1b[201~" {
		got, tooBig, done = paste.push(ch)
	}
	if !done || tooBig || got != "hello\nworld" || paste.active {
		t.Fatalf("normal paste: got=%q tooBig=%v done=%v active=%v", got, tooBig, done, paste.active)
	}

	paste.start()
	for range dashboardDraftLimit + 100 {
		if _, _, done = paste.push('a'); done {
			t.Fatal("oversized paste terminated prematurely")
		}
	}
	for _, ch := range "\x1b[201~" {
		got, tooBig, done = paste.push(ch)
	}
	if !done || !tooBig || got != "" || paste.active {
		t.Fatalf("oversized paste: got=%q tooBig=%v done=%v active=%v", got, tooBig, done, paste.active)
	}

	// Split escape sequence across a bufio.Reader chunk boundary arrives as escapeKey (-1) + "[201~".
	paste.start()
	for _, ch := range "chunked" {
		if _, _, done = paste.push(ch); done {
			t.Fatal("chunked paste terminated prematurely")
		}
	}
	if _, _, done = paste.push(escapeKey); done {
		t.Fatal("paste ended on lone escapeKey")
	}
	for _, ch := range "[201~" {
		got, tooBig, done = paste.push(ch)
	}
	if !done || tooBig || got != "chunked" || paste.active {
		t.Fatalf("split-boundary paste: got=%q tooBig=%v done=%v active=%v", got, tooBig, done, paste.active)
	}
}
