package cli

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func testModelRows(currentID string) []modelRow {
	return []modelRow{
		{kind: modelRowHeader, provider: "anthropic"},
		{kind: modelRowOption, provider: "anthropic", connection: "claude", id: "anthropic/claude-fable-5.1", name: "Anthropic: Claude Fable 5.1", context: "200k", current: currentID == "anthropic/claude-fable-5.1"},
		{kind: modelRowHeader, provider: "openai"},
		{kind: modelRowOption, provider: "openai", connection: "chatgpt", id: "openai/gpt-5.5", name: "OpenAI: GPT-5.5", context: "400k", current: currentID == "openai/gpt-5.5"},
	}
}

func TestModelPickerGroupsModelsIntoLabs(t *testing.T) {
	rows := []modelRow{
		{kind: modelRowHeader, provider: "anthropic"},
		{kind: modelRowOption, provider: "anthropic", id: "anthropic/claude-fable-5.1"},
		{kind: modelRowHeader, provider: "openai"},
		{kind: modelRowOption, provider: "openai", id: "openai/gpt-5.5"},
		{kind: modelRowOption, provider: "openai", id: "openai/gpt-5", current: true},
		{kind: modelRowOption, provider: "openai", id: "openai/gpt-5-mini"},
	}
	state := newModelPickerState(rows, "openai/gpt-5", "")
	if len(state.visible) != 2 {
		t.Fatalf("labs = %#v, want anthropic, openai", state.visible)
	}
	if row := state.visible[state.selected]; row.provider != "openai" || row.name != "3 models" || !row.current {
		t.Fatalf("selected lab = %#v", row)
	}
	if id, done := state.handleKey('\r'); id != "" || done {
		t.Fatalf("opening a lab returned %q, %v", id, done)
	}
	if state.lab != "openai" || len(state.visible) != 3 || state.visible[state.selected].id != "openai/gpt-5" {
		t.Fatalf("lab state = %#v", state)
	}
	state.applyAction("end")
	if id, done := state.handleKey('\r'); id != "openai/gpt-5-mini" || !done {
		t.Fatalf("model selection = %q, %v", id, done)
	}
}

func TestModelPickerLabsSearchMatchesModelNamesAcrossLabs(t *testing.T) {
	state := newModelPickerState(testModelRows(""), "", "")
	for _, character := range "/openai" {
		state.handleKey(character)
	}
	if len(state.visible) != 0 {
		t.Fatalf("lab name matched models: %#v", state.visible)
	}
	state.handleKey(21)
	for _, character := range "/gpt" {
		state.handleKey(character)
	}
	if len(state.visible) != 2 || state.visible[0].kind != modelRowHeader ||
		state.visible[0].provider != "openai" || state.visible[1].id != "openai/gpt-5.5" {
		t.Fatalf("model search = %#v", state.visible)
	}
	frame := state.screen(80, 12, false).Frame
	for _, want := range []string{"Pearl · model · all labs", "─ OpenAI ─", "GPT-5.5"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("search frame missing %q:\n%s", want, frame)
		}
	}
	if id, done := state.handleKey('\r'); id != "openai/gpt-5.5" || !done {
		t.Fatalf("search selection = %q, %v", id, done)
	}
}

func TestModelPickerBackspaceNeverClosesThePicker(t *testing.T) {
	state := newModelPickerState(testModelRows(""), "", "")
	state.handleKey('\r')
	for _, character := range "/ab" {
		state.handleKey(character)
	}
	for press := range 6 {
		if id, done := state.handleKey(127); id != "" || done {
			t.Fatalf("backspace %d closed the picker: %q, %v", press+1, id, done)
		}
	}
	if state.lab != "" || state.filter != "" || state.filtering {
		t.Fatalf("backspace did not return to the labs screen: %#v", state)
	}
	if _, done := state.handleKey(8); done {
		t.Fatal("Ctrl-H closed the picker")
	}
}

func TestModelPickerBackRestoresLabSelection(t *testing.T) {
	state := newModelPickerState(testModelRows(""), "", "")
	state.applyAction("end")
	selected := state.selected
	state.handleKey('\r')
	state.applyAction("collapse")
	if state.lab != "" || state.selected != selected || len(state.visible) != 2 {
		t.Fatalf("back did not restore labs: %#v", state)
	}
	state.handleKey('\r')
	if _, done := state.handleKey(escapeKey); done || state.lab != "" || state.selected != selected {
		t.Fatalf("Esc did not return to the selected lab: %#v", state)
	}
	if id, done := state.handleKey(escapeKey); id != "" || !done {
		t.Fatalf("Esc at labs = %q, %v", id, done)
	}
}

