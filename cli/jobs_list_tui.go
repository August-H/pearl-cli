package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/August-H/pearl-cli/internal/store"
	"golang.org/x/term"
)

type jobsListScreen struct {
	Frame      string
	BodyHeight int
}

const (
	jobsListMouseEnable  = "\x1b[?1000h\x1b[?1006h"
	jobsListMouseDisable = "\x1b[?1000l\x1b[?1006l"
)

type jobsListLayout struct {
	IDWidth        int
	StatusWidth    int
	CreatedWidth   int
	WorkspaceWidth int
	PromptWidth    int
}

type jobsListResult struct {
	JobID   string
	Preload string
}

type jobsListMode struct {
	title         string
	allowActions  bool
	showWorkspace bool
	archiveJob    func(string) error
	refreshJobs   func() ([]store.Job, []store.Folder, error)
	// workspace limits top-level rows to one directory; empty shows every one.
	workspace     string
	folders       []store.Folder
	moveFolder    func(name, directory string) (store.Folder, error)
	pickDirectory func(string) (string, error)
}

func runArchivedJobsListTUI(
	input, output *os.File,
	jobs []store.Job,
) (jobsListResult, error) {
	return runJobsListTUIWithMode(input, output, jobs, jobsListMode{
		title: "Pearl archive",
	})
}

func runArchivedJobsListTUIShowingWorkspace(
	input, output *os.File,
	jobs []store.Job,
) (jobsListResult, error) {
	return runJobsListTUIWithMode(input, output, jobs, jobsListMode{
		title: "Pearl archive · all workspaces", showWorkspace: true,
	})
}

// jobsListState is the jobs list with its folders, independent of the terminal.
type jobsListState struct {
	mode           jobsListMode
	jobs           []store.Job
	entries        []jobsListEntry
	unfiltered     []jobsListEntry
	filterRows     []jobsListEntry
	openFolder     string
	filtering      bool
	filter         string
	selected       int
	scroll         int
	bodyHeight     int
	confirmArchive bool
	notice         string
	wheel          listWheelNavigation
}

func newJobsListState(jobs []store.Job, mode jobsListMode) *jobsListState {
	state := &jobsListState{mode: mode, jobs: jobs}
	state.refresh()
	return state
}

func (s *jobsListState) refresh() {
	s.entries = buildJobsListEntries(s.jobs, s.mode.folders, s.mode.workspace, s.openFolder)
	s.unfiltered, s.filterRows = nil, nil
	s.applyFilter()
}

func (s *jobsListState) applyFilter() {
	tokens := strings.Fields(strings.ToLower(s.filter))
	if len(tokens) == 0 {
		if s.unfiltered != nil {
			s.entries, s.unfiltered, s.filterRows = s.unfiltered, nil, nil
		}
	} else {
		if s.unfiltered == nil {
			s.unfiltered, s.entries = s.entries, nil
			s.filterRows = jobsListFilterRows(s.unfiltered, s.jobs)
		}
		s.entries = s.entries[:0]
		for _, entry := range s.filterRows {
			if jobsListEntryMatches(entry, tokens) {
				s.entries = append(s.entries, entry)
			}
		}
	}
	s.selected = min(max(0, s.selected), max(0, len(s.entries)-1))
}

// Keep the normal rows first, then search inside the folders visible in this
// workspace. An open folder has no folder rows, so its search stays local.
func jobsListFilterRows(rows []jobsListEntry, jobs []store.Job) []jobsListEntry {
	visible := make(map[string]bool)
	for _, row := range rows {
		if row.isFolder() {
			visible[row.folder.Name] = true
		}
	}
	if len(visible) > 0 {
		for i := range jobs {
			if visible[jobs[i].Folder] {
				rows = append(rows, jobsListEntry{job: &jobs[i]})
			}
		}
	}
	return rows
}

func jobsListEntryMatches(entry jobsListEntry, tokens []string) bool {
	var searchable string
	if entry.isFolder() {
		folder := entry.folder
		searchable = strings.ToLower(
			folder.Name + " " + folder.WorkspaceRoot + " " + workspaceBoardLabel(folder.WorkspaceRoot),
		)
	} else {
		job := entry.job
		verification := ""
		if job.Verification != "" {
			verification = "tests " + job.Verification
		}
		searchable = strings.ToLower(
			job.ID + " " + job.Status + " " +
				job.WorkspaceRoot + " " + workspaceBoardLabel(job.WorkspaceRoot) + " " +
				job.Folder + " " + verification,
		)
	}
	var prompt string
	for _, token := range tokens {
		if strings.Contains(searchable, token) {
			continue
		}
		if entry.isFolder() {
			return false
		}
		if prompt == "" {
			prompt = strings.ToLower(entry.job.Prompt)
		}
		if !strings.Contains(prompt, token) {
			return false
		}
	}
	return true
}

