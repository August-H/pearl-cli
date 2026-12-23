package cli

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/August-H/pearl-cli/internal/store"
)

func TestDashboardPaletteFindsDescriptionAndReturnsEditableCommand(t *testing.T) {
	p := newDashboardPalette(false, dashboardHistory{}, dashboardInbox{})
	p.addText("LIMITS\nCLAUDE")
	if len(p.matches) != 1 || p.matches[0].completion != "usage claude" {
		t.Fatalf("multi-term description search: %+v", p.matches)
	}
	p.handleKey(21)
	p.addText("job --folder")
	if text, done := p.handleKey('\r'); !done || text != "job --folder " {
		t.Fatalf("expected an editable template, got %q", text)
	}
	p.handleKey(21)
	p.addText("zzzzzz")
	if text, done := p.handleKey('\r'); done || text != "" || !strings.Contains(p.render(60, 12, false), "No matches") {
		t.Fatal("an empty result must stay open")
	}
	if text, done := p.handleKey(escapeKey); !done || text != "" {
		t.Fatal("cancel should leave the draft alone")
	}
}

func TestDashboardPaletteBindsActionsToSelectedJob(t *testing.T) {
	jobs := []store.Job{{ID: "queued", Status: store.JobQueued}, {ID: "job 'two'", Status: store.JobWaitingInput}}
	p := newDashboardPalette(false, dashboardHistory{}, newDashboardInbox(jobs, "job 'two'"))
	jobs[1].ID = "different"
	p.addText("reply")
	command, done := p.handleKey('\r')
	args, err := parseDashboardCommand(command)
	if err != nil || !done || !slices.Equal(args, []string{"respond", "job 'two'"}) {
		t.Fatalf("reply targeted the wrong job: %q %v", command, err)
	}
	p = newDashboardPalette(false, dashboardHistory{}, newDashboardInbox(jobs, "queued"))
	p.addText("reply selected")
	if len(p.matches) != 0 {
		t.Fatalf("queued job should not have a reply shortcut: %+v", p.matches)
	}
}

func TestDashboardPaletteHistoryPreservesCommandsAndDraft(t *testing.T) {
	var history dashboardHistory
	const multi = "job \"café\nrelease\" -n \"piñata\""
	history.add(multi)
	history.add("jobs")
	history.add(multi)
	history.add("status")
	history.previousFrom("draft")
	p := newDashboardPalette(true, history, dashboardInbox{})
	if len(p.matches) != 3 || p.matches[0].completion != "status" || p.matches[1].completion != multi {
		t.Fatalf("want unique newest-first commands, got %+v", p.matches)
	}
	p.addText("RELEASE café")
	if got := p.render(70, 10, false); !strings.Contains(got, "café release") {
		t.Fatalf("preview did not fit on one line:\n%s", got)
	}
	p.handleKey('\t')
	if p.showHistory || p.query.text != "RELEASE café" {
		t.Fatal("switching tabs dropped the query")
	}
	p.handleKey(18)
	if command, done := p.handleKey('\r'); !done || command != multi {
		t.Fatalf("selection lost multiline input or quotes: %q", command)
	}
	if draft, ok := history.cancel(); !ok || draft != "draft" {
		t.Fatal("picker mutated command history")
	}
}

func TestDashboardPaletteNavigationAndBounds(t *testing.T) {
	p := newDashboardPalette(false, dashboardHistory{}, dashboardInbox{})
	p.render(58, 10, false)
	p.applyAction("page_down")
	if p.selected != 4 {
		t.Fatalf("paged to %d", p.selected)
	}
	p.applyAction("end")
	p.applyAction("next")
	if p.selected != len(p.matches)-1 || !strings.Contains(p.render(58, 8, false), "› exit") {
		t.Fatal("last command should stay visible")
	}
	p.applyAction("home")
	p.addText("hé")
	p.handleKey(127)
	if p.query.text != "h" {
		t.Fatal("backspace split a rune")
	}
	p.addText(strings.Repeat("long\x1b[31m\n", 15))
	for _, size := range [][2]int{{4, 2}, {12, 3}, {30, 5}, {60, 9}, {80, 24}, {120, 50}} {
		width, height := size[0], size[1]
		frame := p.render(width, height, false)
		lines := strings.Split(frame, "\n")
		if len(lines) != height || strings.Contains(frame, "\x1b") || !utf8.ValidString(frame) {
			t.Fatalf("invalid frame at %dx%d: %q", width, height, frame)
		}
		for _, line := range lines {
			if utf8.RuneCountInString(line) > width {
				t.Fatalf("line overflow at %d: %q", width, line)
			}
		}
	}
}
