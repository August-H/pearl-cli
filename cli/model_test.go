package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/chatgpt"
	"github.com/August-H/pearl-cli/internal/daemon"
	"github.com/August-H/pearl-cli/internal/filelock"
	"github.com/August-H/pearl-cli/internal/store"
)

type modelCatalogueTransportFunc func(*http.Request) (*http.Response, error)

func (transport modelCatalogueTransportFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func mockModelCatalogueTransport(t *testing.T, transport modelCatalogueTransportFunc) {
	t.Helper()
	previous := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previous })
}

func TestDashboardModelCommandUsesPickerOnlyForBrowsing(t *testing.T) {
	for _, test := range []struct {
		arguments            []string
		interactive, refresh bool
	}{
		{nil, true, false},
		{[]string{"--refresh"}, true, true},
		{[]string{"--list"}, false, false},
		{[]string{"--search", "opus"}, false, false},
		{[]string{"--set", "custom/model"}, false, false},
		{[]string{"--refresh", "--list"}, false, false},
		{[]string{"--bogus"}, false, false},
	} {
		interactive, refresh := dashboardModelPickerCommand(test.arguments)
		if interactive != test.interactive || refresh != test.refresh {
			t.Fatalf("model %v picker=%v refresh=%v", test.arguments, interactive, refresh)
		}
	}
}

func TestModelRejectsBadUsage(t *testing.T) {
	for _, args := range [][]string{
		{"model", "--bogus"},
		{"model", "--free"},
		{"model", "extra-arg"},
		{"model", "--set"},
	} {
		if exitCode := Run(args); exitCode != 2 {
			t.Fatalf("Run(%v) exit=%d, want 2", args, exitCode)
		}
	}
}

type cliTestHelperSpec struct {
	WriteArg1 string `json:"write_arg1,omitempty"`
	ExitCode  int    `json:"exit_code,omitempty"`
}

func maybeRunCLITestHelper() {
	candidates := []string{os.Args[0] + ".clihelper.json"}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, exe+".clihelper.json")
	}
	var data []byte
	for _, candidate := range candidates {
		if raw, err := os.ReadFile(candidate); err == nil {
			data = raw
			break
		}
	}
	if data == nil {
		return
	}
	var spec cliTestHelperSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if spec.WriteArg1 != "" && len(os.Args) > 1 {
		if err := os.WriteFile(os.Args[1], []byte(spec.WriteArg1), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	os.Exit(spec.ExitCode)
}

func writeCLITestHelper(t *testing.T, directory, name string, spec cliTestHelperSpec) string {
	t.Helper()
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		name += ".exe"
	}
	target := filepath.Join(directory, name)
	if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "windows" || os.Link(executable, target) != nil {
			src, openErr := os.Open(executable)
			if openErr != nil {
				t.Fatal(openErr)
			}
			dst, createErr := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
			if createErr != nil {
				src.Close()
				t.Fatal(createErr)
			}
			_, copyErr := io.Copy(dst, src)
			src.Close()
			closeErr := dst.Close()
			if copyErr != nil {
				t.Fatal(copyErr)
			}
			if closeErr != nil {
				t.Fatal(closeErr)
			}
		}
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target+".clihelper.json", encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	return target
}

func TestMain(m *testing.M) {
	maybeRunCLITestHelper()
	// Tests must not depend on what's signed in on this machine.
	loadModelCatalogs = func(context.Context) []modelCatalog { return nil }
	checkClaudeSignIn = func(context.Context) bool { return false }
	// Nor may they touch its real config, or start the test binary as a refresh.
	startModelCatalogRefresh = func() {}
	configDirectory, err := os.MkdirTemp("", "pearl-cli-test")
	if err != nil {
		panic(err)
	}
	os.Setenv("PEARL_CONFIG_DIR", configDirectory)
	code := m.Run()
	os.RemoveAll(configDirectory)
	os.Exit(code)
}

