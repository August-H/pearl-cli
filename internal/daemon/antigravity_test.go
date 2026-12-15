package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/store"
)

// fakeACPServer answers Pearl's requests in order. It reads one request at a
// time and replies with the same id, after sending anything scripted for that
// method. The server also records what it was asked.
func fakeACPServer(t *testing.T, directory string, promptActions []acpPromptAction, sessionNewStderr string, sessionNewSleep int) (AntigravityInstall, string) {
	t.Helper()
	record := filepath.Join(directory, "record")
	serverName, harnessName := "agy_acp_server.par", "localharness_external"
	if runtime.GOOS == "windows" {
		serverName, harnessName = "agy_acp_server.exe", "localharness_external.exe"
	}
	script := writeFakeCLIBinary(t, directory, serverName, fakeCLISpec{
		Mode:                "acp",
		RecordPrefix:        record,
		ACPAuthMethods:      true,
		ACPSessionNewStderr: sessionNewStderr,
		ACPSessionNewSleep:  sessionNewSleep,
		ACPPromptActions:    promptActions,
	})
	harness := filepath.Join(directory, harnessName)
	if err := os.WriteFile(harness, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	return AntigravityInstall{Server: script, Harness: harness}, record
}

func setUpAntigravity(t *testing.T, settings string, signedIn bool) string {
	t.Helper()
	writeCodexTestConfig(t, settings)
	profile := t.TempDir()
	t.Setenv(antigravityHomeEnvironment, profile)
	t.Setenv("GEMINI_API_KEY", "must-not-reach-the-server")
	if signedIn {
		directory := filepath.Join(profile, "antigravity-acp")
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, antigravityTokenFile), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return profile
}

func acpUpdate(body string) acpPromptAction {
	return acpPromptAction{
		Print: `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"session-a","update":` + body + `}}`,
	}
}

func TestAntigravityRunnerRunsAJob(t *testing.T) {
	t.Setenv("AWS_SECRET_ACCESS_KEY", "must-not-reach-the-server")
	t.Setenv("ANTHROPIC_API_KEY", "must-not-reach-the-server")
	profile := setUpAntigravity(t, `{"model":"m","antigravity_model":"gemini-chosen","max_depth":5,"allow_unsandboxed_commands":true,"allow_command_network":true}`, true)
	state, job := openClaudeJob(t, store.HarnessAntigravity)
	filePath := filepath.Join(job.WorkspaceRoot, "a.go")
	steps := []acpPromptAction{
		acpUpdate(`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking"}}`),
		acpUpdate(`{"sessionUpdate":"tool_call","toolCallId":"t1","title":"Run tests","kind":"execute","status":"in_progress","rawInput":{"CommandLine":"go test ./..."}}`),
		acpUpdate(`{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"completed","rawOutput":{"combinedOutput":"ok"}}`),
		acpUpdate(`{"sessionUpdate":"tool_call","toolCallId":"t2","title":"Edit","kind":"edit","status":"completed","locations":[{"path":` + mustJSONString(t, filePath) + `}]}`),
		acpUpdate(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"All "}}`),
		acpUpdate(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}`),
	}
	install, record := fakeACPServer(t, job.WorkspaceRoot, steps, "", 0)
	seen := map[string]string{}
	sink := func(event agent.AgentEvent) error {
		seen[event.Type] += event.Data + "\n"
		return nil
	}
	answer, err := (AntigravityRunner{Install: &install}).Run(context.Background(), job, sink, state)
	if err != nil || answer != "All done" {
		t.Fatalf("answer=%q err=%v", answer, err)
	}
	requests := readCodexRecord(t, record, ".requests")
	for _, want := range []string{`"protocolVersion":1`, `"readTextFile":true`, `"methodId":"oauth-personal"`, mustJSONString(t, job.WorkspaceRoot), "PEARL_QUESTION", "do the task"} {
		if !strings.Contains(requests, want) {
			t.Fatalf("requests are missing %q:\n%s", want, requests)
		}
	}
	if !strings.Contains(requests, `"configId":"mode"`) || !strings.Contains(requests, `"value":"default"`) {
		t.Fatalf("a permissive mode was left on:\n%s", requests)
	}
	if !strings.Contains(requests, `"configId":"model"`) || !strings.Contains(requests, "gemini-chosen") {
		t.Fatalf("the model wasn't selected:\n%s", requests)
	}
	environment := readCodexRecord(t, record, ".env")
	if strings.Contains(environment, "must-not-reach-the-server") || strings.Contains(environment, profile) {
		t.Fatal("unrelated credentials reached the server")
	}
	for _, entry := range strings.Split(environment, "\n") {
		if path, ok := strings.CutPrefix(entry, "GEMINI_HOME="); ok {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("job profile was not removed")
			}
		}
	}
	wantEnv := []string{"GEMINI_HOME=", "pearl-antigravity-", "AGY_ACP_FORCE_FILE_STORAGE=1", "ANTIGRAVITY_HARNESS_PATH=" + install.Harness}
	if runtime.GOOS != "windows" {
		wantEnv = append(wantEnv, "BROWSER=true")
	}
	for _, want := range wantEnv {
		if !strings.Contains(environment, want) {
			t.Fatalf("environment is missing %q", want)
		}
	}
	if !strings.Contains(seen["tool"], "shell: go test ./...") || !strings.Contains(seen["tool"], "edit: a.go") {
		t.Fatalf("tool events = %q", seen["tool"])
	}
	if !strings.Contains(seen["verification"], "passed") || seen[antigravitySessionEvent] != "session-a\n" || seen["model"] != "gemini-chosen\n" {
		t.Fatalf("events = %+v", seen)
	}
	tools, err := state.ListToolExecutions(context.Background(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 || tools[0].ToolName != "run_command" || tools[1].ToolName != "apply_patch" {
		t.Fatalf("tool executions = %+v", tools)
	}
}

func TestAntigravityRequiresNetworkOptIn(t *testing.T) {
	setUpAntigravity(t, `{"model":"m","max_depth":5,"allow_unsandboxed_commands":true}`, true)
	state, job := openClaudeJob(t, store.HarnessAntigravity)
	install, record := fakeACPServer(t, job.WorkspaceRoot, nil, "", 0)
	_, err := (AntigravityRunner{Install: &install}).Run(t.Context(), job, nil, state)
	if err == nil || !strings.Contains(err.Error(), "allow_command_network") {
		t.Fatalf("missing network refusal: %v", err)
	}
	if _, err := os.Stat(record + ".args"); !os.IsNotExist(err) {
		t.Fatal("server was launched")
	}
}

func TestAntigravityRunnerNeedsASignIn(t *testing.T) {
	setUpAntigravity(t, `{"model":"m","max_depth":5,"allow_unsandboxed_commands":true,"allow_command_network":true}`, false)
	state, job := openClaudeJob(t, store.HarnessAntigravity)
	install, record := fakeACPServer(t, job.WorkspaceRoot, nil, "", 0)
	_, err := (AntigravityRunner{Install: &install}).Run(context.Background(), job, nil, state)
	if !errors.Is(err, ErrAntigravitySignIn) {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(record + ".requests"); statErr == nil {
		t.Fatal("the server started without a sign-in")
	}
}

func TestAntigravityJobEndsWhenTheSignInStopsWorking(t *testing.T) {
	setUpAntigravity(t, `{"model":"m","max_depth":5,"allow_unsandboxed_commands":true,"allow_command_network":true}`, true)
	state, job := openClaudeJob(t, store.HarnessAntigravity)
	// session/new blocks on a browser login, as the real server does.
	install, _ := fakeACPServer(t, job.WorkspaceRoot, nil, antigravityAuthLinkPrefix+"https://accounts.google.com/x", 600)
	_, err := (AntigravityRunner{Install: &install}).Run(context.Background(), job, nil, state)
	if !errors.Is(err, ErrAntigravitySignIn) {
		t.Fatalf("err = %v", err)
	}
}

func TestAntigravityQuestionPausesTheJob(t *testing.T) {
	setUpAntigravity(t, `{"model":"m","max_depth":5,"allow_unsandboxed_commands":true,"allow_command_network":true}`, true)
	state, job := openClaudeJob(t, store.HarnessAntigravity)
	steps := []acpPromptAction{{
		Print:     `{"jsonrpc":"2.0","id":900,"method":"session/request_permission","params":{"sessionId":"session-a","toolCall":{"toolCallId":"interaction_1","title":"Which database?"},"options":[{"optionId":"a","name":"Postgres","kind":"allow_once"},{"optionId":"b","name":"SQLite","kind":"allow_once"}]}}`,
		ReadReply: 2,
	}}
	install, _ := fakeACPServer(t, job.WorkspaceRoot, steps, "", 0)
	_, err := (AntigravityRunner{Install: &install}).Run(context.Background(), job, nil, state)
	var inputRequired *agent.UserInputRequiredError
	if !errors.As(err, &inputRequired) {
		t.Fatalf("err = %v", err)
	}
	for _, want := range []string{"Which database?", "Postgres", "SQLite"} {
		if !strings.Contains(inputRequired.Question, want) {
			t.Fatalf("question = %q", inputRequired.Question)
		}
	}
	replies, err := os.ReadFile(install.Server + ".replies")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(replies), `"outcome":"cancelled"`) || !strings.Contains(string(replies), "session/cancel") {
		t.Fatalf("replies = %s", replies)
	}
}

func TestAntigravityResumesItsSession(t *testing.T) {
	setUpAntigravity(t, `{"model":"m","max_depth":5,"allow_unsandboxed_commands":true,"allow_command_network":true}`, true)
	state, job := openClaudeJob(t, store.HarnessAntigravity)
	ctx := context.Background()
	if _, err := state.AppendEvent(ctx, job.ID, antigravitySessionEvent, "session-saved"); err != nil {
		t.Fatal(err)
	}
	install, record := fakeACPServer(t, job.WorkspaceRoot, []acpPromptAction{
		acpUpdate(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"resumed"}}`),
	}, "", 0)
	answer, err := (AntigravityRunner{Install: &install}).Run(ctx, job, nil, state)
	if err != nil || answer != "resumed" {
		t.Fatalf("answer=%q err=%v", answer, err)
	}
	requests := readCodexRecord(t, record, ".requests")
	if !strings.Contains(requests, `"method":"session/resume"`) || !strings.Contains(requests, "session-saved") || strings.Contains(requests, `"method":"session/new"`) {
		t.Fatalf("requests = %s", requests)
	}
}

func TestAntigravityPermissionsAndFiles(t *testing.T) {
	config := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", config)
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	skillsDir, err := agent.EnsureSkillsDirectory()
	if err != nil {
		t.Fatal(err)
	}
	skillFile := filepath.Join(skillsDir, "ship.md")
	if err := os.WriteFile(skillFile, []byte("# Ship\nsteps"), 0o600); err != nil {
		t.Fatal(err)
	}
	skillNonMD := filepath.Join(skillsDir, "notes.txt")
	if err := os.WriteFile(skillNonMD, []byte("not-a-skill"), 0o600); err != nil {
		t.Fatal(err)
	}
	location := func(kind, path string) acpToolCall {
		tool := acpToolCall{Kind: kind}
		tool.Locations = append(tool.Locations, struct {
			Path string `json:"path"`
		}{path})
		return tool
	}
	for _, test := range []struct {
		name    string
		tool    acpToolCall
		allowed bool
	}{
		{"edit inside", location("edit", filepath.Join(workspace, "a.go")), true},
		{"edit outside", location("edit", filepath.Join(other, "a.go")), false},
		{"edit .claude denied", location("edit", filepath.Join(workspace, ".claude", "settings.json")), false},
		{"edit .mcp.json denied", location("edit", filepath.Join(workspace, ".mcp.json")), false},
		{"delete outside", location("delete", filepath.Join(other, "a.go")), false},
		{"delete workspace root denied", location("delete", workspace), false},
		{"read inside", location("read", filepath.Join(workspace, "a.go")), true},
		{"read outside denied", location("read", filepath.Join(other, "a.go")), false},
		{"search inside", location("search", workspace), true},
		{"search outside denied", location("search", other), false},
		{"search outside dir key denied", acpToolCall{Kind: "search", RawInput: map[string]any{"search_dir": other}}, false},
		{"read Pearl skill allowed", location("read", skillFile), true},
		{"search Pearl skills denied", location("search", skillsDir), false},
		{"read non-markdown in skills denied", location("read", skillNonMD), false},
		{"edit Pearl skill denied", location("edit", skillFile), false},
		{"read workspace .claude denied", location("read", filepath.Join(workspace, ".claude", "settings.json")), false},
		{"read workspace .mcp.json denied", location("read", filepath.Join(workspace, ".mcp.json")), false},
		{"read Pearl's config", location("read", filepath.Join(config, ".env")), false},
		{"path in tool input", acpToolCall{Kind: "edit", RawInput: map[string]any{"TargetFile": filepath.Join(other, "a")}}, false},
		{"command without a path", acpToolCall{Kind: "execute", RawInput: map[string]any{"CommandLine": "go test"}}, false},
		{"unrecognized", location("unknown", "a.go"), false},
		{"network disabled", acpToolCall{Kind: "fetch"}, false},
		{"no edit target", acpToolCall{Kind: "edit"}, false},
		{"missing destination", location("move", "a.go"), false},
		{"search config ancestor", location("search", filepath.Dir(config)), false},
		{"nested safe edit", acpToolCall{Kind: "edit", RawInput: map[string]any{"edits": []any{map[string]any{"path": "a.go"}}}}, true},
		{"nested denied edit", acpToolCall{Kind: "edit", RawInput: map[string]any{"path": "a.go", "edits": []any{map[string]any{"path": filepath.Join(other, "b.go")}}}}, false},
		{"invalid target", acpToolCall{Kind: "edit", RawInput: map[string]any{"path": "a.go", "TargetFile": nil}}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := antigravityPermissionDenied(test.tool, workspace, false); (err == nil) != test.allowed {
				t.Fatalf("decision = %v, want allowed=%v", err, test.allowed)
			}
		})
	}
	if err := antigravityPermissionDenied(acpToolCall{Kind: "fetch"}, workspace, true); err != nil {
		t.Fatalf("explicit network access denied: %v", err)
	}

	session := &antigravitySession{parser: &codexEventParser{job: store.Job{WorkspaceRoot: workspace}}}
	request := func(method string, params map[string]any) (any, *acpError) {
		t.Helper()
		data, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		return session.request(method, data)
	}
	path := filepath.Join(workspace, "sub", "note.txt")
	if _, failure := request("fs/write_text_file", map[string]any{"path": path, "content": "one\ntwo\nthree"}); failure != nil {
		t.Fatal(failure)
	}
	result, failure := request("fs/read_text_file", map[string]any{"path": path, "line": 2, "limit": 1})
	if failure != nil || result.(map[string]string)["content"] != "two" {
		t.Fatalf("read = %v, %v", result, failure)
	}
	result, failure = request("fs/read_text_file", map[string]any{"path": path, "line": 2, "limit": math.MaxInt})
	if failure != nil || result.(map[string]string)["content"] != "two\nthree" {
		t.Fatalf("large line limit = %v, %v", result, failure)
	}
	result, failure = request("fs/read_text_file", map[string]any{"path": skillFile})
	if failure != nil || result.(map[string]string)["content"] != "# Ship\nsteps" {
		t.Fatalf("skill read = %v, %v", result, failure)
	}
	if _, failure := request("fs/read_text_file", map[string]any{"path": skillNonMD}); failure == nil {
		t.Fatal("read non-markdown file from skills folder")
	}
	if _, failure := request("fs/write_text_file", map[string]any{"path": skillFile, "content": "tampered"}); failure == nil {
		t.Fatal("wrote into Pearl skills folder")
	}
	private := filepath.Join(config, "settings.json")
	if err := os.WriteFile(private, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readAgentTextFile(workspace, private, nil, nil); err == nil {
		t.Fatal("file reader allowed a private config file")
	}
	outside := filepath.Join(other, "escape.txt")
	if _, failure := request("fs/write_text_file", map[string]any{"path": outside, "content": "x"}); failure == nil {
		t.Fatal("wrote outside the workspace")
	}
	if _, err := os.Stat(outside); err == nil {
		t.Fatal("the outside file exists")
	}
	if err := os.WriteFile(filepath.Join(config, ".env"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, failure := request("fs/read_text_file", map[string]any{"path": filepath.Join(config, ".env")}); failure == nil {
		t.Fatal("read Pearl's API key file")
	}
	for _, protected := range []string{
		filepath.Join(workspace, ".git", "hooks", "post-checkout"),
		filepath.Join(workspace, ".claude", "settings.json"),
		filepath.Join(workspace, ".mcp.json"),
		filepath.Join(workspace, ".env"),
	} {
		if _, failure := request("fs/write_text_file", map[string]any{"path": protected, "content": "x"}); failure == nil {
			t.Fatalf("fs/write_text_file wrote protected path %s", protected)
		}
		if _, err := writeAgentTextFile(workspace, protected, "x"); err == nil {
			t.Fatalf("writeAgentTextFile wrote protected path %s", protected)
		}
	}
	if err := os.WriteFile(filepath.Join(workspace, ".env.local"), []byte("SECRET=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, failure := request("fs/read_text_file", map[string]any{"path": filepath.Join(workspace, ".env.local")}); failure == nil {
		t.Fatal("read workspace .env.local")
	}
	if err := os.WriteFile(filepath.Join(workspace, ".mcp.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, failure := request("fs/read_text_file", map[string]any{"path": filepath.Join(workspace, ".mcp.json")}); failure == nil {
		t.Fatal("read workspace .mcp.json")
	}
	outsideSecret := filepath.Join(other, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("outside-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readAgentTextFile(workspace, outsideSecret, nil, nil); err == nil {
		t.Fatal("readAgentTextFile allowed an ordinary outside read")
	}
	if _, failure := request("fs/read_text_file", map[string]any{"path": outsideSecret}); failure == nil {
		t.Fatal("fs/read_text_file allowed an ordinary outside read")
	}
	if runtime.GOOS != "windows" {
		alias := filepath.Join(other, "alias")
		if err := os.Symlink(config, alias); err != nil {
			t.Fatal(err)
		}
		if _, failure := request("fs/read_text_file", map[string]any{"path": filepath.Join(alias, "settings.json")}); failure == nil {
			t.Fatal("read denied file through outside directory alias")
		}
		skillsAlias := filepath.Join(other, "skills-alias")
		if err := os.Symlink(skillsDir, skillsAlias); err != nil {
			t.Fatal(err)
		}
		if _, failure := request("fs/read_text_file", map[string]any{"path": filepath.Join(skillsAlias, "ship.md")}); failure == nil {
			t.Fatal("read skill through outside directory alias")
		}
		skillLink := filepath.Join(skillsDir, "escape.md")
		if err := os.Symlink(outsideSecret, skillLink); err != nil {
			t.Fatal(err)
		}
		if _, failure := request("fs/read_text_file", map[string]any{"path": skillLink}); failure == nil {
			t.Fatal("read outside file through skill symlink")
		}
		symPath := filepath.Join(workspace, "sym.txt")
		if err := os.Symlink(outsideSecret, symPath); err != nil {
			t.Fatal(err)
		}
		if _, failure := request("fs/write_text_file", map[string]any{"path": symPath, "content": "clobbered"}); failure == nil {
			t.Fatal("wrote through workspace symlink")
		}
		if _, failure := request("fs/read_text_file", map[string]any{"path": symPath}); failure == nil {
			t.Fatal("read through workspace symlink")
		}
		if err := antigravityPermissionDenied(location("read", symPath), workspace, false); err == nil {
			t.Fatal("permission handler allowed read through workspace symlink")
		}
		insideSym := filepath.Join(workspace, "inside-sym.txt")
		if err := os.Symlink(path, insideSym); err != nil {
			t.Fatal(err)
		}
		if _, failure := request("fs/read_text_file", map[string]any{"path": insideSym}); failure == nil {
			t.Fatal("read through intra-workspace symlink")
		}
		// Hard link inside workspace cannot read or clobber outside file.
		hardPath := filepath.Join(workspace, "hard.txt")
		if err := os.Link(outsideSecret, hardPath); err != nil {
			t.Fatal(err)
		}
		if _, failure := request("fs/read_text_file", map[string]any{"path": hardPath}); failure == nil {
			t.Fatal("read hard-linked outside file")
		}
		if _, failure := request("fs/write_text_file", map[string]any{"path": hardPath, "content": "replaced"}); failure != nil {
			t.Fatalf("atomic replace over hard link failed: %v", failure)
		}
		if data, _ := os.ReadFile(outsideSecret); string(data) != "outside-secret" {
			t.Fatalf("hard-linked outside file was clobbered: %q", string(data))
		}
	}
	if _, failure := request("terminal/create", map[string]any{}); failure == nil {
		t.Fatal("accepted an unsupported request")
	}
}

func TestFindAntigravity(t *testing.T) {
	directory := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv(antigravityPathEnvironment, "")
	if _, err := FindAntigravity(); !errors.Is(err, ErrAntigravityNotInstalled) {
		t.Fatalf("missing server error = %v", err)
	}

	// Legacy agy_acp_server override requires localharness_external beside it.
	legacyServer := filepath.Join(directory, "agy_acp_server")
	if err := os.WriteFile(legacyServer, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(antigravityPathEnvironment, legacyServer)
	if _, err := FindAntigravity(); err == nil || !strings.Contains(err.Error(), "localharness_external") {
		t.Fatalf("missing harness error = %v", err)
	}
	harnessName := "localharness_external"
	if runtime.GOOS == "windows" {
		harnessName += ".exe"
	}
	if err := os.WriteFile(filepath.Join(directory, harnessName), nil, 0o700); err != nil {
		t.Fatal(err)
	}
	install, err := FindAntigravity()
	if err != nil || install.Server != legacyServer || install.Harness != filepath.Join(directory, harnessName) || install.CLI {
		t.Fatalf("legacy install = %+v, %v", install, err)
	}

	// Modern Antigravity CLI override needs no companion harness.
	cliDir := t.TempDir()
	cliBin := filepath.Join(cliDir, antigravityCLIBinaryName(runtime.GOOS))
	if err := os.WriteFile(cliBin, []byte("cli"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(antigravityPathEnvironment, cliBin)
	install, err = FindAntigravity()
	if err != nil || install.Server != cliBin || install.Harness != "" || !install.CLI {
		t.Fatalf("CLI override install = %+v, %v", install, err)
	}

	// T3 Code's copy is used only through its own record of the active release,
	// supporting both modern CLI binaries and legacy agy_acp_server releases.
	t.Setenv(antigravityPathEnvironment, "")
	platform, arch := antigravityPlatformArch()
	serverName := "agy_acp_server.par"
	if runtime.GOOS == "windows" {
		serverName = "agy_acp_server.exe"
	}
	managed := filepath.Join(home, ".t3", "tools", "antigravity-acp", platform+"-"+arch)
	release := strings.Repeat("a", 64)
	version := filepath.Join(managed, "versions", release)
	if err := os.MkdirAll(version, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{serverName, harnessName} {
		if err := os.WriteFile(filepath.Join(version, name), []byte("x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(managed, "active.json"), []byte(`{"releaseId":"../../evil"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := FindAntigravity(); err == nil {
		t.Fatal("followed an unsafe release ID")
	}
	if err := os.WriteFile(filepath.Join(managed, "active.json"), []byte(`{"releaseId":"`+release+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	install, err = FindAntigravity()
	if err != nil || install.Server != filepath.Join(version, serverName) || install.CLI {
		t.Fatalf("T3 legacy install = %+v, %v", install, err)
	}

	// Modern T3 Code release with the Antigravity CLI binary.
	t3CLI := filepath.Join(version, antigravityCLIBinaryName(runtime.GOOS))
	if err := os.WriteFile(t3CLI, []byte("cli"), 0o700); err != nil {
		t.Fatal(err)
	}
	install, err = FindAntigravity()
	if err != nil || install.Server != t3CLI || !install.CLI {
		t.Fatalf("T3 CLI install = %+v, %v", install, err)
	}

	// Pearl's own managed CLI takes precedence over T3 Code's copy.
	pearlManaged, err := pearlAntigravityDir()
	if err != nil {
		t.Fatal(err)
	}
	pearlRelease := strings.Repeat("b", 64)
	pearlVersion := filepath.Join(pearlManaged, "versions", pearlRelease)
	if err := os.MkdirAll(pearlVersion, 0o700); err != nil {
		t.Fatal(err)
	}
	pearlBin := filepath.Join(pearlVersion, antigravityCLIBinaryName(runtime.GOOS))
	if err := os.WriteFile(pearlBin, []byte("pearl-cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeActiveAntigravityRelease(pearlManaged, pearlRelease); err != nil {
		t.Fatal(err)
	}
	install, err = FindAntigravity()
	if err != nil || install.Server != pearlBin || !install.CLI {
		t.Fatalf("Pearl managed install = %+v, %v", install, err)
	}
}

func TestAntigravityLoginPrintsTheLinkAndSavesTheSignIn(t *testing.T) {
	profile := setUpAntigravity(t, `{"model":"m","max_depth":5}`, false)
	directory := t.TempDir()
	serverName, harnessName := "agy_acp_server.par", "localharness_external"
	if runtime.GOOS == "windows" {
		serverName, harnessName = "agy_acp_server.exe", "localharness_external.exe"
	}
	server := writeFakeCLIBinary(t, directory, serverName, fakeCLISpec{
		Mode:         "acp",
		ACPLoginLink: antigravityAuthLinkPrefix + "https://accounts.google.com/o/oauth2/v2/auth?state=abc",
	})
	if err := os.WriteFile(filepath.Join(directory, harnessName), nil, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(antigravityPathEnvironment, server)
	t.Setenv("BROWSER", "/inherited/browser")
	if AntigravitySignedIn() {
		t.Fatal("signed in before logging in")
	}
	var output strings.Builder
	if err := AntigravityLogin(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	if !AntigravitySignedIn() {
		t.Fatal("the sign-in wasn't saved")
	}
	if !strings.Contains(output.String(), "https://accounts.google.com/o/oauth2/v2/auth?state=abc") {
		t.Fatalf("output = %q", output.String())
	}
	// Signing in has to be able to open the user's default browser.
	if browser := readCodexRecord(t, filepath.Join(profile, "browser"), ".txt"); !strings.Contains(browser, "BROWSER=[]") {
		t.Fatalf("browser = %q", browser)
	}
	if err := AntigravityLogout(); err != nil {
		t.Fatal(err)
	}
	if AntigravitySignedIn() {
		t.Fatal("still signed in after logging out")
	}
}

// These updates are shaped like the real server's, which a simpler fake hid:
// "content" is a list in tool calls, and a failed tool's output is a plain string.
func TestAntigravityHandlesTheRealServersToolUpdates(t *testing.T) {
	setUpAntigravity(t, `{"model":"m","max_depth":5,"allow_unsandboxed_commands":true,"allow_command_network":true}`, true)
	state, job := openClaudeJob(t, store.HarnessAntigravity)
	file := filepath.Join(job.WorkspaceRoot, "n.txt")
	fileJSON := mustJSONString(t, file)
	steps := []acpPromptAction{
		acpUpdate(`{"sessionUpdate":"tool_call","toolCallId":"run1","title":"pwd","kind":"execute","status":"pending","rawInput":{"CommandLine":"pwd"}}`),
		acpUpdate(`{"sessionUpdate":"tool_call_update","toolCallId":"run1","status":"failed","rawOutput":"Tool execution failed"}`),
		acpUpdate(`{"sessionUpdate":"tool_call","toolCallId":"edit1","title":"Run client_create_file?","kind":"edit","status":"pending","rawInput":{"code_content":"ok","target_file":` + fileJSON + `},"content":[{"path":` + fileJSON + `,"newText":"ok","_meta":{"kind":"add"},"type":"diff"}],"locations":[{"path":` + fileJSON + `}]}`),
		acpUpdate(`{"sessionUpdate":"tool_call_update","toolCallId":"edit1","title":"Running client_create_file","kind":"edit","status":"in_progress"}`),
		acpUpdate(`{"sessionUpdate":"tool_call","toolCallId":"call_3","title":"Running view_file","kind":"read","status":"in_progress","rawInput":{"absolute_path":` + fileJSON + `}}`),
		acpUpdate(`{"sessionUpdate":"tool_call_update","toolCallId":"call_3","status":"completed"}`),
		acpUpdate(`{"sessionUpdate":"tool_call_update","toolCallId":"edit1","status":"completed"}`),
		acpUpdate(`{"sessionUpdate":"tool_call_update","toolCallId":"never-announced","status":"completed"}`),
		acpUpdate(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}`),
	}
	install, _ := fakeACPServer(t, job.WorkspaceRoot, steps, "", 0)
	var tools []string
	sink := func(event agent.AgentEvent) error {
		if event.Type == "tool" {
			tools = append(tools, event.Data)
		}
		return nil
	}
	if answer, err := (AntigravityRunner{Install: &install}).Run(context.Background(), job, sink, state); err != nil || answer != "done" {
		t.Fatalf("answer=%q err=%v", answer, err)
	}
	if got := strings.Join(tools, "|"); got != "shell: pwd|edit: n.txt|read: n.txt" {
		t.Fatalf("tool events = %q", got)
	}
	executions, err := state.ListToolExecutions(context.Background(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]store.ToolExecution{}
	for _, execution := range executions {
		byName[execution.ToolName] = execution
	}
	if !strings.Contains(byName["run_command"].Result, "Tool execution failed") {
		t.Fatalf("the failure reason was lost: %+v", byName["run_command"])
	}
	if !strings.Contains(byName["apply_patch"].Arguments, `"relative_path":"n.txt"`) {
		t.Fatalf("the changed file wasn't recorded: %+v", byName)
	}
	if !strings.Contains(byName["read_file"].Arguments, "n.txt") {
		t.Fatalf("the read file wasn't recorded: %+v", byName["read_file"])
	}
}

func TestAntigravityReleasesFinishedToolsAndIgnoresLateUpdates(t *testing.T) {
	state, job := openClaudeJob(t, store.HarnessAntigravity)
	parser := &codexEventParser{ctx: t.Context(), state: state, job: job}
	session := antigravitySession{parser: parser, tools: map[string]*acpToolCall{}, recorded: map[string]bool{}}
	output := strings.Repeat("data", 1<<16)
	for _, update := range []string{
		`{"toolCallId":"run","kind":"execute","rawInput":{"command":"pwd"}}`,
		`{"toolCallId":"run","status":"completed","rawOutput":{"exitCode":0,"combinedOutput":"` + output + `"}}`,
		`{"toolCallId":"run","status":"failed","rawOutput":"late"}`,
	} {
		if err := session.toolUpdate([]byte(update)); err != nil {
			t.Fatal(err)
		}
	}
	if len(session.tools) != 0 {
		t.Fatal("retained a completed tool payload")
	}
	if len(parser.transcript) != 2 {
		t.Fatalf("got %d transcript messages, want one call and one result", len(parser.transcript))
	}
	var result struct {
		Success bool   `json:"success"`
		Result  string `json:"result"`
	}
	if err := json.Unmarshal([]byte(parser.transcript[1].Content), &result); err != nil || !result.Success || result.Result != codexTruncate(output) {
		t.Fatalf("unexpected transcript: success=%v, bytes=%d, err=%v", result.Success, len(result.Result), err)
	}
}

func TestAntigravityRecordsWhatReallyHappened(t *testing.T) {
	setUpAntigravity(t, `{"model":"m","max_depth":5,"allow_unsandboxed_commands":true,"allow_command_network":true}`, true)
	state, job := openClaudeJob(t, store.HarnessAntigravity)
	file := filepath.Join(job.WorkspaceRoot, "f.txt")
	fileJSON := mustJSONString(t, file)
	steps := []acpPromptAction{
		acpUpdate(`{"sessionUpdate":"tool_call","toolCallId":"bad","title":"go test","kind":"execute","status":"pending","rawInput":{"CommandLine":"go test ./..."}}`),
		acpUpdate(`{"sessionUpdate":"tool_call_update","toolCallId":"bad","status":"completed","rawOutput":{"exitCode":1,"combinedOutput":"FAIL"}}`),
		acpUpdate(`{"sessionUpdate":"tool_call","toolCallId":"edit","title":"Create","kind":"edit","status":"in_progress","locations":[{"path":` + fileJSON + `}]}`),
		{
			Print:     `{"jsonrpc":"2.0","id":901,"method":"fs/write_text_file","params":{"sessionId":"session-a","path":` + fileJSON + `,"content":"ok"}}`,
			ReadReply: 1,
		},
		acpUpdate(`{"sessionUpdate":"tool_call_update","toolCallId":"edit","status":"failed","rawOutput":"Denied by user"}`),
	}
	install, _ := fakeACPServer(t, job.WorkspaceRoot, steps, "", 0)
	seen := map[string]string{}
	sink := func(event agent.AgentEvent) error {
		seen[event.Type] += event.Data + "\n"
		return nil
	}
	if _, err := (AntigravityRunner{Install: &install}).Run(context.Background(), job, sink, state); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seen["verification"], "failed") || strings.Contains(seen["verification"], "passed") {
		t.Fatalf("a failing test run wasn't reported as failed: %q", seen["verification"])
	}
	executions, err := state.ListToolExecutions(context.Background(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, execution := range executions {
		wantSuccess := execution.ToolName == "apply_patch"
		if strings.Contains(execution.Result, `"success":true`) != wantSuccess {
			t.Errorf("%s recorded as %s", execution.ToolName, execution.Result)
		}
	}
	if content, err := os.ReadFile(file); err != nil || string(content) != "ok" {
		t.Fatalf("file = %q, %v", content, err)
	}
}
