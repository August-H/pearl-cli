package cli

import (
	"bufio"
	"fmt"
	"iter"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/August-H/pearl-cli/internal/store"
	"golang.org/x/term"
)

const (
	jobViewHighlightOn  = "\x1b[7m"
	jobViewHighlightOff = "\x1b[27m"
)

type jobViewScreen struct {
	Frame           string
	TotalLines      int
	BodyHeight      int
	HeaderPositions []int
	MatchLines      []int
}

type jobViewSearchState struct {
	Searching  bool
	Query      string
	MatchIndex int
	HasHidden  bool
}

// jobViewState is the interactive job details view, decoupled from terminal I/O.
type jobViewState struct {
	job          store.Job
	sections     []jobViewSection
	quitLabel    string
	selected     int
	scroll       int
	bodyHeight   int
	totalLines   int
	lastWidth    int
	searching    bool
	query        string
	matchLines   []int
	matchIndex   int
	keepSelected bool
}

func newJobViewState(job store.Job, sections []jobViewSection, quitLabel string) *jobViewState {
	if quitLabel == "" {
		quitLabel = "Esc exit"
	}
	return &jobViewState{
		job:          job,
		sections:     sections,
		quitLabel:    quitLabel,
		matchIndex:   -1,
		keepSelected: true,
	}
}

func (s *jobViewState) effectiveWidth() int {
	if s.lastWidth > 0 {
		return s.lastWidth
	}
	return 80
}

func (s *jobViewState) hasCollapsedSections() bool {
	for _, section := range s.sections {
		if !section.Expanded {
			return true
		}
	}
	return false
}

func (s *jobViewState) recomputeMatches(width int) {
	if s.query == "" {
		s.matchLines = nil
		s.matchIndex = -1
		return
	}
	s.matchLines = layoutJobViewBody(s.sections, max(20, width), s.selected, 0, 0, false, s.query).matches
	if len(s.matchLines) == 0 {
		s.matchIndex = -1
		return
	}
	if s.matchIndex < 0 || s.matchIndex >= len(s.matchLines) {
		s.matchIndex = 0
	}
}

func (s *jobViewState) jumpToFirstMatchFromScroll() {
	if len(s.matchLines) == 0 {
		s.matchIndex = -1
		return
	}
	s.matchIndex = 0
	for index, line := range s.matchLines {
		if line >= s.scroll {
			s.matchIndex = index
			break
		}
	}
	s.scrollToMatch()
}

func (s *jobViewState) scrollToMatch() {
	if s.matchIndex < 0 || s.matchIndex >= len(s.matchLines) {
		return
	}
	line := s.matchLines[s.matchIndex]
	if s.bodyHeight <= 0 {
		s.scroll = line
		return
	}
	if line < s.scroll || line >= s.scroll+s.bodyHeight {
		s.scroll = max(0, line-s.bodyHeight/3)
	}
}

func (s *jobViewState) screen(width, height int, color bool) jobViewScreen {
	width = max(20, width)
	height = max(8, height)
	s.lastWidth = width
	search := jobViewSearchState{
		Searching:  s.searching,
		Query:      s.query,
		MatchIndex: s.matchIndex,
		HasHidden:  s.hasCollapsedSections(),
	}
	screen := renderJobViewScreenWithSearch(
		s.job, s.sections, width, height, s.selected, s.scroll, color, s.quitLabel, search,
	)
	if s.keepSelected && s.selected >= 0 && s.selected < len(screen.HeaderPositions) {
		header := screen.HeaderPositions[s.selected]
		previousScroll := s.scroll
		if header < s.scroll {
			s.scroll = header
		} else if header >= s.scroll+screen.BodyHeight {
			s.scroll = header - screen.BodyHeight + 1
		}
		if previousScroll != s.scroll {
			screen = renderJobViewScreenWithSearch(
				s.job, s.sections, width, height, s.selected, s.scroll, color, s.quitLabel, search,
			)
		}
	}
	s.keepSelected = false
	maxScroll := max(0, screen.TotalLines-screen.BodyHeight)
	s.scroll = min(max(0, s.scroll), maxScroll)
	s.bodyHeight = screen.BodyHeight
	s.totalLines = screen.TotalLines
	s.matchLines = screen.MatchLines
	if len(s.matchLines) == 0 {
		s.matchIndex = -1
	} else if s.matchIndex < 0 || s.matchIndex >= len(s.matchLines) {
		s.matchIndex = 0
	}
	return screen
}