// setJobs replaces the backing jobs and folders while keeping the current
// folder, filter, and selected item focused whenever possible.
func (s *jobsListState) setJobs(jobs []store.Job, folders []store.Folder) {
	selectedKey, hadSelection := s.selectedKey()
	s.jobs = jobs
	if folders != nil {
		s.mode.folders = folders
	}
	s.refresh()
	if hadSelection {
		for index, entry := range s.entries {
			if jobsListEntryKey(entry) == selectedKey {
				s.selected = index
				break
			}
		}
	}
}

func (s *jobsListState) selectedKey() (string, bool) {
	entry, ok := s.current()
	if !ok {
		return "", false
	}
	return jobsListEntryKey(entry), true
}

func jobsListEntryKey(entry jobsListEntry) string {
	if entry.isFolder() {
		return "folder:" + entry.folder.Name
	}
	return "job:" + entry.job.ID
}

func (s *jobsListState) current() (jobsListEntry, bool) {
	if len(s.entries) == 0 {
		return jobsListEntry{}, false
	}
	return s.entries[min(max(0, s.selected), len(s.entries)-1)], true
}

func (s *jobsListState) folder(name string) (store.Folder, bool) {
	for _, folder := range s.mode.folders {
		if folder.Name == name {
			return folder, true
		}
	}
	return store.Folder{}, false
}

func (s *jobsListState) screen(width, height int, color bool) jobsListScreen {
	return s.screenWithQuitLabel(width, height, color, "Esc exit")
}

func (s *jobsListState) screenWithQuitLabel(width, height int, color bool, quitLabel string) jobsListScreen {
	height = max(8, height)
	bodyHeight := height - 5
	if len(s.entries) > 0 {
		s.selected = min(max(0, s.selected), len(s.entries)-1)
		if s.selected < s.scroll {
			s.scroll = s.selected
		} else if s.selected >= s.scroll+bodyHeight {
			s.scroll = s.selected - bodyHeight + 1
		}
		s.scroll = min(max(0, s.scroll), max(0, len(s.entries)-bodyHeight))
	} else {
		s.selected, s.scroll = 0, 0
	}
	if s.filter != "" {
		quitLabel = "Esc clear"
	} else if s.openFolder != "" {
		quitLabel = "Esc back"
	}
	footer := jobsListEntriesFooter(
		s.entries, s.selected, quitLabel+" · / filter", s.mode.allowActions, s.openFolder,
	)
	if s.mode.refreshJobs != nil {
		footer += " · r refresh"
	}
	if entry, ok := s.current(); s.confirmArchive && ok && !entry.isFolder() {
		footer = fmt.Sprintf("Archive %s? y confirm · n cancel", jobViewText(entry.job.ID))
	} else if s.filtering {
		footer = fmt.Sprintf("/%s█ · Enter lock · Esc clear", s.filter)
		if s.openFolder == "" && len(s.mode.folders) > 0 {
			footer += " · includes jobs in folders"
		}
	} else if s.notice != "" {
		footer = s.notice + " · " + footer
	}
	title := s.mode.title
	if s.openFolder != "" {
		title += " · " + s.openFolder
	}
	if s.filter != "" && !s.filtering {
		title += " · /" + s.filter
	}
	empty := s.emptyMessage()
	screen := renderJobsListEntriesScreen(s.entries, width, height, s.selected, s.scroll, color, jobsListView{
		title: title, footer: footer, empty: empty, showWorkspace: s.mode.showWorkspace,
		showFolder: s.openFolder == "" && s.unfiltered != nil,
	})
	s.bodyHeight = screen.BodyHeight
	return screen
}

func (s *jobsListState) emptyMessage() string {
	if s.filter != "" {
		return fmt.Sprintf("No matches for %q. Press Esc to clear filter.", s.filter)
	}
	if s.openFolder != "" {
		return "No jobs in this folder yet. Press n to create one."
	}
	if s.mode.workspace != "" {
		if s.mode.allowActions {
			return `No jobs in this workspace. Run pearl job "..." or pearl jobs --all.`
		}
		return "No archived jobs in this workspace. Try pearl archive --all."
	}
	if s.mode.allowActions {
		return `No jobs yet. Create one with pearl job "...".`
	}
	return "No archived jobs."
}