func testModelCatalogs() []modelCatalog {
	return []modelCatalog{
		{lab: "anthropic", provider: agent.ProviderClaude, login: "claude", connected: true,
			models: []daemon.AgentModel{{ID: "opus", Name: "Opus 5.5"}, {ID: "haiku", Name: "Haiku 5.5"}}},
		{lab: "openai", provider: agent.ProviderChatGPT, login: "chatgpt", connected: true,
			models: []daemon.AgentModel{{ID: "gpt-6.1-sol", Name: "GPT-6.1 Sol"}}},
		{lab: "google", provider: agent.ProviderAntigravity, login: "antigravity", connected: true,
			models: []daemon.AgentModel{{ID: "gemini-3.8-flash-high", Name: "Gemini 3.8 Flash (High)"}}},
	}
}

func useTestModelCatalogs(t *testing.T, catalogs []modelCatalog) {
	t.Helper()
	original := loadModelCatalogs
	loadModelCatalogs = func(context.Context) []modelCatalog { return catalogs }
	t.Cleanup(func() { loadModelCatalogs = original })
}

func writeModelTestSettings(t *testing.T, settings string) {
	t.Helper()
	directory := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", directory)
	if err := os.WriteFile(filepath.Join(directory, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestModelMenuShowsEverySignedInLab(t *testing.T) {
	writeModelTestSettings(t, `{"provider":"chatgpt","chatgpt_model":"gpt-6.1-sol"}`)
	useTestModelCatalogs(t, testModelCatalogs())
	picker, err := loadModelPicker(context.Background(), "gpt-6.1-sol", true)
	if err != nil {
		t.Fatal(err)
	}
	var labs []string
	for _, lab := range picker.visible {
		labs = append(labs, lab.provider+":"+lab.name)
	}
	if got := strings.Join(labs, ","); got != "anthropic:2 models,openai:1 model,google:1 model" {
		t.Fatalf("labs = %s", got)
	}
	current := ""
	for _, row := range picker.rows {
		if row.current {
			current += row.id
		}
	}
	if current != "gpt-6.1-sol" {
		t.Fatalf("current = %q", current)
	}
	if picker.notice != "" {
		t.Fatalf("notice = %q", picker.notice)
	}
}

func TestChoosingAModelSelectsItsProviderAndHarness(t *testing.T) {
	writeModelTestSettings(t, `{"provider":"chatgpt","chatgpt_model":"gpt-6.1-sol"}`)
	rows := connectedModelRows(testModelCatalogs(), agent.ProviderChatGPT, "gpt-6.1-sol")
	for _, test := range []struct{ id, provider, harness string }{
		{"opus", agent.ProviderClaude, store.HarnessClaude},
		{"gemini-3.8-flash-high", agent.ProviderAntigravity, store.HarnessAntigravity},
		{"gpt-6.1-sol", agent.ProviderChatGPT, store.HarnessCodex},
	} {
		if _, err := saveModelChoice(rows, test.id); err != nil {
			t.Fatal(err)
		}
		settings, err := agent.LoadAgentSettings()
		if err != nil {
			t.Fatal(err)
		}
		if settings.Provider != test.provider || agent.AgentModel(settings) != test.id {
			t.Fatalf("after choosing %s: provider=%s model=%s", test.id, settings.Provider, agent.AgentModel(settings))
		}
		if harness := daemon.DefaultHarness(); harness != test.harness {
			t.Fatalf("after choosing %s: harness = %s, want %s", test.id, harness, test.harness)
		}
	}
	// Each provider remembers its own model.
	settings, _ := agent.LoadAgentSettings()
	if settings.ClaudeModel != "opus" || settings.AntigravityModel != "gemini-3.8-flash-high" || settings.ChatGPTModel != "gpt-6.1-sol" {
		t.Fatalf("settings = %+v", settings)
	}
}

func TestModelSetSwitchesProviderAndRejectsUnknownModels(t *testing.T) {
	writeModelTestSettings(t, `{"provider":"chatgpt","chatgpt_model":"gpt-6.1-sol"}`)
	useTestModelCatalogs(t, testModelCatalogs())
	if output, code := captureTestStdout(t, func() int { return Run([]string{"model", "--set", "haiku"}) }); code != 0 || !strings.Contains(output, "Model: Haiku 5.5") {
		t.Fatalf("set = %d %q", code, output)
	}
	if harness := daemon.DefaultHarness(); harness != store.HarnessClaude {
		t.Fatalf("harness = %s", harness)
	}
	if code := Run([]string{"model", "--set", "not-a-model"}); code == 0 {
		t.Fatal("accepted a model no account offers")
	}
	if settings, _ := agent.LoadAgentSettings(); settings.ClaudeModel != "haiku" {
		t.Fatalf("a rejected model changed the settings: %+v", settings)
	}
}

func TestModelListPrintsEveryLab(t *testing.T) {
	writeModelTestSettings(t, `{"provider":"claude","claude_model":"opus"}`)
	useTestModelCatalogs(t, testModelCatalogs())
	output, code := captureTestStdout(t, func() int { return Run([]string{"model", "--list"}) })
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
	for _, want := range []string{"Current: opus", "Anthropic", "* opus   Opus 5.5", "  haiku  Haiku 5.5", "OpenAI", "gpt-6.1-sol", "Google", "gemini-3.8-flash-high"} {
		if !strings.Contains(output, want) {
			t.Fatalf("missing %q:\n%s", want, output)
		}
	}
}

func TestModelHelpShowsSearchExample(t *testing.T) {
	output, code := captureTestStdout(t, func() int { return Run([]string{"model", "--help"}) })
	if code != 0 || !strings.Contains(output, `pearl model --search "flash high"`) {
		t.Fatalf("model help = %d %q", code, output)
	}
}

func TestModelSearchListsMatchingModelsWithoutChangingSelection(t *testing.T) {
	writeModelTestSettings(t, `{"provider":"claude","claude_model":"opus"}`)
	saveTestModelCatalogs(t, time.Minute)
	failIfModelsLoad(t)

	output, code := captureTestStdout(t, func() int { return Run([]string{"model", "--search", "5.5  OP"}) })
	if code != 0 || !strings.Contains(output, "Current: opus") || !strings.Contains(output, "Anthropic\n* opus  Opus 5.5") {
		t.Fatalf("search for current model = %d %q", code, output)
	}
	for _, hidden := range []string{"haiku", "OpenAI", "Google"} {
		if strings.Contains(output, hidden) {
			t.Errorf("search included %q in %q", hidden, output)
		}
	}

	output, code = captureTestStdout(t, func() int { return Run([]string{"model", "--list", "--search=flash-high"}) })
	if code != 0 || !strings.Contains(output, "Google\n  gemini-3.8-flash-high") || strings.Contains(output, "opus") {
		t.Fatalf("search by ID = %d %q", code, output)
	}
	if currentModelID() != "opus" {
		t.Fatal("search changed the current model")
	}
}

func TestModelSearchNoMatchesPreservesRefreshNotice(t *testing.T) {
	writeModelTestSettings(t, `{"provider":"claude","claude_model":"opus"}`)
	saveTestModelCatalogs(t, time.Minute)
	catalogs := testModelCatalogs()
	catalogs[0].models = catalogs[0].models[1:]
	catalogs[2].err = errors.New("server down")
	useTestModelCatalogs(t, catalogs)

	var stderr string
	stdout, code := captureTestStdout(t, func() int {
		var exit int
		stderr, exit = captureTestStderr(t, func() int { return Run([]string{"model", "--search", "opus", "--refresh"}) })
		return exit
	})
	if code != 1 || stdout != "" {
		t.Fatalf("no matches = %d stdout=%q", code, stdout)
	}
	for _, want := range []string{`no models match "opus"`, "pearl model --list", "Couldn't load Google models: server down"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("missing %q in %q", want, stderr)
		}
	}
}

func TestModelMenuExplainsWhatIsMissing(t *testing.T) {
	writeModelTestSettings(t, `{"provider":"chatgpt","chatgpt_model":"gpt-6.1-sol"}`)
	catalogs := testModelCatalogs()
	catalogs[0].connected, catalogs[0].models = false, nil
	catalogs[2].models, catalogs[2].err = nil, errors.New("server down")
	useTestModelCatalogs(t, catalogs)
	picker, err := loadModelPicker(context.Background(), "gpt-6.1-sol", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(picker.visible) != 1 || picker.visible[0].provider != "openai" {
		t.Fatalf("labs = %+v", picker.visible)
	}
	for _, want := range []string{"Couldn't load Google models: server down", "pearl auth login claude"} {
		if !strings.Contains(picker.notice, want) {
			t.Fatalf("notice = %q", picker.notice)
		}
	}
	for index := range catalogs {
		catalogs[index].connected, catalogs[index].models, catalogs[index].err = false, nil, nil
	}
	if _, err := loadModelPicker(context.Background(), "gpt-6.1-sol", true); err == nil || !strings.Contains(err.Error(), "pearl auth login claude|chatgpt|antigravity") {
		t.Fatalf("no sign-ins error = %v", err)
	}
}

func TestHarnessCommandAndFlagAreGone(t *testing.T) {
	writeModelTestSettings(t, `{"provider":"chatgpt","chatgpt_model":"gpt-6.1-sol"}`)
	if code := Run([]string{"harness"}); code == 0 {
		t.Fatal("pearl harness still runs")
	}
	for _, job := range [][]string{
		{"job", "--harness", "codex", "fix it"},
		{"job", "fix it", "--harness", "codex"},
		{"job", "fix it", "--harness=codex"},
	} {
		// Failing matters: after the prompt, it would silently join the prompt.
		if code := Run(job); code == 0 {
			t.Fatalf("pearl %v still works", job)
		}
	}
	for _, removed := range []string{"provider", "configure"} {
		if code := Run([]string{removed}); code != 2 {
			t.Fatalf("removed command %q exited %d, want 2", removed, code)
		}
	}
}

func stubModelCatalogRefresh(t *testing.T) *int {
	t.Helper()
	started := 0
	original := startModelCatalogRefresh
	startModelCatalogRefresh = func() { started++ }
	t.Cleanup(func() { startModelCatalogRefresh = original })
	return &started
}

func saveTestModelCatalogs(t *testing.T, age time.Duration) {
	t.Helper()
	if err := saveModelCatalogs(testModelCatalogs()); err != nil {
		t.Fatal(err)
	}
	path, err := modelCatalogCachePath()
	if err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved savedModelCatalogs
	if err := json.Unmarshal(contents, &saved); err != nil {
		t.Fatal(err)
	}
	saved.FetchedAt = time.Now().Add(-age)
	contents, err = json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
}

func failIfModelsLoad(t *testing.T) {
	t.Helper()
	original := loadModelCatalogs
	loadModelCatalogs = func(context.Context) []modelCatalog {
		t.Error("loaded the models instead of using the saved list")
		return nil
	}
	t.Cleanup(func() { loadModelCatalogs = original })
}

func TestModelPickerOpensFromTheSavedListWithoutWaiting(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	started := stubModelCatalogRefresh(t)
	saveTestModelCatalogs(t, time.Minute)
	failIfModelsLoad(t)
	picker, err := loadModelPicker(context.Background(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !modelRowsInclude(picker.rows, "opus") || !modelRowsInclude(picker.rows, "gemini-3.8-flash-high") {
		t.Fatalf("rows=%v", picker.rows)
	}
	if *started != 0 {
		t.Fatalf("a recent list was checked again %d times", *started)
	}
}

func TestModelPickerChecksAnOldListInTheBackground(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	started := stubModelCatalogRefresh(t)
	saveTestModelCatalogs(t, modelCatalogMaxAge+time.Minute)
	failIfModelsLoad(t)
	picker, err := loadModelPicker(context.Background(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !modelRowsInclude(picker.rows, "opus") || *started != 1 {
		t.Fatalf("rows=%v started=%d", picker.rows, *started)
	}
}

func TestModelPickerWaitsWhenNothingIsSaved(t *testing.T) {
	for name, contents := range map[string]string{
		"missing": "", "corrupt": "{not json", "empty": `{"catalogs":[{"provider":"claude"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
			started := stubModelCatalogRefresh(t)
			if contents != "" {
				path, err := modelCatalogCachePath()
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			useTestModelCatalogs(t, testModelCatalogs())
			picker, err := loadModelPicker(context.Background(), "", false)
			if err != nil {
				t.Fatal(err)
			}
			if !modelRowsInclude(picker.rows, "opus") || *started != 0 {
				t.Fatalf("rows=%v started=%d", picker.rows, *started)
			}
			if _, _, ok := readSavedModelCatalogs(); !ok {
				t.Fatal("the list wasn't saved for next time")
			}
		})
	}
}

func TestModelRefreshFlagWaitsForANewList(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	saveTestModelCatalogs(t, time.Minute)
	useTestModelCatalogs(t, []modelCatalog{{lab: "anthropic", provider: "claude", connected: true,
		models: []daemon.AgentModel{{ID: "brand-new"}}}})
	picker, err := loadModelPicker(context.Background(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	if !modelRowsInclude(picker.rows, "brand-new") || modelRowsInclude(picker.rows, "opus") {
		t.Fatalf("rows=%v", picker.rows)
	}
}

func TestModelRefreshKeepsAListWhenACheckFails(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	saveTestModelCatalogs(t, time.Hour)
	useTestModelCatalogs(t, []modelCatalog{
		{lab: "anthropic", provider: "claude", connected: true, err: errors.New("timed out")},
		{lab: "openai", provider: "chatgpt", login: "chatgpt"},
		{lab: "google", provider: "antigravity", connected: true, err: errors.New("no route")},
	})
	refreshModelCatalogs(context.Background())
	saved, fetchedAt, ok := readSavedModelCatalogs()
	if !ok || time.Since(fetchedAt) > time.Minute {
		t.Fatalf("ok=%v fetchedAt=%v", ok, fetchedAt)
	}
	byProvider := map[string]modelCatalog{}
	for _, catalog := range saved {
		byProvider[catalog.provider] = catalog
	}
	if len(byProvider["claude"].models) != 2 || byProvider["claude"].err != nil || !byProvider["claude"].stale {
		t.Errorf("a failed check lost the list or stale mark: %+v", byProvider["claude"])
	}
	if len(byProvider["chatgpt"].models) != 0 {
		t.Errorf("a signed-out account kept its list: %+v", byProvider["chatgpt"])
	}
	started := stubModelCatalogRefresh(t)
	failIfModelsLoad(t)
	if _, err := loadModelPicker(context.Background(), "", false); err != nil {
		t.Fatal(err)
	}
	if *started != 1 {
		t.Fatalf("a stale list wasn't rechecked in the background: started=%d", *started)
	}
}

func TestModelRefreshDropsStaleModelsOnSignInFailure(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	saveTestModelCatalogs(t, time.Hour)
	useTestModelCatalogs(t, []modelCatalog{
		{lab: "anthropic", provider: "claude", connected: true, err: fmt.Errorf("%w: not logged in", daemon.ErrSubscriptionInvalid)},
		{lab: "openai", provider: "chatgpt", connected: true, err: fmt.Errorf("%w: ChatGPT session expired", chatgpt.ErrSignInRequired)},
		{lab: "google", provider: "antigravity", connected: true, models: []daemon.AgentModel{{ID: "gemini-4-hydrogen-high", Name: "Gemini 4 Hydrogen (High)"}}},
	})
	refreshModelCatalogs(context.Background())
	saved, _, ok := readSavedModelCatalogs()
	if !ok {
		t.Fatal("expected valid google models to remain saved")
	}
	byProvider := map[string]modelCatalog{}
	for _, catalog := range saved {
		byProvider[catalog.provider] = catalog
	}
	if len(byProvider["claude"].models) != 0 || byProvider["claude"].err == nil {
		t.Errorf("expired claude sign-in kept stale models: %+v", byProvider["claude"])
	}
	if len(byProvider["chatgpt"].models) != 0 || byProvider["chatgpt"].err == nil {
		t.Errorf("expired chatgpt sign-in kept stale models: %+v", byProvider["chatgpt"])
	}
	notice := modelCatalogNotice(saved)
	for _, want := range []string{"Couldn't load Anthropic models:", "Couldn't load OpenAI models:"} {
		if !strings.Contains(notice, want) {
			t.Errorf("notice %q missing %q", notice, want)
		}
	}
}

func TestModelSetReportsCatalogFailureWhenModelIsMissing(t *testing.T) {
	writeModelTestSettings(t, `{"provider":"chatgpt","chatgpt_model":"gpt-6.1-sol"}`)
	useTestModelCatalogs(t, []modelCatalog{
		{lab: "openai", provider: "chatgpt", connected: true, err: fmt.Errorf("%w: ChatGPT session expired", chatgpt.ErrSignInRequired)},
	})
	oldStderr := os.Stderr
	readPipe, writePipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = writePipe
	code := setModel("gpt-6.2-sol")
	_ = writePipe.Close()
	os.Stderr = oldStderr
	stderr, _ := io.ReadAll(readPipe)
	_ = readPipe.Close()
	if code == 0 {
		t.Fatal("accepted unavailable model")
	}
	if !strings.Contains(string(stderr), "ChatGPT session expired") {
		t.Fatalf("stderr = %q, want sign-in error detail", string(stderr))
	}
}

func TestSavedModelListKeepsAFailureWithNoList(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	if err := saveModelCatalogs([]modelCatalog{
		{lab: "anthropic", provider: "claude", connected: true, models: []daemon.AgentModel{{ID: "opus"}}},
		{lab: "google", provider: "antigravity", connected: true, err: errors.New("no route")},
	}); err != nil {
		t.Fatal(err)
	}
	saved, _, ok := readSavedModelCatalogs()
	if !ok || !strings.Contains(modelCatalogNotice(saved), "Couldn't load Google models: no route") {
		t.Fatalf("ok=%v notice=%q", ok, modelCatalogNotice(saved))
	}
}

func TestModelSetUsesTheSavedListThenChecks(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	writeModelTestSettings(t, `{"provider":"chatgpt","chatgpt_model":"gpt-6.1-sol"}`)
	saveTestModelCatalogs(t, time.Hour)
	failIfModelsLoad(t)
	if _, exitCode := captureTestStdout(t, func() int { return setModel("opus") }); exitCode != 0 {
		t.Fatalf("exit=%d", exitCode)
	}
	settings, err := agent.LoadAgentSettings()
	if err != nil {
		t.Fatal(err)
	}
	if settings.Provider != agent.ProviderClaude || settings.ClaudeModel != "opus" {
		t.Fatalf("settings=%+v", settings)
	}

	useTestModelCatalogs(t, []modelCatalog{{lab: "anthropic", provider: "claude", connected: true,
		models: []daemon.AgentModel{{ID: "brand-new"}}}})
	if _, exitCode := captureTestStdout(t, func() int { return setModel("brand-new") }); exitCode != 0 {
		t.Fatalf("a model missing from the saved list wasn't rechecked: exit=%d", exitCode)
	}
}

func TestSigningInOrOutClearsTheSavedList(t *testing.T) {
	script := writeCLITestHelper(t, t.TempDir(), "claude", cliTestHelperSpec{ExitCode: 0})
	t.Setenv("PEARL_CLAUDE_PATH", script)
	for _, action := range []string{"login", "logout"} {
		t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
		saveTestModelCatalogs(t, time.Minute)
		captureTestStdout(t, func() int { return claudeAuthCommand(action) })
		if _, _, ok := readSavedModelCatalogs(); ok {
			t.Errorf("%s left the old list", action)
		}
	}
}

func TestModelCacheUpdateSavesAndSkipsWhenAnotherIsRunning(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	useTestModelCatalogs(t, testModelCatalogs())
	path, err := modelCatalogCachePath()
	if err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if locked, err := filelock.TryLock(lock); err != nil || !locked {
		t.Fatalf("locked=%v err=%v", locked, err)
	}
	if exitCode := runModel([]string{"--update-cache"}); exitCode != 0 {
		t.Fatalf("exit=%d", exitCode)
	}
	if _, _, ok := readSavedModelCatalogs(); ok {
		t.Fatal("ran while another update held the lock")
	}
	filelock.Unlock(lock)
	if exitCode := runModel([]string{"--update-cache"}); exitCode != 0 {
		t.Fatalf("exit=%d", exitCode)
	}
	if _, _, ok := readSavedModelCatalogs(); !ok {
		t.Fatal("the update didn't save the list")
	}
}

func TestModelUsageErrorsExplainFlagsAndPositionalArgs(t *testing.T) {
	for _, test := range []struct {
		args []string
		want string
	}{
		{args: []string{"model", "--bogus"}, want: `unknown flag "--bogus"`},
		{args: []string{"model", "opus"}, want: `unexpected argument "opus"; did you mean: pearl model --set opus`},
		{args: []string{"model", "--set"}, want: "--set requires a model ID"},
		{args: []string{"model", "--set="}, want: "Model ID cannot be empty"},
		{args: []string{"model", "--search"}, want: "--search requires a non-empty query"},
		{args: []string{"model", "--search=  "}, want: "--search requires a non-empty query"},
		{args: []string{"model", "--search", "--refresh"}, want: "--search requires a non-empty query"},
		{args: []string{"model", "--set", "opus", "--search", "op"}, want: "--search cannot be used with --set"},
	} {
		stderr, code := captureTestStderr(t, func() int { return Run(test.args) })
		if code != 2 || !strings.Contains(stderr, test.want) {
			t.Errorf("Run(%v): code=%d stderr=%q, want %q", test.args, code, stderr, test.want)
		}
	}
}

func TestModelSetSuggestsClosestModelsOnMismatch(t *testing.T) {
	writeModelTestSettings(t, `{"provider":"chatgpt","chatgpt_model":"gpt-6.1-sol"}`)
	useTestModelCatalogs(t, testModelCatalogs())
	for _, test := range []struct {
		input string
		want  string
	}{
		{input: "Opus 5.5", want: `did you mean "opus" (Opus 5.5)`},
		{input: "gpt-6.1", want: `did you mean "gpt-6.1-sol" (GPT-6.1 Sol)`},
		{input: "haikku", want: `did you mean "haiku" (Haiku 5.5)`},
		{input: "opsu", want: `did you mean "opus" (Opus 5.5)`},
		{input: "gemini high", want: `did you mean "gemini-3.8-flash-high" (Gemini 3.8 Flash (High))`},
	} {
		stderr, code := captureTestStderr(t, func() int { return setModel(test.input) })
		if code == 0 || !strings.Contains(stderr, test.want) {
			t.Errorf("setModel(%q): code=%d stderr=%q, want %q", test.input, code, stderr, test.want)
		}
	}
	stderr, code := captureTestStderr(t, func() int { return setModel("completely-unrelated-xyz") })
	if code == 0 || strings.Contains(stderr, "did you mean") {
		t.Errorf("unrelated query suggested a match: code=%d stderr=%q", code, stderr)
	}
}

func TestModelZeroAccountsNoticeSaysSignInToSeeModels(t *testing.T) {
	writeModelTestSettings(t, `{}`)
	catalogs := testModelCatalogs()
	for index := range catalogs {
		catalogs[index].connected, catalogs[index].models, catalogs[index].err = false, nil, nil
	}
	useTestModelCatalogs(t, catalogs)
	_, err := loadModelPicker(context.Background(), "", true)
	if err == nil || !strings.Contains(err.Error(), "Sign in to see models: pearl auth login claude|chatgpt|antigravity") {
		t.Fatalf("zero-account error = %v", err)
	}
	if strings.Contains(err.Error(), "more models") {
		t.Fatalf("zero-account error still says more models: %v", err)
	}
}

func TestModelListAlignmentCurrentScopingAndColor(t *testing.T) {
	rows := []modelRow{
		{kind: modelRowHeader, provider: "anthropic"},
		{kind: modelRowOption, provider: "anthropic", connection: "claude", id: "shared", name: "Claude Shared", current: false},
		{kind: modelRowOption, provider: "anthropic", connection: "claude", id: "claude-long-model", name: "Claude Long", context: "200k"},
		{kind: modelRowHeader, provider: "openai"},
		{kind: modelRowOption, provider: "openai", connection: "chatgpt", id: "shared", name: "OpenAI Shared", current: true},
		{kind: modelRowOption, provider: "openai", connection: "chatgpt", id: "gpt-nameless"},
		{kind: modelRowOption, provider: "openai", connection: "chatgpt", id: "gpt-6.1-sol", name: "GPT-6.1 Sol"},
	}
	var plain bytes.Buffer
	writeGroupedModels(&plain, rows, false)
	plainText := plain.String()
	if strings.Contains(plainText, "\x1b") {
		t.Fatalf("plain list contained ANSI codes: %q", plainText)
	}
	for _, want := range []string{
		"★ Anthropic\n",
		"  shared             Claude Shared\n",
		"  claude-long-model  Claude Long  (200k ctx)\n",
		"★ OpenAI\n",
		"* shared        OpenAI Shared\n",
		"  gpt-nameless\n",
		"  gpt-6.1-sol   GPT-6.1 Sol\n",
	} {
		if !strings.Contains(plainText, want) {
			t.Fatalf("plain list missing %q:\n%s", want, plainText)
		}
	}
	if strings.Contains(plainText, "* shared             Claude Shared") {
		t.Fatalf("wrong provider row marked current:\n%s", plainText)
	}

	var colored bytes.Buffer
	writeGroupedModels(&colored, rows, true)
	coloredText := colored.String()
	for _, want := range []string{
		ansiBold + ansiCyan + "★ Anthropic" + ansiReset,
		ansiDim + "Claude Shared" + ansiReset,
		ansiGreen + "* shared        OpenAI Shared" + ansiReset,
		ansiDim + "GPT-6.1 Sol" + ansiReset,
	} {
		if !strings.Contains(coloredText, want) {
			t.Fatalf("colored list missing %q:\n%q", want, coloredText)
		}
	}
	stripped := stripModelTestANSI(coloredText)
	if stripped != plainText {
		t.Fatalf("colored alignment diverged from plain:\ncolored(stripped):\n%s\nplain:\n%s", stripped, plainText)
	}
}

func stripModelTestANSI(value string) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\x1b' && i+1 < len(value) && value[i+1] == '[' {
			for i += 2; i < len(value) && value[i] != 'm'; i++ {
			}
			continue
		}
		out.WriteByte(value[i])
	}
	return out.String()
}

func TestLoadModelPickerWithFeedbackOnlyShowsLoadingWhenFetching(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	stubModelCatalogRefresh(t)
	saveTestModelCatalogs(t, time.Minute)
	failIfModelsLoad(t)

	var stderr bytes.Buffer
	if _, err := loadModelPickerWithFeedback(context.Background(), &stderr, true, "", false); err != nil {
		t.Fatal(err)
	}
	if stderr.String() != "" {
		t.Fatalf("warm cache printed loading message: %q", stderr.String())
	}

	// Force refresh prints and clears the transient loading line on a TTY.
	useTestModelCatalogs(t, testModelCatalogs())
	stderr.Reset()
	if _, err := loadModelPickerWithFeedback(context.Background(), &stderr, true, "", true); err != nil {
		t.Fatal(err)
	}
	if got := stderr.String(); got != "Loading models...\r\x1b[2K" {
		t.Fatalf("refresh TTY feedback = %q", got)
	}

	// Missing cache also shows and clears the transient loading line, even on error.
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	useTestModelCatalogs(t, nil)
	stderr.Reset()
	if _, err := loadModelPickerWithFeedback(context.Background(), &stderr, true, "", false); err == nil {
		t.Fatal("expected error with empty catalogs")
	}
	if got := stderr.String(); got != "Loading models...\r\x1b[2K" {
		t.Fatalf("missing cache error feedback = %q", got)
	}
}