// handle applies one keypress or escape-sequence action and returns whether the
// view should exit and whether it should redraw.
func (s *jobViewState) handle(character rune, action string) (bool, bool) {
	if s.searching {
		if action != "" {
			switch action {
			case "scroll_up":
				s.scroll = max(0, s.scroll-1)
				return false, true
			case "scroll_down":
				s.scroll++
				return false, true
			case "page_up":
				s.scroll = max(0, s.scroll-max(1, s.bodyHeight-1))
				return false, true
			case "page_down":
				s.scroll += max(1, s.bodyHeight-1)
				return false, true
			default:
				return false, false
			}
		}
		switch character {
		case 3, 4:
			return true, false
		case escapeKey:
			s.searching = false
			s.query = ""
			s.matchLines = nil
			s.matchIndex = -1
			return false, true
		case '\r', '\n':
			s.searching = false
			return false, true
		case 8, 127:
			runes := []rune(s.query)
			if len(runes) == 0 {
				return false, false
			}
			s.query = string(runes[:len(runes)-1])
			s.recomputeMatches(s.effectiveWidth())
			s.jumpToFirstMatchFromScroll()
			return false, true
		case 21: // Ctrl+U
			if s.query == "" {
				return false, false
			}
			s.query = ""
			s.matchLines = nil
			s.matchIndex = -1
			return false, true
		default:
			if character >= 32 && character != 127 {
				s.query += string(character)
				s.recomputeMatches(s.effectiveWidth())
				s.jumpToFirstMatchFromScroll()
				return false, true
			}
			return false, false
		}
	}

	if action == "" {
		switch character {
		case 3, 4:
			return true, false
		case escapeKey:
			if s.query != "" {
				s.query = ""
				s.matchLines = nil
				s.matchIndex = -1
				return false, true
			}
			return true, false
		case '/':
			s.searching = true
			s.query = ""
			s.matchLines = nil
			s.matchIndex = -1
			return false, true
		case 'n':
			action = "next_match"
		case 'N':
			action = "prev_match"
		case '\r', '\n', ' ':
			action = "toggle"
		case '\t':
			action = "next_section"
		case 'j':
			action = "scroll_down"
		case 'k':
			action = "scroll_up"
		case 'a', 'A':
			action = "expand_all"
		case 'c', 'C':
			action = "collapse_all"
		case 'g':
			action = "home"
		case 'G':
			action = "end"
		}
	}

	switch action {
	case "previous":
		if s.selected > 0 {
			s.selected--
			s.keepSelected = true
			return false, true
		}
		if len(s.sections) > 0 && s.sections[0].Expanded && s.scroll > 0 {
			s.scroll--
			return false, true
		}
		return false, false
	case "next":
		if s.selected < len(s.sections)-1 {
			s.selected++
			s.keepSelected = true
			return false, true
		}
		if len(s.sections) > 0 && s.sections[s.selected].Expanded {
			maxScroll := max(0, s.totalLines-s.bodyHeight)
			if s.totalLines == 0 || s.scroll < maxScroll {
				s.scroll++
				return false, true
			}
		}
		return false, false
	case "previous_field":
		if s.selected > 0 {
			s.selected--
			s.keepSelected = true
			return false, true
		}
		return false, false
	case "next_section":
		if s.selected < len(s.sections)-1 {
			s.selected++
			s.keepSelected = true
			return false, true
		}
		return false, false
	case "toggle":
		if len(s.sections) == 0 {
			return false, false
		}
		s.sections[s.selected].Expanded = !s.sections[s.selected].Expanded
		s.keepSelected = true
		if s.query != "" {
			s.recomputeMatches(s.effectiveWidth())
		}
		return false, true
	case "expand":
		if len(s.sections) == 0 || s.sections[s.selected].Expanded {
			return false, false
		}
		s.sections[s.selected].Expanded = true
		s.keepSelected = true
		if s.query != "" {
			s.recomputeMatches(s.effectiveWidth())
		}
		return false, true
	case "collapse":
		if len(s.sections) == 0 || !s.sections[s.selected].Expanded {
			return false, false
		}
		s.sections[s.selected].Expanded = false
		s.keepSelected = true
		if s.query != "" {
			s.recomputeMatches(s.effectiveWidth())
		}
		return false, true
	case "expand_all":
		for index := range s.sections {
			s.sections[index].Expanded = true
		}
		s.keepSelected = true
		if s.query != "" {
			s.recomputeMatches(s.effectiveWidth())
		}
		return false, true
	case "collapse_all":
		for index := range s.sections {
			s.sections[index].Expanded = false
		}
		s.keepSelected = true
		if s.query != "" {
			s.recomputeMatches(s.effectiveWidth())
		}
		return false, true
	case "scroll_up":
		s.scroll = max(0, s.scroll-1)
		return false, true
	case "scroll_down":
		s.scroll++
		return false, true
	case "page_up":
		s.scroll = max(0, s.scroll-max(1, s.bodyHeight-1))
		return false, true
	case "page_down":
		s.scroll += max(1, s.bodyHeight-1)
		return false, true
	case "home":
		s.scroll = 0
		return false, true
	case "end":
		s.scroll = max(0, s.totalLines-s.bodyHeight)
		return false, true
	case "next_match":
		if s.query == "" {
			return false, false
		}
		s.recomputeMatches(s.effectiveWidth())
		if len(s.matchLines) == 0 {
			return false, false
		}
		s.matchIndex = (s.matchIndex + 1) % len(s.matchLines)
		s.scrollToMatch()
		return false, true
	case "prev_match":
		if s.query == "" {
			return false, false
		}
		s.recomputeMatches(s.effectiveWidth())
		if len(s.matchLines) == 0 {
			return false, false
		}
		if s.matchIndex <= 0 {
			s.matchIndex = len(s.matchLines) - 1
		} else {
			s.matchIndex--
		}
		s.scrollToMatch()
		return false, true
	default:
		return false, false
	}
}

