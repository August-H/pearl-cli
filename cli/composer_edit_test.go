package cli

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestComposerEditsAtCursor(t *testing.T) {
	var buffer composerBuffer
	buffer.set("job café!")
	buffer.move("collapse", 80)
	buffer.move("collapse", 80)
	buffer.insert("X")
	if buffer.text != "job cafXé!" {
		t.Fatalf("inserted at wrong position: %q", buffer.text)
	}
	buffer.delete()
	buffer.backspace()
	if buffer.text != "job caf!" || buffer.cursor != len("job caf") {
		t.Fatalf("delete/backspace: %#v", buffer)
	}
	buffer.move("home", 80)
	buffer.backspace()
	buffer.insert("日")
	buffer.move("expand", 80)
	buffer.backspace()
	if buffer.text != "日ob caf!" || !utf8.ValidString(buffer.text) {
		t.Fatalf("Unicode editing corrupted text: %#v", buffer)
	}
	buffer.move("end", 80)
	buffer.move("expand", 80)
	buffer.delete()
	if buffer.cursor != len(buffer.text) {
		t.Fatalf("cursor escaped draft: %#v", buffer)
	}
}

func TestComposerMovesBetweenLinesAndWrappedRows(t *testing.T) {
	var buffer composerBuffer
	buffer.set("abc\ndéf\nlast")
	buffer.move("home", 80)
	buffer.move("expand", 80)
	buffer.move("expand", 80)
	buffer.move("previous", 80)
	buffer.insert("X")
	if buffer.text != "abc\ndéXf\nlast" {
		t.Fatalf("up moved to wrong column: %#v", buffer)
	}
	buffer.move("next", 80)
	buffer.insert("Y")
	if buffer.text != "abc\ndéXf\nlasYt" {
		t.Fatalf("down moved to wrong column: %#v", buffer)
	}
	buffer.set("abcdefgh")
	buffer.move("previous", 4)
	buffer.insert("X")
	if buffer.text != "abcXdefgh" {
		t.Fatalf("up across soft wrap: %#v", buffer)
	}
	buffer.set("short")
	if buffer.move("previous", 80) || buffer.move("next", 80) {
		t.Fatal("single-line arrows must remain available for history/suggestions")
	}
	buffer.set("abc\n")
	buffer.move("previous", 80)
	buffer.move("end", 80)
	if buffer.cursor != 3 {
		t.Fatalf("End should stop before the newline: %#v", buffer)
	}
}

func TestComposerPastesAndAddsNewlinesAtCursor(t *testing.T) {
	var buffer composerBuffer
	buffer.set("firstlast")
	buffer.cursor = len("first")
	buffer.insert("\n日\n")
	buffer.insert("middle ")
	if buffer.text != "first\n日\nmiddle last" {
		t.Fatalf("paste/newline appended instead of inserting: %#v", buffer)
	}
	buffer.set(strings.Repeat("x", dashboardDraftLimit-1))
	if buffer.insert("é") || len(buffer.text) != dashboardDraftLimit-1 {
		t.Fatal("multibyte insertion exceeded the draft limit")
	}
}

func TestComposerKeepsCursorVisible(t *testing.T) {
	for _, test := range []struct {
		text   string
		cursor int
		width  int
		want   string
	}{
		{"abc", 1, 4, "a█bc"},
		{"abcd", 4, 4, "abcd█"},
		{"abcde", 4, 4, "abcd\n█e"},
		{"日éx", len("日"), 4, "日█éx"},
		{"a\nb\nc\nd\ne", 0, 4, "█a\nb"},
		{"a\nb\nc\nd\ne", len("a\nb\nc\nd\ne"), 4, "d\ne█"},
	} {
		got := strings.Join(composerRowsAtCursor(test.text, test.cursor, test.width, 2), "\n")
		if got != test.want {
			t.Errorf("text=%q cursor=%d: %q, want %q", test.text, test.cursor, got, test.want)
		}
	}
}

func TestDashboardComposerShowsCursorAndSelectionMode(t *testing.T) {
	cursor := len("sé")
	for _, mouse := range []bool{false, true} {
		output := renderDashboardComposerAtCursor(&cursor, mouse, nil, "sécret", "", 80, false,
			0, false, false, "", "", 0, 0, 0, true)
		if !strings.Contains(output, "sé█cret") {
			t.Fatalf("cursor position is wrong: %s", output)
		}
		if mouse && !strings.Contains(output, "Shift+drag") {
			t.Fatalf("missing mouse selection hint: %s", output)
		}
		if !mouse && (strings.Contains(output, "Drag to select") || strings.Contains(output, "F2 mouse scroll")) {
			t.Fatalf("unexpected selection hint: %s", output)
		}
	}
}

