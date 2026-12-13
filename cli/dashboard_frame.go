package cli

import (
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Redraw only changed rows so refreshes leave selected text alone elsewhere.
type dashboardFrameRenderer struct {
	lines  []string
	next   []string
	buf    []byte
	width  int
	height int
}

// sgrState tracks standard SGR attributes emitted by Pearl's TUI.
// When other is false, only bold/dim/fg are active and spaces are visually
// indistinguishable from default-attribute spaces.
type sgrState struct {
	bold  bool
	dim   bool
	fg    uint8 // 0 = default, 30-37 or 90-97
	other bool  // reverse, underline, background, 256/truecolor, etc.
}

func (s sgrState) isDefault() bool {
	return !s.bold && !s.dim && s.fg == 0 && !s.other
}

func (s *sgrState) applyParams(params string) {
	if params == "" {
		*s = sgrState{}
		return
	}
	for {
		semi := strings.IndexByte(params, ';')
		part := params
		if semi >= 0 {
			part = params[:semi]
		}
		code := 0
		valid := true
		for i := 0; i < len(part); i++ {
			c := part[i]
			if c < '0' || c > '9' {
				valid = false
				break
			}
			code = code*10 + int(c-'0')
		}
		if !valid {
			s.other = true
		} else {
			switch {
			case code == 0:
				*s = sgrState{}
			case code == 1:
				s.bold = true
			case code == 2:
				s.dim = true
			case code == 22:
				s.bold = false
				s.dim = false
			case (code >= 30 && code <= 37) || (code >= 90 && code <= 97):
				s.fg = uint8(code)
			case code == 39:
				s.fg = 0
			case code == 38 || code == 48:
				// Extended color consumes subsequent parameters.
				s.other = true
				return
			default:
				s.other = true
			}
		}
		if semi < 0 {
			break
		}
		params = params[semi+1:]
	}
}

func appendSGRTransition(dst []byte, from, to sgrState) []byte {
	if from == to {
		return dst
	}
	if to.isDefault() {
		return append(dst, "\x1b[m"...)
	}
	// If we need to turn off bold or dim or fg, reset first in one sequence.
	needReset := (from.bold && !to.bold) || (from.dim && !to.dim) || (from.fg != 0 && to.fg == 0)
	dst = append(dst, "\x1b["...)
	first := true
	if needReset {
		dst = append(dst, '0')
		first = false
		from = sgrState{}
	}
	if to.bold && !from.bold {
		if !first {
			dst = append(dst, ';')
		}
		dst = append(dst, '1')
		first = false
	}
	if to.dim && !from.dim {
		if !first {
			dst = append(dst, ';')
		}
		dst = append(dst, '2')
		first = false
	}
	if to.fg != 0 && to.fg != from.fg {
		if !first {
			dst = append(dst, ';')
		}
		dst = strconv.AppendInt(dst, int64(to.fg), 10)
	}
	return append(dst, 'm')
}

// parseCSI returns the end index (exclusive) of a CSI escape sequence starting
// at line[pos] == '\x1b', the parameter bytes, and the final byte.
func parseCSI(line string, pos int) (end int, params string, final byte, ok bool) {
	if pos+2 >= len(line) || line[pos] != '\x1b' || line[pos+1] != '[' {
		return 0, "", 0, false
	}
	i := pos + 2
	for i < len(line) {
		c := line[i]
		if c >= 0x40 && c <= 0x7e {
			return i + 1, line[pos+2 : i], c, true
		}
		if c < 0x20 || c > 0x3f {
			return 0, "", 0, false
		}
		i++
	}
	return 0, "", 0, false
}

// isKnownSingleCell reports whether r is guaranteed to occupy exactly 1 terminal
// column across VT100/xterm/macOS/Windows terminals.
func isKnownSingleCell(r rune) bool {
	if r >= 0x20 && r <= 0x7e {
		return true
	}
	switch r {
	case '›', '●', '○', '─', '│', '╭', '╮', '╰', '╯', '├', '┤',
		'·', '▸', '▾', '◇', '↑', '↓', '→', '…', '█', '•':
		return true
	}
	return false
}

// appendCompactedLine writes line to dst with redundant SGR sequences merged,
// and when cleared is true (the row was already erased), trims trailing
// visually invisible spaces and replaces long runs of visually invisible spaces
// with VT100 CUF (\x1b[<n>C). Always leaves the terminal SGR in default state.
func appendCompactedLine(dst []byte, line string, cleared bool) []byte {
	// Fast path: plain ASCII without escapes.
	if !strings.ContainsRune(line, '\x1b') {
		if cleared {
			line = strings.TrimRight(line, " ")
		}
		if !cleared || len(line) < 6 {
			return append(dst, line...)
		}
		return appendWithCUF(dst, line)
	}

	var cur sgrState     // SGR currently active in emitted output
	var desired sgrState // SGR requested by input line
	pendingSpaces := 0

	flushSpaces := func() {
		if pendingSpaces == 0 {
			return
		}
		if cleared && pendingSpaces >= 6 {
			dst = append(dst, "\x1b["...)
			dst = strconv.AppendInt(dst, int64(pendingSpaces), 10)
			dst = append(dst, 'C')
		} else {
			dst = appendSpacesBytes(dst, pendingSpaces)
		}
		pendingSpaces = 0
	}

	for i := 0; i < len(line); {
		if line[i] == '\x1b' {
			end, params, final, ok := parseCSI(line, i)
			if ok && final == 'm' {
				prevOther := desired.other
				next := desired
				next.applyParams(params)
				if next.other {
					// Non-standard SGR (e.g. reverse video \x1b[7m): flush any
					// pending spaces first, sync standard state, and pass through verbatim.
					flushSpaces()
					if !cur.other && cur != desired {
						dst = appendSGRTransition(dst, cur, desired)
						cur = desired
					}
					dst = append(dst, line[i:end]...)
					desired = next
					cur = next
				} else if prevOther {
					// Leaving non-standard SGR (e.g. \x1b[27m or \x1b[0m).
					flushSpaces()
					dst = append(dst, line[i:end]...)
					desired = next
					cur = next
				} else {
					desired = next
				}
				i = end
				continue
			}
			// Non-SGR escape: pass through safely.
			flushSpaces()
			if cur != desired && !cur.other {
				dst = appendSGRTransition(dst, cur, desired)
				cur = desired
			}
			if ok {
				dst = append(dst, line[i:end]...)
				i = end
			} else {
				dst = append(dst, line[i])
				i++
			}
			continue
		}

		// Accumulate spaces that have no background/reverse/underline attribute.
		if line[i] == ' ' && !desired.other && !cur.other {
			start := i
			for i < len(line) && line[i] == ' ' {
				i++
			}
			pendingSpaces += i - start
			continue
		}

		// Visible non-space byte or styled space under other SGR.
		flushSpaces()
		if !cur.other && cur != desired {
			dst = appendSGRTransition(dst, cur, desired)
			cur = desired
		}
		// Copy a contiguous run of ordinary bytes (stopping at ESC or space when !desired.other).
		start := i
		if !desired.other && !cur.other {
			for i < len(line) && line[i] != '\x1b' && line[i] != ' ' {
				i++
			}
		} else {
			for i < len(line) && line[i] != '\x1b' {
				i++
			}
		}
		dst = append(dst, line[start:i]...)
	}

	if !cleared {
		flushSpaces()
	}
	if !cur.isDefault() {
		dst = append(dst, "\x1b[m"...)
	}
	return dst
}

func appendWithCUF(dst []byte, s string) []byte {
	for i := 0; i < len(s); {
		if s[i] == ' ' {
			start := i
			for i < len(s) && s[i] == ' ' {
				i++
			}
			n := i - start
			if n >= 6 {
				dst = append(dst, "\x1b["...)
				dst = strconv.AppendInt(dst, int64(n), 10)
				dst = append(dst, 'C')
			} else {
				dst = appendSpacesBytes(dst, n)
			}
			continue
		}
		start := i
		for i < len(s) && s[i] != ' ' {
			i++
		}
		dst = append(dst, s[start:i]...)
	}
	return dst
}

func appendCUP(dst []byte, row, col int) []byte {
	if row == 1 && col == 1 {
		return append(dst, "\x1b[H"...)
	}
	dst = append(dst, "\x1b["...)
	dst = strconv.AppendInt(dst, int64(row), 10)
	dst = append(dst, ';')
	dst = strconv.AppendInt(dst, int64(col), 10)
	return append(dst, 'H')
}

// nextCell decodes the next display cell from s[pos:], consuming any leading
// SGR escapes and updating state. Returns ok=false if an unsupported escape or
// non-single-cell rune is encountered.
func nextCell(s string, pos int, state sgrState) (r rune, nextPos int, nextState sgrState, ok bool) {
	nextState = state
	for pos < len(s) {
		if s[pos] == '\x1b' {
			end, params, final, valid := parseCSI(s, pos)
			if !valid || final != 'm' {
				return 0, pos, state, false
			}
			nextState.applyParams(params)
			if nextState.other {
				return 0, pos, state, false
			}
			pos = end
			continue
		}
		if s[pos] < utf8.RuneSelf {
			c := rune(s[pos])
			if c < 0x20 || c == 0x7f {
				return 0, pos, state, false
			}
			return c, pos + 1, nextState, true
		}
		r, size := utf8.DecodeRuneInString(s[pos:])
		if !isKnownSingleCell(r) {
			return 0, pos, state, false
		}
		return r, pos + size, nextState, true
	}
	return 0, pos, nextState, true
}

func cellsVisuallyEqual(r1 rune, s1 sgrState, r2 rune, s2 sgrState) bool {
	if r1 != r2 {
		return false
	}
	if r1 == ' ' && !s1.other && !s2.other {
		return true
	}
	return s1 == s2
}

// appendRowDiff writes the shortest safe ANSI update transforming oldLine into
// newLine on 1-based terminal row.
func appendRowDiff(dst []byte, row int, oldLine, newLine string, width int) []byte {
	if newLine == "" {
		dst = appendCUP(dst, row, 1)
		return append(dst, "\x1b[2K"...)
	}
	if oldLine == "" {
		dst = appendCUP(dst, row, 1)
		return appendCompactedLine(dst, newLine, true)
	}

	// Scan both lines cell-by-cell to find first and last differing columns.
	// This is O(min(width)) and zero-allocation.
	oldPos, newPos := 0, 0
	var oldSGR, newSGR sgrState
	col := 0
	firstDiffCol := -1
	lastDiffCol := -1
	firstNewPos := 0
	var firstNewSGR sgrState
	lastNewEndPos := 0
	oldCols := 0
	newCols := 0
	safe := true

	for oldPos < len(oldLine) || newPos < len(newLine) {
		var rOld, rNew rune
		var nextOldPos, nextNewPos int
		var nextOldSGR, nextNewSGR sgrState
		var ok bool

		hasOld := false
		if oldPos < len(oldLine) {
			rOld, nextOldPos, nextOldSGR, ok = nextCell(oldLine, oldPos, oldSGR)
			if !ok {
				safe = false
				break
			}
			if rOld != 0 {
				hasOld = true
				oldCols = col + 1
			}
			oldPos = nextOldPos
			oldSGR = nextOldSGR
		}

		hasNew := false
		startNewPos := newPos
		startNewSGR := newSGR
		if newPos < len(newLine) {
			rNew, nextNewPos, nextNewSGR, ok = nextCell(newLine, newPos, newSGR)
			if !ok {
				safe = false
				break
			}
			if rNew != 0 {
				hasNew = true
				newCols = col + 1
			}
			newPos = nextNewPos
			newSGR = nextNewSGR
		}

		if !hasOld && !hasNew {
			break
		}

		// Treat missing cells past end-of-line as default-attribute spaces.
		effOldR, effOldSGR := rOld, oldSGR
		if !hasOld {
			effOldR, effOldSGR = ' ', sgrState{}
		}
		effNewR, effNewSGR := rNew, newSGR
		if !hasNew {
			effNewR, effNewSGR = ' ', sgrState{}
		}

		if !cellsVisuallyEqual(effOldR, effOldSGR, effNewR, effNewSGR) {
			if firstDiffCol < 0 {
				firstDiffCol = col
				firstNewPos = startNewPos
				firstNewSGR = startNewSGR
			}
			lastDiffCol = col
			if hasNew {
				lastNewEndPos = newPos
			} else {
				lastNewEndPos = len(newLine)
			}
		}
		col++
	}

	if safe && firstDiffCol < 0 {
		// Lines are visually identical even if raw ANSI differed!
		return dst
	}

	// Only emit partial-row update when it skips enough prefix or suffix columns
	// to clearly save bytes (and preserve exact full-row behavior on short lines).
	skippedSuffix := max(0, max(oldCols, newCols)-1-lastDiffCol)
	if safe && (firstDiffCol >= 8 || skippedSuffix >= 8) {
		// Build partial update into a stack/scratch slice and compare length against full redraw.
		startLen := len(dst)
		dst = appendCUP(dst, row, firstDiffCol+1)

		// Emit cells from firstDiffCol through min(lastDiffCol, newCols-1).
		curSGR := sgrState{}
		desiredSGR := firstNewSGR
		pos := firstNewPos
		endPos := lastNewEndPos
		if endPos > len(newLine) {
			endPos = len(newLine)
		}
		// If lastDiffCol extends past newCols-1, we also need to erase trailing old cells.
		needClearTail := lastDiffCol >= newCols && newCols < oldCols && newCols < width
		for pos < endPos {
			if newLine[pos] == '\x1b' {
				end, params, final, ok := parseCSI(newLine, pos)
				if ok && final == 'm' {
					desiredSGR.applyParams(params)
					pos = end
					continue
				}
			}
			if newLine[pos] == ' ' && !curSGR.other && !desiredSGR.other {
				start := pos
				for pos < endPos && newLine[pos] == ' ' {
					pos++
				}
				dst = append(dst, newLine[start:pos]...)
				continue
			}
			if curSGR != desiredSGR {
				dst = appendSGRTransition(dst, curSGR, desiredSGR)
				curSGR = desiredSGR
			}
			start := pos
			if !desiredSGR.other && !curSGR.other {
				for pos < endPos && newLine[pos] != '\x1b' && newLine[pos] != ' ' {
					pos++
				}
			} else {
				for pos < endPos && newLine[pos] != '\x1b' {
					pos++
				}
			}
			dst = append(dst, newLine[start:pos]...)
		}
		// If lastDiffCol is past newCols-1 but we can't use \x1b[K (e.g. newCols == width),
		// or if overwriting with a few spaces is cheaper than \x1b[K, handle cleanly.
		if lastDiffCol >= newCols {
			if !curSGR.isDefault() {
				dst = append(dst, "\x1b[m"...)
				curSGR = sgrState{}
			}
			if needClearTail {
				dst = append(dst, "\x1b[K"...)
			} else if extra := lastDiffCol + 1 - newCols; extra > 0 {
				dst = appendSpacesBytes(dst, extra)
			}
		}
		if !curSGR.isDefault() {
			dst = append(dst, "\x1b[m"...)
		}
		partialLen := len(dst) - startLen

		// Only keep partial update if it is actually smaller than a full cleared rewrite.
		// Estimate full rewrite cost conservatively; if partial is very small, accept immediately.
		if partialLen <= len(newLine)+8 {
			return dst
		}
		dst = dst[:startLen]
	}

	dst = appendCUP(dst, row, 1)
	dst = append(dst, "\x1b[2K"...)
	return appendCompactedLine(dst, newLine, true)
}

func splitFrameLines(frame string, dst []string) []string {
	frame = strings.TrimSuffix(frame, "\n")
	dst = dst[:0]
	for {
		nl := strings.IndexByte(frame, '\n')
		if nl < 0 {
			return append(dst, frame)
		}
		dst = append(dst, frame[:nl])
		frame = frame[nl+1:]
	}
}

type scrollPlan struct {
	delta int // >0: content scrolls up (viewer scrolled down); <0: content scrolls down
	top   int // 0-based inclusive
	bot   int // 0-based inclusive
	saved int
}

// findBestScrollRegion looks for a contiguous vertical shift of rows between
// prev and curr that saves terminal bytes using VT100 DECSTBM scroll margins.
func findBestScrollRegion(prev, curr []string, firstDiff, lastDiff, height int) (scrollPlan, bool) {
	if height < 4 || len(prev) > height || len(curr) > height {
		return scrollPlan{}, false
	}
	var best scrollPlan
	for _, delta := range [6]int{1, -1, 2, -2, 3, -3} {
		if delta > 0 {
			// Content moved up by delta: curr[i] == prev[i+delta].
			limit := min(lastDiff, min(len(curr)-1, len(prev)-1-delta))
			if limit < firstDiff {
				continue
			}
			runStart := -1
			runNonEmpty := 0
			runSaved := 0
			evalRun := func(rStart, rEnd, nonEmpty, saved int) {
				if rEnd-rStart+1 < 4 || nonEmpty < 3 {
					return
				}
				top := rStart
				bot := rEnd + delta
				if bot >= height || bot <= top {
					return
				}
				// Cost of DECSTBM + cursor move + delta*LF + reset margins (~24 bytes),
				// plus any rows in [bot-delta+1..bot] that happened to already match prev.
				cost := 24 + delta
				for i := bot - delta + 1; i <= bot; i++ {
					if i < len(curr) && i < len(prev) && curr[i] == prev[i] && curr[i] != "" {
						cost += len(curr[i]) + 10
					}
				}
				net := saved - cost
				if net > best.saved {
					best = scrollPlan{delta: delta, top: top, bot: bot, saved: net}
				}
			}
			for i := firstDiff; i <= limit; i++ {
				if curr[i] == prev[i+delta] {
					if runStart < 0 {
						runStart = i
						runNonEmpty = 0
						runSaved = 0
					}
					if curr[i] != "" {
						runNonEmpty++
					}
					if curr[i] != prev[i] {
						runSaved += len(curr[i]) + 10
					}
				} else if runStart >= 0 {
					evalRun(runStart, i-1, runNonEmpty, runSaved)
					runStart = -1
				}
			}
			if runStart >= 0 {
				evalRun(runStart, limit, runNonEmpty, runSaved)
			}
		} else {
			// Content moved down by k = -delta: curr[i] == prev[i-k].
			k := -delta
			startIdx := firstDiff + k
			limit := min(lastDiff, min(len(curr)-1, len(prev)-1))
			if limit < startIdx {
				continue
			}
			runStart := -1
			runNonEmpty := 0
			runSaved := 0
			evalRun := func(rStart, rEnd, nonEmpty, saved int) {
				if rEnd-rStart+1 < 4 || nonEmpty < 3 {
					return
				}
				top := rStart - k
				bot := rEnd
				if top < 0 || bot >= height || bot <= top {
					return
				}
				cost := 24 + 2*k
				for i := top; i < top+k; i++ {
					if i < len(curr) && i < len(prev) && curr[i] == prev[i] && curr[i] != "" {
						cost += len(curr[i]) + 10
					}
				}
				net := saved - cost
				if net > best.saved {
					best = scrollPlan{delta: delta, top: top, bot: bot, saved: net}
				}
			}
			for i := startIdx; i <= limit; i++ {
				if curr[i] == prev[i-k] {
					if runStart < 0 {
						runStart = i
						runNonEmpty = 0
						runSaved = 0
					}
					if curr[i] != "" {
						runNonEmpty++
					}
					if curr[i] != prev[i] {
						runSaved += len(curr[i]) + 10
					}
				} else if runStart >= 0 {
					evalRun(runStart, i-1, runNonEmpty, runSaved)
					runStart = -1
				}
			}
			if runStart >= 0 {
				evalRun(runStart, limit, runNonEmpty, runSaved)
			}
		}
	}
	return best, best.saved >= 64
}

func (renderer *dashboardFrameRenderer) renderBytes(frame string, width, height int) []byte {
	if cap(renderer.next) < height {
		renderer.next = make([]string, 0, max(height, 16))
	}
	curr := splitFrameLines(frame, renderer.next)
	buf := renderer.buf[:0]

	if renderer.lines == nil || renderer.width != width || renderer.height != height {
		need := len(frame) + len(curr)*6 + 8
		if cap(buf) < need {
			buf = make([]byte, 0, need)
		}
		buf = append(buf, "\x1b[H"...)
		last := len(curr) - 1
		for index, line := range curr {
			if index == last {
				buf = append(buf, "\x1b[J"...)
				buf = appendCompactedLine(buf, line, true)
				break
			}
			buf = append(buf, "\x1b[2K"...)
			buf = appendCompactedLine(buf, line, true)
			buf = append(buf, "\r\n"...)
		}
	} else {
		prev := renderer.lines
		diffCount := 0
		firstDiff, lastDiff := -1, -1
		for index, line := range curr {
			if index >= len(prev) || line != prev[index] {
				if firstDiff < 0 {
					firstDiff = index
				}
				lastDiff = index
				diffCount++
			}
		}
		if diffCount >= 4 {
			if plan, ok := findBestScrollRegion(prev, curr, firstDiff, lastDiff, height); ok {
				// Emit VT100 DECSTBM scroll margins, scroll, and restore margins.
				buf = append(buf, "\x1b["...)
				buf = strconv.AppendInt(buf, int64(plan.top+1), 10)
				buf = append(buf, ';')
				buf = strconv.AppendInt(buf, int64(plan.bot+1), 10)
				buf = append(buf, 'r')
				if plan.delta > 0 {
					buf = appendCUP(buf, plan.bot+1, 1)
					for range plan.delta {
						buf = append(buf, '\n')
					}
					copy(prev[plan.top:plan.bot+1-plan.delta], prev[plan.top+plan.delta:plan.bot+1])
					for i := plan.bot + 1 - plan.delta; i <= plan.bot; i++ {
						prev[i] = ""
					}
				} else {
					k := -plan.delta
					buf = appendCUP(buf, plan.top+1, 1)
					for range k {
						buf = append(buf, "\x1bM"...)
					}
					copy(prev[plan.top+k:plan.bot+1], prev[plan.top:plan.bot+1-k])
					for i := plan.top; i < plan.top+k; i++ {
						prev[i] = ""
					}
				}
				buf = append(buf, "\x1b[r"...)
			}
		}
		for index, line := range curr {
			if index < len(prev) {
				if line == prev[index] {
					continue
				}
				buf = appendRowDiff(buf, index+1, prev[index], line, width)
			} else if line != "" {
				buf = appendCUP(buf, index+1, 1)
				buf = appendCompactedLine(buf, line, true)
			}
		}
		if len(curr) < len(prev) {
			buf = appendCUP(buf, len(curr)+1, 1)
			buf = append(buf, "\x1b[J"...)
		}
	}

	oldPrev := renderer.lines
	clear(oldPrev)
	renderer.lines = curr
	renderer.next = oldPrev[:0]
	renderer.buf = buf
	renderer.width = width
	renderer.height = height
	return buf
}

func (renderer *dashboardFrameRenderer) render(frame string, width, height int) string {
	buf := renderer.renderBytes(frame, width, height)
	if len(buf) == 0 {
		return ""
	}
	return string(buf)
}

func (renderer *dashboardFrameRenderer) writeTo(w io.Writer, frame string, width, height int) {
	if buf := renderer.renderBytes(frame, width, height); len(buf) > 0 {
		_, _ = w.Write(buf)
	}
}

// Shared zero-allocation TUI string formatting helpers.

const (
	tuiSpaces64 = "                                                                "
	tuiRules64  = "────────────────────────────────────────────────────────────────"
)

func appendSpacesBytes(dst []byte, n int) []byte {
	for n >= len(tuiSpaces64) {
		dst = append(dst, tuiSpaces64...)
		n -= len(tuiSpaces64)
	}
	if n > 0 {
		dst = append(dst, tuiSpaces64[:n]...)
	}
	return dst
}

func writeSpaces(b *strings.Builder, n int) {
	for n >= len(tuiSpaces64) {
		b.WriteString(tuiSpaces64)
		n -= len(tuiSpaces64)
	}
	if n > 0 {
		b.WriteString(tuiSpaces64[:n])
	}
}

func writeRule(b *strings.Builder, width int) {
	for width >= 64 {
		b.WriteString(tuiRules64)
		width -= 64
	}
	if width > 0 {
		b.WriteString(tuiRules64[:width*3])
	}
}

func writePainted(b *strings.Builder, color bool, code, value string) {
	if color {
		b.WriteString(code)
		b.WriteString(value)
		b.WriteString(ansiReset)
		return
	}
	b.WriteString(value)
}

func writeDashboardTruncated(b *strings.Builder, value string, width int) int {
	if width <= 0 || value == "" {
		return 0
	}
	if len(value) <= width {
		b.WriteString(value)
		// Fast ASCII check: if all bytes < 0x80, rune count == len(value).
		for i := 0; i < len(value); i++ {
			if value[i] >= utf8.RuneSelf {
				return utf8.RuneCountInString(value)
			}
		}
		return len(value)
	}
	cut, count := 0, 0
	for index := range value {
		if count == width-3 {
			cut = index
		}
		if count == width {
			if width <= 3 {
				b.WriteString(value[:index])
				return width
			}
			b.WriteString(value[:cut])
			b.WriteString("...")
			return width
		}
		count++
	}
	b.WriteString(value)
	return count
}

func writeJobsListCell(b *strings.Builder, value string, width int) {
	written := writeDashboardTruncated(b, value, width)
	if written < width {
		writeSpaces(b, width-written)
	}
}