func runJobDetailsTUI(
	input, output *os.File,
	job store.Job,
	sections []jobViewSection,
) error {
	return runJobDetailsTUIWithQuitLabel(input, output, job, sections, "Esc exit")
}

func runJobDetailsTUIWithQuitLabel(
	input, output *os.File,
	job store.Job,
	sections []jobViewSection,
	quitLabel string,
) error {
	terminalState, err := term.MakeRaw(int(input.Fd()))
	if err != nil {
		return fmt.Errorf("enable job view input: %w", err)
	}
	defer term.Restore(int(input.Fd()), terminalState)

	fmt.Fprint(output, "\x1b[?1049h\x1b[?25l")
	defer fmt.Fprint(output, "\x1b[?25h\x1b[?1049l")

	state := newJobViewState(job, sections, quitLabel)
	color := os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
	draw := func() {
		width, height, sizeErr := term.GetSize(int(output.Fd()))
		if sizeErr != nil || width <= 0 {
			width = 80
		}
		if sizeErr != nil || height <= 0 {
			height = 24
		}
		screen := state.screen(width, height, color)
		fmt.Fprint(output, "\x1b[H", listTerminalFrame(screen.Frame))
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
		case result := <-inputReady:
			if result.err != nil {
				return result.err
			}
			character := result.character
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
			done, redraw := state.handle(character, action)
			if done {
				return nil
			}
			if redraw {
				draw()
			}
			nextKey <- struct{}{}
		}
	}
}

func jobViewEscapeAction(sequence string) (string, bool) {
	if strings.HasPrefix(sequence, "\x1b[<") {
		return jobViewMouseAction(sequence)
	}
	actions := map[string]string{
		"\x1b[Z":  "previous_field",
		"\x1b[A":  "previous",
		"\x1bOA":  "previous",
		"\x1b[B":  "next",
		"\x1bOB":  "next",
		"\x1b[C":  "expand",
		"\x1bOC":  "expand",
		"\x1b[D":  "collapse",
		"\x1bOD":  "collapse",
		"\x1b[5~": "page_up",
		"\x1b[6~": "page_down",
		"\x1b[H":  "home",
		"\x1bOH":  "home",
		"\x1b[1~": "home",
		"\x1b[7~": "home",
		"\x1b[F":  "end",
		"\x1bOF":  "end",
		"\x1b[4~": "end",
		"\x1b[8~": "end",
	}
	if action, found := actions[sequence]; found {
		return action, true
	}
	for candidate := range actions {
		if strings.HasPrefix(candidate, sequence) {
			return "", false
		}
	}
	return "", true
}