func TestDashboardRecognizesEditingKeys(t *testing.T) {
	for sequence, want := range map[string]string{
		"\x1b[D": "collapse", "\x1bOD": "collapse",
		"\x1b[C": "expand", "\x1bOC": "expand",
		"\x1b[H": "home", "\x1b[F": "end",
		"\x1b[1;5H": "draft_start", "\x1b[1;5~": "draft_start", "\x1b[7;5~": "draft_start",
		"\x1b[57356;5u": "draft_start", "\x1b[1;5:1H": "draft_start",
		"\x1b[1;5F": "draft_end", "\x1b[4;5~": "draft_end", "\x1b[8;5~": "draft_end",
		"\x1b[57357;5u": "draft_end", "\x1b[1;5:1F": "draft_end",
		"\x1b[3~": "delete", "\x1bOQ": "mouse_toggle", "\x1b[12~": "mouse_toggle",
		"\x1b[57350u": "collapse", "\x1b[57365u": "mouse_toggle",
		"\x1b\x7f": "delete_word_backward", "\x1b\x08": "delete_word_backward",
		"\x1b[127;3u": "delete_word_backward", "\x1b[127;3:1u": "delete_word_backward",
		"\x1b[127;5u": "delete_word_backward", "\x1b[27;3;127~": "delete_word_backward",
		"\x1bb": "word_left", "\x1b[1;3D": "word_left", "\x1b[1;5D": "word_left",
		"\x1b[1;9D": "word_left", "\x1b[98;3u": "word_left", "\x1b[57350;3u": "word_left",
		"\x1bf": "word_right", "\x1b[1;3C": "word_right", "\x1b[1;5C": "word_right",
		"\x1b[1;9C": "word_right", "\x1b[102;3u": "word_right", "\x1b[57351;5u": "word_right",
	} {
		if action, complete := dashboardEscapeAction(sequence); !complete || action != want {
			t.Errorf("%q: %q/%v, want %q/true", sequence, action, complete, want)
		}
	}
}

func TestComposerCtrlHomeEndEditRecalledMultilineDraft(t *testing.T) {
	const draft = "café wraps here\n\n日本語"
	var input composerBuffer
	var history dashboardHistory
	history.add(draft)
	var scroll dashboardBodyScroll
	var notice dashboardNotice
	selected := 0
	press := func(sequence string) {
		t.Helper()
		if key, ok := composerKeyFromSequence(sequence); ok {
			t.Fatalf("%q unexpectedly decoded as key %d", sequence, key)
		}
		action, complete := dashboardEscapeAction(sequence)
		if !complete {
			t.Fatalf("incomplete key %q", sequence)
		}
		dashboardApplyComposerAction(action, 5, &input, &history, &scroll, &selected, &notice, nil)
	}

	press("\x1b[A") // Recall a draft wider than the composer.
	if !history.browsing || input.text != draft {
		t.Fatalf("failed to recall draft: %#v", input)
	}
	press("\x1b[1;5H")
	if history.browsing || input.cursor != 0 {
		t.Fatalf("Ctrl+Home should start editing at the first byte: %#v", input)
	}
	input.insert("→ ")
	press("\x1b[F")
	if input.cursor != len("→ café wraps here") {
		t.Fatalf("End should stay on the first logical line: %#v", input)
	}
	press("\x1b[57357;5u")
	input.insert("!")
	if input.text != "→ "+draft+"!" || input.cursor != len(input.text) {
		t.Fatalf("Ctrl+End should reach the end of the last line: %#v", input)
	}
}

func TestComposerWordMovementAndReadlineKills(t *testing.T) {
	var buffer composerBuffer
	buffer.set("job café-world! 日本語")
	if !buffer.move("word_left", 80) || buffer.text[:buffer.cursor] != "job café-world! " {
		t.Fatalf("word_left CJK: %#v", buffer)
	}
	if !buffer.move("word_left", 80) || buffer.text[:buffer.cursor] != "job café-" {
		t.Fatalf("word_left past punctuation: %#v", buffer)
	}
	if !buffer.move("word_left", 80) || buffer.text[:buffer.cursor] != "job " {
		t.Fatalf("word_left UTF-8: %#v", buffer)
	}
	if !buffer.move("word_right", 80) || buffer.text[:buffer.cursor] != "job café" {
		t.Fatalf("word_right UTF-8: %#v", buffer)
	}
	if !buffer.move("word_right", 80) || buffer.text[:buffer.cursor] != "job café-world" {
		t.Fatalf("word_right across hyphen: %#v", buffer)
	}
	if !buffer.move("delete_word_backward", 80) || buffer.text != "job café-! 日本語" || !utf8.ValidString(buffer.text) {
		t.Fatalf("delete_word_backward: %#v", buffer)
	}
	buffer.deleteWordBackward()
	if buffer.text != "job ! 日本語" || buffer.cursor != len("job ") {
		t.Fatalf("second delete_word_backward: %#v", buffer)
	}

	buffer.set("first line\nsecond café line\nthird")
	buffer.move("home", 80)
	buffer.move("previous", 80)
	buffer.move("word_right", 80)
	buffer.killToLineEnd()
	if buffer.text != "first line\nsecond\nthird" || buffer.cursor != len("first line\nsecond") {
		t.Fatalf("killToLineEnd mid-line: %#v", buffer)
	}
	buffer.killToLineEnd()
	if buffer.text != "first line\nsecondthird" {
		t.Fatalf("killToLineEnd at newline should join lines: %#v", buffer)
	}

	buffer.set("first line\nsecond line")
	buffer.killToLineStart()
	if buffer.text != "first line\n" || buffer.cursor != len("first line\n") {
		t.Fatalf("killToLineStart on second line: %#v", buffer)
	}
	buffer.killToLineStart()
	if buffer.text != "first line\n" {
		t.Fatalf("killToLineStart at col 0 should not delete previous line: %#v", buffer)
	}

	buffer.set("single line command")
	buffer.killToLineStart()
	if buffer.text != "" || buffer.cursor != 0 {
		t.Fatalf("killToLineStart from end of single line should clear it: %#v", buffer)
	}
}

