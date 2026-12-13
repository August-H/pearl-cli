package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"unicode"

	"github.com/August-H/pearl-cli/internal/store"
	"golang.org/x/term"
)

const responseWheelScrollLines = 3

type responseEditor struct {
	job            store.Job
	answer         composerBuffer
	questionScroll int
	questionHeight int
	questionLines  int
	notice         string
	confirmDiscard bool
	externalEditor bool
}

func (editor *responseEditor) addText(text string) {
	editor.confirmDiscard = false
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	text = strings.Map(func(character rune) rune {
		if character == '\t' {
			return ' '
		}
		if unicode.IsControl(character) && character != '\n' {
			return -1
		}
		return character
	}, text)
	if !editor.answer.insert(text) {
		editor.notice = "Answer exceeds 1 MB; text was not added."
	} else {
		editor.notice = ""
	}
}

func (editor *responseEditor) applyAction(action string, width int) {
	switch action {
	case "scroll_up":
		editor.questionScroll = max(0, editor.questionScroll-responseWheelScrollLines)
	case "scroll_down":
		editor.questionScroll = min(max(0, editor.questionLines-editor.questionHeight), editor.questionScroll+responseWheelScrollLines)
	case "page_up":
		editor.questionScroll = max(0, editor.questionScroll-max(1, editor.questionHeight-1))
	case "page_down":
		editor.questionScroll = min(max(0, editor.questionLines-editor.questionHeight), editor.questionScroll+max(1, editor.questionHeight-1))
	default:
		if editor.confirmDiscard {
			editor.confirmDiscard = false
			editor.notice = ""
		}
		editor.answer.move(action, max(1, width-5))
	}
}

// Enter sends the answer (or continues a line after "\"); Shift+Enter, Ctrl+J,
// and Ctrl+Space insert a newline.
func (editor *responseEditor) handleKey(key rune) (submit, cancel bool) {
	if key != escapeKey && editor.confirmDiscard {
		editor.confirmDiscard = false
		editor.notice = ""
	}
	switch key {
	case 3, 4:
		return false, true
	case escapeKey:
		if strings.TrimSpace(editor.answer.text) == "" || editor.confirmDiscard {
			return false, true
		}
		editor.confirmDiscard = true
		editor.notice = "Press Esc again to discard draft"
		return false, false
	case '\r':
		if prefix, continued := composerContinueLine(editor.answer.text[:editor.answer.cursor]); continued {
			editor.answer.text = prefix + editor.answer.text[editor.answer.cursor:]
			editor.answer.cursor = len(prefix)
			editor.notice = ""
			return false, false
		}
		if strings.TrimSpace(editor.answer.text) == "" {
			editor.notice = "Answer cannot be empty."
			return false, false
		}
		return true, false
	case '\n', 0, composerNewlineKey:
		editor.addText("\n")
	case 21: // Ctrl+U
		editor.answer.set("")
		editor.notice = ""
	case 8, 127:
		editor.answer.backspace()
	case '\t':
		editor.addText("    ")
	default:
		if !unicode.IsControl(key) && key >= 0 {
			editor.addText(string(key))
		}
	}
	return false, false
}

func responseSectionLabel(job store.Job) string {
	if job.Status == "" || job.Status == store.JobWaitingInput {
		return "Question"
	}
	return "Context"
}

func renderResponseHeader(job store.Job, width int, color bool) string {
	title := "Respond to " + jobViewText(job.ID)
	if job.Status != "" {
		badge := "[" + job.Status + "]"
		badgeWidth := len([]rune(badge))
		if width >= badgeWidth+12 {
			title = dashboardTruncate(title, width-1-badgeWidth)
			return dashboardPaint(color, ansiBold, title) + " " + dashboardPaint(color, jobStatusColor(job.Status), badge)
		}
	}
	return dashboardPaint(color, ansiBold, dashboardTruncate(title, width))
}

func (editor *responseEditor) render(width, height int, color bool) string {
	width = max(6, width)
	inner := width - 4
	var question []string
	for _, line := range strings.Split(strings.ReplaceAll(responseQuestion(editor.job), "\r\n", "\n"), "\n") {
		question = append(question, jobViewWrapLine(jobViewText(line), inner)...)
	}
	// Leave room for the title, labels, borders, notice, and keyboard hints.
	available := max(2, height-9)
	editor.questionHeight = min(len(question), max(1, available/2))
	editor.questionLines = len(question)
	editor.questionScroll = min(max(0, editor.questionScroll), max(0, len(question)-editor.questionHeight))
	answerHeight := max(1, available-editor.questionHeight)
	sectionLabel := responseSectionLabel(editor.job)
	lines := []string{
		renderResponseHeader(editor.job, width, color),
		"",
		dashboardPaint(color, ansiDim, sectionLabel),
	}
	lines = append(lines, question[editor.questionScroll:editor.questionScroll+editor.questionHeight]...)
	position := ""
	if len(question) > editor.questionHeight {
		position = fmt.Sprintf("%s %d-%d of %d · PgUp/PgDn scroll", sectionLabel, editor.questionScroll+1, editor.questionScroll+editor.questionHeight, len(question))
		position = dashboardPaint(color, ansiDim, dashboardTruncate(position, width))
	}
	border := dashboardPaint(color, ansiDim, "│")
	lines = append(lines,
		position,
		dashboardPaint(color, ansiDim, "Answer"),
		dashboardPaint(color, ansiDim, "╭"+strings.Repeat("─", width-2)+"╮"),
	)
	rows := composerRowsAtCursor(editor.answer.text, editor.answer.cursor, inner-1, answerHeight)
	for index := 0; index < answerHeight; index++ {
		row := ""
		if index < len(rows) {
			row = rows[index]
		}
		lines = append(lines, border+" "+row+strings.Repeat(" ", max(0, inner-len([]rune(row))))+" "+border)
	}
	noticeLine := ""
	if editor.notice != "" {
		noticeColor := ansiRed
		if editor.confirmDiscard {
			noticeColor = ansiYellow
		}
		noticeLine = dashboardPaint(color, noticeColor, dashboardTruncate(editor.notice, width))
	}
	hint := "Enter send · " + composerNewlineHint() + " new line · Ctrl+U clear · Esc cancel"
	if editor.externalEditor {
		hint = "Enter send · " + composerNewlineHint() + " new line · Ctrl+U clear · Ctrl+G editor · Esc cancel"
	}
	lines = append(lines,
		dashboardPaint(color, ansiDim, "╰"+strings.Repeat("─", width-2)+"╯"),
		noticeLine,
		dashboardPaint(color, ansiDim, dashboardTruncate(hint, width)),
	)
	return dashboardFitHeight(strings.Join(lines, "\n"), height)
}