// handle applies a key, or an escape-sequence action when action is set. It
// returns the list's result once done, and whether the screen changed.
func (s *jobsListState) handle(character rune, action string, now time.Time) (jobsListResult, bool, bool) {
	if s.confirmArchive {
		if action != "" {
			return jobsListResult{}, false, false
		}
		switch character {
		case '\r', '\n', 'y', 'Y':
			s.archiveSelected()
		case 3, 4, 'n', 'N', escapeKey:
			s.confirmArchive = false
			s.notice = ""
		default:
			return jobsListResult{}, false, false
		}
		return jobsListResult{}, false, true
	}
	if s.filtering {
		if action != "" {
			action = s.wheel.filter(action, now)
			switch action {
			case "previous", "previous_field", "scroll_up":
				s.selected--
			case "next", "scroll_down":
				s.selected++
			case "page_up":
				s.selected -= max(1, s.bodyHeight-1)
			case "page_down":
				s.selected += max(1, s.bodyHeight-1)
			case "home":
				s.selected = 0
			case "end":
				s.selected = len(s.entries) - 1
			default:
				return jobsListResult{}, false, false
			}
			s.selected = min(max(0, s.selected), max(0, len(s.entries)-1))
			return jobsListResult{}, false, true
		}
		switch character {
		case 3, 4:
			return jobsListResult{}, true, false
		case escapeKey:
			s.filtering = false
			s.filter = ""
			s.selected, s.scroll, s.notice = 0, 0, ""
			s.applyFilter()
			return jobsListResult{}, false, true
		case '\r', '\n':
			s.filtering = false
			return jobsListResult{}, false, true
		case 8, 127:
			runes := []rune(s.filter)
			if len(runes) == 0 {
				return jobsListResult{}, false, false
			}
			s.filter = string(runes[:len(runes)-1])
			s.selected, s.scroll = 0, 0
			s.applyFilter()
			return jobsListResult{}, false, true
		case 21: // Ctrl+U
			if s.filter == "" {
				return jobsListResult{}, false, false
			}
			s.filter = ""
			s.selected, s.scroll = 0, 0
			s.applyFilter()
			return jobsListResult{}, false, true
		default:
			if character >= 32 && character != 127 {
				s.filter += string(character)
				s.selected, s.scroll = 0, 0
				s.applyFilter()
				return jobsListResult{}, false, true
			}
			return jobsListResult{}, false, false
		}
	}
	if action == "" {
		switch character {
		case 3, 4:
			return jobsListResult{}, true, false
		case escapeKey:
			if s.filter != "" {
				s.filter = ""
				s.selected, s.scroll, s.notice = 0, 0, ""
				s.applyFilter()
				return jobsListResult{}, false, true
			}
			if s.openFolder == "" {
				return jobsListResult{}, true, false
			}
			s.closeFolder()
			return jobsListResult{}, false, true
		case '/':
			s.filtering = true
			s.notice = ""
			return jobsListResult{}, false, true
		case 'r', 'R':
			action = "refresh"
		case '\r', '\n':
			action = "open"
		case ' ':
			action = "preload"
		case 'd', 'D':
			action = "delete"
		case 'e', 'E':
			action = "folder_directory"
		case 'n':
			action = "new_job"
		case 'f':
			action = "new_folder"
		case '\t', 'j':
			action = "next"
		case 'k':
			action = "previous"
		case 'g':
			action = "home"
		case 'G':
			action = "end"
		}
	}
	action = s.wheel.filter(action, now)
	entry, hasEntry := s.current()
	switch action {
	case "refresh":
		if s.mode.refreshJobs == nil {
			return jobsListResult{}, false, false
		}
		s.refreshFromDaemon()
		return jobsListResult{}, false, true
	case "open":
		if !hasEntry {
			return jobsListResult{}, false, false
		}
		if entry.isFolder() {
			s.openFolder, s.filter, s.selected, s.scroll, s.notice = entry.folder.Name, "", 0, 0, ""
			s.refresh()
			return jobsListResult{}, false, true
		}
		return jobsListResult{JobID: entry.job.ID}, true, false
	case "preload":
		if !s.mode.allowActions || !hasEntry {
			return jobsListResult{}, false, false
		}
		if entry.isFolder() {
			return jobsListResult{Preload: jobsListShellFolderJobCommand(entry.folder.Name)}, true, false
		}
		if command := jobsListShellPreloadCommand(*entry.job); command != "" {
			return jobsListResult{Preload: command}, true, false
		}
		return jobsListResult{}, false, false
	case "new_job":
		if s.mode.allowActions && s.openFolder != "" {
			return jobsListResult{Preload: jobsListShellFolderJobCommand(s.openFolder)}, true, false
		}
		return jobsListResult{}, false, false
	case "new_folder":
		if s.mode.allowActions && s.openFolder == "" {
			return jobsListResult{Preload: "folder create "}, true, false
		}
		return jobsListResult{}, false, false
	case "folder_directory":
		if !s.mode.allowActions {
			return jobsListResult{}, false, false
		}
		s.editFolderDirectory()
		return jobsListResult{}, false, true
	case "delete":
		if s.mode.archiveJob == nil || !hasEntry || entry.isFolder() {
			return jobsListResult{}, false, false
		}
		s.confirmArchive, s.notice = true, ""
		return jobsListResult{}, false, true
	case "previous", "previous_field", "scroll_up":
		s.selected--
	case "next", "scroll_down":
		s.selected++
	case "page_up":
		s.selected -= max(1, s.bodyHeight-1)
	case "page_down":
		s.selected += max(1, s.bodyHeight-1)
	case "home":
		s.selected = 0
	case "end":
		s.selected = len(s.entries) - 1
	default:
		return jobsListResult{}, false, false
	}
	s.notice = ""
	s.selected = min(max(0, s.selected), max(0, len(s.entries)-1))
	return jobsListResult{}, false, true
}

