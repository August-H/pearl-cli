package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/store"
)

func TestRespondResumesWaitingJobWithMultilineAnswer(t *testing.T) {
	client := startTestDaemon(t, &userInputRunner{})
	directory := t.TempDir()
	t.Chdir(directory)
	job, err := client.submit(context.Background(), "pick a color", directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.startJob(context.Background(), job.ID); err != nil {
		t.Fatal(err)
	}
	waitForTestJobStatus(t, client, job.ID, store.JobWaitingInput)
	setRespondTestInput(t, "Blue please\nUse a light shade.\n")
	output, exitCode := captureTestStdout(t, func() int { return Run([]string{"respond", job.ID}) })
	if exitCode != 0 || !strings.Contains(output, "continued with Blue please\nUse a light shade.") {
		t.Fatalf("respond exit=%d output=%q", exitCode, output)
	}
	if !strings.Contains(output, "Which color should I use?") {
		t.Fatalf("missing question: %q", output)
	}
	waitForTestJobStatus(t, client, job.ID, store.JobCompleted)
}

func TestRespondDetachQueuesAnswerAndFollowUpWithoutStreaming(t *testing.T) {
	client := startTestDaemon(t, perJobAskRunner{})
	directory := t.TempDir()
	t.Chdir(directory)
	ctx := context.Background()
	job, err := client.submitNamed(ctx, "design & review", "pick a color", directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.startJob(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	waitForTestJobStatus(t, client, job.ID, store.JobWaitingInput)

	setRespondTestInput(t, "  \n")
	stderr, code := captureTestStderr(t, func() int { return Run([]string{"respond", "--detach"}) })
	if code != 1 || !strings.Contains(stderr, "answer cannot be empty") {
		t.Fatalf("empty detached answer exit=%d stderr=%q", code, stderr)
	}

	for _, tc := range []struct {
		args   []string
		answer string
	}{
		{[]string{"respond", "--detach"}, "Blue\nUse a light shade."},
		{[]string{"respond", "--detach", job.ID}, "Also update the icon."},
	} {
		setRespondTestInput(t, tc.answer+"\n")
		output, code := captureTestStdout(t, func() int { return Run(tc.args) })
		want := job.ID + ": queued\nAttach: " + shellJobHint("attach", job.ID) + "\n"
		if code != 0 || output != want {
			t.Fatalf("%v exit=%d output=%q, want %q", tc.args, code, output, want)
		}
		waitForTestJobStatus(t, client, job.ID, store.JobCompleted)
		finished, err := client.job(ctx, job.ID)
		if err != nil || finished.Result != "continued with "+tc.answer {
			t.Fatalf("%v result=%q err=%v", tc.args, finished.Result, err)
		}
	}
}

func TestRespondHelpAndInvalidArguments(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	for _, args := range [][]string{{"respond", "--help"}, {"help", "respond"}, {"respond", "help"}} {
		output, code := captureTestStdout(t, func() int { return Run(args) })
		for _, want := range []string{"pearl respond [--detach] [job-id]", "stdin", "pearl attach"} {
			if code != 0 || !strings.Contains(output, want) {
				t.Fatalf("%v exit=%d missing %q in %q", args, code, want, output)
			}
		}
	}
	for _, args := range [][]string{{"respond", "--unknown"}, {"respond", "--detach", "a", "b"}} {
		stderr, code := captureTestStderr(t, func() int { return Run(args) })
		if code != 2 || !strings.Contains(stderr, "Usage: pearl respond") {
			t.Fatalf("%v exit=%d stderr=%q", args, code, stderr)
		}
	}
}

func TestResponseEditorEditingAndSubmission(t *testing.T) {
	editor := &responseEditor{}
	if submit, cancel := editor.handleKey('\r'); submit || cancel || editor.notice == "" {
		t.Fatal("empty answer was accepted")
	}
	editor.addText("Blue\r\nplease\x1b\x00")
	if editor.answer.text != "Blue\nplease" {
		t.Fatalf("paste = %q", editor.answer.text)
	}
	editor.applyAction("home", 80)
	editor.addText("yes, ")
	editor.applyAction("end", 80)
	editor.handleKey(127)
	editor.handleKey('é')
	if submit, cancel := editor.handleKey(0); submit || cancel || editor.answer.text != "Blue\nyes, pleasé\n" {
		t.Fatalf("Ctrl+Space should add a newline: %q", editor.answer.text)
	}
	if submit, cancel := editor.handleKey('\n'); submit || cancel || editor.answer.text != "Blue\nyes, pleasé\n\n" {
		t.Fatalf("Ctrl+J should add a newline: %q", editor.answer.text)
	}
	if submit, cancel := editor.handleKey(composerNewlineKey); submit || cancel || editor.answer.text != "Blue\nyes, pleasé\n\n\n" {
		t.Fatalf("Shift+Enter should add a newline: %q", editor.answer.text)
	}
	if submit, cancel := editor.handleKey('\r'); !submit || cancel {
		t.Fatal("Enter did not submit")
	}
	for _, key := range []rune{3, 4} {
		if submit, cancel := editor.handleKey(key); submit || !cancel {
			t.Fatalf("key %d did not cancel", key)
		}
	}
	// Non-empty draft requires two Esc presses to discard.
	if submit, cancel := editor.handleKey(escapeKey); submit || cancel || !strings.Contains(editor.notice, "Press Esc again to discard draft") {
		t.Fatalf("first Esc on non-empty draft = (%v,%v) notice=%q", submit, cancel, editor.notice)
	}
	// Editing resets discard confirmation.
	editor.handleKey('!')
	if editor.confirmDiscard || editor.notice != "" {
		t.Fatalf("typing did not reset discard confirmation: confirm=%v notice=%q", editor.confirmDiscard, editor.notice)
	}
	if submit, cancel := editor.handleKey(escapeKey); submit || cancel {
		t.Fatal("Esc after edit should ask for confirmation again")
	}
	if submit, cancel := editor.handleKey(escapeKey); submit || !cancel {
		t.Fatal("second Esc did not cancel non-empty draft")
	}
	// Empty draft cancels on the first Esc press.
	empty := &responseEditor{}
	if submit, cancel := empty.handleKey(escapeKey); submit || !cancel {
		t.Fatal("Esc on empty draft did not cancel immediately")
	}
}

func TestResponseEditorShowsQuestionAndAnswerWithinTerminal(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {40, 16}, {20, 12}} {
		editor := &responseEditor{job: store.Job{ID: "colors", Status: store.JobWaitingInput, Question: "Which color?\nPlease explain why."}}
		editor.addText("Blue\nSky")
		frame := editor.render(size[0], size[1], false)
		for _, want := range []string{"Which color?", "Answer", "Blue", "█", "Enter send"} {
			if !strings.Contains(frame, want) {
				t.Fatalf("size %v missing %q:\n%s", size, want, frame)
			}
		}
		lines := strings.Split(frame, "\n")
		if len(lines) > size[1] {
			t.Fatalf("size %v overflowed height: %d", size, len(lines))
		}
		for _, line := range lines {
			if len([]rune(line)) > size[0] {
				t.Fatalf("size %v overflowed width: %q", size, line)
			}
		}
	}
}

func TestResponseEditorScrollsLongQuestionWithoutLosingAnswer(t *testing.T) {
	editor := &responseEditor{job: store.Job{Status: store.JobWaitingInput, Question: strings.Repeat("Details\n", 50) + "Final question?"}}
	editor.addText("My answer")
	editor.render(60, 20, false)
	for range 20 {
		editor.applyAction("page_down", 60)
	}
	frame := editor.render(60, 20, false)
	if !strings.Contains(frame, "Final question?") || !strings.Contains(frame, "My answer") {
		t.Fatalf("scroll lost question or answer:\n%s", frame)
	}
	editor.applyAction("page_up", 60)
	if editor.questionScroll == 0 {
		t.Fatal("page up should move by one page")
	}
}

func TestRespondValidatesJobBeforeReadingAnswer(t *testing.T) {
	for _, status := range []string{store.JobPending, store.JobQueued, store.JobRunning} {
		if err := validateRespondJob(store.Job{ID: "job", Status: status}); err == nil {
			t.Fatalf("accepted %s job", status)
		}
	}
	for _, status := range []string{store.JobWaitingInput, store.JobCompleted, store.JobFailed, store.JobCancelled, store.JobInterrupted} {
		if err := validateRespondJob(store.Job{ID: "job", Status: status}); err != nil {
			t.Fatalf("rejected %s job: %v", status, err)
		}
	}
}

func TestReadResponsePreservesLinesAndRejectsEmptyOrOversizedAnswers(t *testing.T) {
	answer, err := readResponse(strings.NewReader("Blue\nplease\n"))
	if err != nil || answer != "Blue\nplease" {
		t.Fatalf("answer = %q, %v", answer, err)
	}
	for _, text := range []string{"", " \n\t", strings.Repeat("x", dashboardDraftLimit+1)} {
		if _, err := readResponse(strings.NewReader(text)); err == nil {
			t.Fatal("invalid answer accepted")
		}
	}
}

func setRespondTestInput(t *testing.T, text string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	input, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stdin
	os.Stdin = input
	t.Cleanup(func() {
		os.Stdin = original
		input.Close()
	})
}

func TestResponseQuestionIncludesFailedJobError(t *testing.T) {
	waiting := store.Job{Status: store.JobWaitingInput, Question: "Proceed?"}
	if got := responseQuestion(waiting); got != "Proceed?" {
		t.Fatalf("waiting question = %q", got)
	}

	completed := store.Job{Status: store.JobCompleted, Prompt: "Ship it", Result: "Done."}
	if got := responseQuestion(completed); got != "Follow up on this job:\nShip it\n\nDone." {
		t.Fatalf("completed question = %q", got)
	}

	failed := store.Job{
		Status: store.JobFailed,
		Prompt: "Run build",
		Error:  `{"error":{"message":"Rate limit exceeded","code":429}}`,
	}
	got := responseQuestion(failed)
	if !strings.Contains(got, "Run build") || !strings.Contains(got, "Error: Rate limit exceeded") || strings.Contains(got, "{") {
		t.Fatalf("failed question = %q", got)
	}

	bareFailed := store.Job{Status: store.JobFailed, Prompt: "Run build"}
	if got := responseQuestion(bareFailed); got != "Follow up on this job:\nRun build" {
		t.Fatalf("bare failed question = %q", got)
	}
}

func TestResponseEditorContextLabelStatusBadgeAndColor(t *testing.T) {
	t.Setenv("TERM_PROGRAM", "")
	waiting := &responseEditor{
		job:            store.Job{ID: "job-1", Status: store.JobWaitingInput, Question: "Pick one"},
		externalEditor: true,
	}
	plain := waiting.render(80, 20, false)
	if strings.Contains(plain, "\x1b") {
		t.Fatalf("plain frame contained ANSI escapes: %q", plain)
	}
	for _, want := range []string{"Respond to job-1 [waiting_input]", "Question", "Shift+Enter new line", "Ctrl+U clear", "Ctrl+G editor"} {
		if !strings.Contains(plain, want) {
			t.Errorf("waiting frame missing %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "Ctrl+Space") {
		t.Fatalf("frame still advertises Ctrl+Space:\n%s", plain)
	}

	t.Setenv("TERM_PROGRAM", "Apple_Terminal")
	appleFrame := waiting.render(80, 20, false)
	if !strings.Contains(appleFrame, "Ctrl+J new line") {
		t.Fatalf("Apple_Terminal frame should hint Ctrl+J:\n%s", appleFrame)
	}

	// Embedded dashboard editor omits Ctrl+G hint; follow-up uses "Context" label.
	failed := &responseEditor{
		job: store.Job{ID: "job-2", Status: store.JobFailed, Prompt: "Fix tests", Error: "exit status 1"},
	}
	failed.addText("Try again")
	failed.handleKey(escapeKey) // trigger yellow discard notice
	colored := failed.render(80, 20, true)
	for _, want := range []string{
		ansiRed + "[failed]" + ansiReset,
		ansiDim + "Context" + ansiReset,
		"Error: exit status 1",
		ansiYellow + "Press Esc again to discard draft" + ansiReset,
	} {
		if !strings.Contains(colored, want) {
			t.Errorf("colored failed frame missing %q:\n%q", want, colored)
		}
	}
	if strings.Contains(colored, "Question") {
		t.Errorf("follow-up frame should not say Question:\n%s", colored)
	}
	if strings.Contains(colored, "Ctrl+G editor") {
		t.Errorf("embedded editor should not advertise Ctrl+G:\n%s", colored)
	}

	// Empty submission notice renders in red when color is enabled.
	empty := &responseEditor{job: store.Job{ID: "job-3", Status: store.JobWaitingInput, Question: "Q?"}}
	empty.handleKey('\r')
	errFrame := empty.render(80, 20, true)
	if !strings.Contains(errFrame, ansiRed+"Answer cannot be empty."+ansiReset) {
		t.Errorf("validation error not highlighted red:\n%q", errFrame)
	}
}

func TestResponseEditorBackslashContinuationAndCtrlU(t *testing.T) {
	editor := &responseEditor{job: store.Job{ID: "job", Status: store.JobWaitingInput, Question: "Q?"}}
	editor.addText(`line one\`)
	if submit, cancel := editor.handleKey('\r'); submit || cancel {
		t.Fatalf("backslash+Enter should continue line, got submit=%v cancel=%v", submit, cancel)
	}
	if editor.answer.text != "line one\n" {
		t.Fatalf("after continuation = %q, want %q", editor.answer.text, "line one\n")
	}
	editor.addText("line two")
	// Mid-draft backslash continuation at cursor.
	editor.answer.set(`ab`)
	editor.answer.cursor = 1
	editor.addText(`\`)
	if submit, cancel := editor.handleKey('\r'); submit || cancel || editor.answer.text != "a\nb" {
		t.Fatalf("mid-draft continuation: submit=%v cancel=%v text=%q", submit, cancel, editor.answer.text)
	}
	// Ctrl+U clears the draft and any pending discard state.
	editor.handleKey(escapeKey)
	if !editor.confirmDiscard {
		t.Fatal("expected confirmDiscard after first Esc")
	}
	if submit, cancel := editor.handleKey(21); submit || cancel || editor.answer.text != "" || editor.confirmDiscard || editor.notice != "" {
		t.Fatalf("Ctrl+U state: submit=%v cancel=%v text=%q confirm=%v notice=%q", submit, cancel, editor.answer.text, editor.confirmDiscard, editor.notice)
	}
}

func TestResponseEditorWheelScrollVsPageScroll(t *testing.T) {
	editor := &responseEditor{job: store.Job{
		Status:   store.JobWaitingInput,
		Question: strings.Repeat("Line\n", 50) + "End",
	}}
	editor.render(60, 24, false)
	if editor.questionHeight <= responseWheelScrollLines+1 {
		t.Fatalf("questionHeight=%d too small to distinguish wheel vs page scroll", editor.questionHeight)
	}
	editor.applyAction("scroll_down", 60)
	if editor.questionScroll != responseWheelScrollLines {
		t.Fatalf("scroll_down moved to %d, want %d", editor.questionScroll, responseWheelScrollLines)
	}
	editor.applyAction("scroll_up", 60)
	if editor.questionScroll != 0 {
		t.Fatalf("scroll_up moved to %d, want 0", editor.questionScroll)
	}
	editor.applyAction("page_down", 60)
	wantPage := editor.questionHeight - 1
	if editor.questionScroll != wantPage {
		t.Fatalf("page_down moved to %d, want %d", editor.questionScroll, wantPage)
	}
}

func TestSelectWaitingRespondJobScenarios(t *testing.T) {
	ws := "/work/app"
	other := "/work/other"

	// 0 waiting anywhere.
	var errBuf bytes.Buffer
	if _, ok := selectWaitingRespondJob([]store.Job{{ID: "done", Status: store.JobCompleted, WorkspaceRoot: ws}}, ws, &errBuf); ok {
		t.Fatal("selected non-waiting job")
	}
	if !strings.Contains(errBuf.String(), "No jobs are waiting for input") || !strings.Contains(errBuf.String(), "pearl respond <job-id>") {
		t.Fatalf("0 waiting stderr = %q", errBuf.String())
	}

	// 0 waiting in this workspace, 1 in another workspace.
	errBuf.Reset()
	if _, ok := selectWaitingRespondJob([]store.Job{{ID: "elsewhere", Status: store.JobWaitingInput, WorkspaceRoot: other, Question: "Q?"}}, ws, &errBuf); ok {
		t.Fatal("selected waiting job from another workspace")
	}
	if !strings.Contains(errBuf.String(), "1 waiting in other workspaces") || !strings.Contains(errBuf.String(), "pearl jobs --all") {
		t.Fatalf("other-workspace stderr = %q", errBuf.String())
	}

	// Exactly 1 waiting in this workspace -> auto-selected.
	errBuf.Reset()
	got, ok := selectWaitingRespondJob([]store.Job{
		{ID: "done", Status: store.JobCompleted, WorkspaceRoot: ws},
		{ID: "ask-1", Status: store.JobWaitingInput, WorkspaceRoot: ws, Question: "Color?"},
	}, ws, &errBuf)
	if !ok || got.ID != "ask-1" || errBuf.Len() != 0 {
		t.Fatalf("single waiting: ok=%v got=%+v stderr=%q", ok, got, errBuf.String())
	}

	// Multiple waiting -> lists IDs and questions on stderr.
	errBuf.Reset()
	if _, ok := selectWaitingRespondJob([]store.Job{
		{ID: "ask-1", Status: store.JobWaitingInput, WorkspaceRoot: ws, Question: "Which color?"},
		{ID: "ask-2", Status: store.JobWaitingInput, WorkspaceRoot: ws, Question: "Which port?"},
	}, ws, &errBuf); ok {
		t.Fatal("auto-selected when multiple jobs were waiting")
	}
	for _, want := range []string{"Multiple jobs are waiting for input", "pearl respond <job-id>", "ask-1", "Which color?", "ask-2", "Which port?"} {
		if !strings.Contains(errBuf.String(), want) {
			t.Errorf("multiple waiting stderr missing %q:\n%s", want, errBuf.String())
		}
	}
}

type perJobAskRunner struct{}

func (perJobAskRunner) Run(
	ctx context.Context,
	job store.Job,
	events agent.EventSink,
	state agent.CheckpointStore,
) (string, error) {
	response, found, err := state.LoadUserInputResponse(ctx, job.ID, job.InputToolCallID)
	if err != nil {
		return "", err
	}
	if !found {
		return "", &agent.UserInputRequiredError{
			ToolCallID: "ask",
			Question:   "Question for " + job.Prompt,
		}
	}
	result := "continued with " + response
	if err := events(agent.AgentEvent{Type: "answer", Data: result}); err != nil {
		return "", err
	}
	return result, nil
}

func TestRespondNoArgsEndToEndWithDaemon(t *testing.T) {
	client := startTestDaemon(t, perJobAskRunner{})
	directory := t.TempDir()
	t.Chdir(directory)

	// 0 waiting jobs -> actionable error.
	stderr, code := captureTestStderr(t, func() int { return Run([]string{"respond"}) })
	if code != 1 || !strings.Contains(stderr, "No jobs are waiting for input") {
		t.Fatalf("0 waiting: code=%d stderr=%q", code, stderr)
	}

	// 1 waiting job -> auto-opens and submits piped answer.
	job1, err := client.submit(context.Background(), "pick color", directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.startJob(context.Background(), job1.ID); err != nil {
		t.Fatal(err)
	}
	waitForTestJobStatus(t, client, job1.ID, store.JobWaitingInput)
	setRespondTestInput(t, "Green\n")
	output, code := captureTestStdout(t, func() int { return Run([]string{"respond"}) })
	if code != 0 || !strings.Contains(output, "continued with Green") {
		t.Fatalf("single waiting respond: code=%d output=%q", code, output)
	}
	waitForTestJobStatus(t, client, job1.ID, store.JobCompleted)

	// 2 waiting jobs -> lists both on stderr with questions and exits 1.
	job2, err := client.submit(context.Background(), "first question", directory)
	if err != nil {
		t.Fatal(err)
	}
	job3, err := client.submit(context.Background(), "second question", directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.startJob(context.Background(), job2.ID); err != nil {
		t.Fatal(err)
	}
	waitForTestJobStatus(t, client, job2.ID, store.JobWaitingInput)
	if _, _, err := client.startJob(context.Background(), job3.ID); err != nil {
		t.Fatal(err)
	}
	waitForTestJobStatus(t, client, job3.ID, store.JobWaitingInput)

	stderr, code = captureTestStderr(t, func() int { return Run([]string{"respond"}) })
	for _, want := range []string{job2.ID, "Question for first question", job3.ID, "Question for second question"} {
		if code != 1 || !strings.Contains(stderr, want) {
			t.Fatalf("multiple waiting respond: code=%d missing %q in stderr=%q", code, want, stderr)
		}
	}
}
