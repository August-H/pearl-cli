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

const jobViewCheckpointStride = 64

type jobViewCheckpoint struct {
	rawIndex      int
	wrappedOffset int
	inReasoning   bool
}

type jobViewSectionLayout struct {
	headerOffset int
	lineCount    int
	checkpoints  []jobViewCheckpoint
}

type jobViewLayoutCache struct {
	valid      bool
	width      int
	expanded   []bool
	lineCounts []int
	linePtrs   []*string
	totalLines int
	headers    []int
	sections   []jobViewSectionLayout
	matchValid bool
	matchQuery string
	matches    []int
	scratch    []byte
	visLines   []string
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
	cache        jobViewLayoutCache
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
		if !section.Expanded && len(section.Lines) > 0 {
			return true
		}
	}
	return false
}

// Only scan closed sections on Enter. A large transcript can stay folded and
// out of the per-keystroke search until the user finishes typing.
func (s *jobViewState) revealSearchMatches() {
	if s.query == "" || !s.hasCollapsedSections() {
		return
	}
	width := s.effectiveWidth()
	matches := jobViewLineMatcher(s.query)
	changed := false
sections:
	for i := range s.sections {
		section := &s.sections[i]
		if section.Expanded {
			continue
		}
		for _, raw := range section.Lines {
			for line := range jobViewWrappedLines(jobViewExpandTabs(raw), width-2) {
				if matches(line, true) {
					section.Expanded = true
					changed = true
					continue sections
				}
			}
		}
	}
	if changed {
		s.recomputeMatches(width)
		s.jumpToFirstMatchFromScroll()
	}
}

func (s *jobViewState) layoutMatchesCache(width int) bool {
	c := &s.cache
	if !c.valid || c.width != width || len(c.sections) != len(s.sections) {
		return false
	}
	for i := range s.sections {
		if c.expanded[i] != s.sections[i].Expanded || c.lineCounts[i] != len(s.sections[i].Lines) {
			return false
		}
		var ptr *string
		if len(s.sections[i].Lines) > 0 {
			ptr = &s.sections[i].Lines[0]
		}
		if c.linePtrs[i] != ptr {
			return false
		}
	}
	return true
}

func (s *jobViewState) ensureLayoutCache(width int) {
	if s.layoutMatchesCache(width) {
		return
	}
	c := &s.cache
	n := len(s.sections)
	if cap(c.expanded) < n {
		c.expanded = make([]bool, n)
		c.lineCounts = make([]int, n)
		c.linePtrs = make([]*string, n)
		c.headers = make([]int, n)
		c.sections = make([]jobViewSectionLayout, n)
	} else {
		c.expanded = c.expanded[:n]
		c.lineCounts = c.lineCounts[:n]
		c.linePtrs = c.linePtrs[:n]
		c.headers = c.headers[:n]
		c.sections = c.sections[:n]
	}
	wrapWidth := max(1, width-2)
	total := 0
	for i := range s.sections {
		sec := &s.sections[i]
		c.expanded[i] = sec.Expanded
		c.lineCounts[i] = len(sec.Lines)
		if len(sec.Lines) > 0 {
			c.linePtrs[i] = &sec.Lines[0]
		} else {
			c.linePtrs[i] = nil
		}
		c.headers[i] = total
		secLayout := &c.sections[i]
		secLayout.headerOffset = total
		secLayout.checkpoints = secLayout.checkpoints[:0]
		total++
		if !sec.Expanded {
			secLayout.lineCount = 1
			continue
		}
		content := sec.Lines
		if len(content) == 0 {
			content = jobViewNoneRecorded
		}
		isTranscript := sec.Title == "Transcript"
		inReasoning := false
		needCP := (len(content) + jobViewCheckpointStride - 1) / jobViewCheckpointStride
		if cap(secLayout.checkpoints) < needCP {
			secLayout.checkpoints = make([]jobViewCheckpoint, 0, needCP)
		}
		for rawIdx, rawLine := range content {
			if rawIdx%jobViewCheckpointStride == 0 {
				secLayout.checkpoints = append(secLayout.checkpoints, jobViewCheckpoint{
					rawIndex:      rawIdx,
					wrappedOffset: total,
					inReasoning:   inReasoning,
				})
			}
			if isTranscript && len(rawLine) > 0 && rawLine[0] == '[' {
				if _, ok := jobViewTranscriptHeaderStyle(rawLine); ok {
					inReasoning = rawLine == "[assistant reasoning]"
				}
			}
			total += countJobViewWrappedLines(rawLine, wrapWidth, &c.scratch)
		}
		secLayout.lineCount = total - secLayout.headerOffset
	}
	c.width = width
	c.totalLines = total
	c.valid = true
	c.matchValid = false
	c.matchQuery = ""
	c.matches = c.matches[:0]
}