// jobViewMouseAction consumes SGR mouse reports, including clicks that have no action.
func jobViewMouseAction(sequence string) (string, bool) {
	last := sequence[len(sequence)-1]
	if last == '<' || last == ';' || last >= '0' && last <= '9' {
		return "", len(sequence) > 64
	}
	if last != 'M' && last != 'm' {
		return "", true
	}
	fields := strings.Split(sequence[3:len(sequence)-1], ";")
	if len(fields) != 3 {
		return "", true
	}
	values := [3]int{}
	for index, field := range fields {
		value, err := strconv.Atoi(field)
		if err != nil || value < 0 || index > 0 && value == 0 {
			return "", true
		}
		values[index] = value
	}
	if last == 'M' {
		// Shift, Alt, and Control occupy bits 2 through 4.
		switch values[0] &^ 28 {
		case 64:
			return "scroll_up", true
		case 65:
			return "scroll_down", true
		}
	}
	return "", true
}

func renderJobViewScreen(
	job store.Job,
	sections []jobViewSection,
	width, height, selected, scroll int,
	color bool,
) jobViewScreen {
	return renderJobViewScreenWithQuitLabel(
		job, sections, width, height, selected, scroll, color, "Esc exit",
	)
}

func renderJobViewScreenWithQuitLabel(
	job store.Job,
	sections []jobViewSection,
	width, height, selected, scroll int,
	color bool,
	quitLabel string,
) jobViewScreen {
	return renderJobViewScreenWithSearch(
		job, sections, width, height, selected, scroll, color, quitLabel, jobViewSearchState{},
	)
}

func renderJobViewScreenWithSearch(
	job store.Job,
	sections []jobViewSection,
	width, height, selected, scroll int,
	color bool,
	quitLabel string,
	search jobViewSearchState,
) jobViewScreen {
	width = max(20, width)
	height = max(8, height)
	bodyHeight := height - 4
	scroll = max(0, scroll)
	body := layoutJobViewBody(sections, width, selected, scroll, bodyHeight, color, search.Query)
	if maxScroll := max(0, body.total-bodyHeight); scroll > maxScroll {
		scroll = maxScroll
		body = layoutJobViewBody(sections, width, selected, scroll, bodyHeight, color, search.Query)
	}
	end := scroll + len(body.lines)

	var frame strings.Builder
	title := "Pearl job: " + jobViewText(job.ID)
	status := job.Status
	plainTitle := title
	if len([]rune(title))+len([]rune(status))+1 <= width {
		plainTitle += strings.Repeat(" ", width-len([]rune(title))-len([]rune(status))) + status
	}
	plainTitle = dashboardTruncate(plainTitle, width)
	if color && strings.HasSuffix(plainTitle, status) {
		prefix := strings.TrimSuffix(plainTitle, status)
		fmt.Fprintln(&frame, dashboardPaint(true, ansiBold+ansiCyan, prefix)+
			dashboardPaint(true, jobStatusColor(status), status))
	} else {
		fmt.Fprintln(&frame, plainTitle)
	}
	divider := strings.Repeat("─", width)
	fmt.Fprintln(&frame, dashboardPaint(color, ansiDim, divider))
	for _, line := range body.lines {
		fmt.Fprintln(&frame, line)
	}
	for row := end - scroll; row < bodyHeight; row++ {
		fmt.Fprintln(&frame)
	}
	fmt.Fprintln(&frame, dashboardPaint(color, ansiDim, divider))

	hint, footerStyle := jobViewFooter(quitLabel, search, len(body.matches))
	position := fmt.Sprintf("%d-%d/%d", min(scroll+1, body.total), end, body.total)
	hint = jobViewFooterWithRight(hint, position, width)
	fmt.Fprintln(&frame, dashboardPaint(color, footerStyle, hint))
	return jobViewScreen{
		Frame: frame.String(), TotalLines: body.total, BodyHeight: bodyHeight,
		HeaderPositions: body.headers, MatchLines: body.matches,
	}
}

func jobViewFooter(quitLabel string, search jobViewSearchState, matchCount int) (string, string) {
	if search.Searching {
		status := ""
		if search.Query != "" {
			if matchCount > 0 {
				index := max(0, min(search.MatchIndex, matchCount-1))
				status = fmt.Sprintf(" (%d/%d)", index+1, matchCount)
			} else if search.HasHidden {
				status = " (no matches · a expand all)"
			} else {
				status = " (no matches)"
			}
		}
		return fmt.Sprintf("/%s█%s · Enter lock · Esc clear", search.Query, status), ansiCyan
	}
	if search.Query != "" {
		status := "no matches"
		if matchCount > 0 {
			index := max(0, min(search.MatchIndex, matchCount-1))
			status = fmt.Sprintf("%d/%d", index+1, matchCount)
		} else if search.HasHidden {
			status = "no matches · a expand all"
		}
		return fmt.Sprintf("/%s (%s) · n/N jump · Esc clear · / search", search.Query, status), ansiCyan
	}
	return quitLabel + " · ↑/↓ section · Enter toggle · j/k scroll · / search · a all · c close", ansiDim
}

