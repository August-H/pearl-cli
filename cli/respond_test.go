package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	for _, key := range []rune{'\r', '\n'} {
		if submit, cancel := editor.handleKey(key); !submit || cancel {
			t.Fatalf("Enter key %d did not submit", key)
		}
	}
	for _, key := range []rune{3, 4, escapeKey} {
		if submit, cancel := editor.handleKey(key); submit || !cancel {
			t.Fatalf("key %d did not cancel", key)
		}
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