func runResponseEditor(input, output *os.File, job store.Job) (string, bool, error) {
	state, err := term.MakeRaw(int(input.Fd()))
	if err != nil {
		return "", false, fmt.Errorf("open answer editor: %w", err)
	}
	defer func() { _ = term.Restore(int(input.Fd()), state) }()
	fmt.Fprint(output, "\x1b[?1049h\x1b[?25l\x1b[?2004h", dashboardKeyboardEnable, jobsListMouseEnable)
	defer fmt.Fprint(output, dashboardKeyboardDisable, jobsListMouseDisable, "\x1b[?2004l\x1b[?25h\x1b[?1049l")

	color := os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
	editor := &responseEditor{job: job, externalEditor: true}

	var drawLock sync.Mutex
	var frameRenderer dashboardFrameRenderer
	editorOpen := false
	draw := func() {
		drawLock.Lock()
		defer drawLock.Unlock()
		if editorOpen {
			return
		}
		width, height := dashboardWidth(output), dashboardHeight(output)
		frame := editor.render(width, height, color)
		frameRenderer.writeTo(output, frame, width, height)
	}

	resize, stopResize := watchDashboardResize()
	doneResize := make(chan struct{})
	var resizeWG sync.WaitGroup
	resizeWG.Add(1)
	go func() {
		defer resizeWG.Done()
		for {
			select {
			case <-doneResize:
				return
			case _, ok := <-resize:
				if !ok {
					return
				}
				draw()
			}
		}
	}()
	defer func() {
		close(doneResize)
		stopResize()
		resizeWG.Wait()
	}()

	reader := bufio.NewReader(input)
	sequence := ""
	for {
		if sequence == "" {
			draw()
		}
		key, err := readTerminalKey(reader)
		if err != nil {
			if err == io.EOF {
				return "", false, nil
			}
			return "", false, err
		}
		if key == '\x1b' && sequence == "" {
			sequence = "\x1b"
			continue
		}
		if sequence != "" {
			sequence += string(key)
			if isComposerEscapePrefix(sequence) {
				continue
			}
			if sequence == "\x1b[200~" {
				text, err := readComposerPaste(reader)
				drawLock.Lock()
				if err != nil {
					editor.notice = err.Error()
				} else {
					editor.addText(text)
				}
				drawLock.Unlock()
				sequence = ""
				continue
			}
			if report, ok := composerKeyFromSequence(sequence); ok {
				key = report
			} else {
				action, complete := dashboardEscapeAction(sequence)
				if !complete {
					continue
				}
				drawLock.Lock()
				editor.applyAction(action, dashboardWidth(output))
				drawLock.Unlock()
				sequence = ""
				continue
			}
			sequence = ""
		}
		if key == 7 { // Ctrl+G: open external $EDITOR
			drawLock.Lock()
			original := editor.answer.text
			editorOpen = true
			fmt.Fprint(output, dashboardKeyboardDisable, jobsListMouseDisable, "\x1b[?2004l\x1b[?25h\x1b[?1049l")
			restoreErr := term.Restore(int(input.Fd()), state)
			drawLock.Unlock()

			edited, editErr := original, restoreErr
			if restoreErr == nil {
				edited, editErr = editDashboardDraft(context.Background(), original, input, output)
			}

			drawLock.Lock()
			newState, rawErr := term.MakeRaw(int(input.Fd()))
			if rawErr == nil {
				state = newState
			}
			fmt.Fprint(output, "\x1b[?1049h\x1b[?25l\x1b[?2004h", dashboardKeyboardEnable, jobsListMouseEnable)
			frameRenderer = dashboardFrameRenderer{}
			editorOpen = false
			editor.confirmDiscard = false
			if editErr != nil {
				editor.notice = dashboardText(editErr.Error())
			} else {
				edited = strings.ReplaceAll(strings.ReplaceAll(edited, "\r\n", "\n"), "\r", "\n")
				if len(edited) > dashboardDraftLimit {
					editor.notice = "Answer exceeds 1 MB; draft was kept."
				} else {
					editor.answer.set(edited)
					editor.notice = ""
				}
			}
			drawLock.Unlock()
			if rawErr != nil {
				return "", false, rawErr
			}
			continue
		}
		drawLock.Lock()
		submit, cancel := editor.handleKey(key)
		answer := editor.answer.text
		drawLock.Unlock()
		if submit || cancel {
			return answer, submit, nil
		}
	}
}