func jobViewFooterWithRight(hint, right string, width int) string {
	rightRunes := len([]rune(right))
	if width > rightRunes+2 {
		maxHint := width - rightRunes - 1
		hint = dashboardTruncate(hint, maxHint)
		padding := width - len([]rune(hint)) - rightRunes
		return hint + strings.Repeat(" ", max(1, padding)) + right
	}
	return dashboardTruncate(hint, width)
}

type jobViewBody struct {
	lines   []string
	total   int
	headers []int
	matches []int
}

func layoutJobViewBody(
	sections []jobViewSection,
	width, selected, scroll, height int,
	color bool,
	query string,
) jobViewBody {
	body := jobViewBody{headers: make([]int, 0, len(sections))}
	needle := jobViewLowerRunes(query)
	var plain []rune
	recordLine := func(text string, indent bool) (visible bool) {
		index := body.total
		body.total++
		if len(needle) > 0 {
			plain = plain[:0]
			if indent {
				plain = append(plain, ' ', ' ')
			}
			for _, character := range text {
				plain = append(plain, unicode.ToLower(character))
			}
			if jobViewContainsFold(plain, needle) {
				body.matches = append(body.matches, index)
			}
		}
		return index >= scroll && index-scroll < height
	}
	for index, section := range sections {
		body.headers = append(body.headers, body.total)
		marker := "▸"
		if section.Expanded {
			marker = "▾"
		}
		header := marker + " " + section.Title
		if section.Summary != "" {
			header += "  " + jobViewExpandTabs(section.Summary)
		}
		header = dashboardTruncate(header, width)
		style := ansiBold
		if index == selected {
			style = ansiBold + ansiCyan
		}
		if recordLine(header, false) {
			body.lines = append(body.lines, dashboardPaint(color, style, header))
		}
		if !section.Expanded {
			continue
		}
		content := section.Lines
		if len(content) == 0 {
			content = []string{"None recorded"}
		}
		inReasoning := false
		for _, rawLine := range content {
			expanded := jobViewExpandTabs(rawLine)
			lineStyle := ""
			if section.Title == "Transcript" {
				if style, ok := jobViewTranscriptHeaderStyle(expanded); ok {
					lineStyle = style
					inReasoning = expanded == "[assistant reasoning]"
				} else if inReasoning {
					lineStyle = ansiDim
				}
			}
			for wrappedLine, last := range jobViewWrappedLines(expanded, max(1, width-2)) {
				if recordLine(wrappedLine, true) {
					body.lines = append(body.lines, jobViewStyleLine(
						section.Title, expanded, wrappedLine, last, lineStyle, color,
					))
				}
			}
		}
	}
	if color {
		for _, index := range body.matches {
			if index >= scroll && index-scroll < len(body.lines) {
				body.lines[index-scroll] = jobViewHighlightMatch(body.lines[index-scroll], query)
			}
		}
	}
	return body
}

func jobViewExpandTabs(value string) string {
	if !strings.ContainsRune(value, '\t') {
		return value
	}
	return strings.ReplaceAll(value, "\t", "    ")
}

func jobViewTranscriptHeaderStyle(line string) (string, bool) {
	switch {
	case line == "[assistant reasoning]":
		return ansiDim + ansiYellow, true
	case line == "[user]":
		return ansiBold + ansiBlue, true
	case line == "[assistant]":
		return ansiBold + ansiGreen, true
	case strings.HasPrefix(line, "[tool call]"):
		return ansiBold + ansiCyan, true
	case strings.HasPrefix(line, "[tool result:"):
		return ansiBold + ansiYellow, true
	case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
		return ansiBold, true
	default:
		return "", false
	}
}

