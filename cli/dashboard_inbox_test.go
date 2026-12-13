package cli

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
)

func TestInboxPrioritizesQuestionsAndKeepsSelectionByID(t *testing.T) {
	jobs := []store.Job{
		{ID: "readme", Status: store.JobQueued},
		{ID: "finished", Status: store.JobCompleted},
		{ID: "config path", Status: store.JobWaitingInput, Question: "Keep the old path?"},
		{ID: "login", Status: store.JobRunning, Harness: store.HarnessCodex},
		{ID: "filter", Status: store.JobWaitingInput, Question: "Which folder?"},
	}
	inbox := newDashboardInbox(jobs, "")
	if len(inbox.jobs) != 4 || inbox.waiting != 2 || inbox.running != 1 || inbox.queued != 1 {
		t.Fatalf("wrong active jobs: %+v", inbox)
	}
	for index, want := range []string{"config path", "filter", "login", "readme"} {
		if inbox.jobs[index].ID != want {
			t.Fatalf("job %d = %q, want %q", index, inbox.jobs[index].ID, want)
		}
	}
	if !slices.Equal(inbox.shortcut('r'), []string{"respond", "config path"}) {
		t.Fatalf("reply lost the selected job ID: %v", inbox.shortcut('r'))
	}
	frame := renderDashboard(jobs, time.Now(), 80, false, nil)
	for _, want := range []string{"Pearl / Inbox", "NEEDS INPUT", "Keep the old path?", "[r] Reply", "[Enter] View transcript", "OTHER JOBS", "Codex", ": command"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("missing %q:\n%s", want, frame)
		}
	}
	jobs[0].Status = store.JobWaitingInput
	inbox = newDashboardInbox(jobs, "login")
	if !slices.Equal(inbox.shortcut('\r'), []string{"jobs", "view", "login"}) || inbox.shortcut('r') != nil {
		t.Fatalf("running job shortcuts target the wrong job: %+v", inbox)
	}
	jobs[3].Status = store.JobCompleted
	inbox = newDashboardInbox(jobs, "login")
	if inbox.selected != 0 || inbox.jobs[0].ID != "readme" {
		t.Fatalf("selection did not return to the first question: %+v", inbox)
	}
}

func TestInboxDoesNotCaptureDraftsOrCommandOutput(t *testing.T) {
	inbox := newDashboardInbox([]store.Job{{ID: "question", Status: store.JobWaitingInput}}, "")
	if !inbox.focused(dashboardCommandView{}, "") || inbox.focused(dashboardCommandView{}, "run") {
		t.Fatal("only an empty draft should allow inbox shortcuts")
	}
	for _, view := range []dashboardCommandView{{commandMode: true}, {running: true}, {command: "status", output: "finished"}} {
		if inbox.focused(view, "") {
			t.Fatalf("command should own the keyboard: %+v", view)
		}
	}
	view := dashboardJobDetailsView{sections: []jobViewSection{{Title: "Overview"}, {Title: "Transcript"}, {Title: "Model used"}}}
	view.focusTranscript()
	if view.selected != 1 || !view.sections[1].Expanded {
		t.Fatalf("transcript is not open: %+v", view)
	}
}

func TestInboxFitsTerminalAndKeepsSelectionVisible(t *testing.T) {
	jobs := []store.Job{{ID: "first", Status: store.JobWaitingInput, Question: strings.Repeat("long question ", 30)},
		{ID: "second", Status: store.JobWaitingInput, Question: "Check\x1b[31m\nagain?"}}
	for index := range 40 {
		jobs = append(jobs, store.Job{ID: fmt.Sprintf("job-%02d", index), Status: store.JobRunning, Prompt: "Test filters"})
	}
	for _, id := range []string{"first", "second", "job-39"} {
		inbox := newDashboardInbox(jobs, id)
		for _, width := range []int{5, 12, 24, 32, 52, 80, 120} {
			for _, height := range []int{8, 12, 24, 40} {
				body, composer := inbox.parts(jobs, time.Now(), width, height, false, nil, "", "", 0, dashboardCommandView{})
				var scroll dashboardBodyScroll
				frame := scroll.fit(body, composer, width, height, false)
				lines := strings.Split(frame, "\n")
				if len(lines) > height || strings.Contains(frame, "\x1b") {
					t.Fatalf("invalid %dx%d frame: %q", width, height, frame)
				}
				for _, line := range lines {
					if len([]rune(line)) > width {
						t.Fatalf("row exceeds %d columns: %q", width, line)
					}
				}
				if width >= 24 && !strings.Contains(frame, id) {
					t.Fatalf("selection %q hidden at %dx%d:\n%s", id, width, height, frame)
				}
			}
		}
	}
}
