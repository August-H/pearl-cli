package cli

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
)

func TestDashboardCommandRowsMatchFullScrollback(t *testing.T) {
	now := time.Date(2026, time.December, 13, 12, 0, 0, 0, time.UTC)
	jobs := benchDashboardJobs(12, now)
	for _, color := range []bool{false, true} {
		inbox := newDashboardInbox(jobs, "")
		var view dashboardCommandView
		view.start("jobs", "ID STATUS\r\njob running\n")
		view.running = false
		view.start("run first", numberedBody(dashboardCommandOutputLimit+10))
		view.running = false
		view.exitCode = 1
		view.start("attach second", "[answer]\n\x1b[31mChecking\x1b[0m\twork\n\n"+strings.Repeat("世界 café ", 40)+"\n[model] test\n")

		var scroll, reference dashboardBodyScroll
		check := func(width, height int, action string) {
			t.Helper()
			scroll.apply(action)
			reference.apply(action)
			full, composer := inbox.parts(jobs, now, width, height, color, nil, "", "", 0, view)
			want := reference.fit(full, composer, width, height, color)
			panel, composer := inbox.panels(jobs, now, width, height, color, nil, "", "", 0, view)
			rows := dashboardCommandRows(panel, view, width, height, color)
			if len(rows.lines) > height {
				t.Fatalf("saved %d rows for height %d", len(rows.lines), height)
			}
			got := scroll.fitRows(rows.total, rows.window, composer, width, height, color)
			if got != want || scroll != reference {
				t.Fatalf("%s at %dx%d, color %t: got %+v\n%q\nwant %+v\n%q", action, width, height, color, scroll, got, reference, want)
			}
		}
		check(70, 24, "")
		check(70, 24, "page_up")
		view.output += numberedBody(40)
		check(70, 24, "")
		check(35, 16, "home")
		for scroll.offset > 0 {
			check(35, 16, "page_down")
		}
		check(40, 5, "end")
		check(90, 250, "home")
	}
}

func TestAutonomousReasoningScrollKeepsHistoryDuringStreaming(t *testing.T) {
	details := autonomousTestDetails()
	for i := range 100 {
		details.Turns = append(details.Turns, store.AutonomousTurn{
			Turn: i + 1, StartedAt: autonomousTestTime,
			Reasoning: fmt.Sprintf("first %d\n\nsecond %d", i, i),
		})
	}
	var scroll dashboardBodyScroll
	frame := func() string {
		return renderAutonomousReasoningAt(details, &scroll, 80, 12, true, autonomousTestTime)
	}
	if got := frame(); !strings.Contains(got, "  second 99\n") {
		t.Fatalf("latest turn missing:\n%s", got)
	}
	scroll.apply("page_up")
	before := strings.Split(frame(), "\n")[:scroll.visible]
	details.Turns[99].Reasoning += "\n" + numberedBody(1000)
	after := strings.Split(frame(), "\n")[:scroll.visible]
	if !slices.Equal(before, after) {
		t.Fatalf("new output moved earlier turns: %q -> %q", before, after)
	}
	scroll.apply("home")
	if got := frame(); !strings.Contains(got, "  first 0\n  second 0\n") {
		t.Fatalf("first turn missing:\n%s", got)
	}
	scroll.apply("end")
	if got := frame(); !strings.Contains(got, "  line 1000\n") {
		t.Fatalf("latest output missing:\n%s", got)
	}
}