func jobViewStyleLine(
	sectionTitle, logicalLine, wrappedLine string,
	isLastWrapped bool,
	transcriptStyle string,
	color bool,
) string {
	if !color || wrappedLine == "" {
		return "  " + wrappedLine
	}
	switch sectionTitle {
	case "Overview":
		if strings.HasPrefix(wrappedLine, "Status: ") {
			status := strings.TrimPrefix(wrappedLine, "Status: ")
			return "  Status: " + dashboardPaint(true, jobStatusColor(status), status)
		}
		if strings.HasPrefix(wrappedLine, "Tests: ") {
			value := strings.TrimPrefix(wrappedLine, "Tests: ")
			return "  Tests: " + dashboardPaint(true, jobViewVerificationColor(value), value)
		}
		if strings.HasPrefix(wrappedLine, "Merge: ") {
			value := strings.TrimPrefix(wrappedLine, "Merge: ")
			return "  Merge: " + dashboardPaint(true, jobViewMergeColor(value), value)
		}
		if strings.HasPrefix(wrappedLine, "Merge error: ") {
			value := strings.TrimPrefix(wrappedLine, "Merge error: ")
			return "  Merge error: " + dashboardPaint(true, ansiRed, value)
		}
	case "Error":
		return "  " + dashboardPaint(true, ansiRed, wrappedLine)
	case "Waiting for input":
		return "  " + dashboardPaint(true, ansiMagenta, wrappedLine)
	case "Changed files":
		if strings.HasPrefix(logicalLine, "Run ") && strings.Contains(logicalLine, " · ") {
			return "  " + dashboardPaint(true, ansiBold+ansiCyan, wrappedLine)
		}
		if styled, ok := jobViewStyleChangeAction(wrappedLine, false); ok {
			return "  " + styled
		}
		if strings.HasPrefix(logicalLine, "Based on tool records") ||
			logicalLine == "No file changes captured." ||
			strings.HasPrefix(logicalLine, "Changes will be captured") {
			return "  " + dashboardPaint(true, ansiDim, wrappedLine)
		}
	case "Diffs":
		if strings.HasPrefix(logicalLine, "Run ") && strings.Contains(logicalLine, " · ") {
			return "  " + dashboardPaint(true, ansiBold+ansiCyan, wrappedLine)
		}
		if styled, ok := jobViewStyleChangeAction(wrappedLine, true); ok {
			return "  " + styled
		}
		switch {
		case strings.HasPrefix(logicalLine, "diff --git "),
			strings.HasPrefix(logicalLine, "+++ "),
			strings.HasPrefix(logicalLine, "--- "):
			return "  " + dashboardPaint(true, ansiBold, wrappedLine)
		case strings.HasPrefix(logicalLine, "@@"):
			return "  " + dashboardPaint(true, ansiCyan, wrappedLine)
		case strings.HasPrefix(logicalLine, "+"):
			return "  " + dashboardPaint(true, ansiGreen, wrappedLine)
		case strings.HasPrefix(logicalLine, "-"):
			return "  " + dashboardPaint(true, ansiRed, wrappedLine)
		}
	case "Tool activity":
		if isLastWrapped {
			if prefix, ok := strings.CutSuffix(wrappedLine, "  ok"); ok {
				return "  " + prefix + "  " + dashboardPaint(true, ansiGreen, "ok")
			}
			if prefix, ok := strings.CutSuffix(wrappedLine, "  failed"); ok {
				return "  " + prefix + "  " + dashboardPaint(true, ansiRed, "failed")
			}
			if wrappedLine == "ok" && strings.HasSuffix(logicalLine, "  ok") {
				return "  " + dashboardPaint(true, ansiGreen, "ok")
			}
			if wrappedLine == "failed" && strings.HasSuffix(logicalLine, "  failed") {
				return "  " + dashboardPaint(true, ansiRed, "failed")
			}
		}
	case "Transcript":
		if transcriptStyle != "" {
			return "  " + dashboardPaint(true, transcriptStyle, wrappedLine)
		}
	}
	return "  " + wrappedLine
}

func jobViewVerificationColor(value string) string {
	switch value {
	case "passed":
		return ansiGreen
	case "failed":
		return ansiRed
	case "running":
		return ansiYellow
	default:
		return ansiDim
	}
}

func jobViewMergeColor(value string) string {
	switch {
	case strings.HasPrefix(value, store.MergeMerged):
		return ansiGreen
	case strings.HasPrefix(value, store.MergeConflict), strings.HasPrefix(value, store.MergeFailed):
		return ansiRed
	case strings.HasPrefix(value, store.MergeQueued),
		strings.HasPrefix(value, store.MergeMerging),
		strings.HasPrefix(value, store.MergeResolving):
		return ansiYellow
	default:
		return ansiDim
	}
}