func (s *jobsListState) refreshFromDaemon() {
	if s.mode.refreshJobs == nil {
		return
	}
	jobs, folders, err := s.mode.refreshJobs()
	if err != nil {
		s.notice = "Refresh failed: " + dashboardText(err.Error())
		return
	}
	s.setJobs(jobs, folders)
	s.notice = "Refreshed"
}

func (s *jobsListState) closeFolder() {
	name := s.openFolder
	s.openFolder, s.notice = "", ""
	s.refresh()
	for index, entry := range s.entries {
		if entry.isFolder() && entry.folder.Name == name {
			s.selected = index
		}
	}
}

func (s *jobsListState) archiveSelected() {
	s.confirmArchive = false
	entry, ok := s.current()
	if !ok || entry.isFolder() {
		return
	}
	jobID := entry.job.ID
	if s.mode.archiveJob == nil {
		s.notice = "Archive failed: unavailable"
		return
	}
	if err := s.mode.archiveJob(jobID); err != nil {
		s.notice = "Archive failed: " + dashboardText(err.Error())
		return
	}
	for index, job := range s.jobs {
		if job.ID == jobID {
			s.jobs = slices.Delete(s.jobs, index, index+1)
			break
		}
	}
	s.refresh()
	s.notice = "Archived " + jobViewText(jobID)
}

// editFolderDirectory opens a directory picker for the open or selected folder.
func (s *jobsListState) editFolderDirectory() {
	name := s.openFolder
	if entry, ok := s.current(); name == "" && ok && entry.isFolder() {
		name = entry.folder.Name
	}
	folder, found := s.folder(name)
	if !found {
		s.notice = "Select a folder to change its directory"
		return
	}
	if s.mode.pickDirectory == nil || s.mode.moveFolder == nil {
		s.notice = "Folder failed: changing directories is unavailable"
		return
	}
	directory, err := s.mode.pickDirectory(folder.WorkspaceRoot)
	if errors.Is(err, errDirectoryPickerCancelled) {
		s.notice = "Directory unchanged"
		return
	}
	if err == nil {
		folder, err = s.mode.moveFolder(folder.Name, directory)
	}
	if err != nil {
		s.notice = "Folder failed: " + dashboardText(err.Error())
		return
	}
	for index := range s.mode.folders {
		if s.mode.folders[index].Name == folder.Name {
			s.mode.folders[index] = folder
		}
	}
	moveFolderJobs(s.jobs, folder)
	s.refresh()
	s.notice = "Moved " + folder.Name + " to " + displayJobDirectory(folder.WorkspaceRoot)
}

func runJobsListTUIWithMode(
	input, output *os.File,
	jobs []store.Job,
	mode jobsListMode,
) (jobsListResult, error) {
	return runJobsListTUIWithState(input, output, newJobsListState(jobs, mode))
}

