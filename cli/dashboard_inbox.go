package cli

import (
	"strconv"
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
	for index := range jobs {
		switch jobs[index].Status {
		case store.JobWaitingInput:
			inbox.waiting++
		case store.JobRunning:
			inbox.running++
		case store.JobQueued:
			inbox.queued++
		}
	}
	total := inbox.waiting + inbox.running + inbox.queued
	if total == 0 {
		return inbox
	}
	inbox.jobs = make([]*store.Job, total)
	wIdx := 0
	rIdx := inbox.waiting
	qIdx := inbox.waiting + inbox.running
	for index := range jobs {
		job := &jobs[index]
		var slot int
		switch job.Status {
		case store.JobWaitingInput:
			slot = wIdx
			wIdx++
		case store.JobRunning:
			slot = rIdx
			rIdx++
		case store.JobQueued:
			slot = qIdx
			qIdx++
		default:
			continue
		}
		if selectedID != "" && job.ID == selectedID {
			inbox.selected = slot
		}
		inbox.jobs[slot] = job
	}
	return inbox
}

func (inbox dashboardInbox) focused(view dashboardCommandView, draft string) bool {
	return len(inbox.jobs) > 0 && !view.commandMode && !view.running && !view.hasOutput() && draft == ""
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

func (view *jobViewState) focusTranscript(width int) {
	for index := range view.sections {
		if view.sections[index].Title == "Transcript" {
			view.sections[index].Expanded = true
			view.selected = index
			view.ensureLayoutCache(max(20, width))
			view.scroll = view.cache.headers[index]
			return
		}
	}
}

func writeInboxSides(b *strings.Builder, left, right string, width int, color bool, style string) {
	gap := width - utf8.RuneCountInString(left) - utf8.RuneCountInString(right)
	if gap < 2 || right == "" {
		writeDashboardTruncated(b, left, width)
		return
	}
	b.WriteString(left)
	writeSpaces(b, gap)
	writePainted(b, color, style, right)
}

func inboxSides(left, right string, width int, color bool, style string) string {
	var b strings.Builder
	b.Grow(max(width, len(left)+len(right)+16))
	writeInboxSides(&b, left, right, width, color, style)
	return b.String()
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

func (inbox dashboardInbox) writeHint(b *strings.Builder, view dashboardCommandView, width int, color bool) {
	keys := "↑↓ select   Enter open   : command"
	if inbox.selected < inbox.waiting {
		keys = "↑↓ select   r reply   : command"
	}
	if width < utf8.RuneCountInString(keys) {
		keys = ": command  ↑↓ select"
	}
	for _, hint := range []string{"Ctrl+F find", "Ctrl+N new", "Ctrl+P commands", "Ctrl+R history"} {
		if utf8.RuneCountInString(keys)+3+len(hint) > width {
			break
		}
		keys += "   " + hint
	}
	var right string
	hLabel := ""
	if view.harness != "" {
		hLabel = harnessLabel(view.harness)
	}
	pLabel := ""
	if view.provider != "" {
		pLabel = strings.TrimSuffix(billingLabel(daemon.BillingFor(view.provider)), " subscription")
	}
	switch {
	case hLabel != "" && pLabel != "":
		right = dashboardText(hLabel + " · " + pLabel)
	case hLabel != "":
		right = dashboardText(hLabel)
	case pLabel != "":
		right = dashboardText(pLabel)
	}
	writeInboxSides(b, keys, right, width, color, ansiDim)
}

func appendDashboardJobAge(dst []byte, job *store.Job, now time.Time) []byte {
	started := job.CreatedAt
	if job.Status == store.JobRunning && job.StartedAt != nil {
		started = *job.StartedAt
	}
	age := now.Sub(started)
	if age < 0 {
		age = 0
	}
	switch {
	case age < time.Minute:
		dst = strconv.AppendInt(dst, int64(age/time.Second), 10)
		return append(dst, 's')
	case age < time.Hour:
		dst = strconv.AppendInt(dst, int64(age/time.Minute), 10)
		return append(dst, 'm')
	case age < 24*time.Hour:
		dst = strconv.AppendInt(dst, int64(age/time.Hour), 10)
		return append(dst, 'h')
	default:
		dst = strconv.AppendInt(dst, int64(age/(24*time.Hour)), 10)
		return append(dst, 'd')
	}
}

func writeInboxRow(b *strings.Builder, job *store.Job, now time.Time, width int, color, selected bool) {
	var prefix, style string
	var symbol rune
	switch job.Status {
	case store.JobWaitingInput:
		style = ansiMagenta
		symbol = '?'
		if selected {
			prefix = "› ? Waiting  "
		} else {
			prefix = "  ? Waiting  "
		}
	case store.JobQueued:
		style = ansiYellow
		symbol = '○'
		if selected {
			prefix = "› ○ Queued   "
		} else {
			prefix = "  ○ Queued   "
		}
	default:
		style = ansiGreen
		symbol = '●'
		if selected {
			prefix = "› ● Running  "
		} else {
			prefix = "  ● Running  "
		}
	}
	name := dashboardText(job.ID)
	if width < 32 {
		marker := "  "
		if selected {
			marker = "› "
		}
		if color {
			b.WriteString(style)
		}
		writeDashboardTruncated(b, marker+string(symbol)+" "+name, width)
		if color {
			b.WriteString(ansiReset)
		}
		return
	}

	var ageBuf [16]byte
	age := appendDashboardJobAge(ageBuf[:0], job, now)
	ageWidth := max(7, len(age))
	endRunes := ageWidth
	agent := ""
	if width >= 52 {
		agent = inboxAgent(job)
		endRunes += 16
	}
	space := width - 13 - endRunes

	writePainted(b, color, style, prefix)
	if selected && color {
		b.WriteString(ansiBold + ansiCyan)
		writeJobsListCell(b, name, space)
		b.WriteString(ansiReset)
	} else {
		writeJobsListCell(b, name, space)
	}
	if color {
		b.WriteString(ansiDim)
	}
	if width >= 52 {
		b.WriteString("  ")
		writeJobsListCell(b, agent, 14)
	}
	if pad := 7 - len(age); pad > 0 {
		writeSpaces(b, pad)
	}
	b.Write(age)
	if color {
		b.WriteString(ansiReset)
	}
}

func inboxRow(job *store.Job, now time.Time, width int, color, selected bool) string {
	var b strings.Builder
	b.Grow(width + 32)
	writeInboxRow(&b, job, now, width, color, selected)
	return b.String()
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
	var ageBuf [16]byte
	age := string(appendDashboardJobAge(ageBuf[:0], job, now))
	meta := age
	if agent := inboxAgent(job); agent != "" {
		meta = agent + " · " + age
	}
	lines := make([]string, 0, 6)
	lines = append(lines, dashboardPaint(color, ansiBold+ansiMagenta, inboxSides(label, meta, width, false, "")))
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
	lines := make([]string, 0, 3)
	lines = append(lines, inboxRow(job, now, width, color, focused))
	if prompt := dashboardTextPrefix(job.Prompt, width+1); prompt != "" {
		lines = append(lines, dashboardTruncate("    "+prompt, width))
	}
	return append(lines, dashboardPaint(color, ansiDim, dashboardTruncate("    "+jobRunDetailsPtr(job), width)))
}

func (inbox *dashboardInbox) render(now time.Time, width, height int, color, focused bool) string {
	details := inbox.selectedLines(now, width, color, focused)
	first := 0
	var waitingLines []string
	if inbox.waiting > 0 {
		first = 1
		if inbox.selected == 0 {
			waitingLines = details
		} else {
			waitingLines = inboxQuestion(inbox.jobs[0], now, width, color, false)
		}
	}

	prefixLines := 2 // header + rule
	if inbox.waiting > 0 {
		prefixLines += 1 + len(waitingLines) // blank + question lines
	}
	hasList := first < len(inbox.jobs)
	listCount := 0
	listStart := first
	totalLines := prefixLines
	if hasList {
		totalLines += 3 // blank + title + rule
		listCount = len(inbox.jobs) - first
		if height > 0 {
			available := height - totalLines
			if inbox.selected >= first {
				available -= len(details) - 1
			}
			listCount = min(listCount, max(1, available))
		}
		listStart = max(first, inbox.selected-listCount+1)
		inbox.visibleRows = listCount
		totalLines += listCount
		if inbox.selected >= listStart && inbox.selected < listStart+listCount {
			totalLines += len(details) - 1
		}
	}

	// Narrow-height fallback matching original truncation behavior.
	if height > 0 && totalLines > height {
		header := dashboardTruncate("◇ Pearl / Inbox", width)
		if focused {
			header = inboxSides(header, "● Daemon active", width, color, ansiGreen)
		}
		var rule strings.Builder
		rule.Grow(width * 3)
		writeRule(&rule, width)
		head := []string{dashboardPaint(color, ansiBold+ansiCyan, header), rule.String()}
		keep := min(2, max(0, height-len(details)))
		lines := append(head[:keep], details...)
		if len(lines) > height {
			lines = lines[:height]
		}
		inbox.visibleRows = 1
		var out strings.Builder
		out.Grow(height * (width + 16))
		for _, line := range lines {
			out.WriteString(line)
			out.WriteByte('\n')
		}
		for i := len(lines); i < height; i++ {
			out.WriteByte('\n')
		}
		return out.String()
	}

	outLines := max(totalLines, height)
	var b strings.Builder
	b.Grow(outLines * (width + 24))

	// Header row
	if color {
		b.WriteString(ansiBold + ansiCyan)
	}
	headerLeft := dashboardTruncate("◇ Pearl / Inbox", width)
	if focused {
		writeInboxSides(&b, headerLeft, "● Daemon active", width, color, ansiGreen)
	} else {
		b.WriteString(headerLeft)
	}
	if color {
		b.WriteString(ansiReset)
	}
	b.WriteByte('\n')

	// Header divider
	writeRule(&b, width)
	b.WriteByte('\n')

	if inbox.waiting > 0 {
		b.WriteByte('\n')
		for _, line := range waitingLines {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}

	if hasList {
		b.WriteByte('\n')
		title := "JOBS"
		if inbox.waiting > 0 {
			title = "OTHER JOBS"
		}
		title = dashboardTruncate(title, width)
		if focused {
			var countsBuf [64]byte
			counts := strconv.AppendInt(countsBuf[:0], int64(inbox.running), 10)
			counts = append(counts, " running / "...)
			counts = strconv.AppendInt(counts, int64(inbox.queued), 10)
			counts = append(counts, " queued"...)
			if inbox.waiting > 0 {
				counts = append(counts, " / "...)
				counts = strconv.AppendInt(counts, int64(inbox.waiting), 10)
				counts = append(counts, " waiting"...)
			}
			writeInboxSides(&b, title, string(counts), width, color, ansiDim)
		} else {
			b.WriteString(title)
		}
		b.WriteByte('\n')
		writeRule(&b, width)
		b.WriteByte('\n')

		for index := listStart; index < listStart+listCount; index++ {
			if index == inbox.selected {
				for _, line := range details {
					b.WriteString(line)
					b.WriteByte('\n')
				}
			} else {
				writeInboxRow(&b, inbox.jobs[index], now, width, color, false)
				b.WriteByte('\n')
			}
		}
	}

	for i := totalLines; i < height; i++ {
		b.WriteByte('\n')
	}
	return b.String()
}