func TestModelPickerEscClearsSearchBeforeGoingBackAndQTypes(t *testing.T) {
	state := newModelPickerState(testModelRows(""), "", "")
	state.handleKey('\r')
	for _, character := range "/q" {
		if _, done := state.handleKey(character); done {
			t.Fatal("q closed the picker instead of typing")
		}
	}
	if state.filter != "q" || state.lab == "" {
		t.Fatalf("q did not type into the search: %#v", state)
	}
	if _, done := state.handleKey(escapeKey); done || state.filter != "" || state.filtering || state.lab == "" {
		t.Fatalf("Esc did not clear the search in place: %#v", state)
	}
	if _, done := state.handleKey(escapeKey); done || state.lab != "" {
		t.Fatalf("second Esc did not return to labs: %#v", state)
	}
}

func TestModelPickerSearchAcceptsNavigationLettersAndRecoversFromNoMatches(t *testing.T) {
	rows := []modelRow{
		{kind: modelRowHeader, provider: "qwen"},
		{kind: modelRowOption, provider: "qwen", id: "qwen/qwen-model"},
		{kind: modelRowOption, provider: "qwen", id: "qwen/other"},
	}
	state := newModelPickerState(rows, "", "")
	for _, character := range "/qwen" {
		if _, done := state.handleKey(character); done {
			t.Fatal("searching for qwen closed the picker")
		}
	}
	if len(state.visible) != 2 || state.visible[1].id != "qwen/qwen-model" {
		t.Fatalf("labs search = %#v", state.visible)
	}
	state.handleKey(21)
	state.applyAction("end")
	state.handleKey('\r')
	for _, character := range "/qwen-model" {
		state.handleKey(character)
	}
	if len(state.visible) != 1 || state.visible[0].id != "qwen/qwen-model" {
		t.Fatalf("model search = %#v", state.visible)
	}
	state.handleKey('x')
	state.applyAction("scroll_down")
	if id, done := state.handleKey('\r'); id != "" || done {
		t.Fatalf("empty search selected a model: %q, %v", id, done)
	}
	if screen := state.screen(80, 10, false); !strings.Contains(screen.Frame, "No models match.") {
		t.Fatalf("missing no-match notice:\n%s", screen.Frame)
	}
	state.handleKey(127)
	if len(state.visible) != 1 {
		t.Fatalf("backspace did not restore match: %#v", state.visible)
	}
	state.handleKey(21)
	if len(state.visible) != 2 || state.filtering {
		t.Fatalf("clear filter = %#v", state)
	}
}

func TestModelPickerScrollKeepsSelectionVisibleWithinTerminal(t *testing.T) {
	rows := []modelRow{{kind: modelRowHeader, provider: "lab"}}
	for index := range 20 {
		id := fmt.Sprintf("lab/model-%02d", index)
		rows = append(rows, modelRow{kind: modelRowOption, provider: "lab", id: id, current: index == 0})
	}
	state := newModelPickerState(rows, "lab/model-00", "")
	state.handleKey('\r')
	state.screen(80, 10, false)
	state.applyAction("page_down")
	if state.selected != 2 {
		t.Fatalf("page down selected %d, want 2", state.selected)
	}
	state.applyAction("end")
	for _, size := range []struct{ width, height int }{{80, 24}, {40, 10}, {20, 8}, {12, 5}, {1, 1}} {
		screen := state.screen(size.width, size.height, false)
		lines := strings.Split(screen.Frame, "\n")
		if len(lines) != size.height || strings.HasSuffix(screen.Frame, "\n") {
			t.Fatalf("%dx%d frame has %d lines:\n%s", size.width, size.height, len(lines), screen.Frame)
		}
		for _, line := range lines {
			if len([]rune(line)) > size.width {
				t.Fatalf("line exceeds width %d: %q", size.width, line)
			}
		}
		if state.scroll > state.selected || state.scroll+screen.BodyHeight <= state.selected {
			t.Fatalf("selection is outside viewport: %#v", state)
		}
	}
	state.applyAction("scroll_down")
	if state.selected != 19 {
		t.Fatalf("wheel escaped list: %d", state.selected)
	}
	state.applyAction("home")
	state.applyAction("scroll_up")
	if state.selected != 0 {
		t.Fatalf("wheel escaped top: %d", state.selected)
	}
}

