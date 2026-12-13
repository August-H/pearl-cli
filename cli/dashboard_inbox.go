package cli

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/August-H/pearl-cli/internal/daemon"
	"github.com/August-H/pearl-cli/internal/store"
)

type dashboardInbox struct {
	jobs                     []*store.Job
	selected                 int
	visibleRows              int
	waiting, running, queued int
}

func newDashboardInbox(jobs []store.Job, selectedID string) dashboardInbox {
	var inbox dashboardInbox
	add := func(status string) int {
		before := len(inbox.jobs)
		for index := range jobs {
			job := &jobs[index]
			if job.Status != status {
				continue
			}
			if selectedID != "" && job.ID == selectedID {
				inbox.selected = len(inbox.jobs)
			}
			inbox.jobs = append(inbox.jobs, job)
		}
		return len(inbox.jobs) - before
	}
	inbox.waiting = add(store.JobWaitingInput)
	inbox.running = add(store.JobRunning)
	inbox.queued = add(store.JobQueued)
	return inbox
}

func (inbox dashboardInbox) focused(view dashboardCommandView, draft string) bool {
	return len(inbox.jobs) > 0 && !view.commandMode && !view.running && view.command == "" && draft == ""
}

func (inbox dashboardInbox) shortcut(key rune) []string {
	job := inbox.jobs[inbox.selected]
	switch key {
	case 'r':
		if job.Status == store.JobWaitingInput {
			return []string{"respond", job.ID}
		}
	case '\r':
		return []string{"jobs", "view", job.ID}
	}
	return nil
}

func (view *dashboardJobDetailsView) focusTranscript() {
	for index := range view.sections {
		if view.sections[index].Title == "Transcript" {
			view.sections[index].Expanded = true
			view.selected = index
			return
		}
	}
}

func inboxSides(left, right string, width int, color bool, style string) string {
	gap := width - utf8.RuneCountInString(left) - utf8.RuneCountInString(right)
	if gap < 2 || right == "" {
		return dashboardTruncate(left, width)
	}
	return left + strings.Repeat(" ", gap) + dashboardPaint(color, style, right)
}

func inboxAgent(job *store.Job) string {
	if job.Harness != "" {
		return dashboardText(harnessLabel(job.Harness))
	}
	provider := job.Provider
	if provider == "" {
		provider = job.AssignedProvider
	}
	return dashboardText(strings.TrimSuffix(billingLabel(provider), " subscription"))
}

func (inbox dashboardInbox) hint(view dashboardCommandView, width int, color bool) string {
	keys := "↑↓ select   Enter open   : command"
	if inbox.selected < inbox.waiting {
		keys = "↑↓ select   r reply   : command"
	}
	if width < utf8.RuneCountInString(keys) {
		keys = ": command  ↑↓ select"
	}
	var labels []string
	if view.harness != "" {
		labels = append(labels, harnessLabel(view.harness))
	}
	if view.provider != "" {
		labels = append(labels, strings.TrimSuffix(billingLabel(daemon.BillingFor(view.provider)), " subscription"))
	}
	return inboxSides(keys, dashboardText(strings.Join(labels, " · ")), width, color, ansiDim)
}

func inboxRow(job *store.Job, now time.Time, width int, color, selected bool) string {
	marker := "  "
	if selected {
		marker = "› "
	}
	status, style := "● Running", ansiGreen
	switch job.Status {
	case store.JobWaitingInput:
		status, style = "? Waiting", ansiMagenta
	case store.JobQueued:
		status, style = "○ Queued", ansiYellow
	}
	name := dashboardText(job.ID)
	if width < 32 {
		return dashboardPaint(color, style, dashboardTruncate(marker+string([]rune(status)[0])+" "+name, width))
	}
	age := dashboardJobAge(*job, now)
	end := fmt.Sprintf("%7s", age)
	if width >= 52 {
		end = fmt.Sprintf("  %-14s%s", dashboardTruncate(inboxAgent(job), 14), end)
	}
	space := width - 13 - utf8.RuneCountInString(end)
	name = jobsListCell(name, space)
	if selected {
		name = dashboardPaint(color, ansiBold+ansiCyan, name)
	}
	return dashboardPaint(color, style, fmt.Sprintf("%s%-11s", marker, status)) + name + dashboardPaint(color, ansiDim, end)
}

