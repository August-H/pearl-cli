package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/store"
)

// writeFakeClaude writes a cross-platform CLI helper that records how it was
// started, prints events, then, for each control request, reads Pearl's answer from stdin.
func writeFakeClaude(t *testing.T, lines []string) (script, record string) {
	t.Helper()
	directory := t.TempDir()
	record = filepath.Join(directory, "record")
	script = writeFakeCLIBinary(t, directory, "claude", fakeCLISpec{
		Mode:         "claude",
		RecordPrefix: record,
		StdoutLines:  lines,
	})
	return script, record
}

func openClaudeJob(t *testing.T, harness string) (*store.Store, store.Job) {
	t.Helper()
	state, err := store.Open(filepath.Join(t.TempDir(), "pearl.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	job, err := state.CreatePendingJob(context.Background(), "", "do the task", workspace, harness)
	if err != nil {
		t.Fatal(err)
	}
	return state, job
}

func TestClaudeRunnerStreamsAJobAndAnswersPermissionRequests(t *testing.T) {
	writeCodexTestConfig(t, `{"provider":"chatgpt","chatgpt_model":"m","claude_model":"claude-test-model","max_depth":5}`)
	t.Setenv("CLAUDECODE", "1")
	state, job := openClaudeJob(t, store.HarnessClaude)
	inside := filepath.Join(job.WorkspaceRoot, "new.go")
	outside := filepath.Join(t.TempDir(), "outside.go")
	script, record := writeFakeClaude(t, []string{
		`{"type":"system","subtype":"init","session_id":"session-1","model":"claude-test-model"}`,
		`{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"planning"},{"type":"tool_use","id":"tool-1","name":"Bash","input":{"command":"go test ./..."}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1","content":"ok"}]}}`,
		`{"type":"control_request","request_id":"r1","request":{"subtype":"can_use_tool","tool_name":"Write","input":{"file_path":` + mustJSONString(t, inside) + `,"content":"x"}}}`,
		`{"type":"control_request","request_id":"r2","request":{"subtype":"can_use_tool","tool_name":"Write","input":{"file_path":` + mustJSONString(t, outside) + `,"content":"x"}}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-2","name":"Write","input":{"file_path":` + mustJSONString(t, inside) + `}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-2","content":[{"type":"text","text":"created"}]}]}}`,
		`{"type":"assistant","parent_tool_use_id":"tool-9","message":{"content":[{"type":"text","text":"subagent note"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"All done"}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"All done","session_id":"session-1"}`,
	})
	var events []agent.AgentEvent
	sink := func(event agent.AgentEvent) error {
		events = append(events, event)
		return nil
	}
	answer, err := (ClaudeRunner{Executable: script}).Run(context.Background(), job, sink, state)
	if err != nil || answer != "All done" {
		t.Fatalf("answer=%q err=%v", answer, err)
	}

	args := readCodexRecord(t, record, ".args")
	for _, want := range []string{"stream-json", "--permission-prompt-tool", "stdio", "claude-test-model", `"enabled":true`, "denyRead", "denyWrite", "PEARL_QUESTION",
		"--tools\nRead,Write,Edit,NotebookEdit,Glob,Grep,TodoWrite\n", `"autoAllowBashIfSandboxed":false`,
		"--strict-mcp-config", "--setting-sources\nuser\n", `"disableAllHooks":true`} {
		if !strings.Contains(args, want) {
			t.Fatalf("arguments are missing %q:\n%s", want, args)
		}
	}
	if strings.Contains(args, "skip-permissions") || strings.Contains(args, "bypassPermissions") {
		t.Fatalf("permissions were bypassed:\n%s", args)
	}
	if marker := readCodexRecord(t, record, ".marker"); marker != "" {
		t.Fatalf("Claude Code would see that it is nested: %q", marker)
	}
	if !strings.Contains(readCodexRecord(t, record, ".stdin"), "do the task") {
		t.Fatalf("prompt = %s", readCodexRecord(t, record, ".stdin"))
	}

	var behaviors []string
	for _, line := range strings.Split(strings.TrimSpace(readCodexRecord(t, record, ".answers")), "\n") {
		var reply struct {
			Response struct {
				Response struct {
					Behavior string `json:"behavior"`
				} `json:"response"`
			} `json:"response"`
		}
		if err := json.Unmarshal([]byte(line), &reply); err != nil {
			t.Fatal(err)
		}
		behaviors = append(behaviors, reply.Response.Response.Behavior)
	}
	if strings.Join(behaviors, ",") != "allow,deny" {
		t.Fatalf("permission answers = %v", behaviors)
	}

	seen := map[string]string{}
	for _, event := range events {
		seen[event.Type] += event.Data + "\n"
	}
	if !strings.Contains(seen["tool"], "shell: go test ./...") || !strings.Contains(seen["tool"], "edit: new.go") {
		t.Fatalf("tool events = %q", seen["tool"])
	}
	if strings.Contains(seen["answer"], "subagent note") {
		t.Fatalf("subagent text reached the answer: %q", seen["answer"])
	}
	if !strings.Contains(seen["verification"], "passed") || seen[claudeSessionEvent] != "session-1\n" || seen["model"] != "claude-test-model\n" {
		t.Fatalf("events = %+v", seen)
	}
	tools, err := state.ListToolExecutions(context.Background(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 || tools[0].ToolName != "run_command" || tools[1].ToolName != "create_file" {
		t.Fatalf("tool executions = %+v", tools)
	}
}

func TestClaudeRunnerResumesItsSessionAfterAQuestion(t *testing.T) {
	writeCodexTestConfig(t, `{"model":"m","max_depth":5}`)
	state, job := openClaudeJob(t, store.HarnessClaude)
	script, record := writeFakeClaude(t, []string{
		`{"type":"system","subtype":"init","session_id":"session-7"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"PEARL_QUESTION: Which folder?"}]}}`,
		`{"type":"result","subtype":"success","result":"PEARL_QUESTION: Which folder?"}`,
	})
	sink := func(event agent.AgentEvent) error {
		_, err := state.AppendEvent(context.Background(), job.ID, event.Type, event.Data)
		return err
	}
	_, err := (ClaudeRunner{Executable: script}).Run(context.Background(), job, sink, state)
	inputRequired, ok := err.(*agent.UserInputRequiredError)
	if !ok || inputRequired.Question != "Which folder?" {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(readCodexRecord(t, record, ".args"), "--resume") {
		t.Fatal("a first run has nothing to resume")
	}
	// The fake asks the same question again, so only the arguments matter here.
	_, _ = (ClaudeRunner{Executable: script}).Run(context.Background(), job, sink, state)
	if !strings.Contains(readCodexRecord(t, record, ".args"), "--resume\nsession-7") {
		t.Fatalf("second run arguments = %s", readCodexRecord(t, record, ".args"))
	}
}

func TestClaudeRunnerReportsFailures(t *testing.T) {
	writeCodexTestConfig(t, `{"model":"m","max_depth":5}`)
	state, job := openClaudeJob(t, store.HarnessClaude)
	script, _ := writeFakeClaude(t, []string{
		`{"type":"result","subtype":"success","is_error":true,"result":"Not logged in · Please run /login"}`,
	})
	if _, err := (ClaudeRunner{Executable: script}).Run(context.Background(), job, nil, state); err == nil || !strings.Contains(err.Error(), "Not logged in") {
		t.Fatalf("logged-out error = %v", err)
	}
	script, _ = writeFakeClaude(t, nil)
	if _, err := (ClaudeRunner{Executable: script}).Run(context.Background(), job, nil, state); err == nil || !strings.Contains(err.Error(), "exited before") {
		t.Fatalf("early exit error = %v", err)
	}
}

func TestClaudeToolDecisions(t *testing.T) {
	config := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", config)
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	skills, err := agent.SkillsDirectory()
	if err != nil {
		t.Fatal(err)
	}
	none := agent.CommandPermissions{}
	open := agent.CommandPermissions{AllowUnsandboxed: true, AllowNetwork: true}
	for _, test := range []struct {
		name        string
		tool        string
		input       map[string]any
		permissions agent.CommandPermissions
		allowed     bool
	}{
		{"read in workspace", "Read", map[string]any{"file_path": "a.go"}, none, true},
		{"read elsewhere denied", "Read", map[string]any{"file_path": filepath.Join(other, "a.go")}, open, false},
		{"notebook read elsewhere denied", "NotebookRead", map[string]any{"notebook_path": filepath.Join(other, "a.ipynb")}, open, false},
		{"glob elsewhere denied", "Glob", map[string]any{"path": other, "pattern": "*.go"}, open, false},
		{"grep elsewhere denied", "Grep", map[string]any{"path": other, "pattern": "secret"}, open, false},
		{"ls elsewhere denied", "LS", map[string]any{"path": other}, open, false},
		{"glob parent traversal pattern denied", "Glob", map[string]any{"pattern": "../*.go"}, open, false},
		{"glob absolute pattern denied", "Glob", map[string]any{"pattern": "/etc/*"}, open, false},
		{"glob protected pattern denied", "Glob", map[string]any{"pattern": ".env*"}, open, false},
		{"glob git pattern denied", "Glob", map[string]any{"pattern": "**/.git/**"}, open, false},
		{"glob double-dot filename allowed", "Glob", map[string]any{"pattern": "a..b.go"}, none, true},
		{"grep parent traversal glob denied", "Grep", map[string]any{"pattern": "x", "glob": "../*.go"}, open, false},
		{"grep regex with slashes allowed", "Grep", map[string]any{"pattern": "/api/v1"}, none, true},
		{"read workspace .env", "Read", map[string]any{"file_path": filepath.Join(workspace, ".env")}, none, false},
		{"read workspace .env.local", "Read", map[string]any{"file_path": ".env.local"}, none, false},
		{"read workspace .git/config", "Read", map[string]any{"file_path": ".git/config"}, none, false},
		{"read workspace .claude/settings.json", "Read", map[string]any{"file_path": ".claude/settings.json"}, open, false},
		{"read workspace .mcp.json", "Read", map[string]any{"file_path": ".mcp.json"}, open, false},
		{"read Pearl's config", "Read", map[string]any{"file_path": filepath.Join(config, ".env")}, none, false},
		{"grep Pearl's config", "Grep", map[string]any{"path": config}, none, false},
		{"grep config ancestor", "Grep", map[string]any{"path": filepath.Dir(config)}, none, false},
		{"glob workspace by default", "Glob", map[string]any{"pattern": "*.go"}, none, true},
		{"malformed search path", "Grep", map[string]any{"path": 1}, none, false},
		{"missing read path", "Read", nil, none, false},
		{"notebook in workspace", "NotebookEdit", map[string]any{"notebook_path": "a.ipynb"}, none, true},
		{"notebook with conflicting fields", "NotebookEdit", map[string]any{"file_path": "a.ipynb", "notebook_path": filepath.Join(other, "b.ipynb")}, open, false},
		{"read a skill", "Read", map[string]any{"file_path": filepath.Join(skills, "ship.md")}, none, true},
		{"read nested skill", "Read", map[string]any{"file_path": filepath.Join(skills, "deploy", "SKILL.md")}, none, true},
		{"read non-markdown in skills denied", "Read", map[string]any{"file_path": filepath.Join(skills, "notes.txt")}, open, false},
		{"glob skills directory denied", "Glob", map[string]any{"path": skills, "pattern": "*.md"}, open, false},
		{"grep skills directory denied", "Grep", map[string]any{"path": skills, "pattern": "deploy"}, open, false},
		{"write a skill denied", "Write", map[string]any{"file_path": filepath.Join(skills, "ship.md")}, open, false},
		{"edit in workspace", "Edit", map[string]any{"file_path": filepath.Join(workspace, "a.go")}, none, true},
		{"write .git hook", "Write", map[string]any{"file_path": filepath.Join(workspace, ".git", "hooks", "post-checkout")}, open, false},
		{"edit .git/config", "Edit", map[string]any{"file_path": ".git/config"}, open, false},
		{"write .claude/settings.json", "Write", map[string]any{"file_path": ".claude/settings.json"}, open, false},
		{"write .mcp.json", "Write", map[string]any{"file_path": ".mcp.json"}, open, false},
		{"write .env", "Write", map[string]any{"file_path": ".env"}, open, false},
		{"write workspace root denied", "Write", map[string]any{"file_path": "."}, open, false},
		{"relative new file", "Write", map[string]any{"file_path": "sub/new.go"}, none, true},
		{"write elsewhere", "Write", map[string]any{"file_path": filepath.Join(other, "a.go")}, open, false},
		{"parent escape", "Write", map[string]any{"file_path": "../a.go"}, open, false},
		{"write Pearl's config", "Write", map[string]any{"file_path": filepath.Join(config, "settings.json")}, open, false},
		{"edit without a path", "Edit", map[string]any{}, open, false},
		{"unsandboxed command", "Bash", map[string]any{"command": "ls"}, none, false},
		{"unsandboxed command opted in", "Bash", map[string]any{"command": "ls"}, open, false},
		{"network off", "SandboxNetworkAccess", map[string]any{"host": "example.com"}, none, false},
		{"network on", "SandboxNetworkAccess", map[string]any{"host": "example.com"}, open, false},
		{"fetch off", "WebFetch", map[string]any{"url": "https://example.com"}, none, false},
		{"search off", "WebSearch", map[string]any{"query": "secret"}, none, false},
		{"search on", "WebSearch", map[string]any{"query": "golang"}, open, true},
		{"todo list", "TodoWrite", map[string]any{}, none, true},
		{"bash output", "BashOutput", map[string]any{}, none, false},
		{"kill shell", "KillShell", map[string]any{}, none, false},
		{"unmanaged Task delegation denied", "Task", map[string]any{"prompt": "do work"}, open, false},
		{"unmanaged Agent delegation denied", "Agent", map[string]any{"prompt": "do work"}, open, false},
		{"unmanaged TaskOutput denied", "TaskOutput", map[string]any{"task_id": "1"}, open, false},
		{"unmanaged TaskStop denied", "TaskStop", map[string]any{"task_id": "1"}, open, false},
		{"ambient ToolSearch denied", "ToolSearch", map[string]any{"query": "mcp"}, open, false},
		{"ambient Skill denied", "Skill", map[string]any{"skill": "user-plugin"}, open, false},
		{"ambient SlashCommand denied", "SlashCommand", map[string]any{"command": "/plugin"}, open, false},
		{"question", "AskUserQuestion", map[string]any{}, open, false},
		{"mcp tool", "mcp__server__tool", map[string]any{}, open, false},
		{"unknown tool", "SomethingNew", map[string]any{}, open, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := claudeToolDecision(test.tool, test.input, workspace, test.permissions)
			if (err == nil) != test.allowed {
				t.Fatalf("decision = %v, want allowed=%v", err, test.allowed)
			}
		})
	}
	if runtime.GOOS != "windows" {
		outsideFile := filepath.Join(other, "secret.txt")
		if err := os.WriteFile(outsideFile, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		sym := filepath.Join(workspace, "sym.txt")
		if err := os.Symlink(outsideFile, sym); err != nil {
			t.Fatal(err)
		}
		if err := claudeToolDecision("Read", map[string]any{"file_path": sym}, workspace, open); err == nil {
			t.Fatal("Read allowed workspace symlink to outside file")
		}
		if err := claudeToolDecision("Write", map[string]any{"file_path": sym}, workspace, open); err == nil {
			t.Fatal("Write allowed workspace symlink to outside file")
		}
	}
	if err := claudeToolDecision("AskUserQuestion", nil, workspace, none); err == nil || !strings.Contains(err.Error(), codexQuestionMarker) {
		t.Fatalf("question refusal should explain Pearl's marker: %v", err)
	}
}

func TestClaudeUsesItsOwnBillingLabel(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	settings := agent.Settings{Provider: agent.ProviderChatGPT, ChatGPTModel: "gpt-saved", ClaudeModel: " claude-x ", AntigravityModel: "gemini-x"}
	if provider, model := harnessBilling(store.HarnessClaude, settings); provider != "claude" || model != "claude-x" {
		t.Fatalf("claude = %s %s", provider, model)
	}
	if provider, model := harnessBilling(store.HarnessAntigravity, settings); provider != "antigravity" || model != "gemini-x" {
		t.Fatalf("antigravity = %s %s", provider, model)
	}
	if provider, model := harnessBilling(store.HarnessCodex, settings); provider != "chatgpt" || model != "gpt-saved" {
		t.Fatalf("codex = %s %s", provider, model)
	}
	t.Setenv("ANTHROPIC_API_KEY", "key")
	if provider, _ := harnessBilling(store.HarnessClaude, settings); provider != BillingAPI {
		t.Fatalf("claude with an API key = %s", provider)
	}
	if provider, _ := harnessBilling(store.HarnessAntigravity, settings); provider != "antigravity" {
		t.Fatalf("an Anthropic key changed Antigravity's billing: %s", provider)
	}
}

func TestClaudeEnvironmentIgnoresEndpointAndModelOverrides(t *testing.T) {
	for _, name := range []string{
		"ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_CUSTOM_HEADERS",
		"ANTHROPIC_MODEL", "ANTHROPIC_SMALL_FAST_MODEL", "CLAUDE_CODE_SUBAGENT_MODEL",
		"ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL",
		"ANTHROPIC_DEFAULT_FABLE_MODEL_NAME", "ANTHROPIC_CUSTOM_MODEL_OPTION",
		"CLAUDECODE",
	} {
		t.Setenv(name, "gpt-5.6-sol")
	}
	t.Setenv("ANTHROPIC_API_KEY", "kept")
	t.Setenv("PEARL_TEST_VALUE", "private")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "private")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "kept")
	kept := map[string]string{}
	for _, value := range ClaudeEnvironment() {
		name, setting, _ := strings.Cut(value, "=")
		kept[name] = setting
		if setting == "gpt-5.6-sol" || setting == "private" {
			t.Errorf("%s reached Claude Code", name)
		}
	}
	if kept["ANTHROPIC_API_KEY"] != "kept" || kept["CLAUDE_CODE_OAUTH_TOKEN"] != "kept" {
		t.Error("Claude authentication variables were removed")
	}
}

func TestProviderArgumentValidation(t *testing.T) {
	for _, value := range []string{"--flag", " -x", "two\nlines", "invalid\x00"} {
		if validateProviderArguments(value, "") == nil || validateProviderArguments("model", value) == nil {
			t.Errorf("accepted %q", value)
		}
	}
}
