package cli

import (
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/August-H/pearl-cli/internal/store"
)

type vtAttr struct {
	bold    bool
	dim     bool
	reverse bool
	fg      uint8
}

type vtCell struct {
	ch   rune
	attr vtAttr
}

// vtScreen is a minimal VT100/ANSI screen emulator used to verify visual
// equivalence between diffed ANSI streams and full-frame redraws.
type vtScreen struct {
	width, height int
	row, col      int // 0-based cursor position
	top, bot      int // 0-based inclusive DECSTBM scroll region
	attr          vtAttr
	cells         [][]vtCell
}

func newVTScreen(width, height int) *vtScreen {
	s := &vtScreen{
		width:  width,
		height: height,
		top:    0,
		bot:    height - 1,
		cells:  make([][]vtCell, height),
	}
	for r := range s.cells {
		s.cells[r] = make([]vtCell, width)
		s.clearRow(r, 0, width)
	}
	return s
}

func (s *vtScreen) clearRow(row, fromCol, toCol int) {
	if row < 0 || row >= s.height {
		return
	}
	fromCol = max(0, fromCol)
	toCol = min(s.width, toCol)
	for c := fromCol; c < toCol; c++ {
		s.cells[row][c] = vtCell{ch: ' '}
	}
}

func (s *vtScreen) scrollUp() {
	for r := s.top; r < s.bot; r++ {
		copy(s.cells[r], s.cells[r+1])
	}
	s.clearRow(s.bot, 0, s.width)
}

func (s *vtScreen) scrollDown() {
	for r := s.bot; r > s.top; r-- {
		copy(s.cells[r], s.cells[r-1])
	}
	s.clearRow(s.top, 0, s.width)
}

func (s *vtScreen) write(stream string) {
	for i := 0; i < len(stream); {
		b := stream[i]
		if b == '\x1b' && i+1 < len(stream) {
			next := stream[i+1]
			if next == 'M' { // RI (Reverse Index)
				if s.row == s.top {
					s.scrollDown()
				} else if s.row > 0 {
					s.row--
				}
				i += 2
				continue
			}
			if next == '[' {
				end, params, final, ok := parseCSI(stream, i)
				if ok {
					s.applyCSI(params, final)
					i = end
					continue
				}
			}
		}
		switch b {
		case '\r':
			s.col = 0
			i++
		case '\n':
			if s.row == s.bot {
				s.scrollUp()
			} else if s.row+1 < s.height {
				s.row++
			}
			i++
		default:
			r, size := utf8.DecodeRuneInString(stream[i:])
			if s.row >= 0 && s.row < s.height && s.col >= 0 && s.col < s.width {
				s.cells[s.row][s.col] = vtCell{ch: r, attr: s.attr}
			}
			if s.col < s.width {
				s.col++
			}
			i += size
		}
	}
}

func (s *vtScreen) applyCSI(params string, final byte) {
	nums := parseCSIInts(params)
	get := func(idx, def int) int {
		if idx < len(nums) && nums[idx] > 0 {
			return nums[idx]
		}
		return def
	}
	switch final {
	case 'H', 'f': // CUP
		s.row = min(max(0, get(0, 1)-1), s.height-1)
		s.col = min(max(0, get(1, 1)-1), s.width-1)
	case 'C': // CUF
		s.col = min(s.width-1, s.col+get(0, 1))
	case 'K': // EL
		mode := 0
		if len(nums) > 0 {
			mode = nums[0]
		}
		switch mode {
		case 0:
			// Mimic VT100 delayed wrap: if cursor sits at right margin (col == width),
			// terminal cursor is actually on the last cell (width-1).
			col := min(s.col, s.width-1)
			s.clearRow(s.row, col, s.width)
		case 2:
			s.clearRow(s.row, 0, s.width)
		}
	case 'J': // ED
		mode := 0
		if len(nums) > 0 {
			mode = nums[0]
		}
		switch mode {
		case 0:
			col := min(s.col, s.width-1)
			s.clearRow(s.row, col, s.width)
			for r := s.row + 1; r < s.height; r++ {
				s.clearRow(r, 0, s.width)
			}
		case 2:
			for r := 0; r < s.height; r++ {
				s.clearRow(r, 0, s.width)
			}
		}
	case 'r': // DECSTBM
		if params == "" {
			s.top, s.bot = 0, s.height-1
		} else {
			top := min(max(0, get(0, 1)-1), s.height-1)
			bot := min(max(0, get(1, s.height)-1), s.height-1)
			if top < bot {
				s.top, s.bot = top, bot
			}
		}
		s.row, s.col = 0, 0
	case 'm': // SGR
		if params == "" {
			s.attr = vtAttr{}
			return
		}
		for _, code := range nums {
			switch {
			case code == 0:
				s.attr = vtAttr{}
			case code == 1:
				s.attr.bold = true
			case code == 2:
				s.attr.dim = true
			case code == 7:
				s.attr.reverse = true
			case code == 22:
				s.attr.bold = false
				s.attr.dim = false
			case code == 27:
				s.attr.reverse = false
			case (code >= 30 && code <= 37) || (code >= 90 && code <= 97):
				s.attr.fg = uint8(code)
			case code == 39:
				s.attr.fg = 0
			}
		}
	}
}

func parseCSIInts(params string) []int {
	if params == "" {
		return nil
	}
	parts := strings.Split(params, ";")
	out := make([]int, len(parts))
	for i, part := range parts {
		if part == "" {
			continue
		}
		v, _ := strconv.Atoi(part)
		out[i] = v
	}
	return out
}