func (s *jobViewState) ensureMatches(width int) []int {
	if s.query == "" {
		return nil
	}
	s.ensureLayoutCache(width)
	c := &s.cache
	if c.matchValid && c.matchQuery == s.query {
		return c.matches
	}
	c.matches = layoutJobViewBody(s.sections, width, s.selected, 0, 0, false, s.query).matches
	c.matchQuery = s.query
	c.matchValid = true
	return c.matches
}

func (s *jobViewState) recomputeMatches(width int) {
	if s.query == "" {
		s.matchLines = nil
		s.matchIndex = -1
		return
	}
	s.matchLines = s.ensureMatches(max(20, width))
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
	for i, header := range s.cache.headers {
		if header > line {
			break
		}
		s.selected = i
	}
	s.keepSelected = false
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
	bodyHeight := height - 4
	s.ensureLayoutCache(width)
	c := &s.cache
	if s.keepSelected && s.selected >= 0 && s.selected < len(c.headers) {
		header := c.headers[s.selected]
		if header < s.scroll {
			s.scroll = header
		} else if header >= s.scroll+bodyHeight {
			s.scroll = header - bodyHeight + 1
		}
	}
	s.keepSelected = false
	maxScroll := max(0, c.totalLines-bodyHeight)
	s.scroll = min(max(0, s.scroll), maxScroll)

	matches := s.ensureMatches(width)
	s.matchLines = matches
	if len(s.matchLines) == 0 {
		s.matchIndex = -1
	} else if s.matchIndex < 0 || s.matchIndex >= len(s.matchLines) {
		s.matchIndex = 0
	}

	search := jobViewSearchState{
		Searching:  s.searching,
		Query:      s.query,
		MatchIndex: s.matchIndex,
		HasHidden:  s.hasCollapsedSections(),
	}

	visLines := s.renderVisibleLinesFromCache(width, s.scroll, bodyHeight, color, matches)
	frame := buildJobViewFrame(s.job, visLines, c.totalLines, width, bodyHeight, s.scroll, color, s.quitLabel, search, len(matches))
	s.bodyHeight = bodyHeight
	s.totalLines = c.totalLines
	return jobViewScreen{
		Frame:           frame,
		TotalLines:      c.totalLines,
		BodyHeight:      bodyHeight,
		HeaderPositions: c.headers,
		MatchLines:      matches,
	}
}