func runJobsListTUIWithState(
	input, output *os.File,
	state *jobsListState,
) (jobsListResult, error) {
	terminalState, err := term.MakeRaw(int(input.Fd()))
	if err != nil {
		return jobsListResult{}, fmt.Errorf("enable jobs input: %w", err)
	}
	defer term.Restore(int(input.Fd()), terminalState)

	fmt.Fprint(output, "\x1b[?1049h\x1b[?25l", jobsListMouseEnable)
	defer fmt.Fprint(output, jobsListMouseDisable, "\x1b[?25h\x1b[?1049l")

	color := os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
	var frameRenderer dashboardFrameRenderer
	draw := func() {
		width, height, sizeErr := term.GetSize(int(output.Fd()))
		if sizeErr != nil || width <= 0 {
			width = 80
		}
		if sizeErr != nil || height <= 0 {
			height = 24
		}
		screen := state.screen(width, height, color)
		frameRenderer.writeTo(output, screen.Frame, width, height)
	}
	draw()

	resize, stopResize := watchDashboardResize()
	defer stopResize()

	type keyResult struct {
		character rune
		err       error
	}
	reader := bufio.NewReader(input)
	nextKey := make(chan struct{}, 1)
	inputReady := make(chan keyResult, 1)
	doneCh := make(chan struct{})
	defer close(doneCh)
	go func() {
		for {
			select {
			case <-doneCh:
				return
			case <-nextKey:
			}
			character, readErr := readTerminalKey(reader)
			select {
			case inputReady <- keyResult{character: character, err: readErr}:
			case <-doneCh:
				return
			}
		}
	}()
	nextKey <- struct{}{}

	escapeSequence := ""
	for {
		select {
		case <-resize:
			draw()
		case key := <-inputReady:
			if key.err != nil {
				return jobsListResult{}, key.err
			}
			character := key.character
			action := ""
			if escapeSequence != "" {
				escapeSequence += string(character)
				var complete bool
				action, complete = jobViewEscapeAction(escapeSequence)
				if !complete {
					nextKey <- struct{}{}
					continue
				}
				escapeSequence = ""
				if action == "" {
					nextKey <- struct{}{}
					continue
				}
				character = 0
			} else if character == '\x1b' {
				escapeSequence = "\x1b"
				nextKey <- struct{}{}
				continue
			}
			result, done, redraw := state.handle(character, action, time.Now())
			if done {
				return result, nil
			}
			if redraw {
				draw()
			}
			nextKey <- struct{}{}
		}
	}
}

func renderJobsListScreen(
	jobs []store.Job,
	width, height, selected, scroll int,
	color bool,
) jobsListScreen {
	return renderJobsListScreenWithFooter(
		jobs, width, height, selected, scroll, color, "Esc exit", "",
	)
}

func renderJobsListScreenWithQuitLabel(
	jobs []store.Job,
	width, height, selected, scroll int,
	color bool,
	quitLabel string,
) jobsListScreen {
	return renderJobsListScreenWithFooter(
		jobs, width, height, selected, scroll, color, quitLabel, "",
	)
}

func renderJobsListScreenWithFooter(
	jobs []store.Job,
	width, height, selected, scroll int,
	color bool,
	quitLabel string,
	footer string,
) jobsListScreen {
	return renderJobsListScreenWithTitleAndFooter(
		jobs, width, height, selected, scroll, color, quitLabel, footer, "Pearl",
	)
}

func renderJobsListScreenWithTitleAndFooter(
	jobs []store.Job,
	width, height, selected, scroll int,
	color bool,
	quitLabel string,
	footer string,
	title string,
) jobsListScreen {
	return renderJobsListScreenCore(
		jobs, width, height, selected, scroll, color, quitLabel, footer, title, false,
	)
}

func renderJobsListScreenShowingWorkspace(
	jobs []store.Job,
	width, height, selected, scroll int,
	color bool,
	quitLabel string,
	footer string,
	title string,
) jobsListScreen {
	return renderJobsListScreenCore(
		jobs, width, height, selected, scroll, color, quitLabel, footer, title, true,
	)
}

func renderJobsListScreenCore(
	jobs []store.Job,
	width, height, selected, scroll int,
	color bool,
	quitLabel string,
	footer string,
	title string,
	showWorkspace bool,
) jobsListScreen {
	entries := make([]jobsListEntry, len(jobs))
	for index := range jobs {
		entries[index] = jobsListEntry{job: &jobs[index]}
	}
	if footer == "" {
		footer = jobsListFooter(jobs, selected, quitLabel)
	}
	return renderJobsListEntriesScreen(entries, width, height, selected, scroll, color, jobsListView{
		title: title, footer: footer, showWorkspace: showWorkspace,
	})
}

type jobsListView struct {
	title         string
	footer        string
	empty         string
	showWorkspace bool
	showFolder    bool
}

