package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
)

func TestDashboardFindInFoldersAndAcrossWorkspaces(t *testing.T) {
	local, other := t.TempDir(), t.TempDir()
	jobs := []store.Job{
		{ID: "api", Status: store.JobFailed, WorkspaceRoot: local, Folder: "web", Prompt: "Revise café"},
		{ID: "remote", Status: store.JobFailed, WorkspaceRoot: other, Prompt: "Revise café"},
		{ID: "local", Status: store.JobPending, WorkspaceRoot: local, Prompt: "Revise café"},
	}
	view := newDashboardJobsView(local, false, false)
	view.update(jobs, []store.Folder{{Name: "web", WorkspaceRoot: local}})
	key := func(r rune) jobsListResult {
		result, _, _ := view.handle(r, "", time.Time{})
		return result
	}
	key('/')
	dashboardPasteSearch(nil, view, "FAILED\nCAFÉ")
	frame := view.screen(100, 12, false).Frame
	if !strings.Contains(frame, "[web] Revise café") || !strings.Contains(frame, "/FAILED CAFÉ█") || len(view.entries) != 1 {
		t.Fatalf("unexpected filtered board:\n%s", frame)
	}
	if key('\r').JobID != "" || view.filtering || key('\r').JobID != "api" {
		t.Fatal("Enter must lock the filter before opening the selected job")
	}
	view.toggleWorkspace(local)
	if len(view.entries) != 2 || key('\r').JobID != "api" {
		t.Fatal("workspace toggle lost the filter or selection")
	}
	key('/')
	key('x')
	if !strings.Contains(view.screen(80, 12, false).Frame, "No matches") {
		t.Fatal("missing no-results guidance")
	}
	key(escapeKey)
	if view.filtering || view.filter != "" || len(view.entries) != 3 {
		t.Fatal("Esc should restore the unfiltered board")
	}
	key('\r')
	key('/')
	dashboardPasteSearch(nil, view, "revise")
	if view.openFolder != "web" || len(view.entries) != 1 {
		t.Fatal("search inside a folder should stay in that folder")
	}
}

func TestDashboardRefreshProtectsArchiveConfirmation(t *testing.T) {
	jobs := []store.Job{{ID: "one"}, {ID: "two"}}
	view := newDashboardJobsView("", false, false)
	view.update(jobs, nil)
	view.confirmArchive = true
	view.update([]store.Job{{ID: "new"}, jobs[0], jobs[1]}, nil)
	if dashboardApplyJobsViewAction(view, "next", len(view.entries)) || !view.confirmArchive || view.selected != 1 {
		t.Fatal("a refresh or arrow key changed the confirmation target")
	}
	view.update(jobs[1:], nil)
	if view.confirmArchive || !strings.Contains(view.notice, "canceled") {
		t.Fatal("archive confirmation survived removal of the selected job")
	}
}

func TestDashboardArchiveSearchAndTranscript(t *testing.T) {
	board := newDashboardJobsView("", true, false)
	board.update([]store.Job{{ID: "archived", Folder: "old"}}, []store.Folder{{Name: "old"}})
	board.handle('/', "", time.Time{})
	dashboardPasteSearch(nil, board, "archived")
	board.handle('\r', "", time.Time{})
	frame := board.screen(100, 12, false).Frame
	if !strings.Contains(frame, "Pearl archive · /archived") || strings.Contains(frame, "d archive") {
		t.Fatalf("archive should be searchable and read-only:\n%s", frame)
	}
	details := newJobViewState(*board.entries[0].job, []jobViewSection{
		{Title: "Overview", Expanded: true},
		{Title: "Transcript", Lines: []string{"first hit", "second hit"}},
	}, "Esc back")
	details.screen(80, 12, true)
	details.handle('/', "")
	dashboardPasteSearch(details, board, "hit")
	if details.sections[1].Expanded {
		t.Fatal("typing searched a folded section prematurely")
	}
	details.handle('\r', "")
	details.handle('n', "")
	if got := details.screen(80, 12, true).Frame; !strings.Contains(got, "(2/2)") || !strings.Contains(got, jobViewHighlightOn) {
		t.Fatalf("did not reveal and highlight the second match:\n%s", got)
	}
	details.handle('N', "")
	if details.matchIndex != 0 {
		t.Fatal("N did not jump back")
	}
	if back, _ := details.handle(escapeKey, ""); back || details.query != "" {
		t.Fatal("Esc should clear search first")
	}
	dashboardPasteSearch(details, board, "do not type")
	if back, _ := details.handle(escapeKey, ""); !back || board.filter != "archived" || details.query != "" {
		t.Fatal("return to the same filtered archive")
	}
}