func (s *jobViewState) renderVisibleLinesFromCache(width, scroll, bodyHeight int, color bool, matches []int) []string {
	c := &s.cache
	lines := c.visLines[:0]
	if bodyHeight <= 0 || c.totalLines == 0 {
		c.visLines = lines
		return lines
	}
	endLine := min(c.totalLines, scroll+bodyHeight)
	wrapWidth := max(1, width-2)

	// Binary search the first section whose end exceeds scroll.
	lo, hi := 0, len(c.sections)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if c.sections[mid].headerOffset+c.sections[mid].lineCount <= scroll {
			lo = mid + 1
		} else {
			hi = mid
		}
	}

	for secIdx := lo; secIdx < len(c.sections); secIdx++ {
		secLayout := &c.sections[secIdx]
		if secLayout.headerOffset >= endLine {
			break
		}
		sec := &s.sections[secIdx]
		if secLayout.headerOffset >= scroll && secLayout.headerOffset < endLine {
			lines = append(lines, formatJobViewHeader(sec, width, secIdx == s.selected, color))
		}
		if !sec.Expanded {
			continue
		}
		content := sec.Lines
		if len(content) == 0 {
			content = jobViewNoneRecorded
		}
		isTranscript := sec.Title == "Transcript"
		// Binary search checkpoints to jump within <64 raw lines of scroll.
		rawStart := 0
		curOffset := secLayout.headerOffset + 1
		inReasoning := false
		if len(secLayout.checkpoints) > 0 && curOffset < scroll {
			clo, chi := 0, len(secLayout.checkpoints)
			for clo < chi {
				cmid := int(uint(clo+chi) >> 1)
				if secLayout.checkpoints[cmid].wrappedOffset <= scroll {
					clo = cmid + 1
				} else {
					chi = cmid
				}
			}
			cpIdx := max(0, clo-1)
			cp := secLayout.checkpoints[cpIdx]
			rawStart = cp.rawIndex
			curOffset = cp.wrappedOffset
			inReasoning = cp.inReasoning
		}

		for rawIdx := rawStart; rawIdx < len(content) && curOffset < endLine; rawIdx++ {
			rawLine := content[rawIdx]
			lineStyle := ""
			if isTranscript {
				if len(rawLine) > 0 && rawLine[0] == '[' {
					if style, ok := jobViewTranscriptHeaderStyle(rawLine); ok {
						lineStyle = style
						inReasoning = rawLine == "[assistant reasoning]"
					} else if inReasoning {
						lineStyle = ansiDim
					}
				} else if inReasoning {
					lineStyle = ansiDim
				}
			}
			// Fast skip for raw lines completely above scroll.
			if curOffset < scroll {
				cnt := countJobViewWrappedLines(rawLine, wrapWidth, &c.scratch)
				if curOffset+cnt <= scroll {
					curOffset += cnt
					continue
				}
			}
			expanded := jobViewExpandTabs(rawLine)
			for wrappedLine, last := range jobViewWrappedLines(expanded, wrapWidth) {
				if curOffset >= endLine {
					break
				}
				if curOffset >= scroll {
					lines = append(lines, jobViewStyleLine(
						sec.Title, expanded, wrappedLine, last, lineStyle, color,
					))
				}
				curOffset++
			}
		}
	}

	if color && len(matches) > 0 && s.query != "" {
		// Binary search first match >= scroll.
		mlo, mhi := 0, len(matches)
		for mlo < mhi {
			mmid := int(uint(mlo+mhi) >> 1)
			if matches[mmid] < scroll {
				mlo = mmid + 1
			} else {
				mhi = mmid
			}
		}
		for i := mlo; i < len(matches); i++ {
			idx := matches[i]
			if idx >= scroll+len(lines) {
				break
			}
			lines[idx-scroll] = jobViewHighlightMatch(lines[idx-scroll], s.query)
		}
	}
	c.visLines = lines
	return lines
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
			s.revealSearchMatches()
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
	frame := buildJobViewFrame(job, body.lines, body.total, width, bodyHeight, scroll, color, quitLabel, search, len(body.matches))
	return jobViewScreen{
		Frame: frame, TotalLines: body.total, BodyHeight: bodyHeight,
		HeaderPositions: body.headers, MatchLines: body.matches,
	}
}