func TestComposerMoveReleasesEmptyAndBoundaryNavigation(t *testing.T) {
	var empty composerBuffer
	for _, action := range []string{
		"home", "end", "draft_start", "draft_end", "collapse", "expand", "delete",
		"word_left", "word_right", "delete_word_backward", "previous", "next",
	} {
		if empty.move(action, 80) {
			t.Errorf("empty buffer consumed %q", action)
		}
	}

	var multi composerBuffer
	multi.set("row1\nrow2")
	if multi.move("next", 80) {
		t.Fatal("next on last row should return false")
	}
	if !multi.move("previous", 80) || multi.cursor != 4 {
		t.Fatalf("previous from row 2 failed: %#v", multi)
	}
	if multi.move("previous", 80) {
		t.Fatal("previous on row 0 should return false")
	}
}

func TestDashboardComposerShowsMultilineOverflowCues(t *testing.T) {
	draft := "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8"
	atBottom := len(draft)
	rows, above, below := composerViewportAtCursor(draft, atBottom, 40, 6)
	if len(rows) != 6 || !above || below {
		t.Fatalf("bottom viewport = %v above=%v below=%v", rows, above, below)
	}
	renderedBottom := renderDashboardComposerAtCursor(&atBottom, false, nil, draft, "", 50, false,
		0, false, false, "", "", 0, 0, 0, true)
	if !strings.Contains(renderedBottom, "│ ↑ line3") || strings.Contains(renderedBottom, "│ ↓ ") {
		t.Fatalf("bottom overflow gutter wrong:\n%s", renderedBottom)
	}
	for _, line := range strings.Split(strings.TrimSuffix(renderedBottom, "\n"), "\n") {
		if strings.HasPrefix(line, "│") && len([]rune(line)) != 50 {
			t.Fatalf("composer row width = %d, want 50: %q", len([]rune(line)), line)
		}
	}

	atTop := 0
	renderedTop := renderDashboardComposerAtCursor(&atTop, false, nil, draft, "", 50, false,
		0, false, false, "", "", 0, 0, 0, true)
	if !strings.Contains(renderedTop, "│ › █line1") || !strings.Contains(renderedTop, "│ ↓ line6") {
		t.Fatalf("top overflow gutter wrong:\n%s", renderedTop)
	}

	atMiddle := strings.Index(draft, "line2")
	renderedMiddle := renderDashboardComposerAtCursor(&atMiddle, false, nil, draft, "", 50, false,
		0, false, false, "", "", 0, 0, 0, true)
	if !strings.Contains(renderedMiddle, "│ ↑ █line2") || !strings.Contains(renderedMiddle, "│ ↓ line7") {
		t.Fatalf("middle overflow gutter wrong:\n%s", renderedMiddle)
	}
	for _, line := range strings.Split(strings.TrimSuffix(renderedMiddle, "\n"), "\n") {
		if strings.HasPrefix(line, "│") && len([]rune(line)) != 50 {
			t.Fatalf("middle composer row width = %d, want 50: %q", len([]rune(line)), line)
		}
	}
}

func TestDashboardRefreshPreservesUnchangedRows(t *testing.T) {
	var renderer dashboardFrameRenderer
	first := renderer.render("selected text\nage 1\ninput", 80, 24)
	if first == "" || renderer.render("selected text\nage 1\ninput", 80, 24) != "" {
		t.Fatal("an unchanged refresh should write nothing")
	}
	update := renderer.render("selected text\nage 2\ninput", 80, 24)
	if update != "\x1b[2;1H\x1b[2Kage 2" {
		t.Fatalf("refresh touched selected text or input: %q", update)
	}
	update = renderer.render("selected text\nage 2", 80, 24)
	if update != "\x1b[3;1H\x1b[J" {
		t.Fatalf("did not clear removed rows: %q", update)
	}
	for _, size := range [][2]int{{40, 24}, {40, 12}} {
		if update := renderer.render("selected text\nage 2", size[0], size[1]); !strings.HasPrefix(update, "\x1b[H") {
			t.Fatalf("resize did not redraw the screen: %q", update)
		}
	}
}
