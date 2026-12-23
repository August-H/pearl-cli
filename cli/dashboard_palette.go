package cli

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// A picker never owns the command draft. Only an explicit selection hands a
// replacement back to the composer, and that replacement still needs Enter.
type dashboardPalette struct {
	commands, history, matches []dashboardCommandSuggestion
	showHistory                bool
	query                      composerBuffer
	selected, rows             int
	wheel                      listWheelNavigation
	notice                     string
}

func newDashboardPalette(showHistory bool, history dashboardHistory, inbox dashboardInbox) *dashboardPalette {
	p := &dashboardPalette{showHistory: showHistory}
	if len(inbox.jobs) > 0 {
		// Bind these commands to the job that was selected when the picker
		// opened, even if the inbox changes during a refresh.
		job := inbox.jobs[inbox.selected]
		add := func(action, description string) {
			p.commands = append(p.commands, dashboardCommandSuggestion{
				usage:       action + " " + dashboardText(job.ID),
				completion:  action + " " + dashboardEscapeCommandArgument(job.ID),
				description: description,
			})
		}
		if dashboardJobPickers["respond"].include(*job) {
			add("respond", "Reply to the selected job")
		}
		add("jobs view", "Inspect the selected job")
		add("attach", "Follow the selected job's output")
		add("cancel", "Cancel the selected job")
	}
	p.commands = append(p.commands, dashboardCommandSuggestion{
		usage: "job", completion: "job", description: "Open the New job form",
	})
	for _, option := range dashboardCommandOptions {
		// Autocomplete uses the same initial text for all job templates.
		// Give each palette result its own editable starting point.
		switch option.usage {
		case "job <prompt> -n <name>":
			option.completion = "job -n "
		case "job <prompt> [-n name] --directory":
			option.completion = "job --directory "
		case "job <prompt> --folder <name>":
			option.completion = "job --folder "
		}
		p.commands = append(p.commands, option)
	}
	seen := make(map[string]bool, len(history.entries))
	for i := len(history.entries) - 1; i >= 0; i-- {
		command := history.entries[i]
		if !seen[command] {
			p.history = append(p.history, dashboardCommandSuggestion{usage: command, completion: command})
			seen[command] = true
		}
	}
	p.filter()
	return p
}

func (p *dashboardPalette) filter() {
	p.matches = p.matches[:0]
	p.selected = 0
	p.notice = ""
	source := p.commands
	if p.showHistory {
		source = p.history
	}
	terms := strings.Fields(strings.ToLower(p.query.text))
	var secondary []dashboardCommandSuggestion
	for _, item := range source {
		if len(terms) == 0 {
			p.matches = append(p.matches, item)
			continue
		}
		usage := strings.ToLower(item.usage)
		desc := strings.ToLower(item.description)
		matches := true
		for _, term := range terms {
			if !strings.Contains(usage, term) && !strings.Contains(desc, term) {
				matches = false
				break
			}
		}
		if matches {
			if p.showHistory || strings.HasPrefix(usage, terms[0]) {
				p.matches = append(p.matches, item)
			} else {
				secondary = append(secondary, item)
			}
		}
	}
	p.matches = append(p.matches, secondary...)
}

func (p *dashboardPalette) addText(text string) {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)
	if !p.query.insert(text) {
		p.notice = "Search is too long."
		return
	}
	p.filter()
}

func (p *dashboardPalette) applyAction(action string) {
	action = p.wheel.filter(action, time.Now())
	switch action {
	case "previous_field":
		p.showHistory = !p.showHistory
		p.filter()
	case "previous", "scroll_up":
		p.selected--
	case "next", "scroll_down":
		p.selected++
	case "page_up":
		p.selected -= max(1, p.rows-1)
	case "page_down":
		p.selected += max(1, p.rows-1)
	case "home":
		p.selected = 0
	case "end":
		p.selected = len(p.matches) - 1
	default:
		before := p.query.text
		if p.query.move(action, 1) && before != p.query.text {
			p.filter()
		}
	}
	p.selected = min(max(0, p.selected), max(0, len(p.matches)-1))
}

func (p *dashboardPalette) handleKey(key rune) (string, bool) {
	switch key {
	case escapeKey, 3, 4:
		return "", true
	case '\r':
		if len(p.matches) > 0 {
			return p.matches[p.selected].completion, true
		}
		return "", false
	case '\t':
		p.showHistory = !p.showHistory
	case 16, 18: // Ctrl+P, Ctrl+R
		p.showHistory = key == 18
	case 8, 127:
		p.query.backspace()
	case 21:
		p.query.set("")
	case 23:
		p.query.deleteWordBackward()
	default:
		if key >= 0 && !unicode.IsControl(key) {
			p.addText(string(key))
		}
		return "", false
	}
	p.filter()
	return "", false
}

func (p *dashboardPalette) render(width, height int, color bool) string {
	width, height = max(1, width), max(1, height)
	tabs, placeholder := "[Commands]   History", "Find a command or describe an action"
	if p.showHistory {
		tabs, placeholder = " Commands   [History]", "Search commands from this session"
	}
	if width >= 38 {
		tabs = "◇ Pearl / " + tabs
	}
	count := fmt.Sprintf("%d/%d", min(p.selected+1, len(p.matches)), len(p.matches))
	var out strings.Builder
	row := func(style, text string) {
		if out.Len() > 0 {
			out.WriteByte('\n')
		}
		writePainted(&out, color && style != "", style, dashboardTruncate(text, width))
	}
	if height >= 4 {
		row(ansiBold+ansiCyan, inboxSides(tabs, count, width, false, ""))
	}
	query := renderRepositoryCursorLine(p.query, max(0, width-3))
	if p.query.text == "" {
		query += " " + placeholder
	}
	row(ansiCyan, "› "+query)
	if height == 1 {
		return out.String()
	}
	dividers := height >= 7
	if dividers {
		row(ansiDim, strings.Repeat("─", width))
	}
	p.rows = height - 1
	if height >= 4 {
		p.rows--
	}
	if height >= 3 {
		p.rows--
	}
	if dividers {
		p.rows -= 2
	}
	start := min(max(0, p.selected-p.rows/2), max(0, len(p.matches)-p.rows))
	for i := range p.rows {
		idx := start + i
		if idx >= len(p.matches) {
			msg := " "
			if i == 0 {
				msg = "  No matches. Ctrl+U clears the search."
				if p.showHistory && len(p.history) == 0 {
					msg = "  No commands yet in this session."
				}
			}
			row(ansiDim, msg)
			continue
		}
		item := p.matches[idx]
		prefix, style := "  ", ""
		if idx == p.selected {
			prefix, style = "› ", ansiBold+ansiCyan
		}
		usage := dashboardTextPrefix(item.usage, width+1)
		if !p.showHistory && width >= 52 {
			column := min(37, width/2)
			gap := max(2, column-utf8.RuneCountInString(usage))
			usage += strings.Repeat(" ", gap) + item.description
		}
		row(style, prefix+usage)
	}
	if dividers {
		row(ansiDim, strings.Repeat("─", width))
	}
	if height >= 3 {
		hint := "Enter load · Tab switch · ↑↓ select · Esc back"
		if width < utf8.RuneCountInString(hint) {
			hint = "Enter load · Esc back · Tab switch"
		} else {
			hint = inboxSides(hint, "Ctrl+P commands · Ctrl+R history", width, false, "")
		}
		if p.notice != "" {
			hint = p.notice
		}
		row(ansiDim, hint)
	}
	return out.String()
}