func buildJobViewFrame(
	job store.Job,
	lines []string,
	total, width, bodyHeight, scroll int,
	color bool,
	quitLabel string,
	search jobViewSearchState,
	matchCount int,
) string {
	end := scroll + len(lines)
	var frame strings.Builder
	frame.Grow((bodyHeight + 4) * (width + 24))

	title := "Pearl job: " + jobViewText(job.ID)
	status := job.Status
	titleRunes := utf8.RuneCountInString(title)
	statusRunes := utf8.RuneCountInString(status)
	if titleRunes+statusRunes+1 <= width {
		if color {
			frame.WriteString(ansiBold + ansiCyan)
			frame.WriteString(title)
			writeSpaces(&frame, width-titleRunes-statusRunes)
			frame.WriteString(ansiReset)
			writePainted(&frame, true, jobStatusColor(status), status)
		} else {
			frame.WriteString(title)
			writeSpaces(&frame, width-titleRunes-statusRunes)
			frame.WriteString(status)
		}
	} else {
		plainTitle := dashboardTruncate(title, width)
		if color && strings.HasSuffix(plainTitle, status) {
			prefix := strings.TrimSuffix(plainTitle, status)
			writePainted(&frame, true, ansiBold+ansiCyan, prefix)
			writePainted(&frame, true, jobStatusColor(status), status)
		} else {
			frame.WriteString(plainTitle)
		}
	}
	frame.WriteByte('\n')

	writeJobsListDivider(&frame, width, color)
	for _, line := range lines {
		frame.WriteString(line)
		frame.WriteByte('\n')
	}
	for row := end - scroll; row < bodyHeight; row++ {
		frame.WriteByte('\n')
	}
	writeJobsListDivider(&frame, width, color)

	hint, footerStyle := jobViewFooter(quitLabel, search, matchCount)
	var posBuf [40]byte
	pos := strconv.AppendInt(posBuf[:0], int64(min(scroll+1, total)), 10)
	pos = append(pos, '-')
	pos = strconv.AppendInt(pos, int64(end), 10)
	pos = append(pos, '/')
	pos = strconv.AppendInt(pos, int64(total), 10)
	if color {
		frame.WriteString(footerStyle)
	}
	writeJobViewFooterWithRightBytes(&frame, hint, pos, width)
	if color {
		frame.WriteString(ansiReset)
	}
	frame.WriteByte('\n')
	return frame.String()
}

func jobViewFooter(quitLabel string, search jobViewSearchState, matchCount int) (string, string) {
	if search.Searching {
		status := ""
		enter := "Enter lock"
		if search.HasHidden {
			enter = "Enter search all"
		}
		if search.Query != "" {
			if matchCount > 0 {
				index := max(0, min(search.MatchIndex, matchCount-1))
				status = fmt.Sprintf(" (%d/%d)", index+1, matchCount)
			} else if search.HasHidden {
				status = " (0 visible)"
			} else {
				status = " (no matches)"
			}
		}
		return fmt.Sprintf("/%s█%s · %s · Esc clear", search.Query, status, enter), ansiCyan
	}
	if search.Query != "" {
		status := "no matches"
		if matchCount > 0 {
			index := max(0, min(search.MatchIndex, matchCount-1))
			status = fmt.Sprintf("%d/%d", index+1, matchCount)
		}
		return fmt.Sprintf("/%s (%s) · n/N jump · Esc clear · / search", search.Query, status), ansiCyan
	}
	return quitLabel + " · ↑/↓ section · Enter toggle · j/k scroll · / search · a all · c close", ansiDim
}

var jobViewNoneRecorded = []string{"None recorded"}

func formatJobViewHeader(section *jobViewSection, width int, selected, color bool) string {
	marker := "▸ "
	if section.Expanded {
		marker = "▾ "
	}
	header := marker + section.Title
	if section.Summary != "" {
		header += "  " + jobViewExpandTabs(section.Summary)
	}
	header = dashboardTruncate(header, width)
	style := ansiBold
	if selected {
		style = ansiBold + ansiCyan
	}
	return dashboardPaint(color, style, header)
}