func jobViewStyleChangeAction(line string, boldPath bool) (string, bool) {
	for _, entry := range []struct {
		prefix string
		color  string
	}{
		{"created ", ansiGreen},
		{"modified ", ansiYellow},
		{"deleted ", ansiRed},
	} {
		if strings.HasPrefix(line, entry.prefix) {
			action := strings.TrimSpace(entry.prefix)
			rest := strings.TrimPrefix(line, action)
			if boldPath {
				return dashboardPaint(true, entry.color, action) + dashboardPaint(true, ansiBold, rest), true
			}
			return dashboardPaint(true, entry.color, action) + rest, true
		}
	}
	return "", false
}

func jobViewLowerRunes(value string) []rune {
	runes := []rune(value)
	for index, r := range runes {
		runes[index] = unicode.ToLower(r)
	}
	return runes
}

func jobViewContainsFold(haystack, needle []rune) bool {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return false
	}
	limit := len(haystack) - len(needle)
	for start := 0; start <= limit; start++ {
		matched := true
		for offset, want := range needle {
			if haystack[start+offset] != want {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// jobViewHighlightMatch highlights case-insensitive occurrences of query inside
// an ANSI-styled line without corrupting existing SGR color escapes.
func jobViewHighlightMatch(styledLine, query string) string {
	needle := jobViewLowerRunes(query)
	if len(needle) == 0 {
		return styledLine
	}
	var visible []rune
	for i := 0; i < len(styledLine); {
		if styledLine[i] == '\x1b' && i+1 < len(styledLine) && styledLine[i+1] == '[' {
			end := i + 2
			for end < len(styledLine) && styledLine[end] != 'm' {
				end++
			}
			if end < len(styledLine) {
				i = end + 1
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(styledLine[i:])
		visible = append(visible, unicode.ToLower(r))
		i += size
	}
	if len(needle) > len(visible) {
		return styledLine
	}
	mark := make([]bool, len(visible))
	foundAny := false
	limit := len(visible) - len(needle)
	for start := 0; start <= limit; start++ {
		matched := true
		for offset, want := range needle {
			if visible[start+offset] != want {
				matched = false
				break
			}
		}
		if matched {
			foundAny = true
			for offset := range needle {
				mark[start+offset] = true
			}
		}
	}
	if !foundAny {
		return styledLine
	}

	var out strings.Builder
	out.Grow(len(styledLine) + 16)
	visibleIdx := 0
	inHighlight := false
	for i := 0; i < len(styledLine); {
		if styledLine[i] == '\x1b' && i+1 < len(styledLine) && styledLine[i+1] == '[' {
			end := i + 2
			for end < len(styledLine) && styledLine[end] != 'm' {
				end++
			}
			if end < len(styledLine) {
				seq := styledLine[i : end+1]
				out.WriteString(seq)
				if inHighlight && seq == ansiReset {
					out.WriteString(jobViewHighlightOn)
				}
				i = end + 1
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(styledLine[i:])
		wantHighlight := mark[visibleIdx]
		if wantHighlight && !inHighlight {
			out.WriteString(jobViewHighlightOn)
			inHighlight = true
		} else if !wantHighlight && inHighlight {
			out.WriteString(jobViewHighlightOff)
			inHighlight = false
		}
		out.WriteRune(r)
		visibleIdx++
		i += size
	}
	if inHighlight {
		out.WriteString(jobViewHighlightOff)
	}
	return out.String()
}

func jobViewWrapLine(value string, width int) []string {
	var lines []string
	for line := range jobViewWrappedLines(value, width) {
		lines = append(lines, line)
	}
	return lines
}

func jobViewWrappedLines(line string, width int) iter.Seq2[string, bool] {
	return func(yield func(string, bool) bool) {
		value := line
		if !utf8.ValidString(value) {
			value = string([]rune(value))
		}
		for len(value) > width {
			cut, space, count := 0, 0, 0
			for offset, character := range value {
				if count == width {
					cut = offset
					break
				}
				if character == ' ' || character == '\t' {
					space = offset
				}
				count++
			}
			if cut == 0 {
				break
			}
			if space > 0 {
				cut = space
			}
			if !yield(strings.TrimRight(value[:cut], " \t"), false) {
				return
			}
			value = strings.TrimLeft(value[cut:], " \t")
		}
		yield(value, true)
	}
}
