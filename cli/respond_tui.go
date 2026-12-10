package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"

	"github.com/August-H/pearl-cli/internal/store"
	"golang.org/x/term"
)

type responseEditor struct {
	job            store.Job
	answer         composerBuffer
	questionScroll int
	questionHeight int
	questionLines  int
	notice         string
}

func (editor *responseEditor) addText(text string) {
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
	case "page_up", "scroll_up":
		editor.questionScroll = max(0, editor.questionScroll-max(1, editor.questionHeight-1))
	case "page_down", "scroll_down":
		editor.questionScroll = min(max(0, editor.questionLines-editor.questionHeight), editor.questionScroll+max(1, editor.questionHeight-1))
	default:
		editor.answer.move(action, max(1, width-5))
	}
}

// Enter sends the answer; Ctrl+Space inserts a newline.
func (editor *responseEditor) handleKey(key rune) (submit, cancel bool) {
	switch key {
	case 3, 4, escapeKey:
		return false, true
	case '\r', '\n':
		if strings.TrimSpace(editor.answer.text) == "" {
			editor.notice = "Answer cannot be empty."
			return false, false
		}
		return true, false
	case 0, composerNewlineKey:
		editor.addText("\n")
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
	lines := []string{
		dashboardPaint(color, ansiBold, dashboardTruncate("Respond to "+jobViewText(editor.job.ID), width)),
		"",
		"Question",
	}
	lines = append(lines, question[editor.questionScroll:editor.questionScroll+editor.questionHeight]...)
	position := ""
	if len(question) > editor.questionHeight {
		position = fmt.Sprintf("Question %d-%d of %d · PgUp/PgDn scroll", editor.questionScroll+1, editor.questionScroll+editor.questionHeight, len(question))
	}
	lines = append(lines, dashboardTruncate(position, width), "Answer", "╭"+strings.Repeat("─", width-2)+"╮")
	rows := composerRowsAtCursor(editor.answer.text, editor.answer.cursor, inner-1, answerHeight)
	for index := 0; index < answerHeight; index++ {
		row := ""
		if index < len(rows) {
			row = rows[index]
		}
		lines = append(lines, "│ "+row+strings.Repeat(" ", max(0, inner-len([]rune(row))))+" │")
	}
	lines = append(lines,
		"╰"+strings.Repeat("─", width-2)+"╯",
		dashboardTruncate(editor.notice, width),
		dashboardTruncate("Enter send · Ctrl+Space new line · Esc cancel", width),
	)
	return dashboardFitHeight(strings.Join(lines, "\n"), height)
}

func runResponseEditor(input, output *os.File, job store.Job) (string, bool, error) {
	state, err := term.MakeRaw(int(input.Fd()))
	if err != nil {
		return "", false, fmt.Errorf("open answer editor: %w", err)
	}
	defer term.Restore(int(input.Fd()), state)
	fmt.Fprint(output, "\x1b[?1049h\x1b[?25l\x1b[?2004h", dashboardKeyboardEnable)
	defer fmt.Fprint(output, dashboardKeyboardDisable, "\x1b[?2004l\x1b[?25h\x1b[?1049l")
	editor := &responseEditor{job: job}
	reader := bufio.NewReader(input)
	sequence := ""
	for {
		if sequence == "" {
			frame := editor.render(dashboardWidth(output), dashboardHeight(output), os.Getenv("NO_COLOR") == "")
			fmt.Fprint(output, "\x1b[H\x1b[2J", dashboardTerminalFrame(frame))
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
				if err != nil {
					editor.notice = err.Error()
				} else {
					editor.addText(text)
				}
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
				editor.applyAction(action, dashboardWidth(output))
				sequence = ""
				continue
			}
			sequence = ""
		}
		submit, cancel := editor.handleKey(key)
		if submit || cancel {
			return editor.answer.text, submit, nil
		}
	}
}