func renderJobsListEntriesScreen(
	entries []jobsListEntry,
	width, height, selected, scroll int,
	color bool,
	view jobsListView,
) jobsListScreen {
	width = max(20, width)
	height = max(8, height)
	bodyHeight := height - 5
	layout := calculateJobsListLayout(width)
	if view.showWorkspace {
		layout = calculateJobsListLayoutWithWorkspace(width)
	}
	if len(entries) == 0 {
		selected, scroll = 0, 0
	} else {
		selected = min(max(0, selected), len(entries)-1)
		scroll = min(max(0, scroll), max(0, len(entries)-bodyHeight))
	}
	end := min(len(entries), scroll+bodyHeight)

	var frame strings.Builder
	frame.Grow(height * (width + 32))
	title := view.title
	if title == "" {
		title = "Pearl"
	}
	folders := 0
	for _, entry := range entries {
		if entry.isFolder() {
			folders++
		}
	}
	var countBuf [48]byte
	countBytes := countBuf[:0]
	if folders > 0 {
		countBytes = appendCountSummary(countBytes, folders, "folder", "folders")
		countBytes = append(countBytes, " · "...)
	}
	countBytes = appendCountSummary(countBytes, len(entries)-folders, "job", "jobs")
	titleRunes := utf8.RuneCountInString(title)
	countRunes := utf8.RuneCount(countBytes)
	if color {
		frame.WriteString(ansiBold + ansiCyan)
	}
	if titleRunes+countRunes+1 <= width {
		frame.WriteString(title)
		writeSpaces(&frame, width-titleRunes-countRunes)
		frame.Write(countBytes)
	} else {
		writeDashboardTruncated(&frame, title, width)
	}
	if color {
		frame.WriteString(ansiReset)
	}
	frame.WriteByte('\n')

	writeJobsListDivider(&frame, width, color)
	writeJobsListHeader(&frame, layout, color)
	frame.WriteByte('\n')
	if len(entries) == 0 {
		empty := view.empty
		if empty == "" {
			empty = "No jobs recorded."
		}
		if color {
			frame.WriteString(ansiDim)
		}
		writeDashboardTruncated(&frame, "  "+empty, width)
		if color {
			frame.WriteString(ansiReset)
		}
		frame.WriteByte('\n')
	}
	for index := scroll; index < end; index++ {
		entry := entries[index]
		if entry.isFolder() {
			writeJobsListFolderRow(&frame, entry, layout, index == selected, color)
		} else {
			writeJobsListRow(&frame, entry.job, layout, index == selected, color, view.showFolder)
		}
		frame.WriteByte('\n')
	}
	usedRows := end - scroll
	if len(entries) == 0 {
		usedRows = 1
	}
	for row := usedRows; row < bodyHeight; row++ {
		frame.WriteByte('\n')
	}
	writeJobsListDivider(&frame, width, color)
	hint := view.footer
	var posBuf [32]byte
	posBytes := posBuf[:0]
	if len(entries) > 0 {
		posBytes = strconv.AppendInt(posBytes, int64(selected+1), 10)
		posBytes = append(posBytes, '/')
		posBytes = strconv.AppendInt(posBytes, int64(len(entries)), 10)
	} else {
		posBytes = append(posBytes, "0/0"...)
	}
	footerColor := ansiDim
	if strings.HasPrefix(hint, "Archive ") || strings.HasPrefix(hint, "Archive failed:") ||
		strings.HasPrefix(hint, "Folder failed:") || strings.HasPrefix(hint, "Refresh failed:") ||
		strings.HasPrefix(hint, "View failed:") {
		footerColor = ansiRed
	} else if strings.HasPrefix(hint, "Archived ") || strings.HasPrefix(hint, "Moved ") ||
		strings.HasPrefix(hint, "Refreshed") {
		footerColor = ansiGreen
	} else if strings.HasPrefix(hint, "/") {
		footerColor = ansiCyan
	}
	if color {
		frame.WriteString(footerColor)
	}
	writeJobViewFooterWithRightBytes(&frame, hint, posBytes, width)
	if color {
		frame.WriteString(ansiReset)
	}
	frame.WriteByte('\n')
	return jobsListScreen{Frame: frame.String(), BodyHeight: bodyHeight}
}

func jobsListFooter(jobs []store.Job, selected int, quitLabel string) string {
	parts := []string{quitLabel, "↑/↓ navigate"}
	if len(jobs) == 0 {
		return strings.Join(parts, " · ")
	}
	selected = min(max(0, selected), len(jobs)-1)
	parts = append(parts, "Enter view")
	switch jobsListAction(jobs[selected]) {
	case "respond":
		parts = append(parts, "Space answer")
	case "run":
		parts = append(parts, "Space run")
	case "retry":
		parts = append(parts, "Space retry")
	}
	parts = append(parts, "d archive")
	return strings.Join(parts, " · ")
}

func archivedJobsListFooter(jobs []store.Job, selected int, quitLabel string) string {
	parts := []string{quitLabel, "↑/↓ navigate"}
	if len(jobs) > 0 {
		parts = append(parts, "Enter view")
	}
	return strings.Join(parts, " · ")
}

func jobsListModeFooter(
	mode jobsListMode,
	jobs []store.Job,
	selected int,
	quitLabel string,
) string {
	if mode.allowActions {
		return jobsListFooter(jobs, selected, quitLabel)
	}
	return archivedJobsListFooter(jobs, selected, quitLabel)
}

func jobsListAction(job store.Job) string {
	switch job.Status {
	case store.JobPending:
		return "run"
	case store.JobCompleted, store.JobFailed, store.JobInterrupted, store.JobCancelled:
		return "retry"
	case store.JobWaitingInput:
		return "respond"
	default:
		return ""
	}
}

