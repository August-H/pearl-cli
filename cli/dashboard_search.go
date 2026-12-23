package cli

import (
	"strings"
	"unicode"

	"github.com/August-H/pearl-cli/internal/store"
)

// The dashboard owns refreshes and daemon actions. Share the board's row
// model, filter and selection with the interactive jobs and archive lists.
type dashboardJobsView struct {
	jobsListState
	archived bool
}

func newDashboardJobsView(workspace string, archived, showAll bool) *dashboardJobsView {
	view := &dashboardJobsView{archived: archived}
	view.mode.allowActions = !archived
	view.setWorkspace(workspace, showAll)
	return view
}

func (view *dashboardJobsView) setWorkspace(workspace string, showAll bool) {
	view.mode.title = "Pearl"
	if view.archived {
		view.mode.title += " archive"
	}
	view.mode.showWorkspace = showAll
	view.mode.workspace = workspace
	if showAll {
		view.mode.title += " · all workspaces"
		view.mode.workspace = ""
	}
}

func (view *dashboardJobsView) toggleWorkspace(workspace string) {
	view.setWorkspace(workspace, !view.mode.showWorkspace)
	view.notice = ""
	view.update(view.jobs, view.mode.folders)
}

func (view *dashboardJobsView) update(jobs []store.Job, folders []store.Folder) {
	if strings.HasPrefix(view.notice, "Refresh failed:") {
		view.notice = ""
	}
	before, _ := view.selectedKey()
	if view.archived {
		folders = nil
	}
	// An empty snapshot also clears the last folder on the board.
	view.mode.folders = folders
	view.setJobs(jobs, nil)
	after, _ := view.selectedKey()
	if view.confirmArchive && before != after {
		view.confirmArchive = false
		view.notice = "Job no longer listed. Archive canceled."
	}
}

func (view *dashboardJobsView) screen(width, height int, color bool) jobsListScreen {
	label := "Esc back"
	if view.mode.showWorkspace {
		label += " · a local"
	} else {
		label += " · a all"
	}
	return view.screenWithQuitLabel(width, height, color, label)
}

// Paste updates the visible query in one pass. Never forward a paste from a
// read-only view to the underlying command box or interpret it as hotkeys.
func dashboardPasteSearch(details *jobViewState, board *dashboardJobsView, pasted string) {
	text := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, pasted)
	if details != nil {
		if details.searching && len(details.query)+len(text) <= dashboardDraftLimit {
			details.query += text
			details.recomputeMatches(details.effectiveWidth())
			details.jumpToFirstMatchFromScroll()
		}
	} else if board != nil && board.filtering && len(board.filter)+len(text) <= dashboardDraftLimit {
		board.filter += text
		board.selected, board.scroll = 0, 0
		board.applyFilter()
	}
}