func isASCIIString(s string) bool {
	i := 0
	for ; i+8 <= len(s); i += 8 {
		if (s[i]|s[i+1]|s[i+2]|s[i+3]|s[i+4]|s[i+5]|s[i+6]|s[i+7])&0x80 != 0 {
			return false
		}
	}
	for ; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func asciiContainsFold(text string, indent bool, needle []byte) bool {
	nLen := len(needle)
	if nLen == 0 {
		return false
	}
	tLen := len(text)
	totalLen := tLen
	if indent {
		totalLen += 2
	}
	if nLen > totalLen {
		return false
	}
	if indent && needle[0] == ' ' {
		// Check matches overlapping the 2-space indent prefix.
		for start := 0; start < 2 && start+nLen <= totalLen; start++ {
			matched := true
			for j := 0; j < nLen; j++ {
				var c byte
				if start+j < 2 {
					c = ' '
				} else {
					c = text[start+j-2]
					if c >= 'A' && c <= 'Z' {
						c += 'a' - 'A'
					}
				}
				if c != needle[j] {
					matched = false
					break
				}
			}
			if matched {
				return true
			}
		}
	}
	if nLen > tLen {
		return false
	}
	first := needle[0]
	firstUpper := first
	if first >= 'a' && first <= 'z' {
		firstUpper = first - ('a' - 'A')
	}
	limit := tLen - nLen
	for i := 0; i <= limit; i++ {
		c := text[i]
		if c != first && c != firstUpper {
			continue
		}
		matched := true
		for j := 1; j < nLen; j++ {
			b := text[i+j]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != needle[j] {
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

func countASCIIWrappedLines(data []byte, width int) int {
	lines := 1
	for len(data) > width {
		cut := width
		for k := width - 1; k > 0; k-- {
			if data[k] == ' ' || data[k] == '\t' {
				cut = k
				break
			}
		}
		next := cut
		for next < len(data) && (data[next] == ' ' || data[next] == '\t') {
			next++
		}
		data = data[next:]
		lines++
	}
	return lines
}

func countASCIIWrappedStringLines(value string, width int) int {
	lines := 1
	for len(value) > width {
		cut := width
		for k := width - 1; k > 0; k-- {
			if value[k] == ' ' || value[k] == '\t' {
				cut = k
				break
			}
		}
		next := cut
		for next < len(value) && (value[next] == ' ' || value[next] == '\t') {
			next++
		}
		value = value[next:]
		lines++
	}
	return lines
}

func countJobViewWrappedLines(rawLine string, width int, scratch *[]byte) int {
	if strings.IndexByte(rawLine, '\t') < 0 {
		if len(rawLine) <= width {
			return 1
		}
		if isASCIIString(rawLine) {
			return countASCIIWrappedStringLines(rawLine, width)
		}
		count := 0
		for range jobViewWrappedLines(rawLine, width) {
			count++
		}
		return count
	}
	if isASCIIString(rawLine) {
		tabs := strings.Count(rawLine, "\t")
		expandedLen := len(rawLine) + 3*tabs
		if expandedLen <= width {
			return 1
		}
		buf := (*scratch)[:0]
		if cap(buf) < expandedLen {
			buf = make([]byte, 0, expandedLen)
		}
		rem := rawLine
		for {
			idx := strings.IndexByte(rem, '\t')
			if idx < 0 {
				buf = append(buf, rem...)
				break
			}
			buf = append(buf, rem[:idx]...)
			buf = append(buf, "    "...)
			rem = rem[idx+1:]
		}
		*scratch = buf
		return countASCIIWrappedLines(buf, width)
	}
	expanded := jobViewExpandTabs(rawLine)
	count := 0
	for range jobViewWrappedLines(expanded, width) {
		count++
	}
	return count
}

type jobViewBody struct {
	lines   []string
	total   int
	headers []int
	matches []int
}

// Match the same displayed text for folded sections and visible search hits.
func jobViewLineMatcher(query string) func(string, bool) bool {
	needle := jobViewLowerRunes(query)
	var asciiNeedle []byte
	if isASCIIString(query) {
		asciiNeedle = []byte(strings.ToLower(query))
	}
	var plain []rune
	return func(text string, indent bool) bool {
		if asciiNeedle != nil && isASCIIString(text) {
			return asciiContainsFold(text, indent, asciiNeedle)
		}
		plain = plain[:0]
		if indent {
			plain = append(plain, ' ', ' ')
		}
		for _, character := range text {
			plain = append(plain, unicode.ToLower(character))
		}
		return jobViewContainsFold(plain, needle)
	}
}

func layoutJobViewBody(
	sections []jobViewSection,
	width, selected, scroll, height int,
	color bool,
	query string,
) jobViewBody {
	body := jobViewBody{
		headers: make([]int, 0, len(sections)),
	}
	if height > 0 {
		body.lines = make([]string, 0, min(height, 256))
	}
	hasQuery := query != ""
	var matches func(string, bool) bool
	if hasQuery {
		matches = jobViewLineMatcher(query)
	}
	var scratch []byte
	wrapWidth := max(1, width-2)

	recordLine := func(text string, indent bool) (visible bool) {
		index := body.total
		body.total++
		if hasQuery && matches(text, indent) {
			body.matches = append(body.matches, index)
		}
		return index >= scroll && index-scroll < height
	}

	hasEndScroll := height >= 0 && scroll <= int(^uint(0)>>1)-height
	endScroll := 0
	if hasEndScroll {
		endScroll = scroll + height
	}
	for index := range sections {
		section := &sections[index]
		body.headers = append(body.headers, body.total)
		marker := "▸ "
		if section.Expanded {
			marker = "▾ "
		}
		header := marker + section.Title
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
			content = jobViewNoneRecorded
		}
		isTranscript := section.Title == "Transcript"
		inReasoning := false
		for _, rawLine := range content {
			lineStyle := ""
			if isTranscript {
				if len(rawLine) > 0 && rawLine[0] == '[' {
					if style, ok := jobViewTranscriptHeaderStyle(rawLine); ok {
						lineStyle = style
						inReasoning = rawLine == "[assistant reasoning]"
					} else if inReasoning {
						lineStyle = ansiDim
					}
				} else if inReasoning {
					lineStyle = ansiDim
				}
			}
			// Fast path when no search is active and this raw line cannot overlap the visible window.
			if !hasQuery {
				if hasEndScroll && body.total >= endScroll {
					body.total += countJobViewWrappedLines(rawLine, wrapWidth, &scratch)
					continue
				}
				if body.total < scroll {
					cnt := countJobViewWrappedLines(rawLine, wrapWidth, &scratch)
					if body.total+cnt <= scroll {
						body.total += cnt
						continue
					}
				}
			}
			expanded := jobViewExpandTabs(rawLine)
			for wrappedLine, last := range jobViewWrappedLines(expanded, wrapWidth) {
				if recordLine(wrappedLine, true) {
					body.lines = append(body.lines, jobViewStyleLine(
						section.Title, expanded, wrappedLine, last, lineStyle, color,
					))
				}
			}
		}
	}
	if color && len(body.matches) > 0 {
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
		if isASCIIString(value) {
			for len(value) > width {
				cut := width
				for k := width - 1; k > 0; k-- {
					if value[k] == ' ' || value[k] == '\t' {
						cut = k
						break
					}
				}
				end := cut
				for end > 0 && (value[end-1] == ' ' || value[end-1] == '\t') {
					end--
				}
				if !yield(value[:end], false) {
					return
				}
				next := cut
				for next < len(value) && (value[next] == ' ' || value[next] == '\t') {
					next++
				}
				value = value[next:]
			}
			yield(value, true)
			return
		}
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
			end := cut
			for end > 0 && (value[end-1] == ' ' || value[end-1] == '\t') {
				end--
			}
			if !yield(value[:end], false) {
				return
			}
			next := cut
			for next < len(value) && (value[next] == ' ' || value[next] == '\t') {
				next++
			}
			value = value[next:]
		}
		yield(value, true)
	}
}