func jobsListPreloadCommand(job store.Job) string {
	return jobsListPreloadCommandWithEscape(job, dashboardEscapeCommandArgument)
}

// jobsListShellPreloadCommand builds a preload line safe for TIOCSTI /
// WriteConsoleInputW injection into the user's interactive shell.
func jobsListShellPreloadCommand(job store.Job) string {
	return jobsListPreloadCommandWithEscape(job, shellEscapeArgument)
}

func jobsListPreloadCommandWithEscape(job store.Job, escape func(string) string) string {
	action := jobsListAction(job)
	if action == "" {
		return ""
	}
	return action + " " + escape(job.ID)
}

func jobCanRun(job store.Job) bool {
	action := jobsListAction(job)
	return action == "run" || action == "retry"
}

func calculateJobsListLayout(width int) jobsListLayout {
	available := max(18, width) - 2
	if width < 40 {
		idWidth := max(6, available-12)
		return jobsListLayout{IDWidth: idWidth, StatusWidth: max(1, available-idWidth-2)}
	}
	idWidth := min(20, max(12, available/3))
	statusWidth := 13
	if width < 72 {
		return jobsListLayout{
			IDWidth: idWidth, StatusWidth: statusWidth,
			PromptWidth: max(1, available-idWidth-statusWidth-4),
		}
	}
	return jobsListLayout{
		IDWidth: idWidth, StatusWidth: statusWidth, CreatedWidth: 19,
		PromptWidth: max(1, available-idWidth-statusWidth-25),
	}
}

func calculateJobsListLayoutWithWorkspace(width int) jobsListLayout {
	layout := calculateJobsListLayout(width)
	if layout.CreatedWidth == 0 {
		return layout
	}
	const workspaceWidth = 24
	layout.WorkspaceWidth = workspaceWidth
	layout.PromptWidth = max(1, layout.PromptWidth-workspaceWidth-2)
	return layout
}

func appendCountSummary(dst []byte, count int, singular, plural string) []byte {
	dst = strconv.AppendInt(dst, int64(count), 10)
	dst = append(dst, ' ')
	if count == 1 {
		return append(dst, singular...)
	}
	return append(dst, plural...)
}

func writeJobsListDivider(b *strings.Builder, width int, color bool) {
	if color {
		b.WriteString(ansiDim)
	}
	writeRule(b, width)
	if color {
		b.WriteString(ansiReset)
	}
	b.WriteByte('\n')
}

func writeJobViewFooterWithRightBytes(b *strings.Builder, hint string, right []byte, width int) {
	rightRunes := utf8.RuneCount(right)
	if width > rightRunes+2 {
		maxHint := width - rightRunes - 1
		written := writeDashboardTruncated(b, hint, maxHint)
		writeSpaces(b, max(1, width-written-rightRunes))
		b.Write(right)
		return
	}
	writeDashboardTruncated(b, hint, width)
}

func writeJobsListHeader(b *strings.Builder, layout jobsListLayout, color bool) {
	if color {
		b.WriteString(ansiBold + ansiCyan)
	}
	b.WriteString("  ")
	writeJobsListCell(b, "ID", layout.IDWidth)
	b.WriteString("  ")
	writeJobsListCell(b, "STATUS", layout.StatusWidth)
	if layout.CreatedWidth > 0 {
		b.WriteString("  ")
		writeJobsListCell(b, "CREATED", layout.CreatedWidth)
	}
	if layout.WorkspaceWidth > 0 {
		b.WriteString("  ")
		writeJobsListCell(b, "WORKSPACE", layout.WorkspaceWidth)
	}
	if layout.PromptWidth > 0 {
		b.WriteString("  ")
		writeJobsListCell(b, "PROMPT", layout.PromptWidth)
	}
	if color {
		b.WriteString(ansiReset)
	}
}

func writeJobsListCellBytes(b *strings.Builder, value []byte, width int) {
	if width <= 0 {
		return
	}
	if len(value) <= width {
		b.Write(value)
		writeSpaces(b, width-len(value))
		return
	}
	if width <= 3 {
		b.Write(value[:width])
		return
	}
	b.Write(value[:width-3])
	b.WriteString("...")
}