func inboxQuestion(job *store.Job, now time.Time, width int, color, selected bool) []string {
	marker := "│ "
	if selected {
		marker = "› "
	}
	label := marker + "? NEEDS INPUT  " + dashboardText(job.ID)
	if width < 35 {
		label = marker + "? " + dashboardText(job.ID)
	}
	meta := dashboardJobAge(*job, now)
	if agent := inboxAgent(job); agent != "" {
		meta = agent + " · " + meta
	}
	lines := []string{dashboardPaint(color, ansiBold+ansiMagenta, inboxSides(label, meta, width, false, ""))}
	inner := max(1, width-2)
	question := dashboardTextPrefix(job.Question, 3*inner+1)
	if question == "" {
		question = "Waiting for your response."
	} else if width >= 48 {
		question = "Question: " + question
	}
	wrapped := jobViewWrapLine(dashboardTruncate(question, 3*inner), inner)
	if len(wrapped) > 3 {
		wrapped[2] = dashboardTruncate(strings.Join(wrapped[2:], " "), inner)
		wrapped = wrapped[:3]
	}
	for _, line := range wrapped {
		lines = append(lines, dashboardTruncate("│ "+line, width))
	}
	if selected {
		respond := "  → respond " + dashboardEscapeCommandArgument(dashboardText(job.ID))
		if width >= 48 && utf8.RuneCountInString(respond) <= width {
			lines = append(lines, dashboardPaint(color, ansiDim, respond))
		}
		keys := "│ [r] Reply    [Enter] View transcript"
		if width < utf8.RuneCountInString(keys) {
			keys = "│ r reply  Enter view"
		}
		lines = append(lines, dashboardPaint(color, ansiMagenta, dashboardTruncate(keys, width)))
	}
	return lines
}

func (inbox dashboardInbox) selectedLines(now time.Time, width int, color, focused bool) []string {
	job := inbox.jobs[inbox.selected]
	if job.Status == store.JobWaitingInput {
		return inboxQuestion(job, now, width, color, focused)
	}
	lines := []string{inboxRow(job, now, width, color, focused)}
	if prompt := dashboardTextPrefix(job.Prompt, width+1); prompt != "" {
		lines = append(lines, dashboardTruncate("    "+prompt, width))
	}
	return append(lines, dashboardPaint(color, ansiDim, dashboardTruncate("    "+jobRunDetails(*job), width)))
}

func (inbox *dashboardInbox) render(now time.Time, width, height int, color, focused bool) string {
	details := inbox.selectedLines(now, width, color, focused)
	header := dashboardTruncate("◇ Pearl / Inbox", width)
	if focused {
		header = inboxSides(header, "● Daemon active", width, color, ansiGreen)
	}
	lines := []string{dashboardPaint(color, ansiBold+ansiCyan, header), strings.Repeat("─", width)}
	first := 0
	title := "JOBS"
	if inbox.waiting > 0 {
		first = 1
		title = "OTHER JOBS"
		lines = append(lines, "")
		if inbox.selected == 0 {
			lines = append(lines, details...)
		} else {
			lines = append(lines, inboxQuestion(inbox.jobs[0], now, width, color, false)...)
		}
	}
	if first < len(inbox.jobs) {
		title = dashboardTruncate(title, width)
		if focused {
			counts := fmt.Sprintf("%d running / %d queued", inbox.running, inbox.queued)
			if inbox.waiting > 0 {
				counts += fmt.Sprintf(" / %d waiting", inbox.waiting)
			}
			title = inboxSides(title, counts, width, color, ansiDim)
		}
		lines = append(lines, "", title, strings.Repeat("─", width))
		count := len(inbox.jobs) - first
		if height > 0 {
			available := height - len(lines)
			if inbox.selected >= first {
				available -= len(details) - 1
			}
			count = min(count, max(1, available))
		}
		start := max(first, inbox.selected-count+1)
		inbox.visibleRows = count
		for index := start; index < start+count; index++ {
			if index == inbox.selected {
				lines = append(lines, details...)
			} else {
				lines = append(lines, inboxRow(inbox.jobs[index], now, width, color, false))
			}
		}
	}
	if height > 0 && len(lines) > height {
		lines = append(lines[:min(2, max(0, height-len(details)))], details...)
		lines = lines[:min(len(lines), height)]
		inbox.visibleRows = 1
	}
	return strings.Join(lines, "\n") + strings.Repeat("\n", max(1, height-len(lines)+1))
}