func assertVTScreensEqual(t *testing.T, step string, got, want *vtScreen) {
	t.Helper()
	if got.width != want.width || got.height != want.height {
		t.Fatalf("%s: screen size %dx%d != %dx%d", step, got.width, got.height, want.width, want.height)
	}
	for r := 0; r < got.height; r++ {
		for c := 0; c < got.width; c++ {
			gc, wc := got.cells[r][c], want.cells[r][c]
			if gc.ch != wc.ch {
				t.Fatalf("%s: row %d col %d rune = %q, want %q\ngot  row: %q\nwant row: %q",
					step, r+1, c+1, gc.ch, wc.ch, vtRowString(got, r), vtRowString(want, r))
			}
			// For space characters without reverse video, foreground/bold/dim are visually identical.
			if gc.ch == ' ' && !gc.attr.reverse && !wc.attr.reverse {
				continue
			}
			if gc.attr != wc.attr {
				t.Fatalf("%s: row %d col %d rune %q attr = %+v, want %+v",
					step, r+1, c+1, gc.ch, gc.attr, wc.attr)
			}
		}
	}
}

func vtRowString(s *vtScreen, row int) string {
	var b strings.Builder
	for _, cell := range s.cells[row] {
		b.WriteRune(cell.ch)
	}
	return strings.TrimRight(b.String(), " ")
}

func TestDashboardFrameRendererVisualEquivalence(t *testing.T) {
	const (
		width  = 120
		height = 40
	)
	baseTime := time.Date(2026, time.December, 13, 12, 0, 0, 0, time.UTC)
	jobs := benchDashboardJobs(120, baseTime)
	transcriptJob, transcriptSections := benchTranscriptSections(500)

	checkSequence := func(t *testing.T, w, h int, frames []string) {
		t.Helper()
		var renderer dashboardFrameRenderer
		gotVT := newVTScreen(w, h)
		for i, frame := range frames {
			diff := renderer.render(frame, w, h)
			gotVT.write(diff)
			wantVT := newVTScreen(w, h)
			wantVT.write("\x1b[H" + listTerminalFrame(frame))
			assertVTScreensEqual(t, "frame "+strconv.Itoa(i), gotVT, wantVT)
		}
	}

	t.Run("DashboardInboxCursorAndRefresh", func(t *testing.T) {
		view := dashboardCommandView{
			harness:  store.HarnessCodex,
			provider: "chatgpt",
			model:    "claude-sonnet-4-6",
		}
		inbox := newDashboardInbox(jobs, "")
		var nav dashboardJobsView
		var scroll dashboardBodyScroll
		var frames []string
		for step := 0; step < 50; step++ {
			if step > 0 {
				action := "next"
				if step >= 28 {
					action = "previous"
				}
				dashboardApplyJobsViewActionAt(&nav, action, len(inbox.jobs), baseTime)
				inbox.selected = nav.selected
			}
			now := baseTime.Add(time.Duration(step) * time.Second)
			body, composer := inbox.parts(jobs, now, width, height, true, nil, "", "", 0, view)
			nav.bodyHeight = max(2, inbox.visibleRows)
			frames = append(frames, scroll.fit(body, composer, width, height, true))
		}
		checkSequence(t, width, height, frames)
	})

	t.Run("JobsListCursorScroll", func(t *testing.T) {
		state := newJobsListState(jobs, jobsListMode{title: "Pearl", allowActions: true})
		var frames []string
		frames = append(frames, state.screen(width, height, true).Frame)
		for step := 0; step < 60; step++ {
			action := "next"
			if step >= 40 {
				action = "previous"
			}
			state.handle(0, action, baseTime)
			frames = append(frames, state.screen(width, height, true).Frame)
		}
		checkSequence(t, width, height, frames)
	})

	t.Run("TranscriptScrollAndSearchHighlights", func(t *testing.T) {
		state := newJobViewState(transcriptJob, transcriptSections, "Esc back")
		state.keepSelected = false
		var frames []string
		frames = append(frames, state.screen(width, height, true).Frame)
		for range 15 {
			state.handle('j', "")
			frames = append(frames, state.screen(width, height, true).Frame)
		}
		for range 10 {
			state.handle('k', "")
			frames = append(frames, state.screen(width, height, true).Frame)
		}
		// Enable search with reverse video highlights (\x1b[7m...\x1b[27m).
		state.query = "error"
		state.recomputeMatches(width)
		state.jumpToFirstMatchFromScroll()
		frames = append(frames, state.screen(width, height, true).Frame)
		for range 10 {
			state.handle('n', "")
			frames = append(frames, state.screen(width, height, true).Frame)
		}
		state.handle('N', "")
		frames = append(frames, state.screen(width, height, true).Frame)
		checkSequence(t, width, height, frames)
	})

	t.Run("EdgeCases", func(t *testing.T) {
		frames := []string{
			"row1 with    lots    of    spaces       end\n" +
				ansiBold + ansiCyan + "› " + ansiReset + ansiBold + ansiCyan + "selected" + ansiReset + "   trailing   \n" +
				"prefix-unchanged-1234567890 value=100\n" +
				"reverse " + jobViewHighlightOn + "   " + jobViewHighlightOff + " spaces\n" +
				"unicode café こんにちは 🚀 end",
			"row1 with    lots    of    spaces       end\n" +
				"  selected   trailing   \n" +
				"prefix-unchanged-1234567890 value=9\n" +
				"reverse " + jobViewHighlightOn + " X " + jobViewHighlightOff + " spaces\n" +
				"unicode café こんにちは 🎉 end",
			"short\nonly two rows",
			"short\nnow\nback\nto\nfive\nrows",
		}
		checkSequence(t, 60, 10, frames)
	})
}
