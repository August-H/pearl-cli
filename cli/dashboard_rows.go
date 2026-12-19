package cli

import "strings"

// dashboardRows counts all wrapped rows but keeps just one screen of them.
// The original command output or session remains available to redraw any
// earlier window when the user scrolls back.
type dashboardRows struct {
	lines []dashboardRow
	total int
	limit int
	draw  func(*dashboardRows)
}

type dashboardRow struct {
	text, style string
	indent      bool
}

func newDashboardRows(height int, draw func(*dashboardRows)) *dashboardRows {
	rows := &dashboardRows{lines: make([]dashboardRow, height), draw: draw}
	draw(rows)
	return rows
}

func (rows *dashboardRows) line(text string) {
	rows.add(dashboardRow{text: text})
}

func (rows *dashboardRows) done() bool {
	return rows.limit > 0 && rows.total >= rows.limit
}

func (rows *dashboardRows) add(row dashboardRow) {
	if rows.done() {
		return
	}
	rows.lines[rows.total%len(rows.lines)] = row
	rows.total++
}

func (rows *dashboardRows) window(start, end int) string {
	if start < rows.total-len(rows.lines) {
		// While scrolled up, replay up to the requested end. Leave the
		// original tail and total intact for subsequent scroll actions.
		earlier := &dashboardRows{lines: make([]dashboardRow, end-start), limit: end}
		rows.draw(earlier)
		rows = earlier
	}
	var b strings.Builder
	for i := start; i < end; i++ {
		row := rows.lines[i%len(rows.lines)]
		if row.style != "" {
			b.WriteString(row.style)
		}
		if row.indent {
			b.WriteString("  ")
		}
		b.WriteString(row.text)
		if row.style != "" {
			b.WriteString(ansiReset)
		}
		b.WriteByte('\n')
	}
	return b.String()
}