func TestModelPickerWheelSwipesAccelerateInLabsAndModels(t *testing.T) {
	rows := make([]modelRow, 0, 225)
	for lab := range 25 {
		provider := fmt.Sprintf("lab-%02d", lab)
		rows = append(rows, modelRow{kind: modelRowHeader, provider: provider})
		for model := range 8 {
			rows = append(rows, modelRow{kind: modelRowOption, provider: provider, id: fmt.Sprintf("%s/model-%02d", provider, model)})
		}
	}
	state := newModelPickerState(rows, "", "")
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	for elapsed := time.Duration(0); elapsed < 400*time.Millisecond; elapsed += 5 * time.Millisecond {
		state.applyActionAt("scroll_down", now.Add(elapsed))
	}
	if state.selected < 10 {
		t.Fatalf("long swipe only reached lab %d", state.selected)
	}
	// Keyboard navigation and changing menus reset the swipe so small wheel
	// gestures stay precise after fast scrolling.
	state.handleKey('j')
	state.handleKey('\r')
	if len(state.visible) != 8 || state.selected != 0 {
		t.Fatalf("lab did not open at the first model: %#v", state)
	}
	now = now.Add(time.Second)
	for _, delay := range []time.Duration{0, 3 * time.Millisecond, 10 * time.Millisecond, 25 * time.Millisecond} {
		redraw := state.applyActionAt("scroll_down", now.Add(delay))
		if state.selected != 1 || redraw != (delay == 0) {
			t.Fatalf("single wheel tick at %s selected %d, redraw %v", delay, state.selected, redraw)
		}
	}
	for elapsed := 30 * time.Millisecond; elapsed < 400*time.Millisecond; elapsed += 5 * time.Millisecond {
		state.applyActionAt("scroll_down", now.Add(elapsed))
	}
	if state.selected != 7 {
		t.Fatalf("long swipe stopped at model %d", state.selected)
	}
	state.applyActionAt("scroll_up", now.Add(401*time.Millisecond))
	if state.selected != 6 {
		t.Fatal("direction reversal did not respond immediately")
	}
	state.handleKey('k')
	state.applyActionAt("scroll_up", now.Add(402*time.Millisecond))
	if state.selected != 4 {
		t.Fatal("keyboard navigation delayed the next wheel step")
	}
}

func TestModelPickerStarsMetaAndKeepsLlamaUnstarred(t *testing.T) {
	rows := []modelRow{
		{kind: modelRowOption, provider: "meta-llama", id: "meta-llama/llama-4", current: true},
		{kind: modelRowOption, provider: "meta", id: "meta/muse-spark", name: "Meta: Muse Spark"},
		{kind: modelRowOption, provider: "z-ai", id: "z-ai/glm-5"},
		{kind: modelRowOption, provider: "moonshotai", id: "moonshotai/kimi-k2"},
		{kind: modelRowOption, provider: "deepseek", id: "deepseek/deepseek-v4"},
		{kind: modelRowOption, provider: "x-ai", id: "x-ai/grok-4"},
		{kind: modelRowOption, provider: "google", id: "google/gemini-3"},
		{kind: modelRowOption, provider: "openai", id: "openai/gpt-5"},
		{kind: modelRowOption, provider: "anthropic", id: "anthropic/claude-fable-5"},
	}
	state := newModelPickerState(rows, "meta-llama/llama-4", "")
	want := []string{"anthropic", "openai", "google", "x-ai", "deepseek", "meta", "moonshotai", "z-ai", "meta-llama"}
	if len(state.visible) != len(want) {
		t.Fatalf("labs = %#v", state.visible)
	}
	for index, provider := range want {
		if lab := state.visible[index]; lab.provider != provider || lab.starred != (index < 8) {
			t.Fatalf("lab %d = %#v, want %s", index, lab, provider)
		}
	}
	if title := modelLabTitle(state.visible[5]); title != "★ Meta" {
		t.Fatalf("Meta title = %q", title)
	}
	state.selected = 5
	state.activate()
	if id := state.activate(); id != "meta/muse-spark" {
		t.Fatalf("Meta model selection = %q", id)
	}
}

func TestFilterModelRowsMatchesModelNameNotLab(t *testing.T) {
	rows := testModelRows("")
	filtered := filterModelRows(rows, "fable")
	selectable := selectableModelIndexes(filtered)
	if len(selectable) != 1 || filtered[selectable[0]].id != "anthropic/claude-fable-5.1" {
		t.Fatalf("filtered = %#v", filtered)
	}
	if filtered[0].kind != modelRowHeader {
		t.Fatalf("filtered[0] = %#v, want group header", filtered[0])
	}
	if got := filterModelRows(rows, "claude-fable-5.1"); len(selectableModelIndexes(got)) != 1 {
		t.Fatalf("ID slug filter = %#v", got)
	}
	for _, lab := range []string{"anthropic", "openai/", "Anthropic:"} {
		if got := filterModelRows(rows, lab); len(selectableModelIndexes(got)) != 0 {
			t.Fatalf("lab filter %q = %#v", lab, got)
		}
	}
	if got := filterModelRows(rows, "no-such-model"); len(selectableModelIndexes(got)) != 0 {
		t.Fatalf("empty filter = %#v", got)
	}
	if got := filterModelRows(rows, ""); len(got) != len(rows) {
		t.Fatalf("blank filter changed rows")
	}
}

