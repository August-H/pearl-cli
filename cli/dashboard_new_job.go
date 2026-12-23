package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/August-H/pearl-cli/internal/store"
)

type dashboardJobFormResult int

const (
	dashboardJobEditing dashboardJobFormResult = iota
	dashboardJobCancelled
	dashboardJobSave
	dashboardJobRun
)

const (
	jobFieldPrompt = iota
	jobFieldName
	jobFieldFolder
	jobFieldAction
	jobFieldCount
)

type dashboardJobForm struct {
	prompt, name   composerBuffer
	promptWidth    int
	workspace      string
	folders        []store.Folder
	focus, target  int
	run            bool
	confirmDiscard bool
	notice         string
}

func newDashboardJobForm(workspace string, folders []store.Folder) *dashboardJobForm {
	// Keep a stable snapshot so a refresh cannot change the selected folder.
	return &dashboardJobForm{workspace: workspace, folders: slices.Clone(folders), promptWidth: 75}
}

func (f *dashboardJobForm) destination() (folder, directory string) {
	if f.target == 0 {
		return "", f.workspace
	}
	selected := f.folders[f.target-1]
	return selected.Name, selected.WorkspaceRoot
}

type dashboardJobRequest struct {
	name, prompt, workspace, folder string
	run                             bool
}

func (f *dashboardJobForm) request(run bool) (dashboardJobRequest, error) {
	prompt := strings.TrimSpace(f.prompt.text)
	if prompt == "" {
		f.focus = jobFieldPrompt
		return dashboardJobRequest{}, errors.New("Enter a prompt for the job.")
	}
	name := strings.TrimSpace(f.name.text)
	if err := store.ValidateJobName(name); err != nil {
		f.focus = jobFieldName
		return dashboardJobRequest{}, err
	}
	folder, workspace := f.destination()
	return dashboardJobRequest{name: name, prompt: prompt, workspace: workspace, folder: folder, run: run}, nil
}

// Once a job is saved, return its ID even if starting it fails. Retrying
// creation from the form could otherwise create a duplicate job.
func (r dashboardJobRequest) submit(ctx context.Context, client *daemonClient) (string, dashboardNotice) {
	job, err := client.submitJob(ctx, r.name, r.prompt, r.workspace, r.folder)
	if err != nil {
		return "", errorNotice(dashboardText(err.Error()))
	}
	if job.ID == "" {
		return "", errorNotice("No job ID received. Check the Jobs board before trying again.")
	}
	id := dashboardText(job.ID)
	if r.folder != "" && job.WorkspaceRoot != r.workspace {
		return job.ID, errorNotice("Saved " + id + " pending. Folder changed to " + dashboardText(job.WorkspaceRoot) + ".")
	}
	if !r.run {
		return job.ID, successNotice("Saved " + id + " pending. Start with run " + dashboardText(dashboardEscapeCommandArgument(job.ID)))
	}
	if _, _, err := client.startJob(ctx, job.ID); err != nil {
		return job.ID, errorNotice("Saved " + id + ". Could not start job: " + dashboardText(err.Error()))
	}
	return job.ID, successNotice("Started " + id + " in the background.")
}

func (f *dashboardJobForm) field() *composerBuffer {
	switch f.focus {
	case jobFieldPrompt:
		return &f.prompt
	case jobFieldName:
		return &f.name
	}
	return nil
}

func (f *dashboardJobForm) addText(text string) {
	f.confirmDiscard, f.notice = false, ""
	field := f.field()
	if field == nil {
		return
	}
	if f.focus == jobFieldName {
		text = strings.TrimRight(text, "\r\n")
		if strings.IndexFunc(text, unicode.IsControl) >= 0 {
			f.notice = "Job ID must be one line without control characters."
			return
		}
	} else {
		text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	}
	if !field.insert(text) {
		f.notice = "Draft exceeds 1 MB. Text was not added."
	}
}

func (f *dashboardJobForm) handleKey(key rune) dashboardJobFormResult {
	switch key {
	case 3, 4, escapeKey:
		if f.confirmDiscard || f.prompt.text == "" && f.name.text == "" {
			return dashboardJobCancelled
		}
		f.confirmDiscard = true
		f.notice = "Esc again to discard this job draft."
		return dashboardJobEditing
	}
	f.confirmDiscard, f.notice = false, ""
	switch key {
	case '\t':
		f.focus = (f.focus + 1) % jobFieldCount
	case '\r':
		if f.focus == jobFieldAction {
			if f.run {
				return dashboardJobRun
			}
			return dashboardJobSave
		}
		if f.focus == jobFieldPrompt && strings.HasSuffix(f.prompt.text[:f.prompt.cursor], "\\") {
			f.prompt.backspace()
			f.addText("\n")
		} else {
			f.focus++
		}
	case '\n', composerNewlineKey:
		f.addText("\n")
	default:
		if field := f.field(); field != nil {
			switch key {
			case 8, 127:
				field.backspace()
			case 1: // Ctrl+A
				field.move("home", 1)
			case 5: // Ctrl+E
				field.move("end", 1)
			case 11: // Ctrl+K
				field.killToLineEnd()
			case 21: // Ctrl+U
				field.killToLineStart()
			case 23: // Ctrl+W
				field.deleteWordBackward()
			default:
				if key >= 0 && !unicode.IsControl(key) {
					f.addText(string(key))
				}
			}
		}
	}
	return dashboardJobEditing
}