func writeJobsListRow(
	b *strings.Builder,
	job *store.Job,
	layout jobsListLayout,
	selected, color, showFolder bool,
) {
	prefix := "  "
	if selected {
		prefix = "› "
	}
	id := jobViewText(job.ID)
	testsFailed := job.Status == store.JobCompleted && job.Verification == "failed"
	if color && selected {
		writePainted(b, true, ansiBold+ansiCyan, prefix)
		b.WriteString(ansiBold + ansiCyan)
		writeJobsListCell(b, id, layout.IDWidth)
		b.WriteString(ansiReset)
	} else {
		b.WriteString(prefix)
		writeJobsListCell(b, id, layout.IDWidth)
	}
	b.WriteString("  ")
	writeJobsListStatusCell(b, job.Status, testsFailed, layout.StatusWidth, color)
	if layout.CreatedWidth > 0 {
		b.WriteString("  ")
		var createdBuf [32]byte
		created := appendJobCreatedAt(createdBuf[:0], job.CreatedAt)
		writeJobsListCellBytes(b, created, layout.CreatedWidth)
	}
	if layout.WorkspaceWidth > 0 {
		b.WriteString("  ")
		writeJobsListCell(b, workspaceBoardLabel(job.WorkspaceRoot), layout.WorkspaceWidth)
	}
	if layout.PromptWidth > 0 {
		b.WriteString("  ")
		prompt := dashboardTextPrefix(job.Prompt, layout.PromptWidth+1)
		if showFolder && job.Folder != "" {
			prompt = "[" + dashboardText(job.Folder) + "] " + prompt
		}
		writeJobsListPromptCell(b, prompt, testsFailed, layout.PromptWidth, color)
	}
}

func writeJobsListStatusCell(b *strings.Builder, status string, testsFailed bool, width int, color bool) {
	if testsFailed && width >= len(status)+2 {
		pad := max(0, width-len(status)-2)
		if !color {
			b.WriteString(status)
			b.WriteString(" !")
			writeSpaces(b, pad)
			return
		}
		writePainted(b, true, jobStatusColor(status), status)
		b.WriteByte(' ')
		writePainted(b, true, ansiRed, "!")
		writeSpaces(b, pad)
		return
	}
	if !color {
		writeJobsListCell(b, status, width)
		return
	}
	b.WriteString(jobStatusColor(status))
	writeJobsListCell(b, status, width)
	b.WriteString(ansiReset)
}

func writeJobsListPromptCell(b *strings.Builder, prompt string, testsFailed bool, width int, color bool) {
	const marker = "tests failed · "
	const markerLen = 15 // rune count of "tests failed · "
	if !testsFailed || width <= markerLen {
		writeJobsListCell(b, prompt, width)
		return
	}
	if !color {
		b.WriteString(marker)
	} else {
		writePainted(b, true, ansiRed, marker)
	}
	writeJobsListCell(b, prompt, width-markerLen)
}

func writeJobsListFolderRow(
	b *strings.Builder,
	entry jobsListEntry,
	layout jobsListLayout,
	selected, color bool,
) {
	prefix := "  "
	if selected {
		prefix = "› "
	}
	folder := entry.folder
	name := dashboardText(folder.Name) + "/"
	var countBuf [32]byte
	countBytes := appendCountSummary(countBuf[:0], entry.jobCount, "job", "jobs")
	if color {
		if selected {
			writePainted(b, true, ansiBold+ansiCyan, prefix)
			b.WriteString(ansiBold + ansiCyan)
			writeJobsListCell(b, name, layout.IDWidth)
			b.WriteString(ansiReset)
		} else {
			b.WriteString(prefix)
			b.WriteString(ansiBold + ansiYellow)
			writeJobsListCell(b, name, layout.IDWidth)
			b.WriteString(ansiReset)
		}
		b.WriteString("  ")
		b.WriteString(ansiDim)
		writeJobsListCellBytes(b, countBytes, layout.StatusWidth)
		b.WriteString(ansiReset)
	} else {
		b.WriteString(prefix)
		writeJobsListCell(b, name, layout.IDWidth)
		b.WriteString("  ")
		writeJobsListCellBytes(b, countBytes, layout.StatusWidth)
	}
	if layout.CreatedWidth > 0 {
		b.WriteString("  ")
		var createdBuf [32]byte
		writeJobsListCellBytes(b, appendJobCreatedAt(createdBuf[:0], folder.CreatedAt), layout.CreatedWidth)
	}
	directory := workspaceBoardLabel(folder.WorkspaceRoot)
	if layout.WorkspaceWidth > 0 {
		b.WriteString("  ")
		writeJobsListCell(b, directory, layout.WorkspaceWidth)
		directory = ""
	}
	if layout.PromptWidth > 0 {
		b.WriteString("  ")
		writeJobsListCell(b, directory, layout.PromptWidth)
	}
}

func jobsListCell(value string, width int) string {
	value = dashboardTruncate(value, width)
	pad := width - utf8.RuneCountInString(value)
	if pad <= 0 {
		return value
	}
	var b strings.Builder
	b.Grow(len(value) + pad)
	b.WriteString(value)
	writeSpaces(&b, pad)
	return b.String()
}