func TestInitialModelSelectionPrefersCurrent(t *testing.T) {
	rows := testModelRows("openai/gpt-5.5")
	visible := filterModelRows(rows, "")
	selectable := selectableModelIndexes(visible)
	if got := initialModelSelection(visible); visible[selectable[got]].id != "openai/gpt-5.5" {
		t.Fatalf("selection = %d, want gpt-5.5", got)
	}
	rows = testModelRows("")
	if got := initialModelSelection(filterModelRows(rows, "")); got != 0 {
		t.Fatalf("default selection = %d, want 0", got)
	}
}

func TestModelPickerShowsAlignedPricesInsideALab(t *testing.T) {
	rows := []modelRow{
		{kind: modelRowHeader, provider: "anthropic"},
		{kind: modelRowOption, provider: "anthropic", id: "anthropic/claude-fable-5.1", name: "Anthropic: Claude Fable 5.1",
			inputPrice: "$3", outputPrice: "$15", cacheReadPrice: "$0.30"},
		{kind: modelRowOption, provider: "anthropic", id: "anthropic/claude-haiku-5.5", name: "Anthropic: Claude Haiku 5.5",
			inputPrice: "$0.10", outputPrice: "$0.50"},
		{kind: modelRowOption, provider: "anthropic", id: "anthropic/claude-auto", name: "Anthropic: Auto"},
	}
	state := newModelPickerState(rows, "", "")
	if frame := state.screen(100, 20, false).Frame; strings.Contains(frame, "in $") {
		t.Fatalf("labs view shows prices:\n%s", frame)
	}
	state.handleKey('\r')
	frame := state.screen(100, 20, false).Frame
	var fable, haiku, auto string
	for _, line := range strings.Split(frame, "\n") {
		switch {
		case strings.Contains(line, "Fable"):
			fable = line
		case strings.Contains(line, "Haiku"):
			haiku = line
		case strings.Contains(line, "Auto"):
			auto = line
		}
	}
	if !strings.HasSuffix(fable, "in $3     out $15    cache $0.30") {
		t.Fatalf("fable row = %q", fable)
	}
	if !strings.HasSuffix(haiku, "in $0.10  out $0.50") {
		t.Fatalf("haiku row = %q", haiku)
	}
	if len([]rune(fable[:strings.Index(fable, "in $")])) != len([]rune(haiku[:strings.Index(haiku, "in $")])) {
		t.Fatalf("price columns are not aligned:\n%s\n%s", fable, haiku)
	}
	if strings.Contains(auto, "$") || strings.HasSuffix(auto, " ") {
		t.Fatalf("variable-price row = %q", auto)
	}
	if !strings.Contains(frame, "$ per 1M tokens") {
		t.Fatalf("frame missing price unit:\n%s", frame)
	}
	if frame := state.screen(30, 20, false).Frame; strings.Contains(frame, "in $") {
		t.Fatalf("narrow terminal kept prices:\n%s", frame)
	}
}

func TestRenderModelScreenShowsPositionAndFilter(t *testing.T) {
	rows := testModelRows("openai/gpt-5.5")
	visible := filterModelRows(rows, "")
	screen := renderModelScreen(visible, 0, 0, "gpt", "openai/gpt-5.5", "", 80, 24, false)
	if !strings.Contains(screen.Frame, "Pearl · model") {
		t.Fatalf("frame missing title:\n%s", screen.Frame)
	}
	if !strings.Contains(screen.Frame, "Filter: gpt") {
		t.Fatalf("frame missing filter:\n%s", screen.Frame)
	}
	if !strings.Contains(screen.Frame, "Anthropic: Claude Fable 5.1") {
		t.Fatalf("frame missing readable model name:\n%s", screen.Frame)
	}
	for _, unwanted := range []string{"anthropic/claude-fable-5.1", "ctx)"} {
		if strings.Contains(screen.Frame, unwanted) {
			t.Fatalf("frame should not show %q:\n%s", unwanted, screen.Frame)
		}
	}
}