func (f *dashboardJobForm) applyAction(action string) {
	f.confirmDiscard, f.notice = false, ""
	vertical := action == "previous" || action == "next"
	if field := f.field(); field != nil && (!vertical || f.focus == jobFieldPrompt) && field.move(action, f.promptWidth) {
		return
	}
	switch action {
	case "previous_field", "previous":
		f.focus = (f.focus + jobFieldCount - 1) % jobFieldCount
	case "next":
		f.focus = (f.focus + 1) % jobFieldCount
	case "collapse", "expand":
		if f.focus == jobFieldFolder {
			delta := 1
			if action == "collapse" {
				delta = -1
			}
			count := len(f.folders) + 1
			f.target = (f.target + delta + count) % count
		} else if f.focus == jobFieldAction {
			f.run = action == "expand"
		}
	}
}

func (f *dashboardJobForm) render(width, height int, color bool) string {
	width, height = max(1, min(92, width)), max(1, height)
	var lines []string
	add := func(style, text string) {
		lines = append(lines, dashboardPaint(color && style != "", style, dashboardTruncate(text, width)))
	}
	active := 0
	field := func(index int, label string) {
		if f.focus == index {
			active = len(lines)
			add(ansiBold+ansiCyan, "› "+label)
		} else {
			add("", "  "+label)
		}
	}
	add(ansiBold+ansiCyan, inboxSides("◇ Pearl / New job", fmt.Sprintf("%d / %d", f.focus+1, jobFieldCount), width, false, ""))
	// A compact screen keeps the prompt, directory and submit action together.
	roomy := height >= 14 && width >= 24
	promptHeight := max(1, min(8, height-7))
	if roomy {
		add("", "")
		promptHeight = min(8, height-12)
	}
	f.promptWidth = max(1, width-5)
	var rows []string
	promptLabel := "Prompt"
	if f.focus == jobFieldPrompt {
		var above, below bool
		rows, above, below = composerViewportAtCursor(f.prompt.text, f.prompt.cursor, f.promptWidth, promptHeight)
		if above {
			promptLabel += " ↑"
		}
		if below {
			promptLabel += " ↓"
		}
	} else {
		rows = composerRows(f.prompt.text, f.promptWidth, promptHeight)
	}
	field(jobFieldPrompt, promptLabel)
	if roomy {
		add(ansiDim, "╭"+strings.Repeat("─", width-2)+"╮")
	}
	if f.focus == jobFieldPrompt {
		active = len(lines)
	}
	if f.prompt.text == "" {
		rows[0] += " Describe what you want the agent to do"
	}
	for i := range promptHeight {
		row := ""
		if i < len(rows) {
			row = dashboardTruncate(rows[i], f.promptWidth+1)
		}
		if roomy {
			add("", autonomousBoxLine(row, utf8.RuneCountInString(row), width-4))
		} else {
			add("", "  "+row)
		}
	}
	if roomy {
		add(ansiDim, "╰"+strings.Repeat("─", width-2)+"╯")
		add("", "")
	}
	nameLabel, folderLabel := "Job ID    ", "Folder    "
	if width < 32 {
		nameLabel, folderLabel = "ID ", "In "
	}
	name := f.name.text
	if f.focus == jobFieldName {
		name = renderRepositoryCursorLine(f.name, max(0, width-len(nameLabel)-3))
		if f.name.text == "" {
			name += " "
		}
	}
	if f.name.text == "" {
		name += fmt.Sprintf("Automatic (optional, up to %d characters)", store.MaxJobNameLength)
	}
	field(jobFieldName, nameLabel+name)
	folder, directory := f.destination()
	if folder == "" {
		folder = "Current workspace"
	}
	if len(f.folders) > 0 {
		folder = fmt.Sprintf("← %s →  %d/%d", dashboardText(folder), f.target+1, len(f.folders)+1)
	}
	field(jobFieldFolder, folderLabel+folder)
	indent := strings.Repeat(" ", 2+len(folderLabel))
	add(ansiDim, indent+dashboardPromptText(displayJobDirectory(directory), width-len(indent)))
	if roomy {
		add("", "")
	}
	action := "[ Save pending ]    Run in background"
	if f.run {
		action = "  Save pending    [ Run in background ]"
	}
	if width < 41 {
		action = "[ Save pending ]"
		if f.run {
			action = "[ Run in background ]"
		}
	}
	field(jobFieldAction, action)

	hint := "Enter next · Tab move · Esc cancel"
	switch f.focus {
	case jobFieldPrompt:
		hint = "Ctrl+J new line · " + hint
	case jobFieldFolder:
		if len(f.folders) != 0 {
			hint = "←/→ choose folder · " + hint
		}
	case jobFieldAction:
		hint = "←/→ choose · Enter save · Tab edit · Esc cancel"
		if f.run {
			hint = "←/→ choose · Enter run · Tab edit · Esc cancel"
		}
	}
	if len(lines) >= height {
		start := min(max(0, active-height/2), len(lines)-height+1)
		lines = lines[start : start+height-1]
	}
	if f.notice != "" {
		add(ansiYellow, dashboardText(f.notice))
	} else {
		add(ansiDim, hint)
	}
	return strings.Join(lines, "\n")
}
